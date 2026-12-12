package market

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"nofx/hook"
	"nofx/market/binancegate"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	baseURL = "https://fapi.binance.com"

	// marketBinanceMinInterval paces public fapi.binance.com calls from the
	// market fetch path to 4 req/s (250ms minimum spacing). Alongside
	// localdata.Service's 5 req/s background refresh loop, aggregate egress
	// stays strictly under the codebase's documented 10 req/s HTTP-418 IP-ban
	// ceiling (P46 F-02).
	marketBinanceMinInterval = 250 * time.Millisecond

	// marketMaxIdleConnsPerHost sizes connection pooling across concurrent
	// market-data workers (http.DefaultTransport defaults to only 2).
	marketMaxIdleConnsPerHost = 16
)

// binanceRateLimiter enforces minimum spacing between requests hitting
// fapi.binance.com across all concurrent market-data workers (P46 F-02).
type binanceRateLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	last     time.Time
}

func (r *binanceRateLimiter) wait(ctx context.Context) error {
	if r == nil || r.interval <= 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.last.IsZero() {
		if d := r.interval - time.Since(r.last); d > 0 {
			timer := time.NewTimer(d)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	r.last = time.Now()
	return nil
}

type binancePacingTransport struct {
	base    http.RoundTripper
	limiter *binanceRateLimiter
	gate    *binancegate.Gate
}

type readCloser struct {
	io.Reader
	io.Closer
}

func (t *binancePacingTransport) effectiveGate() *binancegate.Gate {
	if t != nil && t.gate != nil {
		return t.gate
	}
	return binancegate.Shared()
}

func (t *binancePacingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	isBinance := req != nil && req.URL != nil && strings.EqualFold(req.URL.Hostname(), "fapi.binance.com")
	gate := t.effectiveGate()
	if isBinance {
		if err := gate.CheckMarket(time.Now().UTC()); err != nil {
			return nil, err
		}
		if t.limiter != nil {
			if err := t.limiter.wait(req.Context()); err != nil {
				return nil, err
			}
		}
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if isBinance && err == nil && resp != nil {
		now := time.Now().UTC()
		gate.ObserveHeaders(now, resp.Header)
		switch resp.StatusCode {
		case http.StatusTeapot:
			var peek []byte
			if resp.Body != nil {
				peek, _ = io.ReadAll(io.LimitReader(resp.Body, 4096))
				resp.Body = readCloser{
					Reader: io.MultiReader(bytes.NewReader(peek), resp.Body),
					Closer: resp.Body,
				}
			}
			_ = gate.Record418(now, req.URL.Path, resp.Header, string(peek))
		case http.StatusTooManyRequests:
			_ = gate.Record429(now, req.URL.Path, resp.Header, "")
		case http.StatusOK:
			gate.Notify200(now)
		}
	}
	return resp, err
}

var (
	sharedBinanceLimiter    = &binanceRateLimiter{interval: marketBinanceMinInterval}
	sharedBinanceHTTPClient = newSharedBinanceHTTPClient()
)

func newSharedBinanceHTTPClient() *http.Client {
	var base http.RoundTripper = http.DefaultTransport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := dt.Clone()
		if cloned.MaxIdleConns < 64 {
			cloned.MaxIdleConns = 64
		}
		cloned.MaxIdleConnsPerHost = marketMaxIdleConnsPerHost
		cloned.IdleConnTimeout = 90 * time.Second
		base = cloned
	}
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &binancePacingTransport{
			base:    base,
			limiter: sharedBinanceLimiter,
		},
	}
}

type APIClient struct {
	client *http.Client
}

func NewAPIClient() *APIClient {
	client := sharedBinanceHTTPClient

	hookRes := hook.HookExec[hook.SetHttpClientResult](hook.SET_HTTP_CLIENT, client)
	if hookRes != nil && hookRes.Error() == nil {
		log.Printf("Using HTTP client set by Hook")
		client = hookRes.GetResult()
	}

	return &APIClient{
		client: client,
	}
}

func (c *APIClient) GetExchangeInfo() (*ExchangeInfo, error) {
	url := fmt.Sprintf("%s/fapi/v1/exchangeInfo", baseURL)
	resp, err := c.client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var exchangeInfo ExchangeInfo
	err = json.Unmarshal(body, &exchangeInfo)
	if err != nil {
		return nil, err
	}

	return &exchangeInfo, nil
}

func (c *APIClient) GetKlines(symbol, interval string, limit int) ([]Kline, error) {
	return c.GetKlinesRange(symbol, interval, 0, 0, limit)
}

// GetKlinesRange fetches klines from /fapi/v1/klines with optional startTime
// and endTime bounds (Unix milliseconds; <= 0 omits the parameter), paced via
// sharedBinanceLimiter and binancegate.
func (c *APIClient) GetKlinesRange(symbol, interval string, startTimeMs, endTimeMs int64, limit int) ([]Kline, error) {
	url := fmt.Sprintf("%s/fapi/v1/klines", baseURL)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	q := req.URL.Query()
	q.Add("symbol", symbol)
	q.Add("interval", interval)
	if startTimeMs > 0 {
		q.Add("startTime", strconv.FormatInt(startTimeMs, 10))
	}
	if endTimeMs > 0 {
		q.Add("endTime", strconv.FormatInt(endTimeMs, 10))
	}
	if limit > 0 {
		q.Add("limit", strconv.Itoa(limit))
	}
	req.URL.RawQuery = q.Encode()

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var klineResponses []KlineResponse
	err = json.Unmarshal(body, &klineResponses)
	if err != nil {
		log.Printf("Failed to get K-line data, response content: %s", string(body))
		return nil, err
	}

	var klines []Kline
	for _, kr := range klineResponses {
		kline, err := parseKline(kr)
		if err != nil {
			log.Printf("Failed to parse K-line data: %v", err)
			continue
		}
		klines = append(klines, kline)
	}

	return klines, nil
}

func klineElemFloat(v interface{}) (float64, error) {
	switch val := v.(type) {
	case float64:
		return val, nil
	case string:
		return strconv.ParseFloat(val, 64)
	default:
		return 0, fmt.Errorf("unexpected numeric kline element %T", v)
	}
}

func klineElemStringFloat(v interface{}) (float64, error) {
	switch val := v.(type) {
	case string:
		return strconv.ParseFloat(val, 64)
	case float64:
		return val, nil
	default:
		return 0, fmt.Errorf("unexpected string-float kline element %T", v)
	}
}

func parseKline(kr KlineResponse) (Kline, error) {
	var kline Kline

	if len(kr) < 11 {
		return kline, fmt.Errorf("invalid kline data")
	}

	openTime, err := klineElemFloat(kr[0])
	if err != nil {
		return kline, fmt.Errorf("openTime: %w", err)
	}
	openPrice, err := klineElemStringFloat(kr[1])
	if err != nil {
		return kline, fmt.Errorf("open: %w", err)
	}
	highPrice, err := klineElemStringFloat(kr[2])
	if err != nil {
		return kline, fmt.Errorf("high: %w", err)
	}
	lowPrice, err := klineElemStringFloat(kr[3])
	if err != nil {
		return kline, fmt.Errorf("low: %w", err)
	}
	closePrice, err := klineElemStringFloat(kr[4])
	if err != nil {
		return kline, fmt.Errorf("close: %w", err)
	}
	vol, err := klineElemStringFloat(kr[5])
	if err != nil {
		return kline, fmt.Errorf("volume: %w", err)
	}
	closeTime, err := klineElemFloat(kr[6])
	if err != nil {
		return kline, fmt.Errorf("closeTime: %w", err)
	}
	quoteVol, err := klineElemStringFloat(kr[7])
	if err != nil {
		return kline, fmt.Errorf("quoteVolume: %w", err)
	}
	trades, err := klineElemFloat(kr[8])
	if err != nil {
		return kline, fmt.Errorf("trades: %w", err)
	}
	takerBase, err := klineElemStringFloat(kr[9])
	if err != nil {
		return kline, fmt.Errorf("takerBuyBase: %w", err)
	}
	takerQuote, err := klineElemStringFloat(kr[10])
	if err != nil {
		return kline, fmt.Errorf("takerBuyQuote: %w", err)
	}

	kline.OpenTime = int64(openTime)
	kline.Open = openPrice
	kline.High = highPrice
	kline.Low = lowPrice
	kline.Close = closePrice
	kline.Volume = vol
	kline.CloseTime = int64(closeTime)
	kline.QuoteVolume = quoteVol
	kline.Trades = int(trades)
	kline.TakerBuyBaseVolume = takerBase
	kline.TakerBuyQuoteVolume = takerQuote

	return kline, nil
}

func (c *APIClient) GetCurrentPrice(symbol string) (float64, error) {
	url := fmt.Sprintf("%s/fapi/v1/ticker/price", baseURL)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return 0, err
	}

	q := req.URL.Query()
	q.Add("symbol", symbol)
	req.URL.RawQuery = q.Encode()

	resp, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}

	var ticker PriceTicker
	err = json.Unmarshal(body, &ticker)
	if err != nil {
		return 0, err
	}

	price, err := strconv.ParseFloat(ticker.Price, 64)
	if err != nil {
		return 0, err
	}

	return price, nil
}
