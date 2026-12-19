package store

import (
	"fmt"
	"time"

	"gorm.io/gorm"
)

// MarketDataStore persists locally-fetched Binance public market snapshots
// and the AI500 pool computed from them (P6). The upstream NofxOS data API
// is gone; these tables are the local replacement's source of truth, in the
// same database as every other store table.
type MarketDataStore struct {
	db *gorm.DB
}

// MarketSnapshot is one symbol's row in one snapshot batch. A batch is the
// set of rows sharing one CapturedAt timestamp, taken from Binance USD-M
// futures public endpoints (ticker/24hr + premiumIndex for every USDT
// perpetual, open interest for the top candidates only).
type MarketSnapshot struct {
	ID              int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	CapturedAt      time.Time `gorm:"not null;index:idx_market_snapshot_time,sort:desc;index:idx_market_snapshot_symbol_time,priority:2" json:"captured_at"`
	Symbol          string    `gorm:"not null;index:idx_market_snapshot_symbol_time,priority:1" json:"symbol"` // e.g. BTCUSDT
	LastPrice       float64   `gorm:"not null;default:0" json:"last_price"`
	PriceChangePct  float64   `gorm:"not null;default:0" json:"price_change_pct"` // 24h change, already x100 (5.0 = 5%)
	QuoteVolume     float64   `gorm:"not null;default:0" json:"quote_volume"`     // 24h quote-asset (USDT) volume
	Volume          float64   `gorm:"not null;default:0" json:"volume"`           // 24h base-asset volume
	HighPrice       float64   `gorm:"not null;default:0" json:"high_price"`       // 24h high
	LowPrice        float64   `gorm:"not null;default:0" json:"low_price"`        // 24h low
	MarkPrice       float64   `gorm:"not null;default:0" json:"mark_price"`
	FundingRate     float64   `gorm:"not null;default:0" json:"funding_rate"`              // last funding rate (decimal)
	OpenInterest    *float64  `gorm:"column:open_interest" json:"open_interest,omitempty"` // base units; nil when not sampled
	OpenInterestVal *float64  `gorm:"column:open_interest_value" json:"open_interest_value,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

func (MarketSnapshot) TableName() string { return "market_snapshots" }

// AI500PoolEntry is one symbol's row in one computed AI500 pool. A pool
// computation is the set of rows sharing one ComputedAt timestamp. Start*
// and Max* fields track the symbol's continuous tenure on the board,
// mirroring the shape the deleted upstream AI500 feed provided.
type AI500PoolEntry struct {
	ID          int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	ComputedAt  time.Time `gorm:"not null;index:idx_ai500_pool_time,sort:desc" json:"computed_at"`
	Symbol      string    `gorm:"not null;index" json:"symbol"`    // e.g. BTCUSDT
	Rank        int       `gorm:"not null;default:0" json:"rank"`  // 1-based, by score descending
	Score       float64   `gorm:"not null;default:0" json:"score"` // local composite score, 0-100
	LastScore   float64   `gorm:"not null;default:0" json:"last_score"`
	MaxScore    float64   `gorm:"not null;default:0" json:"max_score"`
	StartTime   int64     `gorm:"not null;default:0" json:"start_time"` // Unix seconds: when the symbol (re)joined the board
	StartPrice  float64   `gorm:"not null;default:0" json:"start_price"`
	LastPrice   float64   `gorm:"not null;default:0" json:"last_price"`
	MaxPrice    float64   `gorm:"not null;default:0" json:"max_price"`
	IncreasePct float64   `gorm:"not null;default:0" json:"increase_pct"` // price change since StartTime, already x100
	CreatedAt   time.Time `json:"created_at"`
}

func (AI500PoolEntry) TableName() string { return "ai500_pool_entries" }

// NewMarketDataStore creates a new MarketDataStore
func NewMarketDataStore(db *gorm.DB) *MarketDataStore {
	return &MarketDataStore{db: db}
}

// sqliteIndexCol captures one row of SQLite PRAGMA index_info('<index>').
type sqliteIndexCol struct {
	Seqno int    `gorm:"column:seqno"`
	Cid   int    `gorm:"column:cid"`
	Name  string `gorm:"column:name"`
}

func sqliteIndexColumns(db *gorm.DB, indexName string) ([]sqliteIndexCol, error) {
	var cols []sqliteIndexCol
	if err := db.Raw(fmt.Sprintf("PRAGMA index_info('%s')", indexName)).Scan(&cols).Error; err != nil {
		return nil, err
	}
	return cols, nil
}

// InitTables initializes market snapshot tables, repairs legacy inverted
// market_snapshots composite index order on SQLite, and maintains fast,
// idempotent index hygiene on flow_stats_snapshots (§5.1).
func (s *MarketDataStore) InitTables() error {
	if err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS system_config (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)
	`).Error; err != nil {
		return fmt.Errorf("failed to ensure system_config table: %w", err)
	}

	// For PostgreSQL with existing tables, skip AutoMigrate for the P6
	// tables — but the P11 flow table is additive and AutoMigrate is
	// idempotent, so it always runs.
	if s.db.Dialector.Name() == "postgres" {
		var tableExists int64
		s.db.Raw(`SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'market_snapshots'`).Scan(&tableExists)
		if tableExists > 0 {
			if err := s.db.AutoMigrate(&FlowStatsSnapshot{}); err != nil {
				return err
			}
			return s.ensureFlowStatsIndexes()
		}
	}
	if err := s.db.AutoMigrate(&MarketSnapshot{}, &AI500PoolEntry{}, &FlowStatsSnapshot{}); err != nil {
		return err
	}
	if err := s.ensureMarketSnapshotIndexes(); err != nil {
		return err
	}
	return s.ensureFlowStatsIndexes()
}

