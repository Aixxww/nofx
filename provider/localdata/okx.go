package localdata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// OKXDefaultBaseURL is the OKX public API host. The Rubik statistics
// endpoints used here are public: no API key is sent and none is needed.
const OKXDefaultBaseURL = "https://www.okx.com"

// OKXUnlistedNegativeCacheTTL caches OKX code "51001" ("Instrument ID does not
// exist") per symbol so unlisted contracts abort after leg 1 and consume zero
// calls for the next 24 hours (§4.2 #4).
const OKXUnlistedNegativeCacheTTL = 24 * time.Hour

// OKXClient reads OKX Rubik public statistics — the second exchange leg of
// the flow-stats stack (NETFLOW-ALTERNATIVES.md layer 2, fidelity B). It
// has its own rate limiter and failure domain: the service treats any OKX
// failure as "second leg missing", never as a cycle failure.
type OKXClient struct {
	BaseURL     string
	HTTPClient  *http.Client
	limiter     *rateLimiter
	unlistedTTL time.Duration
	nowFn       func() time.Time

	cacheMu       sync.Mutex
	unlistedUntil map[string]time.Time

	httpReqs     atomic.Int64
	negCacheHits atomic.Int64
}

// NewOKXClient builds an OKXClient with production defaults (~2.86 req/s,
// keep-alive connection pooling, and 24h unlisted-symbol negative cache).
func NewOKXClient() *OKXClient {
	return &OKXClient{
		BaseURL:       OKXDefaultBaseURL,
		HTTPClient:    newPooledHTTPClient(20*time.Second, 8),
		limiter:       &rateLimiter{interval: 350 * time.Millisecond},
		unlistedTTL:   OKXUnlistedNegativeCacheTTL,
		unlistedUntil: make(map[string]time.Time),
	}
}

func (c *OKXClient) now() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn().UTC()
	}
	return time.Now().UTC()
}

// DrainRequestCounts atomically reads and resets OKX HTTP call and 51001
// negative-cache hit counters for per-cycle telemetry.
func (c *OKXClient) DrainRequestCounts() (reqs int64, negCacheHits int64) {
	if c == nil {
		return 0, 0
	}
	return c.httpReqs.Swap(0), c.negCacheHits.Swap(0)
}

// IsUnlistedCached reports whether symbol is currently suppressed by the 24h
// OKX "51001" negative cache.
func (c *OKXClient) IsUnlistedCached(symbol string) bool {
	if c == nil {
		return false
	}
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	now := c.now()
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	until, ok := c.unlistedUntil[sym]
	if !ok {
		return false
	}
	if !now.Before(until) {
		delete(c.unlistedUntil, sym)
		return false
	}
	return true
}

func (c *OKXClient) markUnlisted(symbol string) {
	if c == nil {
		return
	}
	ttl := c.unlistedTTL
	if ttl <= 0 {
		ttl = OKXUnlistedNegativeCacheTTL
	}
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	until := c.now().Add(ttl)
	c.cacheMu.Lock()
	if c.unlistedUntil == nil {
		c.unlistedUntil = make(map[string]time.Time)
	}
	c.unlistedUntil[sym] = until
	c.cacheMu.Unlock()
}

type okxAPIError struct {
	Path string
	Code string
	Msg  string
}

func (e *okxAPIError) Error() string {
	return fmt.Sprintf("okx public API %s returned code %s: %s", e.Path, e.Code, e.Msg)
}

// IsOKXUnlisted reports whether err is an OKX code "51001" unlisted-instrument response.
func IsOKXUnlisted(err error) bool {
	var ae *okxAPIError
	return errors.As(err, &ae) && ae.Code == "51001"
}

// okxEnvelope is the OKX v5 response wrapper; data rows are string arrays.
type okxEnvelope struct {
	Code string     `json:"code"`
	Msg  string     `json:"msg"`
	Data [][]string `json:"data"`
}

func (c *OKXClient) getRows(ctx context.Context, path string) ([][]string, error) {
	if err := c.limiter.wait(ctx); err != nil {
		return nil, err
	}
	c.httpReqs.Add(1)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "nofx-localdata/1.0")
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("okx public API %s returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var env okxEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("okx public API %s: decode: %w", path, err)
	}
	if env.Code != "0" {
		return nil, &okxAPIError{Path: path, Code: env.Code, Msg: env.Msg}
	}
	return env.Data, nil
}

