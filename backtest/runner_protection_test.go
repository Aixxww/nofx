package backtest

import (
	"context"
	"math"
	"os"
	"testing"
	"time"

	"nofx/market"
)

// TestProtectionTriggerTable pins the trigger conventions directly:
// SL-first on a both-hit bar, gap-through fills at the open, mirror
// semantics for shorts, and no-trigger cases.
func TestProtectionTriggerTable(t *testing.T) {
	cases := []struct {
		name       string
		side       string
		sl, tp     float64
		o, h, l    float64
		wantReason string
		wantFill   float64
	}{
		{"long sl hit", "long", 95, 110, 100, 101, 94, CloseReasonStopLoss, 95},
		{"long tp hit", "long", 90, 110, 100, 111, 99, CloseReasonTakeProfit, 110},
		{"long both hit -> sl first", "long", 95, 105, 100, 106, 94, CloseReasonStopLoss, 95},
		{"long gap through sl -> open", "long", 95, 110, 93, 94, 92, CloseReasonStopLoss, 93},
		{"long gap through tp -> open", "long", 90, 110, 112, 113, 111, CloseReasonTakeProfit, 112},
		{"long no hit", "long", 95, 110, 100, 104, 96, "", 0},
		{"long no protection", "long", 0, 0, 100, 200, 1, "", 0},
		{"short sl hit", "short", 105, 90, 100, 106, 99, CloseReasonStopLoss, 105},
		{"short tp hit", "short", 105, 90, 100, 101, 89, CloseReasonTakeProfit, 90},
		{"short both hit -> sl first", "short", 105, 95, 100, 106, 94, CloseReasonStopLoss, 105},
		{"short gap through sl -> open", "short", 105, 90, 107, 108, 106, CloseReasonStopLoss, 107},
		{"short gap through tp -> open", "short", 105, 90, 88, 89, 87, CloseReasonTakeProfit, 88},
		{"short no hit", "short", 105, 90, 100, 104, 96, "", 0},
	}
	for _, tc := range cases {
		reason, _, fill := protectionTrigger(tc.side, tc.sl, tc.tp, tc.o, tc.h, tc.l)
		if reason != tc.wantReason || fill != tc.wantFill {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", tc.name, reason, fill, tc.wantReason, tc.wantFill)
		}
	}
}

type barSpec struct{ o, h, l, c float64 }

// buildOHLCFeed builds a feed with 210 flat warm-up bars at 100 followed
// by the given window bars (explicit OHLC), mirroring buildFixtureFeed.
func buildOHLCFeed(cfg BacktestConfig, windowStartMs int64, bars []barSpec) *DataFeed {
	total := fixtureBufferBar + len(bars)
	klines := make([]market.Kline, 0, total)
	firstOpen := windowStartMs - int64(fixtureBufferBar)*fixtureBarMs
	for i := 0; i < fixtureBufferBar; i++ {
		openTime := firstOpen + int64(i)*fixtureBarMs
		klines = append(klines, market.Kline{
			OpenTime: openTime, Open: 100, High: 100, Low: 100, Close: 100,
			Volume: 1000, CloseTime: openTime + fixtureBarMs - 1,
		})
	}
	for j, b := range bars {
		openTime := windowStartMs + int64(j)*fixtureBarMs
		klines = append(klines, market.Kline{
			OpenTime: openTime, Open: b.o, High: b.h, Low: b.l, Close: b.c,
			Volume: 1000, CloseTime: openTime + fixtureBarMs - 1,
		})
	}
	series := &timeframeSeries{klines: klines, closeTimes: make([]int64, len(klines))}
	for i, k := range klines {
		series.closeTimes[i] = k.CloseTime
	}
	startMs := cfg.StartTS * 1000
	endMs := cfg.EndTS * 1000
	var decisionTimes []int64
	for _, ts := range series.closeTimes {
		if ts < startMs {
			continue
		}
		if ts > endMs {
			break
		}
		decisionTimes = append(decisionTimes, ts)
	}
	return &DataFeed{
		cfg:           cfg,
		symbols:       []string{"BTCUSDT"},
		timeframes:    []string{fixtureTF},
		symbolSeries:  map[string]*symbolSeries{"BTCUSDT": {byTF: map[string]*timeframeSeries{fixtureTF: series}}},
		decisionTimes: decisionTimes,
		primaryTF:     fixtureTF,
		longerTF:      fixtureTF,
	}
}

