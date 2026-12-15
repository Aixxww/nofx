package trader

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adshao/go-binance/v2/common"
	"github.com/sirupsen/logrus"

	"nofx/kernel"
	"nofx/logger"
	"nofx/market"
	"nofx/notify"
	"nofx/store"
	tradertypes "nofx/trader/types"
)

type watchdogLogHook struct {
	mu      sync.Mutex
	entries []string
}

func (h *watchdogLogHook) Levels() []logrus.Level {
	return []logrus.Level{logrus.ErrorLevel, logrus.WarnLevel, logrus.InfoLevel}
}

func (h *watchdogLogHook) Fire(entry *logrus.Entry) error {
	h.mu.Lock()
	h.entries = append(h.entries, entry.Message)
	h.mu.Unlock()
	return nil
}

func (h *watchdogLogHook) countContaining(sub string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, msg := range h.entries {
		if strings.Contains(msg, sub) {
			n++
		}
	}
	return n
}

// watchdogMockExchange implements Trader + EntryClientOrderTrader +
// PostOnlyEntryTrader + PostOnlyClientOrderTrader + ClientIDOrderLookupTrader +
// SizedStopLossTrader for end-to-end timeout-recovery and SL-watchdog tests.
type watchdogMockExchange struct {
	*p47MockExchange

	openSubmitErr       error
	postOnlySubmitErr   error
	acceptDespiteErr    bool
	ordersByClientID    map[string]map[string]interface{}
	lastOpenClientID    string
	lastMakerClientID   string
	lookupByClientCalls int

	setSLErr            error
	setTPErr            error
	closeErr            error
	strictReduceOnlyQty bool
	onAfterSetSL        func()
}

func newWatchdogMockExchange() *watchdogMockExchange {
	return &watchdogMockExchange{
		p47MockExchange:  newP47MockExchange(),
		ordersByClientID: make(map[string]map[string]interface{}),
	}
}

func (w *watchdogMockExchange) OpenLongWithClientID(symbol string, quantity float64, leverage int, clientID string) (map[string]interface{}, error) {
	w.mu.Lock()
	w.marketOpenCalls++
	w.lastOpenClientID = clientID
	submitErr := w.openSubmitErr
	accept := w.acceptDespiteErr
	price := w.marketPrice
	if submitErr == nil || accept {
		w.positions = append(w.positions, map[string]interface{}{
			"symbol":      symbol,
			"side":        "long",
			"entryPrice":  price,
			"markPrice":   price,
			"positionAmt": quantity,
			"leverage":    float64(leverage),
		})
		ord := map[string]interface{}{
			"orderId":       int64(9101),
			"clientOrderId": clientID,
			"symbol":        symbol,
			"status":        "FILLED",
			"avgPrice":      price,
			"executedQty":   quantity,
			"origQty":       quantity,
			"price":         price,
			"side":          "BUY",
			"positionSide":  "LONG",
			"type":          "MARKET",
		}
		if clientID != "" {
			w.ordersByClientID[symbol+"|"+clientID] = ord
		}
		if submitErr == nil {
			w.mu.Unlock()
			return ord, nil
		}
	}
	w.mu.Unlock()
	return nil, submitErr
}

func (w *watchdogMockExchange) OpenShortWithClientID(symbol string, quantity float64, leverage int, clientID string) (map[string]interface{}, error) {
	w.mu.Lock()
	w.marketOpenCalls++
	w.lastOpenClientID = clientID
	submitErr := w.openSubmitErr
	accept := w.acceptDespiteErr
	price := w.marketPrice
	if submitErr == nil || accept {
		w.positions = append(w.positions, map[string]interface{}{
			"symbol":      symbol,
			"side":        "short",
			"entryPrice":  price,
			"markPrice":   price,
			"positionAmt": -quantity,
			"leverage":    float64(leverage),
		})
		ord := map[string]interface{}{
			"orderId":       int64(9102),
			"clientOrderId": clientID,
			"symbol":        symbol,
			"status":        "FILLED",
			"avgPrice":      price,
			"executedQty":   quantity,
			"origQty":       quantity,
			"price":         price,
			"side":          "SELL",
			"positionSide":  "SHORT",
			"type":          "MARKET",
		}
		if clientID != "" {
			w.ordersByClientID[symbol+"|"+clientID] = ord
		}
		if submitErr == nil {
			w.mu.Unlock()
			return ord, nil
		}
	}
	w.mu.Unlock()
	return nil, submitErr
}