// okxRowTs parses the leading millisecond timestamp of a Rubik data row.
func okxRowTs(row []string) (time.Time, bool) {
	if len(row) == 0 {
		return time.Time{}, false
	}
	ms, err := strconv.ParseInt(row[0], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.UnixMilli(ms).UTC(), true
}

func okxRowFloat(row []string, idx int) (float64, bool) {
	if idx >= len(row) {
		return 0, false
	}
	v, err := strconv.ParseFloat(row[idx], 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// FetchFlowStats pulls the OKX Rubik equivalents of the Binance five-pack
// for one pool symbol (BTCUSDT → instId BTC-USDT-SWAP):
// taker-volume-contract, long-short-account-ratio-contract (all accounts),
// long-short-account-ratio-contract-top-trader,
// long-short-position-ratio-contract-top-trader, open-interest-history.
// Series merge by bucket timestamp. Partial failure is tolerated per leg;
// an error is returned only when every leg failed (e.g. symbol not listed
// on OKX).
//
// Parameter caution: every leg here takes instId, including the three
// long/short ratio endpoints. They reject ccy with code 50014
// ("instId can't be empty") — verified live against www.okx.com on
// 2026-12-05 (the ccy form returns that error for every symbol, which is
// why the P11 deployment landed OKX rows with all LS fields empty).
//
// Column caution: taker-volume-contract rows are [ts, sellVol, buyVol] —
// SELL first. Reading them in the other order silently inverts the taker
// ratio; the parser below is pinned by fixture tests.
func (c *OKXClient) FetchFlowStats(ctx context.Context, symbol string) ([]FlowStatPoint, error) {
	base := strings.TrimSuffix(symbol, "USDT")
	if base == "" || base == symbol {
		return nil, fmt.Errorf("symbol %s is not a USDT pair", symbol)
	}
	instID := base + "-USDT-SWAP"

	byTs := make(map[int64]*FlowStatPoint)
	point := func(t time.Time) *FlowStatPoint {
		key := t.Unix()
		p, ok := byTs[key]
		if !ok {
			p = &FlowStatPoint{Ts: t}
			byTs[key] = p
		}
		return p
	}

	failures := 0
	legs := 0

	// Taker volume: rows [ts, sellVol, buyVol].
	legs++
	if rows, err := c.getRows(ctx, "/api/v5/rubik/stat/taker-volume-contract?instId="+instID+"&period=5m"); err != nil {
		failures++
		log.Printf("⚠️ local flow stats: OKX %s taker-volume-contract: %v", symbol, err)
	} else {
		for _, row := range rows {
			ts, ok := okxRowTs(row)
			if !ok {
				continue
			}
			sellVol, okSell := okxRowFloat(row, 1)
			buyVol, okBuy := okxRowFloat(row, 2)
			if !okSell || !okBuy {
				continue
			}
			pt := point(ts)
			pt.TakerSellVol = fptr(sellVol)
			pt.TakerBuyVol = fptr(buyVol)
			if sellVol > 0 {
				pt.TakerRatio = fptr(buyVol / sellVol)
			}
		}
	}

	// Ratio legs: rows [ts, ratio]. These endpoints require instId;
	// passing ccy instead is rejected with code 50014 (see above).
	ratioLegs := []struct {
		path string
		set  func(*FlowStatPoint, float64)
	}{
		{"/api/v5/rubik/stat/contracts/long-short-account-ratio-contract?instId=" + instID + "&period=5m",
			func(p *FlowStatPoint, v float64) { p.GlobalLS = fptr(v) }},
		{"/api/v5/rubik/stat/contracts/long-short-account-ratio-contract-top-trader?instId=" + instID + "&period=5m",
			func(p *FlowStatPoint, v float64) { p.TopLSAccount = fptr(v) }},
		{"/api/v5/rubik/stat/contracts/long-short-position-ratio-contract-top-trader?instId=" + instID + "&period=5m",
			func(p *FlowStatPoint, v float64) { p.TopLSPos = fptr(v) }},
	}
	for _, leg := range ratioLegs {
		legs++
		rows, err := c.getRows(ctx, leg.path)
		if err != nil {
			failures++
			log.Printf("⚠️ local flow stats: OKX %s %s: %v", symbol, leg.path, err)
			continue
		}
		for _, row := range rows {
			ts, ok := okxRowTs(row)
			if !ok {
				continue
			}
			if v, ok := okxRowFloat(row, 1); ok {
				leg.set(point(ts), v)
			}
		}
	}

	// Open interest history: rows [ts, oi, oiValue?]. The third column is
	// present on current API versions; parse it only when it exists.
	legs++
	if rows, err := c.getRows(ctx, "/api/v5/rubik/stat/contracts/open-interest-history?instId="+instID+"&period=5m"); err != nil {
		failures++
		log.Printf("⚠️ local flow stats: OKX %s open-interest-history: %v", symbol, err)
	} else {
		for _, row := range rows {
			ts, ok := okxRowTs(row)
			if !ok {
				continue
			}
			pt := point(ts)
			if v, ok := okxRowFloat(row, 1); ok {
				pt.OpenInterest = fptr(v)
			}
			if v, ok := okxRowFloat(row, 2); ok {
				pt.OIValue = fptr(v)
			}
		}
	}

	if failures == legs {
		return nil, fmt.Errorf("all OKX Rubik endpoints failed for %s", symbol)
	}
	out := make([]FlowStatPoint, 0, len(byTs))
	for _, p := range byTs {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ts.Before(out[j].Ts) })
	return out, nil
}

// FetchFlowStatsWithLimit pulls the OKX Rubik 5-pack for decoupled/shadow
// collection with:
//   - 24h negative cache on OKX code "51001" (short-circuiting legs 2–5 on leg 1
//     and skipping future cycles for 24h without HTTP requests or log spam),
//   - bounded &limit=<limit> parameter (capped at 100), and
//   - Go-side timestamp cutoff filtering (ts >= cutoff) so SQLite upserts stay
//     bounded even if an upstream endpoint ignores limit (§4.2 #4, §10.3 A5).
//
// Returns skippedUnlisted=true when the symbol is unlisted on OKX (cached or
// newly discovered via 51001).
func (c *OKXClient) FetchFlowStatsWithLimit(ctx context.Context, symbol string, limit int, cutoff time.Time) ([]FlowStatPoint, bool, error) {
	if c.IsUnlistedCached(symbol) {
		c.negCacheHits.Add(1)
		return nil, true, nil
	}
	base := strings.TrimSuffix(symbol, "USDT")
	if base == "" || base == symbol {
		return nil, false, fmt.Errorf("symbol %s is not a USDT pair", symbol)
	}
	instID := base + "-USDT-SWAP"

	limitParam := ""
	if limit > 0 {
		if limit > 100 {
			limit = 100
		}
		limitParam = fmt.Sprintf("&limit=%d", limit)
	}

	byTs := make(map[int64]*FlowStatPoint)
	point := func(t time.Time) *FlowStatPoint {
		key := t.Unix()
		p, ok := byTs[key]
		if !ok {
			p = &FlowStatPoint{Ts: t}
			byTs[key] = p
		}
		return p
	}
	keepTs := func(t time.Time) bool {
		return cutoff.IsZero() || !t.Before(cutoff)
	}

	failures := 0
	legs := 0

	// Leg 1: Taker volume [ts, sellVol, buyVol]. Abort legs 2–5 immediately on 51001.
	legs++
	if rows, err := c.getRows(ctx, "/api/v5/rubik/stat/taker-volume-contract?instId="+instID+"&period=5m"+limitParam); err != nil {
		if IsOKXUnlisted(err) {
			c.markUnlisted(symbol)
			return nil, true, nil
		}
		failures++
		log.Printf("⚠️ local flow stats: OKX %s taker-volume-contract: %v", symbol, err)
	} else {
		for _, row := range rows {
			ts, ok := okxRowTs(row)
			if !ok || !keepTs(ts) {
				continue
			}
			sellVol, okSell := okxRowFloat(row, 1)
			buyVol, okBuy := okxRowFloat(row, 2)
			if !okSell || !okBuy {
				continue
			}
			pt := point(ts)
			pt.TakerSellVol = fptr(sellVol)
			pt.TakerBuyVol = fptr(buyVol)
			if sellVol > 0 {
				pt.TakerRatio = fptr(buyVol / sellVol)
			}
		}
	}

	ratioLegs := []struct {
		path string
		set  func(*FlowStatPoint, float64)
	}{
		{"/api/v5/rubik/stat/contracts/long-short-account-ratio-contract?instId=" + instID + "&period=5m" + limitParam,
			func(p *FlowStatPoint, v float64) { p.GlobalLS = fptr(v) }},
		{"/api/v5/rubik/stat/contracts/long-short-account-ratio-contract-top-trader?instId=" + instID + "&period=5m" + limitParam,
			func(p *FlowStatPoint, v float64) { p.TopLSAccount = fptr(v) }},
		{"/api/v5/rubik/stat/contracts/long-short-position-ratio-contract-top-trader?instId=" + instID + "&period=5m" + limitParam,
			func(p *FlowStatPoint, v float64) { p.TopLSPos = fptr(v) }},
	}
	for _, leg := range ratioLegs {
		legs++
		rows, err := c.getRows(ctx, leg.path)
		if err != nil {
			if IsOKXUnlisted(err) {
				c.markUnlisted(symbol)
				return nil, true, nil
			}
			failures++
			log.Printf("⚠️ local flow stats: OKX %s %s: %v", symbol, leg.path, err)
			continue
		}
		for _, row := range rows {
			ts, ok := okxRowTs(row)
			if !ok || !keepTs(ts) {
				continue
			}
			if v, ok := okxRowFloat(row, 1); ok {
				leg.set(point(ts), v)
			}
		}
	}

	legs++
	if rows, err := c.getRows(ctx, "/api/v5/rubik/stat/contracts/open-interest-history?instId="+instID+"&period=5m"+limitParam); err != nil {
		if IsOKXUnlisted(err) {
			c.markUnlisted(symbol)
			return nil, true, nil
		}
		failures++
		log.Printf("⚠️ local flow stats: OKX %s open-interest-history: %v", symbol, err)
	} else {
		for _, row := range rows {
			ts, ok := okxRowTs(row)
			if !ok || !keepTs(ts) {
				continue
			}
			pt := point(ts)
			if v, ok := okxRowFloat(row, 1); ok {
				pt.OpenInterest = fptr(v)
			}
			if v, ok := okxRowFloat(row, 2); ok {
				pt.OIValue = fptr(v)
			}
		}
	}

	if failures == legs {
		return nil, false, fmt.Errorf("all OKX Rubik endpoints failed for %s", symbol)
	}
	out := make([]FlowStatPoint, 0, len(byTs))
	for _, p := range byTs {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ts.Before(out[j].Ts) })
	return out, false, nil
}
