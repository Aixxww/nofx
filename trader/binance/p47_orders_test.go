package binance

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"nofx/trader/types"
	"testing"
)

const testExchangeInfoSOL = `{
  "symbols": [{
    "symbol": "SOLUSDT",
    "status": "TRADING",
    "pricePrecision": 2,
    "quantityPrecision": 2,
    "filters": [
      {"filterType": "PRICE_FILTER", "tickSize": "0.01", "minPrice": "0.01", "maxPrice": "100000"},
      {"filterType": "LOT_SIZE", "stepSize": "0.1", "minQty": "0.1", "maxQty": "100000"},
      {"filterType": "MIN_NOTIONAL", "notional": "10"}
    ]
  }]
}`

func TestPlacePostOnlyOrderGTXAndSizedStopLoss(t *testing.T) {
	var orderForm url.Values
	var algoForm url.Values
	leverageCalls := 0

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/exchangeInfo":
			fmt.Fprint(w, testExchangeInfoSOL)
		case "/fapi/v1/leverage":
			leverageCalls++
			fmt.Fprint(w, `{"leverage":5,"maxNotionalValue":"1000000","symbol":"SOLUSDT"}`)
		case "/fapi/v2/positionRisk":
			fmt.Fprint(w, `[]`)
		case "/fapi/v1/order":
			orderForm = r.Form
			fmt.Fprintf(w, `{"orderId":9001,"symbol":"SOLUSDT","price":"150.12","origQty":"1.2","executedQty":"0","avgPrice":"0","status":"NEW","timeInForce":"GTX","type":"LIMIT","side":"BUY","positionSide":"LONG"}`)
		case "/fapi/v1/algoOrder":
			algoForm = r.Form
			fmt.Fprintf(w, `{"algoId":9002,"clientAlgoId":%q,"symbol":"SOLUSDT"}`, r.Form.Get("clientAlgoId"))
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
	}))
	defer s.Close()

	b := NewExecutionTrader("test-key", "test-secret", "")
	b.client.BaseURL = s.URL
	b.client.HTTPClient = s.Client()

	res, err := b.PlacePostOnlyOrder("SOLUSDT", "BUY", "LONG", 150.124, 1.29, 5)
	if err != nil {
		t.Fatalf("PlacePostOnlyOrder failed: %v", err)
	}
	if leverageCalls != 1 {
		t.Fatalf("leverageCalls = %d, want 1", leverageCalls)
	}
	if orderForm.Get("type") != "LIMIT" || orderForm.Get("timeInForce") != "GTX" {
		t.Fatalf("expected LIMIT GTX order, got type=%q tif=%q", orderForm.Get("type"), orderForm.Get("timeInForce"))
	}
	if orderForm.Get("side") != "BUY" || orderForm.Get("positionSide") != "LONG" {
		t.Fatalf("unexpected side/positionSide: %v", orderForm)
	}
	// 1.29 floored to LOT_SIZE step 0.1 -> "1.2"; 150.124 rounded to tick 0.01 -> "150.12"
	if orderForm.Get("quantity") != "1.2" || orderForm.Get("price") != "150.12" {
		t.Fatalf("expected quantized qty=1.2 price=150.12, got qty=%q price=%q", orderForm.Get("quantity"), orderForm.Get("price"))
	}
	if res.OrderID != "9001" || res.Status != "NEW" {
		t.Fatalf("unexpected PostOnlyOrderResult: %+v", res)
	}

	// Now test sized stop-loss for partial fill 0.78 -> quantized 0.7 (NOT closePosition=true)
	algoID, err := b.SetSizedStopLoss("SOLUSDT", "LONG", 0.78, 142.504)
	if err != nil {
		t.Fatalf("SetSizedStopLoss failed: %v", err)
	}
	if algoID != "9002" {
		t.Fatalf("algoID = %q, want 9002", algoID)
	}
	if algoForm.Get("type") != "STOP_MARKET" || algoForm.Get("side") != "SELL" || algoForm.Get("positionSide") != "LONG" {
		t.Fatalf("unexpected algo SL params: %v", algoForm)
	}
	if algoForm.Get("quantity") != "0.7" || algoForm.Get("triggerPrice") != "142.50" {
		t.Fatalf("expected sized SL qty=0.7 triggerPrice=142.50, got qty=%q trigger=%q", algoForm.Get("quantity"), algoForm.Get("triggerPrice"))
	}
	if algoForm.Get("closePosition") != "" {
		t.Fatalf("SetSizedStopLoss must size explicitly to filled quantity without closePosition=true, got %q", algoForm.Get("closePosition"))
	}
}