func (w *watchdogMockExchange) PlacePostOnlyOrderWithClientID(symbol, side, positionSide string, price, quantity float64, leverage int, clientID string) (*tradertypes.PostOnlyOrderResult, error) {
	w.mu.Lock()
	w.placePostOnlyCalls++
	w.lastMakerClientID = clientID
	submitErr := w.postOnlySubmitErr
	accept := w.acceptDespiteErr
	if submitErr == nil || accept {
		ord := map[string]interface{}{
			"orderId":       int64(9201),
			"clientOrderId": clientID,
			"symbol":        symbol,
			"status":        "NEW",
			"avgPrice":      0.0,
			"executedQty":   0.0,
			"origQty":       quantity,
			"price":         price,
			"side":          side,
			"positionSide":  positionSide,
			"type":          "LIMIT",
		}
		if clientID != "" {
			w.ordersByClientID[symbol+"|"+clientID] = ord
		}
		if submitErr == nil {
			w.mu.Unlock()
			return &tradertypes.PostOnlyOrderResult{
				OrderID:      "9201",
				Symbol:       symbol,
				Side:         side,
				PositionSide: positionSide,
				Price:        price,
				Quantity:     quantity,
				Status:       "NEW",
			}, nil
		}
	}
	w.mu.Unlock()
	return nil, submitErr
}

func (w *watchdogMockExchange) GetOrderByClientID(symbol, clientID string) (map[string]interface{}, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lookupByClientCalls++
	if ord, ok := w.ordersByClientID[symbol+"|"+clientID]; ok {
		cp := make(map[string]interface{}, len(ord))
		for k, v := range ord {
			cp[k] = v
		}
		return cp, nil
	}
	return nil, errors.New("-2013 Order does not exist")
}

func (w *watchdogMockExchange) SetStopLoss(symbol string, positionSide string, quantity, stopPrice float64) error {
	w.mu.Lock()
	w.legacySLCalls++
	if w.setSLErr != nil {
		err := w.setSLErr
		w.mu.Unlock()
		return err
	}
	w.nextAlgoID++
	id := fmt.Sprintf("%d", w.nextAlgoID)
	w.openOrders = append(w.openOrders, tradertypes.OpenOrder{
		OrderID:      id,
		Symbol:       symbol,
		PositionSide: strings.ToUpper(positionSide),
		Type:         "STOP_MARKET",
		StopPrice:    stopPrice,
		Quantity:     quantity,
		Status:       "NEW",
	})
	hook := w.onAfterSetSL
	w.mu.Unlock()
	if hook != nil {
		hook()
	}
	return nil
}

func (w *watchdogMockExchange) SetTakeProfit(symbol string, positionSide string, quantity, takeProfitPrice float64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.setTPCalls++
	if w.setTPErr != nil {
		return w.setTPErr
	}
	w.nextAlgoID++
	id := fmt.Sprintf("%d", w.nextAlgoID)
	w.openOrders = append(w.openOrders, tradertypes.OpenOrder{
		OrderID:      id,
		Symbol:       symbol,
		PositionSide: strings.ToUpper(positionSide),
		Type:         "TAKE_PROFIT_MARKET",
		StopPrice:    takeProfitPrice,
		Quantity:     quantity,
		Status:       "NEW",
	})
	return nil
}

func (w *watchdogMockExchange) CloseLong(symbol string, quantity float64) (map[string]interface{}, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closeCalls++
	w.closeQtys = append(w.closeQtys, quantity)
	if w.closeErr != nil {
		return nil, w.closeErr
	}
	liveIdx := -1
	liveQty := 0.0
	for i, p := range w.positions {
		if p["symbol"] == symbol && strings.EqualFold(fmt.Sprint(p["side"]), "long") {
			liveIdx = i
			liveQty, _ = p["positionAmt"].(float64)
			break
		}
	}
	if quantity == 0 {
		if liveIdx < 0 || liveQty <= 0 {
			return nil, fmt.Errorf("no long position found for %s", symbol)
		}
		quantity = liveQty
	} else if w.strictReduceOnlyQty && (liveIdx < 0 || quantity > liveQty+1e-9) {
		return nil, &common.APIError{Code: -2022, Message: "ReduceOnly Order is rejected."}
	}
	if liveIdx >= 0 {
		rem := liveQty - quantity
		if rem <= 1e-9 {
			w.positions = append(w.positions[:liveIdx], w.positions[liveIdx+1:]...)
		} else {
			w.positions[liveIdx]["positionAmt"] = rem
		}
	}
	return map[string]interface{}{"orderId": int64(2001), "symbol": symbol, "status": "FILLED"}, nil
}

