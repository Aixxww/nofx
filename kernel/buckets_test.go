package kernel

import (
	"encoding/json"
	"math"
	"nofx/market"
	"testing"
	"time"
)

func rf64p(v float64) *float64 { return &v }

// makeClosedRouteFlowBuckets creates `count` strictly CLOSED 5m buckets ending
// at or before evalHour (`ts = evalHour - (i+1)*5m`, so `ts + 300 <= evalHourUnix`).
func makeClosedRouteFlowBuckets(evalHour time.Time, count int, eachFlow float64, globalLS, topLS float64, oiBase *float64) []RouteFlowBucket {
	h := evalHour.UTC().Truncate(time.Hour)
	out := make([]RouteFlowBucket, 0, count)
	for i := 0; i < count; i++ {
		ts := h.Add(-time.Duration(i+1) * 5 * time.Minute).Unix()
		b := RouteFlowBucket{
			Ts:           ts,
			NetFlowQuote: rf64p(eachFlow),
			OpenInterest: oiBase,
		}
		if i == 0 && globalLS > 0 && topLS > 0 {
			b.GlobalLSAccount = rf64p(globalLS)
			b.TopLSPosition = rf64p(topLS)
		}
		out = append(out, b)
	}
	return out
}

// makeCustomCompleted1hBars builds `completedCount` completed 1h bars ending at
// evalHour (`openTime + 1h <= evalHour`). Older bars have TR = earlyTR and the
// final 14 completed bars have TR = recent14TR so ATR14/ATR56 compression can be
// tested deterministically.
func makeCustomCompleted1hBars(evalHour time.Time, completedCount int, basePrice, earlyTR, recent14TR float64) []market.KlineBar {
	h := evalHour.UTC().Truncate(time.Hour)
	bars := make([]market.KlineBar, 0, completedCount)
	for i := completedCount; i >= 1; i-- {
		openT := h.Add(-time.Duration(i) * time.Hour)
		tr := earlyTR
		if i <= 14 {
			tr = recent14TR
		}
		bars = append(bars, market.KlineBar{
			Time:   openT.UnixMilli(),
			Open:   basePrice,
			High:   basePrice + tr/2.0,
			Low:    basePrice - tr/2.0,
			Close:  basePrice,
			Volume: 1000,
		})
	}
	return bars
}

func TestB1H1EvaluatorMatchesLockedEvaluateP47H1(t *testing.T) {
	evalHour := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	snapAt := evalHour.Add(-1 * time.Minute)
	bars := makeCustomCompleted1hBars(evalHour, 60, 100.0, 2.0, 2.0)

	longSym := RouteSymbolInput{
		Symbol:               "SOLUSDT",
		SnapshotAt:           snapAt,
		LastPrice:            100.0,
		MarkPrice:            100.0,
		QuoteVolume24h:       30_000_000,
		FundingRate:          -0.0001,
		FundingKnown:         true,
		OpenInterestValueUSD: rf64p(15_000_000),
		FlowBuckets:          makeClosedRouteFlowBuckets(evalHour, 42, 12_000, 0.90, 1.25, nil),
		Bars1h:               bars,
	}
	shortSym := RouteSymbolInput{
		Symbol:               "DOGEUSDT",
		SnapshotAt:           snapAt,
		LastPrice:            0.50,
		MarkPrice:            0.5002,
		QuoteVolume24h:       20_000_000,
		FundingRate:          0.00025,
		FundingKnown:         true,
		OpenInterestValueUSD: rf64p(10_000_000),
		FlowBuckets:          makeClosedRouteFlowBuckets(evalHour, 40, -8_000, 1.60, 1.20, nil),
		Bars1h:               makeCustomCompleted1hBars(evalHour, 170, 0.50, 0.01, 0.01),
	}
	calmNoFire := RouteSymbolInput{
		Symbol:         "ADAUSDT",
		SnapshotAt:     snapAt,
		LastPrice:      1.0,
		QuoteVolume24h: 20_000_000,
		FundingRate:    0.0001, // inside Binance baseline clamp -> H1 silent
		FundingKnown:   true,
		FlowBuckets:    makeClosedRouteFlowBuckets(evalHour, 42, 10_000, 0.80, 1.40, nil),
		Bars1h:         bars,
	}

	ev := NewB1H1Evaluator()
	if ev.IsUnvalidatedCandidate() {
		t.Fatalf("B1 (p47_h1) is a locked rule, must not be flagged unvalidated")
	}
	out := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{longSym, shortSym, calmNoFire},
	})
	if !out.Telemetry.ConservationOK {
		t.Fatalf("B1 conservation law failed: %+v", out.Telemetry)
	}
	if len(out.Signals) != 2 {
		t.Fatalf("expected 2 B1 signals (DOGE short + SOL long), got %d (reasons=%v)", len(out.Signals), out.ReasonCounts)
	}
	if out.Signals[0].Symbol != "DOGEUSDT" || out.Signals[0].Direction != "short" || math.Abs(out.Signals[0].StopLoss-0.52) > 1e-9 {
		t.Fatalf("unexpected DOGE B1 short signal: %+v", out.Signals[0])
	}
	if out.Signals[1].Symbol != "SOLUSDT" || out.Signals[1].Direction != "long" || math.Abs(out.Signals[1].StopLoss-96.0) > 1e-9 {
		t.Fatalf("unexpected SOL B1 long signal: %+v", out.Signals[1])
	}
}