func TestPlacePostOnlyOrderReject5022AndImmediateExpire(t *testing.T) {
	mode := "5022"
	orderHits := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/exchangeInfo":
			fmt.Fprint(w, testExchangeInfoSOL)
		case "/fapi/v1/leverage":
			fmt.Fprint(w, `{"leverage":5,"maxNotionalValue":"1000000","symbol":"SOLUSDT"}`)
		case "/fapi/v2/positionRisk":
			fmt.Fprint(w, `[]`)
		case "/fapi/v1/order":
			orderHits++
			if mode == "5022" {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"code":-5022,"msg":"Due to the order could not be executed as maker, the Post Only order will be rejected."}`)
				return
			}
			fmt.Fprint(w, `{"orderId":9010,"symbol":"SOLUSDT","price":"150.00","origQty":"1.0","executedQty":"0","avgPrice":"0","status":"EXPIRED_IN_MATCH","timeInForce":"GTX","type":"LIMIT","side":"SELL","positionSide":"SHORT"}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
	}))
	defer s.Close()

	b := NewExecutionTrader("test-key", "test-secret", "")
	b.client.BaseURL = s.URL
	b.client.HTTPClient = s.Client()

	// 1. -5022 API reject -> ErrPostOnlyRejected, single attempt (no retry or market fallback)
	_, err := b.PlacePostOnlyOrder("SOLUSDT", "BUY", "LONG", 150.0, 1.0, 5)
	if !errors.Is(err, types.ErrPostOnlyRejected) {
		t.Fatalf("expected ErrPostOnlyRejected on -5022, got: %v", err)
	}
	if orderHits != 1 {
		t.Fatalf("orderHits = %d, want 1 (must never retry post-only reject)", orderHits)
	}

	// 2. EXPIRED_IN_MATCH with executedQty=0 -> ErrPostOnlyRejected
	mode = "expired"
	_, err = b.PlacePostOnlyOrder("SOLUSDT", "SELL", "SHORT", 150.0, 1.0, 5)
	if !errors.Is(err, types.ErrPostOnlyRejected) {
		t.Fatalf("expected ErrPostOnlyRejected on EXPIRED_IN_MATCH, got: %v", err)
	}
	if orderHits != 2 {
		t.Fatalf("orderHits = %d, want 2", orderHits)
	}
}

func TestClientOrderIDPropagationAndGetOrderByClientID(t *testing.T) {
	var postClientIDs []string
	var getOrigClientID string

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/exchangeInfo":
			fmt.Fprint(w, testExchangeInfoSOL)
		case "/fapi/v1/leverage":
			fmt.Fprint(w, `{"leverage":5,"maxNotionalValue":"1000000","symbol":"SOLUSDT"}`)
		case "/fapi/v1/allOpenOrders":
			fmt.Fprint(w, `{"code":200,"msg":"The operation of cancel all open order is done."}`)
		case "/fapi/v1/algoOpenOrders":
			fmt.Fprint(w, `{"code":200,"msg":"success"}`)
		case "/fapi/v2/positionRisk":
			fmt.Fprint(w, `[]`)
		case "/fapi/v1/ticker/price", "/fapi/v2/ticker/price":
			fmt.Fprint(w, `[{"symbol":"SOLUSDT","price":"150.00","time":1700000000000}]`)
		case "/fapi/v1/order":
			if r.Method == http.MethodGet {
				getOrigClientID = r.URL.Query().Get("origClientOrderId")
				if getOrigClientID == "" {
					getOrigClientID = r.Form.Get("origClientOrderId")
				}
				fmt.Fprintf(w, `{"orderId":9301,"clientOrderId":%q,"symbol":"SOLUSDT","price":"150.00","origQty":"1.5","executedQty":"1.5","avgPrice":"149.95","status":"FILLED","type":"MARKET","side":"BUY","positionSide":"LONG"}`, getOrigClientID)
				return
			}
			cid := r.Form.Get("newClientOrderId")
			postClientIDs = append(postClientIDs, cid)
			fmt.Fprintf(w, `{"orderId":9301,"clientOrderId":%q,"symbol":"SOLUSDT","price":"150.00","origQty":"1.5","executedQty":"1.5","avgPrice":"149.95","status":"FILLED","type":%q,"side":%q,"positionSide":%q}`,
				cid, r.Form.Get("type"), r.Form.Get("side"), r.Form.Get("positionSide"))
		default:
			t.Errorf("unexpected endpoint %s %s", r.Method, r.URL.Path)
		}
	}))
	defer s.Close()

	b := NewExecutionTrader("test-key", "test-secret", "")
	b.client.BaseURL = s.URL
	b.client.HTTPClient = s.Client()

	wantMktCID := "nflc42_1797334800000"
	if _, err := b.OpenLongWithClientID("SOLUSDT", 1.5, 5, wantMktCID); err != nil {
		t.Fatalf("OpenLongWithClientID: %v", err)
	}
	wantMakerCID := "nflc43_1797334801000"
	if _, err := b.PlacePostOnlyOrderWithClientID("SOLUSDT", "BUY", "LONG", 150.00, 1.5, 5, wantMakerCID); err != nil {
		t.Fatalf("PlacePostOnlyOrderWithClientID: %v", err)
	}
	// Fallback when unset uses getBrOrderID() ("nf...")
	if _, err := b.OpenShort("SOLUSDT", 1.5, 5); err != nil {
		t.Fatalf("OpenShort fallback: %v", err)
	}
	if len(postClientIDs) != 3 || postClientIDs[0] != wantMktCID || postClientIDs[1] != wantMakerCID || len(postClientIDs[2]) == 0 || postClientIDs[2] == wantMktCID {
		t.Fatalf("unexpected posted newClientOrderId sequence: %v", postClientIDs)
	}

	got, err := b.GetOrderByClientID("SOLUSDT", wantMktCID)
	if err != nil {
		t.Fatalf("GetOrderByClientID: %v", err)
	}
	if getOrigClientID != wantMktCID || got["orderId"] != int64(9301) || got["status"] != "FILLED" || got["executedQty"] != 1.5 {
		t.Fatalf("unexpected GetOrderByClientID response: origCID=%q got=%+v", getOrigClientID, got)
	}
}
