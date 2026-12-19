package store

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// FlowStatsHourlyArchive stores 1-hour downsampled rollups of 5-minute
// flow_stats_snapshots rows prior to raw pruning (Phase 3, §5.3).
//
// Each row represents one completed UTC hour [HourTs, HourTs + 3600) covering
// up to 12 closed 5m buckets. Summing 4 consecutive hourly rows over [T-4h, T)
// reproduces the exact 4h net_flow_quote sum and bucket count of raw 5m data.
type FlowStatsHourlyArchive struct {
	ID       int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	Exchange string `gorm:"not null;uniqueIndex:idx_flow_hourly_unique,priority:1" json:"exchange"`
	Symbol   string `gorm:"not null;uniqueIndex:idx_flow_hourly_unique,priority:2" json:"symbol"`
	HourTs   int64  `gorm:"column:hour_ts;not null;uniqueIndex:idx_flow_hourly_unique,priority:3;index:idx_flow_hourly_ts" json:"hour_ts"`

	// End-of-hour state (MAX(ts) non-null value in [HourTs, HourTs+3600)).
	OpenInterest      *float64 `gorm:"column:open_interest" json:"open_interest,omitempty"`
	OpenInterestValue *float64 `gorm:"column:open_interest_value" json:"open_interest_value,omitempty"`
	GlobalLSAccount   *float64 `gorm:"column:global_ls_account" json:"global_ls_account,omitempty"`
	TopLSAccount      *float64 `gorm:"column:top_ls_account" json:"top_ls_account,omitempty"`
	TopLSPosition     *float64 `gorm:"column:top_ls_position" json:"top_ls_position,omitempty"`
	TakerLSRatio      *float64 `gorm:"column:taker_ls_ratio" json:"taker_ls_ratio,omitempty"`
	CVDQuote          *float64 `gorm:"column:cvd_quote" json:"cvd_quote,omitempty"`
	LastLSTs          int64    `gorm:"column:last_ls_ts;not null;default:0" json:"last_ls_ts"`

	// Exact additive kline net-flow sums across closed 5m buckets in the hour.
	NetFlowQuoteSum    *float64 `gorm:"column:net_flow_quote_sum" json:"net_flow_quote_sum,omitempty"`
	NetFlowBucketCount int      `gorm:"column:net_flow_bucket_count;not null;default:0" json:"net_flow_bucket_count"`

	// Exact additive WS size-bucket sums across complete 5m buckets (bucket_complete = 1).
	BucketQuoteVolumeSum   *float64 `gorm:"column:bucket_quote_volume_sum" json:"bucket_quote_volume_sum,omitempty"`
	BucketTakerBuyQuoteSum *float64 `gorm:"column:bucket_taker_buy_quote_sum" json:"bucket_taker_buy_quote_sum,omitempty"`
	BucketNetSmallSum      *float64 `gorm:"column:bucket_net_small_sum" json:"bucket_net_small_sum,omitempty"`
	BucketNetMidSum        *float64 `gorm:"column:bucket_net_mid_sum" json:"bucket_net_mid_sum,omitempty"`
	BucketNetLargeSum      *float64 `gorm:"column:bucket_net_large_sum" json:"bucket_net_large_sum,omitempty"`
	CompleteBucketCount    int      `gorm:"column:complete_bucket_count;not null;default:0" json:"complete_bucket_count"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (FlowStatsHourlyArchive) TableName() string { return "flow_stats_hourly_archive" }

var flowStatsHourlyUpdateColumns = []string{
	"open_interest", "open_interest_value", "global_ls_account",
	"top_ls_account", "top_ls_position", "taker_ls_ratio",
	"cvd_quote", "last_ls_ts",
	"net_flow_quote_sum", "net_flow_bucket_count",
	"bucket_quote_volume_sum", "bucket_taker_buy_quote_sum",
	"bucket_net_small_sum", "bucket_net_mid_sum", "bucket_net_large_sum",
	"complete_bucket_count", "updated_at",
}

// MarketSnapshotHourlyArchive stores 1-hour downsampled rollups of 5-minute
// market_snapshots rows prior to raw pruning (Phase 3, §5.2–5.3).
type MarketSnapshotHourlyArchive struct {
	ID              int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	Symbol          string    `gorm:"not null;uniqueIndex:idx_market_hourly_unique,priority:1" json:"symbol"`
	HourTs          int64     `gorm:"column:hour_ts;not null;uniqueIndex:idx_market_hourly_unique,priority:2;index:idx_market_hourly_ts" json:"hour_ts"`
	LastPrice       float64   `gorm:"not null;default:0" json:"last_price"`
	PriceChangePct  float64   `gorm:"not null;default:0" json:"price_change_pct"`
	QuoteVolume     float64   `gorm:"not null;default:0" json:"quote_volume"`
	Volume          float64   `gorm:"not null;default:0" json:"volume"`
	HighPrice       float64   `gorm:"not null;default:0" json:"high_price"`
	LowPrice        float64   `gorm:"not null;default:0" json:"low_price"`
	MarkPrice       float64   `gorm:"not null;default:0" json:"mark_price"`
	FundingRate     float64   `gorm:"not null;default:0" json:"funding_rate"`
	OpenInterest    *float64  `gorm:"column:open_interest" json:"open_interest,omitempty"`
	OpenInterestVal *float64  `gorm:"column:open_interest_value" json:"open_interest_value,omitempty"`
	SampleCount     int       `gorm:"not null;default:0" json:"sample_count"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

func (MarketSnapshotHourlyArchive) TableName() string { return "market_snapshots_hourly_archive" }

var marketSnapshotHourlyUpdateColumns = []string{
	"last_price", "price_change_pct", "quote_volume", "volume",
	"high_price", "low_price", "mark_price", "funding_rate",
	"open_interest", "open_interest_value", "sample_count", "updated_at",
}

// RollupStats reports row counts processed by one hourly archive + prune run.
type RollupStats struct {
	FlowHourlyUpserted   int
	FlowRawDeleted       int64
	MarketHourlyUpserted int
	MarketRawDeleted     int64
	PoolRawDeleted       int64
	ArchivePruned        int64
}

var archiveMigrateMu sync.Mutex

// EnsureHourlyArchiveTables creates the 1h archive tables on demand when Phase 3
// hourly archival is enabled (avoiding any startup DDL when gated off by default).
func (s *MarketDataStore) EnsureHourlyArchiveTables() error {
	archiveMigrateMu.Lock()
	defer archiveMigrateMu.Unlock()
	if err := s.db.AutoMigrate(&FlowStatsHourlyArchive{}, &MarketSnapshotHourlyArchive{}); err != nil {
		return fmt.Errorf("failed to migrate hourly archive tables: %w", err)
	}
	return nil
}

func floorHourUnix(ts int64) int64 {
	rem := ts % 3600
	if rem < 0 {
		rem += 3600
	}
	return ts - rem
}

// IsEvidenceRetentionFrozen reports whether EVIDENCE_RETENTION_FREEZE is enabled
// ("true" case-insensitive or "1"). When active, automated retention pruning must
// delete zero rows across snapshots, archives, signal_scores, and equity snapshots.
func IsEvidenceRetentionFrozen() bool {
	v := strings.TrimSpace(os.Getenv("EVIDENCE_RETENTION_FREEZE"))
	return strings.EqualFold(v, "true") || v == "1"
}

const (
	// DefaultSignalScoreRetention caps finalized/expired signal_scores retention.
	DefaultSignalScoreRetention = 45 * 24 * time.Hour
	// DefaultEquitySnapshotRetentionDays caps trader_equity_snapshots retention.
	DefaultEquitySnapshotRetentionDays = 90
)

// RetentionStats reports row counts removed by one daily tiered retention pass.
type RetentionStats struct {
	Frozen                 bool
	SignalScoresDeleted    int64
	EquitySnapshotsDeleted int64
}

// RunTieredRetention prunes finalized/expired signal_scores (> 45d) and old
// trader_equity_snapshots (> 90d) unless EVIDENCE_RETENTION_FREEZE is set to
// "true" or "1". Never prunes bucket_shadow_signals or bucket_hourly_telemetry.
func (s *Store) RunTieredRetention(now time.Time) (RetentionStats, error) {
	var stats RetentionStats
	if IsEvidenceRetentionFrozen() {
		stats.Frozen = true
		return stats, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	deletedScores, err := s.SignalScore().PruneOldScores(now.Add(-DefaultSignalScoreRetention))
	if err != nil {
		return stats, err
	}
	stats.SignalScoresDeleted = deletedScores

	deletedEquity, err := s.Equity().CleanOldSnapshotsBefore(now.AddDate(0, 0, -DefaultEquitySnapshotRetentionDays))
	if err != nil {
		return stats, err
	}
	stats.EquitySnapshotsDeleted = deletedEquity
	return stats, nil
}

// RollupAndPruneMarketData downsamples completed UTC hours older than
// (now - rawRetention) into flow_stats_hourly_archive and
// market_snapshots_hourly_archive in bounded 24-hour batches before deleting
// the raw 5m rows, then prunes archive rows older than (now - archiveRetention).
func (s *MarketDataStore) RollupAndPruneMarketData(now time.Time, rawRetention, archiveRetention time.Duration) (RollupStats, error) {
	var stats RollupStats
	if IsEvidenceRetentionFrozen() {
		return stats, nil
	}
	if rawRetention <= 0 {
		rawRetention = 45 * 24 * time.Hour
	}
	if archiveRetention <= 0 {
		archiveRetention = 365 * 24 * time.Hour
	}
	if err := s.EnsureHourlyArchiveTables(); err != nil {
		return stats, err
	}

	nowUTC := now.UTC()
	// Only aggregate strictly completed UTC hours prior to the retention cutoff.
	rawCutoffTime := nowUTC.Add(-rawRetention).Truncate(time.Hour)
	rawCutoffUnix := rawCutoffTime.Unix()

	// 1. Roll up & delete flow_stats_snapshots in bounded 24h windows.
	var minFlowRow FlowStatsSnapshot
	err := s.db.Where("ts < ?", rawCutoffUnix).Order("ts ASC").Limit(1).First(&minFlowRow).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return stats, fmt.Errorf("probe oldest flow_stats_snapshots: %w", err)
	}
	if err == nil {
		const batchWindowSec int64 = 24 * 3600
		for winStart := floorHourUnix(minFlowRow.Ts); winStart < rawCutoffUnix; winStart += batchWindowSec {
			winEnd := winStart + batchWindowSec
			if winEnd > rawCutoffUnix {
				winEnd = rawCutoffUnix
			}
			upserted, deleted, werr := s.rollupFlowWindow(winStart, winEnd)
			if werr != nil {
				return stats, werr
			}
			stats.FlowHourlyUpserted += upserted
			stats.FlowRawDeleted += deleted
		}
	}

	// 2. Roll up & delete market_snapshots in bounded 24h windows.
	var minSnap MarketSnapshot
	err = s.db.Where("captured_at < ?", rawCutoffTime).Order("captured_at ASC").Limit(1).First(&minSnap).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return stats, fmt.Errorf("probe oldest market_snapshots: %w", err)
	}
	if err == nil {
		startHour := minSnap.CapturedAt.UTC().Truncate(time.Hour)
		for winStart := startHour; winStart.Before(rawCutoffTime); winStart = winStart.Add(24 * time.Hour) {
			winEnd := winStart.Add(24 * time.Hour)
			if winEnd.After(rawCutoffTime) {
				winEnd = rawCutoffTime
			}
			upserted, deleted, werr := s.rollupMarketSnapshotWindow(winStart, winEnd)
			if werr != nil {
				return stats, werr
			}
			stats.MarketHourlyUpserted += upserted
			stats.MarketRawDeleted += deleted
		}
	}

	// 3. Prune AI500 pool entries older than rawCutoffTime.
	resPool := s.db.Where("computed_at < ?", rawCutoffTime).Delete(&AI500PoolEntry{})
	if resPool.Error != nil {
		return stats, fmt.Errorf("prune ai500_pool_entries: %w", resPool.Error)
	}
	stats.PoolRawDeleted = resPool.RowsAffected

	// 4. Prune 1h archive rows older than archiveRetention (365d).
	archiveCutoffUnix := nowUTC.Add(-archiveRetention).Truncate(time.Hour).Unix()
	resFlowArch := s.db.Where("hour_ts < ?", archiveCutoffUnix).Delete(&FlowStatsHourlyArchive{})
	if resFlowArch.Error != nil {
		return stats, fmt.Errorf("prune flow_stats_hourly_archive: %w", resFlowArch.Error)
	}
	resSnapArch := s.db.Where("hour_ts < ?", archiveCutoffUnix).Delete(&MarketSnapshotHourlyArchive{})
	if resSnapArch.Error != nil {
		return stats, fmt.Errorf("prune market_snapshots_hourly_archive: %w", resSnapArch.Error)
	}
	stats.ArchivePruned = resFlowArch.RowsAffected + resSnapArch.RowsAffected

	return stats, nil
}

