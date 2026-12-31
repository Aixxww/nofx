package trader

import (
	"errors"
	"sync"
	"testing"
	"time"

	"nofx/kernel"
	"nofx/store"
	"nofx/trader/binance"
	tradertypes "nofx/trader/types"
)

func p44Params() protectorParams {
	return protectorParams{
		Mode:         "live",
		TriggerR:     1.0,
		PartialRatio: 0.5,
		BEBufferR:    0.05,
		TrailStartR:  1.2,
		TrailOffsetR: 0.5,
	}
}

func TestProtectorBelowTrigger(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 101, PeakPrice: 101,
		StopLoss: 98, Quantity: 100,
	}, p44Params())
	if dec.Triggered {
		t.Fatalf("0.5R peak must not trigger: %+v", dec)
	}
}

func TestProtectorTriggerPartialAndBE(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 102.1, PeakPrice: 102.1,
		StopLoss: 98, TakeProfit: 104, Quantity: 100,
	}, p44Params())
	if !dec.Triggered || dec.PartialQty != 50 {
		t.Fatalf("expected partial 50 at trigger, got %+v", dec)
	}
	if dec.NewStop != 100.1 || dec.NewStage != 1 {
		t.Fatalf("expected BE stop 100.1 stage 1, got stop=%v stage=%d", dec.NewStop, dec.NewStage)
	}
}

func TestProtectorPartialSkippedBelowMinNotional(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 102.1, PeakPrice: 102.1,
		StopLoss: 98, Quantity: 0.1, // ~$10 total — cannot split
	}, p44Params())
	if !dec.Triggered || dec.PartialQty != 0 || dec.NewStop != 100.1 {
		t.Fatalf("expected breakeven-only trigger, got %+v", dec)
	}
}

func TestProtectorBEOnlyMode(t *testing.T) {
	p := p44Params()
	p.PartialRatio = 0
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 102.1, PeakPrice: 102.1,
		StopLoss: 98, Quantity: 100,
	}, p)
	if !dec.Triggered || dec.PartialQty != 0 || dec.NewStop != 100.1 {
		t.Fatalf("expected BE-only trigger, got %+v", dec)
	}
}

func TestProtectorTrailRatchet(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 102.8, PeakPrice: 103,
		StopLoss: 98, Quantity: 50, Stage: 1, ActiveStop: 100.1,
	}, p44Params())
	// peak 1.5R >= trail start 1.2R: stop = 103 - 0.5*2 = 102.
	if !dec.Triggered || dec.NewStop != 102 || dec.NewStage != 2 {
		t.Fatalf("expected trail stop 102 stage 2, got %+v", dec)
	}
}

func TestProtectorNoChurnBelowTrail(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 102.0, PeakPrice: 102.1,
		StopLoss: 98, Quantity: 50, Stage: 1, ActiveStop: 100.1,
	}, p44Params())
	if dec.Triggered {
		t.Fatalf("stage-1 position below trail start must not churn: %+v", dec)
	}
}

func TestProtectorGapPastTrailStart(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 103.5, PeakPrice: 103.5,
		StopLoss: 98, Quantity: 100,
	}, p44Params())
	// peak 1.75R: partial fires and the stop lands on the trail
	// (103.5 - 1.0 = 102.5), not on bare breakeven.
	if !dec.Triggered || dec.PartialQty != 50 || dec.NewStop != 102.5 || dec.NewStage != 2 {
		t.Fatalf("expected gap-to-trail decision, got %+v", dec)
	}
}

func TestProtectorShort(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "short", EntryPrice: 100, MarkPrice: 97.9, PeakPrice: 97.9,
		StopLoss: 102, Quantity: 100,
	}, p44Params())
	if !dec.Triggered || dec.PartialQty != 50 || dec.NewStop != 99.9 {
		t.Fatalf("expected short partial + BE 99.9, got %+v", dec)
	}
}

func TestProtectorNoPlanNoAction(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 110, PeakPrice: 110,
		StopLoss: 0, Quantity: 100,
	}, p44Params())
	if dec.Triggered {
		t.Fatalf("no planned stop = no protector action, got %+v", dec)
	}
}

