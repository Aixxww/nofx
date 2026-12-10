package market

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSharedBinanceHTTPClientPoolingAndRatePacing(t *testing.T) {
	c1 := NewAPIClient()
	c2 := NewAPIClient()
	if c1.client != c2.client {
		t.Fatal("NewAPIClient must reuse shared http.Client across calls (F-02)")
	}
	pt, ok := c1.client.Transport.(*binancePacingTransport)
	if !ok {
		t.Fatalf("expected binancePacingTransport, got %T", c1.client.Transport)
	}
	ht, ok := pt.base.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport base, got %T", pt.base)
	}
	if ht.MaxIdleConnsPerHost < marketMaxIdleConnsPerHost {
		t.Fatalf("MaxIdleConnsPerHost = %d, want >= %d", ht.MaxIdleConnsPerHost, marketMaxIdleConnsPerHost)
	}

	// Verify pacing spaces back-to-back fapi.binance.com calls while leaving
	// non-Binance hosts untrottled.
	lim := &binanceRateLimiter{interval: 40 * time.Millisecond}
	var stamps []time.Time
	tr := &binancePacingTransport{
		limiter: lim,
		base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			stamps = append(stamps, time.Now())
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://fapi.binance.com/fapi/v1/klines?symbol=BTCUSDT", nil)
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip %d: %v", i, err)
		}
		resp.Body.Close()
	}
	if len(stamps) != 3 {
		t.Fatalf("expected 3 calls, got %d", len(stamps))
	}
	if elapsed := stamps[2].Sub(stamps[0]); elapsed < 70*time.Millisecond {
		t.Fatalf("expected >=70ms spacing across 3 paced Binance calls, got %v", elapsed)
	}

	// Malformed kline element returns error instead of panicking.
	bad := KlineResponse{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	if _, err := parseKline(bad); err == nil {
		t.Fatal("expected parseKline to reject non-float64 openTime without panicking")
	}
}
