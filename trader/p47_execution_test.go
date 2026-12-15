package trader

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nofx/kernel"
	"nofx/market"
	"nofx/store"
	tradertypes "nofx/trader/types"
)

// p47MockExchange implements Trader + PostOnlyEntryTrader + SizedStopLossTrader
// and records the exact sequence of every exchange operation so tests can verify
// SL placement ordering (SL strictly after fill confirmation), partial-fill SL
// sizing, zero taker fallback, protector non-interference, 12h time exit, and
// restart SL reconciliation without duplication.
type p47MockExchange struct {
	mu sync.Mutex

	events       []string
	balance      map[string]interface{}
	positions    []map[string]interface{}
	openOrders   []tradertypes.OpenOrder
	marketPrice  float64
	stepSize     float64
	tickSize     float64
	minNotional  float64

	postOnlyRejectErr error
	postOnlyInitial   *tradertypes.PostOnlyOrderResult
	pollResponses     []map[string]interface{}
	pollIdx           int
	postCancelStatus  map[string]interface{}
	cancelOrderErr    error
	cancelSucceeded   bool

	placePostOnlyCalls int
	postOnlyLeverages  []int     // P1-T9: leverage passed to each post-only entry
	postOnlyQtys       []float64 // P1-T9: quantity of each post-only entry
	postOnlyPrices     []float64 // P1-T9: limit price of each post-only entry
	marketOpenCalls    int
	cancelOrderCalls   int
	canceledOrderIDs   []string
	sizedSLCalls       int
	sizedSLQtys        []float64
	sizedSLPrices      []float64
	sizedSLSides       []string
	legacySLCalls      int
	setTPCalls         int
	closeCalls         int
	closeQtys          []float64
	cancelSLCalls      int
	nextAlgoID         int
}

func newP47MockExchange() *p47MockExchange {
	return &p47MockExchange{
		balance: map[string]interface{}{
			"totalEquity":        1000.0,
			"totalWalletBalance": 1000.0,
			"availableBalance":   1000.0,
		},
		marketPrice: 100.0,
		stepSize:    0.1,
		tickSize:    0.01,
		minNotional: 10.0,
		nextAlgoID:  5000,
	}
}

func (m *p47MockExchange) record(ev string) {
	m.events = append(m.events, ev)
}

func (m *p47MockExchange) GetBalance() (map[string]interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.balance, nil
}

func (m *p47MockExchange) GetPositions() ([]map[string]interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]map[string]interface{}, len(m.positions))
	copy(cp, m.positions)
	return cp, nil
}

func (m *p47MockExchange) InvalidatePositionCache() {}

func (m *p47MockExchange) SetLeverage(symbol string, leverage int) error { return nil }
func (m *p47MockExchange) SetMarginMode(symbol string, isCrossMargin bool) error {
	return nil
}

func (m *p47MockExchange) GetMarketPrice(symbol string) (float64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.marketPrice, nil
}

func (m *p47MockExchange) GetSymbolStepSize(symbol string) (float64, error) {
	return m.stepSize, nil
}

func (m *p47MockExchange) GetSymbolTickSize(symbol string) (float64, int, error) {
	return m.tickSize, 2, nil
}

func (m *p47MockExchange) GetMinNotional(symbol string) float64 {
	return m.minNotional
}

func (m *p47MockExchange) FormatQuantity(symbol string, quantity float64) (string, error) {
	return fmt.Sprintf("%.4f", quantity), nil
}

func (m *p47MockExchange) OpenLong(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.marketOpenCalls++
	m.record("market_open_long")
	m.positions = append(m.positions, map[string]interface{}{
		"symbol":      symbol,
		"side":        "long",
		"entryPrice":  m.marketPrice,
		"markPrice":   m.marketPrice,
		"positionAmt": quantity,
		"leverage":    float64(leverage),
	})
	return map[string]interface{}{"orderId": int64(1001), "symbol": symbol, "status": "FILLED"}, nil
}

func (m *p47MockExchange) OpenShort(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.marketOpenCalls++
	m.record("market_open_short")
	m.positions = append(m.positions, map[string]interface{}{
		"symbol":      symbol,
		"side":        "short",
		"entryPrice":  m.marketPrice,
		"markPrice":   m.marketPrice,
		"positionAmt": -quantity,
		"leverage":    float64(leverage),
	})
	return map[string]interface{}{"orderId": int64(1002), "symbol": symbol, "status": "FILLED"}, nil
}

func (m *p47MockExchange) PlacePostOnlyOrder(symbol, side, positionSide string, price, quantity float64, leverage int) (*tradertypes.PostOnlyOrderResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.placePostOnlyCalls++
	m.postOnlyLeverages = append(m.postOnlyLeverages, leverage)
	m.postOnlyQtys = append(m.postOnlyQtys, quantity)
	m.postOnlyPrices = append(m.postOnlyPrices, price)
	m.record("place_post_only")
	if m.postOnlyRejectErr != nil {
		m.record("post_only_rejected")
		return nil, m.postOnlyRejectErr
	}
	if m.postOnlyInitial != nil {
		cp := *m.postOnlyInitial
		return &cp, nil
	}
	return &tradertypes.PostOnlyOrderResult{
		OrderID:      "7001",
		Symbol:       symbol,
		Side:         side,
		PositionSide: positionSide,
		Price:        price,
		Quantity:     quantity,
		ExecutedQty:  0,
		AvgPrice:     0,
		Status:       "NEW",
	}, nil
}

func (m *p47MockExchange) GetOrderStatus(symbol string, orderID string) (map[string]interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// The post-cancel status is only authoritative once a CancelOrder call has
	// actually succeeded. Failed (e.g. 502) cancel attempts leave the order
	// resting, and resetting cancelOrderCalls re-arms the poll branch for a
	// freshly placed order (matching the original mock semantics).
	if m.cancelSucceeded && m.cancelOrderCalls > 0 && m.postCancelStatus != nil {
		m.record("get_status_post_cancel")
		return m.postCancelStatus, nil
	}
	if len(m.pollResponses) == 0 {
		m.record("get_status:NEW")
		return map[string]interface{}{"orderId": orderID, "symbol": symbol, "status": "NEW", "executedQty": 0.0, "avgPrice": 0.0}, nil
	}
	idx := m.pollIdx
	if idx >= len(m.pollResponses) {
		idx = len(m.pollResponses) - 1
	} else {
		m.pollIdx++
	}
	resp := m.pollResponses[idx]
	st := fmt.Sprint(resp["status"])
	m.record("get_status:" + st)
	if eq, _ := resp["executedQty"].(float64); eq > 0 && len(m.positions) == 0 {
		ap, _ := resp["avgPrice"].(float64)
		if ap <= 0 {
			ap = m.marketPrice
		}
		m.positions = []map[string]interface{}{
			{
				"symbol":      symbol,
				"side":        "long",
				"entryPrice":  ap,
				"markPrice":   ap,
				"positionAmt": eq,
				"leverage":    5.0,
			},
		}
	}
	return resp, nil
}

