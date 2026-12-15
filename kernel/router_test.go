package kernel

import (
	"context"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"path/filepath"
	"testing"
	"time"
)

func TestMultiRouteAndP47H1_CycleSyncBarrierDefersWhenTelemetryArmedAndPassesOffline(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cycle_sync_barrier.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	md := st.MarketData()
	evalHour := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	snapAt := evalHour.Add(-2 * time.Minute)
	oiBase := 150_000.0
	oiVal := 15_000_000.0

	if err := md.SaveSnapshots([]store.MarketSnapshot{
		{
			CapturedAt:      snapAt,
			Symbol:          "SOLUSDT",
			LastPrice:       100.0,
			MarkPrice:       100.0,
			HighPrice:       105.0,
			LowPrice:        95.0,
			QuoteVolume:     40_000_000,
			FundingRate:     -0.0001,
			OpenInterest:    &oiBase,
			OpenInterestVal: &oiVal,
		},
	}); err != nil {
		t.Fatalf("save snapshots: %v", err)
	}

	var flowRows []store.FlowStatsSnapshot
	for step := 0; step < 48; step++ {
		ts := evalHour.Add(-4 * time.Hour).Add(time.Duration(step) * 5 * time.Minute).Unix()
		nf := 10_000.0
		flowRows = append(flowRows, store.FlowStatsSnapshot{
			Exchange: "binance", Symbol: "SOLUSDT", Ts: ts, NetFlowQuote: &nf,
		})
	}
	if err := md.SaveFlowStats(flowRows, store.FlowStatsComputedColumns); err != nil {
		t.Fatalf("save flow stats: %v", err)
	}
	gls, tls := 0.90, 1.35
	if err := md.SaveFlowStats([]store.FlowStatsSnapshot{
		{Exchange: "binance", Symbol: "SOLUSDT", Ts: evalHour.Add(-5 * time.Minute).Unix(), GlobalLSAccount: &gls, TopLSPosition: &tls},
	}, store.FlowStatsCoreOfficialColumns); err != nil {
		t.Fatalf("save official LS: %v", err)
	}

	prov := localdata.NewProvider(md)

	// 1. Offline mode (no localdata.Service running, no test telemetry override):
	//    IsGlobalTelemetryArmed() == false, so candidate selection succeeds at 12:00:10
	//    without deadlocking on localdata.TotalCycles == 0.
	if localdata.IsGlobalTelemetryArmed() {
		t.Fatalf("expected IsGlobalTelemetryArmed() == false in offline test environment")
	}

	// 2. Armed post-restart cold start (TotalCycles == 0): BOTH MultiRoute and P47H1
	//    defer at 12:00:10 without burning lastEvaluatedHour, then evaluate cleanly at
	//    12:01:20 once cycle 1 completes with top-of-hour flow flush!
	now := evalHour.Add(10 * time.Second)

	mrCfg := store.GetDefaultStrategyConfig("en")
	mrCfg.CoinSource.MultiRouteEnabled = true
	mrCfg.CoinSource.Routes = map[string]store.RouteBucketConfig{
		store.BucketIDP47H1: {Mode: store.RouteModeLiveProbation},
	}
	mrEng := NewStrategyEngine(&mrCfg)
	mrEng.SetBoardProvider(prov)
	mrEng.ConfigureMultiRouteRuntime(func() time.Time { return now }, true, nil, "trader-mr")

	p47Cfg := store.GetDefaultStrategyConfig("en")
	p47Cfg.CoinSource.P47H1Enabled = true
	p47Eng := NewStrategyEngine(&p47Cfg)
	p47Eng.SetBoardProvider(prov)
	p47Eng.ConfigureP47H1Runtime(func() time.Time { return now }, true, nil, "trader-p47")

	restoreZero := localdata.SetGlobalLastTelemetryForTest(localdata.FlowTelemetrySummary{
		TotalCycles: 0,
	})
	if !localdata.IsGlobalTelemetryArmed() {
		restoreZero()
		t.Fatalf("expected IsGlobalTelemetryArmed() == true when SetGlobalLastTelemetryForTest is active")
	}

	mrDeferred, err := mrEng.selectMultiRouteCandidates()
	if err != nil || len(mrDeferred) != 0 {
		restoreZero()
		t.Fatalf("expected MultiRoute deferral at 12:00:10 when TotalCycles==0, got %+v err=%v", mrDeferred, err)
	}
	p47Deferred, err := p47Eng.selectP47H1Candidates()
	if err != nil || len(p47Deferred) != 0 {
		restoreZero()
		t.Fatalf("expected P47H1 deferral at 12:00:10 when TotalCycles==0, got %+v err=%v", p47Deferred, err)
	}
	restoreZero()

	// Once localdata completes cycle 1 with WarmPending==0 and top-of-hour flow flush at 12:01:05,
	// both engines evaluate hour 12:00 at 12:01:20 (proving lastEvaluatedHour was not burned!).
	restoreReady := localdata.SetGlobalLastTelemetryForTest(localdata.FlowTelemetrySummary{
		TotalCycles: 1,
		Latest: localdata.FlowCycleTelemetry{
			Timestamp:   evalHour.Add(1*time.Minute + 5*time.Second),
			BinanceRows: 180,
			WarmPending: 0,
		},
	})
	now = evalHour.Add(1*time.Minute + 20*time.Second)

	mrReady, err := mrEng.selectMultiRouteCandidates()
	if err != nil || len(mrReady) != 1 || mrReady[0].Symbol != "SOLUSDT" {
		restoreReady()
		t.Fatalf("expected MultiRoute to emit SOLUSDT at 12:01:20 after cycle-sync release, got %+v err=%v", mrReady, err)
	}
	p47Ready, err := p47Eng.selectP47H1Candidates()
	if err != nil || len(p47Ready) != 1 || p47Ready[0].Symbol != "SOLUSDT" {
		restoreReady()
		t.Fatalf("expected P47H1 to emit SOLUSDT at 12:01:20 after cycle-sync release, got %+v err=%v", p47Ready, err)
	}
	restoreReady()

	if localdata.IsGlobalTelemetryArmed() {
		t.Fatalf("expected IsGlobalTelemetryArmed() == false after restoring test telemetry")
	}

	// 3. Production main.go sequence: localdata.Init(md) followed synchronously by
	//    localdata.NewService(md, cfg) arms global telemetry IMMEDIATELY before
	//    Service.Run(ctx) is even scheduled, and disarms cleanly when Run exits.
	defer localdata.Init(nil)
	localdata.Init(md)
	svc := localdata.NewService(md, localdata.DefaultServiceConfig)
	if !localdata.IsGlobalTelemetryArmed() {
		t.Fatalf("expected production Init + NewService sequence to arm cycle-sync barrier immediately")
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	svc.Run(cancelledCtx)
	if localdata.IsGlobalTelemetryArmed() {
		t.Fatalf("expected cycle-sync barrier to disarm cleanly once Service.Run exits")
	}
}

func TestMultiRoute_8hFundingTickUpdateTimeDoesNotBlockHourlyOpensAndBleedGuardStaysActive(t *testing.T) {
	evalHour := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC) // 08:00 UTC funding settlement boundary
	cfgs := map[string]store.RouteBucketConfig{
		store.BucketIDP47H1:     {Mode: store.RouteModeLiveFull},
		store.BucketIDB5OIFlush: {Mode: store.RouteModeLiveProbation},
	}

	// 1. Old lifecycle-less position whose OpenedAt is zero (because syncMultiRouteBookContext
	//    never stamps Binance's 08:00 UTC funding-tick UpdateTime into OpenedAt!) MUST NOT
	//    count toward MaxSameSideOpensPerHour=1 (default under MultiRouteEnabled when 0).
	outFundingTickSafe := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled:       true,
		TraderID:                "trader-bx",
		EvalHour:                evalHour,
		MaxPositions:            4,
		MaxSameSideOpensPerHour: 0, // 0 -> defaults to 1 under MultiRouteEnabled
		ProbationRiskPct:        0.75,
		FullRiskPct:             1.50,
		BucketConfigs:           cfgs,
		RawSignals: []RouteSignal{
			makeTestSignal(store.BucketIDP47H1, "SOLUSDT", "long", evalHour),
			makeTestSignal(store.BucketIDB5OIFlush, "AVAXUSDT", "long", evalHour),
		},
		OpenPositions: []RouteOpenPosition{
			{
				Symbol:         "BTCUSDT",
				Direction:      "long",
				OpenedAt:       time.Time{}, // zero (no p.UpdateTime funding-tick pollution)
				UnrealizedR:    0.20,
				HasUnrealizedR: true,
			},
		},
	})
	if len(outFundingTickSafe.Selected) != 1 || outFundingTickSafe.Selected[0].Symbol != "SOLUSDT" {
		t.Fatalf("expected 1 long open (SOLUSDT) admitted under default MaxSameSideOpensPerHour=1 despite incumbent position, got %+v (decisions=%+v)",
			outFundingTickSafe.Selected, outFundingTickSafe.Decisions)
	}
	if outFundingTickSafe.Counts[RouteDispositionCappedSameSideHour] != 1 {
		t.Fatalf("expected 2nd same-side candidate (AVAXUSDT) capped by default MaxSameSideOpensPerHour=1, got counts=%v", outFundingTickSafe.Counts)
	}

	// 2. Same-hour open position that is ALREADY bleeding (-0.55R <= -0.50R) MUST still
	//    trip bleedingByDir (independent `if`, never masked by same-hour `else if`), even
	//    when MaxSameSideOpensPerHour is explicitly disabled (-1)!
	outSameHourBleeding := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled:       true,
		TraderID:                "trader-bx",
		EvalHour:                evalHour,
		MaxPositions:            4,
		MaxSameSideOpensPerHour: -1, // explicitly disable hourly open cap to isolate bleed guard
		ProbationRiskPct:        0.75,
		FullRiskPct:             1.50,
		BucketConfigs:           cfgs,
		RawSignals: []RouteSignal{
			makeTestSignal(store.BucketIDP47H1, "SOLUSDT", "long", evalHour),
		},
		OpenPositions: []RouteOpenPosition{
			{
				Symbol:         "ETHUSDT",
				Direction:      "long",
				OpenedAt:       evalHour.Add(2 * time.Minute), // opened in same evalHour!
				UnrealizedR:    -0.55,
				HasUnrealizedR: true,
			},
		},
	})
	if len(outSameHourBleeding.Selected) != 0 || outSameHourBleeding.Counts[RouteDispositionBlockedSameSideBleeding] != 1 {
		t.Fatalf("expected same-hour -0.55R position to trigger bleed guard (not masked by else-if), got selected=%+v counts=%v",
			outSameHourBleeding.Selected, outSameHourBleeding.Counts)
	}

	// 3. Verify finalizeMultiRouteCandidates:
	//    - ctx.Positions fallback derives UnrealizedR from StopLoss / 1h ATR so bleed guard holds;
	//    - post-ATR IsBreadthStorm recomputation clears inflated Pass-1 IsBreadthStorm;
	//    - selecting a candidate does NOT prematurely burn 12h cooldowns or opensThisHour!
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.MultiRouteEnabled = true
	cfg.CoinSource.Routes = map[string]store.RouteBucketConfig{
		store.BucketIDB5OIFlush: {Mode: store.RouteModeLiveFull, VetoMode: store.RouteVetoModeNone, MakerEntry: boolPtr(false)},
	}
	cfg.RiskControl.MaxPositions = 4
	cfg.RiskControl.MaxSameSideOpensPerHour = -1 // allow >1 unless breadth-storm capped

	eng := NewStrategyEngine(&cfg)
	eng.ConfigureMultiRouteRuntime(func() time.Time { return evalHour }, false, nil, "trader-bx")

	bars := makeCustomCompleted1hBars(evalHour, 70, 100.0, 2.0, 2.0)
	mkPreATRStormB5 := func(sym string, pNow, p4h float64) CandidateCoin {
		sig := makeTestSignal(store.BucketIDB5OIFlush, sym, "long", evalHour)
		sig.EntryRefPrice = pNow
		sig.IsBreadthStorm = true // inflated Pass-1 pre-ATR breadth storm flag
		sig.Pass1DataReadyN = 100 // 2 post-ATR survivors / 100 = 2.0% < 8.0% storm threshold!
		sig.VetoMode = store.RouteVetoModeNone
		sig.GovernanceMode = store.RouteModeLiveFull
		sig.Features = []RouteFeatureKV{{Key: "price_4h_ago", Value: p4h}}
		return CandidateCoin{
			Symbol:    sym,
			Sources:   []string{store.BucketIDB5OIFlush},
			BoardSide: "long",
			Route:     &sig,
		}
	}

	ctx := &Context{
		CurrentTime: evalHour.Format(time.RFC3339),
		Account:     AccountInfo{TotalEquity: 1000.0, AvailableBalance: 900.0},
		CandidateCoins: []CandidateCoin{
			// 2 real >=2.5 ATR movers + 1 non-mover (<2.5 ATR, dropped post-ATR)
			mkPreATRStormB5("SOLUSDT", 100.0, 110.0),
			mkPreATRStormB5("AVAXUSDT", 100.0, 110.0),
			mkPreATRStormB5("NOISEUSDT", 100.0, 101.0),
		},
		MarketDataMap: map[string]*market.Data{
			"SOLUSDT":   {Symbol: "SOLUSDT", CurrentPrice: 100.0, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: bars, FullKlines: bars}}},
			"AVAXUSDT":  {Symbol: "AVAXUSDT", CurrentPrice: 100.0, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: bars, FullKlines: bars}}},
			"NOISEUSDT": {Symbol: "NOISEUSDT", CurrentPrice: 100.0, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: bars, FullKlines: bars}}},
		},
	}

	finalizeMultiRouteCandidates(ctx, eng)
	if len(ctx.CandidateCoins) != 2 {
		t.Fatalf("expected BOTH real movers admitted once post-ATR IsBreadthStorm recomputes 2/100=2%% (<8%%), got %d (%+v, drops=%v)",
			len(ctx.CandidateCoins), ctx.CandidateCoins, ctx.CandidateDrops)
	}
	if len(eng.MultiRouteCooldownSnapshot()) != 0 || len(eng.MultiRouteHourlyOpensSnapshot()) != 0 {
		t.Fatalf("finalizeMultiRouteCandidates must NOT commit 12h cooldowns or opensThisHour before exchange acceptance: cd=%v opens=%v",
			eng.MultiRouteCooldownSnapshot(), eng.MultiRouteHourlyOpensSnapshot())
	}
}

