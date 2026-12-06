package trader

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"nofx/kernel"
	"nofx/store"
	"nofx/trader/types"
)

// --- fakes -------------------------------------------------------------------

type p32FakeGridTrader struct {
	positions    []map[string]interface{}
	positionsErr error
	closeErr     error
	cancelled    []string
	cancelAll    int
	closedLong   []float64
	closedShort  []float64
}

func (f *p32FakeGridTrader) GetBalance() (map[string]interface{}, error) {
	return map[string]interface{}{"total_equity": 1000.0}, nil
}
func (f *p32FakeGridTrader) GetPositions() ([]map[string]interface{}, error) {
	return f.positions, f.positionsErr
}
func (f *p32FakeGridTrader) OpenLong(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	return map[string]interface{}{}, nil
}
func (f *p32FakeGridTrader) OpenShort(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	return map[string]interface{}{}, nil
}
func (f *p32FakeGridTrader) CloseLong(symbol string, quantity float64) (map[string]interface{}, error) {
	f.closedLong = append(f.closedLong, quantity)
	return map[string]interface{}{}, f.closeErr
}
func (f *p32FakeGridTrader) CloseShort(symbol string, quantity float64) (map[string]interface{}, error) {
	f.closedShort = append(f.closedShort, quantity)
	return map[string]interface{}{}, f.closeErr
}
func (f *p32FakeGridTrader) SetLeverage(symbol string, leverage int) error { return nil }
func (f *p32FakeGridTrader) SetMarginMode(symbol string, isCrossMargin bool) error {
	return nil
}
func (f *p32FakeGridTrader) GetMarketPrice(symbol string) (float64, error) { return 100, nil }
func (f *p32FakeGridTrader) SetStopLoss(symbol string, positionSide string, quantity, stopPrice float64) error {
	return nil
}
func (f *p32FakeGridTrader) SetTakeProfit(symbol string, positionSide string, quantity, takeProfitPrice float64) error {
	return nil
}
func (f *p32FakeGridTrader) CancelStopLossOrders(symbol string) error   { return nil }
func (f *p32FakeGridTrader) CancelTakeProfitOrders(symbol string) error { return nil }
func (f *p32FakeGridTrader) CancelStopOrders(symbol string) error       { return nil }
func (f *p32FakeGridTrader) CancelAllOrders(symbol string) error {
	f.cancelAll++
	return nil
}
func (f *p32FakeGridTrader) FormatQuantity(symbol string, quantity float64) (string, error) {
	return fmt.Sprintf("%v", quantity), nil
}
func (f *p32FakeGridTrader) GetOrderStatus(symbol string, orderID string) (map[string]interface{}, error) {
	return map[string]interface{}{"status": "NEW"}, nil
}
func (f *p32FakeGridTrader) GetClosedPnL(startTime time.Time, limit int) ([]types.ClosedPnLRecord, error) {
	return nil, nil
}
func (f *p32FakeGridTrader) GetOpenOrders(symbol string) ([]types.OpenOrder, error) {
	return nil, nil
}
func (f *p32FakeGridTrader) PlaceLimitOrder(req *types.LimitOrderRequest) (*types.LimitOrderResult, error) {
	return &types.LimitOrderResult{OrderID: "new-1", Status: "NEW"}, nil
}
func (f *p32FakeGridTrader) CancelOrder(symbol, orderID string) error {
	f.cancelled = append(f.cancelled, orderID)
	return nil
}
func (f *p32FakeGridTrader) GetOrderBook(symbol string, depth int) ([][]float64, [][]float64, error) {
	return nil, nil, nil
}

func p32GridAutoTrader(fake *p32FakeGridTrader) *AutoTrader {
	gc := &store.GridStrategyConfig{Symbol: "BTCUSDT", GridCount: 10, Leverage: 5, TotalInvestment: 1000}
	at := &AutoTrader{
		id:     "p32-grid-trader",
		trader: fake,
	}
	at.config.StrategyConfig = &store.StrategyConfig{StrategyType: "grid_trading", GridConfig: gc}
	at.gridState = NewGridState(gc)
	return at
}

// --- #11: latch cancels resting orders, once per latch ------------------------

