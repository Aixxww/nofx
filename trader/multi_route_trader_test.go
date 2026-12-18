package trader

import (
	"errors"
	"fmt"
	"math"
	"nofx/kernel"
	"nofx/market"
	"nofx/mcp"
	"nofx/notify"
	"nofx/store"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type stubVetoAIClient struct {
	resp string
	err  error
}

func (s *stubVetoAIClient) SetAPIKey(string, string, string)                        {}
func (s *stubVetoAIClient) SetTimeout(time.Duration)                                {}
func (s *stubVetoAIClient) CallWithMessages(_, _ string) (string, error)            { return s.resp, s.err }
func (s *stubVetoAIClient) CallWithRequest(*mcp.Request) (string, error)            { return s.resp, s.err }
func (s *stubVetoAIClient) CallWithRequestStream(*mcp.Request, func(string)) (string, error) {
	return s.resp, s.err
}
func (s *stubVetoAIClient) CallWithRequestFull(*mcp.Request) (*mcp.LLMResponse, error) {
	return &mcp.LLMResponse{Content: s.resp}, s.err
}

func TestPriceDriftSymmetricAdverseGuardGS5DefaultOff(t *testing.T) {
	// 1. Default-off (MaxAdverseDriftATR == 0): 0.30 ATR adverse move (below 50% stop-collapse) is NOT blocked.
	evLong := priceDriftEval{
		Action:    "open_long",
		Symbol:    "SOLUSDT",
		RefPrice:  100.0,
		LivePrice: 99.4, // -0.30 ATR move toward SL=96.0 (remaining stop 3.4 >= 50% of 4.0)
		ATR14:     2.0,
		StopLoss:  96.0,
	}
	if blocked, reason := evaluatePriceDrift(evLong, priceDriftParams{MaxDriftATR: 0.35, MaxAdverseDriftATR: 0}); blocked {
		t.Fatalf("default-off MaxAdverseDriftATR=0 must not block 0.30 ATR adverse move: %s", reason)
	}

	// 2. Armed G-S5 (MaxAdverseDriftATR = 0.25): blocks BOTH long and short symmetrically past 0.25 ATR!
	blockedL, reasonL := evaluatePriceDrift(evLong, priceDriftParams{MaxDriftATR: 0.35, MaxAdverseDriftATR: 0.25})
	if !blockedL || !strings.Contains(reasonL, "G-S5") {
		t.Fatalf("expected G-S5 adverse drift block on long, got blocked=%v reason=%q", blockedL, reasonL)
	}

	evShort := priceDriftEval{
		Action:    "open_short",
		Symbol:    "DOGEUSDT",
		RefPrice:  100.0,
		LivePrice: 100.6, // +0.30 ATR adverse move toward SL=104.0
		ATR14:     2.0,
		StopLoss:  104.0,
	}
	blockedS, reasonS := evaluatePriceDrift(evShort, priceDriftParams{MaxDriftATR: 0.35, MaxAdverseDriftATR: 0.25})
	if !blockedS || !strings.Contains(reasonS, "G-S5") {
		t.Fatalf("expected G-S5 adverse drift block on short, got blocked=%v reason=%q", blockedS, reasonS)
	}

	// Within 0.25 ATR (0.20 ATR adverse) -> passes!
	evShortOK := evShort
	evShortOK.LivePrice = 100.4
	if blocked, reason := evaluatePriceDrift(evShortOK, priceDriftParams{MaxDriftATR: 0.35, MaxAdverseDriftATR: 0.25}); blocked {
		t.Fatalf("0.20 ATR adverse move within 0.25 cap must pass: %s", reason)
	}
}

func TestTraderRouteDispatchAndBookContextHydration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "trader_route.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.MultiRouteEnabled = true
	makerTrue := true
	makerFalse := false
	cfg.CoinSource.Routes = map[string]store.RouteBucketConfig{
		store.BucketIDP47H1:     {Mode: store.RouteModeLiveProbation, MakerEntry: &makerTrue, TimeExitHours: 12},
		store.BucketIDB5OIFlush: {Mode: store.RouteModeLiveFull, MakerEntry: &makerFalse, TimeExitHours: 8},
	}

	now := time.Date(2026, 12, 12, 12, 0, 5, 0, time.UTC)
	eng := kernel.NewStrategyEngine(&cfg)
	eng.ConfigureMultiRouteRuntime(func() time.Time { return now }, false, st, "trader-bx")

	at := &AutoTrader{
		id:             "trader-bx",
		store:          st,
		strategyEngine: eng,
		config:         AutoTraderConfig{ID: "trader-bx", StrategyConfig: &cfg},
		p47NowFunc:     func() time.Time { return now },
	}

	if !at.isMultiRouteEnabled() {
		t.Fatalf("expected isMultiRouteEnabled=true when live route buckets exist")
	}

	// Verify per-decision maker & time-exit dispatch (§5.3 #2):
	// B1 uses maker_entry=true (12h), while B5 uses maker_entry=false (8h) in the same trader!
	decMaker := &kernel.Decision{
		Symbol: "SOLUSDT",
		Action: "open_long",
		Route:  &kernel.RouteSignal{BucketID: store.BucketIDP47H1, ExitMode: store.RouteExitModeP47TimeSL, MakerEntry: true, TimeExitHours: 12},
	}
	decTaker := &kernel.Decision{
		Symbol: "AVAXUSDT",
		Action: "open_long",
		Route:  &kernel.RouteSignal{BucketID: store.BucketIDB5OIFlush, ExitMode: store.RouteExitModeP47TimeSL, MakerEntry: false, TimeExitHours: 8},
	}
	if !at.p47MakerEntryEnabledForDecision(decMaker) || at.p47MakerEntryEnabledForDecision(decTaker) {
		t.Fatalf("per-route MakerEntry dispatch failed")
	}
	if !at.p47ExitModeEnabledForDecision(decMaker) || at.p47TimeExitDurationForDecision(decTaker) != 8*time.Hour {
		t.Fatalf("per-route ExitMode/TimeExitHours dispatch failed")
	}

	// Seed an open position lifecycle (bleeding -0.60R), an in-flight resting maker intent,
	// and a recent stop_loss exit 2h ago, then run syncMultiRouteBookContext!
	openLC := &store.PositionLifecycle{
		TraderID: "trader-bx", Symbol: "SOLUSDT", Side: "LONG",
		PlannedEntryPrice: 100, PlannedQuantity: 1, StopLoss: 95,
	}
	_ = st.Lifecycle().CreateIntent(openLC)
	_ = st.Lifecycle().UpdateRouteAttribution(openLC.ID, store.BucketIDP47H1, 42)
	_ = st.Lifecycle().MarkFilled(openLC.ID, 10, 100.0, 1.0, now.Add(-2*time.Hour).UnixMilli(), "ord-open")

	makerIntent := &store.PositionLifecycle{
		TraderID: "trader-bx", Symbol: "DOGEUSDT", Side: "SHORT",
		PlannedEntryPrice: 0.40, PlannedQuantity: 100, StopLoss: 0.42,
	}
	_ = st.Lifecycle().CreateIntent(makerIntent)
	at.registerInFlightP47Maker(makerIntent.ID, "DOGEUSDT", "short")

	stoppedLC := &store.PositionLifecycle{
		TraderID: "trader-bx", Symbol: "WIFUSDT", Side: "LONG",
		PlannedEntryPrice: 2.0, PlannedQuantity: 20, StopLoss: 1.9,
	}
	_ = st.Lifecycle().CreateIntent(stoppedLC)
	_ = st.Lifecycle().MarkFilled(stoppedLC.ID, 11, 2.0, 20, now.Add(-4*time.Hour).UnixMilli(), "ord-stop")
	_ = st.Lifecycle().MarkClosed(stoppedLC.ID, 1.9, now.Add(-2*time.Hour).UnixMilli(), "sl-ord", "stop_loss", -2.0, 0.05)

	// Live SOLUSDT mark price = 97.0 -> (97 - 100)/(100 - 95) = -0.60R (bleeding <= -0.50R!).
	at.syncMultiRouteBookContext([]kernel.PositionInfo{
		{Symbol: "SOLUSDT", Side: "long", EntryPrice: 100.0, MarkPrice: 97.0, Quantity: 1.0},
	})

	// Verify StrategyEngine received the hydrated open positions, in-flight intent, and post-stop cooldowns
	// by running GetFullDecisionWithStrategy on candidates targeting DOGEUSDT, WIFUSDT, and SUIUSDT!
	evalH := now.Truncate(time.Hour)
	mkBars := func(base float64) []market.KlineBar {
		out := make([]market.KlineBar, 0, 70)
		for i := 70; i >= 1; i-- {
			ot := evalH.Add(-time.Duration(i) * time.Hour).UnixMilli()
			out = append(out, market.KlineBar{Time: ot, Open: base, High: base * 1.01, Low: base * 0.99, Close: base, Volume: 100})
		}
		return out
	}
	mkRoute := func(sym string, price, p4h float64) *kernel.RouteSignal {
		return &kernel.RouteSignal{
			BucketID: store.BucketIDB5OIFlush, RuleHash: "b5", EvalHour: evalH, TriggerTime: evalH,
			Symbol: sym, Direction: "long", EntryRefPrice: price,
			GovernanceMode: store.RouteModeLiveFull, ExitMode: store.RouteExitModeP47TimeSL,
			VetoMode: store.RouteVetoModeNone, TimeExitHours: 8,
			Features: []kernel.RouteFeatureKV{{Key: "price_4h_ago", Value: p4h}},
		}
	}
	ctx := &kernel.Context{
		CurrentTime: evalH.Format(time.RFC3339),
		Account:     kernel.AccountInfo{TotalEquity: 309.24, AvailableBalance: 250.0},
		CandidateCoins: []kernel.CandidateCoin{
			{Symbol: "DOGEUSDT", Sources: []string{store.BucketIDB5OIFlush}, BoardSide: "long", Route: mkRoute("DOGEUSDT", 0.40, 0.45)},
			{Symbol: "WIFUSDT", Sources: []string{store.BucketIDB5OIFlush}, BoardSide: "long", Route: mkRoute("WIFUSDT", 2.0, 2.3)},
			{Symbol: "SUIUSDT", Sources: []string{store.BucketIDB5OIFlush}, BoardSide: "long", Route: mkRoute("SUIUSDT", 3.0, 3.4)},
		},
		MarketDataMap: map[string]*market.Data{
			"DOGEUSDT": {Symbol: "DOGEUSDT", CurrentPrice: 0.40, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: mkBars(0.40), FullKlines: mkBars(0.40), ATR14: 0.008}}},
			"WIFUSDT":  {Symbol: "WIFUSDT", CurrentPrice: 2.0, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: mkBars(2.0), FullKlines: mkBars(2.0), ATR14: 0.04}}},
			"SUIUSDT":  {Symbol: "SUIUSDT", CurrentPrice: 3.0, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: mkBars(3.0), FullKlines: mkBars(3.0), ATR14: 0.06}}},
		},
	}
	decOut, err := kernel.GetFullDecisionWithStrategy(ctx, nil, eng, "balanced")
	if err != nil {
		t.Fatalf("GetFullDecisionWithStrategy failed: %v", err)
	}
	if !decOut.Skipped || len(decOut.Decisions) != 0 {
		t.Fatalf("expected all 3 candidates blocked by hydrated book context (in-flight DOGE, post-stop WIF, bleeding-slot SUI), got %+v (drops=%v)",
			decOut, ctx.CandidateDrops)
	}
	if ctx.CandidateDrops["DOGEUSDT"] != kernel.RouteDispositionBlockedOpposingPos ||
		ctx.CandidateDrops["WIFUSDT"] != kernel.RouteDispositionBlockedPostStopCooldown ||
		ctx.CandidateDrops["SUIUSDT"] != kernel.RouteDispositionBlockedSameSideBleeding {
		t.Fatalf("unexpected drop reasons from hydrated book context: %v", ctx.CandidateDrops)
	}
	_ = math.Abs(0)
}

