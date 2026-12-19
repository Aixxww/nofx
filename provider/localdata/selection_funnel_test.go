package localdata

import (
	"nofx/store"
	"testing"
	"time"
)

func floatPtr(v float64) *float64 { return &v }

func TestSelectFromSnapshotsFunnelStage1(t *testing.T) {
	snaps := []SymbolSnapshot{
		// GOOD_LONG: 24h +8%, 1h +1.2%, CLV 0.72, $25M vol, $15M OI, healthy funding
		{
			Symbol: "GOODLONGUSDT", LastPrice: 107.2, HighPrice: 110.0, LowPrice: 100.0,
			PriceChangePct: 8.0, QuoteVolume: 25_000_000, OpenInterestVal: floatPtr(15_000_000),
			FundingRate: 0.0001,
		},
		// EXHAUSTED_PUMP: 24h +28% (>18% cap) & CLV 0.96 -> must be dropped
		{
			Symbol: "PUMPUSDT", LastPrice: 129.6, HighPrice: 130.0, LowPrice: 100.0,
			PriceChangePct: 28.0, QuoteVolume: 40_000_000, OpenInterestVal: floatPtr(20_000_000),
			FundingRate: 0.0001,
		},
		// LOW_VOL: $6M quote volume (<$10M funnel floor) -> must be dropped
		{
			Symbol: "LOWVOLUSDT", LastPrice: 107.0, HighPrice: 110.0, LowPrice: 100.0,
			PriceChangePct: 7.0, QuoteVolume: 6_000_000, OpenInterestVal: floatPtr(10_000_000),
			FundingRate: 0.0001,
		},
		// DIST_TRAP_LONG: passes price/CLV, but CoinFlow shows negative 1h net + negative CVD slope -> dropped
		{
			Symbol: "DISTTRAPUSDT", LastPrice: 107.0, HighPrice: 110.0, LowPrice: 100.0,
			PriceChangePct: 9.0, QuoteVolume: 30_000_000, OpenInterestVal: floatPtr(15_000_000),
			FundingRate: 0.0001,
		},
		// GOOD_SHORT: 24h -8%, 1h -1.2%, CLV 0.25 -> passes short funnel
		{
			Symbol: "GOODSHORTUSDT", LastPrice: 92.5, HighPrice: 100.0, LowPrice: 90.0,
			PriceChangePct: -8.0, QuoteVolume: 22_000_000, OpenInterestVal: floatPtr(12_000_000),
			FundingRate: -0.0001,
		},
		// DIST_SHORT: exhausted rally 24h +15%, rolling over 1h -2.1%, CLV 0.65 -> passes distribution short
		{
			Symbol: "DISTSHORTUSDT", LastPrice: 113.0, HighPrice: 120.0, LowPrice: 100.0,
			PriceChangePct: 15.0, QuoteVolume: 35_000_000, OpenInterestVal: floatPtr(18_000_000),
			FundingRate: 0.0002,
		},
	}

	p1h := map[string]float64{
		"GOODLONGUSDT":  1.2,
		"PUMPUSDT":      5.0,
		"LOWVOLUSDT":    1.0,
		"DISTTRAPUSDT":  1.5,
		"GOODSHORTUSDT": -1.2,
		"DISTSHORTUSDT": -2.1,
	}
	oi1h := map[string]float64{
		"GOODLONGUSDT":  2.0,
		"PUMPUSDT":      4.0,
		"LOWVOLUSDT":    2.0,
		"DISTTRAPUSDT":  2.0,
		"GOODSHORTUSDT": 1.0,
		"DISTSHORTUSDT": -1.0,
	}
	flows := map[string]*flowHint{
		"GOODLONGUSDT": {Has1hNet: true, Net1h: 500_000, HasSlope: true, Slope: 120_000},
		"DISTTRAPUSDT": {Has1hNet: true, Net1h: -400_000, HasSlope: true, Slope: -80_000},
	}

	got := selectFromSnapshotsWithFlow(snaps, p1h, oi1h, flows, SelectionParams{
		Direction:  DirectionLongShortSplit,
		FunnelMode: true,
	}, 10)

	sides := make(map[string]string, len(got))
	for _, c := range got {
		sides[c.Symbol] = c.Side
	}

	if sides["GOODLONGUSDT"] != "long" {
		t.Fatalf("expected GOODLONGUSDT on long side, got %+v", sides)
	}
	if _, exists := sides["PUMPUSDT"]; exists {
		t.Fatalf("expected PUMPUSDT dropped by momentum/CLV corridor, got %+v", sides)
	}
	if _, exists := sides["LOWVOLUSDT"]; exists {
		t.Fatalf("expected LOWVOLUSDT dropped by $10M quote volume floor, got %+v", sides)
	}
	if _, exists := sides["DISTTRAPUSDT"]; exists {
		t.Fatalf("expected DISTTRAPUSDT dropped by CoinFlow distribution trap, got %+v", sides)
	}
	if sides["GOODSHORTUSDT"] != "short" {
		t.Fatalf("expected GOODSHORTUSDT on short side, got %+v", sides)
	}
	if sides["DISTSHORTUSDT"] != "short" {
		t.Fatalf("expected DISTSHORTUSDT on short side (exhausted rally rollover), got %+v", sides)
	}

	// P46 F-05: unset ("") and "both" directions must NOT inject [board: short]
	// candidates when the strategy did not request long_short_split.
	for _, dir := range []string{"", DirectionBoth, DirectionLongOnly} {
		gotDefaultDir := selectFromSnapshotsWithFlow(snaps, p1h, oi1h, flows, SelectionParams{
			Direction:  dir,
			FunnelMode: true,
		}, 10)
		if len(gotDefaultDir) == 0 {
			t.Fatalf("direction %q returned 0 long candidates", dir)
		}
		for _, c := range gotDefaultDir {
			if c.Side != "long" {
				t.Fatalf("direction %q unexpectedly injected side %q (%s): %+v", dir, c.Side, c.Symbol, gotDefaultDir)
			}
		}
	}
}