func TestB2H5EvaluatorFireBoundaryAndH5CoverageGuard(t *testing.T) {
	evalHour := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	snapAt := evalHour.Add(-1 * time.Minute)
	// 60 completed 1h bars: first 46 bars TR=2.0, last 14 bars TR=1.2 ->
	// ATR14 = 1.2, ATR56 = (42*2.0 + 14*1.2)/56 = 100.8/56 = 1.8 -> ATR14/ATR56 = 0.6667 <= 0.80!
	compressedBars := makeCustomCompleted1hBars(evalHour, 60, 100.0, 2.0, 1.2)

	// 1. Valid LONG inside +0.0001 baseline funding clamp (where B1 is blind!),
	//    plus dual-table OI fallback (market_snapshots.OpenInterestBase=nil -> flow_stats_snapshots.OpenInterest).
	flowBucketsLong := makeClosedRouteFlowBuckets(evalHour, 40, 5_000, 1.00, 1.15, rf64p(104_000))
	flowBucketsLong = append(flowBucketsLong, RouteFlowBucket{
		Ts:           evalHour.Add(-6 * time.Hour).Unix(),
		OpenInterest: rf64p(100_000), // +4.0% >= +3.0% over 6h via flow_stats fallback!
	})
	validLong := RouteSymbolInput{
		Symbol:         "SUIUSDT",
		SnapshotAt:     snapAt,
		LastPrice:      100.0,
		High24h:        103.0,
		Low24h:         97.0, // range24 = 6.0 -> 6.0 / 1.8 = 3.333 <= 3.8
		Range24hKnown:  true,
		QuoteVolume24h: 25_000_000,
		FundingRate:    0.0001, // baseline clamp!
		FundingKnown:   true,
		FlowBuckets:    flowBucketsLong,
		Bars1h:         compressedBars,
	}

	// 2. Valid SHORT at +0.0001 clamp
	validShort := RouteSymbolInput{
		Symbol:           "APTUSDT",
		SnapshotAt:       snapAt,
		LastPrice:        100.0,
		High24h:          102.5,
		Low24h:           97.5,
		Range24hKnown:    true,
		QuoteVolume24h:   18_000_000,
		FundingRate:      0.0001,
		FundingKnown:     true,
		OpenInterestBase: rf64p(206_000),
		HistorySnapshots: []RouteSnapshotPoint{
			{CapturedAt: evalHour.Add(-6 * time.Hour), LastPrice: 100.5, OpenInterestBase: rf64p(200_000)},
		},
		FlowBuckets: makeClosedRouteFlowBuckets(evalHour, 38, -4_000, 1.25, 1.10, nil), // top - global = -0.15 <= -0.10
		Bars1h:      compressedBars,
	}

	// 3. Boundary no-fire: ATR14/ATR56 = 0.85 > 0.80
	uncompressed := validLong
	uncompressed.Symbol = "HOTUSDT"
	uncompressed.Bars1h = makeCustomCompleted1hBars(evalHour, 60, 100.0, 2.0, 1.9)

	// 4. Boundary no-fire: compressed coil starved of flow buckets (< 36) -> exercises §7.4 H5 Guard!
	starvedCoil1 := validLong
	starvedCoil1.Symbol = "COILSTARVE1USDT"
	starvedCoil1.FlowBuckets = makeClosedRouteFlowBuckets(evalHour, 10, 5_000, 1.00, 1.15, rf64p(104_000))
	starvedCoil2 := starvedCoil1
	starvedCoil2.Symbol = "COILSTARVE2USDT"

	ev := NewB2H5Evaluator()
	out := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{validLong, validShort, uncompressed, starvedCoil1, starvedCoil2},
	})
	if !out.Telemetry.ConservationOK {
		t.Fatalf("B2 conservation failed: %+v", out.Telemetry)
	}
	if len(out.Signals) != 2 {
		t.Fatalf("expected 2 B2 signals (APT short, SUI long), got %d (reasons=%v)", len(out.Signals), out.ReasonCounts)
	}
	if out.Signals[0].Symbol != "APTUSDT" || out.Signals[0].Direction != "short" {
		t.Fatalf("expected APTUSDT short first, got %+v", out.Signals[0])
	}
	if out.Signals[1].Symbol != "SUIUSDT" || out.Signals[1].Direction != "long" || math.Abs(out.Signals[1].StopDistance-2.4) > 1e-9 {
		t.Fatalf("expected SUIUSDT long (1R=2.4), got %+v", out.Signals[1])
	}
	// Target cohort = 4 compressed coils (SUI, APT, COILSTARVE1, COILSTARVE2); only 2 ready -> 50.0% < 85% -> CoverageCompromised!
	if out.Telemetry.TargetCohortEligibleN != 4 || out.Telemetry.TargetCohortReadyN != 2 ||
		math.Abs(out.Telemetry.TargetCohortDataReadyPct-50.0) > 1e-6 || !out.Telemetry.CoverageCompromised {
		t.Fatalf("H5 target-cohort coverage guard failed to detect coil flow starvation: %+v", out.Telemetry)
	}
}