func (m *p47MockExchange) CancelOrder(symbol, orderID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelOrderCalls++
	m.canceledOrderIDs = append(m.canceledOrderIDs, orderID)
	m.record("cancel_order:" + orderID)
	if m.cancelOrderErr != nil {
		return m.cancelOrderErr
	}
	m.cancelSucceeded = true
	return nil
}

func (m *p47MockExchange) SetSizedStopLoss(symbol, positionSide string, quantity, stopPrice float64) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sizedSLCalls++
	m.sizedSLQtys = append(m.sizedSLQtys, quantity)
	m.sizedSLPrices = append(m.sizedSLPrices, stopPrice)
	m.sizedSLSides = append(m.sizedSLSides, positionSide)
	m.nextAlgoID++
	id := fmt.Sprintf("%d", m.nextAlgoID)
	m.record("set_sized_sl:" + id)
	m.openOrders = append(m.openOrders, tradertypes.OpenOrder{
		OrderID:      id,
		Symbol:       symbol,
		PositionSide: positionSide,
		Type:         "STOP_MARKET",
		StopPrice:    stopPrice,
		Quantity:     quantity,
		Status:       "NEW",
	})
	return id, nil
}

func (m *p47MockExchange) SetStopLoss(symbol string, positionSide string, quantity, stopPrice float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.legacySLCalls++
	m.record("set_legacy_sl")
	return nil
}

func (m *p47MockExchange) SetTakeProfit(symbol string, positionSide string, quantity, takeProfitPrice float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setTPCalls++
	m.record("set_tp")
	return nil
}

func (m *p47MockExchange) CloseLong(symbol string, quantity float64) (map[string]interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeCalls++
	m.closeQtys = append(m.closeQtys, quantity)
	m.record("close_long")
	if quantity == 0 {
		m.positions = nil
	} else if len(m.positions) > 0 {
		cur, _ := m.positions[0]["positionAmt"].(float64)
		rem := cur - quantity
		if rem <= 1e-9 {
			m.positions = nil
		} else {
			m.positions[0]["positionAmt"] = rem
		}
	}
	return map[string]interface{}{"orderId": int64(2001), "symbol": symbol, "status": "FILLED"}, nil
}

func (m *p47MockExchange) CloseShort(symbol string, quantity float64) (map[string]interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeCalls++
	m.closeQtys = append(m.closeQtys, quantity)
	m.record("close_short")
	m.positions = nil
	return map[string]interface{}{"orderId": int64(2002), "symbol": symbol, "status": "FILLED"}, nil
}

func (m *p47MockExchange) CancelStopLossOrders(symbol string) error {
	return m.CancelStopLossOrdersForSide(symbol, "")
}

func (m *p47MockExchange) CancelStopLossOrdersForSide(symbol, positionSide string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelSLCalls++
	m.record("cancel_sl")
	var kept []tradertypes.OpenOrder
	for _, o := range m.openOrders {
		if (o.Type == "STOP_MARKET" || o.Type == "STOP") && (positionSide == "" || o.PositionSide == positionSide) {
			continue
		}
		kept = append(kept, o)
	}
	m.openOrders = kept
	return nil
}

func (m *p47MockExchange) CancelTakeProfitOrders(symbol string) error { return nil }
func (m *p47MockExchange) CancelAllOrders(symbol string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.openOrders = nil
	return nil
}
func (m *p47MockExchange) CancelStopOrders(symbol string) error { return m.CancelAllOrders(symbol) }

func (m *p47MockExchange) GetOpenOrders(symbol string) ([]tradertypes.OpenOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]tradertypes.OpenOrder, len(m.openOrders))
	copy(cp, m.openOrders)
	return cp, nil
}

func (m *p47MockExchange) GetClosedPnL(startTime time.Time, limit int) ([]tradertypes.ClosedPnLRecord, error) {
	return nil, nil
}
func (m *p47MockExchange) GetTrades(startTime time.Time, limit int) ([]tradertypes.TradeRecord, error) {
	return nil, nil
}

func newP47TestAutoTrader(t *testing.T, st *store.Store, ex *p47MockExchange, cfg store.StrategyConfig, nowPtr *time.Time) *AutoTrader {
	t.Helper()
	if st == nil {
		var err error
		st, err = store.New(filepath.Join(t.TempDir(), "p47.db"))
		if err != nil {
			t.Fatalf("create store: %v", err)
		}
		t.Cleanup(func() { st.Close() })
	}
	at := &AutoTrader{
		id:                    "trader-p47",
		name:                  "P47 Test Trader",
		exchangeID:            "ex-p47",
		exchange:              "binance",
		config:                AutoTraderConfig{ID: "trader-p47", Name: "P47 Test Trader", StrategyConfig: &cfg},
		trader:                ex,
		store:                 st,
		strategyEngine:        kernel.NewStrategyEngine(&cfg),
		positionFirstSeenTime: make(map[string]int64),
		peakPnLCache:          make(map[string]float64),
		p47PollInterval:       2 * time.Minute,
	}
	at.p47NowFunc = func() time.Time { return *nowPtr }
	at.p47SleepFunc = func(d time.Duration) bool {
		*nowPtr = nowPtr.Add(d)
		return true
	}
	return at
}