func TestMultiRoute_B1AndB2ShadowVsLiveGateParity(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "b1_b2_parity.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	md := st.MarketData()
	evalHour := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	evalTime := evalHour.Add(20 * time.Second)
	snapAt := evalHour.Add(-1 * time.Minute)
	hist6hAt := evalHour.Add(-6 * time.Hour)

	oiOKBase, oiOKVal := 80_000.0, 8_000_000.0     // >= $5M short OI floor
	oiLowBase, oiLowVal := 35_000.0, 3_500_000.0   // < $5M short OI floor
	oi6hOKBase := 75_000.0                         // +6.67% 6h OI build >= +3.0%
	oi6hLowBase := 33_000.0                        // +6.06% 6h OI build >= +3.0%

	// Seed 4 B1 short setups + 1 B1 low-OI long setup, and 3 B2 coil short setups:
	//   - B1OKSHORTUSDT:   stop_pct = 8% <= 15%, OI = $8.0M >= $5M -> PASS
	//   - B1WIDESHORTUSDT: stop_pct = 20% > 15%, OI = $8.0M >= $5M -> DROP (stop width)
	//   - B1LOWOISHORTUSDT: stop_pct = 8% <= 15%, OI = $3.5M < $5M -> DROP (short OI < $5M)
	//   - B1NILOISHORTUSDT: stop_pct = 8% <= 15%, OI = nil         -> DROP (short OI nil)
	//   - B1LOWOILONGUSDT:  stop_pct = 8% <= 15%, OI = $3.5M LONG  -> PASS (longs only require $10M QV)
	//   - B2OKSHORTUSDT:   coil + +6.67% 6h OI, stop_pct = 4%, OI = $8.0M -> PASS
	//   - B2LOWOISHORTUSDT: coil + +6.06% 6h OI, stop_pct = 4%, OI = $3.5M -> DROP (short OI < $5M)
	//   - B2WIDESHORTUSDT: coil (ATR14=10, ATR56=14 -> ratio 0.714<=0.80, stop_pct=20%>15%), OI=$8.0M -> DROP (stop width)
	if err := md.SaveSnapshots([]store.MarketSnapshot{
		// Historical t-6h snapshots for B2 6h contract-OI growth
		{CapturedAt: hist6hAt, Symbol: "B2OKSHORTUSDT", LastPrice: 100, MarkPrice: 100, HighPrice: 102, LowPrice: 98, QuoteVolume: 30_000_000, OpenInterest: &oi6hOKBase, OpenInterestVal: &oiOKVal},
		{CapturedAt: hist6hAt, Symbol: "B2LOWOISHORTUSDT", LastPrice: 100, MarkPrice: 100, HighPrice: 102, LowPrice: 98, QuoteVolume: 30_000_000, OpenInterest: &oi6hLowBase, OpenInterestVal: &oiLowVal},
		{CapturedAt: hist6hAt, Symbol: "B2WIDESHORTUSDT", LastPrice: 100, MarkPrice: 100, HighPrice: 115, LowPrice: 85, QuoteVolume: 30_000_000, OpenInterest: &oi6hOKBase, OpenInterestVal: &oiOKVal},

		// Current pre-hour snapshots (B1 shorts require FundingRate >= P47H1ShortFundingMin = 0.0005)
		{CapturedAt: snapAt, Symbol: "B1OKSHORTUSDT", LastPrice: 100, MarkPrice: 100, HighPrice: 104, LowPrice: 96, QuoteVolume: 30_000_000, FundingRate: 0.0006, OpenInterest: &oiOKBase, OpenInterestVal: &oiOKVal},
		{CapturedAt: snapAt, Symbol: "B1WIDESHORTUSDT", LastPrice: 100, MarkPrice: 100, HighPrice: 112, LowPrice: 88, QuoteVolume: 30_000_000, FundingRate: 0.0006, OpenInterest: &oiOKBase, OpenInterestVal: &oiOKVal},
		{CapturedAt: snapAt, Symbol: "B1LOWOISHORTUSDT", LastPrice: 100, MarkPrice: 100, HighPrice: 104, LowPrice: 96, QuoteVolume: 30_000_000, FundingRate: 0.0006, OpenInterest: &oiLowBase, OpenInterestVal: &oiLowVal},
		{CapturedAt: snapAt, Symbol: "B1NILOISHORTUSDT", LastPrice: 100, MarkPrice: 100, HighPrice: 104, LowPrice: 96, QuoteVolume: 30_000_000, FundingRate: 0.0006},
		{CapturedAt: snapAt, Symbol: "B1LOWOILONGUSDT", LastPrice: 100, MarkPrice: 100, HighPrice: 104, LowPrice: 96, QuoteVolume: 30_000_000, FundingRate: -0.0001, OpenInterest: &oiLowBase, OpenInterestVal: &oiLowVal},

		{CapturedAt: snapAt, Symbol: "B2OKSHORTUSDT", LastPrice: 100, MarkPrice: 100, HighPrice: 102, LowPrice: 98, QuoteVolume: 30_000_000, FundingRate: 0.0001, OpenInterest: &oiOKBase, OpenInterestVal: &oiOKVal},
		{CapturedAt: snapAt, Symbol: "B2LOWOISHORTUSDT", LastPrice: 100, MarkPrice: 100, HighPrice: 102, LowPrice: 98, QuoteVolume: 30_000_000, FundingRate: 0.0001, OpenInterest: &oiLowBase, OpenInterestVal: &oiLowVal},
		{CapturedAt: snapAt, Symbol: "B2WIDESHORTUSDT", LastPrice: 100, MarkPrice: 100, HighPrice: 115, LowPrice: 85, QuoteVolume: 30_000_000, FundingRate: 0.0001, OpenInterest: &oiOKBase, OpenInterestVal: &oiOKVal},
	}); err != nil {
		t.Fatalf("save snapshots: %v", err)
	}

	shortSyms := []string{"B1OKSHORTUSDT", "B1WIDESHORTUSDT", "B1LOWOISHORTUSDT", "B1NILOISHORTUSDT", "B2OKSHORTUSDT", "B2LOWOISHORTUSDT", "B2WIDESHORTUSDT"}
	var flowRows []store.FlowStatsSnapshot
	for step := 0; step < 48; step++ {
		ts := evalHour.Add(-4 * time.Hour).Add(time.Duration(step) * 5 * time.Minute).Unix()
		nfNeg := -10_000.0
		nfPos := 10_000.0
		for _, sym := range shortSyms {
			flowRows = append(flowRows, store.FlowStatsSnapshot{Exchange: "binance", Symbol: sym, Ts: ts, NetFlowQuote: &nfNeg})
		}
		flowRows = append(flowRows, store.FlowStatsSnapshot{Exchange: "binance", Symbol: "B1LOWOILONGUSDT", Ts: ts, NetFlowQuote: &nfPos})
	}
	if err := md.SaveFlowStats(flowRows, store.FlowStatsComputedColumns); err != nil {
		t.Fatalf("save flow: %v", err)
	}

	// Note: B1 short requires top - global <= -0.30 (e.g. global=1.35, top=0.90 -> -0.45);
	// for B2-only symbols, use skew = -0.22 (matches B2 <= -0.15, does NOT match B1 <= -0.30 so B1 and B2 stay disjoint!).
	lsTs := evalHour.Add(-5 * time.Minute).Unix()
	glsB1Short, tlsB1Short := 1.35, 0.90 // -0.45 (fires B1 short; no 6h OI history so B2 ignores)
	glsB1Long, tlsB1Long := 0.90, 1.35   // +0.45 (fires B1 long)
	glsB2Short, tlsB2Short := 1.22, 1.00 // -0.22 (fires B2 short <= -0.15, below B1's 0.30 threshold)
	if err := md.SaveFlowStats([]store.FlowStatsSnapshot{
		{Exchange: "binance", Symbol: "B1OKSHORTUSDT", Ts: lsTs, GlobalLSAccount: &glsB1Short, TopLSPosition: &tlsB1Short},
		{Exchange: "binance", Symbol: "B1WIDESHORTUSDT", Ts: lsTs, GlobalLSAccount: &glsB1Short, TopLSPosition: &tlsB1Short},
		{Exchange: "binance", Symbol: "B1LOWOISHORTUSDT", Ts: lsTs, GlobalLSAccount: &glsB1Short, TopLSPosition: &tlsB1Short},
		{Exchange: "binance", Symbol: "B1NILOISHORTUSDT", Ts: lsTs, GlobalLSAccount: &glsB1Short, TopLSPosition: &tlsB1Short},
		{Exchange: "binance", Symbol: "B1LOWOILONGUSDT", Ts: lsTs, GlobalLSAccount: &glsB1Long, TopLSPosition: &tlsB1Long},
		{Exchange: "binance", Symbol: "B2OKSHORTUSDT", Ts: lsTs, GlobalLSAccount: &glsB2Short, TopLSPosition: &tlsB2Short},
		{Exchange: "binance", Symbol: "B2LOWOISHORTUSDT", Ts: lsTs, GlobalLSAccount: &glsB2Short, TopLSPosition: &tlsB2Short},
		{Exchange: "binance", Symbol: "B2WIDESHORTUSDT", Ts: lsTs, GlobalLSAccount: &glsB2Short, TopLSPosition: &tlsB2Short},
	}, store.FlowStatsCoreOfficialColumns); err != nil {
		t.Fatalf("save LS: %v", err)
	}

	// Build 80 closed 1h klines per symbol:
	// - Normal B1: ATR14 = 4.0 -> stopDist = 8.0 (8.0% <= 15%)
	// - Wide B1:   ATR14 = 10.0 -> stopDist = 20.0 (20.0% > 15%)
	// - Normal B2 coil: earlier 65 bars tr=4.0, recent 14 bars tr=1.5 -> ATR14 < 0.80*ATR56, stopDist ~ 3.6% <= 15%, range24=4 <= 3.8*ATR56
	// - Wide B2 coil:   earlier 65 bars tr=22.0, recent 14 bars tr=8.5 -> ATR14 ~ 10.0, ATR56 ~ 17.5 (ratio ~ 0.57 <= 0.80, range24=30 <= 3.8*17.5), stopDist ~ 20% > 15%!
	makeCoilKlines := func(earlyHalfRange, lateHalfRange float64) ([]market.Kline, []market.KlineBar) {
		var kl []market.Kline
		var kb []market.KlineBar
		for i := 80; i >= 1; i-- {
			ot := evalHour.Add(-time.Duration(i) * time.Hour).UnixMilli()
			hr := earlyHalfRange
			if i <= 16 {
				hr = lateHalfRange
			}
			kl = append(kl, market.Kline{OpenTime: ot, Open: 100, High: 100 + hr, Low: 100 - hr, Close: 100, Volume: 1000, CloseTime: ot + 3600_000 - 1})
			kb = append(kb, market.KlineBar{Time: ot, Open: 100, High: 100 + hr, Low: 100 - hr, Close: 100, Volume: 1000})
		}
		return kl, kb
	}

	klB1Norm, kbB1Norm := makeCoilKlines(2.0, 2.0)   // TR = 4.0 -> ATR14 = 4.0 -> stop = 8.0%
	klB1Wide, kbB1Wide := makeCoilKlines(5.0, 5.0)   // TR = 10.0 -> ATR14 = 10.0 -> stop = 20.0%
	klB2Norm, kbB2Norm := makeCoilKlines(2.0, 0.75)  // compressed coil, stop < 5%
	klB2Wide, kbB2Wide := makeCoilKlines(11.0, 4.25) // compressed coil (ATR14/56 < 0.80), stop > 15%

	klineBySym := map[string][]market.Kline{
		"B1OKSHORTUSDT":    klB1Norm,
		"B1WIDESHORTUSDT":  klB1Wide,
		"B1LOWOISHORTUSDT": klB1Norm,
		"B1NILOISHORTUSDT": klB1Norm,
		"B1LOWOILONGUSDT":  klB1Norm,
		"B2OKSHORTUSDT":    klB2Norm,
		"B2LOWOISHORTUSDT": klB2Norm,
		"B2WIDESHORTUSDT":  klB2Wide,
	}
	barBySym := map[string][]market.KlineBar{
		"B1OKSHORTUSDT":    kbB1Norm,
		"B1WIDESHORTUSDT":  kbB1Wide,
		"B1LOWOISHORTUSDT": kbB1Norm,
		"B1NILOISHORTUSDT": kbB1Norm,
		"B1LOWOILONGUSDT":  kbB1Norm,
		"B2OKSHORTUSDT":    kbB2Norm,
		"B2LOWOISHORTUSDT": kbB2Norm,
		"B2WIDESHORTUSDT":  kbB2Wide,
	}

	prov := localdata.NewProvider(md)

	// A. Run BucketShadowService across B1 + B2
	shadowSvc := NewBucketShadowService(st, prov, BucketShadowConfig{
		Enabled:        true,
		EnabledBuckets: map[string]bool{store.BucketIDP47H1: true, store.BucketIDP47H5: true},
		NowFunc:        func() time.Time { return evalTime },
		Fetch1hKlines: func(symbol string, limit int) ([]market.Kline, error) {
			return klineBySym[symbol], nil
		},
	})
	rep, err := shadowSvc.EvaluateHourOnce(evalTime)
	if err != nil || rep.Deferred {
		t.Fatalf("BucketShadowService.EvaluateHourOnce failed: rep=%+v err=%v", rep, err)
	}
	shadowPassed := make(map[string]string)
	for _, s := range rep.Signals {
		shadowPassed[s.BucketID+":"+s.Symbol] = s.Direction
	}

	// B. Run Live MultiRoute (selectMultiRouteCandidates -> finalizeMultiRouteCandidates)
	liveCfg := store.GetDefaultStrategyConfig("en")
	liveCfg.CoinSource.MultiRouteEnabled = true
	liveCfg.CoinSource.Routes = map[string]store.RouteBucketConfig{
		store.BucketIDP47H1: {Mode: store.RouteModeLiveFull, VetoMode: store.RouteVetoModeNone},
		store.BucketIDP47H5: {Mode: store.RouteModeLiveFull, VetoMode: store.RouteVetoModeNone},
	}
	liveCfg.RiskControl.MaxPositions = 10
	liveCfg.RiskControl.MaxSameSidePerBucket = 10
	liveCfg.RiskControl.MaxSameSideOpensPerHour = -1 // disable slot/hourly caps so pure gate parity is tested
	breadthFalse := false
	liveCfg.RiskControl.BreadthStormCapSlots = &breadthFalse

	liveEng := NewStrategyEngine(&liveCfg)
	liveEng.SetBoardProvider(prov)
	liveEng.ConfigureMultiRouteRuntime(func() time.Time { return evalTime }, true, nil, "trader-parity")

	pass1Coins, err := liveEng.selectMultiRouteCandidates()
	if err != nil {
		t.Fatalf("selectMultiRouteCandidates: %v", err)
	}
	mdMap := make(map[string]*market.Data, len(barBySym))
	for sym, kb := range barBySym {
		mdMap[sym] = &market.Data{
			Symbol:       sym,
			CurrentPrice: 100.0,
			TimeframeData: map[string]*market.TimeframeSeriesData{
				"1h": {Timeframe: "1h", Klines: kb, FullKlines: kb},
			},
		}
	}
	ctx := &Context{
		CurrentTime:    evalTime.Format(time.RFC3339),
		Account:        AccountInfo{TotalEquity: 10_000.0, AvailableBalance: 9_000.0},
		CandidateCoins: pass1Coins,
		MarketDataMap:  mdMap,
	}
	finalizeMultiRouteCandidates(ctx, liveEng)

	livePassed := make(map[string]string)
	for _, c := range ctx.CandidateCoins {
		if c.Route != nil {
			livePassed[c.Route.BucketID+":"+c.Symbol] = c.Route.Direction
		}
	}

	wantPassed := map[string]string{
		store.BucketIDP47H1 + ":B1OKSHORTUSDT":   "short",
		store.BucketIDP47H1 + ":B1LOWOILONGUSDT": "long",
		store.BucketIDP47H5 + ":B2OKSHORTUSDT":   "short",
	}
	if len(shadowPassed) != len(wantPassed) || len(livePassed) != len(wantPassed) {
		t.Fatalf("B1/B2 shadow-vs-live gate parity mismatch!\nwant:   %v\nshadow: %v\nlive:   %v (drops=%v)",
			wantPassed, shadowPassed, livePassed, ctx.CandidateDrops)
	}
	for k, wantDir := range wantPassed {
		if shadowPassed[k] != wantDir || livePassed[k] != wantDir {
			t.Fatalf("gate parity mismatch on %s: want=%s shadow=%s live=%s", k, wantDir, shadowPassed[k], livePassed[k])
		}
	}
}
