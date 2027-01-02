package kernel

import (
	"math"
	"strings"
	"testing"
	"time"

	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
)

func makeP1FunnelGates(dataMap map[string]*market.Data, coins []CandidateCoin) decisionGateParams {
	return decisionGateParams{
		minRiskRewardRatio:    1.8,
		minPositionSize:       12,
		minConfidence:         75,
		minCodeConfidence:     75,
		maxRiskPerTradePct:    2.5,
		minStopATRMultiple:    1.2,
		requireStructuralStop: true,
		guardPricingMode:      true,
		p43HardGates:          true,
		symmetricShortGates:   true,
		ai500FunnelV2:         true,
		priceOf: func(sym string) (float64, bool) {
			if d := dataMap[sym]; d != nil && d.CurrentPrice > 0 {
				return d.CurrentPrice, true
			}
			return 0, false
		},
		checksOf: func(sym string) *primaryChecks {
			if d := dataMap[sym]; d != nil {
				return computePrimaryChecks(d, "15m")
			}
			return nil
		},
		marketDataOf: func(sym string) *market.Data {
			return dataMap[sym]
		},
		candidateMetaOf: func(sym string) (candidateMeta, bool) {
			for _, c := range coins {
				if c.Symbol == sym {
					return candidateMeta{BoardSide: c.BoardSide, PatternTags: c.PatternTags}, true
				}
			}
			return candidateMeta{}, false
		},
	}
}

func TestP1_PostLLMG4_InflatedTakeProfitRejected_AndValidOrUnboundedPasses(t *testing.T) {
	// 1. Live Cycle 526 ZEC reproduction (Long):
	//    CurrentPrice = 1050.0, 15m swing_low = 1020.0 (swing dist 30 -> printed room4h = 42/30 = 1.40R >= 1.20R),
	//    4h opposing pivot high = 1092.0 (barrierDist = 42.0).
	//    LLM widens StopLoss to 1013.0 (actualStopDist = 37.0 -> real 4h R:R = 42/37 = 1.135 < 1.20)
	//    and inflates TakeProfit to 1124.0 (submitted TP R:R = 74/37 = 2.00) to bypass legacy TP/SL gate.
	zecLongData := buildFunnelV2MarketData(
		"ZECUSDT", 1050.0,
		1040.0, 10.0, 150, 110, 100, true, 1020.0, 1080.0,
		1035.0, 1020.0, 15.0, 62.0, 1050.0,
		1025.0, 1000.0, 1092.0,
		f64PtrK(1.0), f64PtrK(2.0), 0.0001,
	)

	// 2. Short mirror with 4h opposing support barrier at 97.0 (barrierDist = 3.0 from price 100.0):
	shortBarrierData := buildFunnelV2MarketData(
		"SHRTG4USDT", 100.0,
		101.5, 1.5, 140, 110, 100, false, 96.0, 102.0,
		102.0, 104.0, 2.0, 42.0, 100.0,
		103.0, 105.0, 97.0,
		f64PtrK(0.8), f64PtrK(1.2), 0.0001,
	)

	// 3. Unbounded 4h barrier (pivotBarrier4h = 0):
	unboundedLongData := buildFunnelV2MarketData(
		"UNBLONGUSDT", 100.0,
		98.5, 2.0, 140, 110, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.5, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.5), f64PtrK(1.0), 0.0001,
	)

	dataMap := map[string]*market.Data{
		"ZECUSDT":     zecLongData,
		"SHRTG4USDT":  shortBarrierData,
		"UNBLONGUSDT": unboundedLongData,
	}
	coins := []CandidateCoin{
		{Symbol: "ZECUSDT", BoardSide: "long", PatternTags: []string{localdata.PatternFunnelLong}},
		{Symbol: "SHRTG4USDT", BoardSide: "short", PatternTags: []string{localdata.PatternShortDowntrend}},
		{Symbol: "UNBLONGUSDT", BoardSide: "long", PatternTags: []string{localdata.PatternFunnelLong}},
	}
	gates := makeP1FunnelGates(dataMap, coins)

	// A. Inflated TP on ZECUSDT long must be REJECTED by post-LLM G4 gate.
	inflatedLong := Decision{
		Symbol: "ZECUSDT", Action: "open_long", Leverage: 10,
		PositionSizeUSD: 200, StopLoss: 1013.0, TakeProfit: 1124.0, Confidence: 82,
	}
	err := validateDecision(&inflatedLong, 1000, 20, 20, 5, 3, gates)
	if err == nil || !strings.Contains(err.Error(), "AI500 funnel G4 gate") {
		t.Fatalf("expected inflated-TP ZEC long (real 4h R:R 1.14 < 1.20) to be rejected by G4 gate, got: %v", err)
	}

	// B. Exact 1.20 real 4h R:R on ZECUSDT long (StopLoss = 1015.0 -> dist 35.0, barrierDist 42.0 -> 42/35 = 1.20) PASSES.
	exactLong := Decision{
		Symbol: "ZECUSDT", Action: "open_long", Leverage: 10,
		PositionSizeUSD: 200, StopLoss: 1015.0, TakeProfit: 1092.0, Confidence: 82,
	}
	if err := validateDecision(&exactLong, 1000, 20, 20, 5, 3, gates); err != nil {
		t.Fatalf("expected exact 1.20R 4h barrier ZEC long to pass, got: %v", err)
	}

	// C. Inflated TP on SHRTG4USDT short (StopLoss = 102.6 -> dist 2.6, barrierDist 3.0 -> 3.0/2.6 = 1.15 < 1.20, fake TP = 92.0) REJECTED.
	inflatedShort := Decision{
		Symbol: "SHRTG4USDT", Action: "open_short", Leverage: 10,
		PositionSizeUSD: 200, StopLoss: 102.6, TakeProfit: 92.0, Confidence: 82,
	}
	err = validateDecision(&inflatedShort, 1000, 20, 20, 5, 3, gates)
	if err == nil || !strings.Contains(err.Error(), "AI500 funnel G4 gate") {
		t.Fatalf("expected inflated-TP short (real 4h R:R 1.15 < 1.20) to be rejected by G4 gate, got: %v", err)
	}

	// D. Exact 1.20 real 4h R:R on SHRTG4USDT short (StopLoss = 102.5 -> dist 2.5, barrierDist 3.0 -> 1.20) PASSES.
	exactShort := Decision{
		Symbol: "SHRTG4USDT", Action: "open_short", Leverage: 10,
		PositionSizeUSD: 200, StopLoss: 102.5, TakeProfit: 97.0, Confidence: 82,
	}
	if err := validateDecision(&exactShort, 1000, 20, 20, 5, 3, gates); err != nil {
		t.Fatalf("expected exact 1.20R 4h barrier short to pass, got: %v", err)
	}

	// E. Unbounded 4h barrier passes even with wide stop.
	unbLong := Decision{
		Symbol: "UNBLONGUSDT", Action: "open_long", Leverage: 5,
		PositionSizeUSD: 200, StopLoss: 94.0, TakeProfit: 112.0, Confidence: 85,
	}
	if err := validateDecision(&unbLong, 1000, 20, 20, 5, 3, gates); err != nil {
		t.Fatalf("expected unbounded 4h barrier long to pass G4, got: %v", err)
	}
}

