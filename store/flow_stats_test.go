package store

import (
	"testing"
	"time"
)

func flowRow(exchange, symbol string, ts time.Time) FlowStatsSnapshot {
	return FlowStatsSnapshot{Exchange: exchange, Symbol: symbol, Ts: ts.Unix()}
}

func TestFlowStatsUpsertMergesWritersAndDedupes(t *testing.T) {
	s := newMarketDataStore(t)
	ts := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	// Writer 1 (official REST) writes ratios + OI.
	official := flowRow("binance", "BTCUSDT", ts)
	official.GlobalLSAccount = f64(1.25)
	official.OpenInterest = f64(50000)
	if err := s.SaveFlowStats([]FlowStatsSnapshot{official}, FlowStatsOfficialColumns); err != nil {
		t.Fatalf("save official: %v", err)
	}

	// Writer 2 (aggTrade buckets) writes only its own columns into the
	// same (exchange, symbol, ts) row.
	complete := true
	bucket := flowRow("binance", "BTCUSDT", ts)
	bucket.BucketNetLarge = f64(-123456)
	bucket.BucketComplete = &complete
	bucket.BucketSource = "aggtrade_ws"
	if err := s.SaveFlowStats([]FlowStatsSnapshot{bucket}, FlowStatsBucketColumns); err != nil {
		t.Fatalf("save bucket: %v", err)
	}

	rows, err := s.FlowStatsSince("binance", "BTCUSDT", ts.Add(-time.Minute))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected one merged row, got %d", len(rows))
	}
	got := rows[0]
	if got.GlobalLSAccount == nil || *got.GlobalLSAccount != 1.25 {
		t.Fatalf("official field lost in merge: %+v", got)
	}
	if got.BucketNetLarge == nil || *got.BucketNetLarge != -123456 {
		t.Fatalf("bucket field lost in merge: %+v", got)
	}
	if got.BucketComplete == nil || !*got.BucketComplete {
		t.Fatalf("bucket completeness lost: %+v", got)
	}

	// Idempotent re-run of the official writer with a revised value:
	// still one row, official value updated, bucket fields untouched.
	official.GlobalLSAccount = f64(1.30)
	if err := s.SaveFlowStats([]FlowStatsSnapshot{official}, FlowStatsOfficialColumns); err != nil {
		t.Fatalf("re-save official: %v", err)
	}
	rows, err = s.FlowStatsSince("binance", "BTCUSDT", ts.Add(-time.Minute))
	if err != nil {
		t.Fatalf("read back 2: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("dedupe failed: %d rows", len(rows))
	}
	if *rows[0].GlobalLSAccount != 1.30 {
		t.Fatalf("official value not updated: %v", *rows[0].GlobalLSAccount)
	}
	if rows[0].BucketNetLarge == nil || *rows[0].BucketNetLarge != -123456 {
		t.Fatalf("bucket field clobbered by official re-save: %+v", rows[0])
	}

	// The OKX leg keys separately by exchange.
	okx := flowRow("okx", "BTCUSDT", ts)
	okx.TakerLSRatio = f64(0.9)
	if err := s.SaveFlowStats([]FlowStatsSnapshot{okx}, FlowStatsOfficialColumns); err != nil {
		t.Fatalf("save okx: %v", err)
	}
	okxRows, err := s.FlowStatsSince("okx", "BTCUSDT", ts.Add(-time.Minute))
	if err != nil || len(okxRows) != 1 {
		t.Fatalf("okx rows = %d, err = %v", len(okxRows), err)
	}
}

func TestFlowCVDAnchorAndPrune(t *testing.T) {
	s := newMarketDataStore(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, cvd := range []float64{100, 250, 225} {
		row := flowRow("binance", "ETHUSDT", t0.Add(time.Duration(i)*5*time.Minute))
		row.CVDQuote = f64(cvd)
		row.NetFlowQuote = f64(1)
		if err := s.SaveFlowStats([]FlowStatsSnapshot{row}, FlowStatsComputedColumns); err != nil {
			t.Fatalf("save %d: %v", i, err)
		}
	}
	// Anchor before the third bucket is the second bucket's CVD.
	anchor, ok, err := s.FlowCVDAnchor("binance", "ETHUSDT", t0.Add(10*time.Minute))
	if err != nil || !ok || anchor != 250 {
		t.Fatalf("anchor = %v, ok = %v, err = %v", anchor, ok, err)
	}
	// No anchor exists before the first bucket.
	if _, ok, err := s.FlowCVDAnchor("binance", "ETHUSDT", t0); err != nil || ok {
		t.Fatalf("early anchor ok = %v, err = %v", ok, err)
	}
	// Prune (via the shared market-data prune) drops old flow rows.
	if err := s.PruneMarketData(t0.Add(10 * time.Minute)); err != nil {
		t.Fatalf("prune: %v", err)
	}
	rows, err := s.FlowStatsSince("binance", "ETHUSDT", t0)
	if err != nil {
		t.Fatalf("read after prune: %v", err)
	}
	if len(rows) != 1 || rows[0].CVDQuote == nil || *rows[0].CVDQuote != 225 {
		t.Fatalf("rows after prune = %+v", rows)
	}
}
