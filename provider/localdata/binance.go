package localdata

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"nofx/market/binancegate"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultBaseURL is the Binance USD-M futures public API host. All endpoints
// used here are public market data: no API key is sent and none is needed.
const DefaultBaseURL = "https://fapi.binance.com"

const (
	// DefaultFundingIntervalHours is Binance USD-M's standard 8-hour funding cadence.
	// GET /fapi/v1/fundingInfo omits standard 8h contracts or only lists contracts
	// with customized caps/intervals, so absent symbols default to 8h.
	DefaultFundingIntervalHours = 8
	fundingInfoCacheTTL         = time.Hour
)

var (
	fundingIntervalMu       sync.RWMutex
	fundingIntervalBySymbol = make(map[string]int)
)

// FundingIntervalHours returns the cached Binance funding settlement interval in
// hours (e.g. 1, 2, 4, 8) for symbol, defaulting to 8 when unknown or absent from
// GET /fapi/v1/fundingInfo.
func FundingIntervalHours(symbol string) int {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	if sym == "" {
		return DefaultFundingIntervalHours
	}
	fundingIntervalMu.RLock()
	h := fundingIntervalBySymbol[sym]
	if h <= 0 && !strings.HasSuffix(sym, "USDT") {
		h = fundingIntervalBySymbol[sym+"USDT"]
	}
	fundingIntervalMu.RUnlock()
	if h <= 0 {
		return DefaultFundingIntervalHours
	}
	return h
}

// SetFundingIntervalsForTest overrides the process-wide funding interval cache
// and returns a restore callback for test cleanup.
func SetFundingIntervalsForTest(intervals map[string]int) func() {
	cp := make(map[string]int, len(intervals))
	for k, v := range intervals {
		sym := strings.ToUpper(strings.TrimSpace(k))
		if sym != "" && v > 0 {
			cp[sym] = v
		}
	}
	fundingIntervalMu.Lock()
	prev := fundingIntervalBySymbol
	fundingIntervalBySymbol = cp
	fundingIntervalMu.Unlock()
	return func() {
		fundingIntervalMu.Lock()
		fundingIntervalBySymbol = prev
		fundingIntervalMu.Unlock()
	}
}

// SymbolSnapshot is one symbol's locally relevant market state at a moment
// in time, assembled from Binance public endpoints. It is the unit the
// refresh service persists (via the store) and the scorer consumes.
type SymbolSnapshot struct {
	Symbol          string   // e.g. BTCUSDT
	LastPrice       float64  // last traded price
	PriceChangePct  float64  // 24h change, already x100 (5.0 = 5%)
	QuoteVolume     float64  // 24h quote-asset (USDT) volume
	Volume          float64  // 24h base-asset volume
	HighPrice       float64  // 24h high
	LowPrice        float64  // 24h low
	MarkPrice       float64  // current mark price
	FundingRate     float64  // last funding rate (decimal, e.g. 0.0001)
	OpenInterest    *float64 // base units; nil when the symbol was not OI-sampled
	OpenInterestVal *float64 // OpenInterest * MarkPrice, USDT
	CapturedAt      time.Time
}

// rateLimiter enforces a minimum spacing between HTTP requests. The hard
// ceiling for this codebase is 10 req/s (a past bulk-pull got the egress IP
// 418-banned by Binance); the fetcher runs at half that.
type rateLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	last     time.Time
}

func (r *rateLimiter) wait(ctx context.Context) error {
	return r.waitMin(ctx, 0)
}