func TestMultiRoute_VetoedOrBreakerBlockedOr5022DoesNotBurn12hCooldownOrHourlyQuota(t *testing.T) {
	origDispatcher := notify.Default
	notify.Default = notify.NewDispatcher(128)
	defer func() { notify.Default = origDispatcher }()

	dbPath := filepath.Join(t.TempDir(), "post_veto_cooldown.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	evalH := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	now := evalH.Add(15 * time.Second)
	makerTrue := true

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.MultiRouteEnabled = true
	cfg.CoinSource.Routes = map[string]store.RouteBucketConfig{
		store.BucketIDP47H1: {Mode: store.RouteModeLiveFull, VetoMode: store.RouteVetoModePureVeto, MakerEntry: &makerTrue, TimeExitHours: 12},
		store.BucketIDP47H5: {Mode: store.RouteModeLiveProbation, VetoMode: store.RouteVetoModePureVeto, MakerEntry: &makerTrue, TimeExitHours: 12},
	}

	eng := kernel.NewStrategyEngine(&cfg)
	eng.ConfigureMultiRouteRuntime(func() time.Time { return now }, false, st, "trader-bx")

	mkBars := func(base float64) []market.KlineBar {
		out := make([]market.KlineBar, 0, 70)
		for i := 70; i >= 1; i-- {
			ot := evalH.Add(-time.Duration(i) * time.Hour).UnixMilli()
			out = append(out, market.KlineBar{Time: ot, Open: base, High: base + 1.5, Low: base - 1.5, Close: base, Volume: 100})
		}
		return out
	}
	makeCtx := func() *kernel.Context {
		sig := &kernel.RouteSignal{
			BucketID:       store.BucketIDP47H1,
			CoBuckets:      []string{store.BucketIDP47H1, store.BucketIDP47H5},
			RuleHash:       "b1_hash",
			EvalHour:       evalH,
			TriggerTime:    now,
			Symbol:         "SOLUSDT",
			Direction:      "long",
			EntryRefPrice:  100.0,
			MarkPrice:      100.0,
			FundingRate:    -0.0001,
			FundingKnown:   true,
			GovernanceMode: store.RouteModeLiveFull,
			ExitMode:       store.RouteExitModeP47TimeSL,
			VetoMode:       store.RouteVetoModePureVeto,
			MakerEntry:     true,
			TimeExitHours:  12,
		}
		bars := mkBars(100.0)
		return &kernel.Context{
			CurrentTime: now.Format(time.RFC3339),
			Account:     kernel.AccountInfo{TotalEquity: 1000.0, AvailableBalance: 950.0},
			CandidateCoins: []kernel.CandidateCoin{
				{Symbol: "SOLUSDT", Sources: []string{store.BucketIDP47H1, store.BucketIDP47H5}, BoardSide: "long", Route: sig},
			},
			MarketDataMap: map[string]*market.Data{
				"SOLUSDT": {
					Symbol:       "SOLUSDT",
					CurrentPrice: 100.0,
					TimeframeData: map[string]*market.TimeframeSeriesData{
						"15m": {Timeframe: "15m", Klines: bars, FullKlines: bars, ATR14: 1.5},
						"1h":  {Timeframe: "1h", Klines: bars, FullKlines: bars, ATR14: 3.0},
					},
				},
			},
		}
	}

	// 1. LLM HTTP error must NOT burn 12h cooldown or opensThisHour.
	if _, err := kernel.GetFullDecisionWithStrategy(makeCtx(), &stubVetoAIClient{err: errors.New("upstream 503")}, eng, "balanced"); err == nil {
		t.Fatal("expected error on LLM 503")
	}
	if len(eng.MultiRouteCooldownSnapshot()) != 0 || len(eng.MultiRouteHourlyOpensSnapshot()) != 0 {
		t.Fatalf("LLM error burned cooldown/quota: cd=%v opens=%v", eng.MultiRouteCooldownSnapshot(), eng.MultiRouteHourlyOpensSnapshot())
	}

	// 2. Pure-Veto explicit "wait" rejection must NOT burn 12h cooldown or opensThisHour.
	vetoResp := `<decision>[{"symbol":"SOLUSDT","action":"wait","confidence":0,"reasoning":"VETO: spike anomaly"}]</decision>`
	vetoDec, err := kernel.GetFullDecisionWithStrategy(makeCtx(), &stubVetoAIClient{resp: vetoResp}, eng, "balanced")
	if err != nil {
		t.Fatalf("GetFullDecisionWithStrategy veto failed: %v", err)
	}
	if len(vetoDec.VetoedDecisions) != 1 {
		t.Fatalf("expected 1 vetoed decision, got %+v", vetoDec.VetoedDecisions)
	}
	if len(eng.MultiRouteCooldownSnapshot()) != 0 || len(eng.MultiRouteHourlyOpensSnapshot()) != 0 {
		t.Fatalf("Pure-Veto rejection burned cooldown/quota: cd=%v opens=%v", eng.MultiRouteCooldownSnapshot(), eng.MultiRouteHourlyOpensSnapshot())
	}

	// 3. Pure-Veto PASS decision returned by kernel STILL leaves cooldowns uncommitted
	//    until AutoTrader executes (so Safe Mode / DailyLossBreaker blocks before execution
	//    never burn 12h cooldowns or opensThisHour!).
	passResp := `<decision>[{"symbol":"SOLUSDT","action":"open_long","leverage":5,"position_size_usd":200,"stop_loss":94.0,"take_profit":0,"confidence":85,"reasoning":"PASS"}]</decision>`
	passOut, err := kernel.GetFullDecisionWithStrategy(makeCtx(), &stubVetoAIClient{resp: passResp}, eng, "balanced")
	if err != nil || len(passOut.Decisions) != 1 {
		t.Fatalf("expected 1 PASS decision, got %+v err=%v", passOut, err)
	}
	if len(eng.MultiRouteCooldownSnapshot()) != 0 || len(eng.MultiRouteHourlyOpensSnapshot()) != 0 {
		t.Fatalf("PASS decision burned cooldown/quota before execution (breaks DailyLossBreaker/SafeMode non-burn): cd=%v opens=%v",
			eng.MultiRouteCooldownSnapshot(), eng.MultiRouteHourlyOpensSnapshot())
	}

	// 4. Immediate GTX Post-Only -5022 wouldCross rejection at exchange MUST NOT burn 12h cooldown or opensThisHour!
	ex := newP47MockExchange()
	ex.postOnlyRejectErr = fmt.Errorf("%w: -5022 Post Only order will be rejected", ErrPostOnlyRejected)
	at := newP47TestAutoTrader(t, st, ex, cfg, &now)
	at.id = "trader-bx"
	at.config.ID = "trader-bx"
	at.strategyEngine = eng
	at.lastClosedAt = make(map[string]time.Time)

	openDec := passOut.Decisions[0]
	openDec.DecisionRefPrice = 100.0
	openDec.DecisionATR14 = 3.0
	openDec.DecisionStopDist = 6.0

	var act5022 store.DecisionAction
	if err := at.executeDecisionWithRecord(&openDec, &act5022); err == nil {
		t.Fatal("expected -5022 PostOnlyRejectError")
	}
	if len(eng.MultiRouteCooldownSnapshot()) != 0 || len(eng.MultiRouteHourlyOpensSnapshot()) != 0 {
		t.Fatalf("-5022 wouldCross rejection burned cooldown/quota: cd=%v opens=%v",
			eng.MultiRouteCooldownSnapshot(), eng.MultiRouteHourlyOpensSnapshot())
	}

	// 5. Once Post-Only Maker order rests on the book (status=NEW) and fills on poll 2:
	//    - 12h cooldown is committed on BOTH primary (p47_h1) and CoBuckets (p47_h5);
	//    - opensThisHour records EXACTLY 1 open (deduplicated across co-buckets and across
	//      resting-maker acceptance + fill confirmation!).
	ex.postOnlyRejectErr = nil
	ex.pollResponses = []map[string]interface{}{
		{"orderId": "7001", "symbol": "SOLUSDT", "status": "NEW", "executedQty": 0.0, "avgPrice": 0.0},
		{"orderId": "7001", "symbol": "SOLUSDT", "status": "FILLED", "executedQty": 2.5, "avgPrice": 100.0},
	}
	var actOK store.DecisionAction
	if err := at.executeDecisionWithRecord(&openDec, &actOK); err != nil {
		t.Fatalf("expected resting maker -> fill to succeed, got %v", err)
	}

	cdSnap := eng.MultiRouteCooldownSnapshot()
	if _, ok1 := cdSnap[store.BucketIDP47H1][kernel.P47CooldownKey("SOLUSDT", "long")]; !ok1 {
		t.Fatalf("expected 12h cooldown committed on primary bucket p47_h1, got %v", cdSnap)
	}
	if _, ok2 := cdSnap[store.BucketIDP47H5][kernel.P47CooldownKey("SOLUSDT", "long")]; !ok2 {
		t.Fatalf("expected 12h cooldown committed on co-fired bucket p47_h5, got %v", cdSnap)
	}
	hourlyOpens := eng.MultiRouteHourlyOpensSnapshot()
	if len(hourlyOpens) != 1 || hourlyOpens[0].Symbol != "SOLUSDT" || hourlyOpens[0].Direction != "long" {
		t.Fatalf("expected opensThisHour deduplicated to exact count 1, got %+v", hourlyOpens)
	}
}

func TestMultiRoute_8hFundingTickUpdateTimeDoesNotBlockHourlyOpensAndBleedGuardStaysActive(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "funding_tick_opened_at.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	// 08:00:10 UTC right after 08:00:00 UTC 8h funding settlement tick!
	evalH := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	now := evalH.Add(10 * time.Second)
	makerFalse := false

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.MultiRouteEnabled = true
	cfg.CoinSource.Routes = map[string]store.RouteBucketConfig{
		store.BucketIDB5OIFlush: {Mode: store.RouteModeLiveFull, VetoMode: store.RouteVetoModeNone, MakerEntry: &makerFalse, TimeExitHours: 8},
	}
	cfg.RiskControl.MaxPositions = 4
	cfg.RiskControl.MaxSameSideOpensPerHour = 0 // defaults to 1 under MultiRouteEnabled

	eng := kernel.NewStrategyEngine(&cfg)
	eng.ConfigureMultiRouteRuntime(func() time.Time { return now }, false, st, "trader-bx")

	at := &AutoTrader{
		id:             "trader-bx",
		store:          st,
		strategyEngine: eng,
		config:         AutoTraderConfig{ID: "trader-bx", StrategyConfig: &cfg},
		p47NowFunc:     func() time.Time { return now },
		lastClosedAt:   make(map[string]time.Time),
	}

	// 1. Adopted/lifecycle-less BTCUSDT LONG opened 6h ago whose Binance positionRisk.UpdateTime
	//    just ticked at 08:00:01 UTC due to 8h funding settlement!
	//    syncMultiRouteBookContext MUST NOT copy p.UpdateTime into rp.OpenedAt, so a new
	//    SOLUSDT LONG at 08:00:10 UTC is ADMITTED under default MaxSameSideOpensPerHour=1!
	at.syncMultiRouteBookContext([]kernel.PositionInfo{
		{
			Symbol:     "BTCUSDT",
			Side:       "long",
			EntryPrice: 100000.0,
			MarkPrice:  100500.0,
			Quantity:   0.01,
			UpdateTime: evalH.Add(1 * time.Second).UnixMilli(), // 08:00:01 UTC funding settlement tick!
		},
	})

	mkBars := func(base float64) []market.KlineBar {
		out := make([]market.KlineBar, 0, 70)
		for i := 70; i >= 1; i-- {
			ot := evalH.Add(-time.Duration(i) * time.Hour).UnixMilli()
			out = append(out, market.KlineBar{Time: ot, Open: base, High: base * 1.01, Low: base * 0.99, Close: base, Volume: 100})
		}
		return out
	}
	makeCtx := func(sym string) *kernel.Context {
		bars := mkBars(100.0)
		return &kernel.Context{
			CurrentTime: now.Format(time.RFC3339),
			Account:     kernel.AccountInfo{TotalEquity: 1000.0, AvailableBalance: 850.0},
			CandidateCoins: []kernel.CandidateCoin{
				{
					Symbol:    sym,
					Sources:   []string{store.BucketIDB5OIFlush},
					BoardSide: "long",
					Route: &kernel.RouteSignal{
						BucketID:       store.BucketIDB5OIFlush,
						RuleHash:       "b5",
						EvalHour:       evalH,
						TriggerTime:    now,
						Symbol:         sym,
						Direction:      "long",
						EntryRefPrice:  100.0,
						MarkPrice:      100.0,
						FundingKnown:   true,
						GovernanceMode: store.RouteModeLiveFull,
						ExitMode:       store.RouteExitModeP47TimeSL,
						VetoMode:       store.RouteVetoModeNone,
						TimeExitHours:  8,
						Features:       []kernel.RouteFeatureKV{{Key: "price_4h_ago", Value: 112.0}},
					},
				},
			},
			MarketDataMap: map[string]*market.Data{
				sym: {
					Symbol:       sym,
					CurrentPrice: 100.0,
					TimeframeData: map[string]*market.TimeframeSeriesData{
						"1h": {Timeframe: "1h", Klines: bars, FullKlines: bars, ATR14: 2.0},
					},
				},
			},
		}
	}

	decOut, err := kernel.GetFullDecisionWithStrategy(makeCtx("SOLUSDT"), nil, eng, "balanced")
	if err != nil {
		t.Fatalf("GetFullDecisionWithStrategy failed: %v", err)
	}
	if decOut.Skipped || len(decOut.Decisions) != 1 || decOut.Decisions[0].Symbol != "SOLUSDT" {
		t.Fatalf("expected SOLUSDT LONG admitted despite 08:00 UTC funding tick UpdateTime on BTCUSDT, got %+v", decOut)
	}

	// 2. Now seed a real lifecycle opened in THIS hour (08:00:02 UTC) that is ALREADY bleeding
	//    at -0.60R, and disable MaxSameSideOpensPerHour (-1) to prove the bleed guard is NOT
	//    masked by same-hour OpenedAt!
	cfg.RiskControl.MaxSameSideOpensPerHour = -1
	bleedLC := &store.PositionLifecycle{
		TraderID:          "trader-bx",
		Symbol:            "ETHUSDT",
		Side:              "LONG",
		PlannedEntryPrice: 2000.0,
		PlannedQuantity:   0.1,
		StopLoss:          1900.0, // 1R = 100.0
	}
	_ = st.Lifecycle().CreateIntent(bleedLC)
	_ = st.Lifecycle().MarkFilled(bleedLC.ID, 1, 2000.0, 0.1, evalH.Add(2*time.Second).UnixMilli(), "ord-eth")

	at.syncMultiRouteBookContext([]kernel.PositionInfo{
		{
			Symbol:     "ETHUSDT",
			Side:       "long",
			EntryPrice: 2000.0,
			MarkPrice:  1940.0, // -60 / 100 = -0.60R <= -0.50R!
			Quantity:   0.1,
			UpdateTime: evalH.Add(2 * time.Second).UnixMilli(),
		},
	})

	ctxBleed := makeCtx("AVAXUSDT")
	decBleed, err := kernel.GetFullDecisionWithStrategy(ctxBleed, nil, eng, "balanced")
	if err != nil {
		t.Fatalf("GetFullDecisionWithStrategy bleed check failed: %v", err)
	}
	if !decBleed.Skipped || len(decBleed.Decisions) != 0 || ctxBleed.CandidateDrops["AVAXUSDT"] != kernel.RouteDispositionBlockedSameSideBleeding {
		t.Fatalf("expected same-hour -0.60R position to block AVAXUSDT via bleed guard, got %+v (drops=%v)",
			decBleed, ctxBleed.CandidateDrops)
	}
}

// TestSyncLifecyclesClassifiesStopLossCloseReasonFor6hPostStopCooldown verifies:
//  1. Generic close reasons ("", "sync", "reconcile", "closed_external") with
//     RealizedPnL < 0 and ExitPrice reaching/crossing effective SL within 0.3%
//     tolerance (ProtectorStopPrice if > 0 else StopLoss, or ExitOrderID == SLOrderID)
//     are classified as close_reason="stop_loss", activating ListRecentStopLossCloses
//     and the 6h multi-route post-stop cooldown.
//  2. Explicit system closes (P47 time-exit / LLM close registered via
//     RecordSystemOrderID) and winning trail stops (RealizedPnL >= 0) are NOT
//     misclassified as "stop_loss".
//  3. Stopped-trader one-shot ReconcileOpenPositionsOnce closes stale zombie
//     OPEN rows (EDENUSDT) with close_reason="reconcile" and zero exchange mutations.
func TestSyncLifecyclesClassifiesStopLossCloseReasonFor6hPostStopCooldown(t *testing.T) {
	origDispatcher := notify.Default
	notify.Default = notify.NewDispatcher(128)
	defer func() { notify.Default = origDispatcher }()

	st, err := store.New(filepath.Join(t.TempDir(), "sl_classify_6h.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.MultiRouteEnabled = true
	makerFalse := false
	cfg.CoinSource.Routes = map[string]store.RouteBucketConfig{
		store.BucketIDB5OIFlush: {Mode: store.RouteModeLiveFull, VetoMode: store.RouteVetoModeNone, MakerEntry: &makerFalse, TimeExitHours: 8},
	}

	now := time.Date(2026, 12, 14, 10, 0, 5, 0, time.UTC)
	eng := kernel.NewStrategyEngine(&cfg)
	eng.ConfigureMultiRouteRuntime(func() time.Time { return now }, false, st, "trader-bx")

	ex := newP47MockExchange()
	at := &AutoTrader{
		id:             "trader-bx",
		exchangeID:     "ex-bx",
		exchange:       "binance",
		trader:         ex,
		store:          st,
		strategyEngine: eng,
		config:         AutoTraderConfig{ID: "trader-bx", StrategyConfig: &cfg},
		p47NowFunc:     func() time.Time { return now },
		peakPnLCache:   make(map[string]float64),
		lastClosedAt:   make(map[string]time.Time),
	}

	entryMs := now.Add(-3 * time.Hour).UnixMilli()
	exitMs := now.Add(-1 * time.Hour).UnixMilli()

	// Case 1: LONG synced close at loss within 0.3% of StopLoss (StopLoss=95.0, ExitPrice=95.20 <= 95*1.003=95.285).
	posLongSL := &store.TraderPosition{
		TraderID: "trader-bx", ExchangeID: "ex-bx", ExchangeType: "binance",
		Symbol: "WIFUSDT", Side: "LONG", Quantity: 10, EntryQuantity: 10, EntryPrice: 100.0,
		EntryOrderID: "e-1", EntryTime: entryMs, Leverage: 5, Status: "OPEN",
	}
	if err := st.Position().Create(posLongSL); err != nil {
		t.Fatalf("create posLongSL: %v", err)
	}
	lcLongSL := &store.PositionLifecycle{
		TraderID: "trader-bx", ExchangeID: "ex-bx", ExchangeType: "binance",
		Symbol: "WIFUSDT", Side: "LONG", PlannedEntryPrice: 100.0, PlannedQuantity: 10, StopLoss: 95.0,
	}
	_ = st.Lifecycle().CreateIntent(lcLongSL)
	_ = st.Lifecycle().MarkFilled(lcLongSL.ID, posLongSL.ID, 100.0, 10, entryMs, "e-1")
	_ = st.Position().ClosePositionFully(posLongSL.ID, 95.20, "sl-exec-1", exitMs, -48.0, 0.5, "sync")

	// Case 2: SHORT reconciled close hitting tightened ProtectorStopPrice (StopLoss=105.0, ProtectorStopPrice=102.0, ExitPrice=101.80 >= 102*0.997=101.694).
	posShortProtSL := &store.TraderPosition{
		TraderID: "trader-bx", ExchangeID: "ex-bx", ExchangeType: "binance",
		Symbol: "DOGEUSDT", Side: "SHORT", Quantity: 100, EntryQuantity: 100, EntryPrice: 100.0,
		EntryOrderID: "e-2", EntryTime: entryMs, Leverage: 5, Status: "OPEN",
	}
	_ = st.Position().Create(posShortProtSL)
	lcShortProtSL := &store.PositionLifecycle{
		TraderID: "trader-bx", ExchangeID: "ex-bx", ExchangeType: "binance",
		Symbol: "DOGEUSDT", Side: "SHORT", PlannedEntryPrice: 100.0, PlannedQuantity: 100, StopLoss: 105.0,
	}
	_ = st.Lifecycle().CreateIntent(lcShortProtSL)
	_ = st.Lifecycle().MarkFilled(lcShortProtSL.ID, posShortProtSL.ID, 100.0, 100, entryMs, "e-2")
	_ = st.Lifecycle().UpdateProtector(lcShortProtSL.ID, 0, 102.0, 0.2)
	_ = st.Position().ClosePositionFully(posShortProtSL.ID, 101.80, "", exitMs, -180.0, 1.0, "reconcile")

	// Case 3: Explicit system time-exit / LLM close at a loss right at SL price (ExitPrice=95.0) -> MUST NOT become "stop_loss"!
	_ = st.Order().RecordSystemOrderID("trader-bx", "ex-bx", "sys-close-3", "SUIUSDT", "close_long", 0)
	posSysClose := &store.TraderPosition{
		TraderID: "trader-bx", ExchangeID: "ex-bx", ExchangeType: "binance",
		Symbol: "SUIUSDT", Side: "LONG", Quantity: 10, EntryQuantity: 10, EntryPrice: 100.0,
		EntryOrderID: "e-3", EntryTime: entryMs, Leverage: 5, Status: "OPEN",
	}
	_ = st.Position().Create(posSysClose)
	lcSysClose := &store.PositionLifecycle{
		TraderID: "trader-bx", ExchangeID: "ex-bx", ExchangeType: "binance",
		Symbol: "SUIUSDT", Side: "LONG", PlannedEntryPrice: 100.0, PlannedQuantity: 10, StopLoss: 95.0,
	}
	_ = st.Lifecycle().CreateIntent(lcSysClose)
	_ = st.Lifecycle().MarkFilled(lcSysClose.ID, posSysClose.ID, 100.0, 10, entryMs, "e-3")
	_ = st.Position().ClosePositionFully(posSysClose.ID, 95.0, "sys-close-3", exitMs, -50.0, 0.5, "sync")

	// Case 4: Winning protector stop (ProtectorStopPrice=104.0, ExitPrice=104.0, RealizedPnL=+40.0 > 0) -> MUST NOT become "stop_loss"!
	posWinTrail := &store.TraderPosition{
		TraderID: "trader-bx", ExchangeID: "ex-bx", ExchangeType: "binance",
		Symbol: "SOLUSDT", Side: "LONG", Quantity: 10, EntryQuantity: 10, EntryPrice: 100.0,
		EntryOrderID: "e-4", EntryTime: entryMs, Leverage: 5, Status: "OPEN",
	}
	_ = st.Position().Create(posWinTrail)
	lcWinTrail := &store.PositionLifecycle{
		TraderID: "trader-bx", ExchangeID: "ex-bx", ExchangeType: "binance",
		Symbol: "SOLUSDT", Side: "LONG", PlannedEntryPrice: 100.0, PlannedQuantity: 10, StopLoss: 95.0,
	}
	_ = st.Lifecycle().CreateIntent(lcWinTrail)
	_ = st.Lifecycle().MarkFilled(lcWinTrail.ID, posWinTrail.ID, 100.0, 10, entryMs, "e-4")
	_ = st.Lifecycle().UpdateProtector(lcWinTrail.ID, 2, 104.0, 1.8)
	_ = st.Position().ClosePositionFully(posWinTrail.ID, 104.0, "trail-4", exitMs, 40.0, 0.5, "sync")

	at.syncLifecycles([]map[string]interface{}{})

	// Verify ListRecentStopLossCloses returns ONLY WIFUSDT and DOGEUSDT!
	recentSL, err := st.Lifecycle().ListRecentStopLossCloses("trader-bx", now.Add(-6*time.Hour).UnixMilli())
	if err != nil {
		t.Fatalf("ListRecentStopLossCloses: %v", err)
	}
	gotSLSyms := make(map[string]bool)
	for _, row := range recentSL {
		gotSLSyms[row.Symbol] = true
	}
	if len(gotSLSyms) != 2 || !gotSLSyms["WIFUSDT"] || !gotSLSyms["DOGEUSDT"] {
		t.Fatalf("expected ListRecentStopLossCloses={WIFUSDT, DOGEUSDT}, got %v (rows=%+v)", gotSLSyms, recentSL)
	}

	// Verify 6h post-stop cooldown blocks WIFUSDT while admitting SUIUSDT (explicit system close)!
	at.syncMultiRouteBookContext(nil)
	evalH := now.Truncate(time.Hour)
	bars := make([]market.KlineBar, 0, 70)
	for i := 70; i >= 1; i-- {
		ot := evalH.Add(-time.Duration(i) * time.Hour).UnixMilli()
		bars = append(bars, market.KlineBar{Time: ot, Open: 100, High: 101, Low: 99, Close: 100, Volume: 100})
	}
	mkRoute := func(sym string) *kernel.RouteSignal {
		return &kernel.RouteSignal{
			BucketID: store.BucketIDB5OIFlush, RuleHash: "b5", EvalHour: evalH, TriggerTime: evalH,
			Symbol: sym, Direction: "long", EntryRefPrice: 100, MarkPrice: 100, FundingKnown: true,
			GovernanceMode: store.RouteModeLiveFull, ExitMode: store.RouteExitModeP47TimeSL,
			VetoMode: store.RouteVetoModeNone, TimeExitHours: 8,
			Features: []kernel.RouteFeatureKV{{Key: "price_4h_ago", Value: 112}},
		}
	}
	ctx := &kernel.Context{
		CurrentTime: evalH.Format(time.RFC3339),
		Account:     kernel.AccountInfo{TotalEquity: 300, AvailableBalance: 300},
		CandidateCoins: []kernel.CandidateCoin{
			{Symbol: "WIFUSDT", Sources: []string{store.BucketIDB5OIFlush}, BoardSide: "long", Route: mkRoute("WIFUSDT")},
			{Symbol: "SUIUSDT", Sources: []string{store.BucketIDB5OIFlush}, BoardSide: "long", Route: mkRoute("SUIUSDT")},
		},
		MarketDataMap: map[string]*market.Data{
			"WIFUSDT": {Symbol: "WIFUSDT", CurrentPrice: 100, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: bars, FullKlines: bars, ATR14: 2}}},
			"SUIUSDT": {Symbol: "SUIUSDT", CurrentPrice: 100, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: bars, FullKlines: bars, ATR14: 2}}},
		},
	}
	decOut, err := kernel.GetFullDecisionWithStrategy(ctx, nil, eng, "balanced")
	if err != nil {
		t.Fatalf("GetFullDecisionWithStrategy: %v", err)
	}
	if ctx.CandidateDrops["WIFUSDT"] != kernel.RouteDispositionBlockedPostStopCooldown {
		t.Fatalf("expected WIFUSDT blocked by 6h post-stop cooldown, drops=%v", ctx.CandidateDrops)
	}
	if len(decOut.Decisions) != 1 || decOut.Decisions[0].Symbol != "SUIUSDT" {
		t.Fatalf("expected SUIUSDT (explicit system close) admitted without false post-stop cooldown, got %+v (drops=%v)", decOut, ctx.CandidateDrops)
	}

	// Verify stopped-trader one-shot ReconcileOpenPositionsOnce closes stale EDENUSDT OPEN row!
	edenZombie := &store.TraderPosition{
		ID: 20, TraderID: "trader-bx", ExchangeID: "ex-bx", ExchangeType: "binance",
		Symbol: "EDENUSDT", Side: "LONG", Quantity: 50, EntryQuantity: 50, EntryPrice: 0.42,
		EntryTime: entryMs, UpdatedAt: exitMs, Leverage: 3, RealizedPnL: -3.1, Status: "OPEN",
	}
	if err := st.Position().Create(edenZombie); err != nil {
		t.Fatalf("seed edenZombie: %v", err)
	}
	ex.positions = nil // flat on exchange
	closedCount, err := at.ReconcileOpenPositionsOnce()
	if err != nil || closedCount != 1 {
		t.Fatalf("ReconcileOpenPositionsOnce = (%d, %v), want (1, nil)", closedCount, err)
	}
	edenRow, _ := st.Position().GetPositionByID(20)
	if edenRow == nil || edenRow.Status != "CLOSED" || edenRow.CloseReason != "reconcile" {
		t.Fatalf("expected EDENUSDT id=20 CLOSED with close_reason='reconcile', got %+v", edenRow)
	}
}