func newWatchdogTestAutoTrader(t *testing.T, st *store.Store, ex Trader, cfg store.StrategyConfig, nowPtr *time.Time) *AutoTrader {
	t.Helper()
	if st == nil {
		var err error
		st, err = store.New(filepath.Join(t.TempDir(), "watchdog.db"))
		if err != nil {
			t.Fatalf("create store: %v", err)
		}
		t.Cleanup(func() { st.Close() })
	}
	at := &AutoTrader{
		id:                    "trader-watchdog",
		name:                  "Watchdog Test Trader",
		exchangeID:            "ex-watchdog",
		exchange:              "binance",
		config:                AutoTraderConfig{ID: "trader-watchdog", Name: "Watchdog Test Trader", StrategyConfig: &cfg},
		trader:                ex,
		store:                 st,
		strategyEngine:        kernel.NewStrategyEngine(&cfg),
		positionFirstSeenTime: make(map[string]int64),
		peakPnLCache:          make(map[string]float64),
		lastClosedAt:          make(map[string]time.Time),
		p47PollInterval:       2 * time.Minute,
	}
	at.p47NowFunc = func() time.Time { return *nowPtr }
	at.p47SleepFunc = func(d time.Duration) bool {
		*nowPtr = nowPtr.Add(d)
		return true
	}
	return at
}

func TestOpenTimeoutReconcilesByClientOrderIDAndPlacesSL(t *testing.T) {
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

	t.Run("market_open_timeout_recovers_by_client_id_and_confirms_sl", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
		ex := newWatchdogMockExchange()
		ex.openSubmitErr = fmt.Errorf("post /fapi/v1/order: %w", context.DeadlineExceeded)
		ex.acceptDespiteErr = true

		cfg := store.GetDefaultStrategyConfig("en")
		cfg.RiskControl.MaxPositions = 3
		cfg.RiskControl.MinPositionSize = 12
		at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

		var rec store.DecisionAction
		err := at.executeDecisionWithRecord(&kernel.Decision{
			Symbol:          "SOLUSDT",
			Action:          "open_long",
			Leverage:        5,
			PositionSizeUSD: 200.0,
			StopLoss:        95.0,
			TakeProfit:      112.0,
		}, &rec)
		if err != nil {
			t.Fatalf("expected ambiguous timeout on accepted OpenLong to recover cleanly via GetOrderByClientID, got err: %v", err)
		}
		if ex.lookupByClientCalls != 1 {
			t.Fatalf("lookupByClientCalls = %d, want 1", ex.lookupByClientCalls)
		}
		if !strings.HasPrefix(ex.lastOpenClientID, "nflc") || len(ex.lastOpenClientID) > 32 {
			t.Fatalf("unexpected deterministic clientOrderId %q (len=%d)", ex.lastOpenClientID, len(ex.lastOpenClientID))
		}
		if rec.OrderID != 9101 {
			t.Fatalf("actionRecord.OrderID = %d, want recovered 9101", rec.OrderID)
		}
		if ex.legacySLCalls != 1 || ex.setTPCalls != 1 {
			t.Fatalf("expected mandatory SL and TP placed after timeout recovery, got SL=%d TP=%d", ex.legacySLCalls, ex.setTPCalls)
		}

		rows, err := at.store.Lifecycle().ListByTrader(at.id, 10)
		if err != nil || len(rows) != 1 {
			t.Fatalf("expected 1 lifecycle row, got %d (err=%v)", len(rows), err)
		}
		lc := rows[0]
		if lc.State == store.LifecycleStateFailed {
			t.Fatalf("recovered intent must NOT be marked failed: %+v", lc)
		}
		if lc.EntryClientID != ex.lastOpenClientID {
			t.Fatalf("persisted EntryClientID = %q, want %q", lc.EntryClientID, ex.lastOpenClientID)
		}
		if !lc.StopConfirmed {
			t.Fatalf("expected StopConfirmed=true after SetStopLoss succeeded, got false")
		}
	})

	t.Run("post_only_maker_timeout_recovers_into_polling_and_places_sized_sl", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 10, 30, 0, 0, time.UTC)
		ex := newWatchdogMockExchange()
		ex.postOnlySubmitErr = fmt.Errorf("post /fapi/v1/order: %w", context.DeadlineExceeded)
		ex.acceptDespiteErr = true
		ex.pollResponses = []map[string]interface{}{
			{"orderId": "9201", "symbol": "ETHUSDT", "status": "FILLED", "executedQty": 2.0, "avgPrice": 100.0},
		}

		cfg := store.GetDefaultStrategyConfig("en")
		cfg.CoinSource.P47H1Enabled = true
		cfg.RiskControl.P47ExitMode = true
		cfg.RiskControl.P47MakerEntry = true
		cfg.RiskControl.P47MakerTimeoutMinutes = 10
		at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

		var rec store.DecisionAction
		err := at.executeDecisionWithRecord(&kernel.Decision{
			Symbol:           "ETHUSDT",
			Action:           "open_long",
			Leverage:         5,
			PositionSizeUSD:  200.0,
			StopLoss:         95.0,
			Confidence:       85,
			DecisionRefPrice: 100.0,
			DecisionStopDist: 5.0,
		}, &rec)
		if err != nil {
			t.Fatalf("expected post-only submit timeout to recover into maker polling and fill, got err: %v", err)
		}
		if ex.lookupByClientCalls != 1 {
			t.Fatalf("lookupByClientCalls = %d, want 1", ex.lookupByClientCalls)
		}
		if ex.sizedSLCalls != 1 {
			t.Fatalf("expected 1 sized SL placed after maker fill, got %d", ex.sizedSLCalls)
		}
		lc, err := at.store.Lifecycle().OpenBySymbolSide(at.id, "ETHUSDT", "LONG")
		if err != nil || lc == nil {
			t.Fatalf("expected open ETHUSDT lifecycle, got lc=%v err=%v", lc, err)
		}
		if lc.EntryClientID != ex.lastMakerClientID || lc.EntryOrderID != "9201" || !lc.StopConfirmed {
			t.Fatalf("unexpected recovered maker lifecycle: %+v", lc)
		}
	})

	t.Run("deterministic_binance_2019_rejection_skips_lookup_and_fails_intent", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
		ex := newWatchdogMockExchange()
		ex.openSubmitErr = &common.APIError{Code: -2019, Message: "Margin is insufficient."}
		ex.acceptDespiteErr = false

		cfg := store.GetDefaultStrategyConfig("en")
		cfg.RiskControl.MaxPositions = 3
		cfg.RiskControl.MinPositionSize = 12
		at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

		err := at.executeDecisionWithRecord(&kernel.Decision{
			Symbol:          "BTCUSDT",
			Action:          "open_long",
			Leverage:        5,
			PositionSizeUSD: 200.0,
			StopLoss:        95.0,
			TakeProfit:      112.0,
		}, &store.DecisionAction{})
		if err == nil {
			t.Fatal("expected deterministic -2019 margin rejection to fail")
		}
		if ex.lookupByClientCalls != 0 {
			t.Fatalf("deterministic -2019 rejection must NOT call GetOrderByClientID, got %d calls", ex.lookupByClientCalls)
		}
		rows, _ := at.store.Lifecycle().ListByTrader(at.id, 10)
		if len(rows) != 1 || rows[0].State != store.LifecycleStateFailed {
			t.Fatalf("expected failed lifecycle intent after -2019, got %+v", rows)
		}
	})
}