func TestP32BreakerLatchCancelsGridOrdersOnce(t *testing.T) {
	fake := &p32FakeGridTrader{}
	at := p32GridAutoTrader(fake)
	at.gridState.OrderBook["ord-1"] = 0
	at.gridState.OrderBook["ord-2"] = 1

	at.cancelGridOrdersOnBreakerLatch()
	if len(fake.cancelled) != 2 {
		t.Fatalf("latch must cancel both tracked orders, got %v", fake.cancelled)
	}
	if fake.cancelAll != 1 {
		t.Fatalf("latch must run one bulk sweep, got %d", fake.cancelAll)
	}

	// Second call while still latched: no repeat cancellation.
	at.cancelGridOrdersOnBreakerLatch()
	if len(fake.cancelled) != 2 || fake.cancelAll != 1 {
		t.Errorf("cancellation must run once per latch, got cancelled=%v cancelAll=%d", fake.cancelled, fake.cancelAll)
	}

	// Re-arm (breaker cleared) → a later latch cancels again.
	at.gridState.mu.Lock()
	at.gridState.BreakerCancelDone = false
	at.gridState.mu.Unlock()
	at.gridState.OrderBook["ord-3"] = 2
	at.cancelGridOrdersOnBreakerLatch()
	if len(fake.cancelled) != 3 || fake.cancelAll != 2 {
		t.Errorf("re-armed latch must cancel again, got cancelled=%v cancelAll=%d", fake.cancelled, fake.cancelAll)
	}
}

// --- #43: unknown equity fails the grid gate closed ---------------------------

func TestP32GridGateFailsClosedOnUnknownEquity(t *testing.T) {
	kv := newFakeDailyLossKV()
	breaker := breakerAt(kv, 5, dayOne)
	breaker.Evaluate(1000) // healthy, untripped

	gc := &store.GridStrategyConfig{Symbol: "BTCUSDT", GridCount: 10}
	gs := NewGridState(gc)
	gs.BreakerEquityUnknown = true
	at := &AutoTrader{dailyLossBreaker: breaker, gridState: gs}

	if !at.gridOpenBlocked("place_buy_limit") {
		t.Error("opens must be blocked while equity is unknown (fail-closed, #43)")
	}
	if at.gridOpenBlocked("close_long") || at.gridOpenBlocked("cancel_order") {
		t.Error("risk-reducing actions must never be gated")
	}

	gs.mu.Lock()
	gs.BreakerEquityUnknown = false
	gs.mu.Unlock()
	if at.gridOpenBlocked("place_buy_limit") {
		t.Error("opens must pass once equity is known and the breaker is untripped")
	}
}

// --- #12: grid risk state persists across a simulated restart -----------------

func TestP32GridRiskStateSurvivesRestart(t *testing.T) {
	st, err := store.New(t.TempDir() + "/nofx.db")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()

	gc := &store.GridStrategyConfig{Symbol: "BTCUSDT", GridCount: 10}
	at := &AutoTrader{id: "p32-restart", store: st, gridState: NewGridState(gc)}
	at.gridState.IsPaused = true
	at.gridState.PeakEquity = 1234.5
	at.gridState.MaxDrawdown = 17.25
	at.gridState.DailyPnL = -88.5
	at.gridState.TotalProfit = 250
	at.gridState.TotalTrades = 9
	at.persistGridRiskState()

	// Simulated restart: brand-new state, then restore.
	at2 := &AutoTrader{id: "p32-restart", store: st, gridState: NewGridState(gc)}
	if at2.gridState.IsPaused || at2.gridState.PeakEquity != 0 {
		t.Fatal("fresh state must start zeroed (fixture sanity)")
	}
	at2.restoreGridRiskState()
	gs := at2.gridState
	if !gs.IsPaused {
		t.Error("paused state must survive restart (#12)")
	}
	if gs.PeakEquity != 1234.5 || gs.MaxDrawdown != 17.25 || gs.DailyPnL != -88.5 {
		t.Errorf("risk accounting must survive restart: peak=%v dd=%v daily=%v", gs.PeakEquity, gs.MaxDrawdown, gs.DailyPnL)
	}
	if gs.TotalProfit != 250 || gs.TotalTrades != 9 {
		t.Errorf("lifetime stats must survive restart: profit=%v trades=%d", gs.TotalProfit, gs.TotalTrades)
	}
}

// --- #45: emergency exit honesty ----------------------------------------------

