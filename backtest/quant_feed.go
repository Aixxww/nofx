package backtest

import (
	"math"
	"sort"
	"strings"
	"time"

	"nofx/kernel"
	"nofx/logger"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
)

// HistoricalSnapshotMaxStale bounds how old a market_snapshots batch may be
// relative to simulated bar timestamp simTime before causal quant enrichment
// treats the bar as uncovered.
const HistoricalSnapshotMaxStale = 15 * time.Minute

const historicalFlowLookback = 6 * time.Hour

// HistoricalQuantFeed provides strictly causal historical market_snapshots and
// closed flow_stats_snapshots bound to simulated bar timestamps — never reading
// wall-clock localdata.Default(). *store.MarketDataStore satisfies this interface.
type HistoricalQuantFeed interface {
	SnapshotsAsOf(t time.Time, maxStale time.Duration) ([]store.MarketSnapshot, error)
	FlowStatsWindowBatch(exchange string, symbols []string, since, until time.Time) (map[string][]store.FlowStatsSnapshot, error)
}

func filterCausalSnapshots(rows []store.MarketSnapshot, asOf time.Time, maxStale time.Duration) []store.MarketSnapshot {
	if len(rows) == 0 {
		return nil
	}
	out := make([]store.MarketSnapshot, 0, len(rows))
	for _, r := range rows {
		if r.CapturedAt.After(asOf) {
			continue
		}
		if maxStale > 0 && asOf.Sub(r.CapturedAt) > maxStale {
			continue
		}
		out = append(out, r)
	}
	return out
}

func filterClosedFlowBuckets(batch map[string][]store.FlowStatsSnapshot, asOf time.Time) map[string][]store.FlowStatsSnapshot {
	out := make(map[string][]store.FlowStatsSnapshot, len(batch))
	if len(batch) == 0 {
		return out
	}
	cutoffUnix := asOf.UTC().Unix()
	for sym, rows := range batch {
		norm := market.Normalize(sym)
		var closed []store.FlowStatsSnapshot
		for _, r := range rows {
			// Each FlowStatsSnapshot row represents a 5-minute bucket [Ts, Ts+300).
			// Enforce strict causality: only closed buckets (Ts + 300 <= simTime) qualify.
			if r.Ts+300 <= cutoffUnix {
				closed = append(closed, r)
			}
		}
		if len(closed) > 0 {
			out[norm] = closed
		}
	}
	return out
}

func snapshotMapBySymbol(rows []store.MarketSnapshot) map[string]*store.MarketSnapshot {
	idx := make(map[string]*store.MarketSnapshot, len(rows))
	for i := range rows {
		sym := market.Normalize(rows[i].Symbol)
		if sym != "" {
			idx[sym] = &rows[i]
		}
	}
	return idx
}

func snapshotBatchCapturedAt(rows []store.MarketSnapshot) time.Time {
	var latest time.Time
	for i := range rows {
		if rows[i].CapturedAt.After(latest) {
			latest = rows[i].CapturedAt
		}
	}
	return latest
}

func parseQuantDuration(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if strings.HasSuffix(s, "d") {
		if days, err := time.ParseDuration(strings.TrimSuffix(s, "d") + "h"); err == nil && days > 0 {
			return days * 24
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return time.Hour
}

func inferCoinSourceType(cs store.CoinSourceConfig) string {
	st := strings.TrimSpace(cs.SourceType)
	if st != "" {
		return st
	}
	if (cs.UseAI500 && cs.UseOITop) || (cs.UseAI500 && cs.UseOILow) || (cs.UseOITop && cs.UseOILow) {
		return "mixed"
	}
	if cs.UseAI500 {
		return "ai500"
	}
	if cs.UseOITop {
		return "oi_top"
	}
	if cs.UseOILow {
		return "oi_low"
	}
	if len(cs.StaticCoins) > 0 {
		return "static"
	}
	return ""
}

// RankHistoricalAI500Symbols ranks symbols from a causal MarketSnapshot batch
// by composite liquidity and 24h momentum, returning up to limit normalized symbols.
func RankHistoricalAI500Symbols(snaps []store.MarketSnapshot, limit int) []string {
	if len(snaps) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = 30
	}
	type scored struct {
		symbol string
		score  float64
		vol    float64
	}
	cands := make([]scored, 0, len(snaps))
	for i := range snaps {
		row := &snaps[i]
		sym := market.Normalize(row.Symbol)
		if sym == "" || !strings.HasSuffix(sym, "USDT") || row.LastPrice <= 0 || row.QuoteVolume <= 0 {
			continue
		}
		liqScore := math.Log10(math.Max(row.QuoteVolume, 1))
		momScore := math.Abs(row.PriceChangePct) * 0.1
		cands = append(cands, scored{
			symbol: sym,
			score:  liqScore + momScore,
			vol:    row.QuoteVolume,
		})
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		if cands[i].vol != cands[j].vol {
			return cands[i].vol > cands[j].vol
		}
		return cands[i].symbol < cands[j].symbol
	})
	if len(cands) > limit {
		cands = cands[:limit]
	}
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.symbol)
	}
	return out
}

