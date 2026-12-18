package kernel

import (
	"math"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func boolPtr(b bool) *bool { return &b }

func makeTestSignal(bucketID, sym, dir string, evalHour time.Time) RouteSignal {
	sl := 95.0
	if dir == "short" {
		sl = 105.0
	}
	return RouteSignal{
		BucketID:             bucketID,
		RuleHash:             "hash_" + bucketID,
		TriggerTime:          evalHour,
		EvalHour:             evalHour,
		SnapshotAt:           evalHour.Add(-time.Minute),
		Symbol:               sym,
		Direction:            dir,
		EntryRefPrice:        100.0,
		ATR14_1h:             2.5,
		StopDistance:         5.0,
		StopLoss:             sl,
		QuoteVolume24h:       30_000_000,
		OpenInterestValueUSD: rf64p(12_000_000),
		FundingRate:          0.0001,
		FundingKnown:         true,
		ExitMode:             store.RouteExitModeP47TimeSL,
		TimeExitHours:        12.0,
		MakerEntry:           true,
		VetoMode:             store.RouteVetoModePureVeto,
	}
}

func TestRouterInertWhenDefaultOffOrShadowOnly(t *testing.T) {
	h := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	sigs := []RouteSignal{makeTestSignal(store.BucketIDP47H1, "SOLUSDT", "long", h)}

	// 1. MultiRouteEnabled = false -> inert
	out1 := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled: false,
		EvalHour:          h,
		BucketConfigs: map[string]store.RouteBucketConfig{
			store.BucketIDP47H1: {Mode: store.RouteModeLiveFull},
		},
		RawSignals: sigs,
	})
	if !out1.Inert || len(out1.Selected) != 0 {
		t.Fatalf("router must be inert when MultiRouteEnabled=false: %+v", out1)
	}

	// 2. MultiRouteEnabled = true, but all buckets are "off" or "shadow" -> inert
	out2 := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled: true,
		EvalHour:          h,
		BucketConfigs: map[string]store.RouteBucketConfig{
			store.BucketIDP47H1:           {Mode: store.RouteModeShadow},
			store.BucketIDB3OverhangShort: {Mode: store.RouteModeOff},
		},
		RawSignals: sigs,
	})
	if !out2.Inert || len(out2.Selected) != 0 {
		t.Fatalf("router must be inert when no bucket is in live mode: %+v", out2)
	}
}

func TestRouterFourCaseConflictMatrix(t *testing.T) {
	h := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	cfgs := map[string]store.RouteBucketConfig{
		store.BucketIDP47H1:           {Mode: store.RouteModeLiveFull},
		store.BucketIDB3OverhangShort: {Mode: store.RouteModeLiveProbation},
		store.BucketIDB5OIFlush:       {Mode: store.RouteModeLiveProbation, MakerEntry: boolPtr(false)},
	}

	// Case 1: Simultaneous opposite-side clash on CLASHUSDT -> MUTUAL_CANCEL (emit neither!)
	// Case 2: Simultaneous same-side co-fire on COFIREUSDT -> DEDUP_SINGLE_SLOT (1.0x risk, LIVE_FULL wins primary)
	// Case 3: Signal opposes open position on OPPOSEUSDT -> HOLD_INCUMBENT_DROP_CHALLENGER
	// Case 4: Signal matches resting maker intent on SAMEUSDT -> NO_PYRAMID_DROP
	sigs := []RouteSignal{
		makeTestSignal(store.BucketIDP47H1, "CLASHUSDT", "long", h),
		makeTestSignal(store.BucketIDB3OverhangShort, "CLASHUSDT", "short", h),

		makeTestSignal(store.BucketIDB5OIFlush, "COFIREUSDT", "long", h),
		makeTestSignal(store.BucketIDP47H1, "COFIREUSDT", "long", h),

		makeTestSignal(store.BucketIDB3OverhangShort, "OPPOSEUSDT", "short", h),
		makeTestSignal(store.BucketIDB3OverhangShort, "SAMEUSDT", "short", h),
	}

	out := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled: true,
		TraderID:          "trader-bx",
		EvalHour:          h,
		MaxPositions:      4,
		ProbationRiskPct:  0.75,
		FullRiskPct:       1.50,
		BucketConfigs:     cfgs,
		RawSignals:        sigs,
		OpenPositions: []RouteOpenPosition{
			{Symbol: "OPPOSEUSDT", Direction: "long", BucketID: store.BucketIDP47H5, OpenedAt: h.Add(-2 * time.Hour)},
			{Symbol: "SAMEUSDT", Direction: "short", BucketID: store.BucketIDB3OverhangShort, OpenedAt: h.Add(-5 * time.Minute), IsInFlight: true},
		},
	})

	if len(out.Selected) != 1 {
		t.Fatalf("expected exactly 1 survivor (COFIREUSDT deduped), got %d: %+v (decisions=%+v)",
			len(out.Selected), out.Selected, out.Decisions)
	}
	sel := out.Selected[0]
	if sel.Symbol != "COFIREUSDT" || sel.BucketID != store.BucketIDP47H1 {
		t.Fatalf("expected COFIREUSDT primary attributed to LIVE_FULL p47_h1, got %+v", sel)
	}
	if len(sel.CoBuckets) != 2 || sel.CoBuckets[0] != store.BucketIDB5OIFlush || sel.CoBuckets[1] != store.BucketIDP47H1 {
		t.Fatalf("expected sorted CoBuckets=[b5_oi_flush, p47_h1], got %v", sel.CoBuckets)
	}
	// Verify 1.0x single-slot risk (1.50%, NEVER 2.0x = 3.00%!)
	if math.Abs(sel.RiskPctOverride-1.50) > 1e-9 {
		t.Fatalf("expected 1.0x single-trade risk 1.50%%, got %.2f%%", sel.RiskPctOverride)
	}
	if out.Counts[RouteDispositionCancelledOpposingBucket] != 2 ||
		out.Counts[RouteDispositionDedupMerged] != 1 ||
		out.Counts[RouteDispositionBlockedOpposingPos] != 1 ||
		out.Counts[RouteDispositionBlockedSamePos] != 1 {
		t.Fatalf("unexpected conflict disposition counts: %v", out.Counts)
	}
}