func TestB3OverhangShortEvaluatorFireAndBoundaries(t *testing.T) {
	evalHour := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	snapAt := evalHour.Add(-1 * time.Minute)
	bars170 := makeCustomCompleted1hBars(evalHour, 170, 50.0, 1.0, 1.0) // ATR14 = 1.0 -> 1R = 2.0 (4.0% <= 15%)

	// QV = $20M, nf4h = 40 * (-3000) = -120,000 -> nf4h/QV = -0.006 <= -0.005
	baseValid := RouteSymbolInput{
		Symbol:               "ARBUSDt",
		SnapshotAt:           snapAt,
		LastPrice:            50.0,
		MarkPrice:            50.01,
		PriceChange24hPct:    -4.2,
		QuoteVolume24h:       20_000_000,
		FundingRate:          0.0001, // [0.0000, +0.0002)
		FundingKnown:         true,
		OpenInterestBase:     rf64p(165_000),
		OpenInterestValueUSD: rf64p(8_250_000),
		HistorySnapshots: []RouteSnapshotPoint{
			{CapturedAt: evalHour.Add(-4 * time.Hour), LastPrice: 51.0, OpenInterestBase: rf64p(160_000)}, // +3.125% >= +2.5%
		},
		FlowBuckets: makeClosedRouteFlowBuckets(evalHour, 40, -3_000, 2.40, 1.95, nil), // global - top = +0.45 >= +0.40
		Bars1h:      bars170,
	}

	// Boundary 1: funding == +0.0002 (exclusive upper bound -> MUST NOT FIRE; belongs to B1-short)
	fundAtB1Cut := baseValid
	fundAtB1Cut.Symbol = "FUNDB1USDT"
	fundAtB1Cut.FundingRate = 0.0002

	// Boundary 2: nil OI -> fail-closed on shorts (§4.3 #1)
	nilOI := baseValid
	nilOI.Symbol = "NILOIUSDT"
	nilOI.OpenInterestBase = nil
	nilOI.OpenInterestValueUSD = nil

	// Boundary 3: steep perp backwardation (mark - last)/mark <= -0.0030 (§4.3 #2)
	backwardated := baseValid
	backwardated.Symbol = "SQUEEZEUSDT"
	backwardated.MarkPrice = 49.80 // (49.80 - 50.0)/49.80 = -0.004016 <= -0.0030

	// Boundary 4: < 168 completed 1h bars maturity (§4.3 #3)
	immature := baseValid
	immature.Symbol = "NEWLISTUSDT"
	immature.Bars1h = makeCustomCompleted1hBars(evalHour, 167, 50.0, 1.0, 1.0)

	// Boundary 5: stop width > 15% (§4.3 #4: ATR14 = 4.0 -> 2*4/50 = 16% > 15%)
	wideStop := baseValid
	wideStop.Symbol = "WIDESTOPUSDT"
	wideStop.Bars1h = makeCustomCompleted1hBars(evalHour, 170, 50.0, 4.0, 4.0)

	ev := NewB3OverhangShortEvaluator()
	if !ev.IsUnvalidatedCandidate() {
		t.Fatalf("B3 must be flagged as an unvalidated candidate proposal")
	}
	out := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{baseValid, fundAtB1Cut, nilOI, backwardated, immature, wideStop},
	})
	if !out.Telemetry.ConservationOK {
		t.Fatalf("B3 conservation failed: %+v", out.Telemetry)
	}
	if len(out.Signals) != 1 || out.Signals[0].Symbol != "ARBUSDT" || out.Signals[0].Direction != "short" {
		t.Fatalf("expected only ARBUSDT short to fire, got signals=%+v reasons=%v", out.Signals, out.ReasonCounts)
	}
	if out.ReasonCounts[ReasonRouteOIMissingOrLow] != 1 ||
		out.ReasonCounts[ReasonRouteShortSqueezeHazard] != 1 ||
		out.ReasonCounts[ReasonRouteInsufficientMaturity] != 1 ||
		out.ReasonCounts[ReasonRouteStopWidthExceeded] != 1 {
		t.Fatalf("unexpected B3 boundary reason counts: %v", out.ReasonCounts)
	}
}