func TestSummarizeSkipsBlockedActions(t *testing.T) {
	record := &store.DecisionRecord{Success: true}
	record.Decisions = []store.DecisionAction{
		{Action: "close_long", Symbol: "ENAUSDT", Blocked: true, Error: "trade throttle"},
	}
	summarizeDecisionExecution(record)
	if !record.Success {
		t.Fatal("a cycle whose only action was gate-blocked must not be marked failed")
	}
	record.Decisions = append(record.Decisions, store.DecisionAction{Action: "open_long", Symbol: "XUSDT", Success: false, Error: "boom"})
	summarizeDecisionExecution(record)
	if record.Success {
		t.Fatal("a real execution failure must still mark the cycle failed")
	}
}

// --- P44 audit-fix regressions (agy audit 2026-12-10, NO-GO fixes) ---

func TestProtectorStalePeakDoesNotArm(t *testing.T) {
	// F-02: peak 1.05R was printed earlier; the price has since
	// faded to -0.25R. Arming now would market-close a partial at a
	// loss and place the breakeven stop above the market (-2021 →
	// emergency close). The protector must wait for a live trigger.
	ev := protectorEval{Side: "long", EntryPrice: 100, MarkPrice: 99.5, PeakPrice: 102.1, StopLoss: 98, TakeProfit: 110, Quantity: 10, Stage: 0}
	dec := evaluateProtector(ev, p44Params())
	if dec.Triggered {
		t.Fatalf("stale peak must not arm, got %+v", dec)
	}
	// And when the price carries the trigger again, it arms.
	ev.MarkPrice = 102.4 // curR 1.2R
	dec = evaluateProtector(ev, p44Params())
	if !dec.Triggered || dec.PartialQty != 5 {
		t.Fatalf("live trigger should arm with partial 5, got %+v", dec)
	}
}

func TestProtectorGapThroughTrailSkipsPlacement(t *testing.T) {
	// F-02 (stage >= 1): peak 2.0R implies a trail stop at 103, but
	// the mark has already gapped to 101 — placing 103 would -2021.
	// The active breakeven stop (100.1) must remain in force.
	ev := protectorEval{Side: "long", EntryPrice: 100, MarkPrice: 101, PeakPrice: 104, StopLoss: 98, TakeProfit: 110, Quantity: 5, Stage: 1, ActiveStop: 100.1}
	dec := evaluateProtector(ev, p44Params())
	if dec.Triggered {
		t.Fatalf("gap-through must skip placement, got %+v", dec)
	}
	// Control: mark above the trailed level → ratchet proceeds.
	ev.MarkPrice = 103.5
	dec = evaluateProtector(ev, p44Params())
	if !dec.Triggered || dec.NewStop != 103 {
		t.Fatalf("ratchet should place 103, got %+v", dec)
	}
}

func TestProtectorConfigSafetyFloors(t *testing.T) {
	// F-09: hostile-but-clampable config values must be floored to
	// safe ones: trigger 0.05 → 0.2, BE buffer 0.5 → trigger-0.05,
	// trail offset 0.01 → 0.1.
	cfg := store.StrategyConfig{}
	cfg.RiskControl.ProtectorMode = "live"
	cfg.RiskControl.ProtectorTriggerR = 0.05
	cfg.RiskControl.ProtectorBEBufferR = 0.5
	cfg.RiskControl.ProtectorTrailOffsetR = 0.01
	at := &AutoTrader{config: AutoTraderConfig{StrategyConfig: &cfg}}
	p, ok := at.protectorConfig()
	if !ok {
		t.Fatal("protector should be enabled")
	}
	if p.TriggerR != 0.2 || p.TrailOffsetR != 0.1 || p.BEBufferR > p.TriggerR-0.05+1e-9 {
		t.Fatalf("floors not applied: %+v", p)
	}
}

