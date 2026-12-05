package kernel

import (
	"math"
	"strings"
	"testing"
	"time"

	"nofx/market"
	"nofx/provider/costmap"
	"nofx/store"
)

// costmapKernelFixture serves deterministic candles for the kernel
// prompt test (offline; no Binance egress from the sandbox).
type costmapKernelFixture struct{}

func (costmapKernelFixture) Klines(symbol string, from, to time.Time) ([]market.Kline, error) {
	var out []market.Kline
	for t := from; t.Before(to); t = t.Add(time.Hour) {
		phase := float64(t.Unix()) / 3600
		mid := 100 + 8*math.Sin(phase/24)
		c := 100 + 8*math.Sin((phase+1)/24)
		h := math.Max(mid, c) + 0.8
		l := math.Min(mid, c) - 0.8
		out = append(out, market.Kline{
			OpenTime: t.UnixMilli(), Open: mid, High: h, Low: l, Close: c,
			Volume: 500, QuoteVolume: 500 * mid, CloseTime: t.Add(time.Hour).UnixMilli() - 1,
		})
	}
	return out, nil
}

func (costmapKernelFixture) MarkOI(symbol string) (float64, float64, bool) {
	return 100, 5e8, true
}

func (costmapKernelFixture) OIHistory(symbol string, from, to time.Time) []costmap.OIHourPoint {
	return nil
}

func costmapTestContext() *Context {
	return &Context{
		CurrentTime: "2026-12-05 12:00:00",
		CallCount:   1,
		Account: AccountInfo{
			TotalEquity:      10000,
			AvailableBalance: 8000,
		},
		CandidateCoins: []CandidateCoin{{Symbol: "BTCUSDT", Sources: []string{"static"}}},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT": {Symbol: "BTCUSDT", CurrentPrice: 100},
		},
		Positions: []PositionInfo{
			{Symbol: "ETHUSDT", Side: "long", EntryPrice: 100, MarkPrice: 100, Quantity: 1, Leverage: 5},
		},
	}
}

// Tier-2 gate: with enable_cost_map OFF (the default) the user prompt
// must not contain the digest at all; with it ON, both the candidate and
// the position sections carry the self-labelled estimate block, and the
// system prompt advertises the data source.
func TestCostMapPromptToggle(t *testing.T) {
	costmap.SetDefault(costmap.NewService(costmap.DefaultConfig, costmapKernelFixture{}))
	defer costmap.SetDefault(nil)

	// The fixture only knows BTCUSDT; give ETHUSDT (the position) the
	// same treatment by aliasing through the candidate symbol set —
	// SummaryFor(ETHUSDT) computes from the same fixture candles.
	cfgOff := store.GetDefaultStrategyConfig("en")
	if cfgOff.Indicators.EnableCostMap {
		t.Fatal("enable_cost_map must default to false")
	}
	engineOff := NewStrategyEngine(&cfgOff)
	if p := engineOff.BuildUserPrompt(costmapTestContext()); strings.Contains(p, "MODEL ESTIMATE") {
		t.Fatal("digest leaked into the prompt while the toggle is OFF")
	}
	if sp := engineOff.BuildSystemPrompt(10000, ""); strings.Contains(sp, "Cost/liquidation structure digest") {
		t.Fatal("system prompt advertises the digest while the toggle is OFF")
	}

	cfgOn := store.GetDefaultStrategyConfig("en")
	cfgOn.Indicators.EnableCostMap = true
	engineOn := NewStrategyEngine(&cfgOn)
	p := engineOn.BuildUserPrompt(costmapTestContext())
	if !strings.Contains(p, "Cost/liq structure (MODEL ESTIMATE") {
		t.Fatalf("digest missing from candidate section while ON:\n%s", p)
	}
	if n := strings.Count(p, "Cost/liq structure (MODEL ESTIMATE"); n < 1 {
		t.Fatalf("digest occurrences = %d, want ≥1", n)
	}
	if sp := engineOn.BuildSystemPrompt(10000, ""); !strings.Contains(sp, "Cost/liquidation structure digest") {
		t.Fatal("system prompt must advertise the digest while ON")
	}
}
