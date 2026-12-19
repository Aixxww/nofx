package localdata

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"nofx/store"
)

// Repository is the read surface the Provider needs from the store.
// *store.MarketDataStore satisfies it.
type Repository interface {
	LatestSnapshots() ([]store.MarketSnapshot, error)
	SnapshotsNear(t time.Time) ([]store.MarketSnapshot, error)
	LatestPool() ([]store.AI500PoolEntry, error)
	FlowStatsSince(exchange, symbol string, since time.Time) ([]store.FlowStatsSnapshot, error)
	FlowStatsWindowBatch(exchange string, symbols []string, since, until time.Time) (map[string][]store.FlowStatsSnapshot, error)
}

// Provider serves the local AI500 board, OI/price rankings and per-coin
// quant data from persisted Binance public snapshots. It replaces the
// deleted upstream client at the same call sites with the same shapes.
// All reads are database reads of the last good snapshot: a failed refresh
// never propagates here, the previous batch simply keeps serving.
type Provider struct {
	repo    Repository
	nowFunc func() time.Time
}

func (p *Provider) nowUTC() time.Time {
	if p != nil && p.nowFunc != nil {
		return p.nowFunc().UTC()
	}
	return time.Now().UTC()
}

var defaultProvider = &Provider{}

// Init wires the shared Provider to the store. Called once from main after
// the database is initialized; without it, Default serves empty results
// (the same "no data" degradation callers already handle).
func Init(repo Repository) {
	defaultProvider = &Provider{repo: repo}
}

// Default returns the shared Provider.
func Default() *Provider {
	return defaultProvider
}

// NewProvider builds a standalone Provider over a Repository (tests).
func NewProvider(repo Repository) *Provider {
	return &Provider{repo: repo}
}

// ---------------------------------------------------------------------------
// AI500 board
// ---------------------------------------------------------------------------

// GetAI500List returns the current local AI500 board. An empty board is a
// normal condition (cold start, or nothing passes the liquidity floor),
// not an error.
func (p *Provider) GetAI500List() ([]CoinData, error) {
	if p.repo == nil {
		return []CoinData{}, nil
	}
	entries, err := p.repo.LatestPool()
	if err != nil {
		return nil, err
	}
	coins := make([]CoinData, 0, len(entries))
	for _, e := range entries {
		coins = append(coins, CoinData{
			Pair:            e.Symbol,
			Score:           e.Score,
			StartTime:       e.StartTime,
			StartPrice:      e.StartPrice,
			LastScore:       e.LastScore,
			MaxScore:        e.MaxScore,
			MaxPrice:        e.MaxPrice,
			IncreasePercent: e.IncreasePct,
			IsAvailable:     true,
		})
	}
	return coins, nil
}

// PoolComputedAt reports when the current board was computed.
func (p *Provider) PoolComputedAt() (time.Time, bool) {
	if p.repo == nil {
		return time.Time{}, false
	}
	entries, err := p.repo.LatestPool()
	if err != nil || len(entries) == 0 {
		return time.Time{}, false
	}
	return entries[0].ComputedAt, true
}

// GetTopRatedCoins retrieves top N coin symbols by score (descending).
func (p *Provider) GetTopRatedCoins(limit int) ([]string, error) {
	coins, err := p.GetAI500List()
	if err != nil {
		return nil, err
	}
	sorted := make([]CoinData, len(coins))
	copy(sorted, coins)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Score > sorted[j].Score })
	if limit > 0 && len(sorted) > limit {
		sorted = sorted[:limit]
	}
	symbols := make([]string, 0, len(sorted))
	for _, c := range sorted {
		if c.IsAvailable {
			symbols = append(symbols, NormalizeSymbol(c.Pair))
		}
	}
	return symbols, nil
}

// GetAvailableCoins retrieves all board coin symbols.
func (p *Provider) GetAvailableCoins() ([]string, error) {
	coins, err := p.GetAI500List()
	if err != nil {
		return nil, err
	}
	symbols := make([]string, 0, len(coins))
	for _, c := range coins {
		if c.IsAvailable {
			symbols = append(symbols, NormalizeSymbol(c.Pair))
		}
	}
	return symbols, nil
}

