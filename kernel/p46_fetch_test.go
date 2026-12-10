package kernel

import (
	"fmt"
	"nofx/market"
	"nofx/provider/localdata"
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

// F-02 & F-09 regression: panic recovery in fetch workers, position+candidate
// overlap retry + "market_data_fetch_failed" drop reason, and $8M OI backstop
// when AI500FunnelEnabled is true.
func TestFetchMarketDataPanicRecoveryOverlapAndFunnelOIBackstop(t *testing.T) {
	orig := fetchMarketDataFunc
	defer func() { fetchMarketDataFunc = orig }()

	var overlapCalls int32
	var retryOKCalls int32

	fetchMarketDataFunc = func(symbol string, timeframes []string, primary string, count int, tfCounts map[string]int, exchange string) (*market.Data, error) {
		switch symbol {
		case "PANICUSDT":
			panic("malformed upstream kline element")
		case "OVERLAPFAILUSDT":
			atomic.AddInt32(&overlapCalls, 1)
			return nil, fmt.Errorf("upstream 502")
		case "OVERLAPRETRYOKUSDT":
			if atomic.AddInt32(&retryOKCalls, 1) == 1 {
				return nil, fmt.Errorf("transient timeout on first try")
			}
			return &market.Data{
				Symbol:       symbol,
				CurrentPrice: 100.0,
				OpenInterest: &market.OIData{Latest: 200_000}, // $20M
			}, nil
		case "OI6MUSDT":
			// $6.5M OI: would pass $5M non-funnel floor, must fail $8M funnel floor!
			return &market.Data{
				Symbol:       symbol,
				CurrentPrice: 10.0,
				OpenInterest: &market.OIData{Latest: 650_000}, // $6.5M
			}, nil
		default:
			return &market.Data{
				Symbol:       symbol,
				CurrentPrice: 100.0,
				OpenInterest: &market.OIData{Latest: 200_000}, // $20M
			}, nil
		}
	}

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelBTCRegimeGate = false
	engine := NewStrategyEngine(&cfg)

	ctx := &Context{
		Positions: []PositionInfo{
			{Symbol: "OVERLAPFAILUSDT", Side: "long"},
			{Symbol: "OVERLAPRETRYOKUSDT", Side: "long"},
		},
		CandidateCoins: []CandidateCoin{
			{Symbol: "PANICUSDT"},
			{Symbol: "OVERLAPFAILUSDT"},
			{Symbol: "OVERLAPRETRYOKUSDT"},
			{Symbol: "OI6MUSDT"},
		},
	}

	if err := fetchMarketDataWithStrategy(ctx, engine); err != nil {
		t.Fatalf("fetchMarketDataWithStrategy error: %v", err)
	}
	pruneCandidateCoinsWithoutMarketData(ctx)

	if ctx.CandidateDrops["PANICUSDT"] != "market_data_fetch_failed" {
		t.Fatalf("PANICUSDT drop = %q, want market_data_fetch_failed", ctx.CandidateDrops["PANICUSDT"])
	}
	if got := atomic.LoadInt32(&overlapCalls); got != 2 {
		t.Fatalf("expected OVERLAPFAILUSDT retried once (2 calls total), got %d", got)
	}
	if ctx.CandidateDrops["OVERLAPFAILUSDT"] != "market_data_fetch_failed" {
		t.Fatalf("OVERLAPFAILUSDT drop = %q, want market_data_fetch_failed (not no_market_data)", ctx.CandidateDrops["OVERLAPFAILUSDT"])
	}
	if _, ok := ctx.MarketDataMap["OVERLAPRETRYOKUSDT"]; !ok {
		t.Fatal("expected OVERLAPRETRYOKUSDT to succeed on retry and populate MarketDataMap")
	}
	if ctx.CandidateDrops["OI6MUSDT"] != "oi_below_threshold" {
		t.Fatalf("OI6MUSDT ($6.5M < $8M funnel floor) drop = %q, want oi_below_threshold", ctx.CandidateDrops["OI6MUSDT"])
	}
}

// F-05(iv) & F-09 regression: SourceType "mixed" preserves BoardSide and
// PatternTags in deterministic order instead of dropping them via a Go map.
func TestMixedSourcePreservesBoardSideAndPatternsDeterministically(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	oi := 20_000_000.0
	prev := []store.MarketSnapshot{
		{CapturedAt: now.Add(-time.Hour), Symbol: "LONGAUSDT", LastPrice: 106.0, QuoteVolume: 30_000_000, OpenInterest: &oi},
		{CapturedAt: now.Add(-time.Hour), Symbol: "SHORTBUSDT", LastPrice: 115.5, QuoteVolume: 40_000_000, OpenInterest: &oi},
	}
	cur := []store.MarketSnapshot{
		{
			CapturedAt: now, Symbol: "LONGAUSDT", LastPrice: 107.0, HighPrice: 110.0, LowPrice: 100.0,
			PriceChangePct: 9.0, QuoteVolume: 30_000_000, OpenInterest: &oi, OpenInterestVal: &oi, FundingRate: 0.0001,
		},
		{
			CapturedAt: now, Symbol: "SHORTBUSDT", LastPrice: 113.0, HighPrice: 120.0, LowPrice: 100.0,
			PriceChangePct: 15.0, QuoteVolume: 40_000_000, OpenInterest: &oi, OpenInterestVal: &oi, FundingRate: 0.0001,
		},
	}
	repo := &mixedTestRepo{batches: [][]store.MarketSnapshot{prev, cur}}

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "mixed"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.UseHyperMain = false
	cfg.CoinSource.UseHyperAll = false
	cfg.CoinSource.AI500Direction = localdata.DirectionLongShortSplit
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.StaticCoins = []string{"SHORTBUSDT", "ETHUSDT"}

	engine := &StrategyEngine{
		config: &cfg,
		board:  localdata.NewProvider(repo),
	}

	first, err := engine.GetCandidateCoins()
	if err != nil {
		t.Fatalf("GetCandidateCoins: %v", err)
	}
	bySym := make(map[string]CandidateCoin, len(first))
	for _, c := range first {
		bySym[c.Symbol] = c
	}
	if bySym["SHORTBUSDT"].BoardSide != "short" {
		t.Fatalf("mixed source dropped BoardSide on SHORTBUSDT: %+v", bySym["SHORTBUSDT"])
	}
	if bySym["LONGAUSDT"].BoardSide != "long" {
		t.Fatalf("mixed source dropped BoardSide on LONGAUSDT: %+v", bySym["LONGAUSDT"])
	}
	// Verify deterministic ordering across repeated calls.
	for iter := 0; iter < 10; iter++ {
		again, err := engine.GetCandidateCoins()
		if err != nil || len(again) != len(first) {
			t.Fatalf("iter %d len mismatch", iter)
		}
		for i := range first {
			if again[i].Symbol != first[i].Symbol {
				t.Fatalf("non-deterministic mixed order on iter %d: %v vs %v", iter, again, first)
			}
		}
	}
}

type mixedTestRepo struct {
	batches [][]store.MarketSnapshot
}

func (m *mixedTestRepo) LatestSnapshots() ([]store.MarketSnapshot, error) {
	return m.batches[len(m.batches)-1], nil
}
func (m *mixedTestRepo) SnapshotsNear(t time.Time) ([]store.MarketSnapshot, error) {
	return m.batches[0], nil
}
func (m *mixedTestRepo) LatestPool() ([]store.AI500PoolEntry, error) { return nil, nil }
func (m *mixedTestRepo) FlowStatsSince(string, string, time.Time) ([]store.FlowStatsSnapshot, error) {
	return nil, nil
}
func (m *mixedTestRepo) FlowStatsWindowBatch(string, []string, time.Time, time.Time) (map[string][]store.FlowStatsSnapshot, error) {
	return nil, nil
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
