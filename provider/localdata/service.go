package localdata

import (
	"context"
	"fmt"
	"log"
	"nofx/market/binancegate"
	"nofx/notify"
	"nofx/store"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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

// hourlyArchiveStore is optionally implemented by *store.MarketDataStore for
// Phase 3 1-hour downsampled rollup archival prior to raw pruning (§5.3).
type hourlyArchiveStore interface {
	RollupAndPruneMarketData(now time.Time, rawRetention, archiveRetention time.Duration) (store.RollupStats, error)
}

// ServiceConfig controls the refresh loop.
type ServiceConfig struct {
	RefreshInterval time.Duration // snapshot cadence
	Retention       time.Duration // snapshot/pool/flow raw history kept in the DB
	Score           ScoreConfig
	// FlowStatsLimit bounds the Binance five-pack history per symbol per
	// cycle in pool mode (5m points; 12 = the last hour, re-fetched each cycle
	// so the dedupe upsert backfills any missed buckets).
	FlowStatsLimit int
	// KlineFlowLimit bounds the 5m klines reduced to taker net flow per
	// symbol per cycle (13 requested, the still-open candle is dropped).
	KlineFlowLimit int

	// FLOW-DECOUPLE options (all defaulting to baseline pool behavior when zero/unset).
	UniverseMode         FlowUniverseMode
	Universe             FlowUniverseConfig
	AlignSnapshotOI      bool
	HourlyArchiveEnabled bool
	ArchiveRetention     time.Duration
}

// DefaultServiceConfig is the shipped configuration: a 5-minute cadence
// (matching the board TTL the planning UI advertises), 14-day retention, and
// baseline AI500Pool mode.
var DefaultServiceConfig = ServiceConfig{
	RefreshInterval:      5 * time.Minute,
	Retention:            14 * 24 * time.Hour,
	Score:                DefaultScoreConfig,
	FlowStatsLimit:       12,
	KlineFlowLimit:       13,
	UniverseMode:         FlowUniverseModePool,
	Universe:             DefaultFlowUniverseConfig,
	AlignSnapshotOI:      false,
	HourlyArchiveEnabled: false,
	ArchiveRetention:     365 * 24 * time.Hour,
}

// ServiceConfigFromEnv loads ServiceConfig overrides from environment variables
// (§7.1). When all FLOW_* and MARKET_RETENTION_DAYS variables are unset, the
// returned configuration is identical to DefaultServiceConfig.
func ServiceConfigFromEnv() ServiceConfig {
	cfg := DefaultServiceConfig
	if v := os.Getenv("FLOW_UNIVERSE_MODE"); strings.TrimSpace(v) != "" {
		cfg.UniverseMode = ParseFlowUniverseMode(v)
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_ENTER_QV_USD")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			cfg.Universe.EnterQuoteVolume = f
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_EXIT_QV_USD")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			cfg.Universe.ExitQuoteVolume = f
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_MIN_TENURE_HOURS")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
			cfg.Universe.MinTenure = time.Duration(f * float64(time.Hour))
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_MIN_UNIVERSE")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.Universe.MinSize = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_MAX_UNIVERSE")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.Universe.MaxSize = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_SHARD_COUNT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			cfg.Universe.ShardCount = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_MAX_WARM_BACKFILLS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			cfg.Universe.MaxWarmBackfillsPerCycle = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_ALIGN_SNAPSHOT_OI")); v != "" {
		cfg.AlignSnapshotOI = strings.EqualFold(v, "true") || v == "1"
	}
	if v := strings.TrimSpace(os.Getenv("MARKET_RETENTION_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			cfg.Retention = time.Duration(n) * 24 * time.Hour
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_HOURLY_ARCHIVE_ENABLED")); v != "" {
		cfg.HourlyArchiveEnabled = strings.EqualFold(v, "true") || v == "1"
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_ARCHIVE_RETENTION_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			cfg.ArchiveRetention = time.Duration(n) * 24 * time.Hour
		}
	}
	return cfg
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

	// FLOW-DECOUPLE state (hysteresis universe, snapshot batch cache, WS flush
	// watermark, serialized SQLite writes, hourly archive watermark, telemetry).
	universeInitMu sync.Mutex
	universe       *FlowUniverseManager
	universeLoaded bool

	snapCacheMu       sync.RWMutex
	lastSnapshotBatch []SymbolSnapshot

	wsFlushMu       sync.Mutex
	lastWSBucketEnd time.Time

	storeWriteMu    sync.Mutex
	archiveMu       sync.Mutex
	lastArchiveHour int64

	telemetryMu  sync.Mutex
	telemetry    FlowTelemetrySummary
	lastGate418  int64
	lastGate429  int64
	cycleCounter atomic.Uint64
	nowFunc      func() time.Time // optional clock injection for boundary tests

	// P1-T10: consecutive refresh failure streaks (alert at >= 3).
	refreshFailStreak atomic.Int64
	flowFailStreak    atomic.Int64
}

