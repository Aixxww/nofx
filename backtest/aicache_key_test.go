package backtest

import (
	"testing"

	"nofx/kernel"
	"nofx/market"
)

// TestCacheKeyIgnoresPositionUpdateTime is the P27 regression test
// for the replay-cache defect found by the local E2E: the cache key
// must be a pure function of replay state, so two contexts that
// differ only in a position's wall-clock UpdateTime hash identically
// — while a genuine state change (quantity) still changes the key.
func TestCacheKeyIgnoresPositionUpdateTime(t *testing.T) {
	mkCtx := func(updateTime int64, qty float64) *kernel.Context {
		return &kernel.Context{
			CurrentTime: "2025-11-11 00:15:00 UTC",
			Account: kernel.AccountInfo{
				TotalEquity: 9997.5, AvailableBalance: 4997.5,
				MarginUsed: 5000, MarginUsedPct: 50.0, PositionCount: 1,
			},
			Positions: []kernel.PositionInfo{{
				Symbol: "BTCUSDT", Side: "long",
				EntryPrice: 105009.8, MarkPrice: 105050.2,
				Quantity: qty, Leverage: 1,
				MarginUsed: 5000, UpdateTime: updateTime,
			}},
			CandidateCoins: []kernel.CandidateCoin{{Symbol: "BTCUSDT", Sources: []string{"backtest"}}},
			MarketDataMap:  map[string]*market.Data{"BTCUSDT": {Symbol: "BTCUSDT", CurrentPrice: 105050.2}},
			RuntimeMinutes: 15,
			CallCount:      2,
		}
	}

	k1, err := computeCacheKey(mkCtx(1796529635339, 0.0476), "", 1762849799999, "id-a")
	if err != nil {
		t.Fatal(err)
	}
	k2, err := computeCacheKey(mkCtx(1796529691072, 0.0476), "", 1762849799999, "id-a")
	if err != nil {
		t.Fatal(err)
	}
	if k1 != k2 {
		t.Errorf("keys differ across UpdateTime values:\n%s\n%s", k1, k2)
	}

	k3, err := computeCacheKey(mkCtx(1796529635339, 0.0952), "", 1762849799999, "id-a")
	if err != nil {
		t.Fatal(err)
	}
	if k3 == k1 {
		t.Error("key did not change when position quantity changed")
	}
}
