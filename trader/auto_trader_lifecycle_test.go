package trader

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nofx/kernel"
	"nofx/mcp"
	"nofx/notify"
	"nofx/store"
)

type noopLifecycleAIClient struct{}

const noopWaitJSON = `[{"symbol":"BTCUSDT","action":"wait","reasoning":"hold"}]`

func (noopLifecycleAIClient) SetAPIKey(string, string, string)            {}
func (noopLifecycleAIClient) SetTimeout(time.Duration)                    {}
func (noopLifecycleAIClient) CallWithMessages(_, _ string) (string, error) { return noopWaitJSON, nil }
func (noopLifecycleAIClient) CallWithRequest(*mcp.Request) (string, error) { return noopWaitJSON, nil }
func (noopLifecycleAIClient) CallWithRequestStream(_ *mcp.Request, onChunk func(string)) (string, error) {
	if onChunk != nil {
		onChunk(noopWaitJSON)
	}
	return noopWaitJSON, nil
}
func (noopLifecycleAIClient) CallWithRequestFull(*mcp.Request) (*mcp.LLMResponse, error) {
	return &mcp.LLMResponse{Content: noopWaitJSON}, nil
}

type lifecycleTestExchange struct {
	*p47MockExchange
	hedgeErr       error
	hedgeCalls     atomic.Int64
	syncStartedCh  chan struct{}
	syncFinished   atomic.Bool
	syncHoldOnStop time.Duration
}

func (e *lifecycleTestExchange) EnsureHedgeMode() error {
	e.hedgeCalls.Add(1)
	return e.hedgeErr
}

func (e *lifecycleTestExchange) StartOrderSync(_ string, _ string, _ string, st *store.Store, _ time.Duration, stop <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if e.syncStartedCh != nil {
			close(e.syncStartedCh)
		}
		<-stop
		if e.syncHoldOnStop > 0 {
			time.Sleep(e.syncHoldOnStop)
		}
		// Simulate an in-flight OrderSync SQLite operation finishing right before exit.
		if st != nil {
			_, _ = st.Order().GetMaxTradeIDsByExchange("ex-lifecycle")
		}
		e.syncFinished.Store(true)
	}()
	return done
}

func newLifecycleTestAutoTrader(t *testing.T, ex *lifecycleTestExchange) (*AutoTrader, *store.Store) {
	t.Helper()
	st, err := store.New(filepath.Join(t.TempDir(), "lifecycle.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "static"
	cfg.CoinSource.StaticCoins = []string{}

	at := &AutoTrader{
		id:                    "trader-lifecycle-1",
		name:                  "LifecycleGuardTrader",
		userID:                "user-lifecycle-1",
		exchange:              "binance",
		exchangeID:            "", // bypass planning-lease DB row check while keeping st != nil for OrderSync
		initialBalance:        1000.0,
		config:                AutoTraderConfig{ID: "trader-lifecycle-1", Name: "LifecycleGuardTrader", ScanInterval: 30 * time.Second, StrategyConfig: &cfg},
		trader:                ex,
		mcpClient:             noopLifecycleAIClient{},
		store:                 st,
		strategyEngine:        kernel.NewStrategyEngine(&cfg),
		positionFirstSeenTime: make(map[string]int64),
		peakPnLCache:          make(map[string]float64),
	}
	return at, st
}

func TestAutoTraderRunRejectsDuplicateConcurrentStart(t *testing.T) {
	origDispatcher := notify.Default
	notify.Default = notify.NewDispatcher(64)
	t.Cleanup(func() { notify.Default = origDispatcher })

	t.Run("duplicate_Run_rejected_and_Stop_waits_for_OrderSync", func(t *testing.T) {
		syncStarted := make(chan struct{})
		ex := &lifecycleTestExchange{
			p47MockExchange: newP47MockExchange(),
			syncStartedCh:   syncStarted,
			syncHoldOnStop:  60 * time.Millisecond,
		}
		at, _ := newLifecycleTestAutoTrader(t, ex)

		primaryErrCh := make(chan error, 1)
		go func() {
			primaryErrCh <- at.Run()
		}()

		select {
		case <-syncStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for primary AutoTrader.Run() to start OrderSync")
		}

		// Fire 8 concurrent duplicate Run() calls; every one must fail immediately
		// without overwriting stopMonitorCh or spawning duplicate monitors.
		const dupN = 8
		var dupWg sync.WaitGroup
		dupErrs := make([]error, dupN)
		for i := 0; i < dupN; i++ {
			dupWg.Add(1)
			go func(idx int) {
				defer dupWg.Done()
				dupErrs[idx] = at.Run()
			}(i)
		}
		dupWg.Wait()

		for i, err := range dupErrs {
			if err == nil {
				t.Fatalf("duplicate Run() #%d unexpectedly succeeded", i)
			}
			if !strings.Contains(err.Error(), "is already running") {
				t.Fatalf("duplicate Run() #%d returned unexpected error: %v", i, err)
			}
		}
		if ex.hedgeCalls.Load() != 1 {
			t.Fatalf("expected EnsureHedgeMode called exactly once (by primary Run), got %d", ex.hedgeCalls.Load())
		}

		// Stop() must block until the primary loop, drawdown monitor, AND in-flight
		// OrderSync goroutine finish.
		at.Stop()
		if !ex.syncFinished.Load() {
			t.Fatal("expected Stop() to wait for in-flight OrderSync goroutine to finish before returning")
		}

		select {
		case err := <-primaryErrCh:
			if err != nil {
				t.Fatalf("primary Run() returned unexpected error on Stop(): %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("primary Run() did not exit after Stop() — stopMonitorCh was corrupted or orphaned")
		}
	})

	t.Run("Run_fails_closed_and_emits_error_when_EnsureHedgeMode_fails", func(t *testing.T) {
		localDispatcher := notify.NewDispatcher(16)
		prev := notify.Default
		notify.Default = localDispatcher
		defer func() { notify.Default = prev }()

		sink := &captureSink{events: make(chan notify.Event, 4)}
		notify.RegisterSink(sink)

		ex := &lifecycleTestExchange{
			p47MockExchange: newP47MockExchange(),
			hedgeErr:        errors.New("code=-4068: open orders block position mode switch"),
		}
		at, _ := newLifecycleTestAutoTrader(t, ex)

		err := at.Run()
		if err == nil {
			t.Fatal("expected Run() to fail closed when EnsureHedgeMode fails")
		}
		if !strings.Contains(err.Error(), "hedge mode preflight failed") {
			t.Fatalf("unexpected preflight error: %v", err)
		}

		status := at.GetStatus()
		if running, _ := status["is_running"].(bool); running {
			t.Fatal("expected is_running=false after failed Hedge Mode preflight")
		}

		select {
		case ev := <-sink.events:
			if ev.Kind != notify.KindTraderError || !strings.Contains(ev.Err, "hedge mode preflight failed") {
				t.Fatalf("unexpected notify event: %+v", ev)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("expected trader_error notification on failed Hedge Mode preflight")
		}
	})
}