func (s *Service) nowUTC() time.Time {
	if s != nil && s.nowFunc != nil {
		return s.nowFunc().UTC()
	}
	return time.Now().UTC()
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
	if cfg.ArchiveRetention <= 0 {
		cfg.ArchiveRetention = DefaultServiceConfig.ArchiveRetention
	}
	cfg.UniverseMode = ParseFlowUniverseMode(string(cfg.UniverseMode))
	f := NewFetcher()
	if cfg.AlignSnapshotOI {
		maxSize := cfg.Universe.MaxSize
		if maxSize <= 0 {
			maxSize = DefaultFlowUniverseConfig.MaxSize
		}
		f.SetOICandidateLimit(min(220, max(80, maxSize)))
	}
	if st != nil && defaultProvider != nil && defaultProvider.repo != nil {
		serviceInitializedForDefault.Store(true)
	}
	return &Service{
		store:     st,
		fetcher:   f,
		cfg:       cfg,
		okx:       NewOKXClient(),
		collector: NewAggTradeCollector(),
	}
}

type snapshotOIUpdater interface {
	UpdateSnapshotOI(capturedAt time.Time, rows []store.MarketSnapshot) error
}

// nextBoundaryTime aligns 5m cycles to wall-clock HH:MM:03 UTC boundaries so
// closed 5m klines and WS buckets are fetched right after bucket close without drift.
func nextBoundaryTime(now time.Time, interval time.Duration) time.Time {
	now = now.UTC()
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	if interval == 5*time.Minute {
		return now.Truncate(5*time.Minute).Add(5*time.Minute + 3*time.Second)
	}
	return now.Add(interval)
}

// Run refreshes immediately, then on every wall-clock HH:MM:03 boundary, until
// ctx is cancelled. The aggTrade collector runs alongside for the service's
// whole lifetime.
func (s *Service) Run(ctx context.Context) {
	activeBackgroundServices.Add(1)
	defer func() {
		if activeBackgroundServices.Add(-1) <= 0 {
			serviceInitializedForDefault.Store(false)
		}
	}()
	go s.collector.Run(ctx)
	s.runCycle(ctx)
	for {
		next := nextBoundaryTime(s.nowUTC(), s.cfg.RefreshInterval)
		wait := next.Sub(s.nowUTC())
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			log.Printf("📴 local market data service stopped")
			return
		case <-timer.C:
			s.runCycle(ctx)
		}
	}
}

// runCycle is one full refresh. In pool mode it runs RefreshOnce followed by
// RefreshFlowOnce for baseline equivalence. In shadow/decoupled mode it uses
// the two-lane commit: Lane 1 (fast bulk snapshots + WS drain + 5m klines)
// commits fresh prices/funding and [XX:55, HH:00) flow first, followed by
// Lane 2 (per-symbol openInterest + AI500 pool + sharded /futures/data/* + OKX).
func (s *Service) runCycle(ctx context.Context) {
	mode := ParseFlowUniverseMode(string(s.cfg.UniverseMode))
	if mode == FlowUniverseModeShadow || mode == FlowUniverseModeDecoupled {
		s.runTwoLaneCycle(ctx, mode)
		return
	}
	if err := s.RefreshOnce(ctx); err != nil {
		log.Printf("⚠️ local market data: refresh failed (board serves last good data): %v", err)
		s.noteRefreshResult(&s.refreshFailStreak, "localdata:refresh", "board refresh (RefreshOnce)", err)
	} else {
		s.refreshFailStreak.Store(0)
	}
	if err := s.RefreshFlowOnce(ctx); err != nil {
		log.Printf("⚠️ local flow stats: refresh failed (last good flow data keeps serving): %v", err)
		s.noteRefreshResult(&s.flowFailStreak, "localdata:refresh_flow", "flow refresh (RefreshFlowOnce)", err)
	} else {
		s.flowFailStreak.Store(0)
	}
}

func snapshotRowsFromBatch(batch []SymbolSnapshot) []store.MarketSnapshot {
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
	return rows
}