func TestB5OIFlushEvaluatorFireAndBoundaries(t *testing.T) {
	evalHour := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	snapAt := evalHour.Add(-1 * time.Minute)

	// 1. Valid LONG flush reversal: Price dropped 106 -> 100 (-3.0 * ATR14 where ATR14=2.0),
	//    4h base OI dropped 100k -> 93k (-7.0% <= -5.0%), trailing 1h closed flow > 0 (11/12 buckets),
	//    65 completed 1h bars (>= 60 long maturity).
	longFlush := RouteSymbolInput{
		Symbol:               "AVAXUSDT",
		SnapshotAt:           snapAt,
		LastPrice:            100.0,
		MarkPrice:            99.95,
		QuoteVolume24h:       35_000_000,
		FundingRate:          -0.0002,
		FundingKnown:         true,
		OpenInterestBase:     rf64p(93_000),
		OpenInterestValueUSD: rf64p(9_300_000),
		HistorySnapshots: []RouteSnapshotPoint{
			{CapturedAt: evalHour.Add(-4 * time.Hour), LastPrice: 106.0, OpenInterestBase: rf64p(100_000)},
		},
		FlowBuckets: makeClosedRouteFlowBuckets(evalHour, 11, 8_000, 0, 0, nil),
		Bars1h:      makeCustomCompleted1hBars(evalHour, 65, 100.0, 2.0, 2.0),
	}

	// 2. Valid SHORT squeeze-flush reversal: Price spiked 94 -> 100 (+3.0 * ATR14),
	//    4h base OI dropped -6.0%, trailing 1h closed flow < 0, funding = -0.0001 > -0.0003,
	//    170 completed 1h bars (>= 168 short maturity).
	shortFlush := RouteSymbolInput{
		Symbol:               "WIFUSDT",
		SnapshotAt:           snapAt,
		LastPrice:            100.0,
		MarkPrice:            100.05,
		QuoteVolume24h:       40_000_000,
		FundingRate:          -0.0001,
		FundingKnown:         true,
		OpenInterestBase:     rf64p(94_000),
		OpenInterestValueUSD: rf64p(9_400_000),
		HistorySnapshots: []RouteSnapshotPoint{
			{CapturedAt: evalHour.Add(-4 * time.Hour), LastPrice: 94.0, OpenInterestBase: rf64p(100_000)},
		},
		FlowBuckets: makeClosedRouteFlowBuckets(evalHour, 12, -6_000, 0, 0, nil),
		Bars1h:      makeCustomCompleted1hBars(evalHour, 170, 100.0, 2.0, 2.0),
	}

	// 3. Boundary no-fire: SHORT flush with cornered-spot funding == -0.0003 (requires strictly > -0.0003)
	corneredShort := shortFlush
	corneredShort.Symbol = "CORNERUSDT"
	corneredShort.FundingRate = -0.0003

	// 4. Boundary no-fire: 1h flow buckets = 9 < 10
	shortFlow1h := longFlush
	shortFlow1h.Symbol = "GAPFLOWUSDT"
	shortFlow1h.FlowBuckets = makeClosedRouteFlowBuckets(evalHour, 9, 8_000, 0, 0, nil)

	ev := NewB5OIFlushEvaluator()
	if !ev.IsUnvalidatedCandidate() {
		t.Fatalf("B5 must be flagged as an unvalidated candidate proposal")
	}
	out := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{longFlush, shortFlush, corneredShort, shortFlow1h},
	})
	if !out.Telemetry.ConservationOK {
		t.Fatalf("B5 conservation failed: %+v", out.Telemetry)
	}
	if len(out.Signals) != 2 {
		t.Fatalf("expected 2 B5 signals (AVAX long + WIF short), got %d (reasons=%v)", len(out.Signals), out.ReasonCounts)
	}
	for _, s := range out.Signals {
		if s.MakerEntry {
			t.Fatalf("B5 default maker_entry must be false (§5.5), got true on %s", s.Symbol)
		}
	}
}

