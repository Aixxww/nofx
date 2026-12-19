package localdata

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"nofx/store"
)

func TestSymbolCoverageTrackerPerSymbolHonestyAndTruthTable(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) // bucket [12:00, 12:05)
	bStart := t0
	bEnd := t0.Add(5 * time.Minute)

	st := &fakeServiceStore{}
	cfg := DefaultServiceConfig
	cfg.UniverseMode = FlowUniverseModeDecoupled
	svc := NewService(st, cfg)
	svc.collector.coverage = NewSymbolCoverageTracker(t0.Add(-10 * time.Minute))
	cov := svc.collector.Coverage()

	// Connect at 11:55 with BTCUSDT (0 trades in 12:00-12:05 -> Scenario A: 0.0, complete=true)
	// and ETHUSDT (will unsubscribe mid-bucket at 12:02 with 0 trades -> Scenario B2: NULL, complete=false, source=aggtrade_ws_gap).
	cov.MarkConnectedSymbols(t0.Add(-5*time.Minute), []string{"BTCUSDT", "ETHUSDT", "XRPUSDT"})

	// XRPUSDT has 1 trade at 12:01, then unsubscribes mid-bucket at 12:03 -> Scenario B1: partial float, complete=false.
	svc.collector.Aggregator().Add("XRPUSDT", 2.0, 1000, true, t0.Add(time.Minute))
	cov.MarkUnsubscribed(t0.Add(2*time.Minute), []string{"ETHUSDT"})
	cov.MarkUnsubscribed(t0.Add(3*time.Minute), []string{"XRPUSDT"})

	// SOLUSDT subscribes mid-bucket at 12:01 and trades at 12:02 -> Scenario B1: partial float, complete=false.
	cov.MarkSubscribed(t0.Add(time.Minute), []string{"SOLUSDT"})
	svc.collector.Aggregator().Add("SOLUSDT", 200.0, 10, false, t0.Add(2*time.Minute))

	// ADAUSDT was NEVER subscribed -> Scenario C: no row emitted.
	if !cov.CoversSymbol("BTCUSDT", bStart, bEnd) {
		t.Fatal("untouched BTCUSDT must be complete across [12:00, 12:05)")
	}
	if cov.CoversSymbol("ETHUSDT", bStart, bEnd) || !cov.TouchedSymbol("ETHUSDT", bStart, bEnd) {
		t.Fatal("mid-bucket unsubscribed ETHUSDT must be touched=true, complete=false")
	}
	if cov.CoversSymbol("SOLUSDT", bStart, bEnd) || !cov.TouchedSymbol("SOLUSDT", bStart, bEnd) {
		t.Fatal("mid-bucket subscribed SOLUSDT must be touched=true, complete=false")
	}
	if cov.CoversSymbol("ADAUSDT", bStart, bEnd) || cov.TouchedSymbol("ADAUSDT", bStart, bEnd) {
		t.Fatal("never-subscribed ADAUSDT must be touched=false, complete=false")
	}

	flushStats := svc.flushDecoupledBuckets(bEnd.Add(5 * time.Second))
	if flushStats.TotalRows != 4 || flushStats.ZeroTradeComplete != 1 || flushStats.CompleteRows != 1 || flushStats.PartialRows != 3 {
		t.Fatalf("unexpected flushStats: %+v", flushStats)
	}

	// Verify Scenario A (BTCUSDT: 0 trades, full 5m covered -> explicit 0.0, complete=true).
	btcRows := st.flowRows("binance", "BTCUSDT")
	if len(btcRows) != 1 {
		t.Fatalf("BTCUSDT rows = %d, want 1", len(btcRows))
	}
	if btcRows[0].BucketComplete == nil || !*btcRows[0].BucketComplete {
		t.Fatalf("BTCUSDT BucketComplete = %v, want true", btcRows[0].BucketComplete)
	}
	if btcRows[0].BucketQuoteVolume == nil || *btcRows[0].BucketQuoteVolume != 0.0 ||
		btcRows[0].BucketNetSmall == nil || *btcRows[0].BucketNetSmall != 0.0 {
		t.Fatalf("BTCUSDT 0-trade covered bucket must write 0.0 (not NULL): %+v", btcRows[0])
	}
	if btcRows[0].BucketSource != "aggtrade_ws" {
		t.Fatalf("BTCUSDT source = %q, want aggtrade_ws", btcRows[0].BucketSource)
	}

	// Verify Scenario B2 (ETHUSDT: 0 trades, mid-bucket unsub -> NULL floats, complete=false, aggtrade_ws_gap).
	ethRows := st.flowRows("binance", "ETHUSDT")
	if len(ethRows) != 1 {
		t.Fatalf("ETHUSDT rows = %d, want 1", len(ethRows))
	}
	if ethRows[0].BucketComplete == nil || *ethRows[0].BucketComplete {
		t.Fatalf("ETHUSDT BucketComplete = %v, want false", ethRows[0].BucketComplete)
	}
	if ethRows[0].BucketQuoteVolume != nil || ethRows[0].BucketSource != "aggtrade_ws_gap" {
		t.Fatalf("ETHUSDT 0-trade partial bucket wrong: %+v", ethRows[0])
	}

	// Verify Scenario B1 (SOLUSDT & XRPUSDT: trades seen during partial coverage -> floats written, complete=false).
	for _, sym := range []string{"SOLUSDT", "XRPUSDT"} {
		rows := st.flowRows("binance", sym)
		if len(rows) != 1 || rows[0].BucketComplete == nil || *rows[0].BucketComplete || rows[0].BucketQuoteVolume == nil {
			t.Fatalf("%s partial trade bucket wrong: %+v", sym, rows)
		}
	}

	// Verify Scenario C (ADAUSDT: never subscribed -> 0 rows).
	if rows := st.flowRows("binance", "ADAUSDT"); len(rows) != 0 {
		t.Fatalf("unsubscribed ADAUSDT must emit 0 rows, got %+v", rows)
	}

	// Verify WS drop mid-bucket marks previously-covered BTCUSDT incomplete on the next bucket [12:05, 12:10).
	b2Start, b2End := bEnd, bEnd.Add(5*time.Minute)
	cov.MarkDisconnected(b2Start.Add(2 * time.Minute))
	cov.MarkConnectedSymbols(b2Start.Add(2*time.Minute+5*time.Second), []string{"BTCUSDT"})
	if cov.CoversSymbol("BTCUSDT", b2Start, b2End) {
		t.Fatal("WS disconnect inside [12:05, 12:10) must mark BTCUSDT incomplete")
	}

	// Verify Prune bounds closed span memory while keeping active open subscriptions intact.
	cov.Prune(b2End.Add(time.Hour))
	if !cov.CoversSymbol("BTCUSDT", b2End, b2End.Add(5*time.Minute)) {
		t.Fatal("Prune must preserve currently-open subscriptions")
	}
	var dummy store.FlowStatsSnapshot
	_ = dummy
}

