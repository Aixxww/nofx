package localdata

import (
	"math"
	"time"

	"nofx/store"
)

const (
	microSnapshotMaxStaleness = 30 * time.Minute
	microLSMaxStaleness       = 2 * time.Hour
	microFlowMaxStaleness     = 30 * time.Minute
	microMinBuckets1h         = 10 // >= 10 of 12 5m buckets
	microMinBuckets4h         = 36 // >= 36 of 48 5m buckets
)

// CoinMicrostructure bundles locally stored snapshot and 5m flow-statistics
// measurements for one symbol with zero external HTTP calls. Nil pointer fields
// indicate unavailable or stale measurements (never fabricated zeros).
type CoinMicrostructure struct {
	Symbol          string
	QuoteVolume24h  *float64
	OIValueUSD      *float64
	LSDivergence    *float64 // top_ls_position - global_ls_account
	TakerBuyRatio1h *float64 // trailing 1h bucket_taker_buy_quote / bucket_quote_volume
	NetFlow1hUSD    *float64 // trailing 1h net_flow_quote sum
	NetFlow4hUSD    *float64 // trailing 4h net_flow_quote sum
	CLV24h          *float64 // 24h range location (Last - Low) / (High - Low) in [0, 1]
	Mom24hPct       *float64 // 24h price change percentage (already x100, e.g. 5.0 = +5.0%)
	High24h         *float64 // 24h high price from snapshot
	Low24h          *float64 // 24h low price from snapshot
}

// NewProviderWithClock constructs a standalone Provider with an injected clock
// (for deterministic cross-package tests).
func NewProviderWithClock(repo Repository, nowFunc func() time.Time) *Provider {
	return &Provider{repo: repo, nowFunc: nowFunc}
}