func TestRouterThreeTierPriorityDeterminismAndCaps(t *testing.T) {
	h := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	cfgs := map[string]store.RouteBucketConfig{
		store.BucketIDP47H1:           {Mode: store.RouteModeLiveFull},
		store.BucketIDP47H5:           {Mode: store.RouteModeLiveFull},
		store.BucketIDB3OverhangShort: {Mode: store.RouteModeLiveProbation},
	}

	// Book currently holds 1 LONG in p47_h1 on BTCUSDT (opened 3h ago, healthy +0.4R).
	// Remaining open_slots = 1 (max_positions = 2).
	// Candidates:
	//   - p47_h1 LONG on ADAUSDT (same side, same bucket)
	//   - p47_h5 LONG on SUIUSDT (same side, diversified bucket)
	//   - p47_h1 SHORT on XRPUSDT (delta-balanced opposite side, same bucket)
	//   - p47_h5 SHORT on ZECUSDT (Tier 1 LIVE_FULL + Tier 2A delta-balanced SHORT + Tier 2B 0-slot bucket -> MUST WIN!)
	//   - b3_overhang_short SHORT on WIFUSDT (Tier 1 LIVE_PROBATION -> lower than LIVE_FULL)
	out := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled:       true,
		TraderID:                "trader-bx",
		EvalHour:                h,
		MaxPositions:            2,
		MaxSameSideOpensPerHour: 1,
		BucketConfigs:           cfgs,
		OpenPositions: []RouteOpenPosition{
			{Symbol: "BTCUSDT", Direction: "long", BucketID: store.BucketIDP47H1, OpenedAt: h.Add(-3 * time.Hour), HasUnrealizedR: true, UnrealizedR: 0.4},
		},
		RawSignals: []RouteSignal{
			makeTestSignal(store.BucketIDP47H1, "ADAUSDT", "long", h),
			makeTestSignal(store.BucketIDP47H5, "SUIUSDT", "long", h),
			makeTestSignal(store.BucketIDP47H1, "XRPUSDT", "short", h),
			makeTestSignal(store.BucketIDP47H5, "ZECUSDT", "short", h),
			makeTestSignal(store.BucketIDB3OverhangShort, "WIFUSDT", "short", h),
		},
	})
	if len(out.Selected) != 1 || out.Selected[0].Symbol != "ZECUSDT" || out.Selected[0].BucketID != store.BucketIDP47H5 {
		t.Fatalf("expected ZECUSDT (LIVE_FULL + delta-balanced SHORT + 0-slot bucket p47_h5) to win Slot 2, got %+v", out.Selected)
	}

	// Verify Tier-3 fnv64a determinism (50 repeats identical) AND absence of alphabetical bias across 24 UTC hours.
	tickers := []string{"AAVEUSDT", "ADAUSDT", "DOGEUSDT", "SOLUSDT", "WIFUSDT", "ZECUSDT"}
	wonAtLeastOnce := make(map[string]int)
	for hr := 0; hr < 24; hr++ {
		evalH := h.Add(time.Duration(hr) * time.Hour)
		var batch []RouteSignal
		for _, sym := range tickers {
			batch = append(batch, makeTestSignal(store.BucketIDP47H1, sym, "long", evalH))
		}
		firstRun := ArbitrateRoutes(RouteArbitrationInput{
			MultiRouteEnabled:       true,
			TraderID:                "trader-bx",
			EvalHour:                evalH,
			MaxPositions:            2,
			MaxSameSidePerBucket:    2,
			MaxSameSideOpensPerHour: 1, // at most 1 LONG per hour!
			BucketConfigs:           map[string]store.RouteBucketConfig{store.BucketIDP47H1: {Mode: store.RouteModeLiveFull}},
			RawSignals:              batch,
		})
		if len(firstRun.Selected) != 1 {
			t.Fatalf("expected 1 LONG selected under max_same_side_opens_per_hour=1, got %d", len(firstRun.Selected))
		}
		winner := firstRun.Selected[0].Symbol
		wonAtLeastOnce[winner]++

		if hr == 0 {
			for rep := 0; rep < 50; rep++ {
				repRun := ArbitrateRoutes(RouteArbitrationInput{
					MultiRouteEnabled:       true,
					TraderID:                "trader-bx",
					EvalHour:                evalH,
					MaxPositions:            2,
					MaxSameSidePerBucket:    2,
					MaxSameSideOpensPerHour: 1,
					BucketConfigs:           map[string]store.RouteBucketConfig{store.BucketIDP47H1: {Mode: store.RouteModeLiveFull}},
					RawSignals:              batch,
				})
				if len(repRun.Selected) != 1 || repRun.Selected[0].Symbol != winner {
					t.Fatalf("non-deterministic tie-break on repeat %d: got %v want %s", rep, repRun.Selected, winner)
				}
			}
		}
	}
	// Under alphabetical FCFS, AAVEUSDT would win 24/24 hours and late tickers 0/24!
	if wonAtLeastOnce["AAVEUSDT"] == 24 || len(wonAtLeastOnce) < 3 {
		t.Fatalf("fnv64a tie-break failed to eliminate alphabetical starvation: distribution=%v", wonAtLeastOnce)
	}

	// Verify -0.50R cascade bleed guard blocks 2nd same-side open in a later hour,
	// and 6h post-stop cooldown blocks re-entry (§3.3, §7.1, §7.2).
	bleedAndPostStop := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled: true,
		TraderID:          "trader-bx",
		EvalHour:          h,
		MaxPositions:      2,
		BucketConfigs:     cfgs,
		OpenPositions: []RouteOpenPosition{
			{Symbol: "SOLUSDT", Direction: "long", BucketID: store.BucketIDP47H1, OpenedAt: h.Add(-2 * time.Hour), HasUnrealizedR: true, UnrealizedR: -0.60},
		},
		PostStopCooldowns: map[string]time.Time{
			P47CooldownKey("DOGEUSDT", "short"): h.Add(-3 * time.Hour), // 3h < 6h -> blocked!
		},
		RawSignals: []RouteSignal{
			makeTestSignal(store.BucketIDP47H5, "SUIUSDT", "long", h),             // blocked by SOLUSDT bleeding -0.60R <= -0.50R
			makeTestSignal(store.BucketIDB3OverhangShort, "DOGEUSDT", "short", h), // blocked by 6h post-stop cooldown
		},
	})
	if len(bleedAndPostStop.Selected) != 0 ||
		bleedAndPostStop.Counts[RouteDispositionBlockedSameSideBleeding] != 1 ||
		bleedAndPostStop.Counts[RouteDispositionBlockedPostStopCooldown] != 1 {
		t.Fatalf("expected bleed guard and 6h post-stop cooldown rejections, got %+v", bleedAndPostStop)
	}
}