func TestP47MakerEntryFullFillPlacesSizedSLStrictlyAfterFill(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ex := newP47MockExchange()
	// Poll 1: NEW (0 filled); Poll 2: FILLED (2.0 SOL @ 100.0)
	ex.pollResponses = []map[string]interface{}{
		{"orderId": "7001", "symbol": "SOLUSDT", "status": "NEW", "executedQty": 0.0, "avgPrice": 0.0},
		{"orderId": "7001", "symbol": "SOLUSDT", "status": "FILLED", "executedQty": 2.0, "avgPrice": 100.0},
	}

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.P47H1Enabled = true
	cfg.RiskControl.P47ExitMode = true
	cfg.RiskControl.P47MakerEntry = true
	cfg.RiskControl.P47MakerTimeoutMinutes = 10
	cfg.RiskControl.P47TimeExitHours = 12

	at := newP47TestAutoTrader(t, nil, ex, cfg, &now)
	dec := kernel.Decision{
		Symbol:           "SOLUSDT",
		Action:           "open_long",
		Leverage:         5,
		PositionSizeUSD:  200.0, // 2.0 SOL @ 100.0
		StopLoss:         94.0,  // 1R = 6.0 (2.0 * ATR14(1h)=3.0)
		Confidence:       85,
		DecisionRefPrice: 100.0,
		DecisionATR14:    3.0,
		DecisionStopDist: 6.0,
	}
	var rec store.DecisionAction
	if err := at.executeDecisionWithRecord(&dec, &rec); err != nil {
		t.Fatalf("executeDecisionWithRecord failed: %v", err)
	}

	if ex.placePostOnlyCalls != 1 || ex.marketOpenCalls != 0 {
		t.Fatalf("expected 1 post-only call and 0 market calls, got postOnly=%d market=%d", ex.placePostOnlyCalls, ex.marketOpenCalls)
	}
	if ex.cancelOrderCalls != 0 {
		t.Fatalf("expected 0 cancel calls on full fill, got %d", ex.cancelOrderCalls)
	}
	if ex.sizedSLCalls != 1 || ex.setTPCalls != 0 {
		t.Fatalf("expected 1 sized SL and 0 TP orders, got sizedSL=%d tp=%d", ex.sizedSLCalls, ex.setTPCalls)
	}
	if math.Abs(ex.sizedSLQtys[0]-2.0) > 1e-9 || math.Abs(ex.sizedSLPrices[0]-94.0) > 1e-9 {
		t.Fatalf("expected sized SL qty=2.0 @ 94.0, got qty=%.4f @ %.4f", ex.sizedSLQtys[0], ex.sizedSLPrices[0])
	}

	// Verify strict SL placement ordering: set_sized_sl MUST appear AFTER get_status:FILLED!
	filledIdx, slIdx := -1, -1
	for i, ev := range ex.events {
		if ev == "get_status:FILLED" {
			filledIdx = i
		}
		if len(ev) >= 12 && ev[:12] == "set_sized_sl" {
			slIdx = i
		}
	}
	if filledIdx < 0 || slIdx <= filledIdx {
		t.Fatalf("SL must be placed strictly AFTER fill confirmation; events=%v (filledIdx=%d slIdx=%d)", ex.events, filledIdx, slIdx)
	}

	// Verify lifecycle persistence: exit_mode="p47", time_exit_at = fillTime + 12h, sl_order_id="5001"
	lc, err := at.store.Lifecycle().OpenBySymbolSide(at.id, "SOLUSDT", "LONG")
	if err != nil || lc == nil {
		t.Fatalf("expected open P47 lifecycle row, got lc=%v err=%v", lc, err)
	}
	wantDeadline := now.Add(12 * time.Hour).UnixMilli()
	if lc.ExitMode != store.LifecycleExitModeP47 || lc.TimeExitAt != wantDeadline || lc.SLOrderID != "5001" {
		t.Fatalf("unexpected P47 lifecycle state: exitMode=%q timeExitAt=%d (want %d) slOrderID=%q",
			lc.ExitMode, lc.TimeExitAt, wantDeadline, lc.SLOrderID)
	}
}

func TestP47MakerEntryPartialFillCancelsRemainderAndSizesSLToFilledQtyOnly(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ex := newP47MockExchange()
	// Planned: 300 USDT @ 100 = 3.0 SOL; only 0.8 SOL ($80 >= $10 min notional) fills before 10m timeout.
	ex.pollResponses = []map[string]interface{}{
		{"orderId": "7001", "symbol": "SOLUSDT", "status": "PARTIALLY_FILLED", "executedQty": 0.8, "avgPrice": 100.0},
	}
	ex.postCancelStatus = map[string]interface{}{
		"orderId": "7001", "symbol": "SOLUSDT", "status": "CANCELED", "executedQty": 0.8, "avgPrice": 100.0,
	}

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.P47H1Enabled = true
	cfg.RiskControl.P47ExitMode = true
	cfg.RiskControl.P47MakerEntry = true
	cfg.RiskControl.P47MakerTimeoutMinutes = 10

	at := newP47TestAutoTrader(t, nil, ex, cfg, &now)
	dec := kernel.Decision{
		Symbol:           "SOLUSDT",
		Action:           "open_long",
		Leverage:         5,
		PositionSizeUSD:  300.0, // target 3.0 SOL
		StopLoss:         95.0,
		Confidence:       85,
		DecisionRefPrice: 100.0,
		DecisionStopDist: 5.0,
	}
	var rec store.DecisionAction
	if err := at.executeDecisionWithRecord(&dec, &rec); err != nil {
		t.Fatalf("partial fill should be accepted cleanly, got err: %v", err)
	}
	if ex.cancelOrderCalls != 1 || ex.canceledOrderIDs[0] != "7001" {
		t.Fatalf("expected remainder cancelled once for order 7001, got calls=%d ids=%v", ex.cancelOrderCalls, ex.canceledOrderIDs)
	}
	if ex.marketOpenCalls != 0 {
		t.Fatalf("must NEVER convert unfilled remainder to market taker order, got marketOpenCalls=%d", ex.marketOpenCalls)
	}
	if ex.sizedSLCalls != 1 {
		t.Fatalf("expected 1 sized SL order, got %d", ex.sizedSLCalls)
	}
	if math.Abs(ex.sizedSLQtys[0]-0.8) > 1e-9 {
		t.Fatalf("SL must be sized strictly to filled qty 0.8 (not target 3.0), got %.6f", ex.sizedSLQtys[0])
	}
	if math.Abs(rec.Quantity-0.8) > 1e-9 {
		t.Fatalf("DecisionAction.Quantity = %.6f, want 0.8", rec.Quantity)
	}

	// Verify ordering: cancel_order:7001 happened BEFORE set_sized_sl!
	cancelIdx, slIdx := -1, -1
	for i, ev := range ex.events {
		if ev == "cancel_order:7001" {
			cancelIdx = i
		}
		if len(ev) >= 12 && ev[:12] == "set_sized_sl" {
			slIdx = i
		}
	}
	if cancelIdx < 0 || slIdx <= cancelIdx {
		t.Fatalf("expected remainder cancelled before SL placement; events=%v", ex.events)
	}
}