func TestP32EmergencyExitUsesSideFieldAndPropagatesErrors(t *testing.T) {
	// Side field says short while the amount is positive: the side
	// field must win (pre-P32 the sign decided).
	fake := &p32FakeGridTrader{positions: []map[string]interface{}{
		{"symbol": "BTCUSDT", "positionAmt": 0.5, "side": "short"},
		{"symbol": "ETHUSDT", "positionAmt": 2.0, "side": "long"}, // other symbol: untouched
	}}
	at := p32GridAutoTrader(fake)
	if err := at.emergencyExit("test"); err != nil {
		t.Fatalf("emergencyExit: %v", err)
	}
	if len(fake.closedShort) != 1 || fake.closedShort[0] != 0.5 {
		t.Errorf("short position must be closed via CloseShort(0.5), got %v", fake.closedShort)
	}
	if len(fake.closedLong) != 0 {
		t.Errorf("no long close expected, got %v", fake.closedLong)
	}
	if !at.gridState.IsPaused {
		t.Error("grid must be paused after emergency exit")
	}

	// A failing close surfaces as an error, not a blanket nil.
	fake2 := &p32FakeGridTrader{
		positions: []map[string]interface{}{
			{"symbol": "BTCUSDT", "positionAmt": 1.0, "side": "long"},
		},
		closeErr: errors.New("exchange down"),
	}
	at2 := p32GridAutoTrader(fake2)
	err := at2.emergencyExit("test")
	if err == nil || !strings.Contains(err.Error(), "exchange down") {
		t.Errorf("close failure must propagate, got %v", err)
	}

	// A positions-read failure also surfaces.
	fake3 := &p32FakeGridTrader{positionsErr: errors.New("read fail")}
	at3 := p32GridAutoTrader(fake3)
	if err := at3.emergencyExit("test"); err == nil {
		t.Error("GetPositions failure must propagate, not silently skip closing")
	}
}

// --- #46: decision records reflect execution outcomes --------------------------

func TestP32GridDecisionRecordReflectsOutcomes(t *testing.T) {
	st, err := store.New(t.TempDir() + "/nofx.db")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()

	at := &AutoTrader{id: "p32-records", store: st}
	fd := &kernel.FullDecision{Decisions: []kernel.Decision{
		{Action: "place_buy_limit", Symbol: "BTCUSDT"},
		{Action: "close_long", Symbol: "BTCUSDT"},
	}}
	at.saveGridDecisionRecord(fd, []error{nil, errors.New("circuit breaker tripped")})

	records, err := st.Decision().GetLatestRecords("p32-records", 1)
	if err != nil || len(records) != 1 {
		t.Fatalf("read back records: %v (%d)", err, len(records))
	}
	rec := records[0]
	if rec.Success {
		t.Error("a cycle with a blocked action must not record Success=true (#46)")
	}
	if len(rec.Decisions) != 2 {
		t.Fatalf("expected 2 action records, got %d", len(rec.Decisions))
	}
	if !rec.Decisions[0].Success {
		t.Error("executed action must record Success=true")
	}
	if rec.Decisions[1].Success || rec.Decisions[1].Error == "" {
		t.Errorf("blocked action must record Success=false with an error, got %+v", rec.Decisions[1])
	}

	// All-executed cycle records success.
	at.saveGridDecisionRecord(fd, []error{nil, nil})
	records, err = st.Decision().GetLatestRecords("p32-records", 1)
	if err != nil || len(records) != 1 {
		t.Fatalf("read back records: %v", err)
	}
	if !records[0].Success {
		t.Error("fully executed cycle must record Success=true")
	}
}

// --- #42: breaker persistence failures surface and retry -----------------------

type p32FailingKV struct {
	attempts int
	data     map[string]string
}

func (f *p32FailingKV) GetSystemConfig(key string) (string, error) {
	return f.data[key], nil
}
func (f *p32FailingKV) SetSystemConfig(key, value string) error {
	f.attempts++
	return errors.New("disk full")
}

func TestP32BreakerPersistFailureRetriesAndLatchHolds(t *testing.T) {
	kv := &p32FailingKV{data: map[string]string{}}
	b := NewDailyLossBreaker("trader-p32", 5, kv)
	b.nowFn = func() time.Time { return dayOne }

	b.Evaluate(1000) // day-start snapshot persist fails
	if kv.attempts == 0 {
		t.Fatal("fixture: persist must have been attempted")
	}
	st := b.Evaluate(900) // trips; persist fails again
	if !st.Tripped {
		t.Fatal("breaker must trip on the numbers regardless of persistence")
	}
	if !b.Status().Tripped {
		t.Error("the in-memory latch must hold even though persistence failed (#42)")
	}
	before := kv.attempts
	b.Evaluate(900)
	if kv.attempts <= before {
		t.Error("a failed persist must be retried on the next evaluation (#42)")
	}
}