// ---------------------------------------------------------------------------
// Snapshot helpers
// ---------------------------------------------------------------------------

func snapshotIndex(rows []store.MarketSnapshot) map[string]*store.MarketSnapshot {
	idx := make(map[string]*store.MarketSnapshot, len(rows))
	for i := range rows {
		idx[rows[i].Symbol] = &rows[i]
	}
	return idx
}

func batchTime(rows []store.MarketSnapshot) time.Time {
	if len(rows) == 0 {
		return time.Time{}
	}
	return rows[0].CapturedAt
}

// parseDuration accepts the ranking duration strings the strategy config
// uses ("1h", "4h", "24h", "2d", ...). Defaults to 1h when unparsable.
func parseDuration(s string) time.Duration {
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, "d") {
		if days, err := time.ParseDuration(strings.TrimSuffix(s, "d") + "h"); err == nil {
			return days * 24
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return time.Hour
}

// ---------------------------------------------------------------------------
// OI ranking
// ---------------------------------------------------------------------------

// GetOIRanking computes the OI change ranking for a duration from snapshot
// history: the latest batch versus the batch nearest to (now - duration).
// Only OI-sampled symbols (top candidates by volume) can appear.
func (p *Provider) GetOIRanking(duration string, limit int) (*OIRankingData, error) {
	if duration == "" {
		duration = "1h"
	}
	if limit <= 0 {
		limit = 20
	}
	if p.repo == nil {
		return nil, ErrNoSnapshot
	}
	latest, err := p.repo.LatestSnapshots()
	if err != nil {
		return nil, err
	}
	if len(latest) == 0 {
		return nil, ErrNoSnapshot
	}
	latestAt := batchTime(latest)
	dur := parseDuration(duration)
	prev, err := p.repo.SnapshotsNear(latestAt.Add(-dur))
	if err != nil {
		return nil, err
	}
	// Refuse to label a much younger comparison or a stale outage gap as a
	// full-window delta: the comparison batch must fall within [0.5*dur, 1.5*dur].
	age := latestAt.Sub(batchTime(prev))
	if len(prev) == 0 || age < dur/2 || age > dur+dur/2 {
		return nil, ErrNoSnapshot
	}
	prevIdx := snapshotIndex(prev)

	var positions []OIPosition
	for i := range latest {
		cur := &latest[i]
		old, ok := prevIdx[cur.Symbol]
		if !ok || cur.OpenInterest == nil || old.OpenInterest == nil || *old.OpenInterest <= 0 {
			continue
		}
		delta := *cur.OpenInterest - *old.OpenInterest
		pos := OIPosition{
			Symbol:         cur.Symbol,
			Price:          cur.LastPrice,
			CurrentOI:      *cur.OpenInterest,
			OIDelta:        delta,
			OIDeltaPercent: delta / *old.OpenInterest * 100,
			OIDeltaValue:   delta * cur.LastPrice,
		}
		if old.LastPrice > 0 {
			pos.PriceDeltaPercent = (cur.LastPrice/old.LastPrice - 1) * 100
		}
		positions = append(positions, pos)
	}
	if len(positions) == 0 {
		return nil, ErrNoSnapshot
	}

	result := &OIRankingData{
		TimeRange: duration,
		Duration:  duration,
		FetchedAt: latestAt,
	}
	byDelta := make([]OIPosition, len(positions))
	copy(byDelta, positions)
	sort.Slice(byDelta, func(i, j int) bool { return byDelta[i].OIDeltaPercent > byDelta[j].OIDeltaPercent })
	for i := range byDelta {
		if i >= limit {
			break
		}
		pos := byDelta[i]
		pos.Rank = i + 1
		result.TopPositions = append(result.TopPositions, pos)
	}
	sort.Slice(byDelta, func(i, j int) bool { return byDelta[i].OIDeltaPercent < byDelta[j].OIDeltaPercent })
	for i := range byDelta {
		if i >= limit {
			break
		}
		pos := byDelta[i]
		pos.Rank = i + 1
		result.LowPositions = append(result.LowPositions, pos)
	}
	return result, nil
}

// GetOITopPositions retrieves top OI increase positions (1h window)
func (p *Provider) GetOITopPositions() ([]OIPosition, error) {
	data, err := p.GetOIRanking("1h", 20)
	if err != nil {
		return nil, err
	}
	return data.TopPositions, nil
}

// GetOILowPositions retrieves OI decrease positions (1h window)
func (p *Provider) GetOILowPositions() ([]OIPosition, error) {
	data, err := p.GetOIRanking("1h", 20)
	if err != nil {
		return nil, err
	}
	return data.LowPositions, nil
}

// GetOITopSymbols retrieves OI top coin symbol list
func (p *Provider) GetOITopSymbols() ([]string, error) {
	positions, err := p.GetOITopPositions()
	if err != nil {
		return nil, err
	}
	symbols := make([]string, 0, len(positions))
	for _, pos := range positions {
		symbols = append(symbols, NormalizeSymbol(pos.Symbol))
	}
	return symbols, nil
}

// GetOILowSymbols retrieves OI low coin symbol list
func (p *Provider) GetOILowSymbols() ([]string, error) {
	positions, err := p.GetOILowPositions()
	if err != nil {
		return nil, err
	}
	symbols := make([]string, 0, len(positions))
	for _, pos := range positions {
		symbols = append(symbols, NormalizeSymbol(pos.Symbol))
	}
	return symbols, nil
}

// ---------------------------------------------------------------------------
// NetFlow ranking — no public data source (see package doc)
// ---------------------------------------------------------------------------

// GetNetFlowRanking always fails with ErrNetFlowUnavailable: Binance public
// endpoints do not publish institution/personal fund flow. Callers treat
// the error as "no data", exactly as they did when the upstream transport
// was removed in P2.
func (p *Provider) GetNetFlowRanking(duration string, limit int) (*NetFlowRankingData, error) {
	return nil, ErrNetFlowUnavailable
}

// ---------------------------------------------------------------------------
// Price ranking
// ---------------------------------------------------------------------------

// GetPriceRanking computes gainers/losers per duration. The 24h window
// comes straight from the ticker batch; shorter windows are derived from
// snapshot price history and appear once enough history exists.
func (p *Provider) GetPriceRanking(durations string, limit int) (*PriceRankingData, error) {
	if durations == "" {
		durations = "1h"
	}
	if limit <= 0 {
		limit = 10
	}
	result := &PriceRankingData{Durations: make(map[string]*PriceRankingDuration)}
	if p.repo == nil {
		return result, nil
	}
	latest, err := p.repo.LatestSnapshots()
	if err != nil {
		return nil, err
	}
	if len(latest) == 0 {
		return result, nil
	}
	latestAt := batchTime(latest)
	result.FetchedAt = latestAt

	for _, durStr := range strings.Split(durations, ",") {
		durStr = strings.TrimSpace(durStr)
		if durStr == "" {
			continue
		}
		dur := parseDuration(durStr)
		var items []PriceRankingItem
		if dur >= 24*time.Hour {
			// The ticker batch already carries the 24h change; OI deltas
			// still come from the ~24h-old batch when one exists.
			oiPrevIdx := map[string]*store.MarketSnapshot{}
			if prev, err := p.repo.SnapshotsNear(latestAt.Add(-dur)); err == nil && len(prev) > 0 && !batchTime(prev).Equal(latestAt) {
				oiPrevIdx = snapshotIndex(prev)
			}
			for i := range latest {
				row := &latest[i]
				items = append(items, priceItem(row, row.PriceChangePct/100, oiPrevIdx))
			}
		} else {
			prev, err := p.repo.SnapshotsNear(latestAt.Add(-dur))
			if err != nil {
				return nil, err
			}
			age := latestAt.Sub(batchTime(prev))
			if len(prev) == 0 || age < dur/2 || age > dur+dur/2 {
				continue // not enough history or stale outage gap for this window
			}
			prevIdx := snapshotIndex(prev)
			for i := range latest {
				row := &latest[i]
				old, ok := prevIdx[row.Symbol]
				if !ok || old.LastPrice <= 0 {
					continue
				}
				items = append(items, priceItem(row, row.LastPrice/old.LastPrice-1, prevIdx))
			}
		}
		if len(items) == 0 {
			continue
		}
		ranking := &PriceRankingDuration{}
		sorted := make([]PriceRankingItem, len(items))
		copy(sorted, items)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].PriceDelta > sorted[j].PriceDelta })
		for i := range sorted {
			if i >= limit {
				break
			}
			ranking.Top = append(ranking.Top, sorted[i])
		}
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].PriceDelta < sorted[j].PriceDelta })
		for i := range sorted {
			if i >= limit {
				break
			}
			ranking.Low = append(ranking.Low, sorted[i])
		}
		result.Durations[durStr] = ranking
	}
	return result, nil
}

