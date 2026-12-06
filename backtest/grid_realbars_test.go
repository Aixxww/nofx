package backtest

import (
	"context"
	"encoding/csv"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"nofx/market"
	"nofx/store"
)

// loadRealBars reads the committed real-bar sample (96 BTCUSDT 15m
// bars from Binance futures archives, 2025-11-11) used by the grid
// identity test.
func loadRealBars(t *testing.T) []market.Kline {
	t.Helper()
	path := filepath.Join("testdata", "btcusdt_15m_real_96.csv")
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open testdata: %v", err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatalf("read testdata: %v", err)
	}
	parse := func(s string) float64 {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatalf("parse %q: %v", s, err)
		}
		return v
	}
	parseI := func(s string) int64 {
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			t.Fatalf("parse %q: %v", s, err)
		}
		return v
	}
	var bars []market.Kline
	for _, row := range rows[1:] {
		bars = append(bars, market.Kline{
			OpenTime:  parseI(row[0]),
			Open:      parse(row[1]),
			High:      parse(row[2]),
			Low:       parse(row[3]),
			Close:     parse(row[4]),
			Volume:    parse(row[5]),
			CloseTime: parseI(row[6]),
		})
	}
	if len(bars) != 96 {
		t.Fatalf("testdata bars = %d, want 96", len(bars))
	}
	return bars
}

// TestGridBacktestRealBarsIdentity runs the grid simulator over REAL
// BTCUSDT 15m bars two ways — the bare simulator and the full Manager
// pipeline — and asserts:
//
//  1. the accounting identity Equity == Initial + RealizedGross
//     - TotalFees + Unrealized holds exactly on the bare sim;
//  2. the Manager run reproduces the bare sim's final equity and
//     event stream (the whole stack is a faithful driver of the sim);
//  3. at least one grid_level_fill round trip occurred.
func TestGridBacktestRealBarsIdentity(t *testing.T) {
	bars := loadRealBars(t)
	gridCfg := &store.GridStrategyConfig{
		Symbol:          "BTCUSDT",
		GridCount:       10,
		TotalInvestment: 5000,
		Leverage:        1,
		LowerPrice:      100547.62,
		UpperPrice:      108926.58,
		Distribution:    "uniform",
	}
	const initial = 10000.0
	const feeBps = 5.0

	// --- bare simulator ---
	sim := NewGridSim(gridCfg, initial, feeBps, 0)
	if err := sim.Initialize(bars[0].Open, 0); err != nil {
		t.Fatal(err)
	}
	eventCount := 0
	levelFills := 0
	for _, b := range bars {
		for _, ev := range sim.ProcessBar(b, b.CloseTime) {
			eventCount++
			if ev.CloseReason == CloseReasonGridLevelFill {
				levelFills++
			}
		}
	}
	lastClose := bars[len(bars)-1].Close
	equity, unrealized, _ := sim.EquityAt(lastClose)
	snap := sim.Snapshot()
	identity := initial + snap.RealizedGross - snap.TotalFees + unrealized
	if math.Abs(equity-identity) > 1e-6 {
		t.Errorf("identity broken: equity %.10f != initial+gross-fees+unrealized %.10f", equity, identity)
	}
	if levelFills == 0 {
		t.Fatal("expected at least one grid_level_fill round trip on real bars")
	}

	// --- full Manager pipeline over the same bars ---
	tmp := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()

	specs := make([]barSpec, len(bars))
	for i, b := range bars {
		specs[i] = barSpec{b.Open, b.High, b.Low, b.Close}
	}
	windowStart := time.UnixMilli(bars[0].OpenTime).UTC()
	cfg := BacktestConfig{
		RunID:                "grid-realbars-run",
		UserID:               "test-user",
		Timeframes:           []string{fixtureTF},
		DecisionTimeframe:    fixtureTF,
		DecisionCadenceNBars: 1,
		StartTS:              windowStart.Unix(),
		EndTS:                windowStart.Add(time.Duration(len(bars)) * 15 * time.Minute).Unix(),
		InitialBalance:       initial,
		FeeBps:               feeBps,
		SlippageBps:          0,
		Leverage:             LeverageConfig{BTCETHLeverage: 5, AltcoinLeverage: 5},
		GridConfig:           gridCfg,
	}
	origLoader := dataFeedLoader
	dataFeedLoader = func(c BacktestConfig) (*DataFeed, error) {
		return buildOHLCFeed(c, windowStart.UnixMilli(), specs), nil
	}
	defer func() { dataFeedLoader = origLoader }()

	mgr := NewManager(nil)
	if _, err := mgr.Start(context.Background(), cfg); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := mgr.Wait(cfg.RunID); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if status := mgr.Status(cfg.RunID); status == nil || status.State != RunStateCompleted {
		t.Fatalf("state = %v, want completed", status)
	}
	trades, err := mgr.LoadTrades(cfg.RunID, 10000)
	if err != nil {
		t.Fatalf("load trades: %v", err)
	}
	if len(trades) != eventCount {
		t.Errorf("manager events = %d, bare sim = %d", len(trades), eventCount)
	}
	eqPoints, err := mgr.LoadEquity(cfg.RunID, fixtureTF, 10000)
	if err != nil {
		t.Fatalf("load equity: %v", err)
	}
	if len(eqPoints) != len(bars) {
		t.Fatalf("equity points = %d, want %d", len(eqPoints), len(bars))
	}
	finalEq := eqPoints[len(eqPoints)-1].Equity
	if math.Abs(finalEq-equity) > 1e-6 {
		t.Errorf("manager final equity %.10f != bare sim %.10f", finalEq, equity)
	}
}