func TestSymmetricShortKernelGatesAndRouteLock(t *testing.T) {
	oi1, oi4 := 1.5, 1.0
	shortChecks := &primaryChecks{
		Timeframe:      "15m",
		ATR14:          2.0,
		EMA20:          101.0,
		DistATR:        -0.5, // within [-1.8, +0.8]
		SwingLow:       90.0,
		SwingHigh:      105.0,
		VolRatio:       0.8,
		VolBars:        20,
		OK:             true,
		HTFOK:          true,
		Aligned4h:      false,
		Aligned1h:      false,
		ShortAligned4h: true, // price < EMA20 < EMA50
		ShortAligned1h: true,
		Dist1hATR:      -1.0, // >= -2.5
		RSI1h:          40.0, // >= 22
		OIChange1h:     &oi1,
		OIChange4h:     &oi4,
		FundingRate:    0.0001, // > -0.0005
		FundingKnown:   true,
	}

	makeShortGates := func(c *primaryChecks, symShort bool) decisionGateParams {
		return decisionGateParams{
			minPositionSize:     12,
			minRiskRewardRatio:  1.8,
			guardPricingMode:    true,
			p43HardGates:        true,
			symmetricShortGates: symShort,
			priceOf:             func(string) (float64, bool) { return 100.0, true },
			checksOf:            func(string) *primaryChecks { return c },
			candidateMetaOf: func(string) (candidateMeta, bool) {
				return candidateMeta{BoardSide: "short"}, true
			},
		}
	}

	// 1. Clean downtrend short passes when symmetric_short_gates = true.
	cleanShort := Decision{
		Symbol: "SOLUSDT", Action: "open_short", Leverage: 5,
		PositionSizeUSD: 100, StopLoss: 106, TakeProfit: 88, Confidence: 85,
	}
	if err := validateDecision(&cleanShort, 1000, 10, 5, 3, 1, makeShortGates(shortChecks, true)); err != nil {
		t.Fatalf("clean symmetric short failed: %v", err)
	}

	// 2. G-S2: Extreme negative funding (<= -0.0005) rejects open_short when symmetric_short_gates = true,
	//    but stays untouched when symmetric_short_gates = false (default-off!).
	negFund := *shortChecks
	negFund.FundingRate = -0.0005
	dOff := cleanShort
	if err := validateDecision(&dOff, 1000, 10, 5, 3, 1, makeShortGates(&negFund, false)); err != nil {
		t.Fatalf("default-off symmetric_short_gates=false must not reject open_short: %v", err)
	}
	dOn := cleanShort
	if err := validateDecision(&dOn, 1000, 10, 5, 3, 1, makeShortGates(&negFund, true)); err == nil || !strings.Contains(err.Error(), "G-S2") {
		t.Fatalf("expected G-S2 negative-funding squeeze rejection, got %v", err)
	}

	// 3. G-S3: Discretionary P43 short gates reject misaligned HTF, RSI < 22, long board, and vol-chase.
	badHTF := *shortChecks
	badHTF.ShortAligned4h = false
	dHTF := cleanShort
	if err := validateDecision(&dHTF, 1000, 10, 5, 3, 1, makeShortGates(&badHTF, true)); err == nil || !strings.Contains(err.Error(), "P43-S H2") {
		t.Fatalf("expected P43-S H2 short alignment rejection, got %v", err)
	}
	badRSI := *shortChecks
	badRSI.RSI1h = 19.5
	dRSI := cleanShort
	if err := validateDecision(&dRSI, 1000, 10, 5, 3, 1, makeShortGates(&badRSI, true)); err == nil || !strings.Contains(err.Error(), "P43-S H4") {
		t.Fatalf("expected P43-S H4 RSI floor rejection, got %v", err)
	}
	badChase := *shortChecks
	badChase.VolRatio = 1.25
	badChase.DistATR = -0.7
	dChase := cleanShort
	if err := validateDecision(&dChase, 1000, 10, 5, 3, 1, makeShortGates(&badChase, true)); err == nil || !strings.Contains(err.Error(), "P43-S H6") {
		t.Fatalf("expected P43-S H6 short chase rejection, got %v", err)
	}

	// 4. G-S3 Bypass + G-S4 Route Lock: When route != nil (routeMode=true), contrarian
	//    route passes DESPITE misaligned EMAs, locks probation 0.75% risk sizing ($46.39
	//    at $309.24 equity & 4.85% stop), and rejects >15% stop width or nil short OI!
	h := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	probRoute := RouteSignal{
		BucketID:             store.BucketIDB3OverhangShort,
		RuleHash:             "b3hash",
		EvalHour:             h,
		TriggerTime:          h,
		Symbol:               "DOGEUSDT",
		Direction:            "short",
		EntryRefPrice:        100.0,
		ATR14_1h:             2.425,
		StopDistance:         4.85, // 4.85% + 0.15% = 5.00% all-in 1R
		StopLoss:             104.85,
		OpenInterestValueUSD: rf64p(6_000_000),
		FundingRate:          0.0001,
		FundingKnown:         true,
		ExitMode:             store.RouteExitModeP47TimeSL,
		TimeExitHours:        12.0,
		MakerEntry:           true,
		RiskPctOverride:      0.75, // LIVE_PROBATION
	}
	routeGates := decisionGateParams{
		minPositionSize:     12.0,
		maxRiskPerTradePct:  1.50,
		p43HardGates:        true,
		symmetricShortGates: true,
		routeMode:           true,
		checksOf:            func(string) *primaryChecks { return &badHTF }, // misaligned EMAs must be bypassed!
		routeCandidateOf: func(sym string) (*RouteSignal, bool) {
			if sym == "DOGEUSDT" {
				return &probRoute, true
			}
			return nil, false
		},
	}
	routedDec := Decision{Symbol: "DOGEUSDT", Action: "open_short", Leverage: 5, PositionSizeUSD: 200}
	if err := validateDecision(&routedDec, 309.24, 10, 5, 5.0, 1.0, routeGates); err != nil {
		t.Fatalf("contrarian routed short should bypass P43 EMA gate and pass G-S4: %v", err)
	}
	// At $309.24 equity, 0.75% probation risk, 4.85% + 0.15% = 5.00% risk denom -> $46.386 notional (§3.3)!
	if math.Abs(routedDec.PositionSizeUSD-46.386) > 0.02 || routedDec.Route == nil || routedDec.TakeProfit != 0 {
		t.Fatalf("expected probation risk trim to ~$46.39 USDT with TP=0, got size=%.3f tp=%.2f route=%+v",
			routedDec.PositionSizeUSD, routedDec.TakeProfit, routedDec.Route)
	}

	// Flip direction -> rejected by G-S4
	flipped := Decision{Symbol: "DOGEUSDT", Action: "open_long", Leverage: 5, PositionSizeUSD: 40}
	if err := validateDecision(&flipped, 309.24, 10, 5, 5.0, 1.0, routeGates); err == nil || !strings.Contains(err.Error(), "direction is locked") {
		t.Fatalf("expected G-S4 direction lock rejection, got %v", err)
	}

	// Nil OI on short -> rejected fail-closed by G-S4
	nilOIRoute := probRoute
	nilOIRoute.OpenInterestValueUSD = nil
	routeGates.routeCandidateOf = func(string) (*RouteSignal, bool) { return &nilOIRoute, true }
	dNilOI := Decision{Symbol: "DOGEUSDT", Action: "open_short", Leverage: 5, PositionSizeUSD: 40}
	if err := validateDecision(&dNilOI, 309.24, 10, 5, 5.0, 1.0, routeGates); err == nil || !strings.Contains(err.Error(), "fail-closed, G-S4") {
		t.Fatalf("expected G-S4 nil-OI short rejection, got %v", err)
	}

	// Stop width > 15% -> rejected symmetrically by G-S4
	wideRoute := probRoute
	wideRoute.StopDistance = 16.0
	wideRoute.StopLoss = 116.0
	routeGates.routeCandidateOf = func(string) (*RouteSignal, bool) { return &wideRoute, true }
	dWide := Decision{Symbol: "DOGEUSDT", Action: "open_short", Leverage: 5, PositionSizeUSD: 40}
	if err := validateDecision(&dWide, 309.24, 10, 5, 5.0, 1.0, routeGates); err == nil || !strings.Contains(err.Error(), "15.0% ceiling") {
		t.Fatalf("expected G-S4 15%% stop-width ceiling rejection, got %v", err)
	}
}