func TestStage0CrashAndStagnationDoubleFaultHealOnNextMonitorTick(t *testing.T) {
	origDispatcher := notify.Default
	testDispatcher := notify.NewDispatcher(128)
	notify.Default = testDispatcher
	t.Cleanup(func() {
		testDispatcher.Shutdown(5 * time.Second)
		notify.Default = origDispatcher
	})

	t.Run("stage0_crash_between_open_and_set_stop_loss_restores_sl_or_closes_if_breached", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
		ex := newWatchdogMockExchange()
		ex.positions = []map[string]interface{}{
			{
				"symbol":      "SOLUSDT",
				"side":        "long",
				"entryPrice":  100.0,
				"markPrice":   98.5, // above SL=95.0 -> restore SL
				"positionAmt": 2.0,
				"leverage":    5.0,
			},
			{
				"symbol":      "AVAXUSDT",
				"side":        "long",
				"entryPrice":  50.0,
				"markPrice":   46.5, // already breached SL=47.5 -> emergency close!
				"positionAmt": 4.0,
				"leverage":    5.0,
			},
		}

		cfg := store.GetDefaultStrategyConfig("en")
		cfg.RiskControl.ProtectorMode = "live"
		cfg.RiskControl.ProtectorTriggerR = 1.0
		cfg.RiskControl.ProtectorPartialRatio = 0.5
		at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

		// Simulate process crash right after OpenLong filled and reconciled, BEFORE SetStopLoss ran
		// (ProtectorStage == 0, StopConfirmed == false, openOrders == nil).
		lcSafe := &store.PositionLifecycle{
			TraderID: at.id, ExchangeID: at.exchangeID, ExchangeType: "binance",
			Symbol: "SOLUSDT", Side: "LONG", PlannedEntryPrice: 100.0, PlannedQuantity: 2.0,
			Leverage: 5, StopLoss: 95.0, TakeProfit: 112.0,
		}
		if err := at.store.Lifecycle().CreateIntent(lcSafe); err != nil {
			t.Fatalf("CreateIntent SOLUSDT: %v", err)
		}
		_ = at.store.Lifecycle().MarkFilled(lcSafe.ID, 1, 100.0, 2.0, now.Add(-time.Minute).UnixMilli(), "ord-sol")

		lcBreached := &store.PositionLifecycle{
			TraderID: at.id, ExchangeID: at.exchangeID, ExchangeType: "binance",
			Symbol: "AVAXUSDT", Side: "LONG", PlannedEntryPrice: 50.0, PlannedQuantity: 4.0,
			Leverage: 5, StopLoss: 47.5, TakeProfit: 56.0,
		}
		if err := at.store.Lifecycle().CreateIntent(lcBreached); err != nil {
			t.Fatalf("CreateIntent AVAXUSDT: %v", err)
		}
		_ = at.store.Lifecycle().MarkFilled(lcBreached.ID, 2, 50.0, 4.0, now.Add(-time.Minute).UnixMilli(), "ord-avax")

		at.checkPositionDrawdown()

		// SOLUSDT (mark 98.5 > SL 95.0): watchdog must restore SL @ 95.0 and mark StopConfirmed=true!
		if ex.legacySLCalls != 1 {
			t.Fatalf("expected 1 SL restoration for unbreached Stage-0 SOLUSDT, got %d", ex.legacySLCalls)
		}
		lcSafeAfter, _ := at.store.Lifecycle().OpenBySymbolSide(at.id, "SOLUSDT", "LONG")
		if lcSafeAfter == nil || !lcSafeAfter.StopConfirmed {
			t.Fatalf("expected SOLUSDT StopConfirmed=true after watchdog heal, got %+v", lcSafeAfter)
		}

		// AVAXUSDT (mark 46.5 <= SL 47.5): watchdog must emergency-close at market instead of placing invalid SL!
		if ex.closeCalls != 1 {
			t.Fatalf("expected 1 emergency close for breached Stage-0 AVAXUSDT, got %d", ex.closeCalls)
		}

		// Tick 2: SOLUSDT is now StopConfirmed=true -> zero duplicate SetStopLoss calls!
		now = now.Add(time.Minute)
		at.checkPositionDrawdown()
		if ex.legacySLCalls != 1 {
			t.Fatalf("expected 0 duplicate SetStopLoss calls on subsequent tick, got %d", ex.legacySLCalls)
		}
	})

	t.Run("stagnation_double_fault_flips_stop_confirmed_false_and_heals_even_when_price_bounces", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
		ex := newWatchdogMockExchange()
		ex.positions = []map[string]interface{}{
			{
				"symbol":      "ETHUSDT",
				"side":        "long",
				"entryPrice":  100.0,
				"markPrice":   100.2, // +0.04R (< 0.25R stagnation cur_max_r)
				"positionAmt": 1.0,
				"leverage":    5.0,
			},
		}
		ex.marketPrice = 100.2

		cfg := store.GetDefaultStrategyConfig("en")
		cfg.RiskControl.ProtectorMode = "live"
		cfg.RiskControl.ProtectorTriggerR = 1.0
		cfg.RiskControl.ProtectorPartialRatio = 0.5
		cfg.RiskControl.StagnationMode = "live"
		cfg.RiskControl.StagnationHoldMinutes = 60
		cfg.RiskControl.StagnationPeakMaxR = 0.80
		cfg.RiskControl.StagnationCurMaxR = 0.25
		cfg.RiskControl.StagnationFloorR = -0.40 // floor stop = 98.0 (1R = 5.0)
		at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

		// Seed healthy Stage-0 open position held 120m with working SL @ 95.0 and StopConfirmed=true.
		lc := &store.PositionLifecycle{
			TraderID: at.id, ExchangeID: at.exchangeID, ExchangeType: "binance",
			Symbol: "ETHUSDT", Side: "LONG", PlannedEntryPrice: 100.0, PlannedQuantity: 1.0,
			Leverage: 5, StopLoss: 95.0, TakeProfit: 112.0,
		}
		if err := at.store.Lifecycle().CreateIntent(lc); err != nil {
			t.Fatalf("CreateIntent: %v", err)
		}
		// Place initial working SL on exchange and confirm it.
		if err := ex.SetStopLoss("ETHUSDT", "LONG", 1.0, 95.0); err != nil {
			t.Fatalf("seed initial SL: %v", err)
		}
		_ = at.store.Lifecycle().MarkFilled(lc.ID, 10, 100.0, 1.0, time.Now().Add(-120*time.Minute).UnixMilli(), "ord-eth")
		_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, true)
		_ = at.store.Lifecycle().UpdatePeak(lc.ID, 2.5, 0.5, 101.0) // +0.20R peak (< 0.80R)

		// Inject double fault during stagnation stop replacement:
		// CancelStopLossOrdersForSide succeeds (stripping the 95.0 SL!), SetStopLoss fails, AND CloseLong fails!
		ex.setSLErr = errors.New("502 Bad Gateway during floor stop placement")
		ex.closeErr = errors.New("502 Bad Gateway during emergency close")
		slCallsBeforeFault := ex.legacySLCalls

		at.checkPositionDrawdown()

		if len(ex.openOrders) != 0 {
			t.Fatalf("expected stagnation cancel to have stripped initial SL, openOrders=%+v", ex.openOrders)
		}
		lcAfterFault, _ := at.store.Lifecycle().OpenBySymbolSide(at.id, "ETHUSDT", "LONG")
		if lcAfterFault == nil || lcAfterFault.StopConfirmed {
			t.Fatalf("expected StopConfirmed=false immediately after replaceProtectorStop removed stop, got %+v", lcAfterFault)
		}

		// Next 1-minute monitor tick: exchange recovers, AND markPrice bounces to 101.75 (+0.35R):
		//   - curR = +0.35R >= 0.25R -> evaluateStagnation returns Fires=false!
		//   - peakR = +0.35R < 1.00R -> evaluateProtector returns Triggered=false!
		// Without the universal StopConfirmed=false watchdog, ETHUSDT would stay permanently naked.
		ex.setSLErr = nil
		ex.closeErr = nil
		ex.positions[0]["markPrice"] = 101.75
		ex.marketPrice = 101.75
		slCallsBeforeHeal := ex.legacySLCalls
		_ = slCallsBeforeFault

		at.checkPositionDrawdown()

		if ex.legacySLCalls != slCallsBeforeHeal+1 {
			t.Fatalf("expected universal StopConfirmed watchdog to restore SL on next tick even at +0.35R, slCalls=%d (before=%d)",
				ex.legacySLCalls, slCallsBeforeHeal)
		}
		if len(ex.openOrders) != 1 || math.Abs(ex.openOrders[0].StopPrice-95.0) > 1e-9 {
			t.Fatalf("expected restored STOP_MARKET @ 95.0 on exchange, got %+v", ex.openOrders)
		}
		lcHealed, _ := at.store.Lifecycle().OpenBySymbolSide(at.id, "ETHUSDT", "LONG")
		if lcHealed == nil || !lcHealed.StopConfirmed {
			t.Fatalf("expected StopConfirmed=true after watchdog heal, got %+v", lcHealed)
		}
	})

	t.Run("naked_adopted_position_logs_deduplicated_critical_alert_without_auto_closing", func(t *testing.T) {
		hook := &watchdogLogHook{}
		origHooks := make(logrus.LevelHooks)
		for k, v := range logger.Log.Hooks {
			origHooks[k] = append([]logrus.Hook(nil), v...)
		}
		logger.Log.AddHook(hook)
		t.Cleanup(func() {
			logger.Log.ReplaceHooks(origHooks)
		})

		now := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
		ex := newWatchdogMockExchange()
		ex.positions = []map[string]interface{}{
			{
				"symbol":      "XRPUSDT",
				"side":        "long",
				"entryPrice":  2.0,
				"markPrice":   1.95,
				"positionAmt": 100.0,
				"leverage":    3.0,
			},
		}
		cfg := store.GetDefaultStrategyConfig("en")
		at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

		// Tick 1 & Tick 2: syncLifecycles adopts manual XRPUSDT position (Origin="adopted", StopLoss=0).
		at.checkPositionDrawdown()
		at.checkPositionDrawdown()

		if ex.closeCalls != 0 || ex.legacySLCalls != 0 || ex.sizedSLCalls != 0 {
			t.Fatalf("manual/adopted position must NEVER be auto-closed or mutated by default: close=%d sl=%d sizedSL=%d",
				ex.closeCalls, ex.legacySLCalls, ex.sizedSLCalls)
		}
		if got := hook.countContaining("[CRITICAL][NAKED-ADOPTED-POSITION]"); got != 1 {
			t.Fatalf("expected deduplicated [CRITICAL][NAKED-ADOPTED-POSITION] logged once across 2 ticks, got %d", got)
		}
	})
}