func fadeTestLifecycle(t *testing.T, at *AutoTrader, symbol, side string, entry, stop, peak float64) {
	t.Helper()
	lc := &store.PositionLifecycle{TraderID: "trader-1", Symbol: symbol, Side: side, StopLoss: stop, TakeProfit: 1}
	if err := at.store.Lifecycle().CreateIntent(lc); err != nil {
		t.Fatalf("create intent: %v", err)
	}
	if err := at.store.Lifecycle().MarkFilled(lc.ID, 1, entry, 1, 1, "ord-1"); err != nil {
		t.Fatalf("mark filled: %v", err)
	}
	if peak != 0 {
		if err := at.store.GormDB().Model(&store.PositionLifecycle{}).Where("id = ?", lc.ID).Update("peak_price", peak).Error; err != nil {
			t.Fatalf("set peak: %v", err)
		}
	}
}

func TestFadeExemptionShortWithoutPeakStaysThrottled(t *testing.T) {
	// F-06: a fresh underwater short has PeakPrice = 0; the old
	// code fabricated peakR = (100-0)/2 = +50R and exempted it from
	// minute zero. Must stay throttled now.
	at := newLifecycleTestTrader(t)
	fadeTestLifecycle(t, at, "BTCUSDT", "SHORT", 100, 102, 0)
	pos := &kernel.PositionInfo{Symbol: "BTCUSDT", EntryPrice: 100, MarkPrice: 101}
	if at.positionFadedFromPeak("BTCUSDT", "short", pos, 20*time.Minute) {
		t.Fatal("short with no recorded peak must not be fade-exempt")
	}
}

func TestFadeExemptionLongPeakAndHoldFloor(t *testing.T) {
	// Positive control + F-12 hold floor: peak +0.6R faded to
	// +0.05R is exempt at 20m held, but not at 10m (wick guard).
	at := newLifecycleTestTrader(t)
	fadeTestLifecycle(t, at, "ETHUSDT", "LONG", 100, 98, 101.2)
	pos := &kernel.PositionInfo{Symbol: "ETHUSDT", EntryPrice: 100, MarkPrice: 100.1}
	if !at.positionFadedFromPeak("ETHUSDT", "long", pos, 20*time.Minute) {
		t.Fatal("faded winner at 20m should be exempt")
	}
	if at.positionFadedFromPeak("ETHUSDT", "long", pos, 10*time.Minute) {
		t.Fatal("fade exemption must respect the 15m hold floor")
	}
}

// --- P45 final-audit defect regressions (D-02, D-04, D-05, D-06, D-09, D-11) ---

type p45MockTrader struct {
	tradertypes.Trader
	positions        []map[string]interface{}
	positionsErr     error
	openOrders       []tradertypes.OpenOrder
	openOrdersErr    error
	marketPrice      float64
	marketPriceErr   error
	stepSize         float64
	stepSizeErr      error
	hasStepSize      bool
	tickSize         float64
	tickSizeErr      error
	hasTickSize      bool
	closeErr         error
	closeFn          func(symbol string, qty float64) error
	cancelSLErr      error
	setSLErr         error
	setTPErr         error
	cancelAllErr     error
	closeCalls       int
	closeQtys        []float64
	cancelSLCalls    int
	setSLCalls       int
	setSLQtys        []float64
	setSLPrices      []float64
	cancelAllCalls   int
	invalidations    int
}