// runProtectionScenario replays a scripted decision sequence over custom
// window bars and returns the persisted trade events + final equity.
func runProtectionScenario(t *testing.T, runID string, bars []barSpec, script []string) ([]TradeEvent, float64) {
	t.Helper()
	tmp := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()

	windowStart := time.Date(2025, 2, 3, 0, 0, 0, 0, time.UTC)
	cfg := BacktestConfig{
		RunID:                runID,
		UserID:               "test-user",
		Symbols:              []string{"BTCUSDT"},
		Timeframes:           []string{fixtureTF},
		DecisionTimeframe:    fixtureTF,
		DecisionCadenceNBars: 1,
		StartTS:              windowStart.Unix(),
		EndTS:                windowStart.Add(time.Duration(len(bars)) * 15 * time.Minute).Unix(),
		InitialBalance:       10000,
		FeeBps:               0,
		SlippageBps:          0,
		Leverage:             LeverageConfig{BTCETHLeverage: 5, AltcoinLeverage: 5},
	}
	cfg.AICfg.Provider = "backtest-fixture"
	cfg.AICfg.APIKey = "fixture-key"
	cfg.AICfg.Model = "fixture-model"

	// P32/#1: the RR gate now values decisions at the real market
	// price. These scenarios exercise SL/TP protection mechanics
	// with 2:1 geometries that the default template's 3:1 gate
	// rejects before protection can engage (they previously passed
	// only because the old gate fabricated a constant 4.0 ratio).
	// Turn the gate explicitly off for this harness — the gate
	// itself is covered by the kernel P32 tests.
	sc := cfg.ToStrategyConfig()
	sc.RiskControl.MinRiskRewardRatio = 0
	cfg.SetLoadedStrategy(sc)

	fake := &fixtureAIClient{script: script}
	fixtureState.mu.Lock()
	fixtureState.client = fake
	fixtureState.mu.Unlock()
	defer func() {
		fixtureState.mu.Lock()
		fixtureState.client = nil
		fixtureState.mu.Unlock()
	}()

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
	equity, err := mgr.LoadEquity(cfg.RunID, fixtureTF, 1000)
	if err != nil {
		t.Fatalf("load equity: %v", err)
	}
	if len(equity) == 0 {
		t.Fatal("no equity points")
	}
	return trades, equity[len(equity)-1].Equity
}

func waitScript(n int) []string {
	s := make([]string, n)
	for i := range s {
		s[i] = `<decision>[{"symbol":"BTCUSDT","action":"wait","reasoning":"hold"}]</decision>`
	}
	return s
}

// TestProtectionStopLossHit: open at bar0 (fill 100 @ bar1 open), bar2
// dips to 94 -> SL 95 fills at 95, reason stop_loss, PnL = 50 * -5 = -250.
func TestProtectionStopLossHit(t *testing.T) {
	bars := []barSpec{
		{100, 100, 100, 100},
		{100, 101, 99, 100},
		{100, 100.5, 94, 96},
		{96, 97, 95, 96},
		{96, 96, 96, 96},
	}
	script := waitScript(len(bars))
	script[0] = `<decision>[{"symbol":"BTCUSDT","action":"open_long","leverage":1,"position_size_usd":5000,"stop_loss":95,"take_profit":110,"confidence":90,"reasoning":"open"}]</decision>`
	trades, finalEquity := runProtectionScenario(t, "prot-sl", bars, script)
	if len(trades) != 2 {
		t.Fatalf("events = %d, want 2 (open + sl close): %+v", len(trades), trades)
	}
	cl := trades[1]
	if cl.CloseReason != CloseReasonStopLoss {
		t.Errorf("close reason = %q, want stop_loss", cl.CloseReason)
	}
	if math.Abs(cl.Price-95) > 1e-9 {
		t.Errorf("sl fill = %v, want 95", cl.Price)
	}
	if math.Abs(cl.RealizedPnL-(-250)) > 1e-6 {
		t.Errorf("realized = %v, want -250", cl.RealizedPnL)
	}
	if math.Abs(finalEquity-9750) > 1e-6 {
		t.Errorf("final equity = %v, want 9750", finalEquity)
	}
}

