package localdata

import (
	"time"

	"nofx/store"
)

// flowLookback bounds how far back the provider reads flow rows when
// assembling a coin's flow section: enough for the 4h order-flow window
// plus the newest official/bucket rows, without scanning the archive.
const flowLookback = 6 * time.Hour

// GetCoinFlow assembles one symbol's provenance-labeled flow section from
// the persisted flow statistics. Returns a CoinFlowData with only the
// Symbol set when no source has data yet (cold start, stream down), and
// nil only when the provider has no repository at all.
func (p *Provider) GetCoinFlow(symbol string) (*CoinFlowData, error) {
	pair := NormalizeSymbol(symbol)
	flow := &CoinFlowData{Symbol: pair}
	if p.repo == nil {
		return flow, nil
	}
	since := p.nowUTC().Add(-flowLookback)

	for _, exchange := range []string{"binance", "okx"} {
		rows, err := p.repo.FlowStatsSince(exchange, pair, since)
		if err != nil {
			return nil, err
		}
		if stats := latestOfficialStats(exchange, rows); stats != nil {
			flow.Official = append(flow.Official, *stats)
		}
		if exchange == "binance" {
			flow.OrderFlow = assembleOrderFlow(rows)
			flow.SizeBuckets = latestSizeBuckets(rows)
		}
	}
	return flow, nil
}

// latestOfficialStats picks the newest row carrying at least one official
// statistic and projects it into the payload shape. Fields come from that
// single row only, so the timestamp honestly describes every value shown.
func latestOfficialStats(exchange string, rows []store.FlowStatsSnapshot) *ExchangeFlowStats {
	for i := len(rows) - 1; i >= 0; i-- {
		r := &rows[i]
		if r.OpenInterest == nil && r.GlobalLSAccount == nil && r.TopLSAccount == nil &&
			r.TopLSPosition == nil && r.TakerLSRatio == nil {
			continue
		}
		return &ExchangeFlowStats{
			Exchange:        exchange,
			Provenance:      ProvenanceOfficial,
			Ts:              r.Ts,
			OpenInterest:    r.OpenInterest,
			OIValue:         r.OpenInterestValue,
			GlobalLSAccount: r.GlobalLSAccount,
			TopLSAccount:    r.TopLSAccount,
			TopLSPosition:   r.TopLSPosition,
			TakerLSRatio:    r.TakerLSRatio,
			TakerBuyVol:     r.TakerBuyVol,
			TakerSellVol:    r.TakerSellVol,
		}
	}
	return nil
}

// assembleOrderFlow reduces the stored per-bucket net flows into window
// sums (5m = newest bucket, 1h, 4h), the latest cumulative CVD level, and
// the CVD slope per hour across the window's CVD points. Returns nil when
// no computed bucket exists.
func assembleOrderFlow(rows []store.FlowStatsSnapshot) *OrderFlowData {
	var computed []store.FlowStatsSnapshot
	for _, r := range rows {
		if r.NetFlowQuote != nil {
			computed = append(computed, r)
		}
	}
	if len(computed) == 0 {
		return nil
	}
	latest := computed[len(computed)-1]
	latestTs := time.Unix(latest.Ts, 0).UTC()
	out := &OrderFlowData{
		Provenance:   ProvenanceComputed,
		NetFlowQuote: map[string]float64{"5m": *latest.NetFlowQuote},
		Ts:           latest.Ts,
	}
	for _, window := range []struct {
		label string
		dur   time.Duration
	}{{"1h", time.Hour}, {"4h", 4 * time.Hour}} {
		var sum float64
		var n int
		for _, r := range computed {
			ts := time.Unix(r.Ts, 0).UTC()
			if ts.After(latestTs.Add(-window.dur)) && !ts.After(latestTs) {
				sum += *r.NetFlowQuote
				n++
			}
		}
		if n > 0 {
			out.NetFlowQuote[window.label] = sum
		}
	}
	// Latest CVD level from rows carrying a CVD value; CVDSlopePerHour
	// accumulates per-bucket NetFlowQuote across the trailing contiguous
	// (300s-spaced) run requiring >= 6 buckets (30m), immune to DB CVDQuote
	// 0.0 gap-anchor resets.
	for i := len(computed) - 1; i >= 0; i-- {
		if computed[i].CVDQuote != nil {
			out.CVDQuote = computed[i].CVDQuote
			break
		}
	}
	runStart := len(computed) - 1
	for runStart > 0 && computed[runStart].Ts-computed[runStart-1].Ts == 300 {
		runStart--
	}
	run := computed[runStart:]
	if len(run) >= 6 {
		var netSum float64
		for _, r := range run {
			netSum += *r.NetFlowQuote
		}
		spanHours := float64(len(run)) * 300.0 / 3600.0
		slope := netSum / spanHours
		out.CVDSlopePerHour = &slope
	}
	return out
}

// latestSizeBuckets projects the newest row carrying aggTrade bucket
// fields into the payload shape.
func latestSizeBuckets(rows []store.FlowStatsSnapshot) *SizeBucketFlow {
	for i := len(rows) - 1; i >= 0; i-- {
		r := &rows[i]
		if r.BucketQuoteVolume == nil {
			continue
		}
		complete := false
		if r.BucketComplete != nil {
			complete = *r.BucketComplete
		}
		return &SizeBucketFlow{
			Provenance:    ProvenanceEstimate,
			Ts:            r.Ts,
			Complete:      complete,
			QuoteVolume:   r.BucketQuoteVolume,
			TakerBuyQuote: r.BucketTakerBuyQuote,
			NetSmall:      r.BucketNetSmall,
			NetMid:        r.BucketNetMid,
			NetLarge:      r.BucketNetLarge,
		}
	}
	return nil
}
