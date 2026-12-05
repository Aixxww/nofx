package localdata

import (
	"context"
	"log"
	"time"

	"nofx/store"
)

// ServiceStore is the persistence surface the refresh service needs.
// *store.MarketDataStore satisfies it.
type ServiceStore interface {
	SaveSnapshots(rows []store.MarketSnapshot) error
	LatestSnapshots() ([]store.MarketSnapshot, error)
	SnapshotsNear(t time.Time) ([]store.MarketSnapshot, error)
	LatestPool() ([]store.AI500PoolEntry, error)
	SavePool(entries []store.AI500PoolEntry) error
	PruneMarketData(before time.Time) error
	SaveFlowStats(rows []store.FlowStatsSnapshot, updateColumns []string) error
	FlowCVDAnchor(exchange, symbol string, before time.Time) (float64, bool, error)
}

// ServiceConfig controls the refresh loop.
type ServiceConfig struct {
	RefreshInterval time.Duration // snapshot cadence
	Retention       time.Duration // snapshot/pool history kept in the DB
	Score           ScoreConfig
	// FlowStatsLimit bounds the Binance five-pack history per symbol per
	// cycle (5m points; 12 = the last hour, re-fetched each cycle so the
	// dedupe upsert backfills any missed buckets).
	FlowStatsLimit int
	// KlineFlowLimit bounds the 5m klines reduced to taker net flow per
	// symbol per cycle (13 requested, the still-open candle is dropped).
	KlineFlowLimit int
}

// DefaultServiceConfig is the shipped configuration: a 5-minute cadence
// (matching the board TTL the planning UI advertises) and 7-day retention.
var DefaultServiceConfig = ServiceConfig{
	RefreshInterval: 5 * time.Minute,
	Retention:       7 * 24 * time.Hour,
	Score:           DefaultScoreConfig,
	FlowStatsLimit:  12,
	KlineFlowLimit:  13,
}

// Service keeps the local market snapshots and the AI500 pool fresh. It is
// started from main like the other background loops and stops on context
// cancellation. A failed refresh only logs: reads keep serving the last
// good snapshot, so the engine never sees a fetch failure.
type Service struct {
	store   ServiceStore
	fetcher *Fetcher
	cfg     ServiceConfig

	// P11 flow stack: OKX second leg + aggTrade bucket collector. Both
	// are auxiliary — their failures never fail a refresh cycle.
	okx       *OKXClient
	collector *AggTradeCollector

	// lastPool carries board tenure state (start/max) between computations;
	// seeded from the store on the first refresh after a restart.
	lastPool map[string]*store.AI500PoolEntry
}

// NewService builds a Service over the given store.
func NewService(st ServiceStore, cfg ServiceConfig) *Service {
	if cfg.RefreshInterval <= 0 {
		cfg.RefreshInterval = DefaultServiceConfig.RefreshInterval
	}
	if cfg.Retention <= 0 {
		cfg.Retention = DefaultServiceConfig.Retention
	}
	if cfg.FlowStatsLimit <= 0 {
		cfg.FlowStatsLimit = DefaultServiceConfig.FlowStatsLimit
	}
	if cfg.KlineFlowLimit <= 0 {
		cfg.KlineFlowLimit = DefaultServiceConfig.KlineFlowLimit
	}
	return &Service{
		store:     st,
		fetcher:   NewFetcher(),
		cfg:       cfg,
		okx:       NewOKXClient(),
		collector: NewAggTradeCollector(),
	}
}

// Run refreshes immediately, then on every tick, until ctx is cancelled.
// The aggTrade collector runs alongside for the service's whole lifetime;
// each cycle is the P6 snapshot refresh followed by the P11 flow leg.
func (s *Service) Run(ctx context.Context) {
	go s.collector.Run(ctx)
	s.runCycle(ctx)
	ticker := time.NewTicker(s.cfg.RefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("📴 local market data service stopped")
			return
		case <-ticker.C:
			s.runCycle(ctx)
		}
	}
}

// runCycle is one full refresh: board first (it defines the pool the flow
// leg then covers), flow leg second; each logs its own failures and never
// blocks the other beyond sharing the cycle.
func (s *Service) runCycle(ctx context.Context) {
	if err := s.RefreshOnce(ctx); err != nil {
		log.Printf("⚠️ local market data: refresh failed (board serves last good data): %v", err)
	}
	if err := s.RefreshFlowOnce(ctx); err != nil {
		log.Printf("⚠️ local flow stats: refresh failed (last good flow data keeps serving): %v", err)
	}
}