func (m *p45MockTrader) InvalidatePositionCache() { m.invalidations++ }
func (m *p45MockTrader) GetPositions() ([]map[string]interface{}, error) {
	if m.positionsErr != nil {
		return nil, m.positionsErr
	}
	return m.positions, nil
}
func (m *p45MockTrader) GetOpenOrders(string) ([]tradertypes.OpenOrder, error) {
	if m.openOrdersErr != nil {
		return nil, m.openOrdersErr
	}
	return m.openOrders, nil
}
func (m *p45MockTrader) GetMarketPrice(string) (float64, error) {
	if m.marketPriceErr != nil {
		return 0, m.marketPriceErr
	}
	return m.marketPrice, nil
}
func (m *p45MockTrader) GetSymbolStepSize(symbol string) (float64, error) {
	if m.stepSizeErr != nil {
		return 0, m.stepSizeErr
	}
	if m.hasStepSize {
		return m.stepSize, nil
	}
	return 0.001, nil
}
func (m *p45MockTrader) GetSymbolTickSize(symbol string) (float64, int, error) {
	if m.tickSizeErr != nil {
		return 0, 0, m.tickSizeErr
	}
	if m.hasTickSize {
		return m.tickSize, 2, nil
	}
	return 0.01, 2, nil
}
func (m *p45MockTrader) CloseLong(symbol string, qty float64) (map[string]interface{}, error) {
	m.closeCalls++
	m.closeQtys = append(m.closeQtys, qty)
	if m.closeFn != nil {
		if err := m.closeFn(symbol, qty); err != nil {
			return nil, err
		}
		return map[string]interface{}{"status": "filled"}, nil
	}
	if m.closeErr != nil {
		return nil, m.closeErr
	}
	if qty == 0 {
		m.positions = nil
	}
	return map[string]interface{}{"status": "filled"}, nil
}
func (m *p45MockTrader) CloseShort(symbol string, qty float64) (map[string]interface{}, error) {
	return m.CloseLong(symbol, qty)
}
func (m *p45MockTrader) CancelStopLossOrders(string) error {
	m.cancelSLCalls++
	return m.cancelSLErr
}
func (m *p45MockTrader) CancelStopLossOrdersForSide(string, string) error {
	m.cancelSLCalls++
	return m.cancelSLErr
}
func (m *p45MockTrader) SetStopLoss(_ string, _ string, qty, price float64) error {
	m.setSLCalls++
	m.setSLQtys = append(m.setSLQtys, qty)
	m.setSLPrices = append(m.setSLPrices, price)
	return m.setSLErr
}
func (m *p45MockTrader) SetTakeProfit(string, string, float64, float64) error {
	return m.setTPErr
}
func (m *p45MockTrader) CancelAllOrders(string) error {
	m.cancelAllCalls++
	return m.cancelAllErr
}

func setupProtectorTestLC(t *testing.T, at *AutoTrader, stage int, activeStop, peakR float64) *store.PositionLifecycle {
	t.Helper()
	lc := &store.PositionLifecycle{
		TraderID: "trader-1", Symbol: "BTCUSDT", Side: "LONG",
		StopLoss: 98, TakeProfit: 110,
	}
	if err := at.store.Lifecycle().CreateIntent(lc); err != nil {
		t.Fatalf("create intent: %v", err)
	}
	if err := at.store.Lifecycle().MarkFilled(lc.ID, 1, 100, 100, time.Now().Add(-30*time.Minute).UnixMilli(), "ord-1"); err != nil {
		t.Fatalf("mark filled: %v", err)
	}
	if stage != 0 || activeStop != 0 || peakR != 0 {
		if err := at.store.Lifecycle().UpdateProtector(lc.ID, stage, activeStop, peakR); err != nil {
			t.Fatalf("update protector: %v", err)
		}
	}
	row, err := at.store.Lifecycle().OpenBySymbolSide("trader-1", "BTCUSDT", "LONG")
	if err != nil || row == nil {
		t.Fatalf("reload lc: %v %v", row, err)
	}
	return row
}

// D-02: stage>=1 with ProtectorStopPrice<=0 must verify exchange stop via
// GetOpenOrders or emergency-close immediately instead of assuming planned SL stands.
func TestProtectorRecoveryStage1NoStopEmergencyCloses(t *testing.T) {
	at := newLifecycleTestTrader(t)
	mock := &p45MockTrader{
		positions:   []map[string]interface{}{livePos("BTCUSDT", "long", 100, 50)},
		marketPrice: 99.5, // pulled back below BE 100.1
	}
	mock.positions[0]["markPrice"] = 99.5
	at.trader = mock
	setupProtectorTestLC(t, at, 1, 0, 1.1)

	closed, _ := at.checkProtector(mock.positions[0], p44Params())
	if !closed {
		t.Fatal("expected naked stage=1 position with no exchange stop to emergency-close")
	}
	if mock.closeCalls != 1 {
		t.Fatalf("expected 1 emergency close call, got %d", mock.closeCalls)
	}
}