func TestP47MakerEntryTimeoutUnfilledCancelsAndAbandonsWithNoSLOrTakerFallback(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	now := t0
	ex := newP47MockExchange()
	ex.postCancelStatus = map[string]interface{}{
		"orderId": "7001", "symbol": "SOLUSDT", "status": "CANCELED", "executedQty": 0.0, "avgPrice": 0.0,
	}

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.P47H1Enabled = true
	cfg.RiskControl.P47ExitMode = true
	cfg.RiskControl.P47MakerEntry = true
	cfg.RiskControl.P47MakerTimeoutMinutes = 10

	at := newP47TestAutoTrader(t, nil, ex, cfg, &now)
	// Simulate H1 cooldown already recorded when signal triggered
	at.strategyEngine.RecordP47H1Cooldown("SOLUSDT", "long", t0)

	dec := kernel.Decision{
		Symbol:           "SOLUSDT",
		Action:           "open_long",
		Leverage:         5,
		PositionSizeUSD:  200.0,
		StopLoss:         95.0,
		Confidence:       85,
		DecisionRefPrice: 100.0,
		DecisionStopDist: 5.0,
	}
	var rec store.DecisionAction
	err := at.executeDecisionWithRecord(&dec, &rec)
	if !IsMakerEntryAbandoned(err) {
		t.Fatalf("expected MakerEntryAbandonedError on unfilled timeout, got: %v", err)
	}
	if now.Sub(t0) < 10*time.Minute {
		t.Fatalf("expected 10m timeout elapsed before cancel, elapsed=%s", now.Sub(t0))
	}
	if ex.cancelOrderCalls != 1 || ex.marketOpenCalls != 0 || ex.sizedSLCalls != 0 || ex.legacySLCalls != 0 {
		t.Fatalf("unexpected calls after timeout: cancel=%d market=%d sizedSL=%d legacySL=%d",
			ex.cancelOrderCalls, ex.marketOpenCalls, ex.sizedSLCalls, ex.legacySLCalls)
	}
	// Verify 12h H1 cooldown STILL applies after abandoned maker signal!
	cd := at.strategyEngine.P47H1CooldownSnapshot()
	if got, ok := cd[kernel.P47CooldownKey("SOLUSDT", "long")]; !ok || !got.Equal(t0) {
		t.Fatalf("12h H1 cooldown must remain active after abandoned maker timeout, got %v (ok=%v)", got, ok)
	}
}

func TestP47MakerEntryPostOnlyRejectAbandonsImmediately(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ex := newP47MockExchange()
	ex.postOnlyRejectErr = fmt.Errorf("%w: -5022 Post Only order will be rejected", ErrPostOnlyRejected)

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.P47H1Enabled = true
	cfg.RiskControl.P47ExitMode = true
	cfg.RiskControl.P47MakerEntry = true

	at := newP47TestAutoTrader(t, nil, ex, cfg, &now)
	dec := kernel.Decision{
		Symbol:           "SOLUSDT",
		Action:           "open_long",
		Leverage:         5,
		PositionSizeUSD:  200.0,
		StopLoss:         95.0,
		Confidence:       85,
		DecisionRefPrice: 100.0,
		DecisionStopDist: 5.0,
	}
	var rec store.DecisionAction
	err := at.executeDecisionWithRecord(&dec, &rec)
	if !IsMakerEntryAbandoned(err) || !errors.Is(err, ErrPostOnlyRejected) {
		t.Fatalf("expected MakerEntryAbandonedError wrapping ErrPostOnlyRejected, got: %v", err)
	}
	if ex.placePostOnlyCalls != 1 || ex.marketOpenCalls != 0 || ex.sizedSLCalls != 0 {
		t.Fatalf("must not retry or place market/SL on post-only reject: postOnly=%d market=%d sl=%d",
			ex.placePostOnlyCalls, ex.marketOpenCalls, ex.sizedSLCalls)
	}
}

func TestP47ExitModeGatesOffProtectorStagnationDrawdownAndExecutes12hTimeExit(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	now := t0
	ex := newP47MockExchange()
	ex.pollResponses = []map[string]interface{}{
		{"orderId": "7001", "symbol": "SOLUSDT", "status": "FILLED", "executedQty": 2.0, "avgPrice": 100.0},
	}

	// Enable P44 protector (live, +1R partial 50%), P45 stagnation (live, 60m),
	// AND P47ExitMode=true: P47 exit mode MUST gate off all three interferences!
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.P47H1Enabled = true
	cfg.RiskControl.P47ExitMode = true
	cfg.RiskControl.P47MakerEntry = true
	cfg.RiskControl.P47TimeExitHours = 12
	cfg.RiskControl.ProtectorMode = "live"
	cfg.RiskControl.ProtectorTriggerR = 1.0
	cfg.RiskControl.ProtectorPartialRatio = 0.5
	cfg.RiskControl.StagnationMode = "live"
	cfg.RiskControl.StagnationHoldMinutes = 60

	at := newP47TestAutoTrader(t, nil, ex, cfg, &now)
	dec := kernel.Decision{
		Symbol:           "SOLUSDT",
		Action:           "open_long",
		Leverage:         5,
		PositionSizeUSD:  200.0,
		StopLoss:         95.0, // 1R = 5.0
		Confidence:       85,
		DecisionRefPrice: 100.0,
		DecisionStopDist: 5.0,
	}
	var rec store.DecisionAction
	if err := at.executeDecisionWithRecord(&dec, &rec); err != nil {
		t.Fatalf("open failed: %v", err)
	}
	initialSLCalls := ex.sizedSLCalls // 1

	// Tick 1 (+30m): Price rallies to 106.0 (+1.2R, +6% price move) — normally triggers P44 +1R 50% partial & BE stop!
	now = t0.Add(30 * time.Minute)
	ex.positions[0]["markPrice"] = 106.0
	ex.marketPrice = 106.0
	at.checkPositionDrawdown()
	if ex.closeCalls != 0 || ex.sizedSLCalls != initialSLCalls || ex.legacySLCalls != 0 {
		t.Fatalf("P44 protector must NOT cut or move stop in P47ExitMode: close=%d sizedSL=%d legacySL=%d",
			ex.closeCalls, ex.sizedSLCalls, ex.legacySLCalls)
	}

	// Tick 2 (+45m): Price pulls back from 106.0 (+6%) to 105.1 (+5.1%, wait: peak 30% -> cur 25.5%, or let's test peak 108 -> cur 105.1 => 36%, peak 110 -> cur 105.5 => 45% drawdown > 40%!)
	now = t0.Add(45 * time.Minute)
	ex.positions[0]["markPrice"] = 110.0
	at.checkPositionDrawdown() // records +10% price peak (+50% ROE)
	now = t0.Add(50 * time.Minute)
	ex.positions[0]["markPrice"] = 105.5 // +5.5% price (> 5%), 45% giveback (>= 40%) -> normally triggers shouldDrawdownClose!
	at.checkPositionDrawdown()
	if ex.closeCalls != 0 {
		t.Fatalf("legacy +5%%/40%% drawdown monitor must NOT cut P47 right-tail winner, got closeCalls=%d", ex.closeCalls)
	}

	// Tick 3 (+2h, stagnant position test): reset peak on a second symbol or test direct checkStagnation/checkProtector
	if closed, _ := at.checkProtector(ex.positions[0], protectorParams{Mode: "live", TriggerR: 1.0, PartialRatio: 0.5}); closed || ex.closeCalls != 0 {
		t.Fatal("direct checkProtector call must be gated off in P47ExitMode")
	}
	at.checkStagnation(ex.positions[0], stagnationParams{Mode: "live", HoldMinutes: 30, PeakMaxR: 10.0, CurMaxR: 10.0, FloorR: -0.4})
	if ex.closeCalls != 0 || ex.sizedSLCalls != initialSLCalls {
		t.Fatal("direct checkStagnation call must be gated off in P47ExitMode")
	}

	// Tick 4 (deadline-1m): still before 12h time exit -> must remain open!
	// Deadline is anchored to actual fill time (maker poll advances the fake
	// clock by one 2m poll interval), so read it from the lifecycle.
	lcOpen, _ := at.store.Lifecycle().OpenBySymbolSide(at.id, "SOLUSDT", "LONG")
	if lcOpen == nil || lcOpen.TimeExitAt <= 0 {
		t.Fatalf("expected persisted TimeExitAt after P47 open, got %+v", lcOpen)
	}
	deadline := time.UnixMilli(lcOpen.TimeExitAt).UTC()
	now = deadline.Add(-time.Minute)
	at.checkPositionDrawdown()
	if ex.closeCalls != 0 {
		t.Fatalf("must not time-exit before 12h deadline, closeCalls=%d", ex.closeCalls)
	}

	// Tick 5 (deadline): reaches 12h post-fill deadline -> market close!
	now = deadline
	at.checkPositionDrawdown()
	if ex.closeCalls != 1 {
		t.Fatalf("expected market time exit at 12h, got closeCalls=%d", ex.closeCalls)
	}
}