// TestAllBucketsPoisonRowZeroLookaheadAndConservation enforces §7.5 Invariants #3 & #4:
// Inserting poison data at `ts = evalHourUnix` ([12:00, 12:05) unclosed 5m flow
// bucket), `OpenTime = 12:00:00` (forming 1h bar with High=1e9), and future
// snapshot `CapturedAt = 12:05:00` must produce BIT-IDENTICAL output across ALL
// four bucket evaluators (`B1`, `B2`, `B3`, `B5`).
func TestAllBucketsPoisonRowZeroLookaheadAndConservation(t *testing.T) {
	evalHour := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	snapAt := evalHour.Add(-30 * time.Second)

	buildCleanUniverse := func() []RouteSymbolInput {
		return []RouteSymbolInput{
			// Fires B1 long
			{
				Symbol:               "B1SYM",
				SnapshotAt:           snapAt,
				LastPrice:            100.0,
				MarkPrice:            100.0,
				High24h:              110.0,
				Low24h:               90.0,
				Range24hKnown:        true,
				QuoteVolume24h:       30_000_000,
				FundingRate:          -0.0001,
				FundingKnown:         true,
				OpenInterestBase:     rf64p(100_000),
				OpenInterestValueUSD: rf64p(10_000_000),
				FlowBuckets:          makeClosedRouteFlowBuckets(evalHour, 44, 5_000, 0.90, 1.30, nil),
				Bars1h:               makeCustomCompleted1hBars(evalHour, 170, 100.0, 2.0, 2.0),
			},
			// Fires B2 long
			{
				Symbol:               "B2SYM",
				SnapshotAt:           snapAt,
				LastPrice:            100.0,
				MarkPrice:            100.0,
				High24h:              103.0,
				Low24h:               97.0,
				Range24hKnown:        true,
				QuoteVolume24h:       25_000_000,
				FundingRate:          0.0001,
				FundingKnown:         true,
				OpenInterestBase:     rf64p(105_000),
				OpenInterestValueUSD: rf64p(10_500_000),
				HistorySnapshots: []RouteSnapshotPoint{
					{CapturedAt: evalHour.Add(-6 * time.Hour), LastPrice: 99.5, OpenInterestBase: rf64p(100_000)},
				},
				FlowBuckets: makeClosedRouteFlowBuckets(evalHour, 44, 4_000, 1.00, 1.15, nil),
				Bars1h:      makeCustomCompleted1hBars(evalHour, 170, 100.0, 2.0, 1.2),
			},
			// Fires B3 short
			{
				Symbol:               "B3SYM",
				SnapshotAt:           snapAt,
				LastPrice:            50.0,
				MarkPrice:            50.02,
				High24h:              53.0,
				Low24h:               48.0,
				Range24hKnown:        true,
				PriceChange24hPct:    -3.5,
				QuoteVolume24h:       20_000_000,
				FundingRate:          0.0001,
				FundingKnown:         true,
				OpenInterestBase:     rf64p(206_000),
				OpenInterestValueUSD: rf64p(10_300_000),
				HistorySnapshots: []RouteSnapshotPoint{
					{CapturedAt: evalHour.Add(-4 * time.Hour), LastPrice: 51.0, OpenInterestBase: rf64p(200_000)},
				},
				FlowBuckets: makeClosedRouteFlowBuckets(evalHour, 44, -4_000, 2.50, 1.90, nil),
				Bars1h:      makeCustomCompleted1hBars(evalHour, 170, 50.0, 1.0, 1.0),
			},
			// Fires B5 long
			{
				Symbol:               "B5SYM",
				SnapshotAt:           snapAt,
				LastPrice:            100.0,
				MarkPrice:            100.0,
				High24h:              112.0,
				Low24h:               98.0,
				Range24hKnown:        true,
				QuoteVolume24h:       30_000_000,
				FundingRate:          0.00005,
				FundingKnown:         true,
				OpenInterestBase:     rf64p(92_000),
				OpenInterestValueUSD: rf64p(9_200_000),
				HistorySnapshots: []RouteSnapshotPoint{
					{CapturedAt: evalHour.Add(-4 * time.Hour), LastPrice: 106.0, OpenInterestBase: rf64p(100_000)},
				},
				FlowBuckets: makeClosedRouteFlowBuckets(evalHour, 44, 5_000, 1.10, 1.10, nil),
				Bars1h:      makeCustomCompleted1hBars(evalHour, 170, 100.0, 2.0, 2.0),
			},
			// BTC closed 4h/1h clock + TP1SYM + AMPSYM + PRMSYM + ASMSYM firing their respective shadow buckets
			buildTP1BTCFixture(evalHour, TP1BTCRegimeUp),
			buildTP1CandidateFixture(evalHour, defaultValidLongSpec("TP1SYM")),
			buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("AMPSYM")),
			buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("PRMSYM")),
			buildASMCandidateFixture(evalHour, defaultASMStage2TrigBLongSpec("ASMSYM")),
		}
	}

	cleanSyms := buildCleanUniverse()
	poisonSyms := buildCleanUniverse()
	for i := range poisonSyms {
		// 1. Poison 5m bucket at exact evalHourUnix ([12:00, 12:05)) flipping flow, LS, and OI!
		poisonFlow := -1e15
		if poisonSyms[i].Symbol == "B3SYM" {
			poisonFlow = +1e15
		}
		poisonSyms[i].FlowBuckets = append(poisonSyms[i].FlowBuckets, RouteFlowBucket{
			Ts:                evalHour.Unix(),
			OpenInterest:      rf64p(1e15),
			OpenInterestValue: rf64p(1e15),
			GlobalLSAccount:   rf64p(0.01),
			TopLSPosition:     rf64p(99.0),
			NetFlowQuote:      &poisonFlow,
		})
		// 2. Poison forming 4h / 1h / raw-1h / 15m bars at OpenTime = 12:00:00!
		poisonSyms[i].Bars4h = append(poisonSyms[i].Bars4h, market.KlineBar{
			Time:   evalHour.UnixMilli(),
			Open:   52000.0,
			High:   1e9,
			Low:    1.0,
			Close:  1.0,
			Volume: 1e12,
		})
		poisonSyms[i].Bars1h = append(poisonSyms[i].Bars1h, market.KlineBar{
			Time:   evalHour.UnixMilli(),
			Open:   100.0,
			High:   1e9,
			Low:    0.0001,
			Close:  5e8,
			Volume: 1e12,
		})
		poisonSyms[i].Klines1h = append(poisonSyms[i].Klines1h, market.Kline{
			OpenTime:            evalHour.UnixMilli(),
			Open:                100.0,
			High:                1e9,
			Low:                 0.0001,
			Close:               1.0,
			Volume:              1e9,
			QuoteVolume:         1e12,
			TakerBuyQuoteVolume: 0.01 * 1e12,
		})
		poisonSyms[i].Bars15m = append(poisonSyms[i].Bars15m, market.KlineBar{
			Time:   evalHour.UnixMilli(),
			Open:   100.0,
			High:   1e9,
			Low:    0.0001,
			Close:  5e8,
			Volume: 1e12,
		})
		// 3. Future poison snapshot at 12:05:00!
		poisonSyms[i].HistorySnapshots = append(poisonSyms[i].HistorySnapshots, RouteSnapshotPoint{
			CapturedAt:           evalHour.Add(5 * time.Minute),
			LastPrice:            999_999.0,
			QuoteVolume24h:       1e15,
			FundingRate:          0.05,
			FundingKnown:         true,
			OpenInterestBase:     rf64p(1.0),
			OpenInterestValueUSD: rf64p(1.0),
		})
	}

	for _, ev := range DefaultBucketEvaluators() {
		cleanOut := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: cleanSyms})
		poisonOut := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: poisonSyms})

		if !cleanOut.Telemetry.ConservationOK || !poisonOut.Telemetry.ConservationOK {
			t.Fatalf("[%s] conservation check failed: clean=%+v poison=%+v", ev.BucketID(), cleanOut.Telemetry, poisonOut.Telemetry)
		}
		if len(cleanOut.Signals) == 0 {
			t.Fatalf("[%s] expected >= 1 clean signal in test universe, got 0 (reasons=%v)", ev.BucketID(), cleanOut.ReasonCounts)
		}

		cleanJSON, err1 := json.Marshal(cleanOut.Signals)
		poisonJSON, err2 := json.Marshal(poisonOut.Signals)
		if err1 != nil || err2 != nil || string(cleanJSON) != string(poisonJSON) {
			t.Fatalf("[%s] ZERO-LOOKAHEAD VIOLATION — poison row altered signals!\nclean:  %s\npoison: %s",
				ev.BucketID(), string(cleanJSON), string(poisonJSON))
		}

		cleanTelJSON, _ := json.Marshal(cleanOut.Telemetry)
		poisonTelJSON, _ := json.Marshal(poisonOut.Telemetry)
		if string(cleanTelJSON) != string(poisonTelJSON) {
			t.Fatalf("[%s] ZERO-LOOKAHEAD VIOLATION — poison row altered telemetry!\nclean:  %s\npoison: %s",
				ev.BucketID(), string(cleanTelJSON), string(poisonTelJSON))
		}
	}
}