func TestProtectorRecoveryStage1ExistingStopHealsDB(t *testing.T) {
	at := newLifecycleTestTrader(t)
	mock := &p45MockTrader{
		positions:   []map[string]interface{}{livePos("BTCUSDT", "long", 100, 50)},
		marketPrice: 99.5,
		openOrders: []tradertypes.OpenOrder{
			{Symbol: "BTCUSDT", PositionSide: "LONG", Type: "STOP_MARKET", StopPrice: 100.1},
		},
	}
	mock.positions[0]["markPrice"] = 99.5
	at.trader = mock
	lc := setupProtectorTestLC(t, at, 1, 0, 1.1)

	closed, _ := at.checkProtector(mock.positions[0], p44Params())
	if closed {
		t.Fatal("must not emergency-close when exchange STOP_MARKET exists")
	}
	if mock.closeCalls != 0 {
		t.Fatalf("expected 0 close calls, got %d", mock.closeCalls)
	}
	healed, _ := at.store.Lifecycle().OpenBySymbolSide("trader-1", "BTCUSDT", "LONG")
	if healed == nil || healed.ID != lc.ID || healed.ProtectorStopPrice != 100.1 {
		t.Fatalf("expected DB healed to ProtectorStopPrice=100.1, got %+v", healed)
	}
}

func TestProtectorStopFailurePersistsZeroNotStaleStop(t *testing.T) {
	at := newLifecycleTestTrader(t)
	p := p44Params()
	p.PartialRatio = 0
	mock := &p45MockTrader{
		positions:   []map[string]interface{}{livePos("BTCUSDT", "long", 100, 100)},
		marketPrice: 102.5,
		setSLErr:    errors.New("-2021 immediate trigger"),
		closeErr:    errors.New("transient close error"),
	}
	mock.positions[0]["markPrice"] = 102.5
	at.trader = mock
	// Prior stagnation floor stop 99.2 was cancelled by replaceProtectorStop.
	setupProtectorTestLC(t, at, 0, 99.2, 0.2)

	closed, _ := at.checkProtector(mock.positions[0], p)
	if closed {
		t.Fatal("emergency close failed, closed should be false")
	}
	after, _ := at.store.Lifecycle().OpenBySymbolSide("trader-1", "BTCUSDT", "LONG")
	if after == nil || after.ProtectorStopPrice != 0 || after.ProtectorStage != 2 {
		t.Fatalf("expected ProtectorStage=2 and ProtectorStopPrice=0 (not stale 99.2), got %+v", after)
	}
}

// D-04: contract price mismatch and list error must not cancel/dump healthy stop.
func TestProtectorContractPriceMismatchSkipsWithoutCancelling(t *testing.T) {
	at := newLifecycleTestTrader(t)
	mock := &p45MockTrader{
		positions:   []map[string]interface{}{livePos("BTCUSDT", "long", 100, 50)},
		marketPrice: 101.9, // contract/last price below trail stop 102.0
	}
	mock.positions[0]["markPrice"] = 102.5
	at.trader = mock
	// Peak 103 (1.5R) -> trail stop = 103 - 0.5*2 = 102.0
	lc := setupProtectorTestLC(t, at, 1, 100.1, 1.5)
	_ = at.store.Lifecycle().UpdatePeak(lc.ID, 15, 3, 103)

	closed, _ := at.checkProtector(mock.positions[0], p44Params())
	if closed {
		t.Fatal("must not close on contract-price mismatch")
	}
	if mock.cancelSLCalls != 0 || mock.setSLCalls != 0 || mock.closeCalls != 0 {
		t.Fatalf("expected zero exchange mutations on contract-price mismatch, got cancel=%d set=%d close=%d",
			mock.cancelSLCalls, mock.setSLCalls, mock.closeCalls)
	}
}

