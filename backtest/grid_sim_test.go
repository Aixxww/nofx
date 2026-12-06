package backtest

import (
	"context"
	"math"
	"os"
	"testing"
	"time"

	"nofx/market"
	"nofx/store"
)

// gridTestCfg returns the canonical 3-level test grid: bounds 90-110,
// spacing 10, 100 USD per level, leverage 1.
func gridTestCfg() *store.GridStrategyConfig {
	return &store.GridStrategyConfig{
		Symbol:          "BTCUSDT",
		GridCount:       3,
		TotalInvestment: 300,
		Leverage:        1,
		UpperPrice:      110,
		LowerPrice:      90,
		Distribution:    "uniform",
	}
}

func gridBar(o, h, l, c float64, idx int) market.Kline {
	openTime := int64(1736000000000) + int64(idx)*fixtureBarMs
	return market.Kline{
		OpenTime: openTime, Open: o, High: h, Low: l, Close: c,
		Volume: 1000, CloseTime: openTime + fixtureBarMs - 1,
	}
}

func approxEq(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// TestGridOscillationRoundTrips is the hand-computed core scenario.
//
// Levels 90/100/110, 100 USD each, no fees. First open 100: L0/L1 are
// buy levels, L2 is a sell level.
//
//	bar1 flat 100      -> L1 buy fills @100
//	bar2 100->110      -> L1 exit @110 (+10); L2 sell fills @110
//	bar3 110->100      -> L2 exit @100 (+9.0909); L1 buy fills @100
//
// Final: realized gross 19.0909, cash 9919.0909, one long lot @100,
// equity at 100 = 10019.0909 = 10000 + 19.0909 (identity).
func TestGridOscillationRoundTrips(t *testing.T) {
	sim := NewGridSim(gridTestCfg(), 10000, 0, 0)
	if err := sim.Initialize(100, 0); err != nil {
		t.Fatal(err)
	}
	upper, lower, spacing := sim.Bounds()
	if upper != 110 || lower != 90 || spacing != 10 {
		t.Fatalf("bounds = %.2f/%.2f spacing %.2f, want 110/90/10", upper, lower, spacing)
	}

	ev1 := sim.ProcessBar(gridBar(100, 100, 100, 100, 0), gridBar(100, 100, 100, 100, 0).CloseTime)
	if len(ev1) != 1 || ev1[0].Action != "grid_buy" || ev1[0].Price != 100 {
		t.Fatalf("bar1 events = %+v, want one grid_buy @100", ev1)
	}

	bar2 := gridBar(100, 111, 100, 110, 1)
	ev2 := sim.ProcessBar(bar2, bar2.CloseTime)
	if len(ev2) != 2 {
		t.Fatalf("bar2 events = %d, want 2: %+v", len(ev2), ev2)
	}
	if ev2[0].Action != "close_long" || ev2[0].CloseReason != CloseReasonGridLevelFill || !approxEq(ev2[0].RealizedPnL, 10) {
		t.Errorf("bar2[0] = %+v, want close_long grid_level_fill pnl 10", ev2[0])
	}
	if ev2[1].Action != "grid_sell" || ev2[1].Price != 110 {
		t.Errorf("bar2[1] = %+v, want grid_sell @110", ev2[1])
	}

	bar3 := gridBar(110, 110, 99, 100, 2)
	ev3 := sim.ProcessBar(bar3, bar3.CloseTime)
	if len(ev3) != 2 {
		t.Fatalf("bar3 events = %d, want 2: %+v", len(ev3), ev3)
	}
	if ev3[0].Action != "close_short" || !approxEq(ev3[0].RealizedPnL, (100.0/110.0)*10) {
		t.Errorf("bar3[0] = %+v, want close_short pnl 9.0909", ev3[0])
	}
	if ev3[1].Action != "grid_buy" || ev3[1].Price != 100 {
		t.Errorf("bar3[1] = %+v, want grid_buy @100", ev3[1])
	}

	equity, unrealized, _ := sim.EquityAt(100)
	if !approxEq(equity, 10019.090909) {
		t.Errorf("equity = %v, want 10019.090909", equity)
	}
	if !approxEq(unrealized, 0) {
		t.Errorf("unrealized = %v, want 0 (lot marked at entry)", unrealized)
	}
	if !approxEq(sim.Cash(), 9919.090909) {
		t.Errorf("cash = %v, want 9919.090909", sim.Cash())
	}
	// Identity: equity == initial + realizedGross - fees + unrealized.
	if !approxEq(equity, 10000+19.090909-0+unrealized) {
		t.Errorf("accounting identity broken: equity %v", equity)
	}
}

// TestGridFeeAccounting: same grid with 10 bps fees. L1 round trip
// nets 10 - 0.10 (open fee) - 0.11 (close fee) = 9.79.
func TestGridFeeAccounting(t *testing.T) {
	sim := NewGridSim(gridTestCfg(), 10000, 10, 0)
	if err := sim.Initialize(100, 0); err != nil {
		t.Fatal(err)
	}
	b1 := gridBar(100, 100, 100, 100, 0)
	ev1 := sim.ProcessBar(b1, b1.CloseTime)
	if len(ev1) != 1 || !approxEq(ev1[0].Fee, 0.1) {
		t.Fatalf("bar1 = %+v, want one fill with fee 0.1", ev1)
	}
	b2 := gridBar(100, 111, 100, 110, 1)
	ev2 := sim.ProcessBar(b2, b2.CloseTime)
	if len(ev2) != 2 {
		t.Fatalf("bar2 events = %d, want 2", len(ev2))
	}
	if !approxEq(ev2[0].RealizedPnL, 9.79) {
		t.Errorf("close pnl = %v, want 9.79 (10 - 0.10 - 0.11)", ev2[0].RealizedPnL)
	}
	if !approxEq(ev2[0].Fee, 0.21) {
		t.Errorf("close event fee = %v, want 0.21 (open+close)", ev2[0].Fee)
	}
	if !approxEq(sim.RealizedNet(), 9.79) {
		t.Errorf("realized net = %v, want 9.79", sim.RealizedNet())
	}
	equity, unrealized, _ := sim.EquityAt(110)
	// Identity: 10000 + gross 10 - total fees 0.31 + unrealized 0.
	if !approxEq(equity, 10009.69) || !approxEq(unrealized, 0) {
		t.Errorf("equity = %v unrealized = %v, want 10009.69 / 0", equity, unrealized)
	}
}

// TestGridStopLossLevelStops: a lot stopped out by StopLossPct closes
// at the bar close with reason grid_stop_loss and never re-arms.
func TestGridStopLossLevelStops(t *testing.T) {
	cfg := gridTestCfg()
	cfg.StopLossPct = 5
	sim := NewGridSim(cfg, 10000, 0, 0)
	if err := sim.Initialize(100, 0); err != nil {
		t.Fatal(err)
	}
	b1 := gridBar(100, 100, 100, 100, 0)
	sim.ProcessBar(b1, b1.CloseTime)

	b2 := gridBar(100, 100, 94, 94, 1)
	ev2 := sim.ProcessBar(b2, b2.CloseTime)
	if len(ev2) != 1 || ev2[0].Action != "close_long" || ev2[0].CloseReason != CloseReasonGridStopLoss {
		t.Fatalf("bar2 = %+v, want one grid_stop_loss close", ev2)
	}
	if !approxEq(ev2[0].RealizedPnL, -6) || ev2[0].Price != 94 {
		t.Errorf("stop close = pnl %v @ %v, want -6 @ 94", ev2[0].RealizedPnL, ev2[0].Price)
	}
	if sim.levels[1].State != "stopped" {
		t.Errorf("level 1 state = %s, want stopped", sim.levels[1].State)
	}

	// Price returns to 100: the stopped level must NOT re-arm/fill.
	b3 := gridBar(94, 100, 94, 100, 2)
	if ev3 := sim.ProcessBar(b3, b3.CloseTime); len(ev3) != 0 {
		t.Errorf("bar3 = %+v, want no events (level stopped, nothing else in range)", ev3)
	}
}

// TestGridMaxDrawdownEmergencyExit: equity drawdown breach closes
// every lot at the close and halts the sim.
func TestGridMaxDrawdownEmergencyExit(t *testing.T) {
	cfg := gridTestCfg()
	cfg.MaxDrawdownPct = 10
	sim := NewGridSim(cfg, 300, 0, 0) // balance == total investment
	if err := sim.Initialize(100, 0); err != nil {
		t.Fatal(err)
	}
	b1 := gridBar(100, 100, 100, 100, 0)
	sim.ProcessBar(b1, b1.CloseTime)

	// Crash bar: L0 buy @90 fills on the way down; equity at close 80
	// is 268.8889 -> DD 10.37% >= 10% -> emergency exit of both lots.
	b2 := gridBar(100, 100, 80, 80, 1)
	ev2 := sim.ProcessBar(b2, b2.CloseTime)
	if len(ev2) != 3 {
		t.Fatalf("bar2 events = %d, want 3 (fill + 2 emergency closes): %+v", len(ev2), ev2)
	}
	if ev2[0].Action != "grid_buy" || ev2[0].Price != 90 {
		t.Errorf("bar2[0] = %+v, want grid_buy @90", ev2[0])
	}
	for _, ev := range ev2[1:] {
		if ev.Action != "close_long" || ev.CloseReason != CloseReasonGridEmergency {
			t.Errorf("emergency event = %+v, want close_long grid_emergency_exit", ev)
		}
	}
	if !sim.Ended() {
		t.Error("sim should be ended after emergency exit")
	}
	equity, _, _ := sim.EquityAt(50)
	if !approxEq(equity, 268.888889) {
		t.Errorf("final equity = %v, want 268.888889 (300 - 31.111111)", equity)
	}
}

// TestGridDailyLossPause: the daily-loss limit mirrors the live
// engine's pause — trading stops, open lots are NOT force-closed.
func TestGridDailyLossPause(t *testing.T) {
	cfg := &store.GridStrategyConfig{
		Symbol:            "BTCUSDT",
		GridCount:         5,
		TotalInvestment:   500,
		Leverage:          1,
		UpperPrice:        120,
		LowerPrice:        80,
		Distribution:      "uniform",
		StopLossPct:       5,
		DailyLossLimitPct: 1, // 1% of 500 = 5 USD
	}
	sim := NewGridSim(cfg, 10000, 0, 0)
	if err := sim.Initialize(100, 0); err != nil {
		t.Fatal(err)
	}
	b1 := gridBar(100, 100, 100, 100, 0)
	sim.ProcessBar(b1, b1.CloseTime) // L2 buy @100

	// Dip to 89, close 95: L1 buy @90 fills; L2 (entry 100) stops out
	// at 95 for -5 -> day loss 5 = 1% of investment -> halt. L1's lot
	// (entry 90) stays open.
	b2 := gridBar(100, 100, 89, 95, 1)
	ev2 := sim.ProcessBar(b2, b2.CloseTime)
	if len(ev2) != 2 || ev2[1].CloseReason != CloseReasonGridStopLoss {
		t.Fatalf("bar2 = %+v, want fill + stop-loss close", ev2)
	}
	if !sim.Paused() {
		t.Fatal("sim should pause on daily loss limit")
	}
	if sim.Ended() {
		t.Fatal("a daily-loss pause must not end the sim")
	}
	qty, _, _ := sim.Aggregate("long")
	if !approxEq(qty, 100.0/90.0) {
		t.Errorf("open long qty = %v, want %v (L1 lot must survive the pause)", qty, 100.0/90.0)
	}

	// A rally bar that would normally fill the exit @100 and the sell
	// level @110 produces nothing while paused (same UTC day).
	b3 := gridBar(95, 120, 95, 118, 2)
	if ev3 := sim.ProcessBar(b3, b3.CloseTime); len(ev3) != 0 {
		t.Errorf("bar3 = %+v, want no events while paused", ev3)
	}
	equity, _, _ := sim.EquityAt(118)
	if !approxEq(equity, 10026.111111) {
		t.Errorf("equity = %v, want 10026.111111 (open lot still marked)", equity)
	}

	// Next UTC day the pause lifts (live pause/resume semantics): the
	// same rally now fills L1's paired exit @100 (+11.1111), then the
	// sell levels @110 and @120 on the way up; the fresh @110 short is
	// then stopped out at the close (118 is +7.27% against it >= 5%).
	nextDay := b3.CloseTime + 24*3600*1000
	b4 := gridBar(95, 120, 95, 118, 3)
	ev4 := sim.ProcessBar(b4, nextDay)
	if len(ev4) != 4 || ev4[0].CloseReason != CloseReasonGridLevelFill || !approxEq(ev4[0].RealizedPnL, (100.0/90.0)*10) {
		t.Errorf("bar4 (next day) = %+v, want exit fill (+11.1111) + 2 sell entries + stop-loss after resume", ev4)
	}
	if len(ev4) == 4 && (ev4[3].CloseReason != CloseReasonGridStopLoss || !approxEq(ev4[3].RealizedPnL, -7.272727)) {
		t.Errorf("bar4[3] = %+v, want grid_stop_loss close of the @110 short (-7.2727)", ev4[3])
	}
	if sim.Paused() {
		t.Error("sim should have resumed on the new UTC day")
	}
}

// TestGridBoundsModes covers ATR bounds and the live default bounds.
func TestGridBoundsModes(t *testing.T) {
	atrCfg := &store.GridStrategyConfig{
		Symbol: "BTCUSDT", GridCount: 5, TotalInvestment: 500, Leverage: 1,
		UseATRBounds: true, ATRMultiplier: 2, Distribution: "uniform",
	}
	sim := NewGridSim(atrCfg, 10000, 0, 0)
	if err := sim.Initialize(100, 5); err != nil {
		t.Fatal(err)
	}
	upper, lower, spacing := sim.Bounds()
	if upper != 110 || lower != 90 || spacing != 5 {
		t.Errorf("ATR bounds = %.2f/%.2f spacing %.2f, want 110/90/5", upper, lower, spacing)
	}

	defCfg := &store.GridStrategyConfig{
		Symbol: "BTCUSDT", GridCount: 10, TotalInvestment: 1000, Leverage: 1,
		Distribution: "uniform",
	}
	sim2 := NewGridSim(defCfg, 10000, 0, 0)
	if err := sim2.Initialize(100, 0); err != nil {
		t.Fatal(err)
	}
	upper, lower, _ = sim2.Bounds()
	if !approxEq(upper, 103) || !approxEq(lower, 97) {
		t.Errorf("default bounds = %.4f/%.4f, want 103/97 (+/-3%%)", upper, lower)
	}
}

// TestGridSnapshotRestore: a mid-run snapshot restores into a fresh
// sim that then behaves identically.
func TestGridSnapshotRestore(t *testing.T) {
	cfg := gridTestCfg()
	sim := NewGridSim(cfg, 10000, 0, 0)
	if err := sim.Initialize(100, 0); err != nil {
		t.Fatal(err)
	}
	b1 := gridBar(100, 100, 100, 100, 0)
	sim.ProcessBar(b1, b1.CloseTime)
	b2 := gridBar(100, 111, 100, 110, 1)
	sim.ProcessBar(b2, b2.CloseTime)

	snap := sim.Snapshot()
	restored := NewGridSim(cfg, 10000, 0, 0)
	if err := restored.Restore(snap); err != nil {
		t.Fatalf("restore: %v", err)
	}

	b3 := gridBar(110, 110, 99, 100, 2)
	evWant := sim.ProcessBar(b3, b3.CloseTime)
	evGot := restored.ProcessBar(b3, b3.CloseTime)
	if len(evGot) != len(evWant) {
		t.Fatalf("restored events = %d, want %d", len(evGot), len(evWant))
	}
	for i := range evWant {
		if evGot[i].Action != evWant[i].Action || !approxEq(evGot[i].RealizedPnL, evWant[i].RealizedPnL) {
			t.Errorf("event %d differs: got %+v want %+v", i, evGot[i], evWant[i])
		}
	}
	eqWant, _, _ := sim.EquityAt(100)
	eqGot, _, _ := restored.EquityAt(100)
	if !approxEq(eqGot, eqWant) || !approxEq(restored.Cash(), sim.Cash()) {
		t.Errorf("restored equity/cash = %v/%v, want %v/%v", eqGot, restored.Cash(), eqWant, sim.Cash())
	}
}

// TestGridBacktestEndToEnd drives a full grid run through the Manager
// (file storage, no AI): the scenario-A bars must complete with
// grid_level_fill round trips and a self-consistent final equity.
// The run config uses the documented grid contract (5–50 levels,
// P32/#22): BacktestConfig.Validate clamps grid configs into those
// bounds, so this fixture posts 5 levels over the scenario-A bounds
// (90–110, 60 USD per level). Hand-computed events: L2 buy @100;
// L2 exit @105 (+3), L3 sell @105, L4 sell @110; L4 exit @105
// (+2.7273), L3 exit @100 (+2.8571), L2 buy @100 — 7 events, 3
// closes, realized 8.584416, one long lot left open at entry.
func TestGridBacktestEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()

	bars := []barSpec{
		{100, 100, 100, 100},
		{100, 111, 100, 110},
		{110, 110, 99, 100},
		{100, 100, 100, 100},
	}
	windowStart := time.Date(2025, 3, 3, 0, 0, 0, 0, time.UTC)
	cfg := BacktestConfig{
		RunID:                "grid-fixture-run",
		UserID:               "test-user",
		Timeframes:           []string{fixtureTF},
		DecisionTimeframe:    fixtureTF,
		DecisionCadenceNBars: 1,
		StartTS:              windowStart.Unix(),
		EndTS:                windowStart.Add(time.Duration(len(bars)) * 15 * time.Minute).Unix(),
		InitialBalance:       10000,
		FeeBps:               0,
		SlippageBps:          0,
		Leverage:             LeverageConfig{BTCETHLeverage: 5, AltcoinLeverage: 5},
		GridConfig: &store.GridStrategyConfig{
			Symbol:          "BTCUSDT",
			GridCount:       5,
			TotalInvestment: 300,
			Leverage:        1,
			UpperPrice:      110,
			LowerPrice:      90,
			Distribution:    "uniform",
		},
	}

	origLoader := dataFeedLoader
	dataFeedLoader = func(c BacktestConfig) (*DataFeed, error) {
		return buildOHLCFeed(c, windowStart.UnixMilli(), bars), nil
	}
	defer func() { dataFeedLoader = origLoader }()

	mgr := NewManager(nil)
	if _, err := mgr.Start(context.Background(), cfg); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := mgr.Wait(cfg.RunID); err != nil {
		t.Fatalf("wait: %v", err)
	}
	status := mgr.Status(cfg.RunID)
	if status == nil || status.State != RunStateCompleted {
		t.Fatalf("state = %v, want completed", status)
	}

	trades, err := mgr.LoadTrades(cfg.RunID, 100)
	if err != nil {
		t.Fatalf("load trades: %v", err)
	}
	if len(trades) != 7 {
		t.Fatalf("trade events = %d, want 7: %+v", len(trades), trades)
	}
	fills := 0
	var realizedSum float64
	for _, tr := range trades {
		if tr.CloseReason == CloseReasonGridLevelFill {
			fills++
			realizedSum += tr.RealizedPnL
		}
	}
	if fills != 3 {
		t.Errorf("grid_level_fill closes = %d, want 3", fills)
	}

	metrics, err := mgr.GetMetrics(cfg.RunID)
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	if metrics.Trades != 3 {
		t.Errorf("metrics.Trades = %d, want 3", metrics.Trades)
	}

	equity, err := mgr.LoadEquity(cfg.RunID, fixtureTF, 1000)
	if err != nil {
		t.Fatalf("load equity: %v", err)
	}
	if len(equity) != len(bars) {
		t.Fatalf("equity points = %d, want %d", len(equity), len(bars))
	}
	lastEq := equity[len(equity)-1].Equity
	// One long lot remains open, marked at its entry (unrealized 0),
	// so final equity == initial + sum of close-event realized P/L.
	if !approxEq(lastEq, 10000+realizedSum) {
		t.Errorf("final equity = %v, want %v (initial + realized)", lastEq, 10000+realizedSum)
	}
	if !approxEq(lastEq, 10008.584416) {
		t.Errorf("final equity = %v, want 10008.584416", lastEq)
	}
}