func computeHistoricalOIRanking(cur, prev []store.MarketSnapshot, duration string, limit int) *localdata.OIRankingData {
	if len(cur) == 0 || len(prev) == 0 {
		return nil
	}
	if duration == "" {
		duration = "1h"
	}
	if limit <= 0 {
		limit = 20
	}
	curAt := snapshotBatchCapturedAt(cur)
	prevAt := snapshotBatchCapturedAt(prev)
	dur := parseQuantDuration(duration)
	if curAt.Sub(prevAt) < dur/2 {
		return nil
	}
	prevIdx := snapshotMapBySymbol(prev)
	var positions []localdata.OIPosition
	for i := range cur {
		row := &cur[i]
		sym := market.Normalize(row.Symbol)
		old, ok := prevIdx[sym]
		if !ok || row.OpenInterest == nil || old.OpenInterest == nil || *old.OpenInterest <= 0 {
			continue
		}
		delta := *row.OpenInterest - *old.OpenInterest
		pos := localdata.OIPosition{
			Symbol:         sym,
			Price:          row.LastPrice,
			CurrentOI:      *row.OpenInterest,
			OIDelta:        delta,
			OIDeltaPercent: delta / *old.OpenInterest * 100,
			OIDeltaValue:   delta * row.LastPrice,
		}
		if old.LastPrice > 0 {
			pos.PriceDeltaPercent = (row.LastPrice/old.LastPrice - 1) * 100
		}
		positions = append(positions, pos)
	}
	if len(positions) == 0 {
		return nil
	}
	res := &localdata.OIRankingData{
		TimeRange: duration,
		Duration:  duration,
		FetchedAt: curAt,
	}
	byDelta := make([]localdata.OIPosition, len(positions))
	copy(byDelta, positions)
	sort.Slice(byDelta, func(i, j int) bool {
		if byDelta[i].OIDeltaPercent != byDelta[j].OIDeltaPercent {
			return byDelta[i].OIDeltaPercent > byDelta[j].OIDeltaPercent
		}
		return byDelta[i].Symbol < byDelta[j].Symbol
	})
	for i := 0; i < len(byDelta) && i < limit; i++ {
		p := byDelta[i]
		p.Rank = i + 1
		res.TopPositions = append(res.TopPositions, p)
	}
	sort.Slice(byDelta, func(i, j int) bool {
		if byDelta[i].OIDeltaPercent != byDelta[j].OIDeltaPercent {
			return byDelta[i].OIDeltaPercent < byDelta[j].OIDeltaPercent
		}
		return byDelta[i].Symbol < byDelta[j].Symbol
	})
	for i := 0; i < len(byDelta) && i < limit; i++ {
		p := byDelta[i]
		p.Rank = i + 1
		res.LowPositions = append(res.LowPositions, p)
	}
	return res
}