func TestBucketShadowServiceRealSQLiteStoppedTraderAnd1mGrading(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "shadow_service.db")
	jsonlPath := filepath.Join(tmpDir, "shadow_signals.jsonl")

	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	// Note: ZERO traders exist or are running in st ("works while trader stopped").
	md := st.MarketData()
	evalHour := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	evalTime := evalHour.Add(15 * time.Second) // HH:00:15 UTC (§5.4)

	// 1. Default-off service must be 100% inert (zero DB rows, zero JSONL file).
	offSvc := NewBucketShadowService(st, localdata.NewProvider(md), BucketShadowConfig{})
	offRep, err := offSvc.EvaluateHourOnce(evalTime)
	if err != nil || !offRep.Inert || offRep.SignalsSaved != 0 {
		t.Fatalf("default-off shadow service must be inert: rep=%+v err=%v", offRep, err)
	}

	// 2. Seed real SQLite snapshots & closed 5m Binance flow rows:
	//    - CLASHUSDT fires BOTH B1 LONG ( Wait: B1 long needs funding <= 0 while B3 short needs funding in [0, 0.0002)!
	//      Instead, CLASHUSDT can fire B2 LONG at funding=+0.0001 vs... wait: B2 long needs nf4h > 0 while B3 short needs nf4h < 0!
	//      What CAN clash opposite-side simultaneously? B1 LONG (nf4h > 0, funding <= 0) vs B5 SHORT (4h dP >= +2.5 ATR, 4h OI <= -5%, 1h flow < 0 while 4h flow > 0, funding = -0.0001 > -0.0003)!
	//      Let's seed BOTH a standalone B3 SHORT on OVERHANGUSDT AND an opposite-side clash on CLASHUSDT (B1 LONG + B5 SHORT)!)
	oiPrevClash, oiNowClash, oiValClash := 100_000.0, 93_000.0, 9_300_000.0
	oiPrevB3, oiNowB3, oiValB3 := 200_000.0, 208_000.0, 10_400_000.0

	if err := md.SaveSnapshots([]store.MarketSnapshot{
		{
			CapturedAt:   evalHour.Add(-4 * time.Hour),
			Symbol:       "CLASHUSDT",
			LastPrice:    94.0,
			QuoteVolume:  30_000_000,
			OpenInterest: &oiPrevClash,
		},
		{
			CapturedAt:   evalHour.Add(-4 * time.Hour),
			Symbol:       "OVERHANGUSDT",
			LastPrice:    51.0,
			QuoteVolume:  20_000_000,
			OpenInterest: &oiPrevB3,
		},
	}); err != nil {
		t.Fatalf("save t-4h snapshots: %v", err)
	}
	if err := md.SaveSnapshots([]store.MarketSnapshot{
		{
			CapturedAt:      evalHour.Add(-30 * time.Second),
			Symbol:          "CLASHUSDT",
			LastPrice:       100.0,
			MarkPrice:       100.0,
			HighPrice:       104.0,
			LowPrice:        92.0,
			QuoteVolume:     35_000_000,
			FundingRate:     -0.0001, // <= 0 (B1 long) AND > -0.0003 (B5 short)!
			OpenInterest:    &oiNowClash,
			OpenInterestVal: &oiValClash,
		},
		{
			CapturedAt:      evalHour.Add(-30 * time.Second),
			Symbol:          "OVERHANGUSDT",
			LastPrice:       50.0,
			MarkPrice:       50.01,
			HighPrice:       52.0,
			LowPrice:        49.0,
			PriceChangePct:  -2.5,
			QuoteVolume:     20_000_000,
			FundingRate:     0.0001,
			OpenInterest:    &oiNowB3,
			OpenInterestVal: &oiValB3,
		},
	}); err != nil {
		t.Fatalf("save current snapshots: %v", err)
	}

	// Seed 44 closed 5m flow buckets:
	// - For CLASHUSDT: first 32 buckets (hours -4h..-1h) have +10,000 (+320,000),
	//   last 12 buckets (trailing 1h [H-1h, H)) have -5,000 (-60,000) ->
	//   4h net flow = +260,000 > 0 (B1 LONG) AND 1h net flow = -60,000 < 0 (B5 SHORT)!
	var flowRows []store.FlowStatsSnapshot
	for i := 0; i < 44; i++ {
		ts := evalHour.Add(-time.Duration(i+1) * 5 * time.Minute).Unix()
		nfClash := 10_000.0
		if i < 12 {
			nfClash = -5_000.0
		}
		nfB3 := -4_000.0
		r1 := store.FlowStatsSnapshot{Exchange: "binance", Symbol: "CLASHUSDT", Ts: ts, NetFlowQuote: &nfClash}
		r2 := store.FlowStatsSnapshot{Exchange: "binance", Symbol: "OVERHANGUSDT", Ts: ts, NetFlowQuote: &nfB3}
		flowRows = append(flowRows, r1, r2)
	}
	if err := md.SaveFlowStats(flowRows, store.FlowStatsComputedColumns); err != nil {
		t.Fatalf("save computed flow: %v", err)
	}
	gls1, tls1 := 0.90, 1.35 // top - global = +0.45 >= 0.30 (B1 LONG)
	gls2, tls2 := 2.40, 1.90 // global - top = +0.50 >= 0.40 (B3 SHORT)
	if err := md.SaveFlowStats([]store.FlowStatsSnapshot{
		{Exchange: "binance", Symbol: "CLASHUSDT", Ts: evalHour.Add(-5 * time.Minute).Unix(), GlobalLSAccount: &gls1, TopLSPosition: &tls1},
		{Exchange: "binance", Symbol: "OVERHANGUSDT", Ts: evalHour.Add(-5 * time.Minute).Unix(), GlobalLSAccount: &gls2, TopLSPosition: &tls2},
	}, store.FlowStatsCoreOfficialColumns); err != nil {
		t.Fatalf("save official LS: %v", err)
	}

	var kline1hCalls atomic.Int32
	syncReady := false
	svc := NewBucketShadowService(st, localdata.NewProvider(md), BucketShadowConfig{
		Enabled: true,
		EnabledBuckets: map[string]bool{
			store.BucketIDP47H1:           true,
			store.BucketIDB3OverhangShort: true,
			store.BucketIDB5OIFlush:       true,
			store.BucketIDP47H5:           false, // explicitly OFF
		},
		LogFilePath: jsonlPath,
		NowFunc:     func() time.Time { return evalTime },
		CycleSyncFunc: func(_, _, _ time.Time) (bool, string) {
			if !syncReady {
				return false, "warm_pending=4"
			}
			return true, ""
		},
		Fetch1hKlines: func(symbol string, limit int) ([]market.Kline, error) {
			kline1hCalls.Add(1)
			base := 100.0
			tr := 2.0
			if symbol == "OVERHANGUSDT" {
				base = 50.0
				tr = 1.0
			}
			kl := make([]market.Kline, 0, 175)
			for i := 175; i >= 1; i-- {
				ot := evalHour.Add(-time.Duration(i) * time.Hour).UnixMilli()
				kl = append(kl, market.Kline{
					OpenTime: ot, Open: base, High: base + tr/2, Low: base - tr/2, Close: base, Volume: 1000, CloseTime: ot + 3599_999,
				})
			}
			return kl, nil
		},
		Fetch1mKlines: func(symbol string, startMs, endMs int64, limit int) ([]market.Kline, error) {
			var kl []market.Kline
			switch symbol {
			case "OVERHANGUSDT":
				// SHORT @ 50.0, 1R = 2.0, SL = 52.0.
				// Minute 0: Open=49.95, High=50.05 (fills resting SELL GTX @ 50.00!), Low=49.80, Close=49.85.
				// Minutes 1..719: drifts down to 46.0 (+2.00R gross winner!).
				for m := 0; m < 725; m++ {
					ot := evalHour.UnixMilli() + int64(m)*60_000
					if m == 0 {
						kl = append(kl, market.Kline{OpenTime: ot, Open: 49.95, High: 50.05, Low: 49.80, Close: 49.85})
					} else {
						kl = append(kl, market.Kline{OpenTime: ot, Open: 48.0, High: 48.5, Low: 45.8, Close: 46.0})
					}
				}
			case "CLASHUSDT":
				// Intra-5m wick stop-out on LONG @ 100.0 (SL=96.0) at minute 3 (Low=95.8),
				// while minute 0 Open=99.5 < 100.0 (would-cross -5022 for LONG maker, and runaway without reaching 100.0 for SHORT maker!).
				for m := 0; m < 725; m++ {
					ot := evalHour.UnixMilli() + int64(m)*60_000
					if m == 0 {
						kl = append(kl, market.Kline{OpenTime: ot, Open: 99.5, High: 99.8, Low: 99.2, Close: 99.4})
					} else if m == 3 {
						kl = append(kl, market.Kline{OpenTime: ot, Open: 99.0, High: 99.1, Low: 95.2, Close: 98.9})
					} else {
						kl = append(kl, market.Kline{OpenTime: ot, Open: 99.0, High: 99.5, Low: 98.5, Close: 99.0})
					}
				}
			}
			return kl, nil
		},
	})

	// Test post-restart cycle-sync barrier deferral: does NOT burn lastEvaluatedHour!
	defRep, err := svc.EvaluateHourOnce(evalTime)
	if err != nil || !defRep.Deferred || defRep.SignalsSaved != 0 {
		t.Fatalf("expected cycle-sync deferral before ready, got rep=%+v err=%v", defRep, err)
	}

	// Now cycle-sync barrier clears -> full evaluation runs!
	syncReady = true
	rep, err := svc.EvaluateHourOnce(evalTime)
	if err != nil || rep.Deferred || rep.SignalsSaved != 3 {
		t.Fatalf("expected 3 shadow signals saved (B1 CLASH long, B5 CLASH short, B3 OVERHANG short), got rep=%+v err=%v", rep, err)
	}
	if _, ranOffBucket := rep.BucketTelemetry[store.BucketIDP47H5]; ranOffBucket {
		t.Fatalf("disabled bucket p47_h5 must not run in shadow service")
	}
	if gotCalls := kline1hCalls.Load(); gotCalls != 2 {
		t.Fatalf("expected 1h klines fetched once per $10M+ symbol (2 calls), got %d", gotCalls)
	}

	// Verify shadow scored BOTH opposing signals on CLASHUSDT with route_disposition="conflict_opposite" (§3.1)!
	stored, err := st.BucketShadow().ListSignalsByBucket("", 10)
	if err != nil || len(stored) != 3 {
		t.Fatalf("expected 3 stored shadow rows, got %d (err=%v)", len(stored), err)
	}
	clashCount := 0
	for _, r := range stored {
		if r.Symbol == "CLASHUSDT" {
			clashCount++
			if r.RouteDisposition != RouteDispositionConflictOpposite {
				t.Fatalf("expected CLASHUSDT shadow disposition=%q, got %q", RouteDispositionConflictOpposite, r.RouteDisposition)
			}
		} else if r.Symbol == "OVERHANGUSDT" && r.RouteDisposition != RouteDispositionStandaloneShadow {
			t.Fatalf("expected OVERHANGUSDT disposition=%q, got %q", RouteDispositionStandaloneShadow, r.RouteDisposition)
		}
	}
	if clashCount != 2 {
		t.Fatalf("expected both opposing CLASHUSDT signals persisted in shadow, got %d", clashCount)
	}

	// At t + 12h03m (< 12h12m DefaultShadowMaturityBuffer), signals must remain pending!
	earlyGradedN, err := svc.GradePendingOnce(evalHour.Add(12*time.Hour + 3*time.Minute))
	if err != nil || earlyGradedN != 0 {
		t.Fatalf("expected 0 signals graded before t+12h12m maturity buffer, got %d (err=%v)", earlyGradedN, err)
	}

	// Grade at t + 12h12m and verify 1m Taker + Simulated Post-Only Maker results!
	gradedN, err := svc.GradePendingOnce(evalHour.Add(12*time.Hour + 12*time.Minute))
	if err != nil || gradedN != 3 {
		t.Fatalf("expected 3 signals graded on 1m paths at t+12h12m, got %d (err=%v)", gradedN, err)
	}

	b3Rows, _ := st.BucketShadow().ListSignalsByBucket(store.BucketIDB3OverhangShort, 5)
	if len(b3Rows) != 1 || b3Rows[0].Status != store.BucketShadowStatusGraded {
		t.Fatalf("B3 row not graded: %+v", b3Rows)
	}
	b3 := b3Rows[0]
	// Taker anchored to m=0 Open=49.95, Exit=46.0, 1R=2.0 -> Gross = (49.95-46.0)/2.0 = +1.975R,
	// stopPct = 2.0/49.95 -> Taker net = 1.975 - 0.0015/(2.0/49.95) = 1.9375375R;
	// Maker resting limit @ 50.0, Exit=46.0, 1R=2.0 (4.0% stop) -> Gross = +2.00R,
	// 9.5 bps Maker+exit friction -> Maker net = 2.00 - 0.00095/0.04 = 1.97625R!
	wantTakerNetB3 := 1.975 - (0.0015 / (2.0 / 49.95))
	if !b3.MakerSimFilled || b3.MakerSimStatus != store.MakerSimStatusFilled ||
		b3.TakerGrossR == nil || math.Abs(*b3.TakerGrossR-1.975) > 1e-6 ||
		b3.TakerNetR == nil || math.Abs(*b3.TakerNetR-wantTakerNetB3) > 1e-6 ||
		b3.MakerNetR == nil || math.Abs(*b3.MakerNetR-1.97625) > 1e-6 {
		t.Fatalf("B3 1m taker/maker grading mismatch: %+v", b3)
	}

	b1Rows, _ := st.BucketShadow().ListSignalsByBucket(store.BucketIDP47H1, 5)
	b1 := b1Rows[0]
	// CLASHUSDT LONG @ 100, SL=96: minute 3 intra-5m wick hit 95.8 -> Taker stop_loss (-1.00R gross),
	// and minute 0 Open=99.5 < 100.0 -> Maker rejected_would_cross!
	if b1.TakerExitReason != "stop_loss" || b1.TakerGrossR == nil || math.Abs(*b1.TakerGrossR-(-1.0)) > 1e-6 ||
		b1.MakerSimFilled || b1.MakerSimStatus != store.MakerSimStatusWouldCross {
		t.Fatalf("B1 intra-5m stop & post-only would-cross grading mismatch: %+v", b1)
	}

	// Verify JSONL file was also written with telemetry, signals, and graded envelopes.
	jsonlBytes, err := os.ReadFile(jsonlPath)
	if err != nil || !strings.Contains(string(jsonlBytes), `"bucket_shadow_signal"`) || !strings.Contains(string(jsonlBytes), `"bucket_shadow_graded"`) {
		t.Fatalf("expected shadow JSONL file populated, got len=%d err=%v", len(jsonlBytes), err)
	}
}

