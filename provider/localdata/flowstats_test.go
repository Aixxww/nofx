package localdata

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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