// priceItem builds one ranking row; prevIdx (the comparison batch) supplies
// OI deltas when both batches sampled the symbol.
func priceItem(row *store.MarketSnapshot, deltaFraction float64, prevIdx map[string]*store.MarketSnapshot) PriceRankingItem {
	item := PriceRankingItem{
		Pair:       row.Symbol,
		Symbol:     strings.TrimSuffix(row.Symbol, "USDT"),
		PriceDelta: deltaFraction,
		Price:      row.LastPrice,
	}
	if row.OpenInterestVal != nil {
		item.OI = *row.OpenInterestVal
	}
	if old, ok := prevIdx[row.Symbol]; ok && row.OpenInterest != nil && old.OpenInterest != nil {
		item.OIDelta = *row.OpenInterest - *old.OpenInterest
		item.OIDeltaValue = item.OIDelta * row.LastPrice
	}
	return item
}

// ---------------------------------------------------------------------------
// Per-coin quant data
// ---------------------------------------------------------------------------

type quantWindowBatch struct {
	label string
	dur   time.Duration
	idx   map[string]*store.MarketSnapshot
}

func buildQuantDataFromBatches(pair, include string, row *store.MarketSnapshot, windows []quantWindowBatch, flow *CoinFlowData) *QuantData {
	data := &QuantData{
		Symbol:      pair,
		Price:       row.LastPrice,
		PriceChange: map[string]float64{"24h": row.PriceChangePct / 100},
		Flow:        flow,
	}
	includeOI := strings.Contains(include, "oi")
	for _, w := range windows {
		if w.idx == nil {
			continue
		}
		old, ok := w.idx[pair]
		if !ok {
			continue
		}
		if old.LastPrice > 0 && !old.CapturedAt.Equal(row.CapturedAt) {
			data.PriceChange[w.label] = row.LastPrice/old.LastPrice - 1
		}
		if includeOI && row.OpenInterest != nil {
			if data.OI == nil {
				data.OI = map[string]*OIData{"binance": {CurrentOI: *row.OpenInterest}}
			}
			if old.OpenInterest != nil && *old.OpenInterest > 0 && w.label == "1h" && !old.CapturedAt.Equal(row.CapturedAt) {
				delta := *row.OpenInterest - *old.OpenInterest
				data.OI["binance"].Delta = map[string]*OIDeltaData{
					"1h": {
						OIDelta:        delta,
						OIDeltaValue:   delta * row.LastPrice,
						OIDeltaPercent: delta / *old.OpenInterest * 100,
					},
				}
			}
		}
	}
	if len(data.PriceChange) == 0 {
		data.PriceChange = nil
	}
	return data
}

