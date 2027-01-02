package kernel

import (
	"strings"
	"testing"

	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
)

func f64PtrK(v float64) *float64 { return &v }
func boolPtrK(v bool) *bool      { return &v }

// buildFunnelV2MarketData constructs a clean deterministic multi-timeframe
// market.Data fixture for testing Stage 2 L1..L5 and S1..S5 gates.
func buildFunnelV2MarketData(
	sym string,
	price float64,
	ema20_15m, atr15m, vol15Last, vol15Recent3, vol15Prior20 float64,
	bar15Green bool,
	swingLo15, swingHi15 float64,
	ema20_1h, ema50_1h, atr1h, rsi1h, lastClose1h float64,
	ema20_4h, ema50_4h float64,
	pivotBarrier4h float64, // >0 places a 5-bar fractal high (if >price) or low (if <price); 0 = unbounded
	oi1h, oi4h *float64,
	fundingRate float64,
) *market.Data {
	// 26 bars on 15m -> 25 completed + 1 forming.
	bars15 := make([]market.KlineBar, 26)
	for i := 0; i < 25; i++ {
		vol := vol15Prior20
		if i >= 21 && i <= 23 {
			vol = vol15Recent3
		} else if i == 24 {
			vol = vol15Last
		}
		lo := price * 0.990
		hi := price * 1.010
		op, cl := price*0.998, price*1.003
		if !bar15Green {
			op, cl = price*1.003, price*0.996
		}
		bars15[i] = market.KlineBar{
			Open: op, High: hi, Low: lo, Close: cl, Volume: vol,
			QuoteVolume: 1_000_000, TakerBuyQuoteVolume: 540_000,
		}
	}
	// Place clean 5-bar fractal swing low at index 18 and swing high at index 12.
	if swingLo15 > 0 {
		for k := 16; k <= 20; k++ {
			bars15[k].Low = swingLo15 * 1.01
		}
		bars15[18].Low = swingLo15
	}
	if swingHi15 > 0 {
		for k := 10; k <= 14; k++ {
			bars15[k].High = swingHi15 * 0.99
		}
		bars15[12].High = swingHi15
	}
	// Forming 15m bar.
	bars15[25] = market.KlineBar{Open: price, High: price * 1.002, Low: price * 0.998, Close: price, Volume: vol15Prior20}

	// 50 bars on 1h -> 49 completed + 1 forming.
	bars1h := make([]market.KlineBar, 50)
	for i := 0; i < 49; i++ {
		c := price
		if i == 48 && lastClose1h > 0 {
			c = lastClose1h
		}
		bars1h[i] = market.KlineBar{Open: c, High: c * 1.005, Low: c * 0.995, Close: c, Volume: 1000}
	}
	bars1h[49] = market.KlineBar{Open: price, High: price * 1.002, Low: price * 0.998, Close: price, Volume: 500}

	// 26 bars on 4h -> 25 completed + 1 forming (>= 24 completed bars lookback).
	// Monotone baseline so no accidental opposing 5-bar pivot exists unless pivotBarrier4h > 0.
	bars4h := make([]market.KlineBar, 26)
	for i := 0; i < 25; i++ {
		// Flat equal highs at price*0.98 and lows at price*1.02? Keep highs < price for longs / lows > price for shorts when unbounded:
		// Strict inequality hi > bars[i-1].High in nearestOpposingPivotHigh means equal highs produce ZERO pivots!
		bars4h[i] = market.KlineBar{
			Open: price, High: price * 1.005, Low: price * 0.995, Close: price, Volume: 5000,
		}
	}
	if pivotBarrier4h > 0 {
		if pivotBarrier4h >= price {
			bars4h[12].High = pivotBarrier4h
		} else {
			bars4h[12].Low = pivotBarrier4h
		}
	}
	bars4h[25] = market.KlineBar{Open: price, High: price * 1.001, Low: price * 0.999, Close: price, Volume: 1000}

	var oi *market.OIData
	if oi1h != nil || oi4h != nil {
		oi = &market.OIData{
			Latest:      1_500_000,
			ChangePct1h: oi1h,
			ChangePct4h: oi4h,
		}
	}

	return &market.Data{
		Symbol:           sym,
		CurrentPrice:     price,
		OpenInterest:     oi,
		FundingRate:      fundingRate,
		FundingRateKnown: true,
		TimeframeData: map[string]*market.TimeframeSeriesData{
			"15m": {
				Timeframe:   "15m",
				Klines:      bars15,
				FullKlines:  bars15,
				ATR14:       atr15m,
				EMA20Values: []float64{ema20_15m},
				EMA50Values: []float64{ema20_15m * 0.99},
				RSI14Values: []float64{55},
			},
			"1h": {
				Timeframe:   "1h",
				Klines:      bars1h,
				FullKlines:  bars1h,
				ATR14:       atr1h,
				EMA20Values: []float64{ema20_1h},
				EMA50Values: []float64{ema50_1h},
				RSI14Values: []float64{rsi1h},
			},
			"4h": {
				Timeframe:   "4h",
				Klines:      bars4h,
				FullKlines:  bars4h,
				ATR14:       atr1h * 2.0,
				EMA20Values: []float64{ema20_4h},
				EMA50Values: []float64{ema50_4h},
				RSI14Values: []float64{55},
			},
		},
	}
}

func calmBTCData() *market.Data {
	return buildFunnelV2MarketData(
		"BTCUSDT", 100000,
		99800, 500, 100, 100, 100, true, 98000, 102000,
		99500, 99000, 1000, 55, 100000,
		99000, 98000, 0,
		f64PtrK(0.5), f64PtrK(1.0), 0.0001,
	)
}

func TestAI500FunnelV2_Stage2LongGates_L1ToL5(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.SelectionMode = "funnel"
	cfg.CoinSource.FunnelLongEnabled = boolPtrK(true)
	cfg.CoinSource.FunnelShortEnabled = boolPtrK(false)
	cfg.CoinSource.FunnelRegimeGate = boolPtrK(false) // cap = 2 longs
	engine := NewStrategyEngine(&cfg)

	// 1. PASSLONG1USDT:
	//    - L1: 1h pullback (price 100 < EMA20_1h 100.2 > EMA50_1h 98.5, Dist1hATR = -0.20 >= -0.35),
	//      while 4h is NOT aligned (EMA20_4h 101 < EMA50_4h 103) -> proves 4h alignment is record-only!
	//    - L2: VolRatio15m = 1.80 (>=1.5 -> +0.10 bonus), VolRatio1h_agg = 1.35 >= 0.80
	//    - L3: DistATR15m = (100 - 96)/2 = +2.00 in [+0.2, +2.5], RSI1h = 68 <= 80
	//    - L4: Dual-positive OI (+1.2%, +2.5%) in NON-crowded context (mom24=+8%, funding=+0.01%, CLV=0.70) -> PASSES!
	//    - L5: SwingLow = 97.5 (StopPct = 2.5% in [1.5%, 5.0%]), 4h resistance at 104.0 (+4.0% >= 2.5%) -> PASSES!
	passLong1 := buildFunnelV2MarketData(
		"PASSLONG1USDT", 100.0,
		96.0, 2.0, 180, 120, 100, true, 97.5, 105.0,
		100.2, 98.5, 1.0, 68.0, 100.0,
		101.0, 103.0, 104.0,
		f64PtrK(1.2), f64PtrK(2.5), 0.0001,
	)

	// 2. FAILL2VOLUSDT: VolRatio15m = 0.45 < 0.60 -> fails L2.
	failL2 := buildFunnelV2MarketData(
		"FAILL2VOLUSDT", 100.0,
		98.0, 2.0, 45, 95, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.0, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.5), f64PtrK(-0.2), 0.0001,
	)

	// 3. FAILL4CROWDUSDT: Dual-positive OI (+1.8%, +4.0%) WITH crowded mom24 = +18% (>= 15%) -> fails L4!
	failL4 := buildFunnelV2MarketData(
		"FAILL4CROWDUSDT", 100.0,
		98.0, 2.0, 150, 120, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.0, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(1.8), f64PtrK(4.0), 0.0001,
	)

	// 4. FAILL5ROOMUSDT: 4h resistance at 101.8 (+1.8% < 2.5%) -> fails L5!
	failL5 := buildFunnelV2MarketData(
		"FAILL5ROOMUSDT", 100.0,
		98.0, 2.0, 150, 120, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.0, 60.0, 100.0,
		98.0, 97.0, 101.8,
		f64PtrK(0.5), f64PtrK(-0.2), 0.0001,
	)

	ctx := &Context{
		CandidateCoins: []CandidateCoin{
			{
				Symbol: "PASSLONG1USDT", Sources: []string{"ai500"}, BoardSide: "long",
				PatternTags:  []string{localdata.PatternFunnelLong},
				FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.70, Mom24hPct: 8.0, CLV24h: f64PtrK(0.70)},
			},
			{
				Symbol: "FAILL2VOLUSDT", Sources: []string{"ai500"}, BoardSide: "long",
				FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.65, Mom24hPct: 6.0},
			},
			{
				Symbol: "FAILL4CROWDUSDT", Sources: []string{"ai500"}, BoardSide: "long",
				FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.80, Mom24hPct: 18.0},
			},
			{
				Symbol: "FAILL5ROOMUSDT", Sources: []string{"ai500"}, BoardSide: "long",
				FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.60, Mom24hPct: 6.0},
			},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":         calmBTCData(),
			"PASSLONG1USDT":   passLong1,
			"FAILL2VOLUSDT":   failL2,
			"FAILL4CROWDUSDT": failL4,
			"FAILL5ROOMUSDT":  failL5,
		},
	}

	applyAI500Stage2Funnel(ctx, engine)

	if len(ctx.CandidateCoins) != 1 || ctx.CandidateCoins[0].Symbol != "PASSLONG1USDT" {
		t.Fatalf("expected only PASSLONG1USDT to survive Stage 2, got %+v (drops=%+v)", ctx.CandidateCoins, ctx.CandidateDrops)
	}
	if ctx.CandidateDrops["FAILL2VOLUSDT"] != FunnelDropL2Volume {
		t.Fatalf("FAILL2VOLUSDT drop = %q, want %q", ctx.CandidateDrops["FAILL2VOLUSDT"], FunnelDropL2Volume)
	}
	if ctx.CandidateDrops["FAILL4CROWDUSDT"] != FunnelDropL4OI {
		t.Fatalf("FAILL4CROWDUSDT drop = %q, want %q", ctx.CandidateDrops["FAILL4CROWDUSDT"], FunnelDropL4OI)
	}
	if ctx.CandidateDrops["FAILL5ROOMUSDT"] != FunnelDropL5Room {
		t.Fatalf("FAILL5ROOMUSDT drop = %q, want %q", ctx.CandidateDrops["FAILL5ROOMUSDT"], FunnelDropL5Room)
	}
	// Verify PASSLONG1USDT received +0.10 (vol>=1.5) + 0.05 (tbr1h=0.54>=0.52) = +0.15 bonus -> 0.85!
	s2m := ctx.FunnelStage2Meta["PASSLONG1USDT"]
	if s2m.Stage2Score < 0.849 || s2m.Stage2Score > 0.851 {
		t.Fatalf("expected Stage2Score = 0.85 (0.70 + 0.15), got %.4f (%+v)", s2m.Stage2Score, s2m)
	}
	// Verify uncensored 5-gate bitmask recorded even on rejected coins.
	if !strings.Contains(ctx.FunnelStage2Meta["FAILL2VOLUSDT"].GateSummary, "L2:fail") ||
		!strings.Contains(ctx.FunnelStage2Meta["FAILL2VOLUSDT"].GateSummary, "L5:pass") {
		t.Fatalf("expected full uncensored L1..L5 bitmask on rejected coin, got %q", ctx.FunnelStage2Meta["FAILL2VOLUSDT"].GateSummary)
	}
}