func (s *MarketDataStore) initTables() error {
	return s.InitTables()
}

// ensureMarketSnapshotIndexes repairs the legacy inverted composite index
// idx_market_snapshot_symbol_time (captured_at, symbol) -> (symbol, captured_at)
// on SQLite and drops any redundant idx_market_snapshots_captured_at duplicate.
func (s *MarketDataStore) ensureMarketSnapshotIndexes() error {
	if s.db.Dialector.Name() == "sqlite" {
		cols, err := sqliteIndexColumns(s.db, "idx_market_snapshot_symbol_time")
		if err != nil {
			return fmt.Errorf("inspect idx_market_snapshot_symbol_time: %w", err)
		}
		needRebuild := false
		for _, c := range cols {
			if c.Seqno == 0 && c.Name == "captured_at" {
				needRebuild = true
				break
			}
		}
		if !needRebuild && len(cols) > 0 && (len(cols) < 2 || cols[0].Name != "symbol" || cols[1].Name != "captured_at") {
			needRebuild = true
		}
		if needRebuild {
			if err := s.db.Exec(`DROP INDEX IF EXISTS idx_market_snapshot_symbol_time`).Error; err != nil {
				return fmt.Errorf("drop inverted index idx_market_snapshot_symbol_time: %w", err)
			}
		}
		if err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_market_snapshot_symbol_time ON market_snapshots(symbol, captured_at)`).Error; err != nil {
			return fmt.Errorf("ensure index idx_market_snapshot_symbol_time: %w", err)
		}
	}
	if err := s.db.Exec(`DROP INDEX IF EXISTS idx_market_snapshots_captured_at`).Error; err != nil {
		return fmt.Errorf("drop redundant index idx_market_snapshots_captured_at: %w", err)
	}
	return nil
}

// ensureFlowStatsIndexes drops the redundant duplicate composite index
// idx_flow_stats_symbol_time (identical to uniqueIndex idx_flow_stats_unique)
// and ensures idx_flow_stats_ts exists on (ts) so PruneMarketData uses an
// index range delete instead of a full table scan (§5.1). Both statements are
// metadata/single-int64-column operations (<100ms once on 230k rows, 0ms no-op thereafter).
func (s *MarketDataStore) ensureFlowStatsIndexes() error {
	if err := s.db.Exec(`DROP INDEX IF EXISTS idx_flow_stats_symbol_time`).Error; err != nil {
		return fmt.Errorf("drop redundant index idx_flow_stats_symbol_time: %w", err)
	}
	if err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_flow_stats_ts ON flow_stats_snapshots (ts)`).Error; err != nil {
		return fmt.Errorf("ensure index idx_flow_stats_ts: %w", err)
	}
	return nil
}

