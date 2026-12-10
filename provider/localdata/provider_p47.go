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

// LoadH1UniverseData reads the snapshot batch nearest to (at or before)
// evalTime and batch-loads Binance flow_stats_snapshots in [evalTime-4h, evalTime]
// for symbols meeting minQuoteVolume and maxSnapshotStaleness.
func (p *Provider) LoadH1UniverseData(evalTime time.Time, minQuoteVolume float64, maxSnapshotStaleness time.Duration) (*H1UniverseData, error) {
	if evalTime.IsZero() {
		evalTime = time.Now().UTC()
	} else {
		evalTime = evalTime.UTC()
	}
	out := &H1UniverseData{
		EvalTime:     evalTime,
		FlowBySymbol: make(map[string][]store.FlowStatsSnapshot),
	}
	if p == nil || p.repo == nil {
		return out, nil
	}

	snaps, err := p.repo.SnapshotsNear(evalTime)
	if err != nil {
		return nil, err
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
			age := evalTime.Sub(s.CapturedAt)
			if age < 0 || age > maxSnapshotStaleness {
				continue
			}
		}
		sym := NormalizeSymbol(s.Symbol)
		if !seen[sym] {
			seen[sym] = true
			eligibleSyms = append(eligibleSyms, sym)
		}
	}
	if len(eligibleSyms) == 0 {
		return out, nil
	}

	since := evalTime.Add(-H1FlowLookback)
	batch, err := p.repo.FlowStatsWindowBatch("binance", eligibleSyms, since, evalTime)
	if err != nil {
		return nil, err
	}
	if batch != nil {
		out.FlowBySymbol = batch
	}
	return out, nil
}
