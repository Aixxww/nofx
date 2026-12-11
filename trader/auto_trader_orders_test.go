package trader

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nofx/kernel"
	"nofx/market"
	"nofx/notify"
	"nofx/store"
)

// TestCrossSideAndSameSidePositionExclusivity verifies Gap G-S1 across market
// opens and closes:
//   - existing long  -> open_short rejected (mentions symbol + "long")
//   - existing short -> open_long rejected  (mentions symbol + "short")
//   - same-side opens still rejected (long->open_long, short->open_short)
//   - different symbol opens unaffected
//   - close_long / close_short still allowed
func TestCrossSideAndSameSidePositionExclusivity(t *testing.T) {
	origDispatcher := notify.Default
	notify.Default = notify.NewDispatcher(128)
	defer func() { notify.Default = origDispatcher }()

	origFetch := fetchOrderMarketDataFunc
	defer func() { fetchOrderMarketDataFunc = origFetch }()
	fetchOrderMarketDataFunc = func(symbol, exchange string) (*market.Data, error) {
		return &market.Data{Symbol: symbol, CurrentPrice: 100.0}, nil
	}

	newTraderWithPos := func(t *testing.T, initialPositions []map[string]interface{}) (*AutoTrader, *p47MockExchange) {
		t.Helper()
		ex := newP47MockExchange()
		ex.positions = initialPositions
		cfg := store.GetDefaultStrategyConfig("en")
		cfg.RiskControl.MaxPositions = 3
		cfg.RiskControl.MinPositionSize = 12
		now := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
		at := newP47TestAutoTrader(t, nil, ex, cfg, &now)
		return at, ex
	}

	t.Run("long exists blocks open_short and open_long on same symbol", func(t *testing.T) {
		at, ex := newTraderWithPos(t, []map[string]interface{}{
			{
				"symbol":      "SOLUSDT",
				"side":        "long",
				"entryPrice":  100.0,
				"markPrice":   100.0,
				"positionAmt": 2.0,
				"leverage":    5.0,
			},
		})

		// Opposite-side open_short must be rejected before any order placement.
		err := at.executeDecisionWithRecord(&kernel.Decision{
			Action:          "open_short",
			Symbol:          "SOLUSDT",
			Leverage:        5,
			PositionSizeUSD: 150.0,
			StopLoss:        105.0,
			TakeProfit:      90.0,
		}, &store.DecisionAction{})
		if err == nil {
			t.Fatal("expected open_short on SOLUSDT to be rejected when long exists")
		}
		if !strings.Contains(err.Error(), "SOLUSDT") || !strings.Contains(strings.ToLower(err.Error()), "long") {
			t.Fatalf("expected error to mention symbol SOLUSDT and existing side long, got: %v", err)
		}
		if ex.marketOpenCalls != 0 {
			t.Fatalf("expected 0 marketOpenCalls, got %d", ex.marketOpenCalls)
		}

		// Normalized symbol variant (e.g. lowercase / hyphenated) must also be rejected.
		errNorm := at.executeDecisionWithRecord(&kernel.Decision{
			Action:          "open_short",
			Symbol:          "sol-usdt",
			Leverage:        5,
			PositionSizeUSD: 150.0,
			StopLoss:        105.0,
			TakeProfit:      90.0,
		}, &store.DecisionAction{})
		if errNorm == nil || ex.marketOpenCalls != 0 {
			t.Fatalf("expected normalized same-symbol open_short rejected, got err=%v calls=%d", errNorm, ex.marketOpenCalls)
		}

		// Same-side open_long must still be rejected.
		errSame := at.executeDecisionWithRecord(&kernel.Decision{
			Action:          "open_long",
			Symbol:          "SOLUSDT",
			Leverage:        5,
			PositionSizeUSD: 150.0,
			StopLoss:        95.0,
			TakeProfit:      110.0,
		}, &store.DecisionAction{})
		if errSame == nil {
			t.Fatal("expected same-side open_long on SOLUSDT to be rejected when long exists")
		}
		if !strings.Contains(errSame.Error(), "SOLUSDT") || !strings.Contains(strings.ToLower(errSame.Error()), "long") {
			t.Fatalf("expected same-side error to mention SOLUSDT and long, got: %v", errSame)
		}
		if ex.marketOpenCalls != 0 {
			t.Fatalf("expected 0 marketOpenCalls after rejected opens, got %d", ex.marketOpenCalls)
		}
	})

	t.Run("short exists blocks open_long and open_short on same symbol", func(t *testing.T) {
		at, ex := newTraderWithPos(t, []map[string]interface{}{
			{
				"symbol":      "SOLUSDT",
				"side":        "short",
				"entryPrice":  100.0,
				"markPrice":   100.0,
				"positionAmt": -2.0,
				"leverage":    5.0,
			},
		})

		// Opposite-side open_long must be rejected.
		err := at.executeDecisionWithRecord(&kernel.Decision{
			Action:          "open_long",
			Symbol:          "SOLUSDT",
			Leverage:        5,
			PositionSizeUSD: 150.0,
			StopLoss:        95.0,
			TakeProfit:      110.0,
		}, &store.DecisionAction{})
		if err == nil {
			t.Fatal("expected open_long on SOLUSDT to be rejected when short exists")
		}
		if !strings.Contains(err.Error(), "SOLUSDT") || !strings.Contains(strings.ToLower(err.Error()), "short") {
			t.Fatalf("expected error to mention symbol SOLUSDT and existing side short, got: %v", err)
		}
		if ex.marketOpenCalls != 0 {
			t.Fatalf("expected 0 marketOpenCalls, got %d", ex.marketOpenCalls)
		}

		// Same-side open_short must still be rejected.
		errSame := at.executeDecisionWithRecord(&kernel.Decision{
			Action:          "open_short",
			Symbol:          "SOLUSDT",
			Leverage:        5,
			PositionSizeUSD: 150.0,
			StopLoss:        105.0,
			TakeProfit:      90.0,
		}, &store.DecisionAction{})
		if errSame == nil {
			t.Fatal("expected same-side open_short on SOLUSDT to be rejected when short exists")
		}
		if !strings.Contains(errSame.Error(), "SOLUSDT") || !strings.Contains(strings.ToLower(errSame.Error()), "short") {
			t.Fatalf("expected same-side error to mention SOLUSDT and short, got: %v", errSame)
		}
		if ex.marketOpenCalls != 0 {
			t.Fatalf("expected 0 marketOpenCalls after rejected opens, got %d", ex.marketOpenCalls)
		}
	})

	t.Run("different symbol open is unaffected and close on existing position is allowed", func(t *testing.T) {
		at, ex := newTraderWithPos(t, []map[string]interface{}{
			{
				"symbol":      "SOLUSDT",
				"side":        "long",
				"entryPrice":  100.0,
				"markPrice":   100.0,
				"positionAmt": 2.0,
				"leverage":    5.0,
			},
		})

		// Opening short on ETHUSDT while SOLUSDT is long must succeed.
		var openRec store.DecisionAction
		if err := at.executeDecisionWithRecord(&kernel.Decision{
			Action:          "open_short",
			Symbol:          "ETHUSDT",
			Leverage:        5,
			PositionSizeUSD: 150.0,
			StopLoss:        105.0,
			TakeProfit:      90.0,
		}, &openRec); err != nil {
			t.Fatalf("expected open_short on different symbol ETHUSDT to succeed, got: %v", err)
		}
		if ex.marketOpenCalls != 1 {
			t.Fatalf("expected 1 marketOpenCalls for ETHUSDT, got %d", ex.marketOpenCalls)
		}

		// Closing long on SOLUSDT must succeed.
		var closeLongRec store.DecisionAction
		if err := at.executeDecisionWithRecord(&kernel.Decision{
			Action: "close_long",
			Symbol: "SOLUSDT",
		}, &closeLongRec); err != nil {
			t.Fatalf("expected close_long on SOLUSDT to succeed, got: %v", err)
		}
		if ex.closeCalls != 1 {
			t.Fatalf("expected 1 closeCalls after close_long, got %d", ex.closeCalls)
		}

		// Closing short on a short position must also succeed.
		atShort, exShort := newTraderWithPos(t, []map[string]interface{}{
			{
				"symbol":      "ETHUSDT",
				"side":        "short",
				"entryPrice":  100.0,
				"markPrice":   100.0,
				"positionAmt": -1.5,
				"leverage":    5.0,
			},
		})
		var closeShortRec store.DecisionAction
		if err := atShort.executeDecisionWithRecord(&kernel.Decision{
			Action: "close_short",
			Symbol: "ETHUSDT",
		}, &closeShortRec); err != nil {
			t.Fatalf("expected close_short on ETHUSDT to succeed, got: %v", err)
		}
		if exShort.closeCalls != 1 {
			t.Fatalf("expected 1 closeCalls after close_short, got %d", exShort.closeCalls)
		}
	})
}

