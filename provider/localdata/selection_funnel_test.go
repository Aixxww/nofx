package localdata

import "testing"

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
}

func TestSelectionParamsIsDefaultIncludesFunnelMode(t *testing.T) {
	if !(SelectionParams{}).IsDefault() {
		t.Fatal("zero SelectionParams must be default")
	}
	if (SelectionParams{FunnelMode: true}).IsDefault() {
		t.Fatal("SelectionParams with FunnelMode=true must not report IsDefault")
	}
}
