package localdata

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"nofx/market/binancegate"
	"testing"
	"time"
)

// fixtureBinance serves canned Binance public API payloads. The universe
// deliberately includes a non-TRADING symbol, a USD-margined perpetual and
// a dated contract — all three must be filtered out.
func fixtureBinance(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/fapi/v1/exchangeInfo", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"symbols":[
			{"symbol":"BTCUSDT","status":"TRADING","contractType":"PERPETUAL","quoteAsset":"USDT"},
			{"symbol":"ETHUSDT","status":"TRADING","contractType":"PERPETUAL","quoteAsset":"USDT"},
			{"symbol":"SOLUSDT","status":"TRADING","contractType":"PERPETUAL","quoteAsset":"USDT"},
			{"symbol":"XRPUSDT","status":"BREAK","contractType":"PERPETUAL","quoteAsset":"USDT"},
			{"symbol":"BTCUSD_PERP","status":"TRADING","contractType":"PERPETUAL","quoteAsset":"USD"},
			{"symbol":"ETHUSDT_260327","status":"TRADING","contractType":"CURRENT_MONTH","quoteAsset":"USDT"}
		]}`)
	})
	mux.HandleFunc("/fapi/v1/ticker/24hr", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[
			{"symbol":"BTCUSDT","lastPrice":"100000.5","priceChangePercent":"2.500","quoteVolume":"900000000","volume":"9000","highPrice":"101000","lowPrice":"97000"},
			{"symbol":"ETHUSDT","lastPrice":"3000.25","priceChangePercent":"-1.250","quoteVolume":"400000000","volume":"133000","highPrice":"3100","lowPrice":"2950"},
			{"symbol":"SOLUSDT","lastPrice":"200.0","priceChangePercent":"8.750","quoteVolume":"100000000","volume":"500000","highPrice":"205","lowPrice":"180"},
			{"symbol":"XRPUSDT","lastPrice":"2.0","priceChangePercent":"0.500","quoteVolume":"50000000","volume":"25000000","highPrice":"2.1","lowPrice":"1.9"},
			{"symbol":"DOGEUSDT","lastPrice":"0.3","priceChangePercent":"1.0","quoteVolume":"60000000","volume":"200000000","highPrice":"0.31","lowPrice":"0.29"}
		]`)
	})
	mux.HandleFunc("/fapi/v1/premiumIndex", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[
			{"symbol":"BTCUSDT","markPrice":"99990.0","lastFundingRate":"0.00010000"},
			{"symbol":"ETHUSDT","markPrice":"2999.0","lastFundingRate":"-0.00005000"},
			{"symbol":"SOLUSDT","markPrice":"199.5","lastFundingRate":"0.00020000"}
		]`)
	})
	mux.HandleFunc("/fapi/v1/openInterest", func(w http.ResponseWriter, r *http.Request) {
		symbol := r.URL.Query().Get("symbol")
		oi := map[string]string{"BTCUSDT": "80000.5", "ETHUSDT": "1200000", "SOLUSDT": "9000000"}
		v, ok := oi[symbol]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"code":-1121,"msg":"Invalid symbol."}`)
			return
		}
		fmt.Fprintf(w, `{"symbol":%q,"openInterest":%q}`, symbol, v)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func testFetcher(baseURL string) *Fetcher {
	f := NewFetcher()
	f.BaseURL = baseURL
	f.limiter = &rateLimiter{interval: time.Millisecond}
	f.Gate = binancegate.New()
	return f
}

func TestFetchUniverseFiltersAndParses(t *testing.T) {
	srv := fixtureBinance(t)
	f := testFetcher(srv.URL)
	f.OICandidateLimit = 2 // only BTC + ETH (top quote volume) get OI samples

	snaps, err := f.FetchUniverse(context.Background(), time.Now().UTC())
	if err != nil {
		t.Fatalf("FetchUniverse: %v", err)
	}
	// DOGEUSDT has a ticker but is not in exchangeInfo's tradable set;
	// XRPUSDT is BREAK; BTCUSD_PERP is USD-margined; the dated contract is
	// not a perpetual. Only BTC/ETH/SOL survive.
	if len(snaps) != 3 {
		t.Fatalf("got %d snapshots, want 3: %+v", len(snaps), snaps)
	}
	bySymbol := map[string]SymbolSnapshot{}
	for _, s := range snaps {
		bySymbol[s.Symbol] = s
	}
	btc := bySymbol["BTCUSDT"]
	if btc.LastPrice != 100000.5 || btc.PriceChangePct != 2.5 || btc.QuoteVolume != 900000000 {
		t.Fatalf("BTC ticker parse wrong: %+v", btc)
	}
	if btc.MarkPrice != 99990.0 || btc.FundingRate != 0.0001 {
		t.Fatalf("BTC premium parse wrong: %+v", btc)
	}
	if btc.OpenInterest == nil || *btc.OpenInterest != 80000.5 {
		t.Fatalf("BTC OI missing/wrong: %+v", btc.OpenInterest)
	}
	if btc.OpenInterestVal == nil || *btc.OpenInterestVal != 80000.5*99990.0 {
		t.Fatalf("BTC OI value wrong: %+v", btc.OpenInterestVal)
	}
	eth := bySymbol["ETHUSDT"]
	if eth.OpenInterest == nil || *eth.OpenInterest != 1200000 {
		t.Fatalf("ETH OI missing/wrong: %+v", eth.OpenInterest)
	}
	// SOL is third by volume and outside the OI candidate limit.
	sol := bySymbol["SOLUSDT"]
	if sol.OpenInterest != nil {
		t.Fatalf("SOL must not be OI-sampled with limit=2, got %v", *sol.OpenInterest)
	}
	if sol.PriceChangePct != 8.75 {
		t.Fatalf("SOL change parse wrong: %+v", sol)
	}
}

func TestFetchUniverseHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"code":-1003,"msg":"Service unavailable"}`)
	}))
	defer srv.Close()
	f := testFetcher(srv.URL)
	if _, err := f.FetchUniverse(context.Background(), time.Now()); err == nil {
		t.Fatal("expected error on HTTP 503")
	}
}