// TestProtectionTakeProfitHit: bar2 rallies to 111 -> TP 110 fills at 110.
func TestProtectionTakeProfitHit(t *testing.T) {
	bars := []barSpec{
		{100, 100, 100, 100},
		{100, 101, 99, 100},
		{100, 111, 99, 108},
		{108, 108, 108, 108},
		{108, 108, 108, 108},
	}
	script := waitScript(len(bars))
	script[0] = `<decision>[{"symbol":"BTCUSDT","action":"open_long","leverage":1,"position_size_usd":5000,"stop_loss":90,"take_profit":110,"confidence":90,"reasoning":"open"}]</decision>`
	trades, finalEquity := runProtectionScenario(t, "prot-tp", bars, script)
	if len(trades) != 2 {
		t.Fatalf("events = %d, want 2", len(trades))
	}
	cl := trades[1]
	if cl.CloseReason != CloseReasonTakeProfit || math.Abs(cl.Price-110) > 1e-9 {
		t.Errorf("tp close = (%q, %v), want (take_profit, 110)", cl.CloseReason, cl.Price)
	}
	if math.Abs(cl.RealizedPnL-500) > 1e-6 || math.Abs(finalEquity-10500) > 1e-6 {
		t.Errorf("realized/equity = %v/%v, want 500/10500", cl.RealizedPnL, finalEquity)
	}
}

// TestProtectionGapThroughStopLoss: bar2 opens at 93, already below the
// 95 stop -> fill at the open (93), not at the trigger.
func TestProtectionGapThroughStopLoss(t *testing.T) {
	bars := []barSpec{
		{100, 100, 100, 100},
		{100, 101, 99, 100},
		{93, 94, 92, 93},
		{93, 93, 93, 93},
		{93, 93, 93, 93},
	}
	script := waitScript(len(bars))
	script[0] = `<decision>[{"symbol":"BTCUSDT","action":"open_long","leverage":1,"position_size_usd":5000,"stop_loss":95,"take_profit":110,"confidence":90,"reasoning":"open"}]</decision>`
	trades, _ := runProtectionScenario(t, "prot-gap", bars, script)
	if len(trades) != 2 {
		t.Fatalf("events = %d, want 2", len(trades))
	}
	cl := trades[1]
	if cl.CloseReason != CloseReasonStopLoss || math.Abs(cl.Price-93) > 1e-9 {
		t.Errorf("gap close = (%q, %v), want (stop_loss, 93)", cl.CloseReason, cl.Price)
	}
	if math.Abs(cl.RealizedPnL-(-350)) > 1e-6 {
		t.Errorf("realized = %v, want -350", cl.RealizedPnL)
	}
}