func TestSelectionParamsIsDefaultIncludesFunnelMode(t *testing.T) {
	if !(SelectionParams{}).IsDefault() {
		t.Fatal("zero SelectionParams must be default")
	}
	if (SelectionParams{FunnelMode: true}).IsDefault() {
		t.Fatal("SelectionParams with FunnelMode=true must not report IsDefault")
	}
}

// Regression Test #3a (F-04): 12 textbook pullback coins under production's
// stage1-config-export.json flags with FunnelMode=true must NOT return 0.
func TestRegressionFunnelFullUniversePercentilesPreservePullbacks(t *testing.T) {
	var snaps []SymbolSnapshot
	p1h := make(map[string]float64)
	oi1h := make(map[string]float64)

	// 3 true top gainers (+32%..+42%)
	for i, g := range []float64{42.0, 36.0, 32.0} {
		sym := "TOPGAIN" + string(rune('A'+i)) + "USDT"
		snaps = append(snaps, SymbolSnapshot{
			Symbol: sym, LastPrice: 138, HighPrice: 140, LowPrice: 100,
			PriceChangePct: g, QuoteVolume: 50_000_000, OpenInterestVal: floatPtr(25_000_000),
			FundingRate: 0.0006,
		})
		p1h[sym] = 5.0
		oi1h[sym] = 8.0
	}

	// 12 textbook pullback coins: 24h +5%..+16%, 1h -0.8%, CLV 0.70, $25M vol, $15M OI, +3% 1h OI
	for i := 0; i < 12; i++ {
		sym := "PULLBACK" + string(rune('A'+i)) + "USDT"
		snaps = append(snaps, SymbolSnapshot{
			Symbol: sym, LastPrice: 107.0, HighPrice: 110.0, LowPrice: 100.0,
			PriceChangePct: 5.0 + float64(i), QuoteVolume: 25_000_000, OpenInterestVal: floatPtr(15_000_000),
			FundingRate: 0.0001,
		})
		p1h[sym] = -0.8
		oi1h[sym] = 3.0
	}

	// 60 background market coins (-6%..+2.85%)
	for i := 0; i < 60; i++ {
		sym := "MKT" + string(rune('A'+(i/26))) + string(rune('A'+(i%26))) + "USDT"
		snaps = append(snaps, SymbolSnapshot{
			Symbol: sym, LastPrice: 100.0, HighPrice: 103.0, LowPrice: 97.0,
			PriceChangePct: -6.0 + float64(i)*0.15, QuoteVolume: 18_000_000, OpenInterestVal: floatPtr(12_000_000),
			FundingRate: 0.0001,
		})
		p1h[sym] = -0.4
		oi1h[sym] = 0.0
	}

	params := SelectionParams{
		Direction:         DirectionLongOnly,
		IncludePatterns:   []string{PatternTrendContinuation, PatternStrongBreakout},
		ExcludeTopGainer:  true,
		ExcludeOverheated: true,
		Tiered:            true,
		FunnelMode:        true,
	}
	got := SelectFromSnapshots(snaps, p1h, oi1h, params, 35)
	if len(got) == 0 {
		t.Fatal("expected non-zero pullback survivors under production flags, got 0")
	}
	for _, c := range got {
		for _, tag := range c.Tags {
			if tag == PatternTopGainer || tag == PatternOverheated {
				t.Fatalf("healthy pullback %s falsely tagged %q: %+v", c.Symbol, tag, c.Tags)
			}
		}
	}
}