func (s *MarketDataStore) rollupFlowWindow(winStart, winEnd int64) (int, int64, error) {
	var raw []FlowStatsSnapshot
	if err := s.db.Where("ts >= ? AND ts < ?", winStart, winEnd).
		Order("exchange ASC, symbol ASC, ts ASC").
		Find(&raw).Error; err != nil {
		return 0, 0, fmt.Errorf("load raw flow window [%d, %d): %w", winStart, winEnd, err)
	}
	if len(raw) == 0 {
		return 0, 0, nil
	}

	rollups := AggregateFlowHourly(raw)

	var deleted int64
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if len(rollups) > 0 {
			cols := []clause.Column{{Name: "exchange"}, {Name: "symbol"}, {Name: "hour_ts"}}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   cols,
				DoUpdates: clause.AssignmentColumns(flowStatsHourlyUpdateColumns),
			}).CreateInBatches(rollups, 200).Error; err != nil {
				return fmt.Errorf("upsert flow_stats_hourly_archive: %w", err)
			}
		}
		res := tx.Where("ts >= ? AND ts < ?", winStart, winEnd).Delete(&FlowStatsSnapshot{})
		if res.Error != nil {
			return fmt.Errorf("delete rolled-up raw flow rows: %w", res.Error)
		}
		deleted = res.RowsAffected
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return len(rollups), deleted, nil
}