func TestP47ExitModeRestartReconciliationAndOptionalWideTrailing(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	now := t0
	dbPath := filepath.Join(t.TempDir(), "p47_restart.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer st.Close()

	ex := newP47MockExchange()
	ex.pollResponses = []map[string]interface{}{
		{"orderId": "7001", "symbol": "SOLUSDT", "status": "FILLED", "executedQty": 2.0, "avgPrice": 100.0},
	}

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.P47H1Enabled = true
	cfg.RiskControl.P47ExitMode = true
	cfg.RiskControl.P47MakerEntry = true
	cfg.RiskControl.P47TimeExitHours = 12
	cfg.RiskControl.P47WideTrailingEnabled = false // default OFF

	at1 := newP47TestAutoTrader(t, st, ex, cfg, &now)
	dec := kernel.Decision{
		Symbol:           "SOLUSDT",
		Action:           "open_long",
		Leverage:         5,
		PositionSizeUSD:  200.0,
		StopLoss:         95.0, // 1R = 5.0
		Confidence:       85,
		DecisionRefPrice: 100.0,
		DecisionStopDist: 5.0,
	}
	var rec store.DecisionAction
	if err := at1.executeDecisionWithRecord(&dec, &rec); err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if ex.sizedSLCalls != 1 {
		t.Fatalf("sizedSLCalls = %d, want 1", ex.sizedSLCalls)
	}

	// Simulate backend restart 3 hours later: new AutoTrader over same DB & exchange.
	// Working SL order "5001" is still on exchange -> must reconcile WITHOUT duplicating!
	now = t0.Add(3 * time.Hour)
	at2 := newP47TestAutoTrader(t, st, ex, cfg, &now)
	at2.startLifecycleSync()
	at2.checkPositionDrawdown()
	if ex.sizedSLCalls != 1 {
		t.Fatalf("restart must reconcile existing SL without duplicating; sizedSLCalls=%d, want 1", ex.sizedSLCalls)
	}

	// Simulate missing exchange SL + wiped TimeExitAt=0 after crash -> must derive deadline from fill time & restore 1 sized SL!
	lc, _ := st.Lifecycle().OpenBySymbolSide(at2.id, "SOLUSDT", "LONG")
	wantDerived := lc.EntryTime + (12 * time.Hour).Milliseconds() // fill-anchored (poll advances fake clock)
	_ = st.Lifecycle().UpdateP47State(lc.ID, store.LifecycleExitModeP47, 0, "", 95.0)
	ex.openOrders = nil // SL vanished
	at2.checkPositionDrawdown()
	if ex.sizedSLCalls != 2 {
		t.Fatalf("expected missing exchange SL restored once, got sizedSLCalls=%d", ex.sizedSLCalls)
	}
	lcHealed, _ := st.Lifecycle().OpenBySymbolSide(at2.id, "SOLUSDT", "LONG")
	if lcHealed.TimeExitAt != wantDerived {
		t.Fatalf("derived TimeExitAt = %d, want %d", lcHealed.TimeExitAt, wantDerived)
	}

	// With P47WideTrailingEnabled=false (validated default): +2.5R rally (mark=112.5) must NOT trail SL!
	now = t0.Add(4 * time.Hour)
	ex.positions[0]["markPrice"] = 112.5
	ex.marketPrice = 112.5
	at2.checkPositionDrawdown()
	if ex.sizedSLCalls != 2 {
		t.Fatalf("validated default (wide trailing OFF) must not move SL at +2.5R, sizedSLCalls=%d", ex.sizedSLCalls)
	}

	// Now enable P47WideTrailingEnabled=true: at +2.5R (112.5, 1R=5.0), stop trails by 1.0R -> 107.5 (+1.5R)!
	at2.config.StrategyConfig.RiskControl.P47WideTrailingEnabled = true
	now = t0.Add(4*time.Hour + time.Minute)
	at2.checkPositionDrawdown()
	if ex.sizedSLCalls != 3 {
		t.Fatalf("expected wide trailing (when opted-in) to ratchet SL once at +2.5R, got sizedSLCalls=%d", ex.sizedSLCalls)
	}
	if math.Abs(ex.sizedSLPrices[len(ex.sizedSLPrices)-1]-107.5) > 1e-9 {
		t.Fatalf("expected wide-trailed SL at 107.5 (peak 112.5 - 1R 5.0), got %.6f", ex.sizedSLPrices[len(ex.sizedSLPrices)-1])
	}
}

func TestMakerTimeoutCancelFailureKeepsIntentAliveForNextTickCancel(t *testing.T) {
	t.Run("unfilled_cancel_failure_preserves_intent_until_next_tick_cancel_succeeds", func(t *testing.T) {
		t0 := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
		now := t0
		ex := newP47MockExchange()
		ex.cancelOrderErr = errors.New("502 Bad Gateway during CancelOrder")
		ex.postCancelStatus = map[string]interface{}{
			"orderId": "7001", "symbol": "SOLUSDT", "status": "CANCELED", "executedQty": 0.0, "avgPrice": 0.0,
		}

		cfg := store.GetDefaultStrategyConfig("en")
		cfg.CoinSource.P47H1Enabled = true
		cfg.RiskControl.P47ExitMode = true
		cfg.RiskControl.P47MakerEntry = true
		cfg.RiskControl.P47MakerTimeoutMinutes = 10
		cfg.RiskControl.MaxPositions = 1

		at := newP47TestAutoTrader(t, nil, ex, cfg, &now)
		dec := kernel.Decision{
			Symbol:           "SOLUSDT",
			Action:           "open_long",
			Leverage:         5,
			PositionSizeUSD:  200.0,
			StopLoss:         95.0,
			Confidence:       85,
			DecisionRefPrice: 100.0,
			DecisionStopDist: 5.0,
		}
		err := at.executeDecisionWithRecord(&dec, &store.DecisionAction{})
		if err == nil {
			t.Fatal("expected non-nil error when both timeout CancelOrder attempts failed")
		}
		if ex.cancelOrderCalls != 2 {
			t.Fatalf("expected initial CancelOrder + 1 retry (2 calls), got %d", ex.cancelOrderCalls)
		}

		// Lifecycle MUST stay State="intent" with EntryOrderID="7001" (NOT failed)!
		intent, err := at.store.Lifecycle().OldestOpenIntent(at.id, "SOLUSDT", "LONG")
		if err != nil || intent == nil || intent.State != store.LifecycleStateIntent || intent.EntryOrderID != "7001" {
			t.Fatalf("expected intent retained in State=intent with EntryOrderID=7001 for reconciler retry, got %+v (err=%v)", intent, err)
		}
		if at.activeRestingMakerCount("") != 1 {
			t.Fatalf("expected uncancelled resting maker order to continue occupying 1 slot, got %d", at.activeRestingMakerCount(""))
		}

		// Advance past 15m lifecycleIntentTTL (t0 + 16m), heal exchange CancelOrder, and run 1m monitor tick:
		// syncLifecycles must NOT orphan it before reconcileP47RestingMakerIntents cancels order 7001!
		now = t0.Add(16 * time.Minute)
		ex.cancelOrderErr = nil
		at.checkPositionDrawdown()

		if ex.cancelOrderCalls != 3 {
			t.Fatalf("expected 1m reconciler to retry CancelOrder (call #3), got %d", ex.cancelOrderCalls)
		}
		rows, _ := at.store.Lifecycle().ListByTrader(at.id, 10)
		if len(rows) != 1 || rows[0].State != store.LifecycleStateFailed {
			t.Fatalf("expected intent marked failed only AFTER exchange cancel succeeded on next tick, got %+v", rows)
		}
		if at.activeRestingMakerCount("") != 0 {
			t.Fatalf("expected 0 active resting maker slots after successful next-tick cancel, got %d", at.activeRestingMakerCount(""))
		}
	})

	t.Run("partial_fill_cancel_failure_arms_immediate_sized_sl_and_keeps_intent_until_cancelled", func(t *testing.T) {
		t0 := time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC)
		now := t0
		ex := newP47MockExchange()
		ex.pollResponses = []map[string]interface{}{
			{"orderId": "7001", "symbol": "SOLUSDT", "status": "PARTIALLY_FILLED", "executedQty": 0.8, "avgPrice": 100.0},
		}
		ex.cancelOrderErr = errors.New("502 Bad Gateway during CancelOrder")
		ex.postCancelStatus = map[string]interface{}{
			"orderId": "7001", "symbol": "SOLUSDT", "status": "CANCELED", "executedQty": 0.8, "avgPrice": 100.0,
		}

		cfg := store.GetDefaultStrategyConfig("en")
		cfg.CoinSource.P47H1Enabled = true
		cfg.RiskControl.P47ExitMode = true
		cfg.RiskControl.P47MakerEntry = true
		cfg.RiskControl.P47MakerTimeoutMinutes = 10

		at := newP47TestAutoTrader(t, nil, ex, cfg, &now)
		dec := kernel.Decision{
			Symbol:           "SOLUSDT",
			Action:           "open_long",
			Leverage:         5,
			PositionSizeUSD:  300.0, // target 3.0 SOL; 0.8 SOL filled
			StopLoss:         95.0,
			Confidence:       85,
			DecisionRefPrice: 100.0,
			DecisionStopDist: 5.0,
		}
		err := at.executeDecisionWithRecord(&dec, &store.DecisionAction{})
		if err == nil {
			t.Fatal("expected non-nil error when partial-fill remainder cancel failed")
		}
		if ex.cancelOrderCalls != 2 {
			t.Fatalf("expected 2 failed cancel attempts, got %d", ex.cancelOrderCalls)
		}
		// Partial fill MUST immediately receive a protective sized SL for 0.8 SOL while cancel retry stays active!
		if ex.sizedSLCalls != 1 || math.Abs(ex.sizedSLQtys[0]-0.8) > 1e-9 {
			t.Fatalf("expected immediate protective sized SL for 0.8 SOL on cancel failure, got calls=%d qtys=%v", ex.sizedSLCalls, ex.sizedSLQtys)
		}
		intent, _ := at.store.Lifecycle().OldestOpenIntent(at.id, "SOLUSDT", "LONG")
		if intent == nil || intent.State != store.LifecycleStateIntent || intent.EntryOrderID != "7001" || !intent.StopConfirmed {
			t.Fatalf("expected State=intent with EntryOrderID=7001 and StopConfirmed=true, got %+v", intent)
		}

		// Next 1m monitor tick: exchange CancelOrder succeeds -> reconciler cancels remainder without duplicating the 0.8 SL and marks lifecycle open!
		now = now.Add(time.Minute)
		ex.cancelOrderErr = nil
		at.checkPositionDrawdown()

		if ex.cancelOrderCalls != 3 {
			t.Fatalf("expected reconciler retry CancelOrder (call #3), got %d", ex.cancelOrderCalls)
		}
		if ex.sizedSLCalls != 1 {
			t.Fatalf("expected reconciler to reuse existing 0.8-sized SL without duplicating, got sizedSLCalls=%d", ex.sizedSLCalls)
		}
		lcOpen, _ := at.store.Lifecycle().OpenBySymbolSide(at.id, "SOLUSDT", "LONG")
		if lcOpen == nil || lcOpen.State != store.LifecycleStateOpen || math.Abs(lcOpen.Quantity-0.8) > 1e-9 || !lcOpen.StopConfirmed {
			t.Fatalf("expected finalized open lifecycle (qty=0.8, StopConfirmed=true) after next-tick cancel, got %+v", lcOpen)
		}
	})
}