func (s *Service) setLastSnapshotBatch(batch []SymbolSnapshot) {
	cp := make([]SymbolSnapshot, len(batch))
	copy(cp, batch)
	s.snapCacheMu.Lock()
	s.lastSnapshotBatch = cp
	s.snapCacheMu.Unlock()
}

func (s *Service) runTwoLaneCycle(ctx context.Context, mode FlowUniverseMode) {
	// Lane 1A: Fast bulk snapshots (ticker/24hr + premiumIndex, no per-symbol OI).
	snapNow := s.nowUTC()
	var bulkBatch []SymbolSnapshot
	var boardErr error
	if err := s.fetcher.effectiveGate().CheckLocaldata(snapNow); err != nil {
		if binancegate.Is418(err) {
			s.fetcher.effectiveGate().LogSkipped418CycleOnce(s.cycleCounter.Load()+1, snapNow)
		}
		boardErr = err
	} else {
		batch, err := s.fetcher.FetchBulkUniverse(ctx, snapNow)
		if err != nil {
			boardErr = err
		} else if len(batch) == 0 {
			log.Printf("⚠️ local market data: empty universe from Binance public API; keeping previous board")
		} else {
			s.setLastSnapshotBatch(batch)
			rows := snapshotRowsFromBatch(batch)
			s.storeWriteMu.Lock()
			err = s.store.SaveSnapshots(rows)
			s.storeWriteMu.Unlock()
			if err != nil {
				boardErr = err
			} else {
				bulkBatch = batch
			}
		}
	}

	// Lane 1B: Flow Lane 1 (WS aggTrade Drain + 5m /fapi/v1/klines across active symbols).
	flowState, lane1Err := s.prepareAndRunFlowLane1(ctx, mode)

	// Lane 2A: Per-symbol /fapi/v1/openInterest + AI500 scoring/pool + pruning.
	if boardErr == nil && len(bulkBatch) > 0 {
		if err := s.finishSnapshotOIAndPool(ctx, snapNow, bulkBatch); err != nil {
			boardErr = err
		}
	}
	if boardErr != nil {
		log.Printf("⚠️ local market data: refresh failed (board serves last good data): %v", boardErr)
		s.noteRefreshResult(&s.refreshFailStreak, "localdata:refresh", "board refresh (two-lane)", boardErr)
	} else {
		s.refreshFailStreak.Store(0)
	}

	// Lane 2B: Sharded /futures/data/* + parallel OKX Rubik + telemetry.
	flowErr := lane1Err
	if flowState != nil {
		flowErr = s.runFlowLane2AndFinalize(ctx, flowState)
	}
	if flowErr != nil {
		log.Printf("⚠️ local flow stats: refresh failed (last good flow data keeps serving): %v", flowErr)
		s.noteRefreshResult(&s.flowFailStreak, "localdata:refresh_flow", "flow refresh (two-lane)", flowErr)
	} else {
		s.flowFailStreak.Store(0)
	}
}

func (s *Service) finishSnapshotOIAndPool(ctx context.Context, now time.Time, batch []SymbolSnapshot) error {
	if err := s.fetcher.PopulateOpenInterest(ctx, batch); err != nil {
		return err
	}
	s.setLastSnapshotBatch(batch)
	rows := snapshotRowsFromBatch(batch)
	if updater, ok := s.store.(snapshotOIUpdater); ok {
		s.storeWriteMu.Lock()
		err := updater.UpdateSnapshotOI(now, rows)
		s.storeWriteMu.Unlock()
		if err != nil {
			return err
		}
	}

	priceDelta1h, oiDelta1h := s.deriveHourDeltas(now, batch)
	scored := ScoreSnapshots(batch, priceDelta1h, oiDelta1h, s.cfg.Score)
	entries := s.buildPool(now, batch, scored)
	s.storeWriteMu.Lock()
	err := s.store.SavePool(entries)
	s.storeWriteMu.Unlock()
	if err != nil {
		return err
	}

	if s.cfg.HourlyArchiveEnabled {
		s.maybeRollupAndPrune(now)
	} else {
		s.storeWriteMu.Lock()
		pruneErr := s.store.PruneMarketData(now.Add(-s.cfg.Retention))
		s.storeWriteMu.Unlock()
		if pruneErr != nil {
			log.Printf("⚠️ local market data: prune failed: %v", pruneErr)
		}
	}
	log.Printf("✓ local market data: snapshot %d symbols, AI500 board %d coins", len(batch), len(entries))
	return nil
}

// localdataAlertThreshold is the consecutive-failure count at which a
// localdata refresh leg raises a Telegram system alert (P1-T10).
const localdataAlertThreshold = 3

