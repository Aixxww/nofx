package trader

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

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
// bigTradableSet builds a listing of plausible size (above the P26
// plausibility floor) containing the given symbols.
func bigTradableSet(symbols ...string) map[string]bool {
	out := make(map[string]bool, len(symbols)+200)
	for _, s := range symbols {
		out[s] = true
	}
	for i := 0; i < 200; i++ {
		out[fmt.Sprintf("FILLER%03dUSDT", i)] = true
	}
	return out
}

func TestBinanceTraderMixedUniverse(t *testing.T) {
	stubTradableLister(t, "binance", func(ctx context.Context) (map[string]bool, error) {
		return bigTradableSet("BTCUSDT", "ETHUSDT"), nil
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

// P26 M4a: a lister that "succeeds" with an empty or implausibly small
// set must be treated as a failure — the filter fails open and the
// degenerate result is never cached as a listing (pre-P26 it dropped
// every candidate for the full 10-minute success TTL).
func TestTradabilityDegenerateListFailsOpen(t *testing.T) {
	coins := []kernel.CandidateCoin{{Symbol: "BTCUSDT"}, {Symbol: "ETHUSDT"}}

	stubTradableLister(t, "okx", func(ctx context.Context) (map[string]bool, error) {
		return map[string]bool{}, nil // empty success
	})
	at := &AutoTrader{name: "P26 Empty Test", exchange: "okx"}
	if got := at.applyTradabilityFilter(coins); len(got) != len(coins) {
		t.Fatalf("empty listing: got %v, want all candidates kept (fail open)", got)
	}

	stubTradableLister(t, "okx", func(ctx context.Context) (map[string]bool, error) {
		return map[string]bool{"BTCUSDT": true, "ETHUSDT": true, "SOLUSDT": true}, nil // below the floor
	})
	if got := at.applyTradabilityFilter(coins); len(got) != len(coins) {
		t.Fatalf("small listing: got %v, want all candidates kept (fail open)", got)
	}

	// A plausible listing still filters normally.
	stubTradableLister(t, "okx", func(ctx context.Context) (map[string]bool, error) {
		return bigTradableSet("BTCUSDT"), nil
	})
	if got := at.applyTradabilityFilter(coins); len(got) != 1 || got[0].Symbol != "BTCUSDT" {
		t.Fatalf("plausible listing: got %v, want only BTCUSDT", got)
	}
}

// P26 M4c: a lister failure is cached briefly — a second lookup inside
// the failure window must not re-hit the (timing-out) lister — while a
// success is cached for the full TTL as before.
func TestTradabilityFailureCaching(t *testing.T) {
	ctx := context.Background()

	failCalls := 0
	stubTradableLister(t, "binance", func(ctx context.Context) (map[string]bool, error) {
		failCalls++
		return nil, errors.New("listing endpoint down")
	})
	for i := 0; i < 3; i++ {
		if _, err := tradableSymbols(ctx, "binance"); err == nil {
			t.Fatal("expected the lister error to surface")
		}
	}
	if failCalls != 1 {
		t.Fatalf("failure not cached: lister called %d times, want 1", failCalls)
	}

	okCalls := 0
	stubTradableLister(t, "binance", func(ctx context.Context) (map[string]bool, error) {
		okCalls++
		return bigTradableSet("BTCUSDT"), nil
	})
	for i := 0; i < 3; i++ {
		symbols, err := tradableSymbols(ctx, "binance")
		if err != nil || !symbols["BTCUSDT"] {
			t.Fatalf("success path broken: symbols=%v err=%v", symbols, err)
		}
	}
	if okCalls != 1 {
		t.Fatalf("success not cached: lister called %d times, want 1", okCalls)
	}
}

// P26 M4b: callWithContext returns the context error instead of waiting
// for a stuck call, and passes results through when the call is fast.
func TestCallWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := callWithContext(ctx, func() (int, error) {
		time.Sleep(time.Minute)
		return 1, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context: err = %v, want context.Canceled", err)
	}

	v, err := callWithContext(context.Background(), func() (int, error) { return 42, nil })
	if err != nil || v != 42 {
		t.Fatalf("fast call: v=%d err=%v, want 42/nil", v, err)
	}
}