func TestProtectorListErrorDoesNotEmergencyClose(t *testing.T) {
	at := newLifecycleTestTrader(t)
	p := p44Params()
	p.PartialRatio = 0
	mock := &p45MockTrader{
		positions:   []map[string]interface{}{livePos("BTCUSDT", "long", 100, 100)},
		marketPrice: 102.5,
		cancelSLErr: binance.ErrStopListFailed,
	}
	mock.positions[0]["markPrice"] = 102.5
	at.trader = mock
	setupProtectorTestLC(t, at, 0, 0, 0)

	closed, _ := at.checkProtector(mock.positions[0], p)
	if closed || mock.closeCalls != 0 {
		t.Fatalf("list error before cancel must not emergency-close, closed=%v closeCalls=%d", closed, mock.closeCalls)
	}
}

// D-05: post-floor min-notional degradation, non-10x stepSize flooring, fail-closed on error.
func TestQuantizePartialDownPostFloorMinNotional(t *testing.T) {
	mock := &p45MockTrader{hasStepSize: true, stepSize: 1}
	at := &AutoTrader{trader: mock}
	// fullQty=3, qty=1.5, mark=8.20: unquantized $12.30 >= $12, floored 1.0 * $8.20 = $8.20 < $12 -> 0.
	if got := at.quantizePartialDown("XYZUSDT", 1.5, 3, 8.20); got != 0 {
		t.Fatalf("post-floor below min notional = %v, want 0 (degrade to BE-only)", got)
	}
}

func TestQuantizePartialDownStepSizeFlooring(t *testing.T) {
	mock := &p45MockTrader{hasStepSize: true, stepSize: 5}
	at := &AutoTrader{trader: mock}
	// step=5, fullQty=25, qty=12.5, mark=2.0 -> floors to 10 ($20 >= $12, remain 15 = $30 >= $12).
	if got := at.quantizePartialDown("FIVEUSDT", 12.5, 25, 2.0); got != 10 {
		t.Fatalf("step=5 floored = %v, want 10", got)
	}
	// step=5, fullQty=15, qty=7.5, mark=2.0 -> floors to 5 ($10 < $12) -> 0.
	if got := at.quantizePartialDown("FIVEUSDT", 7.5, 15, 2.0); got != 0 {
		t.Fatalf("step=5 post-floor < $12 = %v, want 0", got)
	}
}

func TestQuantizePartialDownStepSizeErrorFailsClosed(t *testing.T) {
	mock := &p45MockTrader{stepSizeErr: errors.New("exchangeInfo down")}
	at := &AutoTrader{trader: mock}
	if got := at.quantizePartialDown("BTCUSDT", 5, 10, 100); got != 0 {
		t.Fatalf("stepSize lookup error must fail closed (0), got %v", got)
	}
}

// D-09: shadow sim resets on lcID change; pruning runs when protector off.
func TestProtectorShadowStateResetsOnLifecycleIDChange(t *testing.T) {
	at := newLifecycleTestTrader(t)
	p := p44Params()
	p.Mode = "shadow"
	ev := protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 102.5, PeakPrice: 102.5,
		StopLoss: 98, TakeProfit: 110, Quantity: 10,
	}
	at.checkProtectorShadow("BTCUSDT", "long", 101, ev, p)
	sim1 := at.protectorShadowState["BTCUSDT|long"]
	if sim1 == nil || sim1.LifecycleID != 101 || sim1.Stage == 0 {
		t.Fatalf("unexpected initial sim: %+v", sim1)
	}
	// New lifecycle ID on same symbol|side must reset the simulation.
	ev2 := protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 100.2, PeakPrice: 100.2,
		StopLoss: 98, TakeProfit: 110, Quantity: 10,
	}
	at.checkProtectorShadow("BTCUSDT", "long", 202, ev2, p)
	sim2 := at.protectorShadowState["BTCUSDT|long"]
	if sim2 == nil || sim2.LifecycleID != 202 || sim2.Stage != 0 || sim2.ActiveStop != 0 {
		t.Fatalf("sim did not reset on lcID change: %+v", sim2)
	}
}