// GetMicrostructureBatch loads local snapshot + Binance flow-statistics
// microstructure metrics for symbols in a constant number of DB queries.
func (p *Provider) GetMicrostructureBatch(symbols []string) map[string]CoinMicrostructure {
	out := make(map[string]CoinMicrostructure, len(symbols))
	if p == nil || p.repo == nil || len(symbols) == 0 {
		return out
	}

	normSyms := make([]string, 0, len(symbols))
	seen := make(map[string]bool, len(symbols))
	for _, raw := range symbols {
		if raw == "" {
			continue
		}
		sym := NormalizeSymbol(raw)
		if sym == "" || seen[sym] {
			continue
		}
		seen[sym] = true
		normSyms = append(normSyms, sym)
	}
	if len(normSyms) == 0 {
		return out
	}

	now := p.nowUTC()

	if latest, err := p.repo.LatestSnapshots(); err == nil && len(latest) > 0 {
		bySym := make(map[string]*store.MarketSnapshot, len(latest))
		for i := range latest {
			bySym[NormalizeSymbol(latest[i].Symbol)] = &latest[i]
		}
		for _, sym := range normSyms {
			snap, ok := bySym[sym]
			if !ok || snap == nil {
				continue
			}
			if !snap.CapturedAt.IsZero() {
				age := now.Sub(snap.CapturedAt.UTC())
				if age > microSnapshotMaxStaleness {
					continue
				}
			}
			item := out[sym]
			item.Symbol = sym
			if snap.QuoteVolume > 0 && !math.IsNaN(snap.QuoteVolume) && !math.IsInf(snap.QuoteVolume, 0) {
				qv := snap.QuoteVolume
				item.QuoteVolume24h = &qv
			}
			if snap.LastPrice > 0 && !math.IsNaN(snap.PriceChangePct) && !math.IsInf(snap.PriceChangePct, 0) {
				mom := snap.PriceChangePct
				item.Mom24hPct = &mom
			}
			if snap.HighPrice > 0 && snap.LowPrice > 0 && snap.HighPrice > snap.LowPrice &&
				!math.IsNaN(snap.HighPrice) && !math.IsInf(snap.HighPrice, 0) &&
				!math.IsNaN(snap.LowPrice) && !math.IsInf(snap.LowPrice, 0) {
				hi := snap.HighPrice
				lo := snap.LowPrice
				item.High24h = &hi
				item.Low24h = &lo
				if clv, okCLV := snapshotCLV(SymbolSnapshot{
					LastPrice: snap.LastPrice,
					HighPrice: snap.HighPrice,
					LowPrice:  snap.LowPrice,
				}); okCLV && !math.IsNaN(clv) && !math.IsInf(clv, 0) {
					c := clv
					item.CLV24h = &c
				}
			}
			if snap.OpenInterestVal != nil && *snap.OpenInterestVal > 0 && !math.IsNaN(*snap.OpenInterestVal) && !math.IsInf(*snap.OpenInterestVal, 0) {
				oiv := *snap.OpenInterestVal
				item.OIValueUSD = &oiv
			} else if snap.OpenInterest != nil && *snap.OpenInterest > 0 && snap.LastPrice > 0 {
				oiv := (*snap.OpenInterest) * snap.LastPrice
				if !math.IsNaN(oiv) && !math.IsInf(oiv, 0) && oiv > 0 {
					item.OIValueUSD = &oiv
				}
			}
			out[sym] = item
		}
	}

	flowBatch, err := p.repo.FlowStatsWindowBatch("binance", normSyms, now.Add(-flowLookback), now.Add(time.Minute))
	if err != nil {
		return out
	}

	for _, sym := range normSyms {
		rows := flowBatch[sym]
		if len(rows) == 0 {
			continue
		}
		item := out[sym]
		item.Symbol = sym

		// 1. Latest official Top-vs-Global LS divergence (staleness <= 2h).
		for i := len(rows) - 1; i >= 0; i-- {
			r := &rows[i]
			if r.TopLSPosition == nil || r.GlobalLSAccount == nil {
				continue
			}
			if r.Ts > 0 && now.Sub(time.Unix(r.Ts, 0).UTC()) > microLSMaxStaleness {
				break
			}
			div := *r.TopLSPosition - *r.GlobalLSAccount
			if !math.IsNaN(div) && !math.IsInf(div, 0) {
				item.LSDivergence = &div
			}
			break
		}

		// 2. OI value USD fallback from official flow row when snapshot lacked it.
		if item.OIValueUSD == nil {
			for i := len(rows) - 1; i >= 0; i-- {
				r := &rows[i]
				if r.OpenInterestValue == nil || *r.OpenInterestValue <= 0 {
					continue
				}
				if r.Ts > 0 && now.Sub(time.Unix(r.Ts, 0).UTC()) > microLSMaxStaleness {
					break
				}
				oiv := *r.OpenInterestValue
				if !math.IsNaN(oiv) && !math.IsInf(oiv, 0) {
					item.OIValueUSD = &oiv
				}
				break
			}
		}

		// 3. Computed 1h (>=10/12 buckets) and 4h (>=36/48 buckets) net flow sums.
		var computed []store.FlowStatsSnapshot
		for _, r := range rows {
			if r.NetFlowQuote != nil && !math.IsNaN(*r.NetFlowQuote) && !math.IsInf(*r.NetFlowQuote, 0) {
				computed = append(computed, r)
			}
		}
		if len(computed) > 0 {
			latestTs := time.Unix(computed[len(computed)-1].Ts, 0).UTC()
			if now.Sub(latestTs) <= microFlowMaxStaleness {
				var sum1h, sum4h float64
				var n1h, n4h int
				cut1h := latestTs.Add(-time.Hour)
				cut4h := latestTs.Add(-4 * time.Hour)
				for _, r := range computed {
					ts := time.Unix(r.Ts, 0).UTC()
					if ts.After(latestTs) {
						continue
					}
					if ts.After(cut1h) {
						sum1h += *r.NetFlowQuote
						n1h++
					}
					if ts.After(cut4h) {
						sum4h += *r.NetFlowQuote
						n4h++
					}
				}
				if n1h >= microMinBuckets1h {
					v1 := sum1h
					item.NetFlow1hUSD = &v1
				}
				if n4h >= microMinBuckets4h {
					v4 := sum4h
					item.NetFlow4hUSD = &v4
				}
			}
		}

		// 4. Fallback 1h taker buy ratio from 5m bucket quote volumes (>=10/12 buckets).
		var bktRows []store.FlowStatsSnapshot
		for _, r := range rows {
			if r.BucketQuoteVolume != nil && r.BucketTakerBuyQuote != nil &&
				*r.BucketQuoteVolume >= 0 && *r.BucketTakerBuyQuote >= 0 &&
				!math.IsNaN(*r.BucketQuoteVolume) && !math.IsNaN(*r.BucketTakerBuyQuote) {
				bktRows = append(bktRows, r)
			}
		}
		if len(bktRows) > 0 {
			latestBktTs := time.Unix(bktRows[len(bktRows)-1].Ts, 0).UTC()
			if now.Sub(latestBktTs) <= microFlowMaxStaleness {
				var sumQV, sumTBQ float64
				var cnt int
				cut1h := latestBktTs.Add(-time.Hour)
				for _, r := range bktRows {
					ts := time.Unix(r.Ts, 0).UTC()
					if ts.After(cut1h) && !ts.After(latestBktTs) {
						sumQV += *r.BucketQuoteVolume
						sumTBQ += *r.BucketTakerBuyQuote
						cnt++
					}
				}
				if cnt >= microMinBuckets1h && sumQV > 0 && sumTBQ <= sumQV {
					tbr := sumTBQ / sumQV
					item.TakerBuyRatio1h = &tbr
				}
			}
		}

		out[sym] = item
	}

	return out
}