func TestCollectorLargeUniverseChunkedDialAndSubscribe(t *testing.T) {
	var (
		mu          sync.Mutex
		dialStreams []string
		ctrlMsgs    []string
	)
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if q := r.URL.Query().Get("streams"); q != "" {
			dialStreams = strings.Split(q, "/")
		}
		mu.Unlock()
		conn, err := upgrader.Upgrade(rw, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			mu.Lock()
			ctrlMsgs = append(ctrlMsgs, string(raw))
			mu.Unlock()
		}
	}))
	t.Cleanup(srv.Close)

	c := NewAggTradeCollector()
	c.baseURL = "ws://" + strings.TrimPrefix(srv.URL, "http://")
	c.controlBatchDelay = time.Millisecond // fast test pacing

	syms := make([]string, 205)
	for i := range syms {
		syms[i] = fmt.Sprintf("COIN%03dUSDT", i)
	}
	c.SetSymbols(syms)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.runOnce(ctx, syms)
		done <- err
	}()

	// Wait until all 205 symbols are marked subscribed (100 in URL + 100 in chunk 1 + 5 in chunk 2).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		now := time.Now().UTC()
		if len(c.Coverage().TrackedSymbols(now, now.Add(time.Second))) == 205 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	now := time.Now().UTC()
	if got := len(c.Coverage().TrackedSymbols(now, now.Add(time.Second))); got != 205 {
		t.Fatalf("subscribed symbols = %d, want 205", got)
	}

	mu.Lock()
	gotDial := len(dialStreams)
	gotCtrl := len(ctrlMsgs)
	mu.Unlock()
	if gotDial != 100 {
		t.Fatalf("URL dial stream count = %d, want 100 (>150 hygiene cap)", gotDial)
	}
	if gotCtrl != 2 {
		t.Fatalf("post-dial SUBSCRIBE chunks = %d, want 2 (100 + 5)", gotCtrl)
	}
	cancel()
	<-done
}

func TestCoverageGraceAndMidBucketRedial(t *testing.T) {
	bStart := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	bEnd := bStart.Add(5 * time.Minute)

	// 1. 500ms boundary grace applies when subscribedAt - bucketStart <= 500ms and trades are in-order.
	cov := NewSymbolCoverageTracker(bStart.Add(-5 * time.Minute))
	cov.MarkConnectedSymbols(bStart.Add(-time.Second), []string{"BASEUSDT"})
	cov.MarkSubscribed(bStart.Add(250*time.Millisecond), []string{"GRACEUSDT"})
	cov.MarkSubscribed(bStart.Add(600*time.Millisecond), []string{"LATEUSDT"})

	if !cov.CoversSymbolInOrder("GRACEUSDT", bStart, bEnd, bStart.Add(time.Second), true) {
		t.Fatal("250ms post-boundary subscribe with in-order trade must pass 500ms grace")
	}
	if cov.CoversSymbolInOrder("GRACEUSDT", bStart, bEnd, bStart.Add(time.Second), false) {
		t.Fatal("out-of-order trades must reject 500ms grace")
	}
	if cov.CoversSymbolInOrder("GRACEUSDT", bStart, bEnd, bStart.Add(100*time.Millisecond), true) {
		t.Fatal("first trade before subscribedAt must reject 500ms grace")
	}
	if cov.CoversSymbolInOrder("LATEUSDT", bStart, bEnd, bStart.Add(time.Second), true) {
		t.Fatal(">500ms post-boundary subscribe must remain partial")
	}

	// 2. Proactive 24h redial schedules mid-bucket (HH:MM:30, MM%5 == 2), away from :00 boundaries.
	for _, connAt := range []time.Time{
		time.Date(2026, 12, 19, 0, 0, 5, 0, time.UTC),
		time.Date(2026, 12, 19, 0, 4, 59, 0, time.UTC),
		time.Date(2026, 12, 19, 12, 2, 30, 0, time.UTC),
	} {
		redialAt := nextMidBucketRedial(connAt)
		if redialAt.Sub(connAt) < 23*time.Hour+50*time.Minute || redialAt.Sub(connAt) > 24*time.Hour {
			t.Fatalf("redial %s out of [23h50m, 24h] window from %s", redialAt, connAt)
		}
		if redialAt.Second() != 30 || redialAt.Minute()%5 != 2 {
			t.Fatalf("redial %s must be mid-bucket (MM%%5==2, SS==30)", redialAt)
		}
	}
}
