package localdata

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"nofx/store"
)

// dynamicFlowBinance serves the five-pack + klines with bucket
// timestamps relative to the current wall clock (the static fixtures
// pin 2026-01-01 for hand-computed parser assertions; the provider's
// lookback window is wall-clock based, so the end-to-end smoke needs
// live-shaped timestamps).
func dynamicFlowBinance(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	base := time.Now().UTC().Truncate(5 * time.Minute).Add(-15 * time.Minute)
	ms := func(min int) int64 { return base.Add(time.Duration(min) * time.Minute).UnixMilli() }
	mux.HandleFunc("/futures/data/openInterestHist", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"symbol":"BTCUSDT","sumOpenInterest":"50000.5","sumOpenInterestValue":"5000050.25","timestamp":%d}]`, ms(10))
	})
	mux.HandleFunc("/futures/data/globalLongShortAccountRatio", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"symbol":"BTCUSDT","longShortRatio":"1.25","longAccount":"0.5556","shortAccount":"0.4444","timestamp":%d}]`, ms(10))
	})
	mux.HandleFunc("/futures/data/topLongShortAccountRatio", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"symbol":"BTCUSDT","longShortRatio":"0.95","longAccount":"0.4872","shortAccount":"0.5128","timestamp":%d}]`, ms(10))
	})
	mux.HandleFunc("/futures/data/topLongShortPositionRatio", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"symbol":"BTCUSDT","longShortRatio":"1.05","longAccount":"0.5122","shortAccount":"0.4878","timestamp":%d}]`, ms(10))
	})
	mux.HandleFunc("/futures/data/takerlongshortRatio", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"symbol":"BTCUSDT","buySellRatio":"1.10","buyVol":"550.5","sellVol":"500.5","timestamp":%d}]`, ms(10))
	})
	mux.HandleFunc("/fapi/v1/klines", func(w http.ResponseWriter, r *http.Request) {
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

func dynamicOKX(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	base := time.Now().UTC().Truncate(5 * time.Minute).Add(-15 * time.Minute)
	ms := func(min int) string { return fmt.Sprint(base.Add(time.Duration(min) * time.Minute).UnixMilli()) }
	mux.HandleFunc("/api/v5/rubik/stat/taker-volume-contract", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%s","400.5","600.5"]]}`, ms(10))
	})
	mux.HandleFunc("/api/v5/rubik/stat/contracts/long-short-account-ratio-contract", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%s","1.40"]]}`, ms(10))
	})
	mux.HandleFunc("/api/v5/rubik/stat/contracts/long-short-account-ratio-contract-top-trader", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%s","0.80"]]}`, ms(10))
	})
	mux.HandleFunc("/api/v5/rubik/stat/contracts/long-short-position-ratio-contract-top-trader", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%s","1.15"]]}`, ms(10))
	})
	mux.HandleFunc("/api/v5/rubik/stat/contracts/open-interest-history", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%s","48000.5","4800050.25"]]}`, ms(10))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestFlowStackEndToEndRealStore is the P11 live smoke at package level:
// the real service runs flow cycles against fixture Binance/OKX HTTP
// servers (sandbox egress to the real exchanges is restricted — 451 —
// so the REST legs are exercised against fixtures, not live endpoints),
// persists through the REAL store into a real SQLite file, and the
// provider serves the assembled flow section, including via GetCoinData.
func TestFlowStackEndToEndRealStore(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "p11-smoke.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	mds := st.MarketData()

	now := time.Now().UTC()
	// Seed the pool the flow leg covers, and one snapshot batch so
	// GetCoinData has a price row to attach the flow section to.
	if err := mds.SavePool([]store.AI500PoolEntry{
		{ComputedAt: now, Symbol: "BTCUSDT", Rank: 1, Score: 90, LastPrice: 100000},
	}); err != nil {
		t.Fatalf("seed pool: %v", err)
	}
	oi := 50000.0
	if err := mds.SaveSnapshots([]store.MarketSnapshot{
		{CapturedAt: now, Symbol: "BTCUSDT", LastPrice: 100000, PriceChangePct: 2.5, QuoteVolume: 9e8, OpenInterest: &oi},
	}); err != nil {
		t.Fatalf("seed snapshots: %v", err)
	}

	svc := NewService(mds, DefaultServiceConfig)
	svc.fetcher = testFetcher(dynamicFlowBinance(t).URL)
	svc.okx = testOKXClient(dynamicOKX(t).URL)
	if err := svc.RefreshFlowOnce(context.Background()); err != nil {
		t.Fatalf("RefreshFlowOnce over real store: %v", err)
	}

	p := NewProvider(mds)
	flow, err := p.GetCoinFlow("BTCUSDT")
	if err != nil {
		t.Fatalf("GetCoinFlow: %v", err)
	}
	if len(flow.Official) != 2 {
		t.Fatalf("official sections = %d, want binance + okx", len(flow.Official))
	}
	if flow.OrderFlow == nil || flow.OrderFlow.CVDQuote == nil {
		t.Fatalf("order flow missing after real cycle: %+v", flow.OrderFlow)
	}

	// The same section rides along on the P6 coin-data response.
	qd, err := p.GetCoinData("BTCUSDT", "oi,price")
	if err != nil {
		t.Fatalf("GetCoinData: %v", err)
	}
	if qd.Flow == nil || len(qd.Flow.Official) != 2 {
		t.Fatalf("QuantData.flow not populated: %+v", qd.Flow)
	}

	// A second cycle is idempotent against the real unique index:
	// still exactly 3 binance rows (3 kline buckets, one also carrying
	// the five-pack point).
	if err := svc.RefreshFlowOnce(context.Background()); err != nil {
		t.Fatalf("second RefreshFlowOnce: %v", err)
	}
	rows, err := mds.FlowStatsSince("binance", "BTCUSDT", time.Unix(0, 0))
	if err != nil {
		t.Fatalf("FlowStatsSince: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("persisted binance flow rows = %d, want 3 after two cycles", len(rows))
	}
}
