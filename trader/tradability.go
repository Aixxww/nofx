package trader

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"nofx/kernel"
	"nofx/market"
	"nofx/provider/hyperliquid"
)

// Tradability pre-check (P22).
//
// The symbols a strategy's coin source produces are not necessarily
// listed on the trader's own exchange: a Binance trader following the
// Hyperliquid board receives xyz:SP500, which Binance does not list.
// Before this check existed, such symbols were fed to the LLM and only
// failed at order placement, wasting the cycle's decision on them. The
// filter runs where the universe meets the trader — right after
// GetCandidateCoins in buildTradingContext — and drops untradable
// symbols before any AI call, logging one line per excluded symbol.
//
// Held positions are unaffected: they travel in ctx.Positions, not in
// the candidate list, and decision validation always allows actions on
// held positions.

// tradableLister fetches the set of symbols — in the candidate form
// produced by kernel.GetCandidateCoins ("BTCUSDT" for crypto,
// "xyz:SP500" for Hyperliquid xyz assets) — tradable on one exchange.
type tradableLister func(ctx context.Context) (map[string]bool, error)

var tradableListers = map[string]tradableLister{
	"binance":     listBinanceTradableSymbols,
	"okx":         listOKXTradableSymbols,
	"hyperliquid": listHyperliquidTradableSymbols,
}

// Listings change rarely; a 10-minute cache keeps the per-cycle cost at
// zero in the common case. Failures are cached for a shorter window so
// an exchange outage does not make every trader re-pay the lister's
// timeout on every cycle (P26, M4c).
const (
	tradableCacheTTL   = 10 * time.Minute
	tradableFailureTTL = 60 * time.Second
)

// tradableMinSymbols is the plausibility floor for a listing response
// (P26, M4a). A "successful" response smaller than this is degenerate —
// an error body that parsed as an empty list, a regional partial
// response — and is treated as a FAILURE (fail open, never cached as a
// listing), because caching it would drop every candidate for the full
// success TTL. Real universes are far larger: Binance lists hundreds of
// USDT perpetuals, OKX hundreds of SWAPs, Hyperliquid 150+ core perps
// plus the xyz dex.
var tradableMinSymbols = map[string]int{
	"binance":     100,
	"okx":         100,
	"hyperliquid": 50,
}

var (
	tradableCacheMu sync.Mutex
	tradableCache   = make(map[string]tradableCacheEntry)
)

type tradableCacheEntry struct {
	symbols   map[string]bool // nil on a failure entry
	err       error           // non-nil on a failure entry
	fetchedAt time.Time
}

func tradableSymbols(ctx context.Context, exchange string) (map[string]bool, error) {
	lister, ok := tradableListers[exchange]
	if !ok {
		return nil, fmt.Errorf("no tradability lister for exchange %q", exchange)
	}

	tradableCacheMu.Lock()
	if entry, hit := tradableCache[exchange]; hit {
		age := time.Since(entry.fetchedAt)
		if entry.err == nil && age < tradableCacheTTL {
			symbols := entry.symbols
			tradableCacheMu.Unlock()
			return symbols, nil
		}
		if entry.err != nil && age < tradableFailureTTL {
			err := entry.err
			tradableCacheMu.Unlock()
			return nil, err
		}
	}
	tradableCacheMu.Unlock()

	symbols, err := lister(ctx)
	if err == nil && len(symbols) < tradableMinSymbols[exchange] {
		err = fmt.Errorf("%s listing implausibly small (%d symbols, floor %d) — treating as failure",
			exchange, len(symbols), tradableMinSymbols[exchange])
		symbols = nil
	}

	tradableCacheMu.Lock()
	tradableCache[exchange] = tradableCacheEntry{symbols: symbols, err: err, fetchedAt: time.Now()}
	tradableCacheMu.Unlock()
	return symbols, err
}

// filterTradableCandidates splits candidates into those tradable on the
// exchange and those that are not.
func filterTradableCandidates(coins []kernel.CandidateCoin, tradable map[string]bool) (kept, excluded []kernel.CandidateCoin) {
	for _, coin := range coins {
		if tradable[coin.Symbol] {
			kept = append(kept, coin)
		} else {
			excluded = append(excluded, coin)
		}
	}
	return kept, excluded
}