// RefreshOnce performs one full cycle: fetch a Binance public snapshot
// batch, persist it, derive ~1h deltas from history, score the universe,
// and persist the new AI500 pool with tenure carry-forward.
func (s *Service) RefreshOnce(ctx context.Context) error {
	now := time.Now().UTC()

	batch, err := s.fetcher.FetchUniverse(ctx, now)
	if err != nil {
		return err
	}
	if len(batch) == 0 {
		log.Printf("⚠️ local market data: empty universe from Binance public API; keeping previous board")
		return nil
	}

	// Derive ~1h deltas from the batch nearest to one hour ago (read before
	// saving the new batch so "near" cannot resolve to the new batch).
	priceDelta1h, oiDelta1h := s.deriveHourDeltas(now, batch)

	rows := make([]store.MarketSnapshot, len(batch))
	for i, snap := range batch {
		rows[i] = store.MarketSnapshot{
			CapturedAt:      snap.CapturedAt,
			Symbol:          snap.Symbol,
			LastPrice:       snap.LastPrice,
			PriceChangePct:  snap.PriceChangePct,
			QuoteVolume:     snap.QuoteVolume,
			Volume:          snap.Volume,
			HighPrice:       snap.HighPrice,
			LowPrice:        snap.LowPrice,
			MarkPrice:       snap.MarkPrice,
			FundingRate:     snap.FundingRate,
			OpenInterest:    snap.OpenInterest,
			OpenInterestVal: snap.OpenInterestVal,
		}
	}
	if err := s.store.SaveSnapshots(rows); err != nil {
		return err
	}

	scored := ScoreSnapshots(batch, priceDelta1h, oiDelta1h, s.cfg.Score)
	entries := s.buildPool(now, batch, scored)
	if err := s.store.SavePool(entries); err != nil {
		return err
	}

	if err := s.store.PruneMarketData(now.Add(-s.cfg.Retention)); err != nil {
		log.Printf("⚠️ local market data: prune failed: %v", err)
	}

	log.Printf("✓ local market data: snapshot %d symbols, AI500 board %d coins", len(batch), len(entries))
	return nil
}

// deriveHourDeltas computes per-symbol ~1h price and OI change percentages
// against the stored batch nearest to (now - 1h). Missing history simply
// yields partial maps; the scorer renormalizes around gaps.
func (s *Service) deriveHourDeltas(now time.Time, batch []SymbolSnapshot) (pricePct, oiPct map[string]float64) {
	prev, err := s.store.SnapshotsNear(now.Add(-time.Hour))
	if err != nil || len(prev) == 0 {
		return nil, nil
	}
	if batchTime(prev).Equal(now) || time.Since(batchTime(prev)) < 30*time.Minute {
		// No genuinely older batch yet (cold start): deltas would be noise.
		return nil, nil
	}
	prevIdx := snapshotIndex(prev)
	pricePct = make(map[string]float64)
	oiPct = make(map[string]float64)
	for _, snap := range batch {
		old, ok := prevIdx[snap.Symbol]
		if !ok {
			continue
		}
		if old.LastPrice > 0 {
			pricePct[snap.Symbol] = (snap.LastPrice/old.LastPrice - 1) * 100
		}
		if snap.OpenInterest != nil && old.OpenInterest != nil && *old.OpenInterest > 0 {
			oiPct[snap.Symbol] = (*snap.OpenInterest - *old.OpenInterest) / *old.OpenInterest * 100
		}
	}
	return pricePct, oiPct
}

// buildPool converts scoring output into persisted pool entries, carrying
// Start*/Max*/LastScore forward for symbols that stay on the board.
func (s *Service) buildPool(now time.Time, batch []SymbolSnapshot, scored []ScoredCoin) []store.AI500PoolEntry {
	if s.lastPool == nil {
		s.lastPool = make(map[string]*store.AI500PoolEntry)
		if prev, err := s.store.LatestPool(); err == nil {
			for i := range prev {
				s.lastPool[prev[i].Symbol] = &prev[i]
			}
		}
	}
	priceBySymbol := make(map[string]float64, len(batch))
	for _, snap := range batch {
		priceBySymbol[snap.Symbol] = snap.LastPrice
	}

	entries := make([]store.AI500PoolEntry, 0, len(scored))
	nextPool := make(map[string]*store.AI500PoolEntry, len(scored))
	for i, coin := range scored {
		price := priceBySymbol[coin.Symbol]
		entry := store.AI500PoolEntry{
			ComputedAt: now,
			Symbol:     coin.Symbol,
			Rank:       i + 1,
			Score:      coin.Score,
			LastPrice:  price,
		}
		if prev, ok := s.lastPool[coin.Symbol]; ok {
			entry.StartTime = prev.StartTime
			entry.StartPrice = prev.StartPrice
			entry.LastScore = prev.Score
			entry.MaxScore = max(prev.MaxScore, coin.Score)
			entry.MaxPrice = max(prev.MaxPrice, price)
		} else {
			entry.StartTime = now.Unix()
			entry.StartPrice = price
			entry.LastScore = coin.Score
			entry.MaxScore = coin.Score
			entry.MaxPrice = price
		}
		if entry.StartPrice > 0 {
			entry.IncreasePct = (price/entry.StartPrice - 1) * 100
		}
		entries = append(entries, entry)
		cp := entry
		nextPool[coin.Symbol] = &cp
	}
	s.lastPool = nextPool
	return entries
}
