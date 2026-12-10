package kernel

import (
	"fmt"
	"nofx/market"
	"nofx/store"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchMarketDataWithStrategyConcurrent(t *testing.T) {
	orig := fetchMarketDataFunc
	defer func() { fetchMarketDataFunc = orig }()

	var active int32
	var maxSeen int32

	fetchMarketDataFunc = func(symbol string, timeframes []string, primary string, count int, tfCounts map[string]int, exchange string) (*market.Data, error) {
		cur := atomic.AddInt32(&active, 1)
		for {
			prev := atomic.LoadInt32(&maxSeen)
			if cur <= prev || atomic.CompareAndSwapInt32(&maxSeen, prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		atomic.AddInt32(&active, -1)

		switch symbol {
		case "FAILUSDT":
			return nil, fmt.Errorf("simulated upstream timeout")
		case "LOWOIUSDT":
			return &market.Data{
				Symbol:       symbol,
				CurrentPrice: 1.0,
				OpenInterest: &market.OIData{Latest: 1_000_000}, // $1M < $5M default floor
			}, nil
		default:
			return &market.Data{
				Symbol:       symbol,
				CurrentPrice: 100.0,
				OpenInterest: &market.OIData{Latest: 200_000}, // $20M >= $5M
			}, nil
		}
	}

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	engine := NewStrategyEngine(&cfg)

	ctx := &Context{
		Positions: []PositionInfo{
			{Symbol: "POSUSDT", Side: "long"},
		},
		CandidateCoins: []CandidateCoin{
			{Symbol: "AUSDT"},
			{Symbol: "BUSDT"},
			{Symbol: "CUSDT"},
			{Symbol: "DUSDT"},
			{Symbol: "FAILUSDT"},
			{Symbol: "LOWOIUSDT"},
		},
	}

	if err := fetchMarketDataWithStrategy(ctx, engine); err != nil {
		t.Fatalf("fetchMarketDataWithStrategy error: %v", err)
	}

	if got := atomic.LoadInt32(&maxSeen); got < 2 {
		t.Fatalf("expected concurrent fetches (maxSeen >= 2), got %d", got)
	}
	if got := atomic.LoadInt32(&maxSeen); got > maxConcurrentMarketFetches {
		t.Fatalf("concurrency exceeded bound %d: got %d", maxConcurrentMarketFetches, got)
	}
	if _, ok := ctx.MarketDataMap["POSUSDT"]; !ok {
		t.Fatal("expected position symbol POSUSDT in MarketDataMap")
	}
	for _, sym := range []string{"AUSDT", "BUSDT", "CUSDT", "DUSDT"} {
		if _, ok := ctx.MarketDataMap[sym]; !ok {
			t.Fatalf("expected candidate %s in MarketDataMap", sym)
		}
	}
	if ctx.CandidateDrops["FAILUSDT"] != "market_data_fetch_failed" {
		t.Fatalf("FAILUSDT drop = %q, want market_data_fetch_failed", ctx.CandidateDrops["FAILUSDT"])
	}
	if ctx.CandidateDrops["LOWOIUSDT"] != "oi_below_threshold" {
		t.Fatalf("LOWOIUSDT drop = %q, want oi_below_threshold", ctx.CandidateDrops["LOWOIUSDT"])
	}
}

func TestValidateDecisionCapturesRefPriceAndATR(t *testing.T) {
	d := Decision{
		Symbol:          "SOLUSDT",
		Action:          "open_long",
		Leverage:        5,
		PositionSizeUSD: 200,
		StopLoss:        96,
		TakeProfit:      108,
		Confidence:      82,
		Reasoning:       "test",
	}
	gates := decisionGateParams{
		minPositionSize: 10,
		priceOf:         func(string) (float64, bool) { return 100.0, true },
		checksOf: func(string) *primaryChecks {
			return &primaryChecks{OK: true, ATR14: 2.5, SwingLow: 95, SwingHigh: 110}
		},
	}
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("validateDecision error: %v", err)
	}
	if d.DecisionRefPrice != 100.0 {
		t.Fatalf("DecisionRefPrice = %v, want 100.0", d.DecisionRefPrice)
	}
	if d.DecisionATR14 != 2.5 {
		t.Fatalf("DecisionATR14 = %v, want 2.5", d.DecisionATR14)
	}
}
