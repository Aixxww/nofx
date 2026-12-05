package localdata

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// fixtureOKX serves Rubik responses for BTC with hand-computable values.
// Taker rows are [ts, sellVol, buyVol] — sell first, per the OKX contract.
func fixtureOKX(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ms := func(min int) string { return fmt.Sprint(base.Add(time.Duration(min) * time.Minute).UnixMilli()) }

	mux.HandleFunc("/api/v5/rubik/stat/taker-volume-contract", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("instId"); got != "BTC-USDT-SWAP" {
			t.Errorf("taker instId = %s", got)
		}
		fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%s","400.5","600.5"],["%s","500.5","450.5"]]}`, ms(0), ms(5))
	})
	// The three LS legs must carry instId: the live API rejects ccy with
	// code 50014 ("instId can't be empty"), which is exactly the failure
	// the P11 deployment hit (all OKX LS fields landed empty).
	mux.HandleFunc("/api/v5/rubik/stat/contracts/long-short-account-ratio-contract", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("instId"); got != "BTC-USDT-SWAP" {
			t.Errorf("global LS instId = %q, want BTC-USDT-SWAP (ccy is rejected live)", got)
		}
		if got := r.URL.Query().Get("ccy"); got != "" {
			t.Errorf("global LS must not send ccy, got %q", got)
		}
		fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%s","1.40"],["%s","1.20"]]}`, ms(0), ms(5))
	})
	mux.HandleFunc("/api/v5/rubik/stat/contracts/long-short-account-ratio-contract-top-trader", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("instId"); got != "BTC-USDT-SWAP" {
			t.Errorf("top account LS instId = %q, want BTC-USDT-SWAP", got)
		}
		fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%s","0.80"]]}`, ms(0))
	})
	mux.HandleFunc("/api/v5/rubik/stat/contracts/long-short-position-ratio-contract-top-trader", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("instId"); got != "BTC-USDT-SWAP" {
			t.Errorf("top position LS instId = %q, want BTC-USDT-SWAP", got)
		}
		fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%s","1.15"]]}`, ms(0))
	})
	mux.HandleFunc("/api/v5/rubik/stat/contracts/open-interest-history", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("instId"); got != "BTC-USDT-SWAP" {
			t.Errorf("OI history instId = %q, want BTC-USDT-SWAP", got)
		}
		fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%s","48000.5","4800050.25"],["%s","49000.5","4900050.25"]]}`, ms(0), ms(5))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func testOKXClient(baseURL string) *OKXClient {
	c := NewOKXClient()
	c.BaseURL = baseURL
	c.limiter = &rateLimiter{interval: time.Millisecond}
	return c
}

func TestOKXFetchFlowStatsParsesRubik(t *testing.T) {
	srv := fixtureOKX(t)
	c := testOKXClient(srv.URL)
	points, err := c.FetchFlowStats(context.Background(), "BTCUSDT")
	if err != nil {
		t.Fatalf("FetchFlowStats: %v", err)
	}
	if len(points) != 2 {
		t.Fatalf("points = %d, want 2", len(points))
	}
	p0 := points[0]
	// Sell-first column order: buy 600.5 / sell 400.5 -> ratio > 1.
	if p0.TakerRatio == nil || *p0.TakerRatio != 600.5/400.5 {
		t.Fatalf("taker ratio = %v, want buy/sell = %v (sell-first columns)", p0.TakerRatio, 600.5/400.5)
	}
	if p0.TakerBuyVol == nil || *p0.TakerBuyVol != 600.5 || *p0.TakerSellVol != 400.5 {
		t.Fatalf("taker vols wrong: %+v", p0)
	}
	if p0.GlobalLS == nil || *p0.GlobalLS != 1.40 || *p0.TopLSAccount != 0.80 || *p0.TopLSPos != 1.15 {
		t.Fatalf("ratios wrong: %+v", p0)
	}
	if p0.OpenInterest == nil || *p0.OpenInterest != 48000.5 || *p0.OIValue != 4800050.25 {
		t.Fatalf("OI wrong: %+v", p0)
	}
	// Second bucket: top-trader legs did not report -> nil, not zero.
	if points[1].TopLSAccount != nil || points[1].TopLSPos != nil {
		t.Fatalf("bucket1 top fields must be nil: %+v", points[1])
	}
}

func TestOKXFetchFlowStatsErrorEnvelope(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":"51001","msg":"Instrument ID does not exist","data":[]}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := testOKXClient(srv.URL)
	if _, err := c.FetchFlowStats(context.Background(), "BTCUSDT"); err == nil {
		t.Fatal("expected error when every OKX leg returns an error code")
	}
}
