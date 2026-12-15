package localdata

import (
	"time"

	"nofx/store"
)

// H1FlowLookback covers the 4-hour 5m net_flow_quote window (t-4h, t] and the
// 2-hour LS staleness window [t-2h, t] required by the P47 H1 selector.
const H1FlowLookback = 4 * time.Hour

// H1UniverseData bundles the latest persisted market snapshots and bounded
// 4-hour Binance flow_stats_snapshots buckets needed to evaluate P47 H1 at
// evalTime. All reads hit existing local database tables via p.repo with zero
// external API calls.
type H1UniverseData struct {
	EvalTime     time.Time
	Snapshots    []store.MarketSnapshot
	FlowBySymbol map[string][]store.FlowStatsSnapshot
}

// LoadH1UniverseData reads strictly causal market_snapshots as-of evalHour
// (`CapturedAt <= evalHour` within maxSnapshotStaleness) and batch-loads closed
// `[H-4h, H)` Binance flow_stats_snapshots (`[evalHour-4h, evalHour-5m]`) for
// symbols meeting minQuoteVolume and maxSnapshotStaleness.
func (p *Provider) LoadH1UniverseData(evalTime time.Time, minQuoteVolume float64, maxSnapshotStaleness time.Duration) (*H1UniverseData, error) {
	if evalTime.IsZero() {
		evalTime = time.Now().UTC()
	} else {
		evalTime = evalTime.UTC()
	}
	evalHour := evalTime.Truncate(time.Hour)
	out := &H1UniverseData{
		EvalTime:     evalTime,
		FlowBySymbol: make(map[string][]store.FlowStatsSnapshot),
	}
	if p == nil || p.repo == nil {
		return out, nil
	}

	var snaps []store.MarketSnapshot
	var err error
	if causalRepo, ok := p.repo.(routeSnapshotRepository); ok {
		snaps, err = causalRepo.SnapshotsAsOf(evalHour, maxSnapshotStaleness)
		if err != nil {
			return nil, err
		}
	} else {
		rawSnaps, nErr := p.repo.SnapshotsNear(evalHour)
		if nErr != nil {
			return nil, nErr
		}
		for i := range rawSnaps {
			if !rawSnaps[i].CapturedAt.After(evalHour) {
				if maxSnapshotStaleness <= 0 || evalHour.Sub(rawSnaps[i].CapturedAt) <= maxSnapshotStaleness {
					snaps = append(snaps, rawSnaps[i])
				}
			}
		}
	}
	out.Snapshots = snaps
	if len(snaps) == 0 {
		return out, nil
	}

	eligibleSyms := make([]string, 0, len(snaps))
	seen := make(map[string]bool, len(snaps))
	for i := range snaps {
		s := &snaps[i]
		if s.LastPrice <= 0 || s.QuoteVolume < minQuoteVolume {
			continue
		}
		if maxSnapshotStaleness > 0 {
			age := evalHour.Sub(s.CapturedAt)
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

	since := evalHour.Add(-H1FlowLookback)
	until := evalHour.Add(-5 * time.Minute)
	batch, err := p.repo.FlowStatsWindowBatch("binance", eligibleSyms, since, until)
	if err != nil {
		return nil, err
	}
	if batch != nil {
		out.FlowBySymbol = batch
	}
	return out, nil
}
