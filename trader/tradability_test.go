package trader

import (
	"context"
	"errors"
	"testing"

	"nofx/kernel"
)

// stubTradableLister replaces one exchange's lister for the duration of
// a test and clears any cached listing for that exchange (before and
// after), so the stub is always what the filter sees.
func stubTradableLister(t *testing.T, exchange string, lister tradableLister) {
	t.Helper()
	original := tradableListers[exchange]
	tradableListers[exchange] = lister
	clearTradableCache := func() {
		tradableCacheMu.Lock()
		delete(tradableCache, exchange)
		tradableCacheMu.Unlock()
	}
	clearTradableCache()
	t.Cleanup(func() {
		tradableListers[exchange] = original
		clearTradableCache()
	})
}

func TestFilterTradableCandidates(t *testing.T) {
	coins := []kernel.CandidateCoin{
		{Symbol: "BTCUSDT"},
		{Symbol: "xyz:SP500"},
		{Symbol: "ETHUSDT"},
	}
	tradable := map[string]bool{"BTCUSDT": true, "ETHUSDT": true}

	kept, excluded := filterTradableCandidates(coins, tradable)

	if len(kept) != 2 || kept[0].Symbol != "BTCUSDT" || kept[1].Symbol != "ETHUSDT" {
		t.Fatalf("kept = %v, want [BTCUSDT ETHUSDT]", kept)
	}
	if len(excluded) != 1 || excluded[0].Symbol != "xyz:SP500" {
		t.Fatalf("excluded = %v, want [xyz:SP500]", excluded)
	}
}

// The P22 acceptance case: a Binance trader fed a mixed universe
// (a Binance-listed crypto symbol plus a Hyperliquid xyz asset) must
// end up with only the tradable candidate reaching the decision call —
// applyTradabilityFilter is exactly what buildTradingContext applies
// to the candidate list before the context (and thus the LLM call) is
// built.
func TestBinanceTraderMixedUniverse(t *testing.T) {
	stubTradableLister(t, "binance", func(ctx context.Context) (map[string]bool, error) {
		return map[string]bool{"BTCUSDT": true, "ETHUSDT": true}, nil
	})

	at := &AutoTrader{name: "P22 Binance Test", exchange: "binance"}
	coins := []kernel.CandidateCoin{
		{Symbol: "BTCUSDT", Sources: []string{"hyper_main"}},
		{Symbol: "xyz:SP500", Sources: []string{"hyper_rank_stock_gainers"}},
	}

	got := at.applyTradabilityFilter(coins)

	if len(got) != 1 || got[0].Symbol != "BTCUSDT" {
		t.Fatalf("applyTradabilityFilter = %v, want only BTCUSDT", got)
	}
}

func TestTradabilityFilterFailsOpenOnListerError(t *testing.T) {
	stubTradableLister(t, "binance", func(ctx context.Context) (map[string]bool, error) {
		return nil, errors.New("listing endpoint down")
	})

	at := &AutoTrader{name: "P22 FailOpen Test", exchange: "binance"}
	coins := []kernel.CandidateCoin{
		{Symbol: "BTCUSDT"},
		{Symbol: "xyz:SP500"},
	}

	got := at.applyTradabilityFilter(coins)
	if len(got) != len(coins) {
		t.Fatalf("fail-open violated: got %v, want all %v", got, coins)
	}
}

func TestTradabilityFilterUnknownExchangeKeepsAll(t *testing.T) {
	at := &AutoTrader{name: "P22 Unknown Test", exchange: "gate"}
	coins := []kernel.CandidateCoin{{Symbol: "BTCUSDT"}, {Symbol: "xyz:SP500"}}
	if got := at.applyTradabilityFilter(coins); len(got) != len(coins) {
		t.Fatalf("unknown exchange: got %v, want all candidates kept", got)
	}
}

func TestOKXInstIDToGeneric(t *testing.T) {
	cases := map[string]string{
		"BTC-USDT-SWAP":  "BTCUSDT",
		"ETH-USDT-SWAP":  "ETHUSDT",
		"DOGE-USDT-SWAP": "DOGEUSDT",
		"BTC":            "BTC",
	}
	for in, want := range cases {
		if got := okxInstIDToGeneric(in); got != want {
			t.Errorf("okxInstIDToGeneric(%q) = %q, want %q", in, got, want)
		}
	}
}
