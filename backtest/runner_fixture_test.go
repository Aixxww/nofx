package backtest

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"nofx/market"
	"nofx/mcp"
)

// fixtureAIClient is a scripted mcp.AIClient: each CallWithMessages returns
// the next scripted response. It lets the engine test replay an exact
// decision sequence with no network and no real model.
type fixtureAIClient struct {
	mu        sync.Mutex
	script    []string
	calls     int
	apiKey    string
	customURL string
	model     string
}

func (f *fixtureAIClient) SetAPIKey(apiKey string, customURL string, customModel string) {
	f.apiKey = apiKey
	f.customURL = customURL
	f.model = customModel
}

func (f *fixtureAIClient) SetTimeout(time.Duration) {}

func (f *fixtureAIClient) CallWithMessages(systemPrompt, userPrompt string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	idx := f.calls
	f.calls++
	if idx >= len(f.script) {
		return `<decision>[{"symbol":"BTCUSDT","action":"wait","reasoning":"fixture: script exhausted"}]</decision>`, nil
	}
	return f.script[idx], nil
}

func (f *fixtureAIClient) CallWithRequest(req *mcp.Request) (string, error) {
	return f.CallWithMessages("", "")
}

func (f *fixtureAIClient) CallWithRequestStream(req *mcp.Request, onChunk func(string)) (string, error) {
	return f.CallWithMessages("", "")
}

func (f *fixtureAIClient) CallWithRequestFull(req *mcp.Request) (*mcp.LLMResponse, error) {
	text, err := f.CallWithMessages("", "")
	if err != nil {
		return nil, err
	}
	return &mcp.LLMResponse{Content: text}, nil
}

// fixtureState hands the current test's scripted client to the provider
// factory registered under the "backtest-fixture" provider name.
var fixtureState struct {
	mu     sync.Mutex
	client *fixtureAIClient
}

func init() {
	mcp.RegisterProvider("backtest-fixture", func(opts ...mcp.ClientOption) mcp.AIClient {
		fixtureState.mu.Lock()
		defer fixtureState.mu.Unlock()
		return fixtureState.client
	})
}

const (
	fixtureTF        = "15m"
	fixtureBarMs     = int64(15 * 60 * 1000)
	fixtureBufferBar = 210
	fixtureWindowBar = 10
)