// applyTradabilityFilter drops candidates that are not listed on this
// trader's exchange. It fails open: when the exchange is unknown or its
// listing cannot be fetched, all candidates are kept, so a
// listing-endpoint outage never blocks trading. Symbols that ARE
// tradable pass through unchanged.
func (at *AutoTrader) applyTradabilityFilter(coins []kernel.CandidateCoin) []kernel.CandidateCoin {
	if len(coins) == 0 {
		return coins
	}
	exchange := strings.ToLower(strings.TrimSpace(at.exchange))
	if _, ok := tradableListers[exchange]; !ok {
		return coins
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tradable, err := tradableSymbols(ctx, exchange)
	if err != nil {
		at.logWarnf("⚠️ Tradability pre-check skipped (%s): %v — keeping all %d candidates", exchange, err, len(coins))
		return coins
	}

	kept, excluded := filterTradableCandidates(coins, tradable)
	for _, coin := range excluded {
		at.logInfof("🚫 Skipping %s: not listed on %s — excluded from candidates before AI decision", coin.Symbol, exchange)
	}
	return kept
}

// callWithContext runs fn and returns early with the context's error
// when ctx fires first. The abandoned goroutine finishes into the
// buffered channel whenever fn returns (the market client has its own
// 30s HTTP timeout, so it cannot leak for long). Used for the Binance
// lister, whose client cannot take a context (P26, M4b): the caller's
// ~20s bound now applies instead of the client's 30s.
func callWithContext[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := fn()
		ch <- result{v, err}
	}()
	select {
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	case r := <-ch:
		return r.v, r.err
	}
}

// listBinanceTradableSymbols mirrors the universe filter of the local
// data provider (provider/localdata): USDT perpetuals in TRADING status
// from the fapi exchangeInfo endpoint.
func listBinanceTradableSymbols(ctx context.Context) (map[string]bool, error) {
	info, err := callWithContext(ctx, func() (*market.ExchangeInfo, error) {
		return market.NewAPIClient().GetExchangeInfo()
	})
	if err != nil {
		return nil, fmt.Errorf("binance exchangeInfo: %w", err)
	}
	symbols := make(map[string]bool, len(info.Symbols))
	for _, s := range info.Symbols {
		if s.Status == "TRADING" && s.ContractType == "PERPETUAL" && s.QuoteAsset == "USDT" {
			symbols[s.Symbol] = true
		}
	}
	return symbols, nil
}

const okxPublicBaseURL = "https://www.okx.com"

// listOKXTradableSymbols fetches the public SWAP instrument list (no
// credentials needed) and converts instIds back to the generic
// candidate form.
func listOKXTradableSymbols(ctx context.Context) (map[string]bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		okxPublicBaseURL+"/api/v5/public/instruments?instType=SWAP", nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("okx instruments: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("okx instruments: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("okx instruments: %w", err)
	}
	var payload struct {
		Code string `json:"code"`
		Data []struct {
			InstID string `json:"instId"`
			State  string `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("okx instruments: %w", err)
	}
	if payload.Code != "0" {
		return nil, fmt.Errorf("okx instruments: code=%s", payload.Code)
	}
	symbols := make(map[string]bool, len(payload.Data))
	for _, inst := range payload.Data {
		if inst.State != "live" {
			continue
		}
		if generic := okxInstIDToGeneric(inst.InstID); generic != "" {
			symbols[generic] = true
		}
	}
	return symbols, nil
}

// okxInstIDToGeneric mirrors OKXTrader.convertSymbolBack:
// "BTC-USDT-SWAP" -> "BTCUSDT".
func okxInstIDToGeneric(instID string) string {
	parts := strings.Split(instID, "-")
	if len(parts) >= 2 {
		return parts[0] + parts[1]
	}
	return instID
}

// listHyperliquidTradableSymbols covers the two universes the strategy
// engine can produce for Hyperliquid: core perps (normalized to the
// USDT-suffixed candidate form, exactly as kernel.getHyperAllCoins
// does) and xyz-dex assets in their canonical "xyz:BASE" form.
func listHyperliquidTradableSymbols(ctx context.Context) (map[string]bool, error) {
	symbols := make(map[string]bool)

	core, err := hyperliquid.GetAllCoinSymbols(ctx)
	if err != nil {
		return nil, fmt.Errorf("hyperliquid core coins: %w", err)
	}
	for _, symbol := range core {
		symbols[market.Normalize(symbol+"USDT")] = true
	}

	xyzCoins, err := hyperliquid.GetPerpDexCoins(ctx, hyperliquid.XYZDex)
	if err != nil {
		return nil, fmt.Errorf("hyperliquid xyz coins: %w", err)
	}
	for _, coin := range xyzCoins {
		symbols[hyperliquid.FormatCoinForAPI(coin.Symbol)] = true
	}
	return symbols, nil
}