func (r *rateLimiter) waitMin(ctx context.Context, minInterval time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	eff := r.interval
	if minInterval > eff {
		eff = minInterval
	}
	if !r.last.IsZero() && eff > 0 {
		if d := eff - time.Since(r.last); d > 0 {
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

// BinanceRequestCounts captures per-endpoint-class HTTP request counts.
type BinanceRequestCounts struct {
	FapiBulkAndOI int64 `json:"fapi_bulk_and_oi"`
	Klines        int64 `json:"klines"`
	FuturesData   int64 `json:"futures_data"`
}

// Fetcher reads Binance USD-M futures public market data in batches.
type Fetcher struct {
	BaseURL    string
	HTTPClient *http.Client
	limiter    *rateLimiter
	Gate       *binancegate.Gate
	// OICandidateLimit bounds the per-symbol open-interest calls: only the
	// top N symbols by 24h quote volume get an OI sample each refresh.
	OICandidateLimit int

	oiMu          sync.RWMutex
	fundingInfoMu sync.Mutex
	fundingInfoAt time.Time
	fapiReqs      atomic.Int64
	klinesReqs    atomic.Int64
	officialReqs  atomic.Int64
}

func newPooledHTTPClient(timeout time.Duration, maxIdlePerHost int) *http.Client {
	var tr http.RoundTripper = http.DefaultTransport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := dt.Clone()
		if cloned.MaxIdleConns < maxIdlePerHost*4 {
			cloned.MaxIdleConns = maxIdlePerHost * 4
		}
		cloned.MaxIdleConnsPerHost = maxIdlePerHost
		cloned.IdleConnTimeout = 90 * time.Second
		tr = cloned
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
}

// NewFetcher builds a Fetcher with production defaults: 5 req/s ceiling,
// 20s per-request timeout, OI sampled for the top 80 symbols by volume,
// keep-alive pooling (MaxIdleConnsPerHost=8), and shared 418/429 circuit gate.
func NewFetcher() *Fetcher {
	return &Fetcher{
		BaseURL:          DefaultBaseURL,
		HTTPClient:       newPooledHTTPClient(20*time.Second, 8),
		limiter:          &rateLimiter{interval: 200 * time.Millisecond},
		Gate:             binancegate.Shared(),
		OICandidateLimit: 80,
	}
}

func (f *Fetcher) effectiveGate() *binancegate.Gate {
	if f != nil && f.Gate != nil {
		return f.Gate
	}
	return binancegate.Shared()
}

// SetOICandidateLimit updates OICandidateLimit safely across refresh phases.
func (f *Fetcher) SetOICandidateLimit(limit int) {
	f.oiMu.Lock()
	f.OICandidateLimit = limit
	f.oiMu.Unlock()
}

func (f *Fetcher) getOICandidateLimit() int {
	f.oiMu.RLock()
	defer f.oiMu.RUnlock()
	return f.OICandidateLimit
}

// DrainRequestCounts atomically reads and resets per-class request counters.
func (f *Fetcher) DrainRequestCounts() BinanceRequestCounts {
	return BinanceRequestCounts{
		FapiBulkAndOI: f.fapiReqs.Swap(0),
		Klines:        f.klinesReqs.Swap(0),
		FuturesData:   f.officialReqs.Swap(0),
	}
}

func (f *Fetcher) getJSON(ctx context.Context, path string, out interface{}) error {
	gate := f.effectiveGate()
	now := time.Now().UTC()
	if err := gate.CheckLocaldata(now); err != nil {
		return err
	}
	minInterval := gate.RecommendedInterval(now, f.limiter.interval)
	if err := f.limiter.waitMin(ctx, minInterval); err != nil {
		return err
	}
	// Re-check gate in case another call tripped 418/429 while waiting on the limiter.
	if err := gate.CheckLocaldata(time.Now().UTC()); err != nil {
		return err
	}
	switch {
	case strings.HasPrefix(path, "/futures/data/"):
		f.officialReqs.Add(1)
	case strings.HasPrefix(path, "/fapi/v1/klines"):
		f.klinesReqs.Add(1)
	default:
		f.fapiReqs.Add(1)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "nofx-localdata/1.0")
	resp, err := f.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	nowDone := time.Now().UTC()
	gate.ObserveHeaders(nowDone, resp.Header)
	if resp.StatusCode == http.StatusTeapot {
		return gate.Record418(nowDone, path, resp.Header, string(body))
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return gate.Record429(nowDone, path, resp.Header, string(body))
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("binance public API %s returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	gate.Notify200(nowDone)
	return json.Unmarshal(body, out)
}

// --- Binance wire shapes (numeric fields arrive as strings) ---

type exchangeInfoResponse struct {
	Symbols []struct {
		Symbol       string `json:"symbol"`
		Status       string `json:"status"`
		ContractType string `json:"contractType"`
		QuoteAsset   string `json:"quoteAsset"`
	} `json:"symbols"`
}

type ticker24h struct {
	Symbol             string `json:"symbol"`
	LastPrice          string `json:"lastPrice"`
	PriceChangePercent string `json:"priceChangePercent"`
	QuoteVolume        string `json:"quoteVolume"`
	Volume             string `json:"volume"`
	HighPrice          string `json:"highPrice"`
	LowPrice           string `json:"lowPrice"`
}

type premiumIndex struct {
	Symbol          string `json:"symbol"`
	MarkPrice       string `json:"markPrice"`
	LastFundingRate string `json:"lastFundingRate"`
}

type openInterestResponse struct {
	Symbol       string `json:"symbol"`
	OpenInterest string `json:"openInterest"`
}

type fundingInfoEntry struct {
	Symbol               string          `json:"symbol"`
	FundingIntervalHours json.RawMessage `json:"fundingIntervalHours"`
}

func parseFundingIntervalHours(raw json.RawMessage) int {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if s == "" {
		return 0
	}
	v, err := strconv.Atoi(s)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

func (f *Fetcher) refreshFundingInfo(ctx context.Context, capturedAt time.Time) error {
	now := capturedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	f.fundingInfoMu.Lock()
	lastAt := f.fundingInfoAt
	f.fundingInfoMu.Unlock()
	if !lastAt.IsZero() {
		delta := now.Sub(lastAt)
		if delta < 0 {
			delta = -delta
		}
		if delta < fundingInfoCacheTTL {
			return nil
		}
	}

	var entries []fundingInfoEntry
	if err := f.getJSON(ctx, "/fapi/v1/fundingInfo", &entries); err != nil {
		if binancegate.IsCooldown(err) {
			return fmt.Errorf("fundingInfo: %w", err)
		}
		return nil
	}

	next := make(map[string]int, len(entries))
	for _, e := range entries {
		sym := strings.ToUpper(strings.TrimSpace(e.Symbol))
		if sym == "" {
			continue
		}
		if h := parseFundingIntervalHours(e.FundingIntervalHours); h > 0 {
			next[sym] = h
		}
	}

	fundingIntervalMu.Lock()
	fundingIntervalBySymbol = next
	fundingIntervalMu.Unlock()

	f.fundingInfoMu.Lock()
	f.fundingInfoAt = now
	f.fundingInfoMu.Unlock()
	return nil
}

func parseFloat(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

// FetchUniverse assembles one full snapshot batch:
//
//  1. GET /fapi/v1/exchangeInfo   — tradable USDT perpetual universe (1 call)
//  2. GET /fapi/v1/ticker/24hr    — 24h stats for every symbol (1 call)
//  3. GET /fapi/v1/premiumIndex   — mark price + funding for every symbol (1 call)
//  4. GET /fapi/v1/openInterest   — per-symbol, top OICandidateLimit by
//     quote volume only (bounded; sequential through the rate limiter)
//
// Total request count is 3 + OICandidateLimit per refresh, at ≤5 req/s.
func (f *Fetcher) FetchUniverse(ctx context.Context, capturedAt time.Time) ([]SymbolSnapshot, error) {
	snapshots, err := f.FetchBulkUniverse(ctx, capturedAt)
	if err != nil {
		return nil, err
	}
	if err := f.PopulateOpenInterest(ctx, snapshots); err != nil {
		return nil, err
	}
	return snapshots, nil
}

// FetchBulkUniverse fetches the fast bulk endpoints (exchangeInfo, ticker/24hr,
// premiumIndex, and cached fundingInfo) with no per-symbol openInterest calls
// (Lane 1 of the two-lane cycle).
func (f *Fetcher) FetchBulkUniverse(ctx context.Context, capturedAt time.Time) ([]SymbolSnapshot, error) {
	var info exchangeInfoResponse
	if err := f.getJSON(ctx, "/fapi/v1/exchangeInfo", &info); err != nil {
		return nil, fmt.Errorf("exchangeInfo: %w", err)
	}
	tradable := make(map[string]bool)
	for _, s := range info.Symbols {
		if s.Status == "TRADING" && s.ContractType == "PERPETUAL" && s.QuoteAsset == "USDT" {
			tradable[s.Symbol] = true
		}
	}

	var tickers []ticker24h
	if err := f.getJSON(ctx, "/fapi/v1/ticker/24hr", &tickers); err != nil {
		return nil, fmt.Errorf("ticker/24hr: %w", err)
	}

	var premiums []premiumIndex
	if err := f.getJSON(ctx, "/fapi/v1/premiumIndex", &premiums); err != nil {
		return nil, fmt.Errorf("premiumIndex: %w", err)
	}
	premiumBySymbol := make(map[string]premiumIndex, len(premiums))
	for _, p := range premiums {
		premiumBySymbol[p.Symbol] = p
	}

	if err := f.refreshFundingInfo(ctx, capturedAt); err != nil {
		return nil, err
	}

	snapshots := make([]SymbolSnapshot, 0, len(tickers))
	for _, t := range tickers {
		if !tradable[t.Symbol] {
			continue
		}
		snap := SymbolSnapshot{
			Symbol:         t.Symbol,
			LastPrice:      parseFloat(t.LastPrice),
			PriceChangePct: parseFloat(t.PriceChangePercent),
			QuoteVolume:    parseFloat(t.QuoteVolume),
			Volume:         parseFloat(t.Volume),
			HighPrice:      parseFloat(t.HighPrice),
			LowPrice:       parseFloat(t.LowPrice),
			CapturedAt:     capturedAt,
		}
		if p, ok := premiumBySymbol[t.Symbol]; ok {
			snap.MarkPrice = parseFloat(p.MarkPrice)
			snap.FundingRate = parseFloat(p.LastFundingRate)
		}
		snapshots = append(snapshots, snap)
	}
	sort.Slice(snapshots, func(i, j int) bool { return snapshots[i].Symbol < snapshots[j].Symbol })
	return snapshots, nil
}

// PopulateOpenInterest samples per-symbol /fapi/v1/openInterest for the top
// OICandidateLimit symbols by 24h quote volume (Lane 2 of the two-lane cycle).
func (f *Fetcher) PopulateOpenInterest(ctx context.Context, snapshots []SymbolSnapshot) error {
	byVolume := make([]int, len(snapshots))
	for i := range snapshots {
		byVolume[i] = i
	}
	sort.Slice(byVolume, func(a, b int) bool {
		return snapshots[byVolume[a]].QuoteVolume > snapshots[byVolume[b]].QuoteVolume
	})
	limit := f.getOICandidateLimit()
	if limit > 80 && f.effectiveGate().ShouldClampOILimit(time.Now().UTC()) {
		limit = 80
	}
	if limit > len(byVolume) {
		limit = len(byVolume)
	}
	for _, idx := range byVolume[:limit] {
		snap := &snapshots[idx]
		var oi openInterestResponse
		if err := f.getJSON(ctx, "/fapi/v1/openInterest?symbol="+snap.Symbol, &oi); err != nil {
			if binancegate.IsCooldown(err) {
				return fmt.Errorf("openInterest %s: %w", snap.Symbol, err)
			}
			// One symbol's OI failing must not sink the whole batch.
			continue
		}
		v := parseFloat(oi.OpenInterest)
		snap.OpenInterest = &v
		mark := snap.MarkPrice
		if mark <= 0 {
			mark = snap.LastPrice
		}
		val := v * mark
		snap.OpenInterestVal = &val
	}
	return nil
}