// GetSystemConfig retrieves a system_config value by key ("" when absent).
func (s *MarketDataStore) GetSystemConfig(key string) (string, error) {
	var value string
	result := s.db.Raw("SELECT value FROM system_config WHERE key = ?", key).Scan(&value)
	if result.Error != nil {
		if result.Error == gorm.ErrRecordNotFound {
			return "", nil
		}
		return "", result.Error
	}
	if result.RowsAffected == 0 {
		return "", nil
	}
	return value, nil
}

// SetSystemConfig upserts a system_config value by key.
func (s *MarketDataStore) SetSystemConfig(key, value string) error {
	return s.db.Exec(`
		INSERT INTO system_config (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value).Error
}

// SaveSnapshots persists one snapshot batch (all rows share CapturedAt).
func (s *MarketDataStore) SaveSnapshots(rows []MarketSnapshot) error {
	if len(rows) == 0 {
		return nil
	}
	if err := s.db.CreateInBatches(rows, 200).Error; err != nil {
		return fmt.Errorf("failed to save market snapshots: %w", err)
	}
	return nil
}

// UpdateSnapshotOI updates open_interest and open_interest_value in place on
// an existing snapshot batch committed by Lane 1 of the two-lane scheduler.
func (s *MarketDataStore) UpdateSnapshotOI(capturedAt time.Time, rows []MarketSnapshot) error {
	if len(rows) == 0 {
		return nil
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		for _, r := range rows {
			if r.OpenInterest == nil {
				continue
			}
			if err := tx.Model(&MarketSnapshot{}).
				Where("captured_at = ? AND symbol = ?", capturedAt, r.Symbol).
				Updates(map[string]interface{}{
					"open_interest":       r.OpenInterest,
					"open_interest_value": r.OpenInterestVal,
				}).Error; err != nil {
				return fmt.Errorf("failed to update snapshot OI for %s: %w", r.Symbol, err)
			}
		}
		return nil
	})
}

// LatestSnapshots returns every row of the most recent snapshot batch.
func (s *MarketDataStore) LatestSnapshots() ([]MarketSnapshot, error) {
	var probe MarketSnapshot
	err := s.db.Order("captured_at DESC").Limit(1).First(&probe).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find latest snapshot batch: %w", err)
	}
	return s.snapshotsAt(probe.CapturedAt)
}

// SnapshotsNear returns the batch with the greatest CapturedAt at or before
// t; if no batch exists at or before t, it returns the earliest batch.
// Returns nil when no snapshots exist at all.
func (s *MarketDataStore) SnapshotsNear(t time.Time) ([]MarketSnapshot, error) {
	var probe MarketSnapshot
	err := s.db.Where("captured_at <= ?", t).Order("captured_at DESC").Limit(1).First(&probe).Error
	if err == gorm.ErrRecordNotFound {
		err = s.db.Order("captured_at ASC").Limit(1).First(&probe).Error
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find snapshot batch near %v: %w", t, err)
	}
	return s.snapshotsAt(probe.CapturedAt)
}

// SnapshotsAsOf returns the newest snapshot batch with CapturedAt <= t (and
// CapturedAt >= t - maxStale when maxStale > 0). Unlike SnapshotsNear, it
// NEVER falls back to a future batch (captured_at > t), enforcing strict
// zero-lookahead causality for multi-route bucket evaluation (§5.1, §7.5).
func (s *MarketDataStore) SnapshotsAsOf(t time.Time, maxStale time.Duration) ([]MarketSnapshot, error) {
	q := s.db.Where("captured_at <= ?", t)
	if maxStale > 0 {
		q = q.Where("captured_at >= ?", t.Add(-maxStale))
	}
	var probe MarketSnapshot
	err := q.Order("captured_at DESC").Limit(1).First(&probe).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find causal snapshot batch as of %v: %w", t, err)
	}
	return s.snapshotsAt(probe.CapturedAt)
}

// SnapshotsHistoryBatch loads market_snapshots across multiple symbols within
// the closed interval [since, until] (since <= captured_at <= until), grouped
// by symbol and ordered oldest-first for 4h/6h historical OI & price lookups.
func (s *MarketDataStore) SnapshotsHistoryBatch(symbols []string, since, until time.Time) (map[string][]MarketSnapshot, error) {
	out := make(map[string][]MarketSnapshot, len(symbols))
	if len(symbols) == 0 {
		return out, nil
	}
	const chunkSize = 200
	for start := 0; start < len(symbols); start += chunkSize {
		end := start + chunkSize
		if end > len(symbols) {
			end = len(symbols)
		}
		var rows []MarketSnapshot
		err := s.db.Where("symbol IN ? AND captured_at >= ? AND captured_at <= ?",
			symbols[start:end], since, until).
			Order("symbol ASC, captured_at ASC").Find(&rows).Error
		if err != nil {
			return nil, fmt.Errorf("failed to batch-load snapshot history: %w", err)
		}
		for _, r := range rows {
			out[r.Symbol] = append(out[r.Symbol], r)
		}
	}
	return out, nil
}

func (s *MarketDataStore) snapshotsAt(at time.Time) ([]MarketSnapshot, error) {
	var rows []MarketSnapshot
	if err := s.db.Where("captured_at = ?", at).Order("symbol ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to load snapshot batch at %v: %w", at, err)
	}
	return rows, nil
}

// SavePool persists one computed AI500 pool (all rows share ComputedAt).
func (s *MarketDataStore) SavePool(entries []AI500PoolEntry) error {
	if len(entries) == 0 {
		return nil
	}
	if err := s.db.CreateInBatches(entries, 200).Error; err != nil {
		return fmt.Errorf("failed to save AI500 pool: %w", err)
	}
	return nil
}

// LatestPool returns every row of the most recent pool computation, ranked.
func (s *MarketDataStore) LatestPool() ([]AI500PoolEntry, error) {
	var probe AI500PoolEntry
	err := s.db.Order("computed_at DESC").Limit(1).First(&probe).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find latest AI500 pool: %w", err)
	}
	var rows []AI500PoolEntry
	if err := s.db.Where("computed_at = ?", probe.ComputedAt).Order("rank ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to load AI500 pool at %v: %w", probe.ComputedAt, err)
	}
	return rows, nil
}

// PruneMarketData deletes snapshot batches and pool computations older than
// the cutoff so the local data store stays bounded (7-day retention by
// default, enforced by the refresh service).
func (s *MarketDataStore) PruneMarketData(before time.Time) error {
	if IsEvidenceRetentionFrozen() {
		return nil
	}
	if err := s.db.Where("captured_at < ?", before).Delete(&MarketSnapshot{}).Error; err != nil {
		return fmt.Errorf("failed to prune market snapshots: %w", err)
	}
	if err := s.db.Where("computed_at < ?", before).Delete(&AI500PoolEntry{}).Error; err != nil {
		return fmt.Errorf("failed to prune AI500 pool history: %w", err)
	}
	if err := s.db.Where("ts < ?", before.Unix()).Delete(&FlowStatsSnapshot{}).Error; err != nil {
		return fmt.Errorf("failed to prune flow stats: %w", err)
	}
	return nil
}

// SnapshotSeries returns one symbol's snapshot rows with CapturedAt in
// [from, to], oldest first — the 5-minute point-sample price path the
// signal scorer (P9b) walks. Empty when the symbol has no coverage.
func (s *MarketDataStore) SnapshotSeries(symbol string, from, to time.Time) ([]MarketSnapshot, error) {
	var rows []MarketSnapshot
	err := s.db.Where("symbol = ? AND captured_at >= ? AND captured_at <= ?", symbol, from, to).
		Order("captured_at ASC").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to load snapshot series for %s: %w", symbol, err)
	}
	return rows, nil
}

// SnapshotPriceNear returns the symbol's LastPrice from the snapshot batch
// closest to t (at-or-before preferred, then earliest after), provided it
// is within maxGap of t. ok=false when no batch qualifies — the caller
// decides whether to fall back to another price source.
func (s *MarketDataStore) SnapshotPriceNear(symbol string, t time.Time, maxGap time.Duration) (price float64, at time.Time, ok bool) {
	var row MarketSnapshot
	err := s.db.Where("symbol = ? AND captured_at <= ?", symbol, t).
		Order("captured_at DESC").Limit(1).First(&row).Error
	if err == nil && t.Sub(row.CapturedAt) <= maxGap && row.LastPrice > 0 {
		return row.LastPrice, row.CapturedAt, true
	}
	err = s.db.Where("symbol = ? AND captured_at > ?", symbol, t).
		Order("captured_at ASC").Limit(1).First(&row).Error
	if err == nil && row.CapturedAt.Sub(t) <= maxGap && row.LastPrice > 0 {
		return row.LastPrice, row.CapturedAt, true
	}
	return 0, time.Time{}, false
}