// TestP47MakerCrossSidePositionAndPendingIntentExclusivity verifies Gap G-S1 on
// the P47 Post-Only (GTX) maker entry path:
//  1. Existing opposite-side live position blocks P47 maker open (both directions).
//  2. While a P47 Post-Only entry is resting in its poll window (orderMu released,
//     no filled position yet), opposite-side and same-side opens on that symbol
//     (maker, market, and trade throttle) are rejected with symbol + pending side,
//     while opens on a different symbol and closes remain allowed.
//  3. Once an unfilled resting maker entry times out and cancels, the symbol is
//     released for new opens.
//  4. Across a backend restart where a resting maker intent (EntryOrderID != "")
//     remains active within the timeout window, opposing opens on that symbol
//     are still blocked.
func TestP47MakerCrossSidePositionAndPendingIntentExclusivity(t *testing.T) {
	origDispatcher := notify.Default
	notify.Default = notify.NewDispatcher(128)
	defer func() { notify.Default = origDispatcher }()

	origFetch := fetchOrderMarketDataFunc
	defer func() { fetchOrderMarketDataFunc = origFetch }()
	fetchOrderMarketDataFunc = func(symbol, exchange string) (*market.Data, error) {
		return &market.Data{Symbol: symbol, CurrentPrice: 100.0}, nil
	}

	makeMakerCfg := func() store.StrategyConfig {
		cfg := store.GetDefaultStrategyConfig("en")
		cfg.CoinSource.P47H1Enabled = true
		cfg.RiskControl.P47ExitMode = true
		cfg.RiskControl.P47MakerEntry = true
		cfg.RiskControl.P47MakerTimeoutMinutes = 10
		cfg.RiskControl.MaxPositions = 3
		cfg.RiskControl.MinPositionSize = 12
		return cfg
	}

	t.Run("existing opposite-side live position blocks P47 maker open", func(t *testing.T) {
		now := time.Date(2026, 12, 12, 2, 0, 0, 0, time.UTC)
		ex := newP47MockExchange()
		ex.positions = []map[string]interface{}{
			{
				"symbol":      "SOLUSDT",
				"side":        "long",
				"entryPrice":  100.0,
				"markPrice":   100.0,
				"positionAmt": 2.0,
				"leverage":    5.0,
			},
		}
		at := newP47TestAutoTrader(t, nil, ex, makeMakerCfg(), &now)

		err := at.executeDecisionWithRecord(&kernel.Decision{
			Symbol:           "SOLUSDT",
			Action:           "open_short",
			Leverage:         5,
			PositionSizeUSD:  200.0,
			StopLoss:         105.0,
			Confidence:       85,
			DecisionRefPrice: 100.0,
			DecisionStopDist: 5.0,
		}, &store.DecisionAction{})
		if err == nil {
			t.Fatal("expected P47 maker open_short to be rejected when long position exists")
		}
		if !strings.Contains(err.Error(), "SOLUSDT") || !strings.Contains(strings.ToLower(err.Error()), "long") {
			t.Fatalf("expected error to mention SOLUSDT and long, got: %v", err)
		}
		if ex.placePostOnlyCalls != 0 {
			t.Fatalf("expected 0 placePostOnlyCalls, got %d", ex.placePostOnlyCalls)
		}

		// Symmetrically: short position blocks P47 maker open_long.
		ex.positions = []map[string]interface{}{
			{
				"symbol":      "SOLUSDT",
				"side":        "short",
				"entryPrice":  100.0,
				"markPrice":   100.0,
				"positionAmt": -2.0,
				"leverage":    5.0,
			},
		}
		errLong := at.executeDecisionWithRecord(&kernel.Decision{
			Symbol:           "SOLUSDT",
			Action:           "open_long",
			Leverage:         5,
			PositionSizeUSD:  200.0,
			StopLoss:         95.0,
			Confidence:       85,
			DecisionRefPrice: 100.0,
			DecisionStopDist: 5.0,
		}, &store.DecisionAction{})
		if errLong == nil {
			t.Fatal("expected P47 maker open_long to be rejected when short position exists")
		}
		if !strings.Contains(errLong.Error(), "SOLUSDT") || !strings.Contains(strings.ToLower(errLong.Error()), "short") {
			t.Fatalf("expected error to mention SOLUSDT and short, got: %v", errLong)
		}
		if ex.placePostOnlyCalls != 0 {
			t.Fatalf("expected 0 placePostOnlyCalls, got %d", ex.placePostOnlyCalls)
		}
	})

	t.Run("in-flight resting maker entry blocks opposite-side and same-side opens during poll window", func(t *testing.T) {
		now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)
		ex := newP47MockExchange()
		// Existing BTCUSDT position to verify close_long remains unblocked while SOLUSDT maker rests.
		ex.positions = []map[string]interface{}{
			{
				"symbol":      "BTCUSDT",
				"side":        "long",
				"entryPrice":  50000.0,
				"markPrice":   50000.0,
				"positionAmt": 0.01,
				"leverage":    5.0,
			},
		}
		ex.postCancelStatus = map[string]interface{}{
			"orderId": "7001", "symbol": "SOLUSDT", "status": "CANCELED", "executedQty": 0.0, "avgPrice": 0.0,
		}

		at := newP47TestAutoTrader(t, nil, ex, makeMakerCfg(), &now)

		checkedDuringSleep := false
		at.p47SleepFunc = func(d time.Duration) bool {
			if !checkedDuringSleep {
				checkedDuringSleep = true

				// 1. Opposite-side maker open_short on SOLUSDT must be rejected while open_long is resting.
				oppMakerErr := at.executeDecisionWithRecord(&kernel.Decision{
					Symbol:           "SOLUSDT",
					Action:           "open_short",
					Leverage:         5,
					PositionSizeUSD:  200.0,
					StopLoss:         105.0,
					Confidence:       85,
					DecisionRefPrice: 100.0,
					DecisionStopDist: 5.0,
				}, &store.DecisionAction{})
				if oppMakerErr == nil {
					t.Error("expected opposite-side P47 maker open_short on SOLUSDT to be rejected while open_long maker rests")
				} else if !strings.Contains(oppMakerErr.Error(), "SOLUSDT") || !strings.Contains(strings.ToLower(oppMakerErr.Error()), "long") {
					t.Errorf("expected maker conflict error to mention SOLUSDT and pending long side, got: %v", oppMakerErr)
				}

				// 1b. Same-side maker open_long on SOLUSDT must also be rejected while open_long is resting.
				sameMakerErr := at.executeDecisionWithRecord(&kernel.Decision{
					Symbol:           "SOLUSDT",
					Action:           "open_long",
					Leverage:         5,
					PositionSizeUSD:  200.0,
					StopLoss:         95.0,
					Confidence:       85,
					DecisionRefPrice: 100.0,
					DecisionStopDist: 5.0,
				}, &store.DecisionAction{})
				if sameMakerErr == nil || !strings.Contains(sameMakerErr.Error(), "SOLUSDT") || !strings.Contains(strings.ToLower(sameMakerErr.Error()), "long") {
					t.Errorf("expected same-side P47 maker open_long on SOLUSDT rejected while open_long maker rests, got: %v", sameMakerErr)
				}

				// 2. Direct market open_short on SOLUSDT must also be rejected while open_long maker rests.
				at.orderMu.Lock()
				oppMktErr := at.executeOpenShortWithRecord(&kernel.Decision{
					Symbol:          "SOLUSDT",
					Action:          "open_short",
					Leverage:        5,
					PositionSizeUSD: 150.0,
					StopLoss:        105.0,
					TakeProfit:      90.0,
				}, &store.DecisionAction{})
				at.orderMu.Unlock()
				if oppMktErr == nil || !strings.Contains(oppMktErr.Error(), "SOLUSDT") || !strings.Contains(strings.ToLower(oppMktErr.Error()), "long") {
					t.Errorf("expected market open_short on SOLUSDT rejected by pending long maker intent, got: %v", oppMktErr)
				}

				// 3. Trade throttle also surfaces the pending maker intent block.
				if reason := at.tradeThrottleReason(kernel.Decision{Symbol: "SOLUSDT", Action: "open_short"}, &kernel.Context{}); !strings.Contains(reason, "SOLUSDT") || !strings.Contains(reason, "long") {
					t.Errorf("expected tradeThrottleReason to report pending long maker intent on SOLUSDT, got %q", reason)
				}

				// 4. Close on an open position (BTCUSDT) must NOT be blocked while SOLUSDT maker rests.
				if closeErr := at.executeDecisionWithRecord(&kernel.Decision{
					Symbol: "BTCUSDT",
					Action: "close_long",
				}, &store.DecisionAction{}); closeErr != nil {
					t.Errorf("expected close_long on BTCUSDT to succeed while SOLUSDT maker rests, got: %v", closeErr)
				}

				// 5. Market open on a DIFFERENT symbol (ETHUSDT) must NOT be blocked while SOLUSDT maker rests.
				at.orderMu.Lock()
				diffSymErr := at.executeOpenShortWithRecord(&kernel.Decision{
					Symbol:           "ETHUSDT",
					Action:           "open_short",
					Leverage:         5,
					PositionSizeUSD:  150.0,
					StopLoss:         105.0,
					TakeProfit:       90.0,
					DecisionRefPrice: 100.0,
					DecisionStopDist: 5.0,
				}, &store.DecisionAction{})
				at.orderMu.Unlock()
				if diffSymErr != nil {
					t.Errorf("expected open_short on different symbol ETHUSDT to succeed while SOLUSDT maker rests, got: %v", diffSymErr)
				}
			}
			now = now.Add(d)
			return true
		}

		// Launch resting open_long maker order on SOLUSDT; it will time out unfilled and cancel.
		err := at.executeDecisionWithRecord(&kernel.Decision{
			Symbol:           "SOLUSDT",
			Action:           "open_long",
			Leverage:         5,
			PositionSizeUSD:  200.0,
			StopLoss:         95.0,
			Confidence:       85,
			DecisionRefPrice: 100.0,
			DecisionStopDist: 5.0,
		}, &store.DecisionAction{})
		if !IsMakerEntryAbandoned(err) {
			t.Fatalf("expected initial SOLUSDT maker order to time out and abandon cleanly, got: %v", err)
		}
		if !checkedDuringSleep {
			t.Fatal("expected poll sleep hook to execute conflict assertions")
		}
		// Only the initial SOLUSDT post-only order should have been submitted to the exchange.
		if ex.placePostOnlyCalls != 1 {
			t.Fatalf("expected exactly 1 PlacePostOnlyOrder call (conflicting SOLUSDT maker open blocked pre-submit), got %d", ex.placePostOnlyCalls)
		}

		// After timeout cancellation, SOLUSDT is free: opposite-side open_short can now submit!
		ex.pollResponses = []map[string]interface{}{
			{"orderId": "7001", "symbol": "SOLUSDT", "status": "FILLED", "executedQty": 2.0, "avgPrice": 100.0},
		}
		ex.cancelOrderCalls = 0 // reset mock post-cancel branch
		if errAfter := at.executeDecisionWithRecord(&kernel.Decision{
			Symbol:           "SOLUSDT",
			Action:           "open_short",
			Leverage:         5,
			PositionSizeUSD:  200.0,
			StopLoss:         105.0,
			Confidence:       85,
			DecisionRefPrice: 100.0,
			DecisionStopDist: 5.0,
		}, &store.DecisionAction{}); errAfter != nil {
			t.Fatalf("expected SOLUSDT open_short to succeed after prior unfilled maker order cancelled, got: %v", errAfter)
		}
		if ex.placePostOnlyCalls != 2 {
			t.Fatalf("expected 2nd PlacePostOnlyOrder call after prior maker order cleared, got %d", ex.placePostOnlyCalls)
		}
	})

	t.Run("persisted resting maker intent across restart blocks opposing open until reconciled", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC)
		now := t0
		st, err := store.New(filepath.Join(t.TempDir(), "gs1_restart_maker.db"))
		if err != nil {
			t.Fatalf("create store: %v", err)
		}
		defer st.Close()

		// Persist a resting P47 SHORT maker intent (submitted 2m ago, still NEW on exchange within 10m timeout).
		lc := &store.PositionLifecycle{
			TraderID:          "trader-p47",
			ExchangeID:        "ex-p47",
			ExchangeType:      "binance",
			Symbol:            "SOLUSDT",
			Side:              "SHORT",
			PlannedEntryPrice: 100.0,
			PlannedQuantity:   2.0,
			Leverage:          5,
			StopLoss:          105.0,
			ExitMode:          store.LifecycleExitModeP47,
			EntryOrderID:      "7777",
		}
		if err := st.Lifecycle().CreateIntent(lc); err != nil {
			t.Fatalf("CreateIntent: %v", err)
		}
		if err := st.GormDB().Model(&store.PositionLifecycle{}).Where("id = ?", lc.ID).Update("created_at", t0).Error; err != nil {
			t.Fatalf("stamp created_at: %v", err)
		}

		// Fresh AutoTrader after restart (inFlightP47MakerSymbols is empty, live positions empty).
		now = t0.Add(2 * time.Minute)
		ex := newP47MockExchange()
		atRestarted := newP47TestAutoTrader(t, st, ex, makeMakerCfg(), &now)
		atRestarted.startLifecycleSync() // age 2m < 10m timeout & status NEW -> left resting

		// Opposite-side open_long on SOLUSDT must be blocked by the persisted resting SHORT maker intent!
		errOpen := atRestarted.executeDecisionWithRecord(&kernel.Decision{
			Symbol:           "SOLUSDT",
			Action:           "open_long",
			Leverage:         5,
			PositionSizeUSD:  200.0,
			StopLoss:         95.0,
			Confidence:       85,
			DecisionRefPrice: 100.0,
			DecisionStopDist: 5.0,
		}, &store.DecisionAction{})
		if errOpen == nil {
			t.Fatal("expected open_long on SOLUSDT to be blocked by persisted resting SHORT maker intent after restart")
		}
		if !strings.Contains(errOpen.Error(), "SOLUSDT") || !strings.Contains(strings.ToLower(errOpen.Error()), "short") {
			t.Fatalf("expected error to mention SOLUSDT and pending short maker intent, got: %v", errOpen)
		}
		if ex.placePostOnlyCalls != 0 {
			t.Fatalf("expected 0 placePostOnlyCalls when blocked by persisted resting maker intent, got %d", ex.placePostOnlyCalls)
		}
	})
}
