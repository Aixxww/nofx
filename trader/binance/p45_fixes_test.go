package binance

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/adshao/go-binance/v2/futures"
)

func deleteParam(r *http.Request, key string) string {
	if v := r.URL.Query().Get(key); v != "" {
		return v
	}
	body, _ := io.ReadAll(r.Body)
	vals, _ := url.ParseQuery(string(body))
	return vals.Get(key)
}

func newTestFuturesTrader(handler http.HandlerFunc) (*FuturesTrader, *httptest.Server) {
	srv := httptest.NewServer(handler)
	client := futures.NewClient("test_key", "test_secret")
	client.BaseURL = srv.URL
	client.HTTPClient = srv.Client()
	return &FuturesTrader{client: client, cacheDuration: 15_000_000_000}, srv
}

func TestCancelStopLossOrdersReturnsErrorOnListFailure(t *testing.T) {
	var deleteCalls atomic.Int32
	tr, srv := newTestFuturesTrader(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/openOrders":
			json.NewEncoder(w).Encode([]map[string]interface{}{
				{"symbol": "BTCUSDT", "orderId": 101, "type": "STOP_MARKET", "positionSide": "LONG"},
			})
		case "/fapi/v1/openAlgoOrders":
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{"code": -1000, "msg": "internal error"})
		default:
			if r.Method == http.MethodDelete {
				deleteCalls.Add(1)
			}
			json.NewEncoder(w).Encode(map[string]interface{}{})
		}
	})
	defer srv.Close()

	err := tr.CancelStopLossOrders("BTCUSDT")
	if err == nil {
		t.Fatal("expected error when openAlgoOrders fails, got nil")
	}
	if !errors.Is(err, ErrStopListFailed) {
		t.Fatalf("expected error wrapping ErrStopListFailed, got %v", err)
	}
	if deleteCalls.Load() != 0 {
		t.Fatalf("expected 0 DELETE calls when listing failed, got %d", deleteCalls.Load())
	}
}

func TestCancelStopLossOrdersReturnsErrorOnPartialCancelFailure(t *testing.T) {
	tr, srv := newTestFuturesTrader(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/fapi/v1/openOrders":
			json.NewEncoder(w).Encode([]map[string]interface{}{})
		case r.URL.Path == "/fapi/v1/openAlgoOrders":
			json.NewEncoder(w).Encode([]map[string]interface{}{
				{"algoId": 11, "symbol": "BTCUSDT", "orderType": "STOP_MARKET", "positionSide": "LONG"},
				{"algoId": 12, "symbol": "BTCUSDT", "orderType": "STOP_MARKET", "positionSide": "LONG"},
			})
		case r.URL.Path == "/fapi/v1/algoOrder" && r.Method == http.MethodDelete:
			algoID := deleteParam(r, "algoId")
			if algoID == "12" {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{"code": -2011, "msg": "unknown order"})
				return
			}
			json.NewEncoder(w).Encode(map[string]interface{}{"code": "200", "msg": "success"})
		default:
			json.NewEncoder(w).Encode(map[string]interface{}{})
		}
	})
	defer srv.Close()

	err := tr.CancelStopLossOrders("BTCUSDT")
	if err == nil {
		t.Fatal("expected error when one of two stop cancels fails, got nil")
	}
}

func TestCancelStopLossOrdersForSideFiltersPositionSide(t *testing.T) {
	var canceledAlgoIDs []string
	tr, srv := newTestFuturesTrader(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/fapi/v1/openOrders":
			json.NewEncoder(w).Encode([]map[string]interface{}{})
		case r.URL.Path == "/fapi/v1/openAlgoOrders":
			json.NewEncoder(w).Encode([]map[string]interface{}{
				{"algoId": 21, "symbol": "BTCUSDT", "orderType": "STOP_MARKET", "positionSide": "LONG"},
				{"algoId": 22, "symbol": "BTCUSDT", "orderType": "STOP_MARKET", "positionSide": "SHORT"},
			})
		case r.URL.Path == "/fapi/v1/algoOrder" && r.Method == http.MethodDelete:
			canceledAlgoIDs = append(canceledAlgoIDs, deleteParam(r, "algoId"))
			json.NewEncoder(w).Encode(map[string]interface{}{"code": "200", "msg": "success"})
		default:
			json.NewEncoder(w).Encode(map[string]interface{}{})
		}
	})
	defer srv.Close()

	if err := tr.CancelStopLossOrdersForSide("BTCUSDT", "LONG"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(canceledAlgoIDs) != 1 || canceledAlgoIDs[0] != "21" {
		t.Fatalf("expected only LONG algoId 21 canceled, got %v", canceledAlgoIDs)
	}
}

func TestGetSymbolStepSize(t *testing.T) {
	var failExchangeInfo atomic.Bool
	tr, srv := newTestFuturesTrader(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/fapi/v1/exchangeInfo" {
			if failExchangeInfo.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{"code": -1000, "msg": "down"})
				return
			}
			json.NewEncoder(w).Encode(map[string]interface{}{
				"symbols": []map[string]interface{}{
					{
						"symbol": "FIVEUSDT",
						"filters": []map[string]interface{}{
							{"filterType": "LOT_SIZE", "stepSize": "5"},
						},
					},
					{
						"symbol": "HALFUSDT",
						"filters": []map[string]interface{}{
							{"filterType": "LOT_SIZE", "stepSize": "0.5"},
						},
					},
				},
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{})
	})
	defer srv.Close()

	step, err := tr.GetSymbolStepSize("FIVEUSDT")
	if err != nil || step != 5 {
		t.Fatalf("FIVEUSDT step = %v err=%v, want 5", step, err)
	}
	step, err = tr.GetSymbolStepSize("HALFUSDT")
	if err != nil || step != 0.5 {
		t.Fatalf("HALFUSDT step = %v err=%v, want 0.5", step, err)
	}
	if _, err := tr.GetSymbolStepSize("MISSINGUSDT"); err == nil {
		t.Fatal("expected error for unknown symbol")
	}
	failExchangeInfo.Store(true)
	// Warm 1h rulesCache continues serving FIVEUSDT without re-downloading exchangeInfo.
	if step, err = tr.GetSymbolStepSize("FIVEUSDT"); err != nil || step != 5 {
		t.Fatalf("warm cache FIVEUSDT step = %v err=%v, want 5", step, err)
	}
	// Once invalidated (or after TTL expiry), a failing exchangeInfo must fail closed.
	tr.RefreshSymbolRules()
	if _, err := tr.GetSymbolStepSize("FIVEUSDT"); err == nil {
		t.Fatal("expected error when exchangeInfo fails")
	}
}
