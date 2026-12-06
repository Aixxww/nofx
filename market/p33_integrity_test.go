package market

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// roundTripFunc adapts a function to http.RoundTripper for stub transports.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func stubResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
}

// TestFetchFundingRateByExchange pins the P33 routing contract: each
// exchange's funding rate comes from that exchange's own API shape, and
// HIP-3 (xyz) assets query their named dex universe.
func TestFetchFundingRateByExchange(t *testing.T) {
	var sawOKXInstID, sawHLBody string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Host, "fapi.binance.com"):
			if got := r.URL.Query().Get("symbol"); got != "BTCUSDT" {
				t.Errorf("binance symbol = %q, want BTCUSDT", got)
			}
			return stubResponse(200, `{"symbol":"BTCUSDT","lastFundingRate":"0.00010000","nextFundingTime":1}`), nil
		case strings.Contains(r.URL.Host, "okx.com"):
			sawOKXInstID = r.URL.Query().Get("instId")
			return stubResponse(200, `{"code":"0","msg":"","data":[{"fundingRate":"0.00020000"}]}`), nil
		case strings.Contains(r.URL.Host, "hyperliquid"):
			b, _ := io.ReadAll(r.Body)
			sawHLBody = string(b)
			if strings.Contains(sawHLBody, `"dex":"xyz"`) {
				return stubResponse(200, `[{"universe":[{"name":"xyz:SP500"}]},[{"funding":"0.00040000"}]]`), nil
			}
			return stubResponse(200, `[{"universe":[{"name":"BTC"}]},[{"funding":"0.00030000"}]]`), nil
		}
		return stubResponse(404, `{}`), nil
	})}

	rate, err := fetchFundingRate(client, "BTCUSDT", "binance")
	if err != nil || rate != 0.0001 {
		t.Fatalf("binance: rate=%v err=%v, want 0.0001", rate, err)
	}

	rate, err = fetchFundingRate(client, "BTCUSDT", "okx")
	if err != nil || rate != 0.0002 {
		t.Fatalf("okx: rate=%v err=%v, want 0.0002", rate, err)
	}
	if sawOKXInstID != "BTC-USDT-SWAP" {
		t.Fatalf("okx instId = %q, want BTC-USDT-SWAP", sawOKXInstID)
	}

	rate, err = fetchFundingRate(client, "BTCUSDT", "hyperliquid")
	if err != nil || rate != 0.0003 {
		t.Fatalf("hyperliquid: rate=%v err=%v, want 0.0003", rate, err)
	}

	rate, err = fetchFundingRate(client, "xyz:SP500", "hyperliquid")
	if err != nil || rate != 0.0004 {
		t.Fatalf("hyperliquid HIP-3: rate=%v err=%v, want 0.0004", rate, err)
	}
	if !strings.Contains(sawHLBody, `"dex":"xyz"`) {
		t.Fatalf("HIP-3 request missing dex field: %s", sawHLBody)
	}
}

// TestFetchFundingRateNetworkFailure pins the fail-explicit contract: a
// transport error, an HTTP error, or a malformed/empty rate must return
// an error — never a silent (0, nil) that renders as a measured zero.
func TestFetchFundingRateNetworkFailure(t *testing.T) {
	boom := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}
	if _, err := fetchFundingRate(boom, "BTCUSDT", "binance"); err == nil {
		t.Fatal("network failure must return an error")
	}

	httpErr := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return stubResponse(500, `oops`), nil
	})}
	if _, err := fetchFundingRate(httpErr, "BTCUSDT", "binance"); err == nil {
		t.Fatal("HTTP 500 must return an error")
	}

	emptyRate := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return stubResponse(200, `{"symbol":"BTCUSDT","lastFundingRate":""}`), nil
	})}
	if _, err := fetchFundingRate(emptyRate, "BTCUSDT", "binance"); err == nil {
		t.Fatal("empty funding rate must return an error, not zero")
	}

	if _, err := parseStrictFundingRate("not-a-number"); err == nil {
		t.Fatal("non-numeric funding rate must return an error")
	}
	if _, err := parseStrictFundingRate("NaN"); err == nil {
		t.Fatal("NaN funding rate must return an error")
	}
}

// TestFormatFundingRateAndIntradayInterval pins the rendering contract:
// unknown funding prints as unavailable, and the intraday series / ATR
// labels use the actual interval instead of a hard-coded 3m.
func TestFormatFundingRateAndIntradayInterval(t *testing.T) {
	series := &IntradayData{
		MidPrices: []float64{100, 101},
		ATR14:     1.5,
	}
	unknown := &Data{
		Symbol:           "xyz:SP500",
		CurrentPrice:     101,
		FundingRate:      0,
		FundingRateKnown: false,
		IntradayInterval: "5m",
		IntradaySeries:   series,
	}
	out := Format(unknown)
	if !strings.Contains(out, "Funding Rate: unavailable (not a measured zero)") {
		t.Fatalf("unknown funding must render as unavailable:\n%s", out)
	}
	if !strings.Contains(out, "Intraday series (5m intervals") {
		t.Fatalf("series label must use the actual 5m interval:\n%s", out)
	}
	if !strings.Contains(out, "5m ATR (14") {
		t.Fatalf("ATR label must use the actual 5m interval:\n%s", out)
	}
	if strings.Contains(out, "3m ATR") || strings.Contains(out, "3‑minute") {
		t.Fatalf("stale hard-coded 3m label remains:\n%s", out)
	}

	known := &Data{
		Symbol:           "BTCUSDT",
		CurrentPrice:     100,
		FundingRate:      0.0001,
		FundingRateKnown: true,
		IntradayInterval: "3m",
		IntradaySeries:   series,
	}
	out = Format(known)
	if !strings.Contains(out, "Funding Rate: 1.00e-04") {
		t.Fatalf("known funding must render its value:\n%s", out)
	}
}

// TestDataFreshnessAndCandleTimestamp pins the freshness surface:
// BuildDataFromKlines stamps the last candle's close time, honestly
// reports funding as unknown, and IsFresh honours its window.
func TestDataFreshnessAndCandleTimestamp(t *testing.T) {
	wantClose := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC).UnixMilli()
	primary := []Kline{
		{OpenTime: wantClose - 900000, CloseTime: wantClose - 600000, Open: 99, High: 100, Low: 98, Close: 99.5, Volume: 10},
		{OpenTime: wantClose - 600000, CloseTime: wantClose, Open: 99.5, High: 101, Low: 99, Close: 100.5, Volume: 12},
	}
	data, err := BuildDataFromKlines("BTCUSDT", primary, nil)
	if err != nil {
		t.Fatalf("BuildDataFromKlines: %v", err)
	}
	if data.LastCandleCloseTime != wantClose {
		t.Fatalf("LastCandleCloseTime = %d, want %d", data.LastCandleCloseTime, wantClose)
	}
	if data.FundingRateKnown {
		t.Fatal("candles alone must not mark FundingRateKnown=true")
	}

	closeAt := time.UnixMilli(wantClose)
	if !data.IsFresh(closeAt.Add(2*time.Minute), 5*time.Minute) {
		t.Fatal("expected data within maxAge to be fresh")
	}
	if data.IsFresh(closeAt.Add(10*time.Minute), 5*time.Minute) {
		t.Fatal("expected stale data beyond maxAge to fail IsFresh")
	}
	var nilData *Data
	if nilData.IsFresh(closeAt, 5*time.Minute) {
		t.Fatal("nil data must not be fresh")
	}
}