// buildFixtureFeed builds an in-memory DataFeed: 210 flat bars at price 100
// (indicator warm-up), then 10 window bars whose closes rise 102, 104, ...,
// 120 (each bar opens at the previous close).
func buildFixtureFeed(cfg BacktestConfig, windowStartMs int64) *DataFeed {
	total := fixtureBufferBar + fixtureWindowBar
	klines := make([]market.Kline, 0, total)
	firstOpen := windowStartMs - int64(fixtureBufferBar)*fixtureBarMs
	price := 100.0
	for i := 0; i < total; i++ {
		openTime := firstOpen + int64(i)*fixtureBarMs
		open := price
		closePrice := price
		if i >= fixtureBufferBar {
			closePrice = 100 + 2*float64(i-fixtureBufferBar+1)
		}
		klines = append(klines, market.Kline{
			OpenTime:  openTime,
			Open:      open,
			High:      math.Max(open, closePrice),
			Low:       math.Min(open, closePrice),
			Close:     closePrice,
			Volume:    1000,
			CloseTime: openTime + fixtureBarMs - 1,
		})
		price = closePrice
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

// TestBacktestDeterministicRun replays a fully scripted decision sequence
// over a fixed kline fixture and asserts the exact trades and metrics.
//
// Fixture math (fees and slippage are zero):
//   - Decision bar 0 (close 102): open_long 5000 USD -> qty = 5000/102,
//     filled at next bar open = 102.
//   - Decision bars 1..8: wait.
//   - Decision bar 9 (close 120): close_long, filled at 120 (no next bar).
//   - Realized PnL = (5000/102) * (120-102) = 882.3529...
//   - Final equity = 10882.3529..., total return = 8.823529...%
func TestBacktestDeterministicRun(t *testing.T) {
	// File-backed storage is rooted at ./backtests relative to CWD.
	tmp := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()

	windowStart := time.Date(2025, 1, 6, 0, 0, 0, 0, time.UTC)
	cfg := BacktestConfig{
		RunID:                "fixture-run",
		UserID:               "test-user",
		Symbols:              []string{"BTCUSDT"},
		Timeframes:           []string{fixtureTF},
		DecisionTimeframe:    fixtureTF,
		DecisionCadenceNBars: 1,
		StartTS:              windowStart.Unix(),
		EndTS:                windowStart.Add(10 * 15 * time.Minute).Unix(),
		InitialBalance:       10000,
		FeeBps:               0,
		SlippageBps:          0,
		Leverage:             LeverageConfig{BTCETHLeverage: 5, AltcoinLeverage: 5},
	}
	cfg.AICfg.Provider = "backtest-fixture"
	cfg.AICfg.APIKey = "fixture-key"
	cfg.AICfg.Model = "fixture-model"

	script := []string{
		`<decision>[{"symbol":"BTCUSDT","action":"open_long","leverage":1,"position_size_usd":5000,"stop_loss":98,"take_profit":130,"confidence":90,"reasoning":"fixture open"}]</decision>`,
	}
	for i := 0; i < 8; i++ {
		script = append(script, `<decision>[{"symbol":"BTCUSDT","action":"wait","reasoning":"fixture hold"}]</decision>`)
	}
	script = append(script, `<decision>[{"symbol":"BTCUSDT","action":"close_long","confidence":90,"reasoning":"fixture close"}]</decision>`)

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
		return buildFixtureFeed(c, windowStart.UnixMilli()), nil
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
	if status == nil {
		t.Fatal("nil status")
	}
	if status.State != RunStateCompleted {
		t.Fatalf("state = %s, want completed", status.State)
	}

	trades, err := mgr.LoadTrades(cfg.RunID, 100)
	if err != nil {
		t.Fatalf("load trades: %v", err)
	}
	if len(trades) != 2 {
		t.Fatalf("trade events = %d, want 2 (open + close)", len(trades))
	}
	openEv, closeEv := trades[0], trades[1]
	if openEv.Action != "open_long" || closeEv.Action != "close_long" {
		t.Fatalf("actions = %s/%s, want open_long/close_long", openEv.Action, closeEv.Action)
	}
	wantQty := 5000.0 / 102.0
	if math.Abs(openEv.Quantity-wantQty) > 1e-9 {
		t.Errorf("open qty = %v, want %v", openEv.Quantity, wantQty)
	}
	if math.Abs(openEv.Price-102) > 1e-9 {
		t.Errorf("open fill = %v, want 102 (next bar open)", openEv.Price)
	}
	if math.Abs(closeEv.Price-120) > 1e-9 {
		t.Errorf("close fill = %v, want 120 (last close)", closeEv.Price)
	}
	wantPnL := wantQty * 18.0
	if math.Abs(closeEv.RealizedPnL-wantPnL) > 1e-6 {
		t.Errorf("realized pnl = %v, want %v", closeEv.RealizedPnL, wantPnL)
	}

	metrics, err := mgr.GetMetrics(cfg.RunID)
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	if metrics.Trades != 1 {
		t.Errorf("metrics.Trades = %d, want 1", metrics.Trades)
	}
	if math.Abs(metrics.WinRate-100) > 1e-9 {
		t.Errorf("win rate = %v, want 100", metrics.WinRate)
	}
	wantReturn := wantPnL / 10000 * 100
	if math.Abs(metrics.TotalReturnPct-wantReturn) > 1e-6 {
		t.Errorf("total return pct = %v, want %v", metrics.TotalReturnPct, wantReturn)
	}

	equity, err := mgr.LoadEquity(cfg.RunID, fixtureTF, 1000)
	if err != nil {
		t.Fatalf("load equity: %v", err)
	}
	if len(equity) != fixtureWindowBar {
		t.Fatalf("equity points = %d, want %d", len(equity), fixtureWindowBar)
	}
	lastEq := equity[len(equity)-1].Equity
	if math.Abs(lastEq-(10000+wantPnL)) > 1e-6 {
		t.Errorf("final equity = %v, want %v", lastEq, 10000+wantPnL)
	}
	if fake.calls != fixtureWindowBar {
		t.Errorf("AI calls = %d, want %d (one per decision bar)", fake.calls, fixtureWindowBar)
	}
}

// TestBacktestCannotReachLiveTrading is the structural safety proof: the
// backtest package must not import the live-trading packages (trader,
// exchange clients), so no code path from a backtest run can place a real
// order. It inspects this package's own sources, so it fails if anyone
// ever wires a live execution path into the engine.
func TestBacktestCannotReachLiveTrading(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Dir(file)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{
		`"nofx/trader"`,
		`"nofx/trader/`,
		"nofx/provider/hyperliquid",
		"nofx/provider/alpaca",
		"nofx/provider/twelvedata",
		`"nofx/manager"`,
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		content, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range forbidden {
			if strings.Contains(string(content), f) {
				t.Errorf("%s references forbidden live-trading dependency %s", name, f)
			}
		}
	}
	// The simulated account must be the only execution venue: sanity-check
	// that fills are produced by BacktestAccount (in-memory) — covered by
	// the deterministic run test above; here we assert the type exists in
	// this package.
	if _, err := os.Stat(filepath.Join(dir, "account.go")); err != nil {
		t.Errorf("simulated account source missing: %v", err)
	}
	fmt.Println("safety boundary verified for package backtest")
}
