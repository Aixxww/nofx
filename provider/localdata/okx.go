package localdata

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// OKXDefaultBaseURL is the OKX public API host. The Rubik statistics
// endpoints used here are public: no API key is sent and none is needed.
const OKXDefaultBaseURL = "https://www.okx.com"

// OKXClient reads OKX Rubik public statistics — the second exchange leg of
// the flow-stats stack (NETFLOW-ALTERNATIVES.md layer 2, fidelity B). It
// has its own rate limiter and failure domain: the service treats any OKX
// failure as "second leg missing", never as a cycle failure.
type OKXClient struct {
	BaseURL    string
	HTTPClient *http.Client
	limiter    *rateLimiter
}

// NewOKXClient builds an OKXClient with production defaults (~3 req/s).
func NewOKXClient() *OKXClient {
	return &OKXClient{
		BaseURL:    OKXDefaultBaseURL,
		HTTPClient: &http.Client{Timeout: 20 * time.Second},
		limiter:    &rateLimiter{interval: 350 * time.Millisecond},
	}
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
		return nil, fmt.Errorf("okx public API %s returned code %s: %s", path, env.Code, env.Msg)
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