func TestB3AndB5_MissingOISymbolsDropGlobalAndTargetCoveragePct(t *testing.T) {
	evalHour := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	evalTime := evalHour.Add(15 * time.Second)
	snapAt := evalHour.Add(-30 * time.Second)

	// --- Part 1: B3 (b3_overhang_short) ---
	// 5 $25M QV symbols with PriceChange24hPct < 0 (all in B3's negative-24h target cohort):
	//   - 2 symbols with complete OI + flow + LS (data-ready)
	//   - 2 symbols with missing OI (!hasOIVal -> must enter EligibleN & TargetCohortEligibleN, stay unready, and reject fail-closed)
	//   - 1 symbol with known low OI ($2M < $5M B3MinOIValueUSD -> true size ineligibility, excluded BEFORE EligibleN)
	bars170B3 := makeCustomCompleted1hBars(evalHour, 170, 50.0, 1.0, 1.0)
	makeB3Sym := func(sym string, oiBase, oiVal *float64, histOI *float64) RouteSymbolInput {
		return RouteSymbolInput{
			Symbol:               sym,
			SnapshotAt:           snapAt,
			LastPrice:            50.0,
			MarkPrice:            50.01,
			PriceChange24hPct:    -4.5, // negative 24h return -> target cohort!
			QuoteVolume24h:       25_000_000,
			FundingRate:          0.0001,
			FundingKnown:         true,
			OpenInterestBase:     oiBase,
			OpenInterestValueUSD: oiVal,
			HistorySnapshots: []RouteSnapshotPoint{
				{CapturedAt: evalHour.Add(-4 * time.Hour), LastPrice: 51.0, OpenInterestBase: histOI},
			},
			FlowBuckets: makeClosedRouteFlowBuckets(evalHour, 40, -3_500, 2.40, 1.90, nil),
			Bars1h:      bars170B3,
		}
	}

	b3Syms := []RouteSymbolInput{
		makeB3Sym("B3READY1USDT", rf64p(210_000), rf64p(10_500_000), rf64p(200_000)),
		makeB3Sym("B3READY2USDT", rf64p(220_000), rf64p(11_000_000), rf64p(200_000)),
		makeB3Sym("B3MISSOI1USDT", nil, nil, nil),
		makeB3Sym("B3MISSOI2USDT", nil, nil, nil),
		makeB3Sym("B3LOWOIUSDT", rf64p(40_000), rf64p(2_000_000), rf64p(38_000)), // known $2M < $5M
	}

	b3Out := NewB3OverhangShortEvaluator().Evaluate(RouteEvalInput{
		EvalTime: evalTime,
		Symbols:  b3Syms,
	})
	if !b3Out.Telemetry.ConservationOK {
		t.Fatalf("B3 conservation failed: %+v", b3Out.Telemetry)
	}
	if len(b3Out.Signals) != 2 {
		t.Fatalf("expected 2 B3 signals (only OI-ready symbols fire; missing OI rejected fail-closed), got %d: %+v", len(b3Out.Signals), b3Out.Signals)
	}
	if b3Out.ReasonCounts[ReasonRouteOIMissingOrLow] != 3 {
		t.Fatalf("expected 3 B3 ReasonRouteOIMissingOrLow (1 low OI + 2 missing OI), got %v", b3Out.ReasonCounts)
	}
	if b3Out.Telemetry.EligibleN != 4 || b3Out.Telemetry.DataReadyN != 2 ||
		math.Abs(b3Out.Telemetry.GlobalDataReadyPct-50.0) > 1e-6 {
		t.Fatalf("B3 global coverage failed to reflect missing OI (want 2/4 = 50.0%%): %+v", b3Out.Telemetry)
	}
	if b3Out.Telemetry.TargetCohortEligibleN != 4 || b3Out.Telemetry.TargetCohortReadyN != 2 ||
		math.Abs(b3Out.Telemetry.TargetCohortDataReadyPct-50.0) > 1e-6 || !b3Out.Telemetry.CoverageCompromised {
		t.Fatalf("B3 target-cohort coverage failed to reflect missing OI (want 2/4 = 50.0%%, compromised=true): %+v", b3Out.Telemetry)
	}

	// --- Part 2: B5 (b5_oi_flush) ---
	// 5 $30M QV symbols with |Price(t) - Price(t-4h)| / ATR14 = 6.0 / 2.0 = 3.0 >= 2.5 (all in B5's mover target cohort):
	//   - 2 symbols with complete OI (-7% 4h base OI drop)
	//   - 2 symbols with missing OI (!hasOIVal -> must enter EligibleN & TargetCohortEligibleN, stay unready, and reject fail-closed)
	//   - 1 symbol with known low OI ($4M < $8M B5MinOIValueUSD -> true size ineligibility, excluded BEFORE EligibleN)
	bars170B5 := makeCustomCompleted1hBars(evalHour, 170, 100.0, 2.0, 2.0)
	makeB5Sym := func(sym string, oiBase, oiVal *float64, histOI *float64) RouteSymbolInput {
		return RouteSymbolInput{
			Symbol:               sym,
			SnapshotAt:           snapAt,
			LastPrice:            100.0,
			MarkPrice:            100.0,
			QuoteVolume24h:       30_000_000,
			FundingRate:          -0.0001,
			FundingKnown:         true,
			OpenInterestBase:     oiBase,
			OpenInterestValueUSD: oiVal,
			HistorySnapshots: []RouteSnapshotPoint{
				{CapturedAt: evalHour.Add(-4 * time.Hour), LastPrice: 106.0, OpenInterestBase: histOI},
			},
			FlowBuckets: makeClosedRouteFlowBuckets(evalHour, 11, 8_000, 0, 0, nil),
			Bars1h:      bars170B5,
		}
	}

	b5Syms := []RouteSymbolInput{
		makeB5Sym("B5READY1USDT", rf64p(93_000), rf64p(9_300_000), rf64p(100_000)),
		makeB5Sym("B5READY2USDT", rf64p(92_000), rf64p(9_200_000), rf64p(100_000)),
		makeB5Sym("B5MISSOI1USDT", nil, nil, nil),
		makeB5Sym("B5MISSOI2USDT", nil, nil, nil),
		makeB5Sym("B5LOWOIUSDT", rf64p(40_000), rf64p(4_000_000), rf64p(45_000)), // known $4M < $8M
	}

	b5Out := NewB5OIFlushEvaluator().Evaluate(RouteEvalInput{
		EvalTime: evalTime,
		Symbols:  b5Syms,
	})
	if !b5Out.Telemetry.ConservationOK {
		t.Fatalf("B5 conservation failed: %+v", b5Out.Telemetry)
	}
	if len(b5Out.Signals) != 2 {
		t.Fatalf("expected 2 B5 signals (only OI-ready symbols fire; missing OI rejected fail-closed), got %d: %+v", len(b5Out.Signals), b5Out.Signals)
	}
	if b5Out.ReasonCounts[ReasonRouteOIMissingOrLow] != 3 {
		t.Fatalf("expected 3 B5 ReasonRouteOIMissingOrLow (1 low OI + 2 missing OI), got %v", b5Out.ReasonCounts)
	}
	if b5Out.Telemetry.EligibleN != 4 || b5Out.Telemetry.DataReadyN != 2 ||
		math.Abs(b5Out.Telemetry.GlobalDataReadyPct-50.0) > 1e-6 {
		t.Fatalf("B5 global coverage failed to reflect missing OI (want 2/4 = 50.0%%): %+v", b5Out.Telemetry)
	}
	if b5Out.Telemetry.TargetCohortEligibleN != 4 || b5Out.Telemetry.TargetCohortReadyN != 2 ||
		math.Abs(b5Out.Telemetry.TargetCohortDataReadyPct-50.0) > 1e-6 || !b5Out.Telemetry.CoverageCompromised {
		t.Fatalf("B5 target-cohort coverage failed to reflect missing OI (want 2/4 = 50.0%%, compromised=true): %+v", b5Out.Telemetry)
	}

	// --- Part 3: FinalizeBucketCoverageTelemetry 0/0 with universeTotal > 0 must NOT report 100.0% ---
	zeroEligOut := NewB3OverhangShortEvaluator().Evaluate(RouteEvalInput{
		EvalTime: evalTime,
		Symbols: []RouteSymbolInput{
			makeB3Sym("TINY1USDT", rf64p(20_000), rf64p(1_000_000), rf64p(20_000)),
			makeB3Sym("TINY2USDT", rf64p(30_000), rf64p(1_500_000), rf64p(30_000)),
		},
	})
	if zeroEligOut.Telemetry.UniverseTotal != 2 || zeroEligOut.Telemetry.EligibleN != 0 ||
		zeroEligOut.Telemetry.GlobalDataReadyPct != 0.0 || !zeroEligOut.Telemetry.CoverageCompromised ||
		!zeroEligOut.Telemetry.ConservationOK {
		t.Fatalf("expected universeTotal=2, eligibleN=0 -> GlobalDataReadyPct=0.0 & CoverageCompromised=true, got %+v", zeroEligOut.Telemetry)
	}
}