func TestDeterministicNoVetoRouteSkipsLLMAndDefaultOffPromptEquivalence(t *testing.T) {
	// 1. Default-off StrategyEngine prompt & validation behave identically to baseline.
	defCfg := store.GetDefaultStrategyConfig("en")
	eng := NewStrategyEngine(&defCfg)
	sysPrompt := eng.BuildSystemPrompt(1000, "balanced")
	if strings.Contains(sysPrompt, "Multi-Route") || strings.Contains(sysPrompt, "P47 H1") {
		t.Fatalf("default-off system prompt must not activate route/P47 veto prompt: %s", sysPrompt[:200])
	}

	// 2. Multi-route with veto_mode="none" synthesizes validated Decision with ZERO LLM call (nil mcpClient!).
	mrCfg := store.GetDefaultStrategyConfig("en")
	mrCfg.CoinSource.MultiRouteEnabled = true
	mrCfg.CoinSource.Routes = map[string]store.RouteBucketConfig{
		store.BucketIDP47H1: {Mode: store.RouteModeLiveProbation, VetoMode: store.RouteVetoModeNone, MakerEntry: boolPtr(true), TimeExitHours: 12},
	}
	mrCfg.RiskControl.MaxPositions = 2
	mrCfg.RiskControl.RouteProbationRiskPct = 0.75
	mrCfg.RiskControl.AltcoinMaxLeverage = 5
	mrCfg.RiskControl.AltcoinMaxPositionValueRatio = 1.0

	mrEng := NewStrategyEngine(&mrCfg)
	evalH := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	bars := makeCustomCompleted1hBars(evalH, 70, 100.0, 2.0, 2.0)
	sig := makeTestSignal(store.BucketIDP47H1, "SOLUSDT", "long", evalH)
	ApplyBucketConfigToSignal(&sig, mrCfg.CoinSource.Routes[store.BucketIDP47H1], mrCfg.RiskControl)

	ctx := &Context{
		CurrentTime: evalH.Format(time.RFC3339),
		Account:     AccountInfo{TotalEquity: 309.24, AvailableBalance: 309.24},
		CandidateCoins: []CandidateCoin{
			{Symbol: "SOLUSDT", Sources: []string{store.BucketIDP47H1}, BoardSide: "long", Route: &sig},
		},
		MarketDataMap: map[string]*market.Data{
			"SOLUSDT": {
				Symbol:           "SOLUSDT",
				CurrentPrice:     100.0,
				FundingRate:      -0.0001,
				FundingRateKnown: true,
				TimeframeData: map[string]*market.TimeframeSeriesData{
					"1h": {Timeframe: "1h", Klines: bars, FullKlines: bars, ATR14: 2.0},
				},
			},
		},
	}

	// Pass nil mcpClient: proves GetFullDecisionWithStrategy makes ZERO AI calls when veto_mode == "none"!
	fullDec, err := GetFullDecisionWithStrategy(ctx, nil, mrEng, "balanced")
	if err != nil {
		t.Fatalf("GetFullDecisionWithStrategy with veto_mode=none failed: %v", err)
	}
	if len(fullDec.Decisions) != 1 || fullDec.Decisions[0].Action != "open_long" || fullDec.Decisions[0].Route == nil {
		t.Fatalf("expected 1 deterministic open_long decision with Route attached, got %+v", fullDec)
	}
	if fullDec.TotalTokens != 0 {
		t.Fatalf("expected 0 LLM tokens used when veto_mode=none, got %d", fullDec.TotalTokens)
	}
}