// AggregateFlowHourly reduces raw 5-minute FlowStatsSnapshot rows into 1-hour
// FlowStatsHourlyArchive rows, preserving exact net_flow_quote sums, bucket
// counts, end-of-hour positioning state, and complete WS bucket sums (§5.3).
func AggregateFlowHourly(raw []FlowStatsSnapshot) []FlowStatsHourlyArchive {
	if len(raw) == 0 {
		return nil
	}
	// Copy and sort by (exchange, symbol, ts ASC) so end-of-hour state and
	// left-to-right float64 addition order are strictly deterministic.
	sorted := make([]FlowStatsSnapshot, len(raw))
	copy(sorted, raw)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Exchange != sorted[j].Exchange {
			return sorted[i].Exchange < sorted[j].Exchange
		}
		if sorted[i].Symbol != sorted[j].Symbol {
			return sorted[i].Symbol < sorted[j].Symbol
		}
		return sorted[i].Ts < sorted[j].Ts
	})

	type hourKey struct {
		exchange string
		symbol   string
		hourTs   int64
	}
	type accState struct {
		row       FlowStatsHourlyArchive
		nfSum     float64
		wsQuote   float64
		wsBuy     float64
		wsSmall   float64
		wsMid     float64
		wsLarge   float64
	}
	var order []hourKey
	byKey := make(map[hourKey]*accState)

	copyFloatPtr := func(p *float64) *float64 {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}

	for i := range sorted {
		r := &sorted[i]
		hk := hourKey{
			exchange: r.Exchange,
			symbol:   r.Symbol,
			hourTs:   floorHourUnix(r.Ts),
		}
		acc, ok := byKey[hk]
		if !ok {
			acc = &accState{
				row: FlowStatsHourlyArchive{
					Exchange: hk.exchange,
					Symbol:   hk.symbol,
					HourTs:   hk.hourTs,
				},
			}
			byKey[hk] = acc
			order = append(order, hk)
		}

		// End-of-hour state: latest non-null field in [HourTs, HourTs+3600).
		if r.OpenInterest != nil {
			acc.row.OpenInterest = copyFloatPtr(r.OpenInterest)
		}
		if r.OpenInterestValue != nil {
			acc.row.OpenInterestValue = copyFloatPtr(r.OpenInterestValue)
		}
		if r.GlobalLSAccount != nil {
			acc.row.GlobalLSAccount = copyFloatPtr(r.GlobalLSAccount)
		}
		if r.TopLSAccount != nil {
			acc.row.TopLSAccount = copyFloatPtr(r.TopLSAccount)
		}
		if r.TopLSPosition != nil {
			acc.row.TopLSPosition = copyFloatPtr(r.TopLSPosition)
		}
		if r.TakerLSRatio != nil {
			acc.row.TakerLSRatio = copyFloatPtr(r.TakerLSRatio)
		}
		if r.CVDQuote != nil {
			acc.row.CVDQuote = copyFloatPtr(r.CVDQuote)
		}
		if r.GlobalLSAccount != nil && r.TopLSPosition != nil && r.Ts > acc.row.LastLSTs {
			acc.row.LastLSTs = r.Ts
		}

		// Exact additive kline net_flow_quote sum & bucket count.
		if r.NetFlowQuote != nil {
			acc.nfSum += *r.NetFlowQuote
			acc.row.NetFlowBucketCount++
		}

		// Exact additive WS bucket sums (WHERE bucket_complete = 1).
		if r.BucketComplete != nil && *r.BucketComplete {
			acc.row.CompleteBucketCount++
			if r.BucketQuoteVolume != nil {
				acc.wsQuote += *r.BucketQuoteVolume
			}
			if r.BucketTakerBuyQuote != nil {
				acc.wsBuy += *r.BucketTakerBuyQuote
			}
			if r.BucketNetSmall != nil {
				acc.wsSmall += *r.BucketNetSmall
			}
			if r.BucketNetMid != nil {
				acc.wsMid += *r.BucketNetMid
			}
			if r.BucketNetLarge != nil {
				acc.wsLarge += *r.BucketNetLarge
			}
		}
	}

	out := make([]FlowStatsHourlyArchive, 0, len(order))
	for _, hk := range order {
		acc := byKey[hk]
		if acc.row.NetFlowBucketCount > 0 {
			sum := acc.nfSum
			acc.row.NetFlowQuoteSum = &sum
		}
		if acc.row.CompleteBucketCount > 0 {
			q, b := acc.wsQuote, acc.wsBuy
			ns, nm, nl := acc.wsSmall, acc.wsMid, acc.wsLarge
			acc.row.BucketQuoteVolumeSum = &q
			acc.row.BucketTakerBuyQuoteSum = &b
			acc.row.BucketNetSmallSum = &ns
			acc.row.BucketNetMidSum = &nm
			acc.row.BucketNetLargeSum = &nl
		}
		out = append(out, acc.row)
	}
	return out
}