// TestProtectionUpdatedStopMovesTrigger: the initial SL is 90; bar2's
// low (96) is safe. A second open decision at bar2 carries SL 95, which
// replaces the resting order; bar3 dips to 94 -> the UPDATED stop fires.
// Without the update nothing would trigger (94 > 90).
func TestProtectionUpdatedStopMovesTrigger(t *testing.T) {
	bars := []barSpec{
		{100, 100, 100, 100},
		{100, 101, 99, 100},
		{100, 100.5, 96, 100},
		{100, 100, 94, 97},
		{97, 97, 97, 97},
	}
	script := waitScript(len(bars))
	script[0] = `<decision>[{"symbol":"BTCUSDT","action":"open_long","leverage":1,"position_size_usd":5000,"stop_loss":90,"take_profit":200,"confidence":90,"reasoning":"open"}]</decision>`
	script[2] = `<decision>[{"symbol":"BTCUSDT","action":"open_long","leverage":1,"position_size_usd":1000,"stop_loss":95,"take_profit":200,"confidence":90,"reasoning":"add + tighten stop"}]</decision>`
	trades, _ := runProtectionScenario(t, "prot-update", bars, script)
	if len(trades) != 3 {
		t.Fatalf("events = %d, want 3 (open + add + sl close): %+v", len(trades), trades)
	}
	cl := trades[2]
	if cl.CloseReason != CloseReasonStopLoss || math.Abs(cl.Price-95) > 1e-9 {
		t.Errorf("updated-sl close = (%q, %v), want (stop_loss, 95)", cl.CloseReason, cl.Price)
	}
	// qty = 50 + 1000/100 = 60, all entered at 100 -> PnL = 60 * -5 = -300
	if math.Abs(cl.Quantity-60) > 1e-9 || math.Abs(cl.RealizedPnL-(-300)) > 1e-6 {
		t.Errorf("qty/pnl = %v/%v, want 60/-300", cl.Quantity, cl.RealizedPnL)
	}
}

// TestProtectionShortTakeProfit: short mirror — TP below entry hits.
func TestProtectionShortTakeProfit(t *testing.T) {
	bars := []barSpec{
		{100, 100, 100, 100},
		{100, 101, 99, 100},
		{100, 101, 89, 92},
		{92, 92, 92, 92},
		{92, 92, 92, 92},
	}
	script := waitScript(len(bars))
	script[0] = `<decision>[{"symbol":"BTCUSDT","action":"open_short","leverage":1,"position_size_usd":5000,"stop_loss":105,"take_profit":90,"confidence":90,"reasoning":"open short"}]</decision>`
	trades, _ := runProtectionScenario(t, "prot-short-tp", bars, script)
	if len(trades) != 2 {
		t.Fatalf("events = %d, want 2", len(trades))
	}
	cl := trades[1]
	if cl.CloseReason != CloseReasonTakeProfit || math.Abs(cl.Price-90) > 1e-9 {
		t.Errorf("short tp close = (%q, %v), want (take_profit, 90)", cl.CloseReason, cl.Price)
	}
	if math.Abs(cl.RealizedPnL-500) > 1e-6 {
		t.Errorf("realized = %v, want 500", cl.RealizedPnL)
	}
}

// TestProtectionShortGapStopLoss: short SL 105, bar opens at 107 ->
// fill at the open.
func TestProtectionShortGapStopLoss(t *testing.T) {
	bars := []barSpec{
		{100, 100, 100, 100},
		{100, 101, 99, 100},
		{107, 108, 106, 107},
		{107, 107, 107, 107},
		{107, 107, 107, 107},
	}
	script := waitScript(len(bars))
	script[0] = `<decision>[{"symbol":"BTCUSDT","action":"open_short","leverage":1,"position_size_usd":5000,"stop_loss":105,"take_profit":90,"confidence":90,"reasoning":"open short"}]</decision>`
	trades, _ := runProtectionScenario(t, "prot-short-gap", bars, script)
	if len(trades) != 2 {
		t.Fatalf("events = %d, want 2", len(trades))
	}
	cl := trades[1]
	if cl.CloseReason != CloseReasonStopLoss || math.Abs(cl.Price-107) > 1e-9 {
		t.Errorf("short gap close = (%q, %v), want (stop_loss, 107)", cl.CloseReason, cl.Price)
	}
	if math.Abs(cl.RealizedPnL-(-350)) > 1e-6 {
		t.Errorf("realized = %v, want -350", cl.RealizedPnL)
	}
}
