package store

import (
	"path/filepath"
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

func TestFlowStatsWindowAndBatchUpperBound(t *testing.T) {
	s := newMarketDataStore(t)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var rows []FlowStatsSnapshot
	for _, off := range []time.Duration{-60 * time.Minute, -30 * time.Minute, 0, 5 * time.Minute, 10 * time.Minute} {
		r1 := flowRow("binance", "SOLUSDT", t0.Add(off))
		r1.NetFlowQuote = f64(100)
		r2 := flowRow("binance", "AVAXUSDT", t0.Add(off))
		r2.NetFlowQuote = f64(200)
		rows = append(rows, r1, r2)
	}
	if err := s.SaveFlowStats(rows, FlowStatsComputedColumns); err != nil {
		t.Fatalf("SaveFlowStats: %v", err)
	}

	win, err := s.FlowStatsWindow("binance", "SOLUSDT", t0.Add(-time.Hour), t0)
	if err != nil {
		t.Fatalf("FlowStatsWindow: %v", err)
	}
	if len(win) != 3 || win[len(win)-1].Ts != t0.Unix() {
		t.Fatalf("FlowStatsWindow leaked future rows or missed boundary: %+v", win)
	}

	batch, err := s.FlowStatsWindowBatch("binance", []string{"SOLUSDT", "AVAXUSDT"}, t0.Add(-time.Hour), t0)
	if err != nil {
		t.Fatalf("FlowStatsWindowBatch: %v", err)
	}
	if len(batch["SOLUSDT"]) != 3 || len(batch["AVAXUSDT"]) != 3 {
		t.Fatalf("FlowStatsWindowBatch counts = %d / %d, want 3 / 3", len(batch["SOLUSDT"]), len(batch["AVAXUSDT"]))
	}
	for _, sym := range []string{"SOLUSDT", "AVAXUSDT"} {
		for _, r := range batch[sym] {
			if r.Ts > t0.Unix() {
				t.Fatalf("future row %d > %d leaked for %s", r.Ts, t0.Unix(), sym)
			}
		}
	}
}

func TestFlowCoverageStatsScansAllAliasesOnSQLite(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "flow-coverage.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	mds := st.MarketData()

	evalTime := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	win4hStart := evalTime.Add(-4 * time.Hour)
	win1hStart := evalTime.Add(-1 * time.Hour)
	allCols := append(append(append([]string{}, FlowStatsOfficialColumns...), FlowStatsComputedColumns...), FlowStatsBucketColumns...)

	var computedRows []FlowStatsSnapshot

	// Outside 4h window (eval - 4h - 5m): must not be counted in NetFlowBuckets4h.
	outRow := flowRow("binance", "BTCUSDT", win4hStart.Add(-5*time.Minute))
	outRow.NetFlowQuote = f64(999)
	computedRows = append(computedRows, outRow)

	// BTCUSDT: 42 closed 5m net_flow buckets in [eval-4h, eval).
	for i := 0; i < 42; i++ {
		ts := win4hStart.Add(time.Duration(i) * 5 * time.Minute)
		r := flowRow("binance", "BTCUSDT", ts)
		r.NetFlowQuote = f64(float64(100 + i))
		r.CVDQuote = f64(float64(1000 + i*100))
		computedRows = append(computedRows, r)
	}
	if err := mds.SaveFlowStats(computedRows, FlowStatsComputedColumns); err != nil {
		t.Fatalf("SaveFlowStats computed batch: %v", err)
	}

	// BTCUSDT WS buckets: 1 complete outside 1h window (eval - 4h, must not count in 1h WS stats),
	// plus trailing 1h [eval-1h, eval) with 9 complete + 2 incomplete = 11 observed.
	compTrue := true
	wsRows := []FlowStatsSnapshot{{
		Exchange:       "binance",
		Symbol:         "BTCUSDT",
		Ts:             win4hStart.Unix(),
		BucketComplete: &compTrue,
		BucketSource:   "aggtrade_ws",
	}}
	for j := 0; j < 11; j++ {
		ts := win1hStart.Add(time.Duration(j) * 5 * time.Minute)
		comp := j < 9
		r := flowRow("binance", "BTCUSDT", ts)
		r.BucketComplete = &comp
		r.BucketSource = "aggtrade_ws"
		wsRows = append(wsRows, r)
	}
	if err := mds.SaveFlowStats(wsRows, FlowStatsBucketColumns); err != nil {
		t.Fatalf("SaveFlowStats WS batch: %v", err)
	}

	// Official LS ratios for BTCUSDT:
	//   - eval - 10m has BOTH global_ls_account and top_ls_position (valid pair).
	//   - eval - 5m has ONLY global_ls_account (incomplete pair -> must not advance LatestLSTs).
	validLSTs := evalTime.Add(-10 * time.Minute)
	lsPair := flowRow("binance", "BTCUSDT", validLSTs)
	lsPair.GlobalLSAccount = f64(1.18)
	lsPair.TopLSPosition = f64(1.42)
	lsHalf := flowRow("binance", "BTCUSDT", evalTime.Add(-5*time.Minute))
	lsHalf.GlobalLSAccount = f64(1.22)
	if err := mds.SaveFlowStats([]FlowStatsSnapshot{lsPair, lsHalf}, FlowStatsOfficialColumns); err != nil {
		t.Fatalf("SaveFlowStats official LS: %v", err)
	}

	// Row right at evalTime (ts == evalUnix): excluded from half-open [start, eval) bucket counts,
	// but visible to LatestKlineFlowTimestamps.
	atEval := flowRow("binance", "BTCUSDT", evalTime)
	atEval.NetFlowQuote = f64(500)
	atEval.BucketComplete = &compTrue
	atEval.BucketSource = "aggtrade_ws"
	if err := mds.SaveFlowStats([]FlowStatsSnapshot{atEval}, append(append([]string{}, FlowStatsComputedColumns...), FlowStatsBucketColumns...)); err != nil {
		t.Fatalf("SaveFlowStats atEval: %v", err)
	}

	// OKX row for BTCUSDT: must not affect binance coverage counts.
	okxRow := flowRow("okx", "BTCUSDT", evalTime.Add(-5*time.Minute))
	okxRow.NetFlowQuote = f64(777)
	okxRow.GlobalLSAccount = f64(1.1)
	okxRow.TopLSPosition = f64(1.2)
	okxRow.BucketComplete = &compTrue
	if err := mds.SaveFlowStats([]FlowStatsSnapshot{okxRow}, allCols); err != nil {
		t.Fatalf("SaveFlowStats okx: %v", err)
	}

	// SOLUSDT: 18 net_flow buckets in [eval-4h, eval), LS pair at evalTime, 3/4 complete WS buckets in 1h.
	var solRows []FlowStatsSnapshot
	var lastSOLKlineTs int64
	for i := 0; i < 18; i++ {
		ts := win4hStart.Add(time.Duration(i) * 5 * time.Minute)
		lastSOLKlineTs = ts.Unix()
		r := flowRow("binance", "SOLUSDT", ts)
		r.NetFlowQuote = f64(-50)
		solRows = append(solRows, r)
	}
	if err := mds.SaveFlowStats(solRows, FlowStatsComputedColumns); err != nil {
		t.Fatalf("SaveFlowStats SOL computed: %v", err)
	}
	var solWS []FlowStatsSnapshot
	for j := 0; j < 4; j++ {
		comp := j < 3
		r := flowRow("binance", "SOLUSDT", win1hStart.Add(time.Duration(j)*5*time.Minute))
		r.BucketComplete = &comp
		r.BucketSource = "aggtrade_ws"
		solWS = append(solWS, r)
	}
	if err := mds.SaveFlowStats(solWS, FlowStatsBucketColumns); err != nil {
		t.Fatalf("SaveFlowStats SOL WS: %v", err)
	}
	solLS := flowRow("binance", "SOLUSDT", evalTime)
	solLS.GlobalLSAccount = f64(0.95)
	solLS.TopLSPosition = f64(1.05)
	if err := mds.SaveFlowStats([]FlowStatsSnapshot{solLS}, FlowStatsOfficialColumns); err != nil {
		t.Fatalf("SaveFlowStats SOL LS: %v", err)
	}

	cov, err := mds.FlowCoverageStats("binance", []string{"BTCUSDT", "SOLUSDT", "MISSINGUSDT"}, evalTime)
	if err != nil {
		t.Fatalf("FlowCoverageStats: %v", err)
	}

	btc, ok := cov["BTCUSDT"]
	if !ok {
		t.Fatalf("BTCUSDT missing from FlowCoverageStats result: %+v", cov)
	}
	if btc.NetFlowBuckets4h != 42 {
		t.Fatalf("BTCUSDT NetFlowBuckets4h = %d, want 42", btc.NetFlowBuckets4h)
	}
	if btc.LatestLSTs != validLSTs.Unix() {
		t.Fatalf("BTCUSDT LatestLSTs = %d, want %d", btc.LatestLSTs, validLSTs.Unix())
	}
	if btc.WSCompleteBuckets1h != 9 || btc.WSObservedBuckets1h != 11 {
		t.Fatalf("BTCUSDT WS 1h complete/observed = %d/%d, want 9/11", btc.WSCompleteBuckets1h, btc.WSObservedBuckets1h)
	}

	sol, ok := cov["SOLUSDT"]
	if !ok {
		t.Fatalf("SOLUSDT missing from FlowCoverageStats result: %+v", cov)
	}
	if sol.NetFlowBuckets4h != 18 {
		t.Fatalf("SOLUSDT NetFlowBuckets4h = %d, want 18", sol.NetFlowBuckets4h)
	}
	if sol.LatestLSTs != evalTime.Unix() {
		t.Fatalf("SOLUSDT LatestLSTs = %d, want %d", sol.LatestLSTs, evalTime.Unix())
	}
	if sol.WSCompleteBuckets1h != 3 || sol.WSObservedBuckets1h != 4 {
		t.Fatalf("SOLUSDT WS 1h complete/observed = %d/%d, want 3/4", sol.WSCompleteBuckets1h, sol.WSObservedBuckets1h)
	}

	if _, exists := cov["MISSINGUSDT"]; exists {
		t.Fatalf("unexpected row for MISSINGUSDT: %+v", cov["MISSINGUSDT"])
	}

	latestTs, err := mds.LatestKlineFlowTimestamps("binance", []string{"BTCUSDT", "SOLUSDT", "MISSINGUSDT"})
	if err != nil {
		t.Fatalf("LatestKlineFlowTimestamps: %v", err)
	}
	if latestTs["BTCUSDT"] != evalTime.Unix() || latestTs["SOLUSDT"] != lastSOLKlineTs {
		t.Fatalf("LatestKlineFlowTimestamps = %+v, want BTC=%d SOL=%d", latestTs, evalTime.Unix(), lastSOLKlineTs)
	}
}