func TestCloseUnprotectedPositionAfterPartialSLFillClosesRemainingLiveQty(t *testing.T) {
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

	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	ex := newWatchdogMockExchange()
	ex.strictReduceOnlyQty = true // rejects any CloseLong(qty > liveRemainingQty) with Binance -2022!
	ex.setTPErr = errors.New("algo order service unavailable for TP")

	// Open 10.0 SOL ($1000 @ $100). Immediately after SetStopLoss succeeds and BEFORE SetTakeProfit fails,
	// simulate a fast wick partially filling 4.0 SOL against the stop, leaving only 6.0 SOL live!
	ex.onAfterSetSL = func() {
		ex.mu.Lock()
		if len(ex.positions) > 0 {
			ex.positions[0]["positionAmt"] = 6.0
		}
		ex.mu.Unlock()
	}

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.MaxPositions = 3
	cfg.RiskControl.MinPositionSize = 12
	cfg.RiskControl.AltcoinMaxPositionValueRatio = 2.0
	at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

	err := at.executeDecisionWithRecord(&kernel.Decision{
		Symbol:          "SOLUSDT",
		Action:          "open_long",
		Leverage:        5,
		PositionSizeUSD: 1000.0, // planned qty = 10.0 SOL
		StopLoss:        95.0,
		TakeProfit:      115.0,
	}, &store.DecisionAction{})
	if err == nil || !strings.Contains(err.Error(), "opened position was emergency-closed") {
		t.Fatalf("expected TP failure to emergency-close remaining unprotected position cleanly, got: %v", err)
	}
	if ex.closeCalls != 1 {
		t.Fatalf("expected single close-all attempt without -2022 retries, got closeCalls=%d", ex.closeCalls)
	}
	if len(ex.closeQtys) != 1 || ex.closeQtys[0] != 0 {
		t.Fatalf("expected closeUnprotectedPosition to pass quantity=0 (close-all), got closeQtys=%v", ex.closeQtys)
	}
	if len(ex.positions) != 0 {
		t.Fatalf("expected remaining 6.0 SOL position fully closed to flat, got positions=%+v", ex.positions)
	}
	if len(ex.openOrders) != 0 {
		t.Fatalf("expected remaining protective orders cleaned up after emergency close, got openOrders=%+v", ex.openOrders)
	}
}