// Regression (2026-12-13): equal target-eligible counts between the full
// pass and the DeferATR pass must still take the DeferATR ready counts;
// the old conditional merge kept the ATR-starved full-pass numbers and
// fired false BUCKET-COVERAGE-DECAY alerts (target ready ~4% vs global 100%).
func TestMergeDBCoverageTelemetryEqualEligibleTakesDBReady(t *testing.T) {
	full := BucketCoverageTelemetry{
		EligibleN: 92, DataReadyN: 10, GlobalDataReadyPct: 10.87,
		TargetCohortEligibleN: 39, TargetCohortReadyN: 5, TargetCohortDataReadyPct: 12.82,
		TriggeredN: 2, ConservationOK: true,
	}
	db := BucketCoverageTelemetry{
		EligibleN: 92, DataReadyN: 92, GlobalDataReadyPct: 100,
		TargetCohortEligibleN: 39, TargetCohortReadyN: 39, TargetCohortDataReadyPct: 100,
	}
	got := mergeDBCoverageTelemetry(full, db)
	if got.TargetCohortReadyN != 39 || got.TargetCohortDataReadyPct != 100 {
		t.Fatalf("target cohort must come from DB pass: %+v", got)
	}
	if got.DataReadyN != 92 || got.GlobalDataReadyPct != 100 {
		t.Fatalf("global coverage must come from DB pass: %+v", got)
	}
	if got.TriggeredN != 2 || !got.ConservationOK {
		t.Fatalf("full-pass triggered/conservation must be preserved: %+v", got)
	}
	if got.CoverageCompromised {
		t.Fatalf("full coverage must not be compromised: %+v", got)
	}
}

