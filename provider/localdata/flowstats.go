package localdata

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"nofx/market/binancegate"
	"sort"
	"time"
)

// FlowStatPoint is one 5-minute bucket of exchange-published flow
// statistics for one symbol, merged across the source endpoints by bucket
// timestamp. Every measurement is a pointer: nil means the endpoint did
// not report it for that bucket — never a fabricated zero.
//
// Two provenances share this shape and must not be confused downstream:
// Binance points are the exchange's official statistics (fidelity B in
// NETFLOW-ALTERNATIVES.md); the kline-derived order flow below is computed
// from official kline fields.
type FlowStatPoint struct {
	Ts           time.Time // bucket start (5m aligned, UTC)
	OpenInterest *float64  // base units
	OIValue      *float64  // USDT value of open interest
	GlobalLS     *float64  // long/short account ratio, all accounts
	TopLSAccount *float64  // long/short account ratio, top traders
	TopLSPos     *float64  // long/short position ratio, top traders
	TakerRatio   *float64  // taker buy/sell volume ratio
	TakerBuyVol  *float64  // base units
	TakerSellVol *float64  // base units
}

// --- Binance /futures/data wire shapes (numbers arrive as strings) ---

type oiHistPoint struct {
	SumOpenInterest      string `json:"sumOpenInterest"`
	SumOpenInterestValue string `json:"sumOpenInterestValue"`
	Timestamp            int64  `json:"timestamp"` // milliseconds
}

type lsRatioPoint struct {
	LongShortRatio string `json:"longShortRatio"`
	Timestamp      int64  `json:"timestamp"` // milliseconds
}

type takerRatioPoint struct {
	BuySellRatio string `json:"buySellRatio"`
	BuyVol       string `json:"buyVol"`
	SellVol      string `json:"sellVol"`
	Timestamp    int64  `json:"timestamp"` // milliseconds
}

func fptr(v float64) *float64 { return &v }

// FetchFlowStats pulls the Binance futures-data five-pack for one symbol
// (openInterestHist, globalLongShortAccountRatio, topLongShortAccountRatio,
// topLongShortPositionRatio, takerlongshortRatio; period=5m) and merges the
// series by bucket timestamp. Requests go through the fetcher's shared rate
// limiter: 5 serial calls per symbol at ≤5 req/s.
//
// Partial failure is tolerated per endpoint (the missing fields stay nil);
// an error is returned only when every endpoint failed.
func (f *Fetcher) FetchFlowStats(ctx context.Context, symbol string, limit int) ([]FlowStatPoint, error) {
	return f.FetchFlowStatsWithOptions(ctx, symbol, limit, false)
}

// FetchFlowStatsWithOptions pulls the Binance /futures/data statistics for one
// symbol. When skipDisplayLegs is true (load-shedding §4.4 #2), display-only
// legs (topLongShortAccountRatio and takerlongshortRatio) are skipped, keeping
// the 3 selector-critical legs (openInterestHist, globalLongShortAccountRatio,
// topLongShortPositionRatio). Any HTTP 418/429 circuit-breaker trip aborts
// immediately without issuing follow-on requests.
func (f *Fetcher) FetchFlowStatsWithOptions(ctx context.Context, symbol string, limit int, skipDisplayLegs bool) ([]FlowStatPoint, error) {
	if limit <= 0 {
		limit = 12
	}
	byTs := make(map[int64]*FlowStatPoint)
	point := func(ms int64) *FlowStatPoint {
		key := ms / 1000
		p, ok := byTs[key]
		if !ok {
			p = &FlowStatPoint{Ts: time.Unix(key, 0).UTC()}
			byTs[key] = p
		}
		return p
	}

	failures := 0
	totalLegs := 0
	q := fmt.Sprintf("?symbol=%s&period=5m&limit=%d", symbol, limit)

	totalLegs++
	var oiHist []oiHistPoint
	if err := f.getJSON(ctx, "/futures/data/openInterestHist"+q, &oiHist); err != nil {
		if binancegate.IsCooldown(err) {
			return nil, err
		}
		failures++
		log.Printf("⚠️ local flow stats: %s openInterestHist: %v", symbol, err)
	} else {
		for _, p := range oiHist {
			pt := point(p.Timestamp)
			pt.OpenInterest = fptr(parseFloat(p.SumOpenInterest))
			pt.OIValue = fptr(parseFloat(p.SumOpenInterestValue))
		}
	}

	type ratioLeg struct {
		path        string
		displayOnly bool
		set         func(*FlowStatPoint, float64)
	}
	ratioLegs := []ratioLeg{
		{"/futures/data/globalLongShortAccountRatio", false, func(p *FlowStatPoint, v float64) { p.GlobalLS = fptr(v) }},
		{"/futures/data/topLongShortAccountRatio", true, func(p *FlowStatPoint, v float64) { p.TopLSAccount = fptr(v) }},
		{"/futures/data/topLongShortPositionRatio", false, func(p *FlowStatPoint, v float64) { p.TopLSPos = fptr(v) }},
	}
	for _, leg := range ratioLegs {
		if skipDisplayLegs && leg.displayOnly {
			continue
		}
		totalLegs++
		var rows []lsRatioPoint
		if err := f.getJSON(ctx, leg.path+q, &rows); err != nil {
			if binancegate.IsCooldown(err) {
				return nil, err
			}
			failures++
			log.Printf("⚠️ local flow stats: %s %s: %v", symbol, leg.path, err)
			continue
		}
		for _, r := range rows {
			leg.set(point(r.Timestamp), parseFloat(r.LongShortRatio))
		}
	}

	if !skipDisplayLegs {
		totalLegs++
		var taker []takerRatioPoint
		if err := f.getJSON(ctx, "/futures/data/takerlongshortRatio"+q, &taker); err != nil {
			if binancegate.IsCooldown(err) {
				return nil, err
			}
			failures++
			log.Printf("⚠️ local flow stats: %s takerlongshortRatio: %v", symbol, err)
		} else {
			for _, r := range taker {
				pt := point(r.Timestamp)
				pt.TakerRatio = fptr(parseFloat(r.BuySellRatio))
				pt.TakerBuyVol = fptr(parseFloat(r.BuyVol))
				pt.TakerSellVol = fptr(parseFloat(r.SellVol))
			}
		}
	}

	if failures == totalLegs {
		return nil, fmt.Errorf("all Binance flow-stat endpoints failed for %s", symbol)
	}
	out := make([]FlowStatPoint, 0, len(byTs))
	for _, p := range byTs {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ts.Before(out[j].Ts) })
	return out, nil
}