// P1-T9 / MF-19: the P47 maker open steps leverage down at the maker limit
// price and the resolved 1R stop so liquidation stays beyond the stop plus
// the 3% cushion. The risk budget (PositionSizeUSD → quantity) is unchanged.
func TestLeverageAutoClampedAboveStopDistanceLiquidationThreshold(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ex := newP47MockExchange()
	// Abandon right after submission: we only need the submitted order.
	ex.postOnlyRejectErr = errors.New("post-only would cross (test)")

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.P47H1Enabled = true
	cfg.RiskControl.P47ExitMode = true
	cfg.RiskControl.P47MakerEntry = true
	cfg.RiskControl.P47MakerTimeoutMinutes = 10
	cfg.RiskControl.P47TimeExitHours = 12

	at := newP47TestAutoTrader(t, nil, ex, cfg, &now)
	dec := kernel.Decision{
		Symbol:           "SOLUSDT",
		Action:           "open_long",
		Leverage:         10,
		PositionSizeUSD:  200.0, // 2.0 SOL @ 100.0
		StopLoss:         85.0,  // 15% stop → max safe leverage floor(1/0.18) = 5x
		Confidence:       85,
		DecisionRefPrice: 100.0,
		DecisionATR14:    7.5,
		DecisionStopDist: 15.0,
	}
	rec := store.DecisionAction{Leverage: dec.Leverage}
	_ = at.executeDecisionWithRecord(&dec, &rec)

	if len(ex.postOnlyLeverages) != 1 {
		t.Fatalf("expected exactly 1 post-only submission, got %d", len(ex.postOnlyLeverages))
	}
	if ex.postOnlyLeverages[0] != 5 || dec.Leverage != 5 || rec.Leverage != 5 {
		t.Fatalf("15%% stop must clamp 10x → 5x: submitted=%dx decision=%dx record=%dx",
			ex.postOnlyLeverages[0], dec.Leverage, rec.Leverage)
	}
	if math.Abs(ex.postOnlyQtys[0]-2.0) > 1e-9 {
		t.Fatalf("clamp must not change the risk budget: qty=%.6f, want 2.0", ex.postOnlyQtys[0])
	}
	if !strings.Contains(strings.Join(dec.PricingNotes, "|"), "leverage stepped down 10x -> 5x to keep liquidation outside 15.00% stop") {
		t.Fatalf("missing clamp note: %v", dec.PricingNotes)
	}

	// A 6% stop keeps 10x (max safe 11x): no clamp, no note.
	ex2 := newP47MockExchange()
	ex2.postOnlyRejectErr = errors.New("post-only would cross (test)")
	now2 := now
	at2 := newP47TestAutoTrader(t, nil, ex2, cfg, &now2)
	dec2 := dec
	dec2.Leverage, dec2.StopLoss, dec2.DecisionStopDist, dec2.PricingNotes = 10, 94.0, 6.0, nil
	_ = at2.executeDecisionWithRecord(&dec2, &store.DecisionAction{})
	if len(ex2.postOnlyLeverages) != 1 || ex2.postOnlyLeverages[0] != 10 || len(dec2.PricingNotes) != 0 {
		t.Fatalf("6%% stop must keep 10x: submitted=%v notes=%v", ex2.postOnlyLeverages, dec2.PricingNotes)
	}
}