func TestP1_PostLLMTimingA_And_TimingB_BothDirections_FormingBarExcluded(t *testing.T) {
	// Helper attaching a 5m kline series (completed bars + 1 forming * bar at the end).
	attach5m := func(d *market.Data, bars []market.KlineBar) {
		d.TimeframeData["5m"] = &market.TimeframeSeriesData{
			Timeframe:  "5m",
			Klines:     bars,
			FullKlines: bars,
			ATR14:      0.5,
		}
	}

	// -------------------------------------------------------------------------
	// 1. Entry Timing (a) — Long & Short (including forming-bar exclusion)
	// -------------------------------------------------------------------------
	// Long Timing (a) violation: swing_low at index 18 is 97.5 (with older fallback pivot at 94.0 so G3 still has a fallback),
	// last COMPLETED 15m bar (index 24) closed at 97.1 (< 97.5), even if forming * bar (index 25) bounced to 100.0!
	longTimingAData := buildFunnelV2MarketData(
		"LONGTIMAUSDT", 100.0,
		98.5, 2.0, 140, 110, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.5, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.5), f64PtrK(1.0), 0.0001,
	)
	b15L := longTimingAData.TimeframeData["15m"].FullKlines
	b15L[24] = market.KlineBar{Open: 98.4, High: 98.6, Low: 96.9, Close: 97.1, Volume: 140} // last completed 15m closed < 97.5
	b15L[25] = market.KlineBar{Open: 97.1, High: 100.4, Low: 97.1, Close: 100.0, Volume: 80} // forming * bar bounced!

	if st, _ := evaluateFunnelEntryTiming(longTimingAData, computePrimaryChecks(longTimingAData, "15m"), "long"); st != FunnelTimingWaitA {
		t.Fatalf("expected WAIT_A when last completed 15m closed below swing_low, got %s", st)
	}
	gatesLA := makeP1FunnelGates(map[string]*market.Data{"LONGTIMAUSDT": longTimingAData},
		[]CandidateCoin{{Symbol: "LONGTIMAUSDT", BoardSide: "long"}})
	decLA := Decision{Symbol: "LONGTIMAUSDT", Action: "open_long", Leverage: 5, PositionSizeUSD: 200, StopLoss: 96.8, TakeProfit: 108.0, Confidence: 80}
	if err := validateDecision(&decLA, 1000, 20, 20, 5, 3, gatesLA); err == nil || !strings.Contains(err.Error(), "Entry Timing (a)") {
		t.Fatalf("expected open_long rejected by Entry Timing (a), got: %v", err)
	}

	// Long Timing (a) forming-bar exclusion: last completed 15m closed healthy at 98.2 (> 97.5),
	// while forming * bar (index 25) dipped to 97.2 (with older pivot low at 95.0 < 97.2). Must be CLEAR and PASS!
	longFormDip := buildFunnelV2MarketData(
		"LONGFORMAUSDT", 97.2,
		96.5, 2.0, 140, 110, 100, true, 97.5, 105.0,
		97.0, 96.0, 1.5, 58.0, 97.2,
		96.0, 95.0, 0,
		f64PtrK(0.5), f64PtrK(1.0), 0.0001,
	)
	b15LF := longFormDip.TimeframeData["15m"].FullKlines
	for k := 6; k <= 10; k++ {
		b15LF[k].Low = 95.5
	}
	b15LF[8].Low = 95.0 // older un-breached 5-bar pivot low < 97.2
	b15LF[24] = market.KlineBar{Open: 98.0, High: 98.6, Low: 97.8, Close: 98.2, Volume: 140} // completed 15m closed > 97.5
	b15LF[25] = market.KlineBar{Open: 98.2, High: 98.2, Low: 97.1, Close: 97.2, Volume: 50}  // forming * bar dipped < 97.5

	if st, detail := evaluateFunnelEntryTiming(longFormDip, computePrimaryChecks(longFormDip, "15m"), "long"); st != FunnelTimingClear {
		t.Fatalf("forming 15m dip must be excluded from Timing (a), got %s (%s)", st, detail)
	}
	gatesLF := makeP1FunnelGates(map[string]*market.Data{"LONGFORMAUSDT": longFormDip},
		[]CandidateCoin{{Symbol: "LONGFORMAUSDT", BoardSide: "long"}})
	decLF := Decision{Symbol: "LONGFORMAUSDT", Action: "open_long", Leverage: 5, PositionSizeUSD: 200, StopLoss: 94.8, TakeProfit: 103.0, Confidence: 80}
	if err := validateDecision(&decLF, 1000, 20, 20, 5, 3, gatesLF); err != nil {
		t.Fatalf("forming 15m dip with valid fallback swing must pass, got: %v", err)
	}

	// Short Timing (a) violation: swing_high at index 12 is 102.5, last COMPLETED 15m bar (index 24) closed at 102.9 (> 102.5),
	// even if forming * bar (index 25) dropped back to 100.0!
	shortTimingAData := buildFunnelV2MarketData(
		"SHORTTIMAUSDT", 100.0,
		101.5, 2.0, 140, 110, 100, false, 95.0, 102.5,
		102.0, 104.0, 1.5, 42.0, 100.0,
		103.0, 105.0, 0,
		f64PtrK(0.5), f64PtrK(1.0), 0.0001,
	)
	b15S := shortTimingAData.TimeframeData["15m"].FullKlines
	b15S[24] = market.KlineBar{Open: 101.8, High: 103.1, Low: 101.5, Close: 102.9, Volume: 140} // completed 15m closed > 102.5
	b15S[25] = market.KlineBar{Open: 102.9, High: 102.9, Low: 99.8, Close: 100.0, Volume: 70}   // forming * bar dropped!

	if st, _ := evaluateFunnelEntryTiming(shortTimingAData, computePrimaryChecks(shortTimingAData, "15m"), "short"); st != FunnelTimingWaitA {
		t.Fatalf("expected WAIT_A when last completed 15m closed above swing_high, got %s", st)
	}
	gatesSA := makeP1FunnelGates(map[string]*market.Data{"SHORTTIMAUSDT": shortTimingAData},
		[]CandidateCoin{{Symbol: "SHORTTIMAUSDT", BoardSide: "short"}})
	decSA := Decision{Symbol: "SHORTTIMAUSDT", Action: "open_short", Leverage: 5, PositionSizeUSD: 200, StopLoss: 103.2, TakeProfit: 92.0, Confidence: 80}
	if err := validateDecision(&decSA, 1000, 20, 20, 5, 3, gatesSA); err == nil || !strings.Contains(err.Error(), "Entry Timing (a)") {
		t.Fatalf("expected open_short rejected by Entry Timing (a), got: %v", err)
	}

	// -------------------------------------------------------------------------
	// 2. Entry Timing (b) — Long (Cycle 518 PUMP) & Short (Cycle 540 APT) + Forming * Exclusion
	// -------------------------------------------------------------------------
	// Long Timing (b) violation (PUMP 518): last 2 COMPLETED 5m bars both closed red + new low,
	// while forming * 5m bar is green! Must still reject!
	pumpLong := buildFunnelV2MarketData(
		"PUMPUSDT", 100.0,
		98.5, 2.0, 140, 110, 100, true, 97.5, 105.0,
		99.0, 98.0, 1.5, 60.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.5), f64PtrK(1.0), 0.0001,
	)
	attach5m(pumpLong, []market.KlineBar{
		{Open: 99.5, High: 100.8, Low: 99.4, Close: 100.6, Volume: 100}, // completed[-3]: green
		{Open: 100.6, High: 100.7, Low: 99.9, Close: 100.1, Volume: 110}, // completed[-2]: RED (100.6 -> 100.1), Low 99.9
		{Open: 100.1, High: 100.2, Low: 99.6, Close: 99.7, Volume: 120},  // completed[-1]: RED (100.1 -> 99.7), Low 99.6 < 99.9 (NEW LOW!)
		{Open: 99.7, High: 100.3, Low: 99.7, Close: 100.2, Volume: 60},   // forming *: GREEN! (must be ignored)
	})
	if st, _ := evaluateFunnelEntryTiming(pumpLong, computePrimaryChecks(pumpLong, "15m"), "long"); st != FunnelTimingWaitB {
		t.Fatalf("expected WAIT_B on PUMP-518 completed 5m two-red + new-low despite green forming bar, got %s", st)
	}
	gatesPump := makeP1FunnelGates(map[string]*market.Data{"PUMPUSDT": pumpLong},
		[]CandidateCoin{{Symbol: "PUMPUSDT", BoardSide: "long"}})
	decPump := Decision{Symbol: "PUMPUSDT", Action: "open_long", Leverage: 5, PositionSizeUSD: 200, StopLoss: 97.4, TakeProfit: 106.0, Confidence: 82}
	if err := validateDecision(&decPump, 1000, 20, 20, 5, 3, gatesPump); err == nil || !strings.Contains(err.Error(), "Entry Timing (b)") {
		t.Fatalf("expected PUMP open_long rejected by Entry Timing (b), got: %v", err)
	}

	// Long Timing (b) non-trigger #1: 2 completed red 5m bars WITHOUT a new low (higher low 99.95 >= 99.90) -> CLEAR & PASS!
	attach5m(pumpLong, []market.KlineBar{
		{Open: 99.5, High: 100.8, Low: 99.4, Close: 100.6, Volume: 100},
		{Open: 100.6, High: 100.7, Low: 99.90, Close: 100.1, Volume: 110}, // RED, Low 99.90
		{Open: 100.1, High: 100.2, Low: 99.95, Close: 99.98, Volume: 90},  // RED, Low 99.95 >= 99.90 (no new low)
		{Open: 99.98, High: 100.1, Low: 99.50, Close: 100.0, Volume: 40},  // forming *
	})
	if st, _ := evaluateFunnelEntryTiming(pumpLong, computePrimaryChecks(pumpLong, "15m"), "long"); st != FunnelTimingClear {
		t.Fatalf("expected CLEAR when 2nd red completed 5m bar made higher low, got %s", st)
	}
	if err := validateDecision(&decPump, 1000, 20, 20, 5, 3, gatesPump); err != nil {
		t.Fatalf("expected higher-low 5m pullback long to pass, got: %v", err)
	}

	// Long Timing (b) non-trigger #2 (forming-bar exclusion): completed[-2] is GREEN, completed[-1] is RED,
	// and forming * bar is RED with a new low -> only ONE completed red bar, so MUST BE CLEAR & PASS!
	attach5m(pumpLong, []market.KlineBar{
		{Open: 99.5, High: 100.2, Low: 99.4, Close: 100.0, Volume: 100},
		{Open: 100.0, High: 100.8, Low: 99.9, Close: 100.6, Volume: 110}, // completed[-2]: GREEN
		{Open: 100.6, High: 100.7, Low: 100.1, Close: 100.2, Volume: 95}, // completed[-1]: RED
		{Open: 100.2, High: 100.2, Low: 99.7, Close: 99.8, Volume: 50},   // forming *: RED + lower low (must be excluded!)
	})
	if st, _ := evaluateFunnelEntryTiming(pumpLong, computePrimaryChecks(pumpLong, "15m"), "long"); st != FunnelTimingClear {
		t.Fatalf("expected CLEAR when 2nd adverse bar is still forming *, got %s", st)
	}
	if err := validateDecision(&decPump, 1000, 20, 20, 5, 3, gatesPump); err != nil {
		t.Fatalf("expected forming-bar adverse move not to trigger Timing (b), got: %v", err)
	}

	// Short Timing (b) violation (APT 540): last 2 COMPLETED 5m bars both closed green + new high,
	// while forming * 5m bar is red! Must still reject!
	aptShort := buildFunnelV2MarketData(
		"APTUSDT", 100.0,
		101.5, 2.0, 140, 110, 100, false, 95.0, 102.5,
		102.0, 104.0, 1.5, 42.0, 100.0,
		103.0, 105.0, 0,
		f64PtrK(0.5), f64PtrK(1.0), 0.0001,
	)
	attach5m(aptShort, []market.KlineBar{
		{Open: 100.6, High: 100.7, Low: 99.5, Close: 99.6, Volume: 100},  // completed[-3]: red
		{Open: 99.6, High: 100.2, Low: 99.5, Close: 100.0, Volume: 110},  // completed[-2]: GREEN (99.6 -> 100.0), High 100.2
		{Open: 100.0, High: 100.5, Low: 99.9, Close: 100.4, Volume: 120}, // completed[-1]: GREEN (100.0 -> 100.4), High 100.5 > 100.2 (NEW HIGH!)
		{Open: 100.4, High: 100.4, Low: 99.8, Close: 100.0, Volume: 55},  // forming *: RED! (must be ignored)
	})
	if st, _ := evaluateFunnelEntryTiming(aptShort, computePrimaryChecks(aptShort, "15m"), "short"); st != FunnelTimingWaitB {
		t.Fatalf("expected WAIT_B on APT-540 completed 5m two-green + new-high despite red forming bar, got %s", st)
	}
	gatesApt := makeP1FunnelGates(map[string]*market.Data{"APTUSDT": aptShort},
		[]CandidateCoin{{Symbol: "APTUSDT", BoardSide: "short"}})
	decApt := Decision{Symbol: "APTUSDT", Action: "open_short", Leverage: 5, PositionSizeUSD: 200, StopLoss: 102.6, TakeProfit: 94.0, Confidence: 82}
	if err := validateDecision(&decApt, 1000, 20, 20, 5, 3, gatesApt); err == nil || !strings.Contains(err.Error(), "Entry Timing (b)") {
		t.Fatalf("expected APT open_short rejected by Entry Timing (b), got: %v", err)
	}

	// Short Timing (b) forming-bar exclusion: completed[-2] RED, completed[-1] GREEN, forming * GREEN + higher high -> CLEAR & PASS!
	attach5m(aptShort, []market.KlineBar{
		{Open: 100.5, High: 100.6, Low: 100.0, Close: 100.2, Volume: 100},
		{Open: 100.2, High: 100.3, Low: 99.6, Close: 99.7, Volume: 110},  // completed[-2]: RED
		{Open: 99.7, High: 100.1, Low: 99.6, Close: 100.0, Volume: 105},  // completed[-1]: GREEN
		{Open: 100.0, High: 100.6, Low: 99.9, Close: 100.0, Volume: 50},  // forming *: GREEN/higher high (excluded!)
	})
	decApt2 := decApt
	if st, _ := evaluateFunnelEntryTiming(aptShort, computePrimaryChecks(aptShort, "15m"), "short"); st != FunnelTimingClear {
		t.Fatalf("expected CLEAR on short when 2nd green bar is still forming *, got %s", st)
	}
	if err := validateDecision(&decApt2, 1000, 20, 20, 5, 3, gatesApt); err != nil {
		t.Fatalf("expected short forming-bar bounce not to trigger Timing (b), got: %v", err)
	}
}