func (s *MarketDataStore) rollupMarketSnapshotWindow(winStart, winEnd time.Time) (int, int64, error) {
	var raw []MarketSnapshot
	if err := s.db.Where("captured_at >= ? AND captured_at < ?", winStart, winEnd).
		Order("symbol ASC, captured_at ASC").
		Find(&raw).Error; err != nil {
		return 0, 0, fmt.Errorf("load raw market_snapshots window [%v, %v): %w", winStart, winEnd, err)
	}
	if len(raw) == 0 {
		return 0, 0, nil
	}

	type snapKey struct {
		symbol string
		hourTs int64
	}
	var order []snapKey
	byKey := make(map[snapKey]*MarketSnapshotHourlyArchive)

	for i := range raw {
		r := &raw[i]
		hk := snapKey{
			symbol: r.Symbol,
			hourTs: floorHourUnix(r.CapturedAt.UTC().Unix()),
		}
		arch, ok := byKey[hk]
		if !ok {
			arch = &MarketSnapshotHourlyArchive{
				Symbol: hk.symbol,
				HourTs: hk.hourTs,
			}
			byKey[hk] = arch
			order = append(order, hk)
		}
		arch.SampleCount++
		arch.LastPrice = r.LastPrice
		arch.PriceChangePct = r.PriceChangePct
		arch.QuoteVolume = r.QuoteVolume
		arch.Volume = r.Volume
		arch.HighPrice = r.HighPrice
		arch.LowPrice = r.LowPrice
		arch.MarkPrice = r.MarkPrice
		arch.FundingRate = r.FundingRate
		if r.OpenInterest != nil {
			v := *r.OpenInterest
			arch.OpenInterest = &v
		}
		if r.OpenInterestVal != nil {
			v := *r.OpenInterestVal
			arch.OpenInterestVal = &v
		}
	}

	rollups := make([]MarketSnapshotHourlyArchive, 0, len(order))
	for _, hk := range order {
		rollups = append(rollups, *byKey[hk])
	}

	var deleted int64
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if len(rollups) > 0 {
			cols := []clause.Column{{Name: "symbol"}, {Name: "hour_ts"}}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   cols,
				DoUpdates: clause.AssignmentColumns(marketSnapshotHourlyUpdateColumns),
			}).CreateInBatches(rollups, 200).Error; err != nil {
				return fmt.Errorf("upsert market_snapshots_hourly_archive: %w", err)
			}
		}
		res := tx.Where("captured_at >= ? AND captured_at < ?", winStart, winEnd).Delete(&MarketSnapshot{})
		if res.Error != nil {
			return fmt.Errorf("delete rolled-up raw market_snapshots: %w", res.Error)
		}
		deleted = res.RowsAffected
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return len(rollups), deleted, nil
}

