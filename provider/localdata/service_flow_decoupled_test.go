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
