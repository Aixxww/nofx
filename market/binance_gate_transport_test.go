package market

import (
	"context"
	"io"
	"net/http"
	"nofx/market/binancegate"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBinancePacingTransportTripsAndEnforces418Gate(t *testing.T) {
	gate := binancegate.New()
	var binanceCalls atomic.Int32
	var otherCalls atomic.Int32

	tr := &binancePacingTransport{
		limiter: &binanceRateLimiter{interval: time.Millisecond},
		gate:    gate,
		base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.EqualFold(r.URL.Hostname(), "fapi.binance.com") {
				n := binanceCalls.Add(1)
				if n == 1 {
					h := make(http.Header)
					h.Set("X-MBX-USED-WEIGHT-1M", "2350")
					return &http.Response{
						StatusCode: http.StatusTeapot,
						Body:       io.NopCloser(strings.NewReader(`{"code":-1003,"msg":"IP banned"}`)),
						Header:     h,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{}`)),
					Header:     make(http.Header),
				}, nil
			}
			otherCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	// 1st Binance request returns HTTP 418 -> trips gate while still returning readable response body to caller.
	req1, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://fapi.binance.com/fapi/v1/klines?symbol=BTCUSDT", nil)
	resp1, err := tr.RoundTrip(req1)
	if err != nil {
		t.Fatalf("1st RoundTrip err = %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if !strings.Contains(string(body1), "IP banned") {
		t.Fatalf("peeked 418 body lost: %q", string(body1))
	}

	// 2nd Binance request must be blocked BEFORE network I/O (binanceCalls stays 1),
	// AND gate.CheckLocaldata must also block (shared process-wide gate).
	req2, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://fapi.binance.com/fapi/v1/ticker/price?symbol=BTCUSDT", nil)
	if _, err := tr.RoundTrip(req2); !binancegate.Is418(err) {
		t.Fatalf("2nd Binance RoundTrip err = %v, want 418 CooldownError", err)
	}
	if binanceCalls.Load() != 1 {
		t.Fatalf("binanceCalls = %d, want 1 (blocked before network)", binanceCalls.Load())
	}
	if err := gate.CheckLocaldata(time.Now().UTC()); !binancegate.Is418(err) {
		t.Fatalf("shared gate CheckLocaldata = %v, want 418 block", err)
	}

	// Non-Binance host requests must NOT be blocked by the Binance 418 gate.
	reqOther, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://www.okx.com/api/v5/public/time", nil)
	respOther, err := tr.RoundTrip(reqOther)
	if err != nil {
		t.Fatalf("non-Binance RoundTrip blocked by Binance 418 gate: %v", err)
	}
	respOther.Body.Close()
	if otherCalls.Load() != 1 {
		t.Fatalf("otherCalls = %d, want 1", otherCalls.Load())
	}
}
