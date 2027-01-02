package kernel

import (
	"math"
	"testing"

	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
)

func TestFunnelFactorSCountQ1_TableBoundariesAndMissing(t *testing.T) {
	// Helper to set completed 15m candle direction and TBR on market data.
	set15mTBR := func(d *market.Data, tbq float64) {
		bars := d.TimeframeData["15m"].FullKlines
		for i := range bars[:len(bars)-1] {
			bars[i].QuoteVolume = 1_000_000
			bars[i].TakerBuyQuoteVolume = tbq
		}
	}

	// Long: all 5 factors S at exact boundaries (prior 20 bars all 100 -> 150/100 = 1.50).
	longAllS := buildFunnelV2MarketData(
		"LONGSUSDT", 100.0,
		98.5, 2.0, 150, 100, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.2, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.4), f64PtrK(0.2), -0.00001,
	)
	set15mTBR(longAllS, 540_000) // 0.54 -> S
	cLongAllS := CandidateCoin{
		Symbol:    "LONGSUSDT",
		BoardSide: "long",
		FunnelOrigin: &FunnelCandidateMeta{
			Archetype:      localdata.PatternFunnelLong,
			CLV24h:         f64PtrK(0.85),
			Mom24hPct:      5.0,
			Funding8hEquiv: -0.00001,
		},
	}
	if got := funnelFactorSCountQ1(cLongAllS, "long", longAllS); got != 5 {
		t.Fatalf("long all-S boundary count = %d, want 5", got)
	}

	// Long: upper Mom24h boundary (+12.0%) is S; +12.01%, funding 0.0, vol 1.49, clv 0.84, tbr 0.539 are NOT S.
	cLongAllS.FunnelOrigin.Mom24hPct = 12.0
	if got := funnelFactorSCountQ1(cLongAllS, "long", longAllS); got != 5 {
		t.Fatalf("long mom24=+12.0 count = %d, want 5", got)
	}
	longNoneS := buildFunnelV2MarketData(
		"LONGMUSDT", 100.0,
		98.5, 2.0, 149, 100, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.2, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.4), f64PtrK(0.2), 0.0,
	)
	set15mTBR(longNoneS, 539_000)
	cLongNoneS := CandidateCoin{
		Symbol:    "LONGMUSDT",
		BoardSide: "long",
		FunnelOrigin: &FunnelCandidateMeta{
			Archetype:      localdata.PatternFunnelLong,
			CLV24h:         f64PtrK(0.84),
			Mom24hPct:      12.01,
			Funding8hEquiv: 0.0,
		},
	}
	if got := funnelFactorSCountQ1(cLongNoneS, "long", longNoneS); got != 0 {
		t.Fatalf("long non-S boundary count = %d, want 0", got)
	}

	// Long: missing/NaN inputs excluded cleanly.
	cLongMissing := CandidateCoin{
		Symbol:    "LONGMISSUSDT",
		BoardSide: "long",
		FunnelOrigin: &FunnelCandidateMeta{
			CLV24h:          f64PtrK(math.NaN()),
			TakerBuyShare1h: nil,
			Funding8hEquiv:  0,
			Mom24hPct:       0,
		},
	}
	if got := funnelFactorSCountQ1(cLongMissing, "long", nil); got != 0 {
		t.Fatalf("long missing count = %d, want 0", got)
	}

	// Short: all 5 factors S at exact boundaries (vol15=1.5 on a DOWN bar).
	shortAllS := buildFunnelV2MarketData(
		"SHORTSUSDT", 100.0,
		101.5, 2.0, 150, 100, 100, false /*down bar*/, 95.0, 102.5,
		102.0, 104.0, 1.5, 40.0, 100.0,
		103.0, 105.0, 0,
		f64PtrK(0.4), f64PtrK(0.2), 0.0002,
	)
	set15mTBR(shortAllS, 460_000) // 0.46 -> S
	cShortAllS := CandidateCoin{
		Symbol:    "SHORTSUSDT",
		BoardSide: "short",
		FunnelOrigin: &FunnelCandidateMeta{
			Archetype:       localdata.PatternShortDowntrend,
			CLV24h:          f64PtrK(0.15),
			Mom24hPct:       -10.0,
			Funding8hEquiv:  0.0002,
			TakerBuyShare1h: f64PtrK(0.46),
		},
	}
	if got := funnelFactorSCountQ1(cShortAllS, "short", shortAllS); got != 5 {
		t.Fatalf("short all-S boundary count = %d, want 5", got)
	}

	// Short: vol15 >= 1.5 on an UP bar is W (not S) -> drops from 5 to 4.
	shortUpBar := buildFunnelV2MarketData(
		"SHORTUPBARUSDT", 100.0,
		101.5, 2.0, 180, 110, 100, true /*up bar*/, 95.0, 102.5,
		102.0, 104.0, 1.5, 40.0, 100.0,
		103.0, 105.0, 0,
		f64PtrK(0.4), f64PtrK(0.2), 0.0002,
	)
	set15mTBR(shortUpBar, 460_000)
	if got := funnelFactorSCountQ1(cShortAllS, "short", shortUpBar); got != 4 {
		t.Fatalf("short up-bar vol>=1.5 count = %d, want 4", got)
	}

	// Short: Mom24h = 0.0% is W (not S), Mom24h = -10.01% is M (not S).
	cShortMom := cShortAllS
	m0 := *cShortAllS.FunnelOrigin
	m0.Mom24hPct = 0.0
	cShortMom.FunnelOrigin = &m0
	if got := funnelFactorSCountQ1(cShortMom, "short", shortAllS); got != 4 {
		t.Fatalf("short mom24=0.0 count = %d, want 4", got)
	}
	mNeg := m0
	mNeg.Mom24hPct = -10.01
	cShortMom.FunnelOrigin = &mNeg
	if got := funnelFactorSCountQ1(cShortMom, "short", shortAllS); got != 4 {
		t.Fatalf("short mom24=-10.01 count = %d, want 4", got)
	}

	// Short: short_distribution treats CLV24h and Mom24hPct as N/A -> max 3 S!
	cShortDist := CandidateCoin{
		Symbol:      "SHORTDISTUSDT",
		BoardSide:   "short",
		PatternTags: []string{localdata.PatternShortDistribution},
		FunnelOrigin: &FunnelCandidateMeta{
			Archetype:       localdata.PatternShortDistribution,
			CLV24h:          f64PtrK(0.05),
			Mom24hPct:       -5.0,
			Funding8hEquiv:  0.0003,
			TakerBuyShare1h: f64PtrK(0.40),
		},
	}
	if got := funnelFactorSCountQ1(cShortDist, "short", shortAllS); got != 3 {
		t.Fatalf("short_distribution count = %d, want 3 (CLV & Mom24h N/A)", got)
	}
}