func TestGS2AndH8FundingGates_FailClosedWhenSnapshotMarkPriceZero(t *testing.T) {
	evalH := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	// 1. BuildRouteSymbolInputs derives FundingKnown from MarkPrice > 0 on both
	//    current and historical snapshots (MarkPrice == 0 means /fapi/v1/premiumIndex missed).
	uData := &localdata.RouteUniverseData{
		Snapshots: []store.MarketSnapshot{
			{
				CapturedAt:  evalH.Add(-time.Minute),
				Symbol:      "BROKENFUNDUSDT",
				LastPrice:   100.0,
				MarkPrice:   0.0, // premiumIndex missed -> FundingRate defaulted to 0.0!
				QuoteVolume: 30_000_000,
				FundingRate: 0.0,
			},
			{
				CapturedAt:  evalH.Add(-time.Minute),
				Symbol:      "VALIDFUNDUSDT",
				LastPrice:   100.0,
				MarkPrice:   100.02, // premiumIndex succeeded
				QuoteVolume: 30_000_000,
				FundingRate: 0.0,
			},
		},
		HistoryBySymbol: map[string][]store.MarketSnapshot{
			"BROKENFUNDUSDT": {
				{CapturedAt: evalH.Add(-4 * time.Hour), Symbol: "BROKENFUNDUSDT", LastPrice: 95.0, MarkPrice: 0.0, FundingRate: 0.0},
			},
			"VALIDFUNDUSDT": {
				{CapturedAt: evalH.Add(-4 * time.Hour), Symbol: "VALIDFUNDUSDT", LastPrice: 95.0, MarkPrice: 95.01, FundingRate: 0.0},
			},
		},
	}
	symInputs := BuildRouteSymbolInputs(uData)
	if len(symInputs) != 2 {
		t.Fatalf("expected 2 RouteSymbolInputs, got %d", len(symInputs))
	}
	if symInputs[0].FundingKnown || symInputs[0].HistorySnapshots[0].FundingKnown {
		t.Fatalf("MarkPrice==0 snapshot must set FundingKnown=false, got cur=%v hist=%v",
			symInputs[0].FundingKnown, symInputs[0].HistorySnapshots[0].FundingKnown)
	}
	if !symInputs[1].FundingKnown || !symInputs[1].HistorySnapshots[0].FundingKnown {
		t.Fatalf("MarkPrice>0 snapshot must set FundingKnown=true, got cur=%v hist=%v",
			symInputs[1].FundingKnown, symInputs[1].HistorySnapshots[0].FundingKnown)
	}

	// 2. selectP47H1Candidates derives FundingKnown: s.MarkPrice > 0, suppressing
	//    MarkPrice==0 snapshots (instead of treating 0-defaulted funding as <= 0 LONG funding).
	tmpDir := t.TempDir()
	st, err := store.New(filepath.Join(tmpDir, "p47_mark0.db"))
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()
	md := st.MarketData()

	if err := md.SaveSnapshots([]store.MarketSnapshot{
		{
			CapturedAt:  evalH.Add(-time.Minute),
			Symbol:      "BROKENFUNDUSDT",
			LastPrice:   100.0,
			MarkPrice:   0.0, // broken premiumIndex
			QuoteVolume: 35_000_000,
			FundingRate: 0.0,
		},
		{
			CapturedAt:  evalH.Add(-time.Minute),
			Symbol:      "VALIDFUNDUSDT",
			LastPrice:   100.0,
			MarkPrice:   100.05, // valid premiumIndex
			QuoteVolume: 35_000_000,
			FundingRate: 0.0,
		},
	}); err != nil {
		t.Fatalf("save snapshots: %v", err)
	}
	var flowRows []store.FlowStatsSnapshot
	for i := 0; i < 48; i++ {
		ts := evalH.Add(-time.Duration(i+1) * 5 * time.Minute).Unix()
		nf := 10_000.0
		flowRows = append(flowRows,
			store.FlowStatsSnapshot{Exchange: "binance", Symbol: "BROKENFUNDUSDT", Ts: ts, NetFlowQuote: &nf},
			store.FlowStatsSnapshot{Exchange: "binance", Symbol: "VALIDFUNDUSDT", Ts: ts, NetFlowQuote: &nf},
		)
	}
	if err := md.SaveFlowStats(flowRows, store.FlowStatsComputedColumns); err != nil {
		t.Fatalf("save flow: %v", err)
	}
	gls, tls := 0.90, 1.35 // +0.45 >= 0.30 LONG H1 divergence
	if err := md.SaveFlowStats([]store.FlowStatsSnapshot{
		{Exchange: "binance", Symbol: "BROKENFUNDUSDT", Ts: evalH.Add(-5 * time.Minute).Unix(), GlobalLSAccount: &gls, TopLSPosition: &tls},
		{Exchange: "binance", Symbol: "VALIDFUNDUSDT", Ts: evalH.Add(-5 * time.Minute).Unix(), GlobalLSAccount: &gls, TopLSPosition: &tls},
	}, store.FlowStatsCoreOfficialColumns); err != nil {
		t.Fatalf("save LS: %v", err)
	}

	p47Cfg := store.GetDefaultStrategyConfig("en")
	p47Cfg.CoinSource.P47H1Enabled = true
	p47Eng := NewStrategyEngine(&p47Cfg)
	p47Eng.board = localdata.NewProvider(md)
	p47Eng.ensureP47State().nowFunc = func() time.Time { return evalH.Add(10 * time.Second) }

	h1Cands, err := p47Eng.selectP47H1Candidates()
	if err != nil {
		t.Fatalf("selectP47H1Candidates: %v", err)
	}
	if len(h1Cands) != 1 || h1Cands[0].Symbol != "VALIDFUNDUSDT" {
		t.Fatalf("expected only VALIDFUNDUSDT (MarkPrice>0) admitted and BROKENFUNDUSDT (MarkPrice==0) rejected, got %+v", h1Cands)
	}

	// 3. validateSymmetricFundingGate (G-S2) fails closed when live checks.FundingKnown == false
	//    AND route.FundingKnown == false (even if route.FundingRate == 0.0!).
	unmeasuredRoute := makeTestSignal(store.BucketIDP47H1, "BROKENFUNDUSDT", "long", evalH)
	unmeasuredRoute.FundingRate = 0.0
	unmeasuredRoute.FundingKnown = false

	gs2Gates := decisionGateParams{
		minPositionSize:     12.0,
		maxRiskPerTradePct:  1.50,
		symmetricShortGates: true,
		routeMode:           true,
		checksOf: func(string) *primaryChecks {
			return &primaryChecks{OK: true, FundingKnown: false, FundingRate: 0.0}
		},
		routeCandidateOf: func(sym string) (*RouteSignal, bool) {
			if sym == "BROKENFUNDUSDT" {
				return &unmeasuredRoute, true
			}
			return nil, false
		},
	}
	gs2Dec := Decision{Symbol: "BROKENFUNDUSDT", Action: "open_long", Leverage: 5, PositionSizeUSD: 100}
	err = validateDecision(&gs2Dec, 1000.0, 10, 5, 5.0, 1.0, gs2Gates)
	if err == nil || !strings.Contains(err.Error(), "G-S2") || !strings.Contains(err.Error(), "fail-closed") {
		t.Fatalf("expected G-S2 fail-closed rejection when both live checks and route lack FundingKnown, got %v", err)
	}

	// When route.FundingKnown == true, G-S2 honestly uses route.FundingRate as fallback.
	measuredRoute := unmeasuredRoute
	measuredRoute.FundingKnown = true
	measuredRoute.FundingRate = -0.0001
	gs2Gates.routeCandidateOf = func(string) (*RouteSignal, bool) { return &measuredRoute, true }
	gs2Pass := Decision{Symbol: "BROKENFUNDUSDT", Action: "open_long", Leverage: 5, PositionSizeUSD: 100}
	if err := validateDecision(&gs2Pass, 1000.0, 10, 5, 5.0, 1.0, gs2Gates); err != nil {
		t.Fatalf("expected G-S2 to accept measured route.FundingKnown=true fallback, got %v", err)
	}

	// 4. validateP43LongGates (P43 H8) fails closed when checks.FundingKnown == false
	//    even when symmetricShortGates == false (matching validateP43ShortGates).
	unknownLongChecks := p43Checks()
	unknownLongChecks.FundingKnown = false
	unknownLongChecks.FundingRate = 0.0
	p43WantReject(t, "P43 H8 unknown funding", p43Gates(unknownLongChecks), "H8")
}