func validComparisonWindowIndex(latestAt time.Time, dur time.Duration, prev []store.MarketSnapshot) map[string]*store.MarketSnapshot {
	if len(prev) == 0 {
		return nil
	}
	age := latestAt.Sub(batchTime(prev))
	if age < dur/2 || age > dur+dur/2 {
		return nil
	}
	return snapshotIndex(prev)
}

// GetCoinData serves one symbol's quant data from the latest snapshot:
// last price, 24h (and, once history exists, 1h/4h) price change, and
// Binance open interest with a ~1h delta. Netflow is never populated —
// it has no public source (see package doc).
func (p *Provider) GetCoinData(symbol string, include string) (*QuantData, error) {
	if symbol == "" {
		return nil, fmt.Errorf("symbol is required")
	}
	if include == "" {
		include = "oi,price"
	}
	if p.repo == nil {
		return nil, ErrNoSnapshot
	}
	pair := NormalizeSymbol(symbol)
	latest, err := p.repo.LatestSnapshots()
	if err != nil {
		return nil, err
	}
	row, ok := snapshotIndex(latest)[pair]
	if !ok {
		return nil, fmt.Errorf("%w: %s not in latest snapshot", ErrNoSnapshot, pair)
	}

	// P11 flow section: additive and best-effort — a flow read failure or
	// an empty flow archive leaves Flow nil, exactly the pre-P11 shape.
	var flow *CoinFlowData
	if f, err := p.GetCoinFlow(pair); err == nil && f != nil {
		flow = f
	}
	latestAt := batchTime(latest)
	windows := []quantWindowBatch{
		{label: "1h", dur: time.Hour},
		{label: "4h", dur: 4 * time.Hour},
	}
	for i := range windows {
		prev, err := p.repo.SnapshotsNear(latestAt.Add(-windows[i].dur))
		if err != nil {
			return nil, err
		}
		windows[i].idx = validComparisonWindowIndex(latestAt, windows[i].dur, prev)
	}
	return buildQuantDataFromBatches(pair, include, row, windows, flow), nil
}