func TestAI500FunnelV2_Q1Stage2TierSortPromotesS2OverHigherScoreS1(t *testing.T) {
	set15mTBR := func(d *market.Data, tbq float64) {
		bars := d.TimeframeData["15m"].FullKlines
		for i := range bars[:len(bars)-1] {
			bars[i].QuoteVolume = 1_000_000
			bars[i].TakerBuyQuoteVolume = tbq
		}
	}

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.SelectionMode = "funnel"
	cfg.CoinSource.FunnelLongEnabled = boolPtrK(true)
	cfg.CoinSource.FunnelShortEnabled = boolPtrK(true)
	cfg.CoinSource.FunnelRegimeGate = boolPtrK(true)
	cfg.CoinSource.FunnelSendQuota = 3 // UP N=3 -> 2L + 1S so 2 long slots test within-tier ordering
	engine := NewStrategyEngine(&cfg)

	// --- Long side (UP, FunnelSendQuota=3 -> longCap=2) ---
	// HIGHSCORE_S1: Stage1Score=0.92 (+0.05 TBR bonus -> 0.97), S_count=1 (only TBR=0.54).
	longHighS1 := buildFunnelV2MarketData("HIGHS1USDT", 100.0, 98.5, 2.0, 120, 110, 100, true, 97.5, 105.0, 99.0, 98.0, 1.2, 60.0, 100.0, 98.0, 97.0, 0, f64PtrK(0.4), f64PtrK(-0.2), 0.0001)
	set15mTBR(longHighS1, 540_000)

	// LOWSCORE_S2: Stage1Score=0.55 (+0.10 vol +0.05 TBR -> 0.70), S_count=2 (TBR=0.54, vol=1.60).
	longLowS2 := buildFunnelV2MarketData("LOWS2USDT", 100.0, 98.5, 2.0, 160, 110, 100, true, 97.5, 105.0, 99.0, 98.0, 1.2, 60.0, 100.0, 98.0, 97.0, 0, f64PtrK(0.4), f64PtrK(-0.2), 0.0001)
	set15mTBR(longLowS2, 540_000)

	// MIDSCORE_S3: Stage1Score=0.50 (+0.05 TBR -> 0.55), S_count=3 (TBR=0.55, CLV=0.90, Mom24h=+8%).
	// Should still sit in S>=2 tier BEHIND LOWS2USDT (0.70 > 0.55), proving tier-first then Stage2Score!
	longMidS3 := buildFunnelV2MarketData("MIDS3USDT", 100.0, 98.5, 2.0, 120, 110, 100, true, 97.5, 105.0, 99.0, 98.0, 1.2, 60.0, 100.0, 98.0, 97.0, 0, f64PtrK(0.4), f64PtrK(-0.2), 0.0001)
	set15mTBR(longMidS3, 550_000)

	ctxUp := &Context{
		FunnelReport: &localdata.FunnelRoundReport{
			Stage0: localdata.Stage0RegimeResult{Regime: localdata.FunnelRegimeUP, RawRegime: localdata.FunnelRegimeUP, B4: 0.72, B1: 0.62, M4: 1.5, Valid4hCount: 120},
		},
		CandidateCoins: []CandidateCoin{
			{Symbol: "HIGHS1USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.92, CLV24h: f64PtrK(0.75), Mom24hPct: 2.0}},
			{Symbol: "LOWS2USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.55, CLV24h: f64PtrK(0.75), Mom24hPct: 2.0}},
			{Symbol: "MIDS3USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.50, CLV24h: f64PtrK(0.90), Mom24hPct: 8.0}},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":    calmBTCData(),
			"HIGHS1USDT": longHighS1,
			"LOWS2USDT":  longLowS2,
			"MIDS3USDT":  longMidS3,
		},
	}
	applyAI500Stage2Funnel(ctxUp, engine)

	if len(ctxUp.CandidateCoins) != 2 ||
		ctxUp.CandidateCoins[0].Symbol != "LOWS2USDT" ||
		ctxUp.CandidateCoins[1].Symbol != "MIDS3USDT" {
		t.Fatalf("UP Q-1 expected [LOWS2USDT(0.70,S=2), MIDS3USDT(0.55,S=3)], got %+v (drops=%+v)",
			ctxUp.CandidateCoins, ctxUp.CandidateDrops)
	}
	if ctxUp.CandidateDrops["HIGHS1USDT"] != FunnelDropRankCutoff {
		t.Fatalf("expected HIGHS1USDT (higher Stage2Score but S=1) dropped by rank cutoff, got %+v", ctxUp.CandidateDrops)
	}

	// --- Short side (CHOP, short cap=1) ---
	// SHORTS1: Stage1Score=0.90 (+0.05 funding>=0 -> 0.95), S_count=1 (only funding=+0.03%).
	shortS1 := buildFunnelV2MarketData("SHORTS1USDT", 100.0, 101.5, 2.0, 120, 110, 100, false, 95.0, 102.5, 102.0, 104.0, 1.5, 40.0, 100.0, 103.0, 105.0, 0, f64PtrK(0.4), f64PtrK(-0.2), 0.0003)
	set15mTBR(shortS1, 500_000)

	// SHORTS2: Stage1Score=0.55 (+0.05 funding>=0 -> 0.60), S_count=2 (TBR=0.44, funding=+0.03%).
	shortS2 := buildFunnelV2MarketData("SHORTS2USDT", 100.0, 101.5, 2.0, 120, 110, 100, false, 95.0, 102.5, 102.0, 104.0, 1.5, 40.0, 100.0, 103.0, 105.0, 0, f64PtrK(0.4), f64PtrK(-0.2), 0.0003)
	set15mTBR(shortS2, 440_000)

	ctxChop := &Context{
		FunnelReport: &localdata.FunnelRoundReport{
			Stage0: localdata.Stage0RegimeResult{Regime: localdata.FunnelRegimeCHOP, RawRegime: localdata.FunnelRegimeCHOP, B4: 0.50, B1: 0.50, M4: 0.0, Valid4hCount: 120},
		},
		CandidateCoins: []CandidateCoin{
			{Symbol: "SHORTS1USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Archetype: localdata.PatternShortDowntrend, Stage1Score: 0.90, CLV24h: f64PtrK(0.40), Mom24hPct: -15.0}},
			{Symbol: "SHORTS2USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Archetype: localdata.PatternShortDowntrend, Stage1Score: 0.55, CLV24h: f64PtrK(0.40), Mom24hPct: -15.0}},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":     calmBTCData(),
			"SHORTS1USDT": shortS1,
			"SHORTS2USDT": shortS2,
		},
	}
	cfgChop := cfg
	cfgChop.CoinSource.FunnelSendQuota = 0 // auto CHOP -> shortCap=1
	applyAI500Stage2Funnel(ctxChop, NewStrategyEngine(&cfgChop))

	if len(ctxChop.CandidateCoins) != 1 || ctxChop.CandidateCoins[0].Symbol != "SHORTS2USDT" {
		t.Fatalf("CHOP Q-1 short expected [SHORTS2USDT(0.60,S=2)], got %+v (drops=%+v)",
			ctxChop.CandidateCoins, ctxChop.CandidateDrops)
	}
	if ctxChop.CandidateDrops["SHORTS1USDT"] != FunnelDropRankCutoff {
		t.Fatalf("expected SHORTS1USDT (higher Stage2Score but S=1) dropped by rank cutoff, got %+v", ctxChop.CandidateDrops)
	}
}
