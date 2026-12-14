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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestPlanningMarketClientEnforcesAndRecordsBinance418Gate(t *testing.T) {
	binancegate.Shared().Reset()
	t.Cleanup(func() {
		binancegate.Shared().Reset()
	})

	var binanceCalls atomic.Int32
	var okxCalls atomic.Int32

	c := New()
	gt, ok := c.HTTP.Transport.(*binanceGateTransport)
	if !ok {
		t.Fatalf("expected New().HTTP.Transport to be *binanceGateTransport, got %T", c.HTTP.Transport)
	}
	gt.base = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if isBinanceHost(r.URL.Hostname()) {
			binanceCalls.Add(1)
			h := make(http.Header)
			h.Set("X-MBX-USED-WEIGHT-1M", "2400")
			return &http.Response{
				StatusCode: http.StatusTeapot,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(`{"code":-1003,"msg":"Way too much request weight used; IP banned"}`)),
			}, nil
		}
		okxCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"code":"0","data":[]}`)),
		}, nil
	})

	// 1st Binance call receives HTTP 418 and trips binancegate.Shared().
	_, err := c.Candles(context.Background(), CandleQuery{
		Venue:    "binance",
		Symbol:   "BTCUSDT",
		Interval: "1h",
		Limit:    5,
	})
	if err == nil {
		t.Fatalf("expected 1st Binance Candles call to return HTTP 418 error")
	}
	if binanceCalls.Load() != 1 {
		t.Fatalf("binanceCalls after 1st request = %d, want 1", binanceCalls.Load())
	}
	if !binancegate.Is418(binancegate.Shared().CheckMarket(time.Now().UTC())) {
		t.Fatalf("expected binancegate.Shared() to record active 418 cooldown")
	}

	// 2nd Binance call (fapi.binance.com) and spot call (data-api.binance.vision)
	// must be blocked BEFORE network I/O.
	_, err = c.Candles(context.Background(), CandleQuery{
		Venue:    "binance",
		Symbol:   "BTCUSDT",
		Interval: "1h",
		Limit:    5,
	})
	if !binancegate.Is418(err) {
		t.Fatalf("expected 2nd Binance Candles call to fail with 418 CooldownError, got %v", err)
	}
	_, err = c.SnapshotKind(context.Background(), "binance", "BTCUSDT", "spot")
	if !binancegate.Is418(err) {
		t.Fatalf("expected Binance spot SnapshotKind to fail with 418 CooldownError, got %v", err)
	}
	if binanceCalls.Load() != 1 {
		t.Fatalf("binanceCalls = %d, want 1 (blocked before network during active 418 ban)", binanceCalls.Load())
	}

	// Non-Binance venue (OKX) must not be blocked by Binance's 418 cooldown.
	_, _ = c.Candles(context.Background(), CandleQuery{
		Venue:    "okx",
		Symbol:   "BTC-USDT-SWAP",
		Interval: "1h",
		Limit:    5,
	})
	if okxCalls.Load() != 1 {
		t.Fatalf("okxCalls = %d, want 1", okxCalls.Load())
	}
}