// GetCoinDataBatch retrieves quant data for multiple coins in a constant
// number of repository queries (LatestSnapshots, SnapshotsNear(-1h),
// SnapshotsNear(-4h), and FlowStatsWindowBatch).
func (p *Provider) GetCoinDataBatch(symbols []string, include string) map[string]*QuantData {
	result := make(map[string]*QuantData)
	if len(symbols) == 0 || p == nil || p.repo == nil {
		return result
	}
	if include == "" {
		include = "oi,price"
	}
	latest, err := p.repo.LatestSnapshots()
	if err != nil || len(latest) == 0 {
		return result
	}
	latestIdx := snapshotIndex(latest)
	latestAt := batchTime(latest)

	presentPairs := make([]string, 0, len(symbols))
	seen := make(map[string]bool, len(symbols))
	for _, sym := range symbols {
		if sym == "" {
			continue
		}
		pair := NormalizeSymbol(sym)
		if seen[pair] {
			continue
		}
		seen[pair] = true
		if _, ok := latestIdx[pair]; ok {
			presentPairs = append(presentPairs, pair)
		}
	}
	if len(presentPairs) == 0 {
		return result
	}

	windows := []quantWindowBatch{
		{label: "1h", dur: time.Hour},
		{label: "4h", dur: 4 * time.Hour},
	}
	for i := range windows {
		prev, err := p.repo.SnapshotsNear(latestAt.Add(-windows[i].dur))
		if err != nil {
			return result
		}
		windows[i].idx = validComparisonWindowIndex(latestAt, windows[i].dur, prev)
	}

	now := p.nowUTC()
	since := now.Add(-flowLookback)
	until := now.Add(time.Minute)
	binanceFlow, binErr := p.repo.FlowStatsWindowBatch("binance", presentPairs, since, until)
	okxFlow, okxErr := p.repo.FlowStatsWindowBatch("okx", presentPairs, since, until)

	for _, pair := range presentPairs {
		var flow *CoinFlowData
		if binErr == nil && okxErr == nil {
			f := &CoinFlowData{Symbol: pair}
			bRows := binanceFlow[pair]
			if stats := latestOfficialStats("binance", bRows); stats != nil {
				f.Official = append(f.Official, *stats)
			}
			f.OrderFlow = assembleOrderFlow(bRows)
			f.SizeBuckets = latestSizeBuckets(bRows)
			if stats := latestOfficialStats("okx", okxFlow[pair]); stats != nil {
				f.Official = append(f.Official, *stats)
			}
			flow = f
		}
		result[pair] = buildQuantDataFromBatches(pair, include, latestIdx[pair], windows, flow)
	}
	return result
}