type zeroFillMarketMockExchange struct {
	*p47MockExchange
	zeroFillStatus string
}

func (z *zeroFillMarketMockExchange) OpenLong(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.marketOpenCalls++
	// Terminal market order with 0 executed quantity and flat exchange book.
	return map[string]interface{}{
		"orderId":     int64(7701),
		"symbol":      symbol,
		"status":      z.zeroFillStatus,
		"fillStatus":  z.zeroFillStatus,
		"executedQty": 0.0,
		"avgPrice":    0.0,
	}, nil
}

// TestConfirmMarketFillZeroQtyFailsIntentAndP47MonitorResizesPartialTrimmedSL
// covers P2-T1 (MF-35 / C-F08):
//  1. A market entry whose RESULT / GetOrderStatus reports terminal EXPIRED
//     with executedQty == 0 and a flat exchange book marks the lifecycle
//     intent failed ("market_order_zero_fill_expired") and returns
//     ErrMarketZeroFill without placing an orphan STOP_MARKET order (both
//     under P47 exit mode and legacy SL/TP mode).
//  2. When a live P47 position's quantity is manually trimmed on the exchange
//     (e.g. 2.0 SOL -> 1.2 SOL while the existing sized STOP_MARKET still has
//     Quantity = 2.0), checkP47PositionExit detects |2.0 - 1.2| > 0.5*stepSize,
//     cancels the 2.0-sized stop under orderMu, and places a resized 1.2-sized
//     stop at the same target SL without duplicating on subsequent ticks.
func TestConfirmMarketFillZeroQtyFailsIntentAndP47MonitorResizesPartialTrimmedSL(t *testing.T) {
	origFetch := fetchOrderMarketDataFunc
	t.Cleanup(func() { fetchOrderMarketDataFunc = origFetch })
	fetchOrderMarketDataFunc = func(symbol, exchange string) (*market.Data, error) {
		return &market.Data{Symbol: symbol, CurrentPrice: 100.0}, nil
	}

	t.Run("P47 market open EXPIRED with executedQty=0 fails intent and places zero SL orders", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC)
		base := newP47MockExchange()
		base.pollResponses = []map[string]interface{}{
			{"orderId": "7701", "symbol": "SOLUSDT", "status": "EXPIRED", "executedQty": 0.0, "avgPrice": 0.0},
		}
		ex := &zeroFillMarketMockExchange{p47MockExchange: base, zeroFillStatus: "EXPIRED"}

		cfg := store.GetDefaultStrategyConfig("en")
		cfg.RiskControl.MaxPositions = 3
		cfg.RiskControl.MinPositionSize = 12
		cfg.RiskControl.P47ExitMode = true
		cfg.RiskControl.P47MakerEntry = false // market entry under P47 exit mode
		at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

		dec := kernel.Decision{
			Symbol:           "SOLUSDT",
			Action:           "open_long",
			Leverage:         5,
			PositionSizeUSD:  200.0,
			StopLoss:         94.0,
			Confidence:       85,
			DecisionRefPrice: 100.0,
			DecisionStopDist: 6.0,
		}
		err := at.executeDecisionWithRecord(&dec, &store.DecisionAction{})
		if !errors.Is(err, ErrMarketZeroFill) {
			t.Fatalf("expected ErrMarketZeroFill on terminal zero-fill market entry, got: %v", err)
		}
		if ex.sizedSLCalls != 0 || ex.legacySLCalls != 0 || ex.setTPCalls != 0 || len(ex.openOrders) != 0 {
			t.Fatalf("must place 0 protective orders on zero-fill market order: sizedSL=%d legacySL=%d tp=%d openOrders=%+v",
				ex.sizedSLCalls, ex.legacySLCalls, ex.setTPCalls, ex.openOrders)
		}
		active, err := at.store.Lifecycle().ListActiveByTrader(at.id)
		if err != nil || len(active) != 0 {
			t.Fatalf("expected 0 active lifecycles after failed zero-fill intent, got len=%d err=%v (%+v)", len(active), err, active)
		}
		var gotState, gotFailReason string
		if dbErr := at.store.DB().QueryRow(
			"SELECT state, fail_reason FROM position_lifecycles WHERE trader_id = ? AND symbol = ? ORDER BY id DESC LIMIT 1",
			at.id, "SOLUSDT",
		).Scan(&gotState, &gotFailReason); dbErr != nil {
			t.Fatalf("query failed lifecycle row: %v", dbErr)
		}
		if gotState != store.LifecycleStateFailed || gotFailReason != "market_order_zero_fill_expired" {
			t.Fatalf("expected failed lifecycle with market_order_zero_fill_expired, got state=%q fail_reason=%q", gotState, gotFailReason)
		}
	})

	t.Run("legacy market open EXPIRED with executedQty=0 fails intent and places zero SL/TP orders", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 18, 5, 0, 0, time.UTC)
		ex := &zeroFillMarketMockExchange{p47MockExchange: newP47MockExchange(), zeroFillStatus: "EXPIRED"}

		cfg := store.GetDefaultStrategyConfig("en")
		cfg.RiskControl.MaxPositions = 3
		cfg.RiskControl.MinPositionSize = 12
		cfg.RiskControl.P47ExitMode = false
		cfg.RiskControl.P47MakerEntry = false
		at := newWatchdogTestAutoTrader(t, nil, ex, cfg, &now)

		dec := kernel.Decision{
			Symbol:          "SOLUSDT",
			Action:          "open_long",
			Leverage:        5,
			PositionSizeUSD: 200.0,
			StopLoss:        95.0,
			TakeProfit:      115.0,
		}
		err := at.executeDecisionWithRecord(&dec, &store.DecisionAction{})
		if !errors.Is(err, ErrMarketZeroFill) {
			t.Fatalf("expected ErrMarketZeroFill on legacy zero-fill market entry, got: %v", err)
		}
		if ex.legacySLCalls != 0 || ex.setTPCalls != 0 || ex.closeCalls != 0 {
			t.Fatalf("legacy zero-fill must place 0 SL/TP and 0 emergency closes: sl=%d tp=%d close=%d",
				ex.legacySLCalls, ex.setTPCalls, ex.closeCalls)
		}
	})

	t.Run("P47 monitor resizes fixed-qty SL after manual partial trim without duplicating on next tick", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 18, 10, 0, 0, time.UTC)
		ex := newP47MockExchange()
		ex.stepSize = 0.1
		ex.pollResponses = []map[string]interface{}{
			{"orderId": "1001", "symbol": "SOLUSDT", "status": "FILLED", "executedQty": 2.0, "avgPrice": 100.0},
		}

		cfg := store.GetDefaultStrategyConfig("en")
		cfg.RiskControl.MaxPositions = 3
		cfg.RiskControl.MinPositionSize = 12
		cfg.RiskControl.P47ExitMode = true
		cfg.RiskControl.P47MakerEntry = false
		cfg.RiskControl.P47TimeExitHours = 12
		at := newP47TestAutoTrader(t, nil, ex, cfg, &now)

		dec := kernel.Decision{
			Symbol:           "SOLUSDT",
			Action:           "open_long",
			Leverage:         5,
			PositionSizeUSD:  200.0, // 2.0 SOL @ 100.0
			StopLoss:         94.0,
			DecisionRefPrice: 100.0,
			DecisionStopDist: 6.0,
		}
		if err := at.executeDecisionWithRecord(&dec, &store.DecisionAction{}); err != nil {
			t.Fatalf("initial P47 market open failed: %v", err)
		}
		if ex.sizedSLCalls != 1 || math.Abs(ex.sizedSLQtys[0]-2.0) > 1e-9 {
			t.Fatalf("expected initial 2.0-sized SL, got calls=%d qtys=%v", ex.sizedSLCalls, ex.sizedSLQtys)
		}
		initialSLID := ex.openOrders[0].OrderID

		// User manually trims 0.8 SOL on Binance, leaving 1.2 SOL live while the 2.0-sized SL is still working.
		ex.mu.Lock()
		ex.positions[0]["positionAmt"] = 1.2
		ex.mu.Unlock()

		now = now.Add(time.Minute)
		at.checkPositionDrawdown()

		if ex.cancelSLCalls != 1 {
			t.Fatalf("expected stale 2.0-sized SL cancelled once, got cancelSLCalls=%d", ex.cancelSLCalls)
		}
		if ex.sizedSLCalls != 2 || math.Abs(ex.sizedSLQtys[1]-1.2) > 1e-9 || math.Abs(ex.sizedSLPrices[1]-94.0) > 1e-9 {
			t.Fatalf("expected resized 1.2-sized SL @ 94.0, got calls=%d qtys=%v prices=%v",
				ex.sizedSLCalls, ex.sizedSLQtys, ex.sizedSLPrices)
		}
		if len(ex.openOrders) != 1 || math.Abs(ex.openOrders[0].Quantity-1.2) > 1e-9 || ex.openOrders[0].OrderID == initialSLID {
			t.Fatalf("expected single working 1.2-sized SL replacing %s, got openOrders=%+v", initialSLID, ex.openOrders)
		}
		lc, err := at.store.Lifecycle().OpenBySymbolSide(at.id, "SOLUSDT", "LONG")
		if err != nil || lc == nil || lc.SLOrderID != ex.openOrders[0].OrderID || !lc.StopConfirmed {
			t.Fatalf("expected persisted lifecycle SLOrderID updated to %s with StopConfirmed=true, got %+v (err=%v)",
				ex.openOrders[0].OrderID, lc, err)
		}

		// Subsequent 1m tick with unchanged 1.2 SOL position must NOT cancel or re-place the SL.
		now = now.Add(time.Minute)
		at.checkPositionDrawdown()
		if ex.cancelSLCalls != 1 || ex.sizedSLCalls != 2 {
			t.Fatalf("steady-state tick must not churn resized SL: cancelSLCalls=%d sizedSLCalls=%d",
				ex.cancelSLCalls, ex.sizedSLCalls)
		}
	})
}