func TestP1_FiveFactorGradingTable_LongShort_ShortDistribution_And_MissingNA(t *testing.T) {
	tr, fa := true, false

	// 1. Long all-S boundary case:
	//    Buy=0.54 (S), Vol15m=1.50 (S), CLV=0.85 (S), FR=-0.001% (S), Mom24h=+5.0% (S) -> S:5 M:0 W:0
	gLongAllS := computeFunnelFactorGrades("long", false,
		f64PtrK(0.54), f64PtrK(1.50), &fa, f64PtrK(0.85), f64PtrK(-0.001), f64PtrK(5.0))
	if gLongAllS.SCount != 5 || gLongAllS.MCount != 0 || gLongAllS.WCount != 0 ||
		gLongAllS.Format() != "factors S:5 M:0 W:0 [Buy=S, Vol15m=S, CLV=S, FR=S, Mom24h=S]" {
		t.Fatalf("unexpected Long all-S grades: %s", gLongAllS.Format())
	}

	// 2. Long all-M boundary case (including new-entry-standards.txt Rule 1 example: Mom24h +0.19% is M, not W, and +12.01..+35.0% is M):
	//    Buy=0.50 (M), Vol15m=0.60 (M), CLV=0.70 (M), FR=0.0% (M), Mom24h=+0.19% (M) -> S:0 M:5 W:0
	gLongAllM := computeFunnelFactorGrades("long", false,
		f64PtrK(0.50), f64PtrK(0.60), &fa, f64PtrK(0.70), f64PtrK(0.0), f64PtrK(0.19))
	if gLongAllM.SCount != 0 || gLongAllM.MCount != 5 || gLongAllM.WCount != 0 ||
		gLongAllM.Format() != "factors S:0 M:5 W:0 [Buy=M, Vol15m=M, CLV=M, FR=M, Mom24h=M]" {
		t.Fatalf("unexpected Long all-M (+0.19%% Mom24h) grades: %s", gLongAllM.Format())
	}
	// Upper M band for Long Mom24h (+12.0% is S, +12.5% is M, +35.0% is M, +35.1% is W):
	if g := computeFunnelFactorGrades("long", false, nil, nil, nil, nil, nil, f64PtrK(12.0)); g.Mom24h != "S" || g.SCount != 1 {
		t.Fatalf("Long Mom24h +12.0%% want S, got %s", g.Format())
	}
	if g := computeFunnelFactorGrades("long", false, nil, nil, nil, nil, nil, f64PtrK(35.0)); g.Mom24h != "M" || g.MCount != 1 {
		t.Fatalf("Long Mom24h +35.0%% want M, got %s", g.Format())
	}

	// 3. Long all-W boundary case:
	//    Buy=0.49 (W), Vol15m=0.59 (W), CLV=0.69 (W), FR=+0.02% (W), Mom24h=-0.01% (W) -> S:0 M:0 W:5
	gLongAllW := computeFunnelFactorGrades("long", false,
		f64PtrK(0.49), f64PtrK(0.59), &tr, f64PtrK(0.69), f64PtrK(0.02), f64PtrK(-0.01))
	if gLongAllW.SCount != 0 || gLongAllW.MCount != 0 || gLongAllW.WCount != 5 ||
		gLongAllW.Format() != "factors S:0 M:0 W:5 [Buy=W, Vol15m=W, CLV=W, FR=W, Mom24h=W]" {
		t.Fatalf("unexpected Long all-W grades: %s", gLongAllW.Format())
	}

	// 4. Short downtrend all-S boundary case:
	//    Buy=0.46 (S), Vol15m=1.50 on DOWN bar (S), CLV=0.15 (S), FR=+0.02% (S), Mom24h=-10.0% (S) -> S:5 M:0 W:0
	gShortAllS := computeFunnelFactorGrades("short", false,
		f64PtrK(0.46), f64PtrK(1.50), &tr /*down bar*/, f64PtrK(0.15), f64PtrK(0.02), f64PtrK(-10.0))
	if gShortAllS.SCount != 5 || gShortAllS.MCount != 0 || gShortAllS.WCount != 0 ||
		gShortAllS.Format() != "factors S:5 M:0 W:0 [Buy=S, Vol15m=S, CLV=S, FR=S, Mom24h=S]" {
		t.Fatalf("unexpected Short all-S grades: %s", gShortAllS.Format())
	}

	// 5. Short Vol15m >= 1.5 on UP bar -> W (whereas < 1.5 -> M), plus Short M & W boundaries:
	//    Buy=0.50 (M), Vol15m=1.60 on UP bar (W), CLV=0.50 (M), FR=0.0% (M), Mom24h=-25.0% (M) -> S:0 M:4 W:1
	gShortUpVol := computeFunnelFactorGrades("short", false,
		f64PtrK(0.50), f64PtrK(1.60), &fa /*up bar*/, f64PtrK(0.50), f64PtrK(0.0), f64PtrK(-25.0))
	if gShortUpVol.SCount != 0 || gShortUpVol.MCount != 4 || gShortUpVol.WCount != 1 || gShortUpVol.Vol15m != "W" {
		t.Fatalf("unexpected Short up-bar Vol15m=W grades: %s", gShortUpVol.Format())
	}
	// Short W boundaries: Buy=0.54 (W), Vol15m=1.20 (M), CLV=0.51 (W), FR=-0.001% (W), Mom24h=0.0% (W) -> S:0 M:1 W:4
	gShortW := computeFunnelFactorGrades("short", false,
		f64PtrK(0.54), f64PtrK(1.20), &tr, f64PtrK(0.51), f64PtrK(-0.001), f64PtrK(0.0))
	if gShortW.SCount != 0 || gShortW.MCount != 1 || gShortW.WCount != 4 {
		t.Fatalf("unexpected Short W boundary grades: %s", gShortW.Format())
	}

	// 6. [patterns: short_distribution]: CLV and Mom24h MUST be N/A and excluded from S/M/W counts!
	gShortDist := computeFunnelFactorGrades("short", true /*isShortDistribution*/,
		f64PtrK(0.44) /*S*/, f64PtrK(1.80) /*down->S*/, &tr, f64PtrK(0.72) /*ignored->N/A*/, f64PtrK(0.01) /*M*/, f64PtrK(14.0) /*ignored->N/A*/)
	wantShortDist := "factors S:2 M:1 W:0 [Buy=S, Vol15m=S, CLV=N/A, FR=M, Mom24h=N/A]"
	if gShortDist.Format() != wantShortDist {
		t.Fatalf("short_distribution grades = %q, want %q", gShortDist.Format(), wantShortDist)
	}

	// 7. Missing (nil / NaN) inputs graded N/A and excluded from counts:
	nan := math.NaN()
	gMissing := computeFunnelFactorGrades("long", false,
		nil, f64PtrK(1.75) /*S*/, &fa, &nan, f64PtrK(0.01) /*M*/, nil)
	wantMissing := "factors S:1 M:1 W:0 [Buy=N/A, Vol15m=S, CLV=N/A, FR=M, Mom24h=N/A]"
	if gMissing.Format() != wantMissing {
		t.Fatalf("missing/NaN grades = %q, want %q", gMissing.Format(), wantMissing)
	}
}