// Regression Test #4 (F-05(i)): When more short candidates qualify than the
// short quota, the highest-quality distribution short is selected first (not
// the most oversold illiquid coins).
func TestRegressionFunnelShortRankingSelectsBestDistributionShort(t *testing.T) {
	snaps := []SymbolSnapshot{
		// 2 long candidates
		{
			Symbol: "LONGAUSDT", LastPrice: 107.0, HighPrice: 110.0, LowPrice: 100.0,
			PriceChangePct: 10.0, QuoteVolume: 40_000_000, OpenInterestVal: floatPtr(20_000_000),
			FundingRate: 0.0001,
		},
		{
			Symbol: "LONGBUSDT", LastPrice: 106.5, HighPrice: 110.0, LowPrice: 100.0,
			PriceChangePct: 8.0, QuoteVolume: 30_000_000, OpenInterestVal: floatPtr(15_000_000),
			FundingRate: 0.0001,
		},
		// High-quality distribution short: +16% 24h, -2.5% 1h rollover, $90M vol, active range
		{
			Symbol: "BESTDISTSHORTUSDT", LastPrice: 112.0, HighPrice: 120.0, LowPrice: 100.0,
			PriceChangePct: 16.0, QuoteVolume: 90_000_000, OpenInterestVal: floatPtr(35_000_000),
			FundingRate: 0.0002,
		},
		// Healthy mid-corridor liquid downtrend short: -8% 24h, -1.9% 1h, $55M vol
		{
			Symbol: "GOODDOWNSHORTUSDT", LastPrice: 92.5, HighPrice: 100.0, LowPrice: 90.0,
			PriceChangePct: -8.0, QuoteVolume: 55_000_000, OpenInterestVal: floatPtr(22_000_000),
			FundingRate: -0.0001,
		},
		// 3 deeply oversold, low-liquidity, low-volatility shorts (-17.5%..-17.9%, $10.5M vol)
		{
			Symbol: "OVERSOLD1USDT", LastPrice: 82.4, HighPrice: 84.0, LowPrice: 82.0,
			PriceChangePct: -17.9, QuoteVolume: 10_500_000, OpenInterestVal: floatPtr(8_500_000),
			FundingRate: -0.0001,
		},
		{
			Symbol: "OVERSOLD2USDT", LastPrice: 82.6, HighPrice: 84.2, LowPrice: 82.2,
			PriceChangePct: -17.7, QuoteVolume: 10_800_000, OpenInterestVal: floatPtr(8_600_000),
			FundingRate: -0.0001,
		},
		{
			Symbol: "OVERSOLD3USDT", LastPrice: 82.8, HighPrice: 84.4, LowPrice: 82.4,
			PriceChangePct: -17.5, QuoteVolume: 11_000_000, OpenInterestVal: floatPtr(8_700_000),
			FundingRate: -0.0001,
		},
	}
	p1h := map[string]float64{
		"LONGAUSDT":         1.2,
		"LONGBUSDT":         0.8,
		"BESTDISTSHORTUSDT": -2.5,
		"GOODDOWNSHORTUSDT": -1.9,
		"OVERSOLD1USDT":     -0.2,
		"OVERSOLD2USDT":     -0.3,
		"OVERSOLD3USDT":     -0.4,
	}
	oi1h := map[string]float64{
		"LONGAUSDT":         3.0,
		"LONGBUSDT":         2.0,
		"BESTDISTSHORTUSDT": -3.0,
		"GOODDOWNSHORTUSDT": 2.5,
		"OVERSOLD1USDT":     -4.0,
		"OVERSOLD2USDT":     -3.5,
		"OVERSOLD3USDT":     -3.2,
	}

	// limit=4 under DirectionLongShortSplit => longN=2, shortN=2 (out of 5 qualifying shorts).
	got := selectFromSnapshotsWithFlow(snaps, p1h, oi1h, nil, SelectionParams{
		Direction:  DirectionLongShortSplit,
		FunnelMode: true,
	}, 4)

	var shortSyms []string
	for _, c := range got {
		if c.Side == "short" {
			shortSyms = append(shortSyms, c.Symbol)
		}
	}
	if len(shortSyms) != 2 {
		t.Fatalf("expected 2 shorts selected, got %v (full=%+v)", shortSyms, got)
	}
	if shortSyms[0] != "BESTDISTSHORTUSDT" {
		t.Fatalf("expected BESTDISTSHORTUSDT ranked #1 on short board, got %v", shortSyms)
	}
	for _, s := range shortSyms {
		if s == "OVERSOLD1USDT" || s == "OVERSOLD2USDT" || s == "OVERSOLD3USDT" {
			t.Fatalf("oversold illiquid coin %s selected ahead of high-quality shorts: %v", s, shortSyms)
		}
	}
}