// noteRefreshResult bumps a failure streak and, from the 3rd consecutive
// failure on, emits a deduplicated (15m) system alert.
func (s *Service) noteRefreshResult(streak *atomic.Int64, dedupKey, leg string, err error) {
	n := streak.Add(1)
	if n < localdataAlertThreshold {
		return
	}
	ev := notify.SystemAlert("localdata", notify.SeverityCritical,
		fmt.Sprintf("%s failed %d consecutive cycles (serving last good data)", leg, n), err.Error())
	notify.EmitDedup(dedupKey, notify.DefaultAlertCooldown, ev)
}

// RefreshOnce performs one full cycle: fetch a Binance public snapshot
// batch, persist it, derive ~1h deltas from history, score the universe,
// and persist the new AI500 pool with tenure carry-forward.
func (s *Service) RefreshOnce(ctx context.Context) error {
	now := s.nowUTC()
	if err := s.fetcher.effectiveGate().CheckLocaldata(now); err != nil {
		if binancegate.Is418(err) {
			s.fetcher.effectiveGate().LogSkipped418CycleOnce(s.cycleCounter.Load()+1, now)
		}
		return err
	}

	batch, err := s.fetcher.FetchUniverse(ctx, now)
	if err != nil {
		return err
	}
	if len(batch) == 0 {
		log.Printf("⚠️ local market data: empty universe from Binance public API; keeping previous board")
		return nil
	}

	s.snapCacheMu.Lock()
	s.lastSnapshotBatch = make([]SymbolSnapshot, len(batch))
	copy(s.lastSnapshotBatch, batch)
	s.snapCacheMu.Unlock()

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

	if s.cfg.HourlyArchiveEnabled {
		s.maybeRollupAndPrune(now)
	} else {
		if err := s.store.PruneMarketData(now.Add(-s.cfg.Retention)); err != nil {
			log.Printf("⚠️ local market data: prune failed: %v", err)
		}
	}

	log.Printf("✓ local market data: snapshot %d symbols, AI500 board %d coins", len(batch), len(entries))
	return nil
}

// maybeRollupAndPrune executes the Phase 3 hourly archive rollup + prune job
// at most once per UTC hour (§5.3), falling back to raw PruneMarketData if the
// underlying ServiceStore does not support hourly archives.
func (s *Service) maybeRollupAndPrune(now time.Time) {
	archStore, ok := s.store.(hourlyArchiveStore)
	if !ok {
		if err := s.store.PruneMarketData(now.Add(-s.cfg.Retention)); err != nil {
			log.Printf("⚠️ local market data: prune failed: %v", err)
		}
		return
	}
	curHour := now.UTC().Truncate(time.Hour).Unix()
	s.archiveMu.Lock()
	if curHour <= s.lastArchiveHour {
		s.archiveMu.Unlock()
		return
	}
	s.lastArchiveHour = curHour
	s.archiveMu.Unlock()

	s.storeWriteMu.Lock()
	stats, err := archStore.RollupAndPruneMarketData(now, s.cfg.Retention, s.cfg.ArchiveRetention)
	s.storeWriteMu.Unlock()
	if err != nil {
		log.Printf("⚠️ local market data: hourly archive rollup failed: %v", err)
		return
	}
	if stats.FlowHourlyUpserted > 0 || stats.MarketHourlyUpserted > 0 || stats.FlowRawDeleted > 0 {
		log.Printf("✓ local market data archive: rolled up %d flow hours (%d raw deleted), %d snapshot hours (%d raw deleted), %d archive pruned",
			stats.FlowHourlyUpserted, stats.FlowRawDeleted, stats.MarketHourlyUpserted, stats.MarketRawDeleted, stats.ArchivePruned)
	}
}

// deriveHourDeltas computes per-symbol ~1h price and OI change percentages
// against the stored batch nearest to (now - 1h). Missing history simply
// yields partial maps; the scorer renormalizes around gaps.
func (s *Service) deriveHourDeltas(now time.Time, batch []SymbolSnapshot) (pricePct, oiPct map[string]float64) {
	prev, err := s.store.SnapshotsNear(now.Add(-time.Hour))
	if err != nil || len(prev) == 0 {
		return nil, nil
	}
	age := now.Sub(batchTime(prev))
	if batchTime(prev).Equal(now) || age < 30*time.Minute || age > 90*time.Minute {
		// No genuinely older batch yet (cold start) or stale outage gap (>90m):
		// deltas would be noise or mislabeled as 1h.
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