func TestP1_FunnelPrompts_NoRoomATR_FactorsTimingPrinted_ShadowSupplement_And_5ResidualDefects(t *testing.T) {
	// -------------------------------------------------------------------------
	// Defect A: SwingLow / SwingHigh un-breached fallback & invalid when 12 bars breached
	// -------------------------------------------------------------------------
	// Case A1: Latest 5-bar pivot low (100.5 at index 20) is breached by CurrentPrice = 100.0,
	//          older 5-bar pivot low (97.2 at index 14) is un-breached -> SwingLow falls back to 97.2
	//          and matches computeStructuralStopATR!
	breachFallback := buildFunnelV2MarketData(
		"FALLBACKUSDT", 100.0,
		99.5, 2.0, 120, 100, 100, true, 0, 104.0,
		99.0, 98.0, 1.5, 58.0, 100.0,
		98.0, 97.0, 0,
		f64PtrK(0.5), f64PtrK(1.0), 0.0001,
	)
	fb15 := breachFallback.TimeframeData["15m"].FullKlines
	for i := 0; i < 25; i++ {
		fb15[i].Low = 101.0
		fb15[i].High = 103.0
	}
	// Older un-breached 5-bar pivot low at bar 14 = 97.2 (< 100.0):
	for k := 12; k <= 16; k++ {
		fb15[k].Low = 98.0
	}
	fb15[14].Low = 97.2
	// Newer BREACHED 5-bar pivot low at bar 20 = 100.5 (>= 100.0):
	for k := 18; k <= 22; k++ {
		fb15[k].Low = 100.8
	}
	fb15[20].Low = 100.5

	chkFB := computePrimaryChecks(breachFallback, "15m")
	if !chkFB.OK || math.Abs(chkFB.SwingLow-97.2) > 1e-9 {
		t.Fatalf("expected un-breached fallback SwingLow = 97.2 (not breached 100.5), got %+v", chkFB)
	}
	stopATR, stopOK := computeStructuralStopATR(breachFallback, chkFB, "long")
	if !stopOK || math.Abs(stopATR-(100.0-97.2)/2.0) > 1e-9 {
		t.Fatalf("expected computeStructuralStopATR aligned with SwingLow=97.2, got (%.4f, %v)", stopATR, stopOK)
	}
	if line := formatComputedChecks(chkFB); !strings.Contains(line, "swing_low = 97.2") {
		t.Fatalf("expected printed swing_low = 97.2, got %q", line)
	}

	// Case A2 (Live Cycle 544-546 LIT reproduction): ALL 12 completed bars have Low >= 100.4 > CurrentPrice 100.0!
	//          Must mark SwingLow invalid (0 -> printed "swing_low = invalid") and reject post-LLM open_long!
	allBreached := buildFunnelV2MarketData(
		"LITUSDT", 100.0,
		100.8, 2.0, 120, 100, 100, false, 0, 104.0,
		101.0, 100.0, 1.5, 50.0, 100.0,
		100.0, 99.0, 0,
		f64PtrK(0.5), f64PtrK(1.0), 0.0001,
	)
	ab15 := allBreached.TimeframeData["15m"].FullKlines
	for i := 0; i < 25; i++ {
		ab15[i].Low = 100.6 // every completed bar low > CurrentPrice (100.0)
		ab15[i].Open = 101.2
		ab15[i].Close = 100.8
		ab15[i].High = 102.0
	}
	ab15[12].High = 104.0
	chkInvalid := computePrimaryChecks(allBreached, "15m")
	if !chkInvalid.OK {
		t.Fatalf("series itself is valid so checks.OK must stay true for short side, got %+v", chkInvalid)
	}
	if chkInvalid.SwingLow != 0 {
		t.Fatalf("expected breached 12-bar SwingLow = 0 (invalid), got %.4f", chkInvalid.SwingLow)
	}
	chkLine := formatComputedChecks(chkInvalid)
	if !strings.Contains(chkLine, "swing_low = invalid") {
		t.Fatalf("expected 'swing_low = invalid' instead of breached price, got: %s", chkLine)
	}
	gatesLIT := makeP1FunnelGates(map[string]*market.Data{"LITUSDT": allBreached},
		[]CandidateCoin{{Symbol: "LITUSDT", BoardSide: "long"}})
	decLIT := Decision{Symbol: "LITUSDT", Action: "open_long", Leverage: 5, PositionSizeUSD: 200, StopLoss: 98.0, TakeProfit: 106.0, Confidence: 80}
	if err := validateDecision(&decLIT, 1000, 20, 20, 5, 3, gatesLIT); err == nil {
		t.Fatalf("expected LITUSDT open_long with swing_low=invalid to be rejected post-LLM")
	}

	// -------------------------------------------------------------------------
	// Defects B, C, D, E + Prompt Factors / timing_5m + Shadow Supplement
	// -------------------------------------------------------------------------
	restoreFunding := localdata.SetFundingIntervalsForTest(map[string]int{
		"FOURHUSDT": 4, // 4h funding interval -> 8h-equiv = 2x raw rate!
	})
	defer restoreFunding()

	now := time.Date(2027, 1, 2, 7, 0, 0, 0, time.UTC)
	board, _ := buildTestAI500BoardProvider(now, []string{"FOURHUSDT"})

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.SelectionMode = "funnel"
	cfg.CoinSource.AI500FunnelEnabled = true // Even if legacy flag was left true in JSON, Funnel V2 MUST NOT print room_atr!
	cfg.CoinSource.ShadowSupplementEnabled = true
	cfg.CoinSource.EnableMicrostructureContext = true
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.Indicators.Klines.SelectedTimeframes = []string{"5m", "15m", "1h", "4h"}
	cfg.Indicators.EnableEMA = true
	cfg.Indicators.EnableRSI = true
	cfg.Indicators.EnableATR = true
	cfg.Indicators.EnableOI = true
	cfg.Indicators.EnableFundingRate = true
	cfg.RiskControl.P43HardGates = true
	cfg.RiskControl.SymmetricShortGates = true
	cfg.RiskControl.GuardPricingMode = true
	cfg.RiskControl.MinRiskRewardRatio = 1.8

	eng := NewStrategyEngine(&cfg)
	eng.SetBoardProvider(board)

	// Defect C: SystemPrompt checks in Funnel V2 mode.
	sysPrompt := eng.BuildSystemPrompt(300, "balanced")
	for _, forbiddenSys := range []string{
		"(distances, RSI, R:R, structure, timeframe alignment, OI)",
		"immediate intraday support/resistance",
		"falling-bar distribution spike ≥ 1.5",
	} {
		if strings.Contains(sysPrompt, forbiddenSys) {
			t.Fatalf("Funnel V2 SystemPrompt still contains residual conflicting text %q:\n%s", forbiddenSys, sysPrompt)
		}
	}
	if !strings.Contains(sysPrompt, "the 4h structural barrier (room4h >= 1.2R)") {
		t.Fatalf("Funnel V2 SystemPrompt missing 4h structural barrier wording:\n%s", sysPrompt)
	}

	// Build market data for FOURHUSDT (tagged funnel long, raw 4h funding = +0.0003 -> +0.0600% per 8h!)
	// and TIAUSDT (shadow_supplement candidate with FunnelOrigin == nil, snapshot Last=5.0, High=5.3, Low=4.8, Mom24=+2.0%).
	fourhData := buildPromptTestMarketData("FOURHUSDT", 100.0)
	fourhData.FundingRate = 0.0003 // +0.0300% per 4h -> +0.0600% per 8h!
	fourhData.FundingRateKnown = true
	fourhData.TimeframeData["5m"] = &market.TimeframeSeriesData{
		Timeframe: "5m",
		Klines: []market.KlineBar{
			{Time: now.Add(-15 * time.Minute).UnixMilli(), Open: 99.6, High: 100.0, Low: 99.5, Close: 99.9, Volume: 1000},
			{Time: now.Add(-10 * time.Minute).UnixMilli(), Open: 99.9, High: 100.2, Low: 99.8, Close: 100.1, Volume: 1200},
			{Time: now.Add(-5 * time.Minute).UnixMilli(), Open: 100.1, High: 100.1, Low: 99.4, Close: 99.5, Volume: 400}, // forming * red bar ignored!
		},
		ATR14: 0.4,
	}

	tiaSuppData := buildPromptTestMarketData("TIAUSDT", 5.0)
	tiaSuppData.TimeframeData["5m"] = &market.TimeframeSeriesData{
		Timeframe: "5m",
		Klines: []market.KlineBar{
			{Time: now.Add(-20 * time.Minute).UnixMilli(), Open: 5.05, High: 5.06, Low: 5.01, Close: 5.02, Volume: 500}, // completed[-2] RED
			{Time: now.Add(-10 * time.Minute).UnixMilli(), Open: 5.02, High: 5.03, Low: 4.98, Close: 4.99, Volume: 600}, // completed[-1] RED + new low 4.98 < 5.01 -> WAIT_B!
			{Time: now.Add(-5 * time.Minute).UnixMilli(), Open: 4.99, High: 5.04, Low: 4.99, Close: 5.03, Volume: 300},  // forming * GREEN (excluded!)
		},
		ATR14: 0.05,
	}

	clv088 := 0.88
	userPrompt := eng.BuildUserPrompt(&Context{
		CurrentTime: "2027-01-02 07:00:00 UTC",
		Account:     AccountInfo{TotalEquity: 300, AvailableBalance: 300},
		CandidateCoins: []CandidateCoin{
			{
				Symbol:      "FOURHUSDT",
				Sources:     []string{"ai500"},
				BoardSide:   "long",
				PatternTags: []string{localdata.PatternFunnelLong},
				FunnelOrigin: &FunnelCandidateMeta{
					Regime:    "UP",
					Archetype: localdata.PatternFunnelLong,
					Mom24hPct: 8.50,
					CLV24h:    &clv088,
				},
			},
			{
				Symbol:  "TIAUSDT",
				Sources: []string{"shadow_supplement"},
				ShadowOrigin: &ShadowSupplementOrigin{
					BucketID:      store.BucketIDPosRetestMomentum,
					Direction:     "long",
					EvalHourUnix:  now.Truncate(time.Hour).Unix(),
					EntryRefPrice: 5.0,
					StopDistance:  0.2,
					StopLoss:      4.8,
				},
			},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":   buildPromptTestMarketData("BTCUSDT", 95000.0),
			"FOURHUSDT": fourhData,
			"TIAUSDT":   tiaSuppData,
		},
	})

	// Defect B: NO room_atr anywhere in Funnel V2 UserPrompt!
	if strings.Contains(userPrompt, "room_atr") {
		t.Fatalf("Funnel V2 UserPrompt must NOT print room_atr:\n%s", userPrompt)
	}

	// Defect E: FOURHUSDT funding printed as true 8h-equivalent (+0.0600% per 8h) with raw 4h annotation!
	if !strings.Contains(userPrompt, "Funding Rate: +0.0600% per 8h (6.00e-04; raw +0.0300% per 4h)") {
		t.Fatalf("expected true 8h-equivalent funding with raw 4h annotation, got:\n%s", userPrompt)
	}

	// Item 2 & Defect D on FOURHUSDT:
	// Buy=0.58 (S), Vol15m=1.00 (M), CLV=0.88 (S), FR=+0.0600% (W), Mom24h=+8.50% (S) -> S:3 M:1 W:1, timing_5m=CLEAR
	for _, wantToken := range []string{
		"clv24h 0.88",
		"mom24h +8.50%",
		"fr8h +0.0600%",
		"factors S:3 M:1 W:1 [Buy=S, Vol15m=M, CLV=S, FR=W, Mom24h=S]",
		"timing_5m=CLEAR",
	} {
		if !strings.Contains(userPrompt, wantToken) {
			t.Fatalf("FOURHUSDT Micro line missing %q:\n%s", wantToken, userPrompt)
		}
	}

	// Item 2 on shadow_supplement TIAUSDT (FunnelOrigin == nil):
	// Snapshot has High=5.3, Low=4.8, CurrentPrice=5.0 -> clv24h = (5.0-4.8)/(5.3-4.8) = 0.40 (W for long),
	// Mom24h = +2.00% (M for long), Buy=0.58 (S), Vol15m=1.00 (M), FR=+0.0100% (M) -> S:1 M:3 W:1, timing_5m=WAIT_B!
	tiaIdx := strings.Index(userPrompt, "### 2. TIAUSDT")
	if tiaIdx < 0 {
		t.Fatalf("missing TIAUSDT section in prompt:\n%s", userPrompt)
	}
	tiaBlock := userPrompt[tiaIdx:]
	for _, wantSupp := range []string{
		"clv24h 0.40",
		"mom24h +2.00%",
		"fr8h +0.0100%",
		"factors S:1 M:3 W:1 [Buy=S, Vol15m=M, CLV=W, FR=M, Mom24h=M]",
		"timing_5m=WAIT_B",
	} {
		if !strings.Contains(tiaBlock, wantSupp) {
			t.Fatalf("shadow_supplement TIAUSDT Micro line missing %q:\n%s", wantSupp, tiaBlock)
		}
	}
}