func TestMultiRouteRestartedRestingMakerIntentCountsTowardSlotsAndCancelsOnTimeout(t *testing.T) {
	origDispatcher := notify.Default
	testDispatcher := notify.NewDispatcher(128)
	notify.Default = testDispatcher
	t.Cleanup(func() {
		testDispatcher.Shutdown(5 * time.Second)
		notify.Default = origDispatcher
	})

	origFetch := fetchOrderMarketDataFunc
	t.Cleanup(func() { fetchOrderMarketDataFunc = origFetch })
	fetchOrderMarketDataFunc = func(symbol, exchange string) (*market.Data, error) {
		return &market.Data{Symbol: symbol, CurrentPrice: 100.0}, nil
	}

	dbPath := filepath.Join(t.TempDir(), "multi_route_restart_maker.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	// Canonical Multi-Route configuration: MultiRouteEnabled=true with legacy
	// P47ExitMode=false and P47MakerEntry=false (and P47H1Enabled=false).
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.MultiRouteEnabled = true
	cfg.CoinSource.P47H1Enabled = false
	cfg.RiskControl.P47ExitMode = false
	cfg.RiskControl.P47MakerEntry = false
	cfg.RiskControl.MaxPositions = 2
	cfg.RiskControl.MinPositionSize = 12
	cfg.RiskControl.P47MakerTimeoutMinutes = 10
	cfg.RiskControl.P47TimeExitHours = 12 // global fallback 12h vs per-route 8h
	makerTrue := true
	makerFalse := false
	cfg.CoinSource.Routes = map[string]store.RouteBucketConfig{
		store.BucketIDP47H1: {
			Mode:          store.RouteModeLiveProbation,
			VetoMode:      store.RouteVetoModeNone,
			MakerEntry:    &makerTrue,
			TimeExitHours: 8,
		},
		store.BucketIDB5OIFlush: {
			Mode:          store.RouteModeLiveFull,
			VetoMode:      store.RouteVetoModeNone,
			MakerEntry:    &makerFalse,
			TimeExitHours: 8,
		},
	}

	if cfg.RiskControl.P47ExitMode || cfg.RiskControl.P47MakerEntry {
		t.Fatal("test must specifically exercise MultiRouteEnabled=true, P47ExitMode=false, P47MakerEntry=false")
	}

	t0 := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	now := t0

	// Slot 1: Live filled BTCUSDT LONG position (BucketID=B5, ExitMode="p47", TimeExitHours=8h).
	openLC := &store.PositionLifecycle{
		TraderID: "trader-mr", ExchangeID: "ex-mr", ExchangeType: "binance",
		Symbol: "BTCUSDT", Side: "LONG",
		PlannedEntryPrice: 100.0, PlannedQuantity: 1.0, Leverage: 5, StopLoss: 95.0,
	}
	if err := st.Lifecycle().CreateIntent(openLC); err != nil {
		t.Fatalf("CreateIntent BTCUSDT: %v", err)
	}
	_ = st.Lifecycle().UpdateRouteAttribution(openLC.ID, store.BucketIDB5OIFlush, 101)
	_ = st.Lifecycle().MarkFilled(openLC.ID, 1, 100.0, 1.0, t0.UnixMilli(), "ord-btc-1")
	_ = st.Lifecycle().UpdateP47State(openLC.ID, store.LifecycleExitModeP47, 0, "5001", 95.0)
	_ = st.Lifecycle().UpdateStopConfirmed(openLC.ID, true)

	// Slot 2: Persisted resting Post-Only GTX Maker intent on SOLUSDT (EntryOrderID="7777", submitted at t0).
	restingLC := &store.PositionLifecycle{
		TraderID: "trader-mr", ExchangeID: "ex-mr", ExchangeType: "binance",
		Symbol: "SOLUSDT", Side: "LONG",
		PlannedEntryPrice: 100.0, PlannedQuantity: 2.0, Leverage: 5, StopLoss: 95.0,
		ExitMode: store.LifecycleExitModeP47, EntryOrderID: "7777",
	}
	if err := st.Lifecycle().CreateIntent(restingLC); err != nil {
		t.Fatalf("CreateIntent SOLUSDT: %v", err)
	}
	_ = st.Lifecycle().UpdateRouteAttribution(restingLC.ID, store.BucketIDP47H1, 102)
	if err := st.GormDB().Model(&store.PositionLifecycle{}).Where("id = ?", restingLC.ID).Update("created_at", t0).Error; err != nil {
		t.Fatalf("stamp created_at: %v", err)
	}

	// Simulate backend restart at t0 + 2m (in-memory inFlightP47Maker* maps are empty!).
	now = t0.Add(2 * time.Minute)
	ex := newP47MockExchange()
	ex.positions = []map[string]interface{}{
		{
			"symbol":      "BTCUSDT",
			"side":        "long",
			"entryPrice":  100.0,
			"markPrice":   101.0,
			"positionAmt": 1.0,
			"leverage":    5.0,
		},
	}
	ex.openOrders = []OpenOrder{
		{
			OrderID:      "5001",
			Symbol:       "BTCUSDT",
			PositionSide: "LONG",
			Type:         "STOP_MARKET",
			StopPrice:    95.0,
			Quantity:     1.0,
			Status:       "NEW",
		},
	}
	ex.postCancelStatus = map[string]interface{}{
		"orderId": "7777", "symbol": "SOLUSDT", "status": "CANCELED", "executedQty": 0.0, "avgPrice": 0.0,
	}

	eng := kernel.NewStrategyEngine(&cfg)
	eng.ConfigureMultiRouteRuntime(func() time.Time { return now }, false, st, "trader-mr")
	at := &AutoTrader{
		id:                    "trader-mr",
		name:                  "MultiRoute Restart Trader",
		exchangeID:            "ex-mr",
		exchange:              "binance",
		config:                AutoTraderConfig{ID: "trader-mr", Name: "MultiRoute Restart Trader", StrategyConfig: &cfg},
		trader:                ex,
		store:                 st,
		strategyEngine:        eng,
		positionFirstSeenTime: make(map[string]int64),
		peakPnLCache:          make(map[string]float64),
		lastClosedAt:          make(map[string]time.Time),
		p47NowFunc:            func() time.Time { return now },
	}
	if at.p47ExitModeEnabled() || at.p47MakerEntryEnabled() {
		t.Fatal("expected legacy p47ExitModeEnabled and p47MakerEntryEnabled to be false")
	}

	// 1. At t0 + 2m (< 10m timeout): startLifecycleSync keeps order 7777 resting AND derives 8h per-route TimeExitAt on BTCUSDT!
	at.startLifecycleSync()
	if ex.cancelOrderCalls != 0 {
		t.Fatalf("expected 0 cancelOrderCalls at age 2m (< 10m timeout), got %d", ex.cancelOrderCalls)
	}
	btcHealed, _ := st.Lifecycle().OpenBySymbolSide("trader-mr", "BTCUSDT", "LONG")
	wantBTCDeadline := t0.Add(8 * time.Hour).UnixMilli()
	if btcHealed == nil || btcHealed.TimeExitAt != wantBTCDeadline {
		t.Fatalf("expected per-route B5 8h TimeExitAt=%d (not global 12h), got %+v", wantBTCDeadline, btcHealed)
	}

	// Verify 2m fill-grace isP47Position fallback & per-lifecycle wide-trailing check under P47ExitMode=false.
	graceIntent := &store.PositionLifecycle{
		TraderID: "trader-mr", ExchangeID: "ex-mr", ExchangeType: "binance",
		Symbol: "SUIUSDT", Side: "LONG", StopLoss: 95.0, ExitMode: store.LifecycleExitModeP47,
	}
	_ = st.Lifecycle().CreateIntent(graceIntent)
	if lcGrace, p47OK := at.isP47Position("SUIUSDT", "long"); !p47OK || lcGrace == nil || lcGrace.ID != graceIntent.ID {
		t.Fatalf("expected isP47Position to fall back to OldestOpenIntent during 2m fill-grace window, got ok=%v lc=%+v", p47OK, lcGrace)
	}
	cfg.RiskControl.P47WideTrailingEnabled = true
	if !at.p47WideTrailingEnabledForLifecycle(btcHealed) {
		t.Fatal("expected p47WideTrailingEnabledForLifecycle=true when lc.ExitMode=='p47' and P47WideTrailingEnabled=true under P47ExitMode=false")
	}
	cfg.RiskControl.P47WideTrailingEnabled = false
	_ = st.Lifecycle().MarkFailed(graceIntent.ID, "cleanup_grace_test")

	// 2. Verify syncMultiRouteBookContext counts the restarted resting maker intent toward MaxPositions=2!
	at.syncMultiRouteBookContext([]kernel.PositionInfo{
		{Symbol: "BTCUSDT", Side: "long", EntryPrice: 100.0, MarkPrice: 101.0, Quantity: 1.0},
	})
	evalH := now.Truncate(time.Hour)
	bars := make([]market.KlineBar, 0, 70)
	for i := 70; i >= 1; i-- {
		ot := evalH.Add(-time.Duration(i) * time.Hour).UnixMilli()
		bars = append(bars, market.KlineBar{Time: ot, Open: 100, High: 101, Low: 99, Close: 100, Volume: 100})
	}
	ctx := &kernel.Context{
		CurrentTime: evalH.Format(time.RFC3339),
		Account:     kernel.AccountInfo{TotalEquity: 1000, AvailableBalance: 900},
		CandidateCoins: []kernel.CandidateCoin{
			{
				Symbol:    "AVAXUSDT",
				Sources:   []string{store.BucketIDB5OIFlush},
				BoardSide: "long",
				Route: &kernel.RouteSignal{
					BucketID: store.BucketIDB5OIFlush, RuleHash: "b5", EvalHour: evalH, TriggerTime: evalH,
					Symbol: "AVAXUSDT", Direction: "long", EntryRefPrice: 100, MarkPrice: 100, FundingKnown: true,
					GovernanceMode: store.RouteModeLiveFull, ExitMode: store.RouteExitModeP47TimeSL,
					VetoMode: store.RouteVetoModeNone, TimeExitHours: 8,
					Features: []kernel.RouteFeatureKV{{Key: "price_4h_ago", Value: 112}},
				},
			},
		},
		MarketDataMap: map[string]*market.Data{
			"AVAXUSDT": {Symbol: "AVAXUSDT", CurrentPrice: 100, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: bars, FullKlines: bars, ATR14: 2}}},
		},
	}
	decOut, err := kernel.GetFullDecisionWithStrategy(ctx, nil, eng, "balanced")
	if err != nil {
		t.Fatalf("GetFullDecisionWithStrategy: %v", err)
	}
	if len(decOut.Decisions) != 0 || ctx.CandidateDrops["AVAXUSDT"] != kernel.RouteDispositionCappedMaxPositions {
		t.Fatalf("expected AVAXUSDT capped_max_positions (1 live + 1 restarted resting maker == 2/2), got dec=%+v drops=%v",
			decOut.Decisions, ctx.CandidateDrops)
	}

	// 3. Verify hard execution gate enforceMaxPositions ALSO counts the restarted resting maker intent!
	errExec := at.executeDecisionWithRecord(&kernel.Decision{
		Symbol:           "AVAXUSDT",
		Action:           "open_long",
		Leverage:         5,
		PositionSizeUSD:  150.0,
		StopLoss:         95.0,
		TakeProfit:       112.0,
		DecisionRefPrice: 100.0,
		DecisionStopDist: 5.0,
		Route:            &kernel.RouteSignal{BucketID: store.BucketIDB5OIFlush, ExitMode: store.RouteExitModeP47TimeSL, MakerEntry: false, TimeExitHours: 8},
	}, &store.DecisionAction{})
	if errExec == nil || !strings.Contains(errExec.Error(), "max positions") {
		t.Fatalf("expected enforceMaxPositions hard gate (2/2) to block AVAXUSDT while SOLUSDT maker rests, got: %v", errExec)
	}

	// 4. Advance clock to t0 + 11m (>= 10m timeout) and run 1-minute monitor tick checkPositionDrawdown():
	// With P47ExitMode=false and P47MakerEntry=false, reconcileP47RestingMakerIntents MUST still run,
	// cancel resting order 7777 on the exchange, and mark the intent failed!
	now = t0.Add(11 * time.Minute)
	at.checkPositionDrawdown()

	if ex.cancelOrderCalls != 1 || len(ex.canceledOrderIDs) != 1 || ex.canceledOrderIDs[0] != "7777" {
		t.Fatalf("expected checkPositionDrawdown at t0+11m to cancel resting order 7777 under Multi-Route, got calls=%d ids=%v",
			ex.cancelOrderCalls, ex.canceledOrderIDs)
	}
	rows, _ := st.Lifecycle().ListByTrader("trader-mr", 10)
	var reconciledMaker *store.PositionLifecycle
	for _, r := range rows {
		if r.ID == restingLC.ID {
			reconciledMaker = r
			break
		}
	}
	if reconciledMaker == nil || reconciledMaker.State != store.LifecycleStateFailed {
		t.Fatalf("expected expired resting maker intent marked failed after exchange cancel, got %+v", reconciledMaker)
	}

	// 5. Slot 2 is now free: AVAXUSDT B5 open succeeds and arms 8h per-route TimeExitAt!
	errAfter := at.executeDecisionWithRecord(&kernel.Decision{
		Symbol:           "AVAXUSDT",
		Action:           "open_long",
		Leverage:         5,
		PositionSizeUSD:  150.0,
		StopLoss:         95.0,
		DecisionRefPrice: 100.0,
		DecisionStopDist: 5.0,
		Route:            &kernel.RouteSignal{BucketID: store.BucketIDB5OIFlush, ExitMode: store.RouteExitModeP47TimeSL, MakerEntry: false, TimeExitHours: 8},
	}, &store.DecisionAction{})
	if errAfter != nil {
		t.Fatalf("expected AVAXUSDT open to succeed once expired resting maker slot cleared, got: %v", errAfter)
	}
}
