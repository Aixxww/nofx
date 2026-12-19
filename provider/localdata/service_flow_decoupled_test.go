package localdata

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"nofx/store"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWarmBackfillCapAndThreeShardCoverage(t *testing.T) {
	var (
		mu             sync.Mutex
		officialLimits = map[string][]int{}
		klineLimits    = map[string][]int{}
	)
	base := time.Now().UTC().Truncate(5 * time.Minute).Add(-15 * time.Minute)
	ms := func(min int) int64 { return base.Add(time.Duration(min) * time.Minute).UnixMilli() }

	binMux := http.NewServeMux()
	handleOfficial := func(w http.ResponseWriter, r *http.Request) {
		sym := r.URL.Query().Get("symbol")
		lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if r.URL.Path == "/futures/data/openInterestHist" {
			mu.Lock()
			officialLimits[sym] = append(officialLimits[sym], lim)
			mu.Unlock()
			fmt.Fprintf(w, `[{"symbol":%q,"sumOpenInterest":"1000","sumOpenInterestValue":"100000","timestamp":%d}]`, sym, ms(10))
			return
		}
		fmt.Fprintf(w, `[{"symbol":%q,"longShortRatio":"1.2","buySellRatio":"1.1","buyVol":"60","sellVol":"50","timestamp":%d}]`, sym, ms(10))
	}
	for _, p := range []string{
		"/futures/data/openInterestHist",
		"/futures/data/globalLongShortAccountRatio",
		"/futures/data/topLongShortAccountRatio",
		"/futures/data/topLongShortPositionRatio",
		"/futures/data/takerlongshortRatio",
	} {
		binMux.HandleFunc(p, handleOfficial)
	}
	binMux.HandleFunc("/fapi/v1/klines", func(w http.ResponseWriter, r *http.Request) {
		sym := r.URL.Query().Get("symbol")
		lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		mu.Lock()
		klineLimits[sym] = append(klineLimits[sym], lim)
		mu.Unlock()
		fmt.Fprintf(w, `[[%d,"10","11","9","10","100",%d,"1000",10,"60","600","0"]]`, ms(10), ms(15)-1)
	})
	binSrv := httptest.NewServer(binMux)
	t.Cleanup(binSrv.Close)

	okxSrv := dynamicOKX(t)
	st, err := store.New(filepath.Join(t.TempDir(), "decoupled.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	mds := st.MarketData()

	// Configure small bounds so test runs fast: MinSize=6, MaxSize=20, ShardCount=3, MaxWarmBackfillsPerCycle=4.
	cfg := DefaultServiceConfig
	cfg.UniverseMode = FlowUniverseModeDecoupled
	cfg.Universe.MinSize = 6
	cfg.Universe.MaxSize = 20
	cfg.Universe.ShardCount = 3
	cfg.Universe.MaxWarmBackfillsPerCycle = 4

	now := time.Now().UTC()
	var snaps []store.MarketSnapshot
	for i := 0; i < 12; i++ {
		snaps = append(snaps, store.MarketSnapshot{
			CapturedAt:  now,
			Symbol:      fmt.Sprintf("COIN%02dUSDT", i),
			LastPrice:   10,
			QuoteVolume: 15_000_000 + float64(i)*1_000_000, // COIN11 highest QV
		})
	}
	if err := mds.SaveSnapshots(snaps); err != nil {
		t.Fatalf("SaveSnapshots: %v", err)
	}

	svc := NewService(mds, cfg)
	svc.fetcher = testFetcher(binSrv.URL)
	svc.okx = testOKXClient(okxSrv.URL)

	// Cycle 1: All 12 symbols enter at once.
	// - Unsharded 5m klines run for ALL 12 with warmEntryKlineLimit=52.
	// - Official limit=75 warm backfills MUST be capped at MaxWarmBackfillsPerCycle=4 (COIN11, COIN10, COIN09, COIN08).
	if err := svc.RefreshFlowOnce(context.Background()); err != nil {
		t.Fatalf("cycle 1: %v", err)
	}
	mu.Lock()
	if len(klineLimits) != 12 {
		t.Fatalf("cycle 1 klines polled %d symbols, want all 12", len(klineLimits))
	}
	for sym, lims := range klineLimits {
		if lims[0] != 52 {
			t.Fatalf("cycle 1 %s kline limit = %d, want 52", sym, lims[0])
		}
	}
	warm75Cycle1 := 0
	for _, lims := range officialLimits {
		if len(lims) > 0 && lims[0] == 75 {
			warm75Cycle1++
		}
	}
	mu.Unlock()
	if warm75Cycle1 != 4 {
		t.Fatalf("cycle 1 warm official (limit=75) count = %d, want capped at 4", warm75Cycle1)
	}
	for _, topSym := range []string{"COIN11USDT", "COIN10USDT", "COIN09USDT", "COIN08USDT"} {
		mu.Lock()
		lims := officialLimits[topSym]
		mu.Unlock()
		if len(lims) != 1 || lims[0] != 75 {
			t.Fatalf("highest-QV entrant %s must be prioritized in cycle 1 warm batch, got %v", topSym, lims)
		}
	}

	// Cycles 2 & 3: remaining 8 warm backfills drain at 4/cycle, and across the 3-cycle
	// shard rotation 100% of the 12 symbols receive official stats + steady-state limit=13 klines.
	for c := 2; c <= 3; c++ {
		if err := svc.RefreshFlowOnce(context.Background()); err != nil {
			t.Fatalf("cycle %d: %v", c, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for i := 0; i < 12; i++ {
		sym := fmt.Sprintf("COIN%02dUSDT", i)
		if len(officialLimits[sym]) == 0 {
			t.Fatalf("%s never received official stats across 3 shard cycles", sym)
		}
		// By cycle 2+, symbol already has persisted net_flow_quote (gap < 50m) and once warm-backfilled uses kline limit=13.
		kl := klineLimits[sym]
		if len(kl) != 3 || kl[2] != 13 {
			t.Fatalf("%s kline limits across 3 cycles = %v, expected steady-state 13 by cycle 3", sym, kl)
		}
	}

	// Verify persisted telemetry in system_config.
	rawTel, err := mds.GetSystemConfig(FlowTelemetrySystemConfigKey)
	if err != nil || rawTel == "" {
		t.Fatalf("telemetry not persisted to system_config: err=%v", err)
	}
	var tel FlowTelemetrySummary
	if err := json.Unmarshal([]byte(rawTel), &tel); err != nil {
		t.Fatalf("decode telemetry JSON: %v", err)
	}
	if tel.TotalCycles != 3 || tel.Latest.Mode != FlowUniverseModeDecoupled || tel.Latest.WarmPending != 0 {
		t.Fatalf("unexpected persisted telemetry summary: %+v", tel)
	}
}

func TestOfficialFailureDoesNotAbortKlinesOrClobberExistingOfficialCols(t *testing.T) {
	base := time.Now().UTC().Truncate(5 * time.Minute).Add(-10 * time.Minute)
	ts0 := base.Unix()

	st, err := store.New(filepath.Join(t.TempDir(), "indep.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	mds := st.MarketData()

	// Seed an existing row at ts0 carrying official GlobalLSAccount & OpenInterest.
	gls := 1.42
	oi := 9999.0
	if err := mds.SaveFlowStats([]store.FlowStatsSnapshot{{
		Exchange:        "binance",
		Symbol:          "BTCUSDT",
		Ts:              ts0,
		OpenInterest:    &oi,
		GlobalLSAccount: &gls,
	}}, store.FlowStatsOfficialColumns); err != nil {
		t.Fatalf("seed official row: %v", err)
	}
	_ = mds.SaveSnapshots([]store.MarketSnapshot{{
		CapturedAt: time.Now().UTC(), Symbol: "BTCUSDT", LastPrice: 100000, QuoteVolume: 500_000_000,
	}})

	// Server returns HTTP 500 on all /futures/data/* legs, while /fapi/v1/klines succeeds at ts0!
	binMux := http.NewServeMux()
	binMux.HandleFunc("/futures/data/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"code":-1000,"msg":"upstream outage"}`)
	})
	binMux.HandleFunc("/fapi/v1/klines", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[[%d,"100","101","99","100","10",%d,"1000",10,"7","750","0"]]`,
			base.UnixMilli(), base.Add(5*time.Minute).UnixMilli()-1)
	})
	binSrv := httptest.NewServer(binMux)
	t.Cleanup(binSrv.Close)

	cfg := DefaultServiceConfig
	cfg.UniverseMode = FlowUniverseModeDecoupled
	cfg.Universe.MinSize = 1
	svc := NewService(mds, cfg)
	svc.fetcher = testFetcher(binSrv.URL)
	svc.okx = testOKXClient("http://127.0.0.1:1")

	if err := svc.RefreshFlowOnce(context.Background()); err != nil {
		t.Fatalf("RefreshFlowOnce must succeed when klines persist rows despite /futures/data outage: %v", err)
	}

	rows, err := mds.FlowStatsSince("binance", "BTCUSDT", base.Add(-time.Minute))
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v err=%v", rows, err)
	}
	// NetFlowQuote must be populated (2*750 - 1000 = +500), AND prior Official columns must NOT be clobbered!
	if rows[0].NetFlowQuote == nil || *rows[0].NetFlowQuote != 500 {
		t.Fatalf("NetFlowQuote missing after /futures/data failure: %+v", rows[0])
	}
	if rows[0].GlobalLSAccount == nil || *rows[0].GlobalLSAccount != 1.42 || rows[0].OpenInterest == nil || *rows[0].OpenInterest != 9999.0 {
		t.Fatalf("kline upsert clobbered pre-existing official columns: %+v", rows[0])
	}
}

func TestCVDAnchorContiguityGuardResetsAcrossUnbridgedGap(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "cvd.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	mds := st.MarketData()

	t0 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	oldCVD := 50_000.0
	oldNF := 1_000.0
	if err := mds.SaveFlowStats([]store.FlowStatsSnapshot{{
		Exchange:     "binance",
		Symbol:       "ETHUSDT",
		Ts:           t0.Unix(),
		NetFlowQuote: &oldNF,
		CVDQuote:     &oldCVD,
	}}, store.FlowStatsComputedColumns); err != nil {
		t.Fatalf("seed anchor: %v", err)
	}

	svc := NewService(mds, DefaultServiceConfig)
	// Contiguous next 5m bucket (t0 + 300s): continues from 50,000.
	if got := svc.resolveContiguousCVDAnchor("binance", "ETHUSDT", t0.Add(5*time.Minute)); got != 50_000.0 {
		t.Fatalf("contiguous anchor = %v, want 50000", got)
	}
	// Unbridged gap (t0 + 2h > 300s): resets anchor to 0.0 instead of silent gap-stitching (§6.3 #2).
	if got := svc.resolveContiguousCVDAnchor("binance", "ETHUSDT", t0.Add(2*time.Hour)); got != 0.0 {
		t.Fatalf("unbridged gap anchor = %v, want 0.0 reset", got)
	}
}

func TestOKX51001NegativeCacheShortCircuitsAndExpires(t *testing.T) {
	var okxHits atomic.Int32
	var lastLimit string
	var mu sync.Mutex

	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		okxHits.Add(1)
		mu.Lock()
		lastLimit = r.URL.Query().Get("limit")
		mu.Unlock()
		if r.URL.Query().Get("instId") == "UNLISTED-USDT-SWAP" {
			fmt.Fprint(w, `{"code":"51001","msg":"Instrument ID does not exist","data":[]}`)
			return
		}
		// Return two timestamps: base-60m (older than cutoff) and base (within cutoff).
		oldMs := base.Add(-60 * time.Minute).UnixMilli()
		curMs := base.UnixMilli()
		if r.URL.Path == "/api/v5/rubik/stat/taker-volume-contract" {
			fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%d","100","200"],["%d","100","300"]]}`, oldMs, curMs)
			return
		}
		fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%d","1.1"],["%d","1.5"]]}`, oldMs, curMs)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	now := base
	c := testOKXClient(srv.URL)
	c.nowFn = func() time.Time { return now }

	// 1. Unlisted symbol returns 51001 on leg 1 -> aborts legs 2-5 immediately (1 HTTP call, not 5!).
	pts, skipped, err := c.FetchFlowStatsWithLimit(context.Background(), "UNLISTEDUSDT", 15, base.Add(-30*time.Minute))
	if err != nil || !skipped || len(pts) != 0 {
		t.Fatalf("1st unlisted call: pts=%d skipped=%v err=%v", len(pts), skipped, err)
	}
	if got := okxHits.Load(); got != 1 {
		t.Fatalf("51001 on leg 1 must abort legs 2-5: HTTP calls = %d, want 1", got)
	}

	// 2. Within 24h TTL: 0 HTTP calls made!
	now = base.Add(12 * time.Hour)
	pts, skipped, err = c.FetchFlowStatsWithLimit(context.Background(), "UNLISTEDUSDT", 15, base.Add(-30*time.Minute))
	if err != nil || !skipped || okxHits.Load() != 1 {
		t.Fatalf("cached unlisted call must make 0 HTTP calls: hits=%d skipped=%v err=%v", okxHits.Load(), skipped, err)
	}

	// 3. After 24h TTL expires: re-probes leg 1 once (+1 hit -> 2).
	now = base.Add(24*time.Hour + time.Minute)
	_, skipped, _ = c.FetchFlowStatsWithLimit(context.Background(), "UNLISTEDUSDT", 15, base.Add(-30*time.Minute))
	if !skipped || okxHits.Load() != 2 {
		t.Fatalf("after 24h expiry expected re-probe (2 total hits), got %d", okxHits.Load())
	}

	// 4. Listed symbol passes &limit=15 and filters out rows older than cutoff.
	okxHits.Store(0)
	pts, skipped, err = c.FetchFlowStatsWithLimit(context.Background(), "BTCUSDT", 15, base.Add(-30*time.Minute))
	if err != nil || skipped || len(pts) != 1 || !pts[0].Ts.Equal(base) {
		t.Fatalf("listed call with cutoff: pts=%+v skipped=%v err=%v", pts, skipped, err)
	}
	mu.Lock()
	gotLim := lastLimit
	mu.Unlock()
	if gotLim != "15" || okxHits.Load() != 5 {
		t.Fatalf("listed call limit=%q hits=%d, want limit=15 and 5 legs", gotLim, okxHits.Load())
	}
}

func TestShadowModePollsPoolEveryCycleAndShardsUniverseExtras(t *testing.T) {
	var (
		mu           sync.Mutex
		officialSyms = map[string]int{}
		klineSyms    = map[string]int{}
	)
	base := time.Now().UTC().Truncate(5 * time.Minute).Add(-10 * time.Minute)
	binMux := http.NewServeMux()
	binMux.HandleFunc("/futures/data/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/futures/data/openInterestHist" {
			mu.Lock()
			officialSyms[r.URL.Query().Get("symbol")]++
			mu.Unlock()
		}
		fmt.Fprintf(w, `[]`)
	})
	binMux.HandleFunc("/fapi/v1/klines", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		klineSyms[r.URL.Query().Get("symbol")]++
		mu.Unlock()
		fmt.Fprintf(w, `[[%d,"10","11","9","10","100",%d,"1000",10,"60","600","0"]]`,
			base.UnixMilli(), base.Add(5*time.Minute).UnixMilli()-1)
	})
	binSrv := httptest.NewServer(binMux)
	t.Cleanup(binSrv.Close)

	st, err := store.New(filepath.Join(t.TempDir(), "shadow.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	mds := st.MarketData()

	now := time.Now().UTC()
	// Pool has POOLONLYUSDT ($6M < $10M, so only in pool, NOT in FlowUniverse).
	_ = mds.SavePool([]store.AI500PoolEntry{
		{ComputedAt: now, Symbol: "POOLONLYUSDT", Rank: 1, Score: 88},
	})
	// Snapshots have 6 liquid $20M coins across all 3 shards.
	snaps := []store.MarketSnapshot{
		{CapturedAt: now, Symbol: "POOLONLYUSDT", LastPrice: 1, QuoteVolume: 6_000_000},
	}
	for i := 0; i < 6; i++ {
		snaps = append(snaps, store.MarketSnapshot{
			CapturedAt:  now,
			Symbol:      fmt.Sprintf("UNIV%02dUSDT", i),
			LastPrice:   10,
			QuoteVolume: 20_000_000,
		})
	}
	_ = mds.SaveSnapshots(snaps)

	cfg := DefaultServiceConfig
	cfg.UniverseMode = FlowUniverseModeShadow
	cfg.Universe.MinSize = 6
	cfg.Universe.ShardCount = 3
	cfg.Universe.MaxWarmBackfillsPerCycle = 1 // keep most extras purely shard-driven on cycle 1-3

	svc := NewService(mds, cfg)
	svc.fetcher = testFetcher(binSrv.URL)
	svc.okx = testOKXClient(dynamicOKX(t).URL)

	// Run 3 consecutive shadow cycles: POOLONLYUSDT must be polled on official stats EVERY cycle (3/3),
	// while all 7 active symbols (1 pool + 6 universe) get 5m klines every cycle (3/3) and >=1 official poll!
	for c := 0; c < 3; c++ {
		if err := svc.RefreshFlowOnce(context.Background()); err != nil {
			t.Fatalf("shadow cycle %d: %v", c, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if officialSyms["POOLONLYUSDT"] != 3 {
		t.Fatalf("shadow pool symbol official polls = %d, want 3 (unsharded every 5m)", officialSyms["POOLONLYUSDT"])
	}
	if klineSyms["POOLONLYUSDT"] != 3 {
		t.Fatalf("shadow pool symbol kline polls = %d, want 3", klineSyms["POOLONLYUSDT"])
	}
	for i := 0; i < 6; i++ {
		sym := fmt.Sprintf("UNIV%02dUSDT", i)
		if klineSyms[sym] != 3 {
			t.Fatalf("shadow universe symbol %s kline polls = %d, want 3", sym, klineSyms[sym])
		}
		if officialSyms[sym] < 1 {
			t.Fatalf("shadow universe symbol %s official polls = %d, want >= 1 across K=3 rotation", sym, officialSyms[sym])
		}
	}
}

func TestFlowTelemetryCoverageFromRealSQLite(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "telemetry-coverage.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	mds := st.MarketData()

	evalTime := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	win4hStart := evalTime.Add(-4 * time.Hour)
	win1hStart := evalTime.Add(-1 * time.Hour)

	seedSymbol := func(symbol string, nfBuckets int, lsAge time.Duration, wsComp, wsPart int) {
		var compRows []store.FlowStatsSnapshot
		for i := 0; i < nfBuckets; i++ {
			nf := 250.0 + float64(i)
			cvd := float64((i + 1) * 250)
			compRows = append(compRows, store.FlowStatsSnapshot{
				Exchange:     "binance",
				Symbol:       symbol,
				Ts:           win4hStart.Add(time.Duration(i) * 5 * time.Minute).Unix(),
				NetFlowQuote: &nf,
				CVDQuote:     &cvd,
			})
		}
		if err := mds.SaveFlowStats(compRows, store.FlowStatsComputedColumns); err != nil {
			t.Fatalf("seed %s computed: %v", symbol, err)
		}

		gls, tls := 1.15, 1.35
		if err := mds.SaveFlowStats([]store.FlowStatsSnapshot{{
			Exchange:        "binance",
			Symbol:          symbol,
			Ts:              evalTime.Add(-lsAge).Unix(),
			GlobalLSAccount: &gls,
			TopLSPosition:   &tls,
		}}, store.FlowStatsOfficialColumns); err != nil {
			t.Fatalf("seed %s official: %v", symbol, err)
		}

		var wsRows []store.FlowStatsSnapshot
		for j := 0; j < wsComp+wsPart; j++ {
			comp := j < wsComp
			wsRows = append(wsRows, store.FlowStatsSnapshot{
				Exchange:       "binance",
				Symbol:         symbol,
				Ts:             win1hStart.Add(time.Duration(j) * 5 * time.Minute).Unix(),
				BucketComplete: &comp,
				BucketSource:   "aggtrade_ws",
			})
		}
		if len(wsRows) > 0 {
			if err := mds.SaveFlowStats(wsRows, store.FlowStatsBucketColumns); err != nil {
				t.Fatalf("seed %s ws: %v", symbol, err)
			}
		}
	}

	// BTCUSDT: 46/48 4h buckets (>=36), LS 15m old (<=30m & <=2h), 10/12 1h WS complete -> flow_ok=true.
	seedSymbol("BTCUSDT", 46, 15*time.Minute, 10, 2)
	// ETHUSDT: 36/48 4h buckets (>=36), LS 90m old (<=2h, >30m), 6/6 1h WS complete -> flow_ok=true.
	seedSymbol("ETHUSDT", 36, 90*time.Minute, 6, 0)
	// XRPUSDT: 35/48 4h buckets (<36), LS 10m old (<=30m & <=2h), 0/2 1h WS complete -> flow_ok=false.
	seedSymbol("XRPUSDT", 35, 10*time.Minute, 0, 2)

	evalSyms := []string{"BTCUSDT", "ETHUSDT", "XRPUSDT"}
	cov, err := mds.FlowCoverageStats("binance", evalSyms, evalTime)
	if err != nil {
		t.Fatalf("FlowCoverageStats: %v", err)
	}
	if cov["BTCUSDT"].NetFlowBuckets4h != 46 || cov["BTCUSDT"].WSCompleteBuckets1h != 10 || cov["BTCUSDT"].WSObservedBuckets1h != 12 {
		t.Fatalf("BTCUSDT coverage mismatch: %+v", cov["BTCUSDT"])
	}
	if cov["ETHUSDT"].NetFlowBuckets4h != 36 || cov["ETHUSDT"].WSCompleteBuckets1h != 6 || cov["ETHUSDT"].WSObservedBuckets1h != 6 {
		t.Fatalf("ETHUSDT coverage mismatch: %+v", cov["ETHUSDT"])
	}
	if cov["XRPUSDT"].NetFlowBuckets4h != 35 || cov["XRPUSDT"].WSCompleteBuckets1h != 0 || cov["XRPUSDT"].WSObservedBuckets1h != 2 {
		t.Fatalf("XRPUSDT coverage mismatch: %+v", cov["XRPUSDT"])
	}

	cfg := DefaultServiceConfig
	cfg.UniverseMode = FlowUniverseModeShadow
	svc := NewService(mds, cfg)
	svc.emitFlowTelemetry(evalTime, evalSyms, FlowCycleTelemetry{
		Mode:            FlowUniverseModeShadow,
		Cycle:           1,
		UniverseSymbols: len(evalSyms),
		ActiveSymbols:   len(evalSyms),
	})

	got := svc.LastTelemetry().Latest
	if got.EvaluatedSymbols != 3 {
		t.Fatalf("EvaluatedSymbols = %d, want 3", got.EvaluatedSymbols)
	}
	if got.FlowOKCount != 2 || got.FlowOKPct != 66.67 {
		t.Fatalf("flow_ok = %d (%.2f%%), want 2 (66.67%%)", got.FlowOKCount, got.FlowOKPct)
	}
	if got.NetFlow4hOKCount != 2 || got.NetFlow4hOKPct != 66.67 {
		t.Fatalf("nf4h_ok = %d (%.2f%%), want 2 (66.67%%)", got.NetFlow4hOKCount, got.NetFlow4hOKPct)
	}
	if got.LSFresh2hCount != 3 || got.LSFresh2hPct != 100.0 {
		t.Fatalf("ls_2h = %d (%.2f%%), want 3 (100.00%%)", got.LSFresh2hCount, got.LSFresh2hPct)
	}
	if got.LSFresh30mCount != 2 || got.LSFresh30mPct != 66.67 {
		t.Fatalf("ls_30m = %d (%.2f%%), want 2 (66.67%%)", got.LSFresh30mCount, got.LSFresh30mPct)
	}
	// Total 1h WS complete = 10 + 6 + 0 = 16; observed = 12 + 6 + 2 = 20 -> 80.0%.
	if got.WSCompletePct1h != 80.0 {
		t.Fatalf("ws_complete_pct_1h = %.2f%%, want 80.00%%", got.WSCompletePct1h)
	}

	rawTel, err := mds.GetSystemConfig(FlowTelemetrySystemConfigKey)
	if err != nil || rawTel == "" {
		t.Fatalf("persisted telemetry missing: err=%v", err)
	}
	var persisted FlowTelemetrySummary
	if err := json.Unmarshal([]byte(rawTel), &persisted); err != nil {
		t.Fatalf("unmarshal persisted telemetry: %v", err)
	}
	if persisted.Latest.FlowOKPct != 66.67 || persisted.Latest.NetFlow4hOKPct != 66.67 || persisted.Latest.WSCompletePct1h != 80.0 {
		t.Fatalf("persisted telemetry mismatch: %+v", persisted.Latest)
	}

	t.Run("end_to_end_refresh_shadow", func(t *testing.T) {
		e2eStore, err := store.New(filepath.Join(t.TempDir(), "shadow-e2e.db"))
		if err != nil {
			t.Fatalf("store.New: %v", err)
		}
		defer e2eStore.Close()
		e2eMDS := e2eStore.MarketData()

		now := time.Now().UTC()
		latestClosed := now.Truncate(5 * time.Minute).Add(-5 * time.Minute)
		var klineJSON []byte
		klineJSON = append(klineJSON, '[')
		for i := 39; i >= 0; i-- {
			openT := latestClosed.Add(-time.Duration(i) * 5 * time.Minute)
			closeT := openT.Add(5*time.Minute).UnixMilli() - 1
			if len(klineJSON) > 1 {
				klineJSON = append(klineJSON, ',')
			}
			klineJSON = append(klineJSON, fmt.Sprintf(`[%d,"100","101","99","100","10",%d,"1000",10,"6","650","0"]`,
				openT.UnixMilli(), closeT)...)
		}
		klineJSON = append(klineJSON, ']')

		mux := http.NewServeMux()
		mux.HandleFunc("/futures/data/openInterestHist", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `[{"symbol":%q,"sumOpenInterest":"1000","sumOpenInterestValue":"100000","timestamp":%d}]`,
				r.URL.Query().Get("symbol"), latestClosed.UnixMilli())
		})
		mux.HandleFunc("/futures/data/", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `[{"symbol":%q,"longShortRatio":"1.25","buySellRatio":"1.10","buyVol":"60","sellVol":"50","timestamp":%d}]`,
				r.URL.Query().Get("symbol"), latestClosed.UnixMilli())
		})
		mux.HandleFunc("/fapi/v1/klines", func(w http.ResponseWriter, r *http.Request) {
			w.Write(klineJSON)
		})
		binSrv := httptest.NewServer(mux)
		t.Cleanup(binSrv.Close)

		_ = e2eMDS.SaveSnapshots([]store.MarketSnapshot{
			{CapturedAt: now, Symbol: "BTCUSDT", LastPrice: 100000, QuoteVolume: 500_000_000},
		})
		e2eCfg := DefaultServiceConfig
		e2eCfg.UniverseMode = FlowUniverseModeShadow
		e2eCfg.Universe.MinSize = 1
		e2eSvc := NewService(e2eMDS, e2eCfg)
		e2eSvc.fetcher = testFetcher(binSrv.URL)
		e2eSvc.okx = testOKXClient(dynamicOKX(t).URL)

		if err := e2eSvc.RefreshFlowOnce(context.Background()); err != nil {
			t.Fatalf("RefreshFlowOnce: %v", err)
		}
		latest := e2eSvc.LastTelemetry().Latest
		if latest.FlowOKCount != 1 || latest.FlowOKPct != 100.0 || latest.NetFlow4hOKPct != 100.0 {
			t.Fatalf("shadow RefreshFlowOnce telemetry = %+v, want flow_ok=100%% and nf4h_ok=100%%", latest)
		}
	})
}

func TestNextBoundaryTimeAndTwoLaneCommit(t *testing.T) {
	// Verify HH:MM:03 wall-clock alignment across pre-boundary, exact, and mid-bucket times.
	cases := []struct {
		now  time.Time
		want time.Time
	}{
		{
			now:  time.Date(2026, 12, 19, 11, 59, 50, 0, time.UTC),
			want: time.Date(2026, 12, 19, 12, 0, 3, 0, time.UTC),
		},
		{
			now:  time.Date(2026, 12, 19, 12, 0, 3, 0, time.UTC),
			want: time.Date(2026, 12, 19, 12, 5, 3, 0, time.UTC),
		},
		{
			now:  time.Date(2026, 12, 19, 12, 2, 15, 0, time.UTC),
			want: time.Date(2026, 12, 19, 12, 5, 3, 0, time.UTC),
		},
	}
	for _, tc := range cases {
		if got := nextBoundaryTime(tc.now, 5*time.Minute); !got.Equal(tc.want) {
			t.Fatalf("nextBoundaryTime(%s) = %s, want %s", tc.now, got, tc.want)
		}
	}

	// Verify Two-Lane Commit order: Lane 1 (exchangeInfo, ticker/24hr, premiumIndex, klines)
	// completes before Lane 2 (openInterest, /futures/data/*).
	var (
		mu    sync.Mutex
		calls []string
	)
	now := time.Now().UTC()
	latestClosed := now.Truncate(5 * time.Minute).Add(-5 * time.Minute)
	mux := http.NewServeMux()
	record := func(p string) {
		mu.Lock()
		calls = append(calls, p)
		mu.Unlock()
	}
	mux.HandleFunc("/fapi/v1/exchangeInfo", func(w http.ResponseWriter, r *http.Request) {
		record(r.URL.Path)
		fmt.Fprint(w, `{"symbols":[{"symbol":"BTCUSDT","status":"TRADING","contractType":"PERPETUAL","quoteAsset":"USDT"}]}`)
	})
	mux.HandleFunc("/fapi/v1/ticker/24hr", func(w http.ResponseWriter, r *http.Request) {
		record(r.URL.Path)
		fmt.Fprint(w, `[{"symbol":"BTCUSDT","lastPrice":"100000","priceChangePercent":"2.5","quoteVolume":"500000000","volume":"5000","highPrice":"101000","lowPrice":"99000"}]`)
	})
	mux.HandleFunc("/fapi/v1/premiumIndex", func(w http.ResponseWriter, r *http.Request) {
		record(r.URL.Path)
		fmt.Fprint(w, `[{"symbol":"BTCUSDT","markPrice":"100000","lastFundingRate":"0.0001"}]`)
	})
	mux.HandleFunc("/fapi/v1/fundingInfo", func(w http.ResponseWriter, r *http.Request) {
		record(r.URL.Path)
		fmt.Fprint(w, `[]`)
	})
	mux.HandleFunc("/fapi/v1/klines", func(w http.ResponseWriter, r *http.Request) {
		record(r.URL.Path)
		fmt.Fprintf(w, `[[%d,"100","101","99","100","10",%d,"1000",10,"6","650","0"]]`,
			latestClosed.UnixMilli(), latestClosed.Add(5*time.Minute).UnixMilli()-1)
	})
	mux.HandleFunc("/fapi/v1/openInterest", func(w http.ResponseWriter, r *http.Request) {
		record(r.URL.Path)
		fmt.Fprint(w, `{"symbol":"BTCUSDT","openInterest":"50000"}`)
	})
	mux.HandleFunc("/futures/data/openInterestHist", func(w http.ResponseWriter, r *http.Request) {
		record(r.URL.Path)
		fmt.Fprintf(w, `[{"symbol":"BTCUSDT","sumOpenInterest":"50000","sumOpenInterestValue":"5000000000","timestamp":%d}]`, latestClosed.UnixMilli())
	})
	mux.HandleFunc("/futures/data/", func(w http.ResponseWriter, r *http.Request) {
		record(r.URL.Path)
		fmt.Fprintf(w, `[{"symbol":"BTCUSDT","longShortRatio":"1.25","buySellRatio":"1.10","buyVol":"60","sellVol":"50","timestamp":%d}]`, latestClosed.UnixMilli())
	})
	binSrv := httptest.NewServer(mux)
	t.Cleanup(binSrv.Close)

	st, err := store.New(filepath.Join(t.TempDir(), "twolane.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	mds := st.MarketData()

	cfg := DefaultServiceConfig
	cfg.UniverseMode = FlowUniverseModeDecoupled
	cfg.Universe.MinSize = 1
	svc := NewService(mds, cfg)
	svc.fetcher = testFetcher(binSrv.URL)
	svc.okx = testOKXClient(dynamicOKX(t).URL)

	svc.runCycle(context.Background())

	firstLane2Idx := -1
	lastLane1Idx := -1
	for i, p := range calls {
		if p == "/fapi/v1/openInterest" || strings.HasPrefix(p, "/futures/data/") {
			if firstLane2Idx == -1 {
				firstLane2Idx = i
			}
		} else {
			lastLane1Idx = i
		}
	}
	if firstLane2Idx == -1 || lastLane1Idx == -1 || lastLane1Idx > firstLane2Idx {
		t.Fatalf("expected all Lane 1 calls before Lane 2 calls, got order: %v", calls)
	}
	snaps, err := mds.LatestSnapshots()
	if err != nil || len(snaps) != 1 || snaps[0].OpenInterest == nil || *snaps[0].OpenInterest != 50000 {
		t.Fatalf("expected single OI-updated snapshot batch, got %+v err=%v", snaps, err)
	}
}
