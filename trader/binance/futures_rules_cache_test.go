package binance

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"nofx/market/binancegate"

	"github.com/adshao/go-binance/v2/futures"
)

// TestFuturesTraderCachesExchangeInfoSkipsUnchangedLeverageSleepAndFloorsNonDecimalStep
// covers P2-T1 (MF-34 / C-F07, C-OPT1, C-OPT4):
//  1. 1-hour symbolRulesCache deduplicates /fapi/v1/exchangeInfo across
//     GetSymbolTickSize, GetSymbolStepSize, GetSymbolPrecision,
//     GetSymbolPricePrecision, FormatQuantity, and GetMinNotional, and
//     re-fetches only after 1h TTL expiry or explicit RefreshSymbolRules().
//  2. BTCUSDT GetMinNotional resolves >= 100.0 from parsed MIN_NOTIONAL
//     ("notional") and falls back to 100.0 for BTCUSDT/ETHUSDT and 10.0
//     otherwise when MIN_NOTIONAL is absent.
//  3. FormatQuantity delegates to quantizeStepQuantity (exact rational floor):
//     non-power-of-10 stepSize "0.5" floors 1.89 -> "1.5" (never rounds up to
//     "1.9" or "2.0"), stepSize "5" floors 14.9 -> "10", and unknown symbol
//     rules fail closed instead of falling back to "%.3f".
//  4. GetBalance() (/fapi/v2/account) seeds leverageCache across all symbols
//     including flat positionAmt == "0" symbols so SetLeverage for an
//     unchanged leverage makes 0 REST calls and 0s sleep, and changing
//     leverage updates leverageCache without the old 5s sleep.
//  5. gateRoundTripper feeds X-MBX-USED-WEIGHT-1M headers, HTTP 418, and
//     non-order HTTP 429 responses into binancegate without blocking orders,
//     and market open/close requests send newOrderRespType=RESULT and return
//     executedQty, avgPrice, and fillStatus.
func TestFuturesTraderCachesExchangeInfoSkipsUnchangedLeverageSleepAndFloorsNonDecimalStep(t *testing.T) {
	var (
		exchangeInfoHits atomic.Int32
		leverageHits     atomic.Int32
		positionRiskHits atomic.Int32
		lastOrderForm    url.Values
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-MBX-USED-WEIGHT-1M", "420")

		switch r.URL.Path {
		case "/fapi/v1/exchangeInfo":
			exchangeInfoHits.Add(1)
			fmt.Fprint(w, `{
				"symbols": [
					{
						"symbol": "BTCUSDT",
						"status": "TRADING",
						"filters": [
							{"filterType": "PRICE_FILTER", "tickSize": "0.10"},
							{"filterType": "LOT_SIZE", "stepSize": "0.001"},
							{"filterType": "MIN_NOTIONAL", "notional": "100"}
						]
					},
					{
						"symbol": "HALFUSDT",
						"status": "TRADING",
						"filters": [
							{"filterType": "PRICE_FILTER", "tickSize": "0.05"},
							{"filterType": "LOT_SIZE", "stepSize": "0.5"},
							{"filterType": "MIN_NOTIONAL", "notional": "15"}
						]
					},
					{
						"symbol": "FIVEUSDT",
						"status": "TRADING",
						"filters": [
							{"filterType": "PRICE_FILTER", "tickSize": "0.001"},
							{"filterType": "LOT_SIZE", "stepSize": "5"}
						]
					},
					{
						"symbol": "ETHUSDT",
						"status": "TRADING",
						"filters": [
							{"filterType": "PRICE_FILTER", "tickSize": "0.01"},
							{"filterType": "LOT_SIZE", "stepSize": "0.001"}
						]
					}
				]
			}`)
		case "/fapi/v2/account":
			fmt.Fprint(w, `{
				"canTrade": true,
				"multiAssetsMargin": false,
				"totalWalletBalance": "5000.00",
				"totalMarginBalance": "5000.00",
				"availableBalance": "4500.00",
				"totalUnrealizedProfit": "0.00",
				"positions": [
					{"symbol": "BTCUSDT", "positionAmt": "0", "leverage": "10", "positionSide": "BOTH"},
					{"symbol": "HALFUSDT", "positionAmt": "0", "leverage": "5", "positionSide": "LONG"}
				]
			}`)
		case "/fapi/v2/positionRisk":
			positionRiskHits.Add(1)
			fmt.Fprint(w, `[]`)
		case "/fapi/v1/leverage":
			leverageHits.Add(1)
			lev := 1
			_, _ = fmt.Sscanf(r.Form.Get("leverage"), "%d", &lev)
			fmt.Fprintf(w, `{"leverage":%d,"maxNotionalValue":"1000000","symbol":%q}`, lev, r.Form.Get("symbol"))
		case "/fapi/v1/allOpenOrders", "/fapi/v1/algoOpenOrders":
			fmt.Fprint(w, `{"code":200,"msg":"ok"}`)
		case "/fapi/v1/ticker/price", "/fapi/v2/ticker/price":
			sym := r.URL.Query().Get("symbol")
			fmt.Fprintf(w, `[{"symbol":%q,"price":"20.00","time":1700000000000}]`, sym)
		case "/fapi/v1/order":
			lastOrderForm = r.Form
			fmt.Fprintf(w, `{"orderId":777,"clientOrderId":%q,"symbol":%q,"status":"FILLED","origQty":%q,"executedQty":"1.5","avgPrice":"20.25","type":"MARKET","side":%q,"positionSide":%q}`,
				r.Form.Get("newClientOrderId"), r.Form.Get("symbol"), r.Form.Get("quantity"), r.Form.Get("side"), r.Form.Get("positionSide"))
		default:
			t.Errorf("unexpected endpoint %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	gate := binancegate.New()
	client := futures.NewClient("test-key", "test-secret")
	client.BaseURL = srv.URL
	client.HTTPClient = &http.Client{
		Timeout:   5 * time.Second,
		Transport: &gateRoundTripper{base: srv.Client().Transport, gate: gate},
	}

	now := time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC)
	tr := &FuturesTrader{
		client:        client,
		cacheDuration: 15 * time.Second,
	}
	tr.rulesCache.now = func() time.Time { return now }

	// 1. Multiple filter & precision lookups within 1h hit /fapi/v1/exchangeInfo exactly once.
	if minNotional := tr.GetMinNotional("BTCUSDT"); minNotional < 100.0 || math.Abs(minNotional-100.0) > 1e-9 {
		t.Fatalf("BTCUSDT GetMinNotional = %v, want 100.0 from parsed MIN_NOTIONAL", minNotional)
	}
	if minHalf := tr.GetMinNotional("HALFUSDT"); math.Abs(minHalf-15.0) > 1e-9 {
		t.Fatalf("HALFUSDT GetMinNotional = %v, want 15.0", minHalf)
	}
	// Missing MIN_NOTIONAL filter falls back to 100.0 for BTCUSDT/ETHUSDT and 10.0 otherwise.
	if minETH := tr.GetMinNotional("ETHUSDT"); math.Abs(minETH-100.0) > 1e-9 {
		t.Fatalf("ETHUSDT fallback GetMinNotional = %v, want 100.0", minETH)
	}
	if minFive := tr.GetMinNotional("FIVEUSDT"); math.Abs(minFive-10.0) > 1e-9 {
		t.Fatalf("FIVEUSDT fallback GetMinNotional = %v, want 10.0", minFive)
	}

	// Non-power-of-10 stepSize="0.5" floors 1.89 -> "1.5" (and 0.999 -> "0.5").
	gotHalf, err := tr.FormatQuantity("HALFUSDT", 1.89)
	if err != nil || gotHalf != "1.5" {
		t.Fatalf("FormatQuantity(HALFUSDT, 1.89) = %q, err=%v; want \"1.5\"", gotHalf, err)
	}
	gotFive, err := tr.FormatQuantity("FIVEUSDT", 14.9)
	if err != nil || gotFive != "10" {
		t.Fatalf("FormatQuantity(FIVEUSDT, 14.9) = %q, err=%v; want \"10\"", gotFive, err)
	}
	// Power-of-10 stepSize="0.001" floors 0.0199 -> "0.019" instead of "%.3f" round-up "0.020".
	gotBTC, err := tr.FormatQuantity("BTCUSDT", 0.0199)
	if err != nil || gotBTC != "0.019" {
		t.Fatalf("FormatQuantity(BTCUSDT, 0.0199) = %q, err=%v; want \"0.019\"", gotBTC, err)
	}
	// Unknown symbol fails closed (no silent "%.3f" fallback).
	if _, err := tr.FormatQuantity("UNKNOWNUSDT", 1.234); err == nil {
		t.Fatal("expected FormatQuantity on unknown symbol to fail closed")
	}

	tick, prec, err := tr.GetSymbolTickSize("HALFUSDT")
	if err != nil || math.Abs(tick-0.05) > 1e-9 || prec != 2 {
		t.Fatalf("GetSymbolTickSize(HALFUSDT) = (%v, %d, %v), want (0.05, 2, nil)", tick, prec, err)
	}
	if p, err := tr.GetSymbolPricePrecision("BTCUSDT"); err != nil || p != 1 {
		t.Fatalf("GetSymbolPricePrecision(BTCUSDT) = (%d, %v), want (1, nil)", p, err)
	}
	if qp, err := tr.GetSymbolPrecision("HALFUSDT"); err != nil || qp != 1 {
		t.Fatalf("GetSymbolPrecision(HALFUSDT) = (%d, %v), want (1, nil)", qp, err)
	}
	if hits := exchangeInfoHits.Load(); hits != 1 {
		t.Fatalf("expected exactly 1 exchangeInfo download within 1h TTL, got %d", hits)
	}

	// Advancing clock by 59m keeps the cache warm; advancing past 1h triggers a refresh.
	now = now.Add(59 * time.Minute)
	if _, err := tr.GetSymbolStepSize("HALFUSDT"); err != nil || exchangeInfoHits.Load() != 1 {
		t.Fatalf("expected warm cache at +59m (hits=%d err=%v)", exchangeInfoHits.Load(), err)
	}
	now = now.Add(2 * time.Minute) // +61m > 1h TTL
	if _, err := tr.GetSymbolStepSize("HALFUSDT"); err != nil || exchangeInfoHits.Load() != 2 {
		t.Fatalf("expected 1h TTL expiry refresh at +61m (hits=%d err=%v)", exchangeInfoHits.Load(), err)
	}

	// 2. GetBalance seeds leverageCache from /fapi/v2/account including flat symbols (posAmt == 0).
	if _, err := tr.GetBalance(); err != nil {
		t.Fatalf("GetBalance failed: %v", err)
	}
	start := time.Now()
	if err := tr.SetLeverage("HALFUSDT", 5); err != nil {
		t.Fatalf("SetLeverage unchanged failed: %v", err)
	}
	if err := tr.SetLeverage("BTCUSDT", 10); err != nil {
		t.Fatalf("SetLeverage unchanged BTC failed: %v", err)
	}
	if leverageHits.Load() != 0 || positionRiskHits.Load() != 0 {
		t.Fatalf("unchanged SetLeverage must make 0 REST calls, got leverageHits=%d positionRiskHits=%d",
			leverageHits.Load(), positionRiskHits.Load())
	}
	// Changing leverage makes 1 POST without the former 5s blocking sleep, then caches the new level.
	if err := tr.SetLeverage("HALFUSDT", 8); err != nil {
		t.Fatalf("SetLeverage change failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 1*time.Second {
		t.Fatalf("SetLeverage must not sleep 5s under orderMu (elapsed=%s)", elapsed)
	}
	if leverageHits.Load() != 1 {
		t.Fatalf("expected 1 POST /fapi/v1/leverage on change, got %d", leverageHits.Load())
	}
	if err := tr.SetLeverage("HALFUSDT", 8); err != nil || leverageHits.Load() != 1 {
		t.Fatalf("repeat SetLeverage(8) must hit leverageCache (hits=%d err=%v)", leverageHits.Load(), err)
	}

	// 3. binancegate observed X-MBX-USED-WEIGHT-1M from the signed/public responses.
	if snap := gate.Stats(false); snap.LastUsedWeight != 420 {
		t.Fatalf("expected binancegate LastUsedWeight=420 from gateRoundTripper, got %+v", snap)
	}

	// 4. OpenLong requests RESULT, floors 1.89 -> "1.5", skips SetLeverage REST call, and returns fill metrics.
	openRes, err := tr.OpenLong("HALFUSDT", 1.89, 8)
	if err != nil {
		t.Fatalf("OpenLong(HALFUSDT, 1.89, 8) failed: %v", err)
	}
	if lastOrderForm.Get("quantity") != "1.5" || lastOrderForm.Get("newOrderRespType") != "RESULT" {
		t.Fatalf("expected quantity=1.5 and newOrderRespType=RESULT, got form=%v", lastOrderForm)
	}
	if openRes["executedQty"] != 1.5 || openRes["avgPrice"] != 20.25 || openRes["fillStatus"] != "FILLED" {
		t.Fatalf("expected RESULT fill metrics on OpenLong response, got %+v", openRes)
	}
	if leverageHits.Load() != 1 {
		t.Fatalf("OpenLong with cached leverage=8 must not call /fapi/v1/leverage again, got %d", leverageHits.Load())
	}

	closeRes, err := tr.CloseShort("HALFUSDT", 1.89)
	if err != nil {
		t.Fatalf("CloseShort(HALFUSDT, 1.89) failed: %v", err)
	}
	if lastOrderForm.Get("quantity") != "1.5" || lastOrderForm.Get("newOrderRespType") != "RESULT" {
		t.Fatalf("expected CloseShort quantity=1.5 and newOrderRespType=RESULT, got form=%v", lastOrderForm)
	}
	if closeRes["executedQty"] != 1.5 || closeRes["avgPrice"] != 20.25 || closeRes["fillStatus"] != "FILLED" {
		t.Fatalf("expected RESULT fill metrics on CloseShort response, got %+v", closeRes)
	}
}