// buildCausalCandidateCoins constructs the cycle's candidate coins strictly from
// r.cfg.Symbols (or causal SnapshotsAsOf(simTime, 15m) intersected with r.cfg.Symbols
// when dynamic coin selection is configured and HistoricalQuantFeed has coverage).
// It NEVER calls r.strategyEngine.GetCandidateCoins() or localdata.Default().
func (r *Runner) buildCausalCandidateCoins(simTime time.Time, excludedCoins []string) []kernel.CandidateCoin {
	excluded := make(map[string]bool, len(excludedCoins))
	for _, sym := range excludedCoins {
		excluded[market.Normalize(sym)] = true
	}

	allowedSet := make(map[string]bool, len(r.cfg.Symbols))
	allowedOrder := make([]string, 0, len(r.cfg.Symbols))
	for _, sym := range r.cfg.Symbols {
		norm := market.Normalize(sym)
		if norm == "" || excluded[norm] || allowedSet[norm] {
			continue
		}
		allowedSet[norm] = true
		allowedOrder = append(allowedOrder, norm)
	}

	if r.quantFeed != nil && !r.cfg.StaticKlineOnly && r.cfg.loadedStrategy != nil {
		cs := r.cfg.loadedStrategy.CoinSource
		sourceType := inferCoinSourceType(cs)
		isDynamic := sourceType == "ai500" || sourceType == "oi_top" || sourceType == "oi_low" ||
			(sourceType == "mixed" && (cs.UseAI500 || cs.UseOITop || cs.UseOILow))
		if isDynamic {
			rawSnaps, err := r.quantFeed.SnapshotsAsOf(simTime, HistoricalSnapshotMaxStale)
			snaps := filterCausalSnapshots(rawSnaps, simTime, HistoricalSnapshotMaxStale)
			if err == nil && len(snaps) > 0 {
				var dynamic []kernel.CandidateCoin
				seen := make(map[string]bool)
				addSym := func(sym, src string) {
					sym = market.Normalize(sym)
					if !allowedSet[sym] || seen[sym] {
						return
					}
					seen[sym] = true
					dynamic = append(dynamic, kernel.CandidateCoin{Symbol: sym, Sources: []string{src}})
				}

				if sourceType == "ai500" || (sourceType == "mixed" && cs.UseAI500) {
					for _, sym := range RankHistoricalAI500Symbols(snaps, cs.AI500Limit) {
						addSym(sym, "ai500")
					}
				}
				if sourceType == "oi_top" || sourceType == "oi_low" || (sourceType == "mixed" && (cs.UseOITop || cs.UseOILow)) {
					rawPrev, pErr := r.quantFeed.SnapshotsAsOf(simTime.Add(-time.Hour), HistoricalSnapshotMaxStale)
					prev := filterCausalSnapshots(rawPrev, simTime.Add(-time.Hour), HistoricalSnapshotMaxStale)
					if pErr == nil && len(prev) > 0 {
						oiRank := computeHistoricalOIRanking(snaps, prev, "1h", 50)
						if oiRank != nil {
							if sourceType == "oi_top" || (sourceType == "mixed" && cs.UseOITop) {
								limit := cs.OITopLimit
								if limit <= 0 {
									limit = 10
								}
								for i, p := range oiRank.TopPositions {
									if i >= limit {
										break
									}
									addSym(p.Symbol, "oi_top")
								}
							}
							if sourceType == "oi_low" || (sourceType == "mixed" && cs.UseOILow) {
								limit := cs.OILowLimit
								if limit <= 0 {
									limit = 10
								}
								for i, p := range oiRank.LowPositions {
									if i >= limit {
										break
									}
									addSym(p.Symbol, "oi_low")
								}
							}
						}
					}
				}
				if sourceType == "mixed" {
					for _, sym := range cs.StaticCoins {
						addSym(sym, "static")
					}
				}
				if len(dynamic) > 0 {
					return dynamic
				}
			}
		}
	}

	candidates := make([]kernel.CandidateCoin, 0, len(allowedOrder))
	for _, sym := range allowedOrder {
		candidates = append(candidates, kernel.CandidateCoin{
			Symbol:  sym,
			Sources: []string{"backtest"},
		})
	}
	return candidates
}

