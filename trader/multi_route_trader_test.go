package trader

import (
	"math"
	"nofx/kernel"
	"nofx/market"
	"nofx/store"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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
