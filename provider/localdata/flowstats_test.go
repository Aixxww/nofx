package localdata

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"nofx/store"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// fixtureFlowBinance serves the /futures/data five-pack plus 5m klines
// for BTCUSDT with hand-computable values. Bucket base: 2026-01-01T00:00Z.
func fixtureFlowBinance(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ms := func(min int) int64 { return base.Add(time.Duration(min) * time.Minute).UnixMilli() }

	mux.HandleFunc("/futures/data/openInterestHist", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[
			{"symbol":"BTCUSDT","sumOpenInterest":"50000.5","sumOpenInterestValue":"5000050.25","timestamp":%d},
			{"symbol":"BTCUSDT","sumOpenInterest":"51000.5","sumOpenInterestValue":"5151050.25","timestamp":%d}
		]`, ms(0), ms(5))
	})
	mux.HandleFunc("/futures/data/globalLongShortAccountRatio", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[
			{"symbol":"BTCUSDT","longShortRatio":"1.25","longAccount":"0.5556","shortAccount":"0.4444","timestamp":%d},
			{"symbol":"BTCUSDT","longShortRatio":"1.30","longAccount":"0.5652","shortAccount":"0.4348","timestamp":%d}
		]`, ms(0), ms(5))
	})
	mux.HandleFunc("/futures/data/topLongShortAccountRatio", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"symbol":"BTCUSDT","longShortRatio":"0.95","longAccount":"0.4872","shortAccount":"0.5128","timestamp":%d}]`, ms(0))
	})
	mux.HandleFunc("/futures/data/topLongShortPositionRatio", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"symbol":"BTCUSDT","longShortRatio":"1.05","longAccount":"0.5122","shortAccount":"0.4878","timestamp":%d}]`, ms(0))
	})
	mux.HandleFunc("/futures/data/takerlongshortRatio", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[
			{"symbol":"BTCUSDT","buySellRatio":"1.10","buyVol":"550.5","sellVol":"500.5","timestamp":%d},
			{"symbol":"BTCUSDT","buySellRatio":"0.90","buyVol":"450.5","sellVol":"500.5","timestamp":%d}
		]`, ms(0), ms(5))
	})
	mux.HandleFunc("/fapi/v1/klines", func(w http.ResponseWriter, r *http.Request) {
		// [openTime, open, high, low, close, volume, closeTime, quoteVol,
		//  trades, takerBuyBase, takerBuyQuote, ignore]
		// Candle 1: quote 1000, takerBuyQuote 700 -> net +400
		// Candle 2: quote 2000, takerBuyQuote 800 -> net -400
		// Candle 3: still open at fixture "now" -> must be dropped.
		fmt.Fprintf(w, `[
			[%d,"100","101","99","100.5","10",%d,"1000",42,"7","700","0"],
			[%d,"100.5","102","100","101","20",%d,"2000",43,"8","800","0"],
			[%d,"101","102","100","101","5",%d,"500",44,"3","300","0"]
		]`, ms(0), ms(5)-1, ms(5), ms(10)-1, ms(10), ms(15)-1)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestFetchFlowStatsMergesFivePack(t *testing.T) {
	srv := fixtureFlowBinance(t)
	f := testFetcher(srv.URL)
	points, err := f.FetchFlowStats(context.Background(), "BTCUSDT", 12)
	if err != nil {
		t.Fatalf("FetchFlowStats: %v", err)
	}
	if len(points) != 2 {
		t.Fatalf("points = %d, want 2 merged buckets", len(points))
	}
	p0, p1 := points[0], points[1]
	if p0.OpenInterest == nil || *p0.OpenInterest != 50000.5 {
		t.Fatalf("bucket0 OI = %v", p0.OpenInterest)
	}
	if p0.GlobalLS == nil || *p0.GlobalLS != 1.25 || p0.TopLSAccount == nil || *p0.TopLSAccount != 0.95 || p0.TopLSPos == nil || *p0.TopLSPos != 1.05 {
		t.Fatalf("bucket0 ratios wrong: %+v", p0)
	}
	if p0.TakerRatio == nil || *p0.TakerRatio != 1.10 || *p0.TakerBuyVol != 550.5 || *p0.TakerSellVol != 500.5 {
		t.Fatalf("bucket0 taker wrong: %+v", p0)
	}
	// Second bucket only has OI + global ratio + taker: top-trader fields
	// stay nil (not reported), never zero-filled.
	if p1.TopLSAccount != nil || p1.TopLSPos != nil {
		t.Fatalf("bucket1 top-trader fields must be nil: %+v", p1)
	}
	if p1.GlobalLS == nil || *p1.GlobalLS != 1.30 {
		t.Fatalf("bucket1 global ratio wrong: %+v", p1)
	}
}

func TestFetchFlowStatsAllEndpointsFail(t *testing.T) {
	f := testFetcher("http://127.0.0.1:1")
	if _, err := f.FetchFlowStats(context.Background(), "BTCUSDT", 12); err == nil {
		t.Fatal("expected error when every endpoint fails")
	}
}

func TestFetchKlineFlowDropsOpenCandleAndComputesNet(t *testing.T) {
	srv := fixtureFlowBinance(t)
	f := testFetcher(srv.URL)
	now := time.Date(2026, 1, 1, 0, 12, 0, 0, time.UTC) // third candle (00:10) still open
	points, err := f.FetchKlineFlow(context.Background(), "BTCUSDT", 13, now)
	if err != nil {
		t.Fatalf("FetchKlineFlow: %v", err)
	}
	if len(points) != 2 {
		t.Fatalf("points = %d, want 2 closed candles", len(points))
	}
	if points[0].NetFlow != 400 || points[1].NetFlow != -400 {
		t.Fatalf("net flows = %v, %v; want +400, -400", points[0].NetFlow, points[1].NetFlow)
	}
	cvd := AssignCVD(points, 1000)
	if cvd[0] != 1400 || cvd[1] != 1000 {
		t.Fatalf("cvd = %v, want [1400 1000] from anchor 1000", cvd)
	}
	// Re-running from the same anchor is deterministic (idempotent).
	cvd2 := AssignCVD(points, 1000)
	if cvd2[0] != cvd[0] || cvd2[1] != cvd[1] {
		t.Fatalf("AssignCVD not deterministic: %v vs %v", cvd, cvd2)
	}
}

func TestFetchKlineFlow_Cross5mBoundaryDoesNotDropClosedCandle(t *testing.T) {
	// Verify 14d default retention and upfront Cycle-1 SetOICandidateLimit seeding when AlignSnapshotOI=true.
	if DefaultServiceConfig.Retention != 14*24*time.Hour {
		t.Fatalf("DefaultServiceConfig.Retention = %s, want 336h (14d)", DefaultServiceConfig.Retention)
	}
	alignCfg := DefaultServiceConfig
	alignCfg.AlignSnapshotOI = true
	alignCfg.Universe.MaxSize = 180
	seededSvc := NewService(nil, alignCfg)
	if gotLimit := seededSvc.fetcher.getOICandidateLimit(); gotLimit != 180 {
		t.Fatalf("NewService(AlignSnapshotOI=true, MaxSize=180) OICandidateLimit = %d, want 180", gotLimit)
	}

	// Simulate a refreshFlowDecoupled cycle starting at 11:59:50 UTC (before the
	// top-of-hour 12:00:00 boundary) whose /fapi/v1/klines HTTP fetch executes at
	// 12:00:05 UTC (after [11:55, 12:00) has closed and [12:00, 12:05) has opened).
	evalHour := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cycleStart := evalHour.Add(-10 * time.Second) // 11:59:50 UTC
	fetchWall := evalHour.Add(5 * time.Second)    // 12:00:05 UTC

	open1150 := evalHour.Add(-10 * time.Minute) // [11:50, 11:55) closed -> net +200
	open1155 := evalHour.Add(-5 * time.Minute)  // [11:55, 12:00) newly closed at 12:00:00 -> net +600
	open1200 := evalHour                        // [12:00, 12:05) still open at 12:00:05 -> must be dropped!

	var clockUnixNano atomic.Int64
	clockUnixNano.Store(cycleStart.UnixNano())

	mux := http.NewServeMux()
	mux.HandleFunc("/futures/data/", func(w http.ResponseWriter, r *http.Request) {
		// Cycle started at 11:59:50; while official /futures/data/* legs run, wall
		// clock crosses 12:00:00 -> 12:00:05 before FetchKlineFlow is invoked.
		clockUnixNano.Store(fetchWall.UnixNano())
		fmt.Fprintf(w, `[{"symbol":%q,"sumOpenInterest":"1000","sumOpenInterestValue":"100000","longShortRatio":"1.20","buySellRatio":"1.05","buyVol":"55","sellVol":"50","timestamp":%d}]`,
			r.URL.Query().Get("symbol"), open1150.UnixMilli())
	})
	mux.HandleFunc("/fapi/v1/klines", func(w http.ResponseWriter, r *http.Request) {
		clockUnixNano.Store(fetchWall.UnixNano())
		fmt.Fprintf(w, `[
			[%d,"100","101","99","100.2","10",%d,"1000",20,"6","600","0"],
			[%d,"100.2","102","100","101.5","15",%d,"2000",30,"13","1300","0"],
			[%d,"101.5","103","101","102.0","5",%d,"500",10,"4","400","0"]
		]`,
			open1150.UnixMilli(), open1155.UnixMilli()-1,
			open1155.UnixMilli(), open1200.UnixMilli()-1,
			open1200.UnixMilli(), open1200.Add(5*time.Minute).UnixMilli()-1,
		)
	})
	binSrv := httptest.NewServer(mux)
	t.Cleanup(binSrv.Close)

	okxMux := http.NewServeMux()
	okxMux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"code":"0","data":[]}`))
	})
	okxSrv := httptest.NewServer(okxMux)
	t.Cleanup(okxSrv.Close)

	st, err := store.New(filepath.Join(t.TempDir(), "cross-5m-kline.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	mds := st.MarketData()

	if err := mds.SaveSnapshots([]store.MarketSnapshot{
		{CapturedAt: cycleStart, Symbol: "SOLUSDT", LastPrice: 100.0, QuoteVolume: 40_000_000},
	}); err != nil {
		t.Fatalf("SaveSnapshots: %v", err)
	}

	cfg := DefaultServiceConfig
	cfg.UniverseMode = FlowUniverseModeDecoupled
	cfg.Universe.MinSize = 1
	svc := NewService(mds, cfg)
	svc.fetcher = testFetcher(binSrv.URL)
	svc.okx = testOKXClient(okxSrv.URL)
	svc.nowFunc = func() time.Time {
		return time.Unix(0, clockUnixNano.Load()).UTC()
	}

	if err := svc.RefreshFlowOnce(context.Background()); err != nil {
		t.Fatalf("RefreshFlowOnce across 5m boundary: %v", err)
	}

	rows, err := mds.FlowStatsSince("binance", "SOLUSDT", open1150.Add(-5*time.Minute))
	if err != nil {
		t.Fatalf("FlowStatsSince: %v", err)
	}

	byTs := make(map[int64]store.FlowStatsSnapshot, len(rows))
	for _, r := range rows {
		byTs[r.Ts] = r
	}

	// [11:55, 12:00) MUST NOT be discarded even though cycleStart was 11:59:50!
	r1155, has1155 := byTs[open1155.Unix()]
	if !has1155 || r1155.NetFlowQuote == nil || *r1155.NetFlowQuote != 600 {
		t.Fatalf("expected closed [11:55, 12:00) candle persisted with net_flow=+600, got present=%v row=%+v", has1155, r1155)
	}
	if r1155.CVDQuote == nil || *r1155.CVDQuote != 800 {
		t.Fatalf("expected contiguous CVD=+800 (+200 + +600) on [11:55, 12:00), got %v", r1155.CVDQuote)
	}

	// [12:00, 12:05) is still open at 12:00:05 and MUST be dropped!
	if r1200, has1200 := byTs[open1200.Unix()]; has1200 && r1200.NetFlowQuote != nil {
		t.Fatalf("expected still-open [12:00, 12:05) candle to be dropped, got %+v", r1200)
	}

	// Direct boundary check on FetchKlineFlow: pre-boundary 11:59:50 drops 11:55,
	// exact boundary 12:00:00 keeps 11:55 and drops 12:00.
	prePts, err := svc.fetcher.FetchKlineFlow(context.Background(), "SOLUSDT", 13, cycleStart)
	if err != nil || len(prePts) != 1 || !prePts[0].Ts.Equal(open1150) {
		t.Fatalf("at 11:59:50 expected only [11:50, 11:55) closed, got pts=%+v err=%v", prePts, err)
	}
	exactPts, err := svc.fetcher.FetchKlineFlow(context.Background(), "SOLUSDT", 13, evalHour)
	if err != nil || len(exactPts) != 2 || !exactPts[1].Ts.Equal(open1155) {
		t.Fatalf("at exact 12:00:00 expected [11:50, 11:55) and [11:55, 12:00) closed, got pts=%+v err=%v", exactPts, err)
	}
}