func TestAI500FunnelV2_Stage2ShortGates_MixedModeMergeAndPostLLMGates(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.SelectionMode = "funnel"
	cfg.CoinSource.FunnelLongEnabled = boolPtrK(true)
	cfg.CoinSource.FunnelShortEnabled = boolPtrK(true)
	cfg.CoinSource.FunnelRegimeGate = boolPtrK(false) // mixed mode merges by Stage2Score!
	// Match WIN risk_control settings to verify post-LLM compatibility.
	cfg.RiskControl.P43HardGates = true
	cfg.RiskControl.SymmetricShortGates = true
	cfg.RiskControl.MinCodeConfidence = 75
	cfg.RiskControl.RequireStructuralStop = true
	cfg.RiskControl.GuardPricingMode = true
	cfg.RiskControl.MaxRiskPerTradePct = 2.5
	cfg.RiskControl.MinRiskRewardRatio = 1.25
	engine := NewStrategyEngine(&cfg)

	// 1. DISTSHORTUSDT: short_distribution (no 1h/4h EMA50 death cross yet: EMA20_1h 100.5 > EMA50_1h 99.0,
	//    but last completed 15m close 99.6 < EMA20_15m 100.5 AND last completed 1h close 99.8 < EMA20_1h 100.5,
	//    bearish 15m close, DistATR15m = -0.25 in [-1.2, +0.8], VolRatio15m = 0.90 [proves mid-vol hole is gone!],
	//    dual-pos OI +1.5%/+3.0% -> +0.10 bonus, funding +0.01% >= 0 -> +0.05 bonus -> Stage2Score = 0.78 + 0.15 = 0.93!).
	distShort := buildFunnelV2MarketData(
		"DISTSHORTUSDT", 100.0,
		100.5, 2.0, 90, 100, 100, false, 95.0, 102.5,
		100.5, 99.0, 1.5, 48.0, 99.8,
		101.0, 98.0, 0,
		f64PtrK(1.5), f64PtrK(3.0), 0.0001,
	)

	// 2. CLIMAXSHORTUSDT: DistATR15m = (100 - 103.0)/2 = -1.50 (< -1.20 S2 and < -0.80 S4) AND VolRatio15m = 2.40 >= 2.0,
	//    with narrow stop 1.0% (< 1.5% S5) and 4h support barrier at 98.5 (1.5% < 2.5% S5, 1.50R >= 1.20R G4):
	//    - S4 climax veto is REMOVED (SellingClimax=true & S4:climax recorded, NEVER drops!)
	//    - S2 & S5 are demoted to record-only by default (S2:bypass, S5:bypass), while G4 passes (G4:pass)
	//    - Stage1Score = 0.85 + 0.10 (dual-pos OI) + 0.05 (funding>=0) = 1.00!
	climaxShort := buildFunnelV2MarketData(
		"CLIMAXSHORTUSDT", 100.0,
		103.0, 2.0, 240, 100, 100, false, 95.0, 101.0,
		102.0, 104.0, 1.5, 26.0, 100.0,
		103.0, 105.0, 98.5,
		f64PtrK(1.0), f64PtrK(1.0), 0.0001,
	)

	// 3. DUALNEGOISHORTUSDT: OI1h = -0.5% < 0 && OI4h = -1.2% < 0 -> S3 is demoted to record-only (S3:bypass),
	//    Stage1Score = 0.80 + 0.05 (funding>=0) = 0.85 -> SURVIVES!
	dualNegShort := buildFunnelV2MarketData(
		"DUALNEGOISHORTUSDT", 100.0,
		101.0, 2.0, 100, 100, 100, false, 95.0, 102.5,
		102.0, 104.0, 1.5, 42.0, 100.0,
		103.0, 105.0, 0,
		f64PtrK(-0.5), f64PtrK(-1.2), 0.0001,
	)

	// 4. FAILS1SHORTUSDT: 15m candle is green closing in upper range (fails S1 right-side trigger) -> DROPPED by S1!
	failS1Short := buildFunnelV2MarketData(
		"FAILS1SHORTUSDT", 100.0,
		101.0, 2.0, 100, 100, 100, true /*green upper close*/, 95.0, 102.5,
		102.0, 104.0, 1.5, 42.0, 100.0,
		103.0, 105.0, 0,
		f64PtrK(0.5), f64PtrK(0.5), 0.0001,
	)

	// 5. GOODLONGUSDT: Stage1Score = 0.72, VolRatio15m = 1.10 (no vol bonus), TBR=0.54 (>=0.50 CHOP L2 & >=0.52 +0.05) -> Stage2Score = 0.77.
	goodLong := buildFunnelV2MarketData(
		"GOODLONGUSDT", 100.0,
		98.5, 2.0, 110, 100, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.2, 62.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.4), f64PtrK(-0.2), 0.0001,
	)

	// 6. CHOPLOWTBRLONGUSDT: CHOP long with 15m TakerBuyShare = 0.47 (< 0.50) and base L2 volume passing
	//    (VolRatio15m = 1.20 >= 0.60, VolRatio1h_agg = 1.125 >= 0.80) -> PASSES L2 (no +0.05 TBR bonus -> Stage2Score = 0.90)!
	chopLowTBRLong := buildFunnelV2MarketData(
		"CHOPLOWTBRLONGUSDT", 100.0,
		98.5, 2.0, 120, 110, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.2, 62.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.4), f64PtrK(-0.2), 0.0001,
	)
	for i := range chopLowTBRLong.TimeframeData["15m"].FullKlines {
		chopLowTBRLong.TimeframeData["15m"].FullKlines[i].TakerBuyQuoteVolume = 470_000 // 0.47 < 0.50
	}

	ctx := &Context{
		Account: AccountInfo{TotalEquity: 1000, AvailableBalance: 1000},
		CandidateCoins: []CandidateCoin{
			{
				Symbol: "GOODLONGUSDT", Sources: []string{"ai500"}, BoardSide: "long",
				PatternTags:  []string{localdata.PatternFunnelLong},
				FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.72},
			},
			{
				Symbol: "CHOPLOWTBRLONGUSDT", Sources: []string{"ai500"}, BoardSide: "long",
				PatternTags:  []string{localdata.PatternFunnelLong},
				FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.90},
			},
			{
				Symbol: "DISTSHORTUSDT", Sources: []string{"ai500"}, BoardSide: "short",
				PatternTags:  []string{localdata.PatternShortDistribution},
				FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Archetype: localdata.PatternShortDistribution, Stage1Score: 0.78},
			},
			{
				Symbol: "CLIMAXSHORTUSDT", Sources: []string{"ai500"}, BoardSide: "short",
				PatternTags:  []string{localdata.PatternShortDowntrend},
				FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Archetype: localdata.PatternShortDowntrend, Stage1Score: 0.85},
			},
			{
				Symbol: "DUALNEGOISHORTUSDT", Sources: []string{"ai500"}, BoardSide: "short",
				PatternTags:  []string{localdata.PatternShortDowntrend},
				FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Archetype: localdata.PatternShortDowntrend, Stage1Score: 0.80},
			},
			{
				Symbol: "FAILS1SHORTUSDT", Sources: []string{"ai500"}, BoardSide: "short",
				PatternTags:  []string{localdata.PatternShortDowntrend},
				FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Archetype: localdata.PatternShortDowntrend, Stage1Score: 0.95},
			},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":            calmBTCData(),
			"GOODLONGUSDT":       goodLong,
			"CHOPLOWTBRLONGUSDT": chopLowTBRLong,
			"DISTSHORTUSDT":      distShort,
			"CLIMAXSHORTUSDT":    climaxShort,
			"DUALNEGOISHORTUSDT": dualNegShort,
			"FAILS1SHORTUSDT":    failS1Short,
		},
	}

	applyAI500Stage2Funnel(ctx, engine)

	// Ungated mixed mode (totalCap=4) merges top 4 survivors by Stage2Score descending:
	// CLIMAXSHORTUSDT (1.00), DISTSHORTUSDT (0.93), CHOPLOWTBRLONGUSDT (0.90), DUALNEGOISHORTUSDT (0.85);
	// GOODLONGUSDT (0.77) also passes Stage 2 and drops only by rank cutoff!
	if len(ctx.CandidateCoins) != 4 ||
		ctx.CandidateCoins[0].Symbol != "CLIMAXSHORTUSDT" ||
		ctx.CandidateCoins[1].Symbol != "DISTSHORTUSDT" ||
		ctx.CandidateCoins[2].Symbol != "CHOPLOWTBRLONGUSDT" ||
		ctx.CandidateCoins[3].Symbol != "DUALNEGOISHORTUSDT" {
		t.Fatalf("expected mixed-mode score merge [CLIMAXSHORTUSDT, DISTSHORTUSDT, CHOPLOWTBRLONGUSDT, DUALNEGOISHORTUSDT], got %+v (drops=%+v)",
			ctx.CandidateCoins, ctx.CandidateDrops)
	}
	if ctx.CandidateDrops["FAILS1SHORTUSDT"] != FunnelDropS1StructureTrigger {
		t.Fatalf("FAILS1SHORTUSDT drop = %q, want %q", ctx.CandidateDrops["FAILS1SHORTUSDT"], FunnelDropS1StructureTrigger)
	}
	if !ctx.FunnelStage2Meta["CHOPLOWTBRLONGUSDT"].Stage2Pass || !strings.Contains(ctx.FunnelStage2Meta["CHOPLOWTBRLONGUSDT"].GateSummary, "L2:pass") {
		t.Fatalf("expected CHOPLOWTBRLONGUSDT to pass L2 in CHOP without >=0.50 TBR floor, got %+v", ctx.FunnelStage2Meta["CHOPLOWTBRLONGUSDT"])
	}
	if !ctx.FunnelStage2Meta["GOODLONGUSDT"].Stage2Pass || ctx.CandidateDrops["GOODLONGUSDT"] != FunnelDropRankCutoff {
		t.Fatalf("expected GOODLONGUSDT to pass Stage 2 and drop by rank cutoff, got meta=%+v drop=%q",
			ctx.FunnelStage2Meta["GOODLONGUSDT"], ctx.CandidateDrops["GOODLONGUSDT"])
	}
	// Verify S4 climax feature is recorded (SellingClimax=true, S4:climax) while S2 & S5 logged bypass!
	climaxMeta := ctx.FunnelStage2Meta["CLIMAXSHORTUSDT"]
	if !climaxMeta.SellingClimax || !strings.Contains(climaxMeta.GateSummary, "S4:climax") ||
		!strings.Contains(climaxMeta.GateSummary, "S2:bypass") || !strings.Contains(climaxMeta.GateSummary, "S5:bypass") {
		t.Fatalf("expected SellingClimax=true with S4:climax,S2:bypass,S5:bypass, got %+v", climaxMeta)
	}
	dualNegMeta := ctx.FunnelStage2Meta["DUALNEGOISHORTUSDT"]
	if !strings.Contains(dualNegMeta.GateSummary, "S3:bypass") || !strings.Contains(dualNegMeta.GateSummary, "S4:none") {
		t.Fatalf("expected S3:bypass & S4:none on DUALNEGOISHORTUSDT, got %+v", dualNegMeta)
	}
	// Verify cycle telemetry explicitly flags min_code_confidence=75 as inactive/unscored!
	cycleLine := FormatFunnelCycleLogLine(ctx)
	if !strings.Contains(cycleLine, "code_conf=unscored(min_code_confidence=75_inactive)") {
		t.Fatalf("expected FormatFunnelCycleLogLine to expose inactive min_code_confidence=75, got %q", cycleLine)
	}

	// Verify post-LLM validation with WIN's p43_hard_gates=true & min_code_confidence=75:
	// - Valid open_short on DISTSHORTUSDT is ADMITTED (even without legacy ShortAligned4h/oversold_bounce)!
	// - Cross-side open_long on DISTSHORTUSDT (BoardSide="short") is REJECTED!
	gates := decisionGateParams{
		minRiskRewardRatio:    1.25,
		minPositionSize:       12,
		minConfidence:         75,
		minCodeConfidence:     75,
		maxRiskPerTradePct:    2.5,
		requireStructuralStop: true,
		guardPricingMode:      true,
		p43HardGates:          true,
		symmetricShortGates:   true,
		ai500FunnelV2:         true,
		priceOf: func(sym string) (float64, bool) {
			if d := ctx.MarketDataMap[sym]; d != nil {
				return d.CurrentPrice, true
			}
			return 0, false
		},
		checksOf: func(sym string) *primaryChecks {
			if d := ctx.MarketDataMap[sym]; d != nil {
				return computePrimaryChecks(d, "15m")
			}
			return nil
		},
		marketDataOf: func(sym string) *market.Data {
			return ctx.MarketDataMap[sym]
		},
		candidateMetaOf: func(sym string) (candidateMeta, bool) {
			for _, c := range ctx.CandidateCoins {
				if c.Symbol == sym {
					return candidateMeta{BoardSide: c.BoardSide, PatternTags: c.PatternTags}, true
				}
			}
			return candidateMeta{}, false
		},
	}

	validShort := Decision{
		Symbol: "DISTSHORTUSDT", Action: "open_short", Leverage: 10,
		PositionSizeUSD: 250, StopLoss: 102.6, TakeProfit: 96.5, Confidence: 82,
	}
	if err := validateDecision(&validShort, 1000, 20, 20, 5, 3, gates); err != nil {
		t.Fatalf("expected valid funnel short_distribution open admitted post-LLM, got err: %v", err)
	}
	if validShort.CodeConfidence != nil {
		t.Fatalf("expected funnel archetype to remain unscored (CodeConfidence=nil), got %v", *validShort.CodeConfidence)
	}
	if !strings.Contains(strings.Join(validShort.PricingNotes, " | "), "min_code_confidence=75 inactive") {
		t.Fatalf("expected explicit PricingNotes telemetry when min_code_confidence=75 is inactive on funnel open, got %v", validShort.PricingNotes)
	}

	crossSideLong := Decision{
		Symbol: "DISTSHORTUSDT", Action: "open_long", Leverage: 10,
		PositionSizeUSD: 250, StopLoss: 97.4, TakeProfit: 103.5, Confidence: 82,
	}
	if err := validateDecision(&crossSideLong, 1000, 20, 20, 5, 3, gates); err == nil {
		t.Fatalf("expected cross-side open_long on short-funnel candidate to be rejected")
	}
}