func TestPruneShadowMapsWhenProtectorOff(t *testing.T) {
	at := &AutoTrader{
		stagnationShadowSeen: make(map[string]bool, 520),
	}
	for i := 0; i < 520; i++ {
		at.stagnationShadowSeen[string(rune('a'+i%26))+time.Duration(i).String()] = true
	}
	at.pruneProtectorShadow(map[string]bool{})
	if len(at.stagnationShadowSeen) != 0 {
		t.Fatalf("expected stagnationShadowSeen bounded/cleared, len=%d", len(at.stagnationShadowSeen))
	}
}

// D-11: ambiguous partial-close error verifies live quantity before rollback.
func TestProtectorPartialCloseErrorUnchangedQtyRollsBack(t *testing.T) {
	at := newLifecycleTestTrader(t)
	mock := &p45MockTrader{
		hasStepSize: true,
		stepSize:    1,
		positions:   []map[string]interface{}{livePos("BTCUSDT", "long", 100, 100)},
		marketPrice: 102.5,
		closeErr:    errors.New("order rejected before fill"),
	}
	mock.positions[0]["markPrice"] = 102.5
	at.trader = mock
	lc := setupProtectorTestLC(t, at, 0, 0, 0)

	closed, _ := at.checkProtector(mock.positions[0], p44Params())
	if closed {
		t.Fatal("must not report closed when qty unchanged")
	}
	after, _ := at.store.Lifecycle().OpenBySymbolSide("trader-1", "BTCUSDT", "LONG")
	if after == nil || after.ProtectorStage != 0 {
		t.Fatalf("expected Stage rolled back to 0 when qty confirmed unchanged, got %+v", after)
	}
	if at.protectorPartialDone[lc.ID] {
		t.Fatal("expected protectorPartialDone deleted when qty confirmed unchanged")
	}
}

func TestProtectorPartialCloseErrorFilledQtyNoRollbackAndProtects(t *testing.T) {
	at := newLifecycleTestTrader(t)
	mock := &p45MockTrader{
		hasStepSize: true,
		stepSize:    1,
		positions:   []map[string]interface{}{livePos("BTCUSDT", "long", 100, 100)},
		marketPrice: 102.1,
	}
	mock.positions[0]["markPrice"] = 102.1
	mock.closeFn = func(_ string, qty float64) error {
		// Simulate Binance filling the partial (100 -> 50) while HTTP times out.
		mock.positions[0]["positionAmt"] = 100 - qty
		return errors.New("context deadline exceeded")
	}
	at.trader = mock
	lc := setupProtectorTestLC(t, at, 0, 0, 0)

	closed, rem := at.checkProtector(mock.positions[0], p44Params())
	if closed || rem != 50 {
		t.Fatalf("expected closed=false rem=50, got closed=%v rem=%v", closed, rem)
	}
	if !at.protectorPartialDone[lc.ID] {
		t.Fatal("protectorPartialDone must remain true when partial actually filled")
	}
	if mock.setSLCalls != 1 || len(mock.setSLQtys) != 1 || mock.setSLQtys[0] != 50 {
		t.Fatalf("expected SetStopLoss on remaining 50, got calls=%d qtys=%v", mock.setSLCalls, mock.setSLQtys)
	}
	after, _ := at.store.Lifecycle().OpenBySymbolSide("trader-1", "BTCUSDT", "LONG")
	if after == nil || after.ProtectorStage != 1 || after.ProtectorStopPrice != 100.1 {
		t.Fatalf("expected Stage=1 ProtectorStopPrice=100.1 persisted, got %+v", after)
	}
}

func TestProtectorPartialCloseErrorUnreadableQtyNoRollback(t *testing.T) {
	at := newLifecycleTestTrader(t)
	mock := &p45MockTrader{
		hasStepSize: true,
		stepSize:    1,
		positions:   []map[string]interface{}{livePos("BTCUSDT", "long", 100, 100)},
		marketPrice: 102.1,
		closeFn: func(string, float64) error {
			// Subsequent livePositionQty calls fail.
			mockPositionsFail(at.trader.(*p45MockTrader))
			return errors.New("http timeout")
		},
	}
	mock.positions[0]["markPrice"] = 102.1
	at.trader = mock
	lc := setupProtectorTestLC(t, at, 0, 0, 0)

	closed, _ := at.checkProtector(mock.positions[0], p44Params())
	if closed {
		t.Fatal("unreadable qty must not report closed")
	}
	if !at.protectorPartialDone[lc.ID] {
		t.Fatal("protectorPartialDone must NOT roll back when live qty is unreadable")
	}
	after, _ := at.store.Lifecycle().OpenBySymbolSide("trader-1", "BTCUSDT", "LONG")
	if after == nil || after.ProtectorStage != 1 {
		t.Fatalf("Stage must stay 1 (write-ahead) when live qty is unreadable, got %+v", after)
	}
}