type retryWatchdogMockExchange struct {
	*watchdogMockExchange
	refreshCalls  int
	failSLUntil   int
	failTPUntil   int
	failSizedSLTo int
	transientErr  error
}

func (r *retryWatchdogMockExchange) RefreshSymbolRules() {
	r.mu.Lock()
	r.refreshCalls++
	r.mu.Unlock()
}

func (r *retryWatchdogMockExchange) SetStopLoss(symbol, positionSide string, quantity, stopPrice float64) error {
	r.mu.Lock()
	nextCall := r.legacySLCalls + 1
	fail := nextCall <= r.failSLUntil
	err := r.transientErr
	r.mu.Unlock()
	if fail {
		r.mu.Lock()
		r.legacySLCalls++
		r.mu.Unlock()
		return err
	}
	return r.watchdogMockExchange.SetStopLoss(symbol, positionSide, quantity, stopPrice)
}

func (r *retryWatchdogMockExchange) SetTakeProfit(symbol, positionSide string, quantity, takeProfitPrice float64) error {
	r.mu.Lock()
	nextCall := r.setTPCalls + 1
	fail := nextCall <= r.failTPUntil
	err := r.transientErr
	r.mu.Unlock()
	if fail {
		r.mu.Lock()
		r.setTPCalls++
		r.mu.Unlock()
		return err
	}
	return r.watchdogMockExchange.SetTakeProfit(symbol, positionSide, quantity, takeProfitPrice)
}

