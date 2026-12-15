package localdata

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"nofx/market/binancegate"
	"nofx/store"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) ResetAndString() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	b.buf.Reset()
	return s
}

func TestEmitFlowTelemetry_Accumulates418And429AcrossServiceRestartAndFormatsZeroFlush(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "telemetry-restart.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	mds := st.MarketData()

	evalTime := time.Date(2026, 12, 16, 12, 5, 0, 0, time.UTC)
	// Seed 8 trailing 1h WS rows for BTCUSDT: 7 complete, 1 partial -> ws_1h = 87.5%.
	for i := 0; i < 8; i++ {
		ts := evalTime.Add(-time.Duration(i+1) * 5 * time.Minute).Unix()
		comp := i < 7
		qv := 1000.0
		if err := mds.SaveFlowStats([]store.FlowStatsSnapshot{
			{
				Exchange:          "binance",
				Symbol:            "BTCUSDT",
				Ts:                ts,
				BucketQuoteVolume: &qv,
				BucketComplete:    &comp,
				BucketSource:      "aggtrade_ws",
			},
		}, store.FlowStatsBucketColumns); err != nil {
			t.Fatalf("seed ws row %d: %v", i, err)
		}
	}

	logCapture := &lockedLogBuffer{}
	origLogOut := log.Writer()
	log.SetOutput(logCapture)
	defer log.SetOutput(origLogOut)

	evalSyms := []string{"BTCUSDT"}
	cfg := DefaultServiceConfig
	cfg.UniverseMode = FlowUniverseModeDecoupled

	// --- Process 1 (svc1 with fresh gate1) ---
	svc1 := NewService(mds, cfg)
	gate1 := binancegate.New()
	svc1.fetcher.Gate = gate1

	// Cycle 1: 1x HTTP 418 + 2x HTTP 429, zero-flush WS cycle (TotalRows == 0).
	_ = gate1.Record418(evalTime.Add(-2*time.Minute), "/fapi/v1/klines", http.Header{}, "ip ban")
	_ = gate1.Record429(evalTime.Add(-90*time.Second), "/fapi/v1/klines", http.Header{}, "rate limit 1")
	_ = gate1.Record429(evalTime.Add(-60*time.Second), "/fapi/v1/klines", http.Header{}, "rate limit 2")

	svc1.emitFlowTelemetry(evalTime, evalSyms, FlowCycleTelemetry{
		Mode:            FlowUniverseModeDecoupled,
		Cycle:           1,
		UniverseSymbols: 1,
		ActiveSymbols:   1,
		WSFlush:         WSBucketFlushStats{TotalRows: 0},
	})

	sum1 := svc1.LastTelemetry()
	if sum1.HTTP418Count != 1 || sum1.HTTP429Count != 2 {
		t.Fatalf("svc1 cycle 1 counts = (418:%d, 429:%d), want (1, 2)", sum1.HTTP418Count, sum1.HTTP429Count)
	}
	line1 := logCapture.ResetAndString()
	if !strings.Contains(line1, "ws_comp=n/a(rows=0)") {
		t.Fatalf("zero-flush cycle must format ws_comp=n/a(rows=0), got log: %s", line1)
	}
	if strings.Contains(line1, "ws_comp=0.0%(rows=0") {
		t.Fatalf("zero-flush cycle must not emit false-alarm ws_comp=0.0%%(rows=0), got log: %s", line1)
	}
	if !strings.Contains(line1, "ws_1h=87.5%") {
		t.Fatalf("log line must always print ws_1h=87.5%%, got log: %s", line1)
	}
	if !strings.Contains(line1, "418=1 429=2") {
		t.Fatalf("log line must print 418=1 429=2, got log: %s", line1)
	}

	// Cycle 2 on same svc1: 0 new 418s, 1 new 429 (gate1 totals: 418=1, 429=3), non-zero WS flush.
	_ = gate1.Record429(evalTime.Add(time.Minute), "/fapi/v1/klines", http.Header{}, "rate limit 3")
	svc1.emitFlowTelemetry(evalTime.Add(5*time.Minute), evalSyms, FlowCycleTelemetry{
		Mode:            FlowUniverseModeDecoupled,
		Cycle:           2,
		UniverseSymbols: 1,
		ActiveSymbols:   1,
		WSFlush: WSBucketFlushStats{
			TotalRows:         10,
			CompleteRows:      9,
			ZeroTradeComplete: 2,
			PartialRows:       1,
		},
	})
	sum2 := svc1.LastTelemetry()
	if sum2.HTTP418Count != 1 || sum2.HTTP429Count != 3 {
		t.Fatalf("svc1 cycle 2 delta accumulation failed: got (418:%d, 429:%d), want (1, 3)", sum2.HTTP418Count, sum2.HTTP429Count)
	}
	line2 := logCapture.ResetAndString()
	if !strings.Contains(line2, "ws_comp=90.0%(rows=10,zero=2,part=1)") || !strings.Contains(line2, "ws_1h=") {
		t.Fatalf("non-zero flush cycle must format ws_comp=90.0%%(rows=10,zero=2,part=1) + ws_1h, got log: %s", line2)
	}

	// --- Simulate Process Restart: Process 2 (svc2 over same SQLite DB with fresh zeroed gate2) ---
	svc2 := NewService(mds, cfg)
	gate2 := binancegate.New() // Count418 == 0, Count429 == 0 on boot
	svc2.fetcher.Gate = gate2

	// Cycle 1 after restart: 0 new 418/429 events -> MUST preserve (1, 3) from SQLite instead of overwriting with (0, 0)!
	svc2.emitFlowTelemetry(evalTime.Add(10*time.Minute), evalSyms, FlowCycleTelemetry{
		Mode:            FlowUniverseModeDecoupled,
		Cycle:           1,
		UniverseSymbols: 1,
		ActiveSymbols:   1,
		WSFlush:         WSBucketFlushStats{TotalRows: 0},
	})
	sum3 := svc2.LastTelemetry()
	if sum3.HTTP418Count != 1 || sum3.HTTP429Count != 3 || sum3.TotalCycles != 3 {
		t.Fatalf("post-restart cycle 1 wiped cumulative counts: got (cycles:%d, 418:%d, 429:%d), want (3, 1, 3)",
			sum3.TotalCycles, sum3.HTTP418Count, sum3.HTTP429Count)
	}
	line3 := logCapture.ResetAndString()
	if !strings.Contains(line3, "ws_comp=n/a(rows=0)") || !strings.Contains(line3, "418=1 429=3") {
		t.Fatalf("post-restart cycle 1 log must preserve 418=1 429=3 and ws_comp=n/a(rows=0), got: %s", line3)
	}

	// Cycle 2 after restart: 2 new 418s + 1 new 429 on gate2 -> cumulative totals must reach (1+2=3, 3+1=4)!
	_ = gate2.Record418(evalTime.Add(12*time.Minute), "/fapi/v1/klines", http.Header{}, "ip ban 2")
	_ = gate2.Record418(evalTime.Add(13*time.Minute), "/fapi/v1/klines", http.Header{}, "ip ban 3")
	_ = gate2.Record429(evalTime.Add(14*time.Minute), "/fapi/v1/klines", http.Header{}, "rate limit 4")

	svc2.emitFlowTelemetry(evalTime.Add(15*time.Minute), evalSyms, FlowCycleTelemetry{
		Mode:            FlowUniverseModeDecoupled,
		Cycle:           2,
		UniverseSymbols: 1,
		ActiveSymbols:   1,
		WSFlush:         WSBucketFlushStats{TotalRows: 0},
	})
	sum4 := svc2.LastTelemetry()
	if sum4.HTTP418Count != 3 || sum4.HTTP429Count != 4 || sum4.TotalCycles != 4 {
		t.Fatalf("post-restart cycle 2 monotonic accumulation failed: got (cycles:%d, 418:%d, 429:%d), want (4, 3, 4)",
			sum4.TotalCycles, sum4.HTTP418Count, sum4.HTTP429Count)
	}

	rawJSON, err := mds.GetSystemConfig(FlowTelemetrySystemConfigKey)
	if err != nil || rawJSON == "" {
		t.Fatalf("GetSystemConfig(%s): err=%v", FlowTelemetrySystemConfigKey, err)
	}
	var persisted FlowTelemetrySummary
	if err := json.Unmarshal([]byte(rawJSON), &persisted); err != nil {
		t.Fatalf("unmarshal persisted telemetry: %v", err)
	}
	if persisted.HTTP418Count != 3 || persisted.HTTP429Count != 4 || persisted.TotalCycles != 4 {
		t.Fatalf("persisted SQLite telemetry mismatch: got %+v, want 418=3 429=4 cycles=4", persisted)
	}
}