// populateCausalQuantContext enriches ctx exclusively from HistoricalQuantFeed
// anchored at simTime := time.UnixMilli(ts).UTC(). It always initializes a non-nil
// ctx.OITopDataMap so kernel.GetFullDecisionWithStrategy never falls back to its
// board provider, and fails closed (empty maps) when causal historical snapshots
// are absent.
func (r *Runner) populateCausalQuantContext(ctx *kernel.Context, simTime time.Time, strategyConfig *store.StrategyConfig, positions []kernel.PositionInfo) {
	if ctx == nil {
		return
	}
	ctx.OITopDataMap = make(map[string]*kernel.OITopData)

	if r.quantFeed == nil || r.cfg.StaticKlineOnly || strategyConfig == nil {
		return
	}

	ind := strategyConfig.Indicators
	if !ind.EnableQuantData && !ind.EnableOIRanking && !ind.EnablePriceRanking {
		return
	}

	rawCur, err := r.quantFeed.SnapshotsAsOf(simTime, HistoricalSnapshotMaxStale)
	cur := filterCausalSnapshots(rawCur, simTime, HistoricalSnapshotMaxStale)
	if err != nil || len(cur) == 0 {
		return
	}
	curAt := snapshotBatchCapturedAt(cur)
	curIdx := snapshotMapBySymbol(cur)

	lookbackCache := make(map[time.Duration][]store.MarketSnapshot)
	loadAsOf := func(d time.Duration) []store.MarketSnapshot {
		if cached, ok := lookbackCache[d]; ok {
			return cached
		}
		target := curAt.Add(-d)
		raw, lErr := r.quantFeed.SnapshotsAsOf(target, HistoricalSnapshotMaxStale)
		if lErr != nil {
			lookbackCache[d] = nil
			return nil
		}
		clean := filterCausalSnapshots(raw, target, HistoricalSnapshotMaxStale)
		lookbackCache[d] = clean
		return clean
	}

	if prev1h := loadAsOf(time.Hour); len(prev1h) > 0 {
		if oi1h := computeHistoricalOIRanking(cur, prev1h, "1h", 20); oi1h != nil {
			for _, pos := range oi1h.TopPositions {
				ctx.OITopDataMap[pos.Symbol] = &kernel.OITopData{
					Rank:              pos.Rank,
					OIDeltaPercent:    pos.OIDeltaPercent,
					OIDeltaValue:      pos.OIDeltaValue,
					PriceDeltaPercent: pos.PriceDeltaPercent,
				}
			}
		}
	}

	if ind.EnableQuantData {
		symbolSet := make(map[string]bool, len(r.cfg.Symbols)+len(positions))
		symbols := make([]string, 0, len(r.cfg.Symbols)+len(positions))
		for _, sym := range r.cfg.Symbols {
			norm := market.Normalize(sym)
			if norm != "" && !symbolSet[norm] {
				symbolSet[norm] = true
				symbols = append(symbols, norm)
			}
		}
		for _, pos := range positions {
			norm := market.Normalize(pos.Symbol)
			if norm != "" && !symbolSet[norm] {
				symbolSet[norm] = true
				symbols = append(symbols, norm)
			}
		}

		// Closed 5m flow buckets strictly ending <= simTime.
		var closedFlow map[string][]store.FlowStatsSnapshot
		if rawFlow, fErr := r.quantFeed.FlowStatsWindowBatch("binance", symbols, simTime.Add(-historicalFlowLookback), simTime); fErr == nil {
			closedFlow = filterClosedFlowBuckets(rawFlow, simTime)
		}

		prev1h := loadAsOf(time.Hour)
		prev4h := loadAsOf(4 * time.Hour)
		prev1hIdx := snapshotMapBySymbol(prev1h)
		prev4hIdx := snapshotMapBySymbol(prev4h)
		has1h := len(prev1h) > 0 && curAt.Sub(snapshotBatchCapturedAt(prev1h)) >= 30*time.Minute
		has4h := len(prev4h) > 0 && curAt.Sub(snapshotBatchCapturedAt(prev4h)) >= 2*time.Hour

		quantMap := make(map[string]*kernel.QuantData, len(symbols))
		for _, sym := range symbols {
			row, ok := curIdx[sym]
			if !ok || row.LastPrice <= 0 {
				continue
			}
			qd := &kernel.QuantData{
				Symbol:      sym,
				Price:       row.LastPrice,
				PriceChange: map[string]float64{"24h": row.PriceChangePct / 100},
			}
			if has1h {
				if old, ok := prev1hIdx[sym]; ok && old.LastPrice > 0 && !old.CapturedAt.Equal(row.CapturedAt) {
					qd.PriceChange["1h"] = row.LastPrice/old.LastPrice - 1
				}
			}
			if has4h {
				if old, ok := prev4hIdx[sym]; ok && old.LastPrice > 0 && !old.CapturedAt.Equal(row.CapturedAt) {
					qd.PriceChange["4h"] = row.LastPrice/old.LastPrice - 1
				}
			}

			var curOI *float64
			if row.OpenInterest != nil {
				curOI = row.OpenInterest
			} else if fRows := closedFlow[sym]; len(fRows) > 0 {
				// Causal fallback to closed flow_stats_snapshots OI within 25m of simTime.
				minTs := simTime.Add(-25 * time.Minute).Unix()
				for i := len(fRows) - 1; i >= 0; i-- {
					if fRows[i].Ts < minTs {
						break
					}
					if fRows[i].OpenInterest != nil && *fRows[i].OpenInterest > 0 {
						curOI = fRows[i].OpenInterest
						break
					}
				}
			}
			if curOI != nil {
				oiEntry := &kernel.OIData{CurrentOI: *curOI}
				if has1h {
					if old, ok := prev1hIdx[sym]; ok && old.OpenInterest != nil && *old.OpenInterest > 0 && !old.CapturedAt.Equal(row.CapturedAt) {
						delta := *curOI - *old.OpenInterest
						oiEntry.Delta = map[string]*kernel.OIDeltaData{
							"1h": {
								OIDelta:        delta,
								OIDeltaValue:   delta * row.LastPrice,
								OIDeltaPercent: delta / *old.OpenInterest * 100,
							},
						}
					}
				}
				qd.OI = map[string]*kernel.OIData{"binance": oiEntry}
			}
			quantMap[sym] = qd
		}
		if len(quantMap) > 0 {
			ctx.QuantDataMap = quantMap
			logger.Infof("📊 Backtest: loaded causal quant data for %d symbols as of %s", len(quantMap), simTime.Format(time.RFC3339))
		}
	}

	if ind.EnableOIRanking {
		durStr := ind.OIRankingDuration
		if durStr == "" {
			durStr = "1h"
		}
		limit := ind.OIRankingLimit
		if limit <= 0 {
			limit = 10
		}
		prev := loadAsOf(parseQuantDuration(durStr))
		if oiData := computeHistoricalOIRanking(cur, prev, durStr, limit); oiData != nil {
			ctx.OIRankingData = oiData
		}
	}

	if ind.EnablePriceRanking {
		durations := ind.PriceRankingDuration
		if durations == "" {
			durations = "1h"
		}
		limit := ind.PriceRankingLimit
		if limit <= 0 {
			limit = 10
		}
		prData := &localdata.PriceRankingData{
			FetchedAt: curAt,
			Durations: make(map[string]*localdata.PriceRankingDuration),
		}
		for _, rawDur := range strings.Split(durations, ",") {
			durStr := strings.TrimSpace(rawDur)
			if durStr == "" {
				continue
			}
			dur := parseQuantDuration(durStr)
			var items []localdata.PriceRankingItem
			if dur >= 24*time.Hour {
				prevIdx := snapshotMapBySymbol(loadAsOf(dur))
				for i := range cur {
					row := &cur[i]
					items = append(items, buildHistoricalPriceItem(row, row.PriceChangePct/100, prevIdx))
				}
			} else {
				prev := loadAsOf(dur)
				if len(prev) == 0 || curAt.Sub(snapshotBatchCapturedAt(prev)) < dur/2 {
					continue
				}
				prevIdx := snapshotMapBySymbol(prev)
				for i := range cur {
					row := &cur[i]
					sym := market.Normalize(row.Symbol)
					old, ok := prevIdx[sym]
					if !ok || old.LastPrice <= 0 {
						continue
					}
					items = append(items, buildHistoricalPriceItem(row, row.LastPrice/old.LastPrice-1, prevIdx))
				}
			}
			if len(items) == 0 {
				continue
			}
			ranking := &localdata.PriceRankingDuration{}
			sorted := make([]localdata.PriceRankingItem, len(items))
			copy(sorted, items)
			sort.Slice(sorted, func(i, j int) bool { return sorted[i].PriceDelta > sorted[j].PriceDelta })
			for i := 0; i < len(sorted) && i < limit; i++ {
				ranking.Top = append(ranking.Top, sorted[i])
			}
			sort.Slice(sorted, func(i, j int) bool { return sorted[i].PriceDelta < sorted[j].PriceDelta })
			for i := 0; i < len(sorted) && i < limit; i++ {
				ranking.Low = append(ranking.Low, sorted[i])
			}
			prData.Durations[durStr] = ranking
		}
		if len(prData.Durations) > 0 {
			ctx.PriceRankingData = prData
		}
	}
}

func buildHistoricalPriceItem(row *store.MarketSnapshot, deltaFraction float64, prevIdx map[string]*store.MarketSnapshot) localdata.PriceRankingItem {
	norm := market.Normalize(row.Symbol)
	item := localdata.PriceRankingItem{
		Pair:       norm,
		Symbol:     strings.TrimSuffix(norm, "USDT"),
		PriceDelta: deltaFraction,
		Price:      row.LastPrice,
	}
	if row.OpenInterestVal != nil {
		item.OI = *row.OpenInterestVal
	}
	if old, ok := prevIdx[norm]; ok && row.OpenInterest != nil && old.OpenInterest != nil {
		item.OIDelta = *row.OpenInterest - *old.OpenInterest
		item.OIDeltaValue = item.OIDelta * row.LastPrice
	}
	return item
}