func TestAI500FunnelV2_BTCFlashValveAndGateToggleBypass(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.SelectionMode = "funnel"
	cfg.CoinSource.FunnelRegimeGate = boolPtrK(false)
	engine := NewStrategyEngine(&cfg)

	btcDump := calmBTCData()
	// Last completed 15m BTC bar dropped 900 pts vs ATR14=500 -> 1.8 ATR >= 1.5 ATR flash dump!
	n := len(btcDump.TimeframeData["15m"].FullKlines)
	btcDump.TimeframeData["15m"].FullKlines[n-2].Open = 100900
	btcDump.TimeframeData["15m"].FullKlines[n-2].Close = 100000

	longData := buildFunnelV2MarketData(
		"ALTLONGUSDT", 100.0,
		98.5, 2.0, 120, 100, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.2, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.5), f64PtrK(-0.2), 0.0001,
	)

	ctx := &Context{
		CandidateCoins: []CandidateCoin{{Symbol: "ALTLONGUSDT", BoardSide: "long", Sources: []string{"ai500"}}},
		MarketDataMap:  map[string]*market.Data{"BTCUSDT": btcDump, "ALTLONGUSDT": longData},
	}
	applyAI500Stage2Funnel(ctx, engine)
	if len(ctx.CandidateCoins) != 0 || ctx.CandidateDrops["ALTLONGUSDT"] != FunnelDropBTCFlashDump {
		t.Fatalf("expected BTC flash dump to drop ALTLONGUSDT, got coins=%+v drops=%+v", ctx.CandidateCoins, ctx.CandidateDrops)
	}

	// Now disable BTCFlashValve toggle via FunnelStage2Gates: candidate survives while GateSummary logs BTC:bypass!
	cfg.CoinSource.FunnelStage2Gates = &store.FunnelStage2GateConfig{BTCFlashValve: boolPtrK(false)}
	ctx2 := &Context{
		CandidateCoins: []CandidateCoin{{Symbol: "ALTLONGUSDT", BoardSide: "long", Sources: []string{"ai500"}}},
		MarketDataMap:  map[string]*market.Data{"BTCUSDT": btcDump, "ALTLONGUSDT": longData},
	}
	applyAI500Stage2Funnel(ctx2, engine)
	if len(ctx2.CandidateCoins) != 1 || !strings.Contains(ctx2.FunnelStage2Meta["ALTLONGUSDT"].GateSummary, "BTC:bypass") {
		t.Fatalf("expected BTC:bypass when BTCFlashValve=false, got coins=%+v meta=%+v", ctx2.CandidateCoins, ctx2.FunnelStage2Meta["ALTLONGUSDT"])
	}
}