// TestGS2FundingGateNormalizes1hAnd4hIntervalsTo8hEquivalentCarry (P2-T3 /
// MF-37 part 3) verifies validateSymmetricFundingGate normalizes a
// per-settlement funding rate on sub-8h (1h/4h) Binance contracts to its
// 8h-equivalent carry, equiv8hRate = rate * 8/intervalHours, before applying
// the unchanged ±0.0005 G-S2 limits; 8h contracts behave exactly as before;
// the interval resolves from primaryChecks first, then the localdata
// fundingInfo cache, then the 8h default.
func TestGS2FundingGateNormalizes1hAnd4hIntervalsTo8hEquivalentCarry(t *testing.T) {
	restore := localdata.SetFundingIntervalsForTest(map[string]int{"CACHED1HUSDT": 1, "CACHED4HUSDT": 4})
	defer restore()

	gatesFor := func(rate float64, intervalHours int) decisionGateParams {
		return decisionGateParams{
			symmetricShortGates: true,
			routeMode:           true,
			checksOf: func(string) *primaryChecks {
				return &primaryChecks{OK: true, FundingKnown: true, FundingRate: rate, FundingIntervalHours: intervalHours}
			},
		}
	}

	cases := []struct {
		name          string
		symbol        string
		action        string
		rate          float64
		intervalHours int // on primaryChecks; 0 = resolve via localdata cache/default
		wantReject    bool
	}{
		// 1h: +0.01%/1h = +0.08%/8h carry -> long rejected (raw rate would pass).
		{"1h long rejected", "ONEHUSDT", "open_long", 0.0001, 1, true},
		{"1h long passes below limit", "ONEHUSDT", "open_long", 0.00005, 1, false},
		// 1h: -0.01%/1h = -0.08%/8h -> short rejected (raw rate would pass).
		{"1h short rejected", "ONEHUSDT", "open_short", -0.0001, 1, true},
		{"1h short passes below limit", "ONEHUSDT", "open_short", -0.00005, 1, false},
		// 4h: +0.03%/4h = +0.06%/8h -> long rejected; +0.02%/4h = +0.04%/8h passes.
		{"4h long rejected", "FOURHUSDT", "open_long", 0.0003, 4, true},
		{"4h long passes below limit", "FOURHUSDT", "open_long", 0.0002, 4, false},
		{"4h short rejected", "FOURHUSDT", "open_short", -0.0003, 4, true},
		{"4h short passes below limit", "FOURHUSDT", "open_short", -0.0002, 4, false},
		// 8h: unchanged legacy behavior.
		{"8h long passes at +0.04%", "EIGHTHUSDT", "open_long", 0.0004, 8, false},
		{"8h long rejected at +0.05%", "EIGHTHUSDT", "open_long", 0.0005, 8, true},
		{"8h short passes at -0.04%", "EIGHTHUSDT", "open_short", -0.0004, 8, false},
		{"8h short rejected at -0.05%", "EIGHTHUSDT", "open_short", -0.0005, 8, true},
		// Interval unresolved on checks: localdata fundingInfo cache, then 8h default.
		{"cached 1h long rejected", "CACHED1HUSDT", "open_long", 0.0001, 0, true},
		{"cached 4h short rejected", "CACHED4HUSDT", "open_short", -0.0003, 0, true},
		{"absent symbol defaults to 8h", "UNLISTEDUSDT", "open_long", 0.0001, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Decision{Symbol: tc.symbol, Action: tc.action, Leverage: 5, PositionSizeUSD: 100}
			err := validateSymmetricFundingGate(&d, nil, gatesFor(tc.rate, tc.intervalHours))
			if tc.wantReject {
				if err == nil || !strings.Contains(err.Error(), "G-S2") || !strings.Contains(err.Error(), "8h-equiv") {
					t.Fatalf("expected G-S2 8h-equivalent rejection, got %v", err)
				}
			} else if err != nil {
				t.Fatalf("expected G-S2 to pass, got %v", err)
			}
		})
	}

	// Route-snapshot funding fallback is normalized by the same interval.
	route := makeTestSignal(store.BucketIDP47H1, "ONEHUSDT", "long", time.Now().UTC().Truncate(time.Hour))
	route.FundingKnown = true
	route.FundingRate = 0.0001
	gates := decisionGateParams{
		symmetricShortGates: true,
		routeMode:           true,
		checksOf: func(string) *primaryChecks {
			return &primaryChecks{OK: true, FundingKnown: false, FundingIntervalHours: 1}
		},
	}
	d := Decision{Symbol: "ONEHUSDT", Action: "open_long", Leverage: 5, PositionSizeUSD: 100}
	if err := validateSymmetricFundingGate(&d, &route, gates); err == nil || !strings.Contains(err.Error(), "8h-equiv") {
		t.Fatalf("expected route-fallback funding normalized to 8h-equivalent and rejected, got %v", err)
	}

	// Audited exemption still bypasses the gate (route.go/router.go untouched).
	route.ExemptExtremeFunding = true
	if err := validateSymmetricFundingGate(&d, &route, gates); err != nil {
		t.Fatalf("expected ExemptExtremeFunding route to bypass G-S2, got %v", err)
	}
}