// Regression Test #5 (F-06): SelectAI500Coins flow window excludes rows after
// roundAt (no lookahead), computes true trailing-1h CVD slope rather than 6h
// average, and exempts symbols whose newest flow row is >30m stale.
func TestRegressionFlowWindowUpperBoundTrue1hSlopeAndStaleExemption(t *testing.T) {
	roundAt := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	prevAt := roundAt.Add(-time.Hour)
	oi := 20_000_000.0

	mkSnap := func(at time.Time, sym string, price float64) store.MarketSnapshot {
		return store.MarketSnapshot{
			CapturedAt: at, Symbol: sym, LastPrice: price,
			HighPrice: 110.0, LowPrice: 100.0, PriceChangePct: 9.0,
			QuoteVolume: 30_000_000, OpenInterest: &oi, OpenInterestVal: &oi,
			FundingRate: 0.0001,
		}
	}

	prevBatch := []store.MarketSnapshot{
		mkSnap(prevAt, "LOOKAHEADUSDT", 106.0),
		mkSnap(prevAt, "STALEFLOWUSDT", 106.0),
	}
	curBatch := []store.MarketSnapshot{
		mkSnap(roundAt, "LOOKAHEADUSDT", 107.0),
		mkSnap(roundAt, "STALEFLOWUSDT", 107.0),
	}

	// LOOKAHEADUSDT:
	// - Old rows [roundAt-5h .. roundAt-2h]: huge positive CVD jump (0 -> +5,000,000)
	// - Trailing 1h [roundAt-1h .. roundAt]: negative net flow (-300k, -300k) and
	//   CVD dropping from +5,000,000 (at roundAt-1h) to +4,400,000 (at roundAt) -> distribution trap!
	// - Future rows after roundAt (roundAt+5m, roundAt+10m): massive +10,000,000 buy burst
	//   that would flip both 1h net flow and CVD slope positive if lookahead occurred!
	// STALEFLOWUSDT:
	// - Negative flow rows ONLY at roundAt-95m and roundAt-45m (>30m stale vs roundAt) -> must be EXEMPT!
	flowRows := []store.FlowStatsSnapshot{
		{Exchange: "binance", Symbol: "LOOKAHEADUSDT", Ts: roundAt.Add(-5 * time.Hour).Unix(), NetFlowQuote: floatPtr(1_000_000), CVDQuote: floatPtr(0)},
		{Exchange: "binance", Symbol: "LOOKAHEADUSDT", Ts: roundAt.Add(-2 * time.Hour).Unix(), NetFlowQuote: floatPtr(4_000_000), CVDQuote: floatPtr(5_000_000)},
		{Exchange: "binance", Symbol: "LOOKAHEADUSDT", Ts: roundAt.Add(-60 * time.Minute).Unix(), NetFlowQuote: floatPtr(0), CVDQuote: floatPtr(5_000_000)},
		{Exchange: "binance", Symbol: "LOOKAHEADUSDT", Ts: roundAt.Add(-30 * time.Minute).Unix(), NetFlowQuote: floatPtr(-300_000), CVDQuote: floatPtr(4_700_000)},
		{Exchange: "binance", Symbol: "LOOKAHEADUSDT", Ts: roundAt.Unix(), NetFlowQuote: floatPtr(-300_000), CVDQuote: floatPtr(4_400_000)},
		// Future lookahead rows (must be ignored!):
		{Exchange: "binance", Symbol: "LOOKAHEADUSDT", Ts: roundAt.Add(5 * time.Minute).Unix(), NetFlowQuote: floatPtr(10_000_000), CVDQuote: floatPtr(14_400_000)},
		{Exchange: "binance", Symbol: "LOOKAHEADUSDT", Ts: roundAt.Add(10 * time.Minute).Unix(), NetFlowQuote: floatPtr(10_000_000), CVDQuote: floatPtr(24_400_000)},

		// Stale rows (>30m older than roundAt -> exempt):
		{Exchange: "binance", Symbol: "STALEFLOWUSDT", Ts: roundAt.Add(-95 * time.Minute).Unix(), NetFlowQuote: floatPtr(-500_000), CVDQuote: floatPtr(1_000_000)},
		{Exchange: "binance", Symbol: "STALEFLOWUSDT", Ts: roundAt.Add(-45 * time.Minute).Unix(), NetFlowQuote: floatPtr(-500_000), CVDQuote: floatPtr(500_000)},
	}

	repo := &fakeRepo{
		batches: [][]store.MarketSnapshot{prevBatch, curBatch},
		flow:    flowRows,
	}
	prov := NewProvider(repo)
	prov.nowFunc = func() time.Time { return roundAt }

	selected, err := prov.SelectAI500Coins(SelectionParams{
		Direction:  DirectionLongOnly,
		FunnelMode: true,
	}, 10)
	if err != nil {
		t.Fatalf("SelectAI500Coins: %v", err)
	}

	got := make(map[string]bool, len(selected))
	for _, c := range selected {
		got[c.Symbol] = true
	}
	if got["LOOKAHEADUSDT"] {
		t.Fatalf("LOOKAHEADUSDT should be dropped by trailing-1h negative flow/CVD (future/6h rows leaked!): %+v", selected)
	}
	if !got["STALEFLOWUSDT"] {
		t.Fatalf("STALEFLOWUSDT (>30m stale flow) should be exempted and selected: %+v", selected)
	}
}