func TestAI500FunnelV2_OIBackstopPromptAlignmentAndRegimeQuotas(t *testing.T) {
	// 1. Verify Stage 2 Prompt Caps across UP / DOWN / CHOP / Ungated Mixed / Single-side.
	csGated := store.CoinSourceConfig{
		SourceType:         "ai500",
		UseAI500:           true,
		SelectionMode:      "funnel",
		FunnelLongEnabled:  boolPtrK(true),
		FunnelShortEnabled: boolPtrK(true),
		FunnelRegimeGate:   boolPtrK(true),
	}
	if l, s, tot, merge := ResolveFunnelStage2PromptCaps(csGated, localdata.FunnelRegimeUP); l != 1 || s != 1 || tot != 2 || merge {
		t.Fatalf("UP gated auto caps = (%d,%d,%d,%v), want (1,1,2,false)", l, s, tot, merge)
	}
	if l, s, tot, merge := ResolveFunnelStage2PromptCaps(csGated, localdata.FunnelRegimeDOWN); l != 1 || s != 1 || tot != 2 || merge {
		t.Fatalf("DOWN gated auto caps = (%d,%d,%d,%v), want (1,1,2,false)", l, s, tot, merge)
	}
	if l, s, tot, merge := ResolveFunnelStage2PromptCaps(csGated, localdata.FunnelRegimeCHOP); l != 1 || s != 1 || tot != 2 || merge {
		t.Fatalf("CHOP gated caps = (%d,%d,%d,%v), want (1,1,2,false)", l, s, tot, merge)
	}
	csLongOnlyGated := csGated
	csLongOnlyGated.FunnelShortEnabled = boolPtrK(false)
	if l, s, tot, merge := ResolveFunnelStage2PromptCaps(csLongOnlyGated, localdata.FunnelRegimeDOWN); l != 1 || s != 0 || tot != 1 || merge {
		t.Fatalf("DOWN long-only gated auto caps = (%d,%d,%d,%v), want (1,0,1,false)", l, s, tot, merge)
	}
	csLongOnlyGatedQ1 := csLongOnlyGated
	csLongOnlyGatedQ1.FunnelSendQuota = 1
	if l, s, tot, merge := ResolveFunnelStage2PromptCaps(csLongOnlyGatedQ1, localdata.FunnelRegimeDOWN); l != 0 || s != 0 || tot != 0 || merge {
		t.Fatalf("DOWN long-only gated quota=1 caps = (%d,%d,%d,%v), want (0,0,0,false)", l, s, tot, merge)
	}

	// Verify DOWN regime auto quota (1L / 1S) admits 1 counter-trend probe long + 1 trend short when FunnelRegimeGate=true.
	cfgDown := store.GetDefaultStrategyConfig("en")
	cfgDown.CoinSource = csGated
	engineDown := NewStrategyEngine(&cfgDown)
	downLong1 := buildFunnelV2MarketData("DOWNLONG1USDT", 100.0, 98.5, 2.0, 140, 110, 100, true, 97.5, 105.0, 99.0, 98.0, 1.2, 60.0, 100.0, 98.0, 97.0, 0, f64PtrK(0.4), f64PtrK(-0.2), 0.0001)
	downShort1 := buildFunnelV2MarketData("DOWNSHORT1USDT", 100.0, 101.5, 2.0, 150, 110, 100, false, 95.0, 102.5, 102.0, 104.0, 1.5, 40.0, 100.0, 103.0, 105.0, 0, f64PtrK(0.5), f64PtrK(0.5), 0.0001)
	downShort2 := buildFunnelV2MarketData("DOWNSHORT2USDT", 100.0, 101.5, 2.0, 130, 110, 100, false, 95.0, 102.5, 102.0, 104.0, 1.5, 40.0, 100.0, 103.0, 105.0, 0, f64PtrK(0.3), f64PtrK(0.2), 0.0001)
	downShort3 := buildFunnelV2MarketData("DOWNSHORT3USDT", 100.0, 101.5, 2.0, 110, 110, 100, false, 95.0, 102.5, 102.0, 104.0, 1.5, 40.0, 100.0, 103.0, 105.0, 0, f64PtrK(0.2), f64PtrK(-0.2), 0.0001)
	ctxDown := &Context{
		FunnelReport: &localdata.FunnelRoundReport{
			Stage0: localdata.Stage0RegimeResult{Regime: localdata.FunnelRegimeDOWN, RawRegime: localdata.FunnelRegimeDOWN, B4: 0.25, B1: 0.35, M4: -1.8, Valid4hCount: 120},
		},
		CandidateCoins: []CandidateCoin{
			{Symbol: "DOWNLONG1USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Stage1Score: 0.90}},
			{Symbol: "DOWNSHORT1USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Stage1Score: 0.82}},
			{Symbol: "DOWNSHORT2USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Stage1Score: 0.75}},
			{Symbol: "DOWNSHORT3USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Stage1Score: 0.68}},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":        calmBTCData(),
			"DOWNLONG1USDT":  downLong1,
			"DOWNSHORT1USDT": downShort1,
			"DOWNSHORT2USDT": downShort2,
			"DOWNSHORT3USDT": downShort3,
		},
	}
	applyAI500Stage2Funnel(ctxDown, engineDown)
	if len(ctxDown.CandidateCoins) != 2 ||
		ctxDown.CandidateCoins[0].Symbol != "DOWNSHORT1USDT" ||
		ctxDown.CandidateCoins[1].Symbol != "DOWNLONG1USDT" {
		t.Fatalf("expected DOWN auto 1L/1S survivors [DOWNSHORT1USDT, DOWNLONG1USDT], got %+v (drops=%+v)", ctxDown.CandidateCoins, ctxDown.CandidateDrops)
	}
	if ctxDown.CandidateDrops["DOWNSHORT2USDT"] != FunnelDropRankCutoff || ctxDown.CandidateDrops["DOWNSHORT3USDT"] != FunnelDropRankCutoff {
		t.Fatalf("expected 2nd and 3rd DOWN shorts dropped by rank cutoff under auto 1L/1S, got %+v", ctxDown.CandidateDrops)
	}
	csUngatedMixed := csGated
	csUngatedMixed.FunnelRegimeGate = boolPtrK(false)
	if l, s, tot, merge := ResolveFunnelStage2PromptCaps(csUngatedMixed, localdata.FunnelRegimeUP); tot != 4 || !merge || l != 4 || s != 4 {
		t.Fatalf("ungated mixed caps = (%d,%d,%d,%v), want (4,4,4,true)", l, s, tot, merge)
	}

	// 2. Verify Stage 2 $8M OI backstop drops thin-OI (#81+ nil-OI exempted in Stage 1) coins,
	//    and FullKlines fallback survives short prompt Klines slice (len=4 < 6).
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource = csUngatedMixed
	cfg.RiskControl.P43HardGates = true
	cfg.RiskControl.SymmetricShortGates = true
	cfg.RiskControl.GuardPricingMode = true
	engine := NewStrategyEngine(&cfg)

	lowOI := buildFunnelV2MarketData(
		"LOWOIUSDT", 100.0,
		98.5, 2.0, 120, 100, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.2, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.5), f64PtrK(-0.2), 0.0001,
	)
	lowOI.OpenInterest.Latest = 30_000 // 30,000 * $100 = $3M < $8M funnel floor!

	shortPromptSliceLong := buildFunnelV2MarketData(
		"SHORTPROMPTUSDT", 100.0,
		98.5, 2.0, 120, 100, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.2, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.5), f64PtrK(-0.2), 0.0001,
	)
	// Shrink printed Klines to 4 (< 6) while FullKlines retains 26 bars.
	shortPromptSliceLong.TimeframeData["15m"].Klines = shortPromptSliceLong.TimeframeData["15m"].FullKlines[22:]

	ctx := &Context{
		CandidateCoins: []CandidateCoin{
			{Symbol: "LOWOIUSDT", BoardSide: "long", Sources: []string{"ai500"}},
			{Symbol: "SHORTPROMPTUSDT", BoardSide: "long", Sources: []string{"ai500"}},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":         calmBTCData(),
			"LOWOIUSDT":       lowOI,
			"SHORTPROMPTUSDT": shortPromptSliceLong,
		},
	}
	applyAI500Stage2Funnel(ctx, engine)
	if ctx.CandidateDrops["LOWOIUSDT"] != "oi_below_threshold" {
		t.Fatalf("expected LOWOIUSDT dropped by oi_below_threshold, got %+v", ctx.CandidateDrops)
	}
	if len(ctx.CandidateCoins) != 1 || ctx.CandidateCoins[0].Symbol != "SHORTPROMPTUSDT" {
		t.Fatalf("expected SHORTPROMPTUSDT to survive via FullKlines fallback, got %+v (drops=%+v)", ctx.CandidateCoins, ctx.CandidateDrops)
	}

	// 3. Verify System Prompt in funnel mode omits contradicting legacy P43 chasing/4h_short_aligned hard vetoes.
	funnelPrompt := engine.BuildSystemPrompt(1000, "balanced")
	if strings.Contains(funnelPrompt, "Chasing guard (HARD)") || strings.Contains(funnelPrompt, "4h_short_aligned = yes and 1h_short_aligned = yes") {
		t.Fatalf("funnel system prompt still contains contradicting legacy P43 discipline text:\n%s", funnelPrompt)
	}
	if !strings.Contains(funnelPrompt, "AI500 Regime Funnel Board & Archetype Contract") || !strings.Contains(funnelPrompt, "AI500 FUNNEL KERNEL GATES") {
		t.Fatalf("funnel system prompt missing AI500 funnel contract:\n%s", funnelPrompt)
	}

	cfgLegacy := cfg
	cfgLegacy.CoinSource.SelectionMode = "legacy"
	legacyPrompt := NewStrategyEngine(&cfgLegacy).BuildSystemPrompt(1000, "balanced")
	if !strings.Contains(legacyPrompt, "Chasing guard (HARD)") || !strings.Contains(legacyPrompt, "P43 HARD GATES") {
		t.Fatalf("legacy system prompt regression: expected legacy P43 discipline preserved")
	}
}

func TestAI500FunnelV2_PullbackReclaimStopCooldownAndShadowSupplementPassThrough(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.SelectionMode = "funnel"
	cfg.CoinSource.AI500Limit = 8 // WIN-style legacy board size must NOT inflate 2-cap
	cfg.CoinSource.FunnelLongEnabled = boolPtrK(true)
	cfg.CoinSource.FunnelShortEnabled = boolPtrK(true)
	cfg.CoinSource.FunnelRegimeGate = boolPtrK(true)
	engine := NewStrategyEngine(&cfg)

	// 1. Verify AI500Limit=8 keeps UP auto cap at (1,1,2), whereas explicit AI500Limit=1 clamps cap to trend-only (1,0,1).
	if l, s, tot, _ := ResolveFunnelStage2PromptCaps(cfg.CoinSource, localdata.FunnelRegimeUP); l != 1 || s != 1 || tot != 2 {
		t.Fatalf("AI500Limit=8 should preserve (1,1,2) UP auto cap, got (%d,%d,%d)", l, s, tot)
	}
	csTop1 := cfg.CoinSource
	csTop1.AI500Limit = 1
	if l, s, tot, _ := ResolveFunnelStage2PromptCaps(csTop1, localdata.FunnelRegimeUP); l != 1 || s != 0 || tot != 1 {
		t.Fatalf("AI500Limit=1 should clamp UP to trend-only (1,0,1), got (%d,%d,%d)", l, s, tot)
	}

	// 2. PULLBACKOKUSDT: DistATR15m = (100 - 100.4)/2 = -0.20 in [-0.40, +0.20) with green 15m reclaim -> PASSES L3!
	pullbackOK := buildFunnelV2MarketData(
		"PULLBACKOKUSDT", 100.0,
		100.4, 2.0, 120, 100, 100, true /*green reclaim*/, 97.5, 105.0,
		99.5, 98.0, 1.2, 58.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.3), f64PtrK(0.5), 0.0001,
	)
	// 3. PULLBACKNORECUSDT: same DistATR15m = -0.20, but last completed 15m bar is RED -> FAILS L3!
	pullbackNoRec := buildFunnelV2MarketData(
		"PULLBACKNORECUSDT", 100.0,
		100.4, 2.0, 120, 100, 100, false /*red bar*/, 97.5, 105.0,
		99.5, 98.0, 1.2, 58.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.3), f64PtrK(0.5), 0.0001,
	)
	// 4. STOPPEDLONGUSDT: clean market data, but stopped out at a loss 45m ago -> dropped by post-stop 3h cooldown!
	stoppedLong := buildFunnelV2MarketData(
		"STOPPEDLONGUSDT", 100.0,
		98.5, 2.0, 130, 100, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.2, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.3), f64PtrK(0.5), 0.0001,
	)
	// 5. SUPPSHORTUSDT: Scheme C* shadow_supplement short candidate (BoardSide="", PatternTags=nil, ShadowOrigin!=nil)
	//    must pass through untouched even in UP regime without mutating BoardSide/PatternTags!
	suppShortData := buildFunnelV2MarketData(
		"SUPPSHORTUSDT", 50.0,
		51.0, 1.0, 90, 100, 100, false, 48.0, 52.0,
		51.5, 52.5, 1.0, 42.0, 50.0,
		52.0, 53.0, 0,
		f64PtrK(0.5), f64PtrK(0.8), 0.0001,
	)

	ctx := &Context{
		CurrentTime: "2027-01-01 12:00:00 UTC",
		RecentOrders: []RecentOrder{
			{Symbol: "STOPPEDLONGUSDT", Side: "long", RealizedPnL: -18.5, ExitTime: "01-01 11:15 UTC"},
		},
		FunnelReport: &localdata.FunnelRoundReport{
			Stage0: localdata.Stage0RegimeResult{Regime: localdata.FunnelRegimeUP, RawRegime: localdata.FunnelRegimeUP, B4: 0.72, B1: 0.60, M4: 1.5, Valid4hCount: 120},
		},
		CandidateCoins: []CandidateCoin{
			{
				Symbol: "PULLBACKOKUSDT", Sources: []string{"ai500"}, BoardSide: "long",
				PatternTags:  []string{localdata.PatternFunnelLong},
				FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.74},
			},
			{
				Symbol: "PULLBACKNORECUSDT", Sources: []string{"ai500"}, BoardSide: "long",
				PatternTags:  []string{localdata.PatternFunnelLong},
				FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.73},
			},
			{
				Symbol: "STOPPEDLONGUSDT", Sources: []string{"ai500"}, BoardSide: "long",
				PatternTags:  []string{localdata.PatternFunnelLong},
				FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.88},
			},
			{
				Symbol:  "SUPPSHORTUSDT",
				Sources: []string{"shadow_supplement"},
				ShadowOrigin: &ShadowSupplementOrigin{
					BucketID:      store.BucketIDAmpStructureMomentum,
					Direction:     "short",
					EvalHourUnix:  1798800000,
					EntryRefPrice: 50.0,
					StopDistance:  1.2,
				},
			},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":           calmBTCData(),
			"PULLBACKOKUSDT":    pullbackOK,
			"PULLBACKNORECUSDT": pullbackNoRec,
			"STOPPEDLONGUSDT":   stoppedLong,
			"SUPPSHORTUSDT":     suppShortData,
		},
	}

	applyAI500Stage2Funnel(ctx, engine)

	if ctx.CandidateDrops["PULLBACKNORECUSDT"] != FunnelDropL3Extension {
		t.Fatalf("PULLBACKNORECUSDT drop = %q, want %q", ctx.CandidateDrops["PULLBACKNORECUSDT"], FunnelDropL3Extension)
	}
	if ctx.CandidateDrops["STOPPEDLONGUSDT"] != FunnelDropPostStopCooldown {
		t.Fatalf("STOPPEDLONGUSDT drop = %q, want %q", ctx.CandidateDrops["STOPPEDLONGUSDT"], FunnelDropPostStopCooldown)
	}
	if len(ctx.CandidateCoins) != 2 || ctx.CandidateCoins[0].Symbol != "PULLBACKOKUSDT" || ctx.CandidateCoins[1].Symbol != "SUPPSHORTUSDT" {
		t.Fatalf("expected [PULLBACKOKUSDT, SUPPSHORTUSDT], got %+v (drops=%+v)", ctx.CandidateCoins, ctx.CandidateDrops)
	}
	if !containsTag(ctx.CandidateCoins[0].PatternTags, "pullback_reclaim") {
		t.Fatalf("expected pullback_reclaim tag appended on PULLBACKOKUSDT, got %v", ctx.CandidateCoins[0].PatternTags)
	}
	if ctx.CandidateCoins[1].BoardSide != "" || len(ctx.CandidateCoins[1].PatternTags) != 0 {
		t.Fatalf("shadow_supplement candidate BoardSide/PatternTags mutated: %+v", ctx.CandidateCoins[1])
	}
	if _, hasSuppData := ctx.MarketDataMap["SUPPSHORTUSDT"]; !hasSuppData {
		t.Fatalf("expected SUPPSHORTUSDT retained in MarketDataMap after prune")
	}
}