func (r *retryWatchdogMockExchange) SetSizedStopLoss(symbol, positionSide string, quantity, stopPrice float64) (string, error) {
	r.mu.Lock()
	nextCall := r.sizedSLCalls + 1
	fail := nextCall <= r.failSizedSLTo
	err := r.transientErr
	r.mu.Unlock()
	if fail {
		r.mu.Lock()
		r.sizedSLCalls++
		r.mu.Unlock()
		return "", err
	}
	return r.p47MockExchange.SetSizedStopLoss(symbol, positionSide, quantity, stopPrice)
}

// TestSetStopLossRetriesTransientErrorBeforeEmergencyClose verifies P2-T1 (MF-34 / C-F07):
//  1. A single transient SetStopLoss / SetTakeProfit / SetSizedStopLoss failure
//     refreshes symbolRulesCache, retries once after protectionRetryBackoff, and
//     keeps the opened position alive without triggering closeUnprotectedPosition.
//  2. Deterministic rejections (-2021 would immediately trigger) do NOT retry and
//     immediately invoke closeUnprotectedPosition.
//  3. Persistent transient failures (both attempts fail) still emergency-close cleanly.
func TestSetStopLossRetriesTransientErrorBeforeEmergencyClose(t *testing.T) {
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

	origBackoff := protectionRetryBackoff
	protectionRetryBackoff = 1 * time.Millisecond
	t.Cleanup(func() { protectionRetryBackoff = origBackoff })

	t.Run("legacy SL and TP transient failures succeed on 1 retry with rules refresh and zero emergency close", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC)
		ex := &retryWatchdogMockExchange{
			watchdogMockExchange: newWatchdogMockExchange(),
			failSLUntil:          1,
			failTPUntil:          1,
			transientErr:         errors.New("code=-1001: Internal error; unable to process your request"),
		}
		cfg := store.GetDefaultStrategyConfig("en")
		cfg.RiskControl.MaxPositions = 3
		cfg.RiskControl.MinPositionSize = 12
		at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

		err := at.executeDecisionWithRecord(&kernel.Decision{
			Symbol:          "SOLUSDT",
			Action:          "open_long",
			Leverage:        5,
			PositionSizeUSD: 200.0,
			StopLoss:        95.0,
			TakeProfit:      115.0,
		}, &store.DecisionAction{})
		if err != nil {
			t.Fatalf("expected transient SL/TP hiccup to recover on retry without error, got: %v", err)
		}
		if ex.legacySLCalls != 2 || ex.setTPCalls != 2 {
			t.Fatalf("expected 2 SL calls and 2 TP calls (1 retry each), got sl=%d tp=%d", ex.legacySLCalls, ex.setTPCalls)
		}
		if ex.refreshCalls != 2 {
			t.Fatalf("expected RefreshSymbolRules called before each retry (2), got %d", ex.refreshCalls)
		}
		if ex.closeCalls != 0 || len(ex.positions) != 1 {
			t.Fatalf("position must remain open with 0 emergency closes, got closeCalls=%d positions=%+v", ex.closeCalls, ex.positions)
		}
	})

	t.Run("P47 SetSizedStopLoss transient failure succeeds on 1 retry without emergency close", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 18, 5, 0, 0, time.UTC)
		ex := &retryWatchdogMockExchange{
			watchdogMockExchange: newWatchdogMockExchange(),
			failSizedSLTo:        1,
			transientErr:         errors.New("context deadline exceeded"),
		}
		cfg := store.GetDefaultStrategyConfig("en")
		cfg.RiskControl.MaxPositions = 3
		cfg.RiskControl.MinPositionSize = 12
		cfg.RiskControl.P47ExitMode = true
		at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

		err := at.executeDecisionWithRecord(&kernel.Decision{
			Symbol:           "SOLUSDT",
			Action:           "open_long",
			Leverage:         5,
			PositionSizeUSD:  200.0,
			StopLoss:         94.0,
			DecisionRefPrice: 100.0,
			DecisionStopDist: 6.0,
		}, &store.DecisionAction{})
		if err != nil {
			t.Fatalf("expected P47 sized SL transient hiccup to recover on retry, got: %v", err)
		}
		if ex.sizedSLCalls != 2 || ex.refreshCalls != 1 || ex.closeCalls != 0 {
			t.Fatalf("expected sizedSLCalls=2 refreshCalls=1 closeCalls=0, got sized=%d refresh=%d close=%d",
				ex.sizedSLCalls, ex.refreshCalls, ex.closeCalls)
		}
	})

	t.Run("deterministic -2021 rejection skips retry and emergency-closes immediately", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 18, 10, 0, 0, time.UTC)
		ex := &retryWatchdogMockExchange{
			watchdogMockExchange: newWatchdogMockExchange(),
			failSLUntil:          5,
			transientErr:         errors.New("<APIError> code=-2021, msg=Order would immediately trigger."),
		}
		cfg := store.GetDefaultStrategyConfig("en")
		cfg.RiskControl.MaxPositions = 3
		cfg.RiskControl.MinPositionSize = 12
		at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

		err := at.executeDecisionWithRecord(&kernel.Decision{
			Symbol:          "SOLUSDT",
			Action:          "open_long",
			Leverage:        5,
			PositionSizeUSD: 200.0,
			StopLoss:        95.0,
			TakeProfit:      115.0,
		}, &store.DecisionAction{})
		if err == nil || !strings.Contains(err.Error(), "emergency-closed") {
			t.Fatalf("expected deterministic -2021 SL failure to emergency-close, got: %v", err)
		}
		if ex.legacySLCalls != 1 || ex.refreshCalls != 0 || ex.closeCalls != 1 {
			t.Fatalf("deterministic -2021 must not retry: sl=%d refresh=%d close=%d",
				ex.legacySLCalls, ex.refreshCalls, ex.closeCalls)
		}
	})

	t.Run("persistent transient SL failure emergency-closes after single retry", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 18, 15, 0, 0, time.UTC)
		ex := &retryWatchdogMockExchange{
			watchdogMockExchange: newWatchdogMockExchange(),
			failSLUntil:          5,
			transientErr:         errors.New("502 Bad Gateway"),
		}
		cfg := store.GetDefaultStrategyConfig("en")
		cfg.RiskControl.MaxPositions = 3
		cfg.RiskControl.MinPositionSize = 12
		at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

		err := at.executeDecisionWithRecord(&kernel.Decision{
			Symbol:          "SOLUSDT",
			Action:          "open_long",
			Leverage:        5,
			PositionSizeUSD: 200.0,
			StopLoss:        95.0,
			TakeProfit:      115.0,
		}, &store.DecisionAction{})
		if err == nil || !strings.Contains(err.Error(), "emergency-closed") {
			t.Fatalf("expected persistent SL failure to emergency-close after retry, got: %v", err)
		}
		if ex.legacySLCalls != 2 || ex.refreshCalls != 1 || ex.closeCalls != 1 {
			t.Fatalf("expected sl=2 refresh=1 close=1, got sl=%d refresh=%d close=%d",
				ex.legacySLCalls, ex.refreshCalls, ex.closeCalls)
		}
	})
}
