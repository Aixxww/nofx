package localdata

import (
	"time"

	"nofx/store"
)

// RouteLookbackWindow covers the 6-hour contract-OI lookback + 15-minute
// historical staleness margin needed across B1, B2 (6h OI), B3 (4h OI/flow),
// and B5 (4h OI/price + 1h flow).
const RouteLookbackWindow = 6*time.Hour + 20*time.Minute

// routeSnapshotRepository is optionally implemented by *store.MarketDataStore
// for strictly causal snapshot-as-of and historical batch reads.
type routeSnapshotRepository interface {
	SnapshotsAsOf(t time.Time, maxStale time.Duration) ([]store.MarketSnapshot, error)
	SnapshotsHistoryBatch(symbols []string, since, until time.Time) (map[string][]store.MarketSnapshot, error)
}

// RouteUniverseData bundles the causal current snapshot batch, historical
// snapshots for eligible symbols, and Binance flow_stats_snapshots needed to
// evaluate any multi-route BucketEvaluator with zero external HTTP calls.
type RouteUniverseData struct {
	EvalTime          time.Time
	EvalHour          time.Time
	LatestCapturedAt  time.Time
	Snapshots         []store.MarketSnapshot
	HistoryBySymbol   map[string][]store.MarketSnapshot
	FlowBySymbol      map[string][]store.FlowStatsSnapshot
}

// LoadRouteUniverseData reads strictly causal market_snapshots (CapturedAt <= evalTime)
// and batch-loads historical snapshots + Binance flow_stats_snapshots over
// [evalHour - lookback, evalTime] for symbols meeting minQuoteVolume.
func (p *Provider) LoadRouteUniverseData(evalTime time.Time, minQuoteVolume float64, maxSnapshotStaleness, lookback time.Duration) (*RouteUniverseData, error) {
	if evalTime.IsZero() {
		evalTime = time.Now().UTC()
	} else {
		evalTime = evalTime.UTC()
	}
	evalHour := evalTime.Truncate(time.Hour)
	if lookback <= 0 {
		lookback = RouteLookbackWindow
	}
	out := &RouteUniverseData{
		EvalTime:        evalTime,
		EvalHour:        evalHour,
		HistoryBySymbol: make(map[string][]store.MarketSnapshot),
		FlowBySymbol:    make(map[string][]store.FlowStatsSnapshot),
	}
	if p == nil || p.repo == nil {
		return out, nil
	}

	var snaps []store.MarketSnapshot
	var err error
	if causalRepo, ok := p.repo.(routeSnapshotRepository); ok {
		snaps, err = causalRepo.SnapshotsAsOf(evalTime, maxSnapshotStaleness)
		if err != nil {
			return nil, err
		}
	} else {
		rawSnaps, nErr := p.repo.SnapshotsNear(evalTime)
		if nErr != nil {
			return nil, nErr
		}
		// Strip any future batch returned by SnapshotsNear fallback.
		for i := range rawSnaps {
			if !rawSnaps[i].CapturedAt.After(evalTime) {
				if maxSnapshotStaleness <= 0 || evalTime.Sub(rawSnaps[i].CapturedAt) <= maxSnapshotStaleness {
					snaps = append(snaps, rawSnaps[i])
				}
			}
		}
	}

	out.Snapshots = snaps
	if len(snaps) == 0 {
		return out, nil
	}
	for i := range snaps {
		if snaps[i].CapturedAt.After(out.LatestCapturedAt) {
			out.LatestCapturedAt = snaps[i].CapturedAt
		}
	}

	eligibleSyms := make([]string, 0, len(snaps))
	seen := make(map[string]bool, len(snaps))
	for i := range snaps {
		s := &snaps[i]
		if s.LastPrice <= 0 || s.QuoteVolume < minQuoteVolume {
			continue
		}
		if maxSnapshotStaleness > 0 {
			age := evalTime.Sub(s.CapturedAt)
			if age < 0 || age > maxSnapshotStaleness {
				continue
			}
		}
		sym := NormalizeSymbol(s.Symbol)
		if sym != "" && !seen[sym] {
			seen[sym] = true
			eligibleSyms = append(eligibleSyms, sym)
		}
	}
	if len(eligibleSyms) == 0 {
		return out, nil
	}

	since := evalHour.Add(-lookback)
	if causalRepo, ok := p.repo.(routeSnapshotRepository); ok {
		hist, hErr := causalRepo.SnapshotsHistoryBatch(eligibleSyms, since, evalTime)
		if hErr != nil {
			return nil, hErr
		}
		for sym, rows := range hist {
			out.HistoryBySymbol[NormalizeSymbol(sym)] = rows
		}
	}

	// Load flow rows up to evalHour (closed buckets end <= evalHour).
	flowBatch, fErr := p.repo.FlowStatsWindowBatch("binance", eligibleSyms, since, evalHour)
	if fErr != nil {
		return nil, fErr
	}
	for sym, rows := range flowBatch {
		out.FlowBySymbol[NormalizeSymbol(sym)] = rows
	}
	return out, nil
}
