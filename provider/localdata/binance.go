package localdata

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the Binance USD-M futures public API host. All endpoints
// used here are public market data: no API key is sent and none is needed.
const DefaultBaseURL = "https://fapi.binance.com"

// SymbolSnapshot is one symbol's locally relevant market state at a moment
// in time, assembled from Binance public endpoints. It is the unit the
// refresh service persists (via the store) and the scorer consumes.
type SymbolSnapshot struct {
	Symbol          string   // e.g. BTCUSDT
	LastPrice       float64  // last traded price
	PriceChangePct  float64  // 24h change, already x100 (5.0 = 5%)
	QuoteVolume     float64  // 24h quote-asset (USDT) volume
	Volume          float64  // 24h base-asset volume
	HighPrice       float64  // 24h high
	LowPrice        float64  // 24h low
	MarkPrice       float64  // current mark price
	FundingRate     float64  // last funding rate (decimal, e.g. 0.0001)
	OpenInterest    *float64 // base units; nil when the symbol was not OI-sampled
	OpenInterestVal *float64 // OpenInterest * MarkPrice, USDT
	CapturedAt      time.Time
}

// rateLimiter enforces a minimum spacing between HTTP requests. The hard
// ceiling for this codebase is 10 req/s (a past bulk-pull got the egress IP
// 418-banned by Binance); the fetcher runs at half that.
type rateLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	last     time.Time
}

func (r *rateLimiter) wait(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.last.IsZero() {
		if d := r.interval - time.Since(r.last); d > 0 {
			timer := time.NewTimer(d)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	r.last = time.Now()
	return nil
}

// Fetcher reads Binance USD-M futures public market data in batches.
type Fetcher struct {
	BaseURL    string
	HTTPClient *http.Client
	limiter    *rateLimiter
	// OICandidateLimit bounds the per-symbol open-interest calls: only the
	// top N symbols by 24h quote volume get an OI sample each refresh.
	OICandidateLimit int
}

// NewFetcher builds a Fetcher with production defaults: 5 req/s ceiling,
// 20s per-request timeout, OI sampled for the top 80 symbols by volume.
func NewFetcher() *Fetcher {
	return &Fetcher{
		BaseURL:          DefaultBaseURL,
		HTTPClient:       &http.Client{Timeout: 20 * time.Second},
		limiter:          &rateLimiter{interval: 200 * time.Millisecond},
		OICandidateLimit: 80,
	}
}

func (f *Fetcher) getJSON(ctx context.Context, path string, out interface{}) error {
	if err := f.limiter.wait(ctx); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "nofx-localdata/1.0")
	resp, err := f.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("binance public API %s returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}

// --- Binance wire shapes (numeric fields arrive as strings) ---

type exchangeInfoResponse struct {
	Symbols []struct {
		Symbol       string `json:"symbol"`
		Status       string `json:"status"`
		ContractType string `json:"contractType"`
		QuoteAsset   string `json:"quoteAsset"`
	} `json:"symbols"`
}

type ticker24h struct {
	Symbol             string `json:"symbol"`
	LastPrice          string `json:"lastPrice"`
	PriceChangePercent string `json:"priceChangePercent"`
	QuoteVolume        string `json:"quoteVolume"`
	Volume             string `json:"volume"`
	HighPrice          string `json:"highPrice"`
	LowPrice           string `json:"lowPrice"`
}

type premiumIndex struct {
	Symbol          string `json:"symbol"`
	MarkPrice       string `json:"markPrice"`
	LastFundingRate string `json:"lastFundingRate"`
}

type openInterestResponse struct {
	Symbol       string `json:"symbol"`
	OpenInterest string `json:"openInterest"`
}

func parseFloat(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

// FetchUniverse assembles one full snapshot batch:
//
//  1. GET /fapi/v1/exchangeInfo   — tradable USDT perpetual universe (1 call)
//  2. GET /fapi/v1/ticker/24hr    — 24h stats for every symbol (1 call)
//  3. GET /fapi/v1/premiumIndex   — mark price + funding for every symbol (1 call)
//  4. GET /fapi/v1/openInterest   — per-symbol, top OICandidateLimit by
//     quote volume only (bounded; sequential through the rate limiter)
//
// Total request count is 3 + OICandidateLimit per refresh, at ≤5 req/s.
func (f *Fetcher) FetchUniverse(ctx context.Context, capturedAt time.Time) ([]SymbolSnapshot, error) {
	var info exchangeInfoResponse
	if err := f.getJSON(ctx, "/fapi/v1/exchangeInfo", &info); err != nil {
		return nil, fmt.Errorf("exchangeInfo: %w", err)
	}
	tradable := make(map[string]bool)
	for _, s := range info.Symbols {
		if s.Status == "TRADING" && s.ContractType == "PERPETUAL" && s.QuoteAsset == "USDT" {
			tradable[s.Symbol] = true
		}
	}

	var tickers []ticker24h
	if err := f.getJSON(ctx, "/fapi/v1/ticker/24hr", &tickers); err != nil {
		return nil, fmt.Errorf("ticker/24hr: %w", err)
	}

	var premiums []premiumIndex
	if err := f.getJSON(ctx, "/fapi/v1/premiumIndex", &premiums); err != nil {
		return nil, fmt.Errorf("premiumIndex: %w", err)
	}
	premiumBySymbol := make(map[string]premiumIndex, len(premiums))
	for _, p := range premiums {
		premiumBySymbol[p.Symbol] = p
	}

	snapshots := make([]SymbolSnapshot, 0, len(tickers))
	for _, t := range tickers {
		if !tradable[t.Symbol] {
			continue
		}
		snap := SymbolSnapshot{
			Symbol:         t.Symbol,
			LastPrice:      parseFloat(t.LastPrice),
			PriceChangePct: parseFloat(t.PriceChangePercent),
			QuoteVolume:    parseFloat(t.QuoteVolume),
			Volume:         parseFloat(t.Volume),
			HighPrice:      parseFloat(t.HighPrice),
			LowPrice:       parseFloat(t.LowPrice),
			CapturedAt:     capturedAt,
		}
		if p, ok := premiumBySymbol[t.Symbol]; ok {
			snap.MarkPrice = parseFloat(p.MarkPrice)
			snap.FundingRate = parseFloat(p.LastFundingRate)
		}
		snapshots = append(snapshots, snap)
	}

	// Open interest is a per-symbol endpoint; sample only the most liquid
	// candidates so a refresh stays at 3 + OICandidateLimit requests.
	byVolume := make([]int, len(snapshots))
	for i := range snapshots {
		byVolume[i] = i
	}
	sort.Slice(byVolume, func(a, b int) bool {
		return snapshots[byVolume[a]].QuoteVolume > snapshots[byVolume[b]].QuoteVolume
	})
	limit := f.OICandidateLimit
	if limit > len(byVolume) {
		limit = len(byVolume)
	}
	for _, idx := range byVolume[:limit] {
		snap := &snapshots[idx]
		var oi openInterestResponse
		if err := f.getJSON(ctx, "/fapi/v1/openInterest?symbol="+snap.Symbol, &oi); err != nil {
			// One symbol's OI failing must not sink the whole batch.
			continue
		}
		v := parseFloat(oi.OpenInterest)
		snap.OpenInterest = &v
		mark := snap.MarkPrice
		if mark <= 0 {
			mark = snap.LastPrice
		}
		val := v * mark
		snap.OpenInterestVal = &val
	}

	sort.Slice(snapshots, func(i, j int) bool { return snapshots[i].Symbol < snapshots[j].Symbol })
	return snapshots, nil
}