func TestAI500FunnelV2_CustomSendQuotaEndToEnd(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.SelectionMode = "funnel"
	cfg.CoinSource.AI500Limit = 2 // Legacy board size=2 must NOT clamp explicit FunnelSendQuota=3
	cfg.CoinSource.FunnelLongEnabled = boolPtrK(true)
	cfg.CoinSource.FunnelShortEnabled = boolPtrK(true)
	cfg.CoinSource.FunnelRegimeGate = boolPtrK(true)
	cfg.CoinSource.FunnelSendQuota = 3
	engine := NewStrategyEngine(&cfg)

	mkLong := func(sym string, volLast float64) *market.Data {
		return buildFunnelV2MarketData(sym, 100.0, 98.5, 2.0, volLast, 110, 100, true, 97.5, 105.0, 99.0, 98.0, 1.2, 60.0, 100.0, 98.0, 97.0, 0, f64PtrK(0.4), f64PtrK(-0.2), 0.0001)
	}
	mkShort := func(sym string, volLast float64) *market.Data {
		return buildFunnelV2MarketData(sym, 100.0, 101.5, 2.0, volLast, 110, 100, false, 95.0, 102.5, 102.0, 104.0, 1.5, 40.0, 100.0, 103.0, 105.0, 0, f64PtrK(0.4), f64PtrK(0.3), 0.0001)
	}

	// 1. UP with FunnelSendQuota=3: admits 2L + 1S = 3 (3rd/4th longs dropped by rank cutoff, 1 probe short kept).
	ctxUp := &Context{
		FunnelReport: &localdata.FunnelRoundReport{
			Stage0: localdata.Stage0RegimeResult{Regime: localdata.FunnelRegimeUP, RawRegime: localdata.FunnelRegimeUP, B4: 0.72, B1: 0.62, M4: 1.6, Valid4hCount: 120},
		},
		CandidateCoins: []CandidateCoin{
			{Symbol: "UPL1USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.90}},
			{Symbol: "UPL2USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.85}},
			{Symbol: "UPL3USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.80}},
			{Symbol: "UPL4USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.75}},
			{Symbol: "UPS1USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.95}},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":  calmBTCData(),
			"UPL1USDT": mkLong("UPL1USDT", 130),
			"UPL2USDT": mkLong("UPL2USDT", 130),
			"UPL3USDT": mkLong("UPL3USDT", 130),
			"UPL4USDT": mkLong("UPL4USDT", 130),
			"UPS1USDT": mkShort("UPS1USDT", 130),
		},
	}
	applyAI500Stage2Funnel(ctxUp, engine)
	if len(ctxUp.CandidateCoins) != 3 ||
		ctxUp.CandidateCoins[0].Symbol != "UPS1USDT" ||
		ctxUp.CandidateCoins[1].Symbol != "UPL1USDT" ||
		ctxUp.CandidateCoins[2].Symbol != "UPL2USDT" {
		t.Fatalf("UP N=3 expected 2L+1S [UPS1,UPL1,UPL2], got %+v (drops=%+v)", ctxUp.CandidateCoins, ctxUp.CandidateDrops)
	}
	if ctxUp.CandidateDrops["UPL3USDT"] != FunnelDropRankCutoff || ctxUp.CandidateDrops["UPL4USDT"] != FunnelDropRankCutoff {
		t.Fatalf("expected UPL3USDT & UPL4USDT dropped by rank cutoff, got %+v", ctxUp.CandidateDrops)
	}

	// 2. CHOP with FunnelSendQuota=3: admits ceil(3/2)L + ceil(3/2)S = 2L + 2S (3rd long and 3rd short dropped).
	ctxChop := &Context{
		FunnelReport: &localdata.FunnelRoundReport{
			Stage0: localdata.Stage0RegimeResult{Regime: localdata.FunnelRegimeCHOP, RawRegime: localdata.FunnelRegimeCHOP, B4: 0.50, B1: 0.50, M4: 0.0, Valid4hCount: 120},
		},
		CandidateCoins: []CandidateCoin{
			{Symbol: "CHOPL1USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Stage1Score: 0.92}},
			{Symbol: "CHOPL2USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Stage1Score: 0.84}},
			{Symbol: "CHOPL3USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Stage1Score: 0.78}},
			{Symbol: "CHOPS1USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Stage1Score: 0.89}},
			{Symbol: "CHOPS2USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Stage1Score: 0.81}},
			{Symbol: "CHOPS3USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Stage1Score: 0.74}},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":    calmBTCData(),
			"CHOPL1USDT": mkLong("CHOPL1USDT", 130),
			"CHOPL2USDT": mkLong("CHOPL2USDT", 130),
			"CHOPL3USDT": mkLong("CHOPL3USDT", 130),
			"CHOPS1USDT": mkShort("CHOPS1USDT", 130),
			"CHOPS2USDT": mkShort("CHOPS2USDT", 130),
			"CHOPS3USDT": mkShort("CHOPS3USDT", 130),
		},
	}
	applyAI500Stage2Funnel(ctxChop, engine)
	if len(ctxChop.CandidateCoins) != 4 {
		t.Fatalf("CHOP N=3 expected 2L+2S (4 survivors), got %+v (drops=%+v)", ctxChop.CandidateCoins, ctxChop.CandidateDrops)
	}
	longKept, shortKept := 0, 0
	for _, c := range ctxChop.CandidateCoins {
		if c.BoardSide == "long" {
			longKept++
		} else if c.BoardSide == "short" {
			shortKept++
		}
	}
	if longKept != 2 || shortKept != 2 {
		t.Fatalf("CHOP N=3 expected 2L+2S, got %dL+%dS (%+v)", longKept, shortKept, ctxChop.CandidateCoins)
	}
	if ctxChop.CandidateDrops["CHOPL3USDT"] != FunnelDropRankCutoff || ctxChop.CandidateDrops["CHOPS3USDT"] != FunnelDropRankCutoff {
		t.Fatalf("expected CHOPL3USDT & CHOPS3USDT dropped by rank cutoff, got %+v", ctxChop.CandidateDrops)
	}

	// 3. Capped by Stage 1 pool depth: FunnelPoolDepth=1 + FunnelSendQuota=3 in CHOP -> 1L + 1S!
	cfgPool1 := cfg
	cfgPool1.CoinSource.FunnelPoolDepth = 1
	if l, s, tot, _ := ResolveFunnelStage2PromptCaps(cfgPool1.CoinSource, localdata.FunnelRegimeCHOP); l != 1 || s != 1 || tot != 2 {
		t.Fatalf("CHOP N=3 pool_depth=1 expected (1,1,2), got (%d,%d,%d)", l, s, tot)
	}
}

func TestAI500FunnelV2_Stage2G4RoomRRPreFilter_QuotaPromotionStopZeroAndToggle(t *testing.T) {
	// 1. LONG SIDE (UP regime, auto quota = 2L / 0S):
	//    - LONGBADRRUSDT (rank #1, score 0.92): stopPct=3.5% in [1.5%,5.0%], room4hPct=2.8% >= 2.5% -> PASSES L5,
	//      but room4h = 0.80R < 1.20R -> DROPPED pre-truncation by funnel_s2_g4_room_rr!
	//    - LONGBOUNDEDOKUSDT (rank #2, score 0.85): stopPct=2.5%, room4hPct=3.0% (1.20R) -> PASSES G4 (slot #1)!
	//    - LONGUNBOUNDEDUSDT (rank #3, score 0.78): stopPct=2.5%, unbounded 4h room -> PASSES G4 and PROMOTED into slot #2!
	//    - LONGCUTOFFUSDT (rank #4, score 0.70): unbounded 4h room -> PASSES G4, dropped by rank cutoff.
	mkLongCase := func() (map[string]*market.Data, []CandidateCoin) {
		badRR := buildFunnelV2MarketData("LONGBADRRUSDT", 100.0, 98.5, 2.0, 120, 110, 100, true, 96.5, 105.0, 99.0, 98.0, 1.2, 60.0, 100.0, 98.0, 97.0, 102.8, f64PtrK(0.4), f64PtrK(-0.2), 0.0001)
		boundedOK := buildFunnelV2MarketData("LONGBOUNDEDOKUSDT", 100.0, 98.5, 2.0, 120, 110, 100, true, 97.5, 105.0, 99.0, 98.0, 1.2, 60.0, 100.0, 98.0, 97.0, 103.0, f64PtrK(0.4), f64PtrK(-0.2), 0.0001)
		unboundedOK := buildFunnelV2MarketData("LONGUNBOUNDEDUSDT", 100.0, 98.5, 2.0, 120, 110, 100, true, 97.5, 105.0, 99.0, 98.0, 1.2, 60.0, 100.0, 98.0, 97.0, 0, f64PtrK(0.4), f64PtrK(-0.2), 0.0001)
		cutoffOK := buildFunnelV2MarketData("LONGCUTOFFUSDT", 100.0, 98.5, 2.0, 120, 110, 100, true, 97.5, 105.0, 99.0, 98.0, 1.2, 60.0, 100.0, 98.0, 97.0, 0, f64PtrK(0.4), f64PtrK(-0.2), 0.0001)
		md := map[string]*market.Data{
			"BTCUSDT":           calmBTCData(),
			"LONGBADRRUSDT":     badRR,
			"LONGBOUNDEDOKUSDT": boundedOK,
			"LONGUNBOUNDEDUSDT": unboundedOK,
			"LONGCUTOFFUSDT":    cutoffOK,
		}
		coins := []CandidateCoin{
			{Symbol: "LONGBADRRUSDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.92}},
			{Symbol: "LONGBOUNDEDOKUSDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.85}},
			{Symbol: "LONGUNBOUNDEDUSDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.78}},
			{Symbol: "LONGCUTOFFUSDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.70}},
		}
		return md, coins
	}

	cfgUp := store.GetDefaultStrategyConfig("en")
	cfgUp.CoinSource.SourceType = "ai500"
	cfgUp.CoinSource.UseAI500 = true
	cfgUp.CoinSource.SelectionMode = "funnel"
	cfgUp.CoinSource.FunnelLongEnabled = boolPtrK(true)
	cfgUp.CoinSource.FunnelShortEnabled = boolPtrK(true)
	cfgUp.CoinSource.FunnelRegimeGate = boolPtrK(true)
	cfgUp.CoinSource.FunnelSendQuota = 3 // 2 trend slots + 1 counter-trend probe slot
	engineUp := NewStrategyEngine(&cfgUp)

	upRep := &localdata.FunnelRoundReport{
		Stage0: localdata.Stage0RegimeResult{Regime: localdata.FunnelRegimeUP, RawRegime: localdata.FunnelRegimeUP, B4: 0.72, B1: 0.62, M4: 1.5, Valid4hCount: 120},
	}
	mdLong, coinsLong := mkLongCase()
	ctxLongOn := &Context{FunnelReport: upRep, CandidateCoins: coinsLong, MarketDataMap: mdLong}
	applyAI500Stage2Funnel(ctxLongOn, engineUp)

	if len(ctxLongOn.CandidateCoins) != 2 ||
		ctxLongOn.CandidateCoins[0].Symbol != "LONGBOUNDEDOKUSDT" ||
		ctxLongOn.CandidateCoins[1].Symbol != "LONGUNBOUNDEDUSDT" {
		t.Fatalf("expected UP G4 pre-filter to promote [LONGBOUNDEDOKUSDT, LONGUNBOUNDEDUSDT], got %+v (drops=%+v)",
			ctxLongOn.CandidateCoins, ctxLongOn.CandidateDrops)
	}
	if ctxLongOn.CandidateDrops["LONGBADRRUSDT"] != FunnelDropG4RoomRR {
		t.Fatalf("LONGBADRRUSDT drop = %q, want %q", ctxLongOn.CandidateDrops["LONGBADRRUSDT"], FunnelDropG4RoomRR)
	}
	if !strings.Contains(ctxLongOn.FunnelStage2Meta["LONGBADRRUSDT"].GateSummary, "L5:pass") ||
		!strings.Contains(ctxLongOn.FunnelStage2Meta["LONGBADRRUSDT"].GateSummary, "G4:fail") {
		t.Fatalf("expected L5:pass and G4:fail on LONGBADRRUSDT, got %q", ctxLongOn.FunnelStage2Meta["LONGBADRRUSDT"].GateSummary)
	}
	if ctxLongOn.CandidateDrops["LONGCUTOFFUSDT"] != FunnelDropRankCutoff {
		t.Fatalf("LONGCUTOFFUSDT drop = %q, want %q", ctxLongOn.CandidateDrops["LONGCUTOFFUSDT"], FunnelDropRankCutoff)
	}

	// Verify long stopPct <= 0 (price undercut all completed 15m lows) is dropped by G4 even when L5 is bypassed.
	noStopLong := buildFunnelV2MarketData("LONGNOSTOPUSDT", 100.0, 98.5, 2.0, 130, 110, 100, true, 97.5, 105.0, 99.0, 98.0, 1.2, 60.0, 100.0, 98.0, 97.0, 0, f64PtrK(0.4), f64PtrK(-0.2), 0.0001)
	bars15Long := noStopLong.TimeframeData["15m"].FullKlines
	for i := 0; i < 25; i++ {
		bars15Long[i].Open = 100.8
		bars15Long[i].High = 101.6
		bars15Long[i].Low = 100.6
		bars15Long[i].Close = 101.4
	}
	for k := 16; k <= 20; k++ {
		bars15Long[k].Low = 101.0
	}
	bars15Long[18].Low = 100.5
	for k := 10; k <= 14; k++ {
		bars15Long[k].High = 103.0
	}
	bars15Long[12].High = 105.0

	cfgLongL5Off := cfgUp
	cfgLongL5Off.CoinSource.FunnelStage2Gates = &store.FunnelStage2GateConfig{L5Room: boolPtrK(false)}
	ctxNoStopLong := &Context{
		FunnelReport:   upRep,
		CandidateCoins: []CandidateCoin{{Symbol: "LONGNOSTOPUSDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "UP", Stage1Score: 0.90}}},
		MarketDataMap:  map[string]*market.Data{"BTCUSDT": calmBTCData(), "LONGNOSTOPUSDT": noStopLong},
	}
	applyAI500Stage2Funnel(ctxNoStopLong, NewStrategyEngine(&cfgLongL5Off))
	if len(ctxNoStopLong.CandidateCoins) != 0 || ctxNoStopLong.CandidateDrops["LONGNOSTOPUSDT"] != FunnelDropG4RoomRR {
		t.Fatalf("expected stopPct<=0 long dropped by %q when L5 bypassed, got coins=%+v drops=%+v",
			FunnelDropG4RoomRR, ctxNoStopLong.CandidateCoins, ctxNoStopLong.CandidateDrops)
	}

	// Switch OFF on long side restores old behavior (LONGBADRRUSDT survives at slot #1, LONGUNBOUNDEDUSDT pushed to rank cutoff).
	cfgUpOff := cfgUp
	cfgUpOff.CoinSource.FunnelStage2Gates = &store.FunnelStage2GateConfig{G4RoomRR: boolPtrK(false)}
	mdLongOff, coinsLongOff := mkLongCase()
	ctxLongOff := &Context{FunnelReport: upRep, CandidateCoins: coinsLongOff, MarketDataMap: mdLongOff}
	applyAI500Stage2Funnel(ctxLongOff, NewStrategyEngine(&cfgUpOff))
	if len(ctxLongOff.CandidateCoins) != 2 ||
		ctxLongOff.CandidateCoins[0].Symbol != "LONGBADRRUSDT" ||
		ctxLongOff.CandidateCoins[1].Symbol != "LONGBOUNDEDOKUSDT" {
		t.Fatalf("expected G4RoomRR=false to restore [LONGBADRRUSDT, LONGBOUNDEDOKUSDT], got %+v (drops=%+v)",
			ctxLongOff.CandidateCoins, ctxLongOff.CandidateDrops)
	}
	if !strings.Contains(ctxLongOff.FunnelStage2Meta["LONGBADRRUSDT"].GateSummary, "G4:bypass") {
		t.Fatalf("expected G4:bypass on LONGBADRRUSDT when switch off, got %q", ctxLongOff.FunnelStage2Meta["LONGBADRRUSDT"].GateSummary)
	}
	if ctxLongOff.CandidateDrops["LONGUNBOUNDEDUSDT"] != FunnelDropRankCutoff {
		t.Fatalf("expected LONGUNBOUNDEDUSDT dropped by rank cutoff when switch off, got %+v", ctxLongOff.CandidateDrops)
	}

	// 2. SHORT SIDE (DOWN regime, auto quota = 0L / 2S):
	//    - SHORTNOSTOPUSDT (rank #1, score 0.96): price spiked above all completed 15m highs -> stopOK=false, stopPct=0 -> DROPPED by G4!
	//    - SHORTBADRRUSDT (rank #2, score 0.91): stopPct=2.5%, room4hPct=2.0% (0.80R < 1.20R) -> DROPPED by G4!
	//    - SHORTNARROWOKUSDT (rank #3, score 0.85): stopPct=1.0% (<1.5%), room4hPct=1.4% (<2.5%, 1.40R >= 1.20R) -> PROMOTED to slot #1
	//      (proves NO absolute room>=2.5% or stop>=1.5% threshold is imposed on shorts)!
	//    - SHORTWIDEUNBOUNDEDUSDT (rank #4, score 0.79): stopPct=6.0% (>5.0%), unbounded 4h room -> PROMOTED to slot #2
	//      (proves NO absolute stopPct<=5.0% threshold is imposed on shorts and unbounded passes)!
	//    - SHORTWIDECUTOFFUSDT (rank #5, score 0.72): stopPct=6.0% (>5.0%), room4hPct=7.5% (1.25R >= 1.20R) -> PASSES G4, dropped by rank cutoff.
	mkShortCase := func() (map[string]*market.Data, []CandidateCoin) {
		noStopShort := buildFunnelV2MarketData("SHORTNOSTOPUSDT", 100.0, 101.5, 2.0, 120, 110, 100, false, 95.0, 102.5, 102.0, 104.0, 1.5, 40.0, 100.0, 103.0, 105.0, 0, f64PtrK(-0.2), f64PtrK(0.3), -0.0001)
		bars15Short := noStopShort.TimeframeData["15m"].FullKlines
		for i := 0; i < 25; i++ {
			bars15Short[i].Open = 99.0
			bars15Short[i].High = 99.2
			bars15Short[i].Low = 98.2
			bars15Short[i].Close = 98.5
		}
		for k := 16; k <= 20; k++ {
			bars15Short[k].Low = 96.0
		}
		bars15Short[18].Low = 95.0
		for k := 10; k <= 14; k++ {
			bars15Short[k].High = 99.1
		}
		bars15Short[12].High = 99.5

		badRRShort := buildFunnelV2MarketData("SHORTBADRRUSDT", 100.0, 101.5, 2.0, 120, 110, 100, false, 95.0, 102.5, 102.0, 104.0, 1.5, 40.0, 100.0, 103.0, 105.0, 98.0, f64PtrK(-0.2), f64PtrK(0.3), -0.0001)
		narrowOKShort := buildFunnelV2MarketData("SHORTNARROWOKUSDT", 100.0, 101.5, 2.0, 120, 110, 100, false, 95.0, 101.0, 102.0, 104.0, 1.5, 40.0, 100.0, 103.0, 105.0, 98.6, f64PtrK(-0.2), f64PtrK(0.3), -0.0001)
		wideUnboundedShort := buildFunnelV2MarketData("SHORTWIDEUNBOUNDEDUSDT", 100.0, 101.5, 2.0, 120, 110, 100, false, 95.0, 106.0, 102.0, 104.0, 1.5, 40.0, 100.0, 103.0, 105.0, 0, f64PtrK(-0.2), f64PtrK(0.3), -0.0001)
		wideCutoffShort := buildFunnelV2MarketData("SHORTWIDECUTOFFUSDT", 100.0, 101.5, 2.0, 120, 110, 100, false, 95.0, 106.0, 102.0, 104.0, 1.5, 40.0, 100.0, 103.0, 105.0, 92.5, f64PtrK(-0.2), f64PtrK(0.3), -0.0001)

		md := map[string]*market.Data{
			"BTCUSDT":                calmBTCData(),
			"SHORTNOSTOPUSDT":        noStopShort,
			"SHORTBADRRUSDT":         badRRShort,
			"SHORTNARROWOKUSDT":      narrowOKShort,
			"SHORTWIDEUNBOUNDEDUSDT": wideUnboundedShort,
			"SHORTWIDECUTOFFUSDT":    wideCutoffShort,
		}
		coins := []CandidateCoin{
			{Symbol: "SHORTNOSTOPUSDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Stage1Score: 0.96}},
			{Symbol: "SHORTBADRRUSDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Stage1Score: 0.91}},
			{Symbol: "SHORTNARROWOKUSDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Stage1Score: 0.85}},
			{Symbol: "SHORTWIDEUNBOUNDEDUSDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Stage1Score: 0.79}},
			{Symbol: "SHORTWIDECUTOFFUSDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Stage1Score: 0.72}},
		}
		return md, coins
	}

	downRep := &localdata.FunnelRoundReport{
		Stage0: localdata.Stage0RegimeResult{Regime: localdata.FunnelRegimeDOWN, RawRegime: localdata.FunnelRegimeDOWN, B4: 0.25, B1: 0.35, M4: -1.8, Valid4hCount: 120},
	}
	mdShort, coinsShort := mkShortCase()
	ctxShortOn := &Context{FunnelReport: downRep, CandidateCoins: coinsShort, MarketDataMap: mdShort}
	applyAI500Stage2Funnel(ctxShortOn, engineUp)

	if len(ctxShortOn.CandidateCoins) != 2 ||
		ctxShortOn.CandidateCoins[0].Symbol != "SHORTNARROWOKUSDT" ||
		ctxShortOn.CandidateCoins[1].Symbol != "SHORTWIDEUNBOUNDEDUSDT" {
		t.Fatalf("expected DOWN G4 pre-filter to promote [SHORTNARROWOKUSDT, SHORTWIDEUNBOUNDEDUSDT], got %+v (drops=%+v)",
			ctxShortOn.CandidateCoins, ctxShortOn.CandidateDrops)
	}
	if ctxShortOn.CandidateDrops["SHORTNOSTOPUSDT"] != FunnelDropG4RoomRR {
		t.Fatalf("SHORTNOSTOPUSDT drop = %q, want %q", ctxShortOn.CandidateDrops["SHORTNOSTOPUSDT"], FunnelDropG4RoomRR)
	}
	if ctxShortOn.CandidateDrops["SHORTBADRRUSDT"] != FunnelDropG4RoomRR {
		t.Fatalf("SHORTBADRRUSDT drop = %q, want %q", ctxShortOn.CandidateDrops["SHORTBADRRUSDT"], FunnelDropG4RoomRR)
	}
	if !ctxShortOn.FunnelStage2Meta["SHORTWIDECUTOFFUSDT"].Stage2Pass ||
		ctxShortOn.CandidateDrops["SHORTWIDECUTOFFUSDT"] != FunnelDropRankCutoff {
		t.Fatalf("expected bounded wide-stop (6.0%%, 1.25R) short to pass Stage 2 G4 and drop only by rank cutoff, got meta=%+v drops=%+v",
			ctxShortOn.FunnelStage2Meta["SHORTWIDECUTOFFUSDT"], ctxShortOn.CandidateDrops)
	}

	// Switch OFF on short side restores old behavior (SHORTNOSTOPUSDT & SHORTBADRRUSDT fill the 2 DOWN slots).
	mdShortOff, coinsShortOff := mkShortCase()
	ctxShortOff := &Context{FunnelReport: downRep, CandidateCoins: coinsShortOff, MarketDataMap: mdShortOff}
	applyAI500Stage2Funnel(ctxShortOff, NewStrategyEngine(&cfgUpOff))
	if len(ctxShortOff.CandidateCoins) != 2 ||
		ctxShortOff.CandidateCoins[0].Symbol != "SHORTNOSTOPUSDT" ||
		ctxShortOff.CandidateCoins[1].Symbol != "SHORTBADRRUSDT" {
		t.Fatalf("expected G4RoomRR=false on DOWN shorts to restore [SHORTNOSTOPUSDT, SHORTBADRRUSDT], got %+v (drops=%+v)",
			ctxShortOff.CandidateCoins, ctxShortOff.CandidateDrops)
	}
	if !strings.Contains(ctxShortOff.FunnelStage2Meta["SHORTNOSTOPUSDT"].GateSummary, "G4:bypass") ||
		!strings.Contains(ctxShortOff.FunnelStage2Meta["SHORTBADRRUSDT"].GateSummary, "G4:bypass") {
		t.Fatalf("expected G4:bypass on both non-compliant shorts when switch off, got noStop=%q badRR=%q",
			ctxShortOff.FunnelStage2Meta["SHORTNOSTOPUSDT"].GateSummary,
			ctxShortOff.FunnelStage2Meta["SHORTBADRRUSDT"].GateSummary)
	}
}

func TestAI500FunnelV2_RegimeProbeQuotaSplitsStage2AndPostLLM(t *testing.T) {
	mkLong := func(sym string, volLast, pivot4h float64) *market.Data {
		return buildFunnelV2MarketData(sym, 100.0, 98.5, 2.0, volLast, 110, 100, true, 97.5, 105.0, 99.0, 98.0, 1.2, 60.0, 100.0, 98.0, 97.0, pivot4h, f64PtrK(0.4), f64PtrK(-0.2), 0.0001)
	}
	mkShort := func(sym string, volLast, pivot4h float64) *market.Data {
		return buildFunnelV2MarketData(sym, 100.0, 101.5, 2.0, volLast, 110, 100, false, 95.0, 102.5, 102.0, 104.0, 1.5, 40.0, 100.0, 103.0, 105.0, pivot4h, f64PtrK(0.4), f64PtrK(0.3), 0.0001)
	}
	countSides := func(coins []CandidateCoin) (l, s int) {
		for _, c := range coins {
			if c.BoardSide == "long" {
				l++
			} else if c.BoardSide == "short" {
				s++
			}
		}
		return l, s
	}

	baseCfg := store.GetDefaultStrategyConfig("en")
	baseCfg.CoinSource.SourceType = "ai500"
	baseCfg.CoinSource.UseAI500 = true
	baseCfg.CoinSource.SelectionMode = "funnel"
	baseCfg.CoinSource.FunnelLongEnabled = boolPtrK(true)
	baseCfg.CoinSource.FunnelShortEnabled = boolPtrK(true)
	baseCfg.CoinSource.FunnelRegimeGate = boolPtrK(true)
	baseCfg.CoinSource.FunnelSendQuota = 4
	engineQ4 := NewStrategyEngine(&baseCfg)

	// 1. DOWN with funnel_send_quota=4 => 3 short + 1 long (total 4), AND Stage 2 gates stay unchanged on probe longs:
	//    - DPROBEL_FAILL2 has highest Stage1Score (0.98) but VolRatio15m=0.45 < 0.60 -> MUST fail L2 (no probe gate relaxation!).
	//    - DPROBEL1 (0.60, lower than all 4 shorts!) fills the reserved 1 long probe slot.
	//    - DPROBEL2 (0.58) is dropped by rank cutoff (probe cap = 1).
	//    - DSH1..DSH3 fill the 3 trend short slots; DSH4 (0.70 > DPROBEL1 0.60) is dropped by rank cutoff (trend cap = 3).
	ctxDown4 := &Context{
		FunnelReport: &localdata.FunnelRoundReport{
			Stage0: localdata.Stage0RegimeResult{Regime: localdata.FunnelRegimeDOWN, RawRegime: localdata.FunnelRegimeDOWN, B4: 0.25, B1: 0.35, M4: -1.8, Valid4hCount: 120},
		},
		CandidateCoins: []CandidateCoin{
			{Symbol: "DPROBELFAILL2USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.98}},
			{Symbol: "DPROBEL1USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.60}},
			{Symbol: "DPROBEL2USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.58}},
			{Symbol: "DSH1USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Archetype: localdata.PatternShortDowntrend, Stage1Score: 0.90}},
			{Symbol: "DSH2USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Archetype: localdata.PatternShortDowntrend, Stage1Score: 0.85}},
			{Symbol: "DSH3USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Archetype: localdata.PatternShortDowntrend, Stage1Score: 0.80}},
			{Symbol: "DSH4USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: "DOWN", Archetype: localdata.PatternShortDowntrend, Stage1Score: 0.70}},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":           calmBTCData(),
			"DPROBELFAILL2USDT": mkLong("DPROBELFAILL2USDT", 45 /*fails L2*/, 103.5),
			"DPROBEL1USDT":      mkLong("DPROBEL1USDT", 130, 103.5),
			"DPROBEL2USDT":      mkLong("DPROBEL2USDT", 130, 103.5),
			"DSH1USDT":          mkShort("DSH1USDT", 130, 0),
			"DSH2USDT":          mkShort("DSH2USDT", 130, 0),
			"DSH3USDT":          mkShort("DSH3USDT", 130, 0),
			"DSH4USDT":          mkShort("DSH4USDT", 130, 0),
		},
	}
	applyAI500Stage2Funnel(ctxDown4, engineQ4)
	if gotL, gotS := countSides(ctxDown4.CandidateCoins); gotL != 1 || gotS != 3 || len(ctxDown4.CandidateCoins) != 4 {
		t.Fatalf("DOWN quota=4 expected 1L+3S (4 total), got %dL+%dS (%+v, drops=%+v)",
			gotL, gotS, ctxDown4.CandidateCoins, ctxDown4.CandidateDrops)
	}
	if ctxDown4.CandidateDrops["DPROBELFAILL2USDT"] != FunnelDropL2Volume {
		t.Fatalf("expected probe long failing L2 rejected by %q, got %q", FunnelDropL2Volume, ctxDown4.CandidateDrops["DPROBELFAILL2USDT"])
	}
	if ctxDown4.CandidateDrops["DPROBEL2USDT"] != FunnelDropRankCutoff || ctxDown4.CandidateDrops["DSH4USDT"] != FunnelDropRankCutoff {
		t.Fatalf("expected 2nd probe long and 4th trend short dropped by rank cutoff, got %+v", ctxDown4.CandidateDrops)
	}

	// Verify post-LLM kernel validation on surviving counter-trend probe DPROBEL1USDT is UNCHANGED:
	// - 4h barrier at 103.5 (room4h = 3.5%): StopLoss 96.5 (stopDist = 3.5 -> R:R = 1.00 < 1.20) MUST fail G4!
	// - Cross-side open_short on DPROBEL1USDT (BoardSide="long") MUST fail board gate!
	// - Compliant open_long with StopLoss 97.4 (stopDist = 2.6 -> real 4h R:R = 3.5/2.6 = 1.35 >= 1.20) passes!
	gates := decisionGateParams{
		minRiskRewardRatio:    1.25,
		minPositionSize:       12,
		minConfidence:         75,
		maxRiskPerTradePct:    2.5,
		requireStructuralStop: true,
		guardPricingMode:      true,
		p43HardGates:          true,
		symmetricShortGates:   true,
		ai500FunnelV2:         true,
		priceOf: func(sym string) (float64, bool) {
			if d := ctxDown4.MarketDataMap[sym]; d != nil {
				return d.CurrentPrice, true
			}
			return 0, false
		},
		checksOf: func(sym string) *primaryChecks {
			if d := ctxDown4.MarketDataMap[sym]; d != nil {
				return computePrimaryChecks(d, "15m")
			}
			return nil
		},
		marketDataOf: func(sym string) *market.Data { return ctxDown4.MarketDataMap[sym] },
		candidateMetaOf: func(sym string) (candidateMeta, bool) {
			for _, c := range ctxDown4.CandidateCoins {
				if c.Symbol == sym {
					return candidateMeta{BoardSide: c.BoardSide, PatternTags: c.PatternTags}, true
				}
			}
			return candidateMeta{}, false
		},
	}
	badG4Probe := Decision{Symbol: "DPROBEL1USDT", Action: "open_long", Leverage: 10, PositionSizeUSD: 200, StopLoss: 96.5, TakeProfit: 106.0, Confidence: 80}
	if err := validateDecision(&badG4Probe, 1000, 20, 20, 5, 3, gates); err == nil {
		t.Fatalf("expected counter-trend probe failing post-LLM 4h G4 R:R (<1.20) to be rejected")
	}
	crossProbe := Decision{Symbol: "DPROBEL1USDT", Action: "open_short", Leverage: 10, PositionSizeUSD: 200, StopLoss: 102.6, TakeProfit: 95.0, Confidence: 80}
	if err := validateDecision(&crossProbe, 1000, 20, 20, 5, 3, gates); err == nil {
		t.Fatalf("expected cross-side open_short on long probe candidate to be rejected")
	}
	goodProbe := Decision{Symbol: "DPROBEL1USDT", Action: "open_long", Leverage: 10, PositionSizeUSD: 200, StopLoss: 97.4, TakeProfit: 104.0, Confidence: 80}
	if err := validateDecision(&goodProbe, 1000, 20, 20, 5, 3, gates); err != nil {
		t.Fatalf("expected valid counter-trend probe open_long to pass post-LLM validation, got: %v", err)
	}

	// 2. UP with funnel_send_quota=4 => 3 long + 1 short (total 4).
	mkMixed7 := func(reg string) *Context {
		return &Context{
			FunnelReport: &localdata.FunnelRoundReport{
				Stage0: localdata.Stage0RegimeResult{Regime: reg, RawRegime: reg, B4: 0.70, B1: 0.60, M4: 1.5, Valid4hCount: 120},
			},
			CandidateCoins: []CandidateCoin{
				{Symbol: "L1USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: reg, Stage1Score: 0.92}},
				{Symbol: "L2USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: reg, Stage1Score: 0.88}},
				{Symbol: "L3USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: reg, Stage1Score: 0.84}},
				{Symbol: "L4USDT", BoardSide: "long", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: reg, Stage1Score: 0.80}},
				{Symbol: "S1USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: reg, Stage1Score: 0.70}},
				{Symbol: "S2USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: reg, Stage1Score: 0.65}},
				{Symbol: "S3USDT", BoardSide: "short", Sources: []string{"ai500"}, FunnelOrigin: &FunnelCandidateMeta{Regime: reg, Stage1Score: 0.60}},
			},
			MarketDataMap: map[string]*market.Data{
				"BTCUSDT": calmBTCData(),
				"L1USDT":  mkLong("L1USDT", 130, 0),
				"L2USDT":  mkLong("L2USDT", 130, 0),
				"L3USDT":  mkLong("L3USDT", 130, 0),
				"L4USDT":  mkLong("L4USDT", 130, 0),
				"S1USDT":  mkShort("S1USDT", 130, 0),
				"S2USDT":  mkShort("S2USDT", 130, 0),
				"S3USDT":  mkShort("S3USDT", 130, 0),
			},
		}
	}
	ctxUp4 := mkMixed7(localdata.FunnelRegimeUP)
	applyAI500Stage2Funnel(ctxUp4, engineQ4)
	if gotL, gotS := countSides(ctxUp4.CandidateCoins); gotL != 3 || gotS != 1 || len(ctxUp4.CandidateCoins) != 4 {
		t.Fatalf("UP quota=4 expected 3L+1S (4 total), got %dL+%dS (%+v)", gotL, gotS, ctxUp4.CandidateCoins)
	}

	// 3. CHOP with funnel_send_quota=4 => 2 long + 2 short (unchanged).
	ctxChop4 := mkMixed7(localdata.FunnelRegimeCHOP)
	applyAI500Stage2Funnel(ctxChop4, engineQ4)
	if gotL, gotS := countSides(ctxChop4.CandidateCoins); gotL != 2 || gotS != 2 || len(ctxChop4.CandidateCoins) != 4 {
		t.Fatalf("CHOP quota=4 expected 2L+2S (4 total), got %dL+%dS (%+v)", gotL, gotS, ctxChop4.CandidateCoins)
	}

	// 4. quota=1 => trend only, no probe (UP 1L+0S, DOWN 0L+1S).
	cfgQ1 := baseCfg
	cfgQ1.CoinSource.FunnelSendQuota = 1
	engineQ1 := NewStrategyEngine(&cfgQ1)
	ctxUp1 := mkMixed7(localdata.FunnelRegimeUP)
	applyAI500Stage2Funnel(ctxUp1, engineQ1)
	if gotL, gotS := countSides(ctxUp1.CandidateCoins); gotL != 1 || gotS != 0 || len(ctxUp1.CandidateCoins) != 1 {
		t.Fatalf("UP quota=1 expected 1L+0S, got %dL+%dS (%+v)", gotL, gotS, ctxUp1.CandidateCoins)
	}
	ctxDown1 := mkMixed7(localdata.FunnelRegimeDOWN)
	applyAI500Stage2Funnel(ctxDown1, engineQ1)
	if gotL, gotS := countSides(ctxDown1.CandidateCoins); gotL != 0 || gotS != 1 || len(ctxDown1.CandidateCoins) != 1 {
		t.Fatalf("DOWN quota=1 expected 0L+1S, got %dL+%dS (%+v)", gotL, gotS, ctxDown1.CandidateCoins)
	}

	// 5. Regime gate OFF with funnel_send_quota=4 => pure score merge (4 highest-scoring longs L1..L4 win all 4 slots).
	cfgUngated := baseCfg
	cfgUngated.CoinSource.FunnelRegimeGate = boolPtrK(false)
	engineUngated := NewStrategyEngine(&cfgUngated)
	ctxUngated := mkMixed7(localdata.FunnelRegimeUP)
	applyAI500Stage2Funnel(ctxUngated, engineUngated)
	if gotL, gotS := countSides(ctxUngated.CandidateCoins); gotL != 4 || gotS != 0 || len(ctxUngated.CandidateCoins) != 4 {
		t.Fatalf("Ungated quota=4 expected top-4 by score (4L+0S), got %dL+%dS (%+v)", gotL, gotS, ctxUngated.CandidateCoins)
	}
}

func TestAI500FunnelV2_Stage2ChopLongL2RelaxedToBaseGates(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.SelectionMode = "funnel"
	cfg.CoinSource.FunnelLongEnabled = boolPtrK(true)
	cfg.CoinSource.FunnelShortEnabled = boolPtrK(false)
	cfg.CoinSource.FunnelRegimeGate = boolPtrK(true)
	cfg.CoinSource.FunnelSendQuota = 4 // ceil(4/2) = 2L in CHOP so both valid cases fit without rank cutoff
	engine := NewStrategyEngine(&cfg)

	// 1. CHOPLOWTBRUSDT: TBR_1h = 0.45 (< 0.50), VolRatio15m = 60/100 = 0.60 (exact base floor),
	//    VolRatio1h_agg = (3*100 + 60)/400 = 0.90 (>= 0.80, < 1.10) -> PASSES L2 in CHOP!
	lowTBR := buildFunnelV2MarketData(
		"CHOPLOWTBRUSDT", 100.0,
		98.5, 2.0, 60, 100, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.2, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.4), f64PtrK(-0.2), 0.0001,
	)
	for i := range lowTBR.TimeframeData["15m"].FullKlines {
		lowTBR.TimeframeData["15m"].FullKlines[i].TakerBuyQuoteVolume = 450_000
	}

	// 2. CHOPNOTBRUSDT: TBR_1h == nil (no flow data and 15m QuoteVolume=0 so fallback is nil),
	//    VolRatio1h_agg = (3*80 + 80)/400 = 0.80 (exact base floor, < 1.10 old fallback),
	//    VolRatio15m = 80/97.0 = 0.8247 >= 0.60 -> PASSES L2 in CHOP without 1.10 fallback!
	noTBR := buildFunnelV2MarketData(
		"CHOPNOTBRUSDT", 100.0,
		98.5, 2.0, 80, 80, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.2, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.4), f64PtrK(-0.2), 0.0001,
	)
	for i := range noTBR.TimeframeData["15m"].FullKlines {
		noTBR.TimeframeData["15m"].FullKlines[i].QuoteVolume = 0
		noTBR.TimeframeData["15m"].FullKlines[i].TakerBuyQuoteVolume = 0
	}

	// 3. CHOPFAILVOL15USDT: VolRatio15m = 59/100 = 0.59 (< 0.60 base floor) -> FAILS L2!
	failVol15 := buildFunnelV2MarketData(
		"CHOPFAILVOL15USDT", 100.0,
		98.5, 2.0, 59, 100, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.2, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.4), f64PtrK(-0.2), 0.0001,
	)

	// 4. CHOPFAILVOLAGGUSDT: VolRatio1h_agg = (3*76 + 88)/400 = 0.79 (< 0.80 base floor),
	//    VolRatio15m = 88/96.4 = 0.9128 >= 0.60 -> FAILS L2!
	failVolAgg := buildFunnelV2MarketData(
		"CHOPFAILVOLAGGUSDT", 100.0,
		98.5, 2.0, 88, 76, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.2, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.4), f64PtrK(-0.2), 0.0001,
	)

	ctx := &Context{
		FunnelReport: &localdata.FunnelRoundReport{
			Stage0: localdata.Stage0RegimeResult{Regime: localdata.FunnelRegimeCHOP, RawRegime: localdata.FunnelRegimeCHOP, B4: 0.50, B1: 0.50, M4: 0.0, Valid4hCount: 120},
		},
		CandidateCoins: []CandidateCoin{
			{
				Symbol: "CHOPLOWTBRUSDT", Sources: []string{"ai500"}, BoardSide: "long",
				FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.82, TakerBuyShare1h: f64PtrK(0.45)},
			},
			{
				Symbol: "CHOPNOTBRUSDT", Sources: []string{"ai500"}, BoardSide: "long",
				FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.78, TakerBuyShare1h: nil},
			},
			{
				Symbol: "CHOPFAILVOL15USDT", Sources: []string{"ai500"}, BoardSide: "long",
				FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.90},
			},
			{
				Symbol: "CHOPFAILVOLAGGUSDT", Sources: []string{"ai500"}, BoardSide: "long",
				FunnelOrigin: &FunnelCandidateMeta{Regime: "CHOP", Archetype: localdata.PatternFunnelLong, Stage1Score: 0.88},
			},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":            calmBTCData(),
			"CHOPLOWTBRUSDT":     lowTBR,
			"CHOPNOTBRUSDT":      noTBR,
			"CHOPFAILVOL15USDT":  failVol15,
			"CHOPFAILVOLAGGUSDT": failVolAgg,
		},
	}

	applyAI500Stage2Funnel(ctx, engine)

	if len(ctx.CandidateCoins) != 2 ||
		ctx.CandidateCoins[0].Symbol != "CHOPLOWTBRUSDT" ||
		ctx.CandidateCoins[1].Symbol != "CHOPNOTBRUSDT" {
		t.Fatalf("expected [CHOPLOWTBRUSDT, CHOPNOTBRUSDT] to pass CHOP L2 base gates, got %+v (drops=%+v)",
			ctx.CandidateCoins, ctx.CandidateDrops)
	}
	if ctx.FunnelStage2Meta["CHOPNOTBRUSDT"].TakerBuyShare1h != nil {
		t.Fatalf("expected CHOPNOTBRUSDT TakerBuyShare1h to remain nil, got %v", *ctx.FunnelStage2Meta["CHOPNOTBRUSDT"].TakerBuyShare1h)
	}
	if ctx.CandidateDrops["CHOPFAILVOL15USDT"] != FunnelDropL2Volume ||
		ctx.CandidateDrops["CHOPFAILVOLAGGUSDT"] != FunnelDropL2Volume {
		t.Fatalf("expected base L2 floors (Vol15m>=0.60, Vol1hAgg>=0.80) enforced in CHOP, got drops=%+v", ctx.CandidateDrops)
	}
}