// KlineFlowPoint is one closed 5-minute futures kline reduced to its taker
// order flow: NetFlowQuote = 2*takerBuyQuote − quoteVolume (USDT). This is
// computed from official kline fields — provenance "computed", not an
// estimate.
type KlineFlowPoint struct {
	Ts         time.Time // candle open time (bucket start)
	NetFlow    float64   // USDT taker net flow for the bucket
	QuoteVolume float64  // USDT total quote volume for the bucket
}

// FetchKlineFlow reads the symbol's most recent 5m futures klines and
// reduces the CLOSED candles to per-bucket taker net flow. The still-open
// final candle is dropped: its partial flow would understate the bucket
// (the next cycle would overwrite it, but readers in between would see a
// wrong CVD tail).
func (f *Fetcher) FetchKlineFlow(ctx context.Context, symbol string, limit int, now time.Time) ([]KlineFlowPoint, error) {
	return f.fetchKlineFlow(ctx, symbol, limit, now, nil)
}

func (f *Fetcher) fetchKlineFlow(ctx context.Context, symbol string, limit int, now time.Time, nowFn func() time.Time) ([]KlineFlowPoint, error) {
	if limit <= 0 {
		limit = 13
	}
	curTime := func() time.Time {
		if nowFn != nil {
			return nowFn().UTC()
		}
		return time.Now().UTC()
	}
	preFetch := curTime()
	var raw []json.RawMessage
	path := fmt.Sprintf("/fapi/v1/klines?symbol=%s&interval=5m&limit=%d", symbol, limit)
	if err := f.getJSON(ctx, path, &raw); err != nil {
		return nil, err
	}
	postFetch := curTime()
	cutoffNow := now.UTC()
	if now.IsZero() {
		cutoffNow = postFetch
	} else if d := preFetch.Sub(cutoffNow); d >= -50*time.Millisecond && d <= 50*time.Millisecond && postFetch.After(cutoffNow) {
		// Caller passed wall-clock time.Now().UTC() at call entry; account for
		// rate-limiter wait and HTTP RTT so a candle closing mid-request is kept.
		cutoffNow = postFetch
	}
	out := make([]KlineFlowPoint, 0, len(raw))
	for _, candle := range raw {
		var fields []json.RawMessage
		if err := json.Unmarshal(candle, &fields); err != nil || len(fields) < 11 {
			continue
		}
		var openMs int64
		if err := json.Unmarshal(fields[0], &openMs); err != nil {
			continue
		}
		open := time.UnixMilli(openMs).UTC()
		if cutoffNow.Before(open.Add(5 * time.Minute)) {
			// Candle still open — skip; only closed buckets are reduced.
			continue
		}
		var quoteVolStr, takerBuyStr string
		if err := json.Unmarshal(fields[7], &quoteVolStr); err != nil {
			continue
		}
		if err := json.Unmarshal(fields[10], &takerBuyStr); err != nil {
			continue
		}
		quoteVol := parseFloat(quoteVolStr)
		takerBuy := parseFloat(takerBuyStr)
		out = append(out, KlineFlowPoint{
			Ts:          open,
			NetFlow:     2*takerBuy - quoteVol,
			QuoteVolume: quoteVol,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ts.Before(out[j].Ts) })
	return out, nil
}

// AssignCVD continues a cumulative net-flow sum across a fresh kline-flow
// series: anchor is the CVD value of the newest stored bucket before the
// series starts (0 when the archive has none). Recomputing an overlapping
// series from the same anchor is deterministic, so re-running a cycle
// yields identical CVD values (idempotent).
func AssignCVD(points []KlineFlowPoint, anchor float64) []float64 {
	out := make([]float64, len(points))
	running := anchor
	for i, p := range points {
		running += p.NetFlow
		out[i] = running
	}
	return out
}
