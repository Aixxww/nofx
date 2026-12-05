package localdata

import (
	"context"
	"testing"
	"time"

	"nofx/store"
)

func flowTestService(t *testing.T, st *fakeServiceStore) *Service {
	t.Helper()
	svc := NewService(st, DefaultServiceConfig)
	svc.fetcher = testFetcher(fixtureFlowBinance(t).URL)
	svc.okx = testOKXClient(fixtureOKX(t).URL)
	st.pools = [][]store.AI500PoolEntry{
		{{Symbol: "BTCUSDT", Rank: 1, Score: 90, ComputedAt: time.Now().UTC()}},
	}
	return svc
}

func TestRefreshFlowOnceMergesAllLegs(t *testing.T) {
	st := &fakeServiceStore{}
	svc := flowTestService(t, st)

	if err := svc.RefreshFlowOnce(context.Background()); err != nil {
		t.Fatalf("RefreshFlowOnce: %v", err)
	}

	rows := st.flowRows("binance", "BTCUSDT")
	if len(rows) != 3 {
		t.Fatalf("binance rows = %d, want 3 (2 five-pack buckets + 1 kline-only bucket)", len(rows))
	}
	// Bucket 0: official five-pack AND computed flow merged in one row.
	r0 := rows[0]
	if r0.GlobalLSAccount == nil || *r0.GlobalLSAccount != 1.25 {
		t.Fatalf("row0 official missing: %+v", r0)
	}
	if r0.NetFlowQuote == nil || *r0.NetFlowQuote != 400 {
		t.Fatalf("row0 net flow = %v, want +400", r0.NetFlowQuote)
	}
	// CVD from anchor 0: +400, 0, +100 across the three kline buckets.
	wantCVD := []float64{400, 0, 100}
	for i, want := range wantCVD {
		if rows[i].CVDQuote == nil || *rows[i].CVDQuote != want {
			t.Fatalf("row%d CVD = %v, want %v", i, rows[i].CVDQuote, want)
		}
	}

	okxRows := st.flowRows("okx", "BTCUSDT")
	if len(okxRows) != 2 {
		t.Fatalf("okx rows = %d, want 2", len(okxRows))
	}
	if okxRows[0].TakerLSRatio == nil || *okxRows[0].TakerLSRatio != 600.5/400.5 {
		t.Fatalf("okx taker ratio wrong: %+v", okxRows[0])
	}

	// Idempotent re-run: same rows, same CVD values, no duplicates.
	if err := svc.RefreshFlowOnce(context.Background()); err != nil {
		t.Fatalf("second RefreshFlowOnce: %v", err)
	}
	rows2 := st.flowRows("binance", "BTCUSDT")
	if len(rows2) != 3 {
		t.Fatalf("after re-run binance rows = %d, want 3", len(rows2))
	}
	for i, want := range wantCVD {
		if rows2[i].CVDQuote == nil || *rows2[i].CVDQuote != want {
			t.Fatalf("after re-run row%d CVD = %v, want %v", i, rows2[i].CVDQuote, want)
		}
	}
}

func TestRefreshFlowOnceOKXFailureIsolated(t *testing.T) {
	st := &fakeServiceStore{}
	svc := flowTestService(t, st)
	svc.okx = testOKXClient("http://127.0.0.1:1") // dead OKX leg

	if err := svc.RefreshFlowOnce(context.Background()); err != nil {
		t.Fatalf("OKX failure must not fail the cycle: %v", err)
	}
	if rows := st.flowRows("binance", "BTCUSDT"); len(rows) != 3 {
		t.Fatalf("binance rows = %d, want 3 despite OKX outage", len(rows))
	}
	if rows := st.flowRows("okx", "BTCUSDT"); len(rows) != 0 {
		t.Fatalf("okx rows = %d, want 0", len(rows))
	}
}

func TestRefreshFlowOnceFlushesBuckets(t *testing.T) {
	st := &fakeServiceStore{}
	svc := flowTestService(t, st)

	// One large taker buy in an already-finalized bucket.
	now := time.Now().UTC()
	bucketStart := now.Add(-15 * time.Minute).Truncate(5 * time.Minute)
	svc.collector.Aggregator().Add("BTCUSDT", 100, 2500, true, bucketStart.Add(time.Minute))

	if err := svc.RefreshFlowOnce(context.Background()); err != nil {
		t.Fatalf("RefreshFlowOnce: %v", err)
	}
	var found *store.FlowStatsSnapshot
	flushed := st.flowRows("binance", "BTCUSDT")
	for i := range flushed {
		if flushed[i].Ts == bucketStart.Unix() {
			found = &flushed[i]
		}
	}
	if found == nil {
		t.Fatal("bucket row not flushed")
	}
	if found.BucketNetLarge == nil || *found.BucketNetLarge != 250_000 {
		t.Fatalf("bucket large net = %v, want +250000", found.BucketNetLarge)
	}
	if found.BucketSource != "aggtrade_ws" {
		t.Fatalf("bucket source = %q", found.BucketSource)
	}
	// The bucket predates coverage tracking, so it must be flagged
	// partial — never silently complete.
	if found.BucketComplete == nil || *found.BucketComplete {
		t.Fatalf("bucket complete = %v, want false (partial)", found.BucketComplete)
	}
}

func TestRefreshFlowOnceEmptyPoolSkips(t *testing.T) {
	st := &fakeServiceStore{}
	svc := NewService(st, DefaultServiceConfig)
	if err := svc.RefreshFlowOnce(context.Background()); err != nil {
		t.Fatalf("empty pool must be a no-op: %v", err)
	}
	if len(st.flow) != 0 {
		t.Fatalf("flow rows written for empty pool: %d", len(st.flow))
	}
}