// ArchivedNetFlowWindow sums NetFlowQuoteSum and NetFlowBucketCount from
// flow_stats_hourly_archive over completed UTC hours [sinceHour, untilHour).
// For a 4-hour selector window [T-4h, T) aligned on UTC hours, this yields the
// exact 4h net_flow_quote sum and bucket count (0..48) of raw 5m rows (§5.3).
func (s *MarketDataStore) ArchivedNetFlowWindow(exchange, symbol string, sinceHour, untilHour time.Time) (float64, int, []FlowStatsHourlyArchive, error) {
	var rows []FlowStatsHourlyArchive
	err := s.db.Where("exchange = ? AND symbol = ? AND hour_ts >= ? AND hour_ts < ?",
		exchange, symbol, sinceHour.UTC().Unix(), untilHour.UTC().Unix()).
		Order("hour_ts ASC").
		Find(&rows).Error
	if err != nil {
		return 0, 0, nil, fmt.Errorf("query flow_stats_hourly_archive for %s/%s: %w", exchange, symbol, err)
	}
	var sum float64
	var buckets int
	for i := range rows {
		if rows[i].NetFlowQuoteSum != nil {
			sum += *rows[i].NetFlowQuoteSum
		}
		buckets += rows[i].NetFlowBucketCount
	}
	return sum, buckets, rows, nil
}