func mockPositionsFail(m *p45MockTrader) {
	m.positionsErr = errors.New("network error")
}

// D-06: verify configMu guards concurrent status/config readers against prompt/engine updates.
func TestConfigMuConcurrentReadersAndPromptUpdates(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	at := &AutoTrader{
		id:             "trader-race",
		config:         AutoTraderConfig{StrategyConfig: &cfg, ScanInterval: 5 * time.Minute},
		strategyEngine: kernel.NewStrategyEngine(&cfg),
		startTime:      time.Now(),
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if id%2 == 0 {
					at.SetCustomPrompt("custom")
					at.SetOverrideBasePrompt(j%2 == 0)
					newCfg := cfg
					eng := kernel.NewStrategyEngine(&newCfg)
					at.configMu.Lock()
					at.config.StrategyConfig = &newCfg
					at.strategyEngine = eng
					at.configMu.Unlock()
				} else {
					_ = at.GetStatus()
					_ = at.GetStrategyConfig()
					_ = at.GetSystemPromptTemplate()
					_ = at.IsGridStrategy()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestProtectorEarlyRatchet(t *testing.T) {
	p := p44Params()
	p.EarlyTriggerR = 0.6
	p.EarlyStopR = 0.2
	// Long entry 100 stop 98 (dist 2): mark 101.3 = +0.65R.
	ev := protectorEval{Side: "long", EntryPrice: 100, MarkPrice: 101.3, PeakPrice: 101.3, StopLoss: 98, TakeProfit: 102.5, Quantity: 10, Stage: 0}
	dec := evaluateProtector(ev, p)
	if !dec.Triggered || dec.PartialQty != 0 || dec.NewStage != 0 {
		t.Fatalf("early ratchet should trigger stop-only, stage 0: %+v", dec)
	}
	if dec.NewStop != 100.4 {
		t.Fatalf("early stop = %v, want 100.4 (entry+0.2R)", dec.NewStop)
	}
	// Already placed: no churn.
	ev.ActiveStop = 100.4
	if dec := evaluateProtector(ev, p); dec.Triggered {
		t.Fatalf("early ratchet must not churn: %+v", dec)
	}
	// Faded below early trigger: stale peak must not arm.
	ev.ActiveStop = 0
	ev.MarkPrice = 100.5 // +0.25R current, peak still 0.65R
	if dec := evaluateProtector(ev, p); dec.Triggered {
		t.Fatalf("stale peak must not arm early ratchet: %+v", dec)
	}
	// Short mirror: entry 100 stop 102, mark 98.7 = +0.65R.
	ev = protectorEval{Side: "short", EntryPrice: 100, MarkPrice: 98.7, PeakPrice: 98.7, StopLoss: 102, TakeProfit: 97.5, Quantity: 10, Stage: 0}
	dec = evaluateProtector(ev, p)
	if !dec.Triggered || dec.NewStop != 99.6 {
		t.Fatalf("short early stop = %v triggered=%v, want 99.6/true", dec.NewStop, dec.Triggered)
	}
	// Main trigger still partials after early ratchet placed.
	ev = protectorEval{Side: "long", EntryPrice: 100, MarkPrice: 102.1, PeakPrice: 102.1, StopLoss: 98, TakeProfit: 102.5, Quantity: 10, Stage: 0, ActiveStop: 100.4}
	dec = evaluateProtector(ev, p)
	if !dec.Triggered || dec.PartialQty <= 0 || dec.NewStage < 1 {
		t.Fatalf("1.0R partial must still fire after early ratchet: %+v", dec)
	}
}
