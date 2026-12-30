package store

import (
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ============================================================================
// Multi-Route Shadow Signal & Hourly Coverage Telemetry Persistence
// (MULTI-ROUTE-DESIGN.md §5.4, §7.4, §7.5)
//
// Invariant (§7.5 #1 — "flow_ok alias bug lesson"):
// EVERY struct model and EVERY GORM .Scan() destination struct in this file
// carries explicit `gorm:"column:<exact_sql_alias>"` tags on 100% of fields.
// ============================================================================

const (
	BucketShadowStatusPending = "pending"
	BucketShadowStatusGraded  = "graded"
	BucketShadowStatusExpired = "expired"

	MakerSimStatusFilled       = "filled"
	MakerSimStatusWouldCross   = "rejected_would_cross"
	MakerSimStatusTimeout      = "abandoned_timeout"
	MakerSimStatusNotEvaluated = "not_evaluated"

	ShadowVetoNotEvaluated = "not_evaluated"
	ShadowVetoPassed       = "passed"
	ShadowVetoVetoed       = "vetoed"
)

// BucketShadowSignal persists one fired shadow trigger and its subsequent 1m
// Taker + Simulated Post-Only Maker 12h path grading (§5.4).
type BucketShadowSignal struct {
	ID           int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	BucketID     string    `gorm:"column:bucket_id;not null;uniqueIndex:idx_bucket_shadow_sig_unique,priority:1;index:idx_bucket_shadow_bucket_hour" json:"bucket_id"`
	RuleHash     string    `gorm:"column:rule_hash;not null;default:''" json:"rule_hash"`
	Symbol       string    `gorm:"column:symbol;not null;uniqueIndex:idx_bucket_shadow_sig_unique,priority:2" json:"symbol"`
	Direction    string    `gorm:"column:direction;not null;uniqueIndex:idx_bucket_shadow_sig_unique,priority:3" json:"direction"`
	EvalHourUnix int64     `gorm:"column:eval_hour_unix;not null;uniqueIndex:idx_bucket_shadow_sig_unique,priority:4;index:idx_bucket_shadow_bucket_hour" json:"eval_hour_unix"`
	TriggerTime  time.Time `gorm:"column:trigger_time;not null" json:"trigger_time"`
	SnapshotAt   time.Time `gorm:"column:snapshot_at;not null" json:"snapshot_at"`

	// Locked trade geometry
	EntryRefPrice        float64  `gorm:"column:entry_ref_price;not null;default:0" json:"entry_ref_price"`
	MarkPrice            float64  `gorm:"column:mark_price;not null;default:0" json:"mark_price"`
	ATR14_1h             float64  `gorm:"column:atr14_1h;not null;default:0" json:"atr14_1h"`
	StopDistance         float64  `gorm:"column:stop_distance;not null;default:0" json:"stop_distance"`
	StopLoss             float64  `gorm:"column:stop_loss;not null;default:0" json:"stop_loss"`
	TakeProfit           float64  `gorm:"column:take_profit;not null;default:0" json:"take_profit,omitempty"`
	TargetR              float64  `gorm:"column:target_r;not null;default:0" json:"target_r,omitempty"`
	BTCRegime            string   `gorm:"column:btc_regime;not null;default:''" json:"btc_regime,omitempty"`
	ExitMode             string   `gorm:"column:exit_mode;not null;default:''" json:"exit_mode,omitempty"`
	TimeExitHours        float64  `gorm:"column:time_exit_hours;not null;default:12" json:"time_exit_hours"`
	MakerEntryConfigured bool     `gorm:"column:maker_entry_configured;not null;default:false" json:"maker_entry_configured"`
	QuoteVolume24h       float64  `gorm:"column:quote_volume_24h;not null;default:0" json:"quote_volume_24h"`
	OpenInterestValueUSD *float64 `gorm:"column:open_interest_value_usd" json:"open_interest_value_usd,omitempty"`
	FundingRate          float64  `gorm:"column:funding_rate;not null;default:0" json:"funding_rate"`

	// Routing & explainability context
	RouteDisposition string `gorm:"column:route_disposition;not null;default:'standalone'" json:"route_disposition"`
	CoBucketsJSON    string `gorm:"column:co_buckets_json;not null;default:'[]'" json:"co_buckets_json"`
	IsBreadthStorm   bool   `gorm:"column:is_breadth_storm;not null;default:false" json:"is_breadth_storm"`
	VetoStatus       string `gorm:"column:veto_status;not null;default:'not_evaluated'" json:"veto_status"`
	FeaturesJSON     string `gorm:"column:features_json;not null;default:'[]'" json:"features_json"`

	// Post-hoc 1m path grading (populated at >= t + 12h12m)
	Status            string     `gorm:"column:status;not null;default:'pending';index:idx_bucket_shadow_status" json:"status"`
	TakerExitReason   string     `gorm:"column:taker_exit_reason;not null;default:''" json:"taker_exit_reason,omitempty"`
	TakerExitPrice    float64    `gorm:"column:taker_exit_price;not null;default:0" json:"taker_exit_price,omitempty"`
	TakerExitTimeUnix int64      `gorm:"column:taker_exit_time_unix;not null;default:0" json:"taker_exit_time_unix,omitempty"`
	TakerGrossR       *float64   `gorm:"column:taker_gross_r" json:"taker_gross_r,omitempty"`
	TakerNetR         *float64   `gorm:"column:taker_net_r" json:"taker_net_r,omitempty"`
	TakerNetStressR   *float64   `gorm:"column:taker_net_stress_r" json:"taker_net_stress_r,omitempty"`
	TakerGross12hR    *float64   `gorm:"column:taker_gross_12h_r" json:"taker_gross_12h_r,omitempty"`
	TakerNet12hR      *float64   `gorm:"column:taker_net_12h_r" json:"taker_net_12h_r,omitempty"`
	TakerMFER         *float64   `gorm:"column:taker_mfe_r" json:"taker_mfe_r,omitempty"`
	TakerMAER         *float64   `gorm:"column:taker_mae_r" json:"taker_mae_r,omitempty"`
	FundingR          float64    `gorm:"column:funding_r;not null;default:0" json:"funding_r"`
	MakerSimFilled    bool       `gorm:"column:maker_sim_filled;not null;default:false" json:"maker_sim_filled"`
	MakerSimStatus    string     `gorm:"column:maker_sim_status;not null;default:'not_evaluated'" json:"maker_sim_status"`
	MakerFillTimeUnix int64      `gorm:"column:maker_fill_time_unix;not null;default:0" json:"maker_fill_time_unix,omitempty"`
	MakerExitReason   string     `gorm:"column:maker_exit_reason;not null;default:''" json:"maker_exit_reason,omitempty"`
	MakerExitPrice    float64    `gorm:"column:maker_exit_price;not null;default:0" json:"maker_exit_price,omitempty"`
	MakerGrossR       *float64   `gorm:"column:maker_gross_r" json:"maker_gross_r,omitempty"`
	MakerNetR         *float64   `gorm:"column:maker_net_r" json:"maker_net_r,omitempty"`
	GradedBars1m      int        `gorm:"column:graded_bars_1m;not null;default:0" json:"graded_bars_1m"`
	FailReason        string     `gorm:"column:fail_reason;not null;default:''" json:"fail_reason,omitempty"`
	GradedAt          *time.Time `gorm:"column:graded_at" json:"graded_at,omitempty"`

	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at" json:"updated_at"`
}

func (BucketShadowSignal) TableName() string { return "bucket_shadow_signals" }

// BucketHourlyTelemetryRow persists per-bucket hourly coverage & conservation
// telemetry (§7.4 dual-denominator + target-cohort H5 guard, §7.5 conservation).
type BucketHourlyTelemetryRow struct {
	ID                       int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	BucketID                 string    `gorm:"column:bucket_id;not null;uniqueIndex:idx_bucket_hourly_tel_unique,priority:1" json:"bucket_id"`
	RuleHash                 string    `gorm:"column:rule_hash;not null;default:''" json:"rule_hash"`
	EvalHourUnix             int64     `gorm:"column:eval_hour_unix;not null;uniqueIndex:idx_bucket_hourly_tel_unique,priority:2;index:idx_bucket_hourly_tel_hour" json:"eval_hour_unix"`
	UniverseTotal            int       `gorm:"column:universe_total;not null;default:0" json:"universe_total"`
	EligibleN                int       `gorm:"column:eligible_n;not null;default:0" json:"eligible_n"`
	DataReadyN               int       `gorm:"column:data_ready_n;not null;default:0" json:"data_ready_n"`
	GlobalDataReadyPct       float64   `gorm:"column:global_data_ready_pct;not null;default:0" json:"global_data_ready_pct"`
	TargetCohortEligibleN    int       `gorm:"column:target_cohort_eligible_n;not null;default:0" json:"target_cohort_eligible_n"`
	TargetCohortReadyN       int       `gorm:"column:target_cohort_ready_n;not null;default:0" json:"target_cohort_ready_n"`
	TargetCohortDataReadyPct float64   `gorm:"column:target_cohort_data_ready_pct;not null;default:0" json:"target_cohort_data_ready_pct"`
	TriggeredN               int       `gorm:"column:triggered_n;not null;default:0" json:"triggered_n"`
	TriggeredLongN           int       `gorm:"column:triggered_long_n;not null;default:0" json:"triggered_long_n"`
	TriggeredShortN          int       `gorm:"column:triggered_short_n;not null;default:0" json:"triggered_short_n"`
	BreadthLongPct           float64   `gorm:"column:breadth_long_pct;not null;default:0" json:"breadth_long_pct"`
	BreadthShortPct          float64   `gorm:"column:breadth_short_pct;not null;default:0" json:"breadth_short_pct"`
	IsBreadthStorm           bool      `gorm:"column:is_breadth_storm;not null;default:false" json:"is_breadth_storm"`
	CoverageCompromised      bool      `gorm:"column:coverage_compromised;not null;default:false" json:"coverage_compromised"`
	ConservationOK           bool      `gorm:"column:conservation_ok;not null;default:true" json:"conservation_ok"`
	ReasonCountsJSON         string    `gorm:"column:reason_counts_json;not null;default:'{}'" json:"reason_counts_json"`
	CreatedAt                time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt                time.Time `gorm:"column:updated_at" json:"updated_at"`
}

func (BucketHourlyTelemetryRow) TableName() string { return "bucket_hourly_telemetry" }

// BucketShadowGradeUpdate carries 1m path & simulated Post-Only maker fill
// outcomes written once a pending signal matures past t + 12h12m.
type BucketShadowGradeUpdate struct {
	TakerExitReason   string
	TakerExitPrice    float64
	TakerExitTimeUnix int64
	TakerGrossR       float64
	TakerNetR         float64
	TakerNetStressR   *float64
	TakerGross12hR    *float64
	TakerNet12hR      *float64
	TakerMFER         float64
	TakerMAER         float64
	FundingR          float64
	MakerSimFilled    bool
	MakerSimStatus    string
	MakerFillTimeUnix int64
	MakerExitReason   string
	MakerExitPrice    float64
	MakerGrossR       *float64
	MakerNetR         *float64
	GradedBars1m      int
	GradedAt          time.Time
}

// BucketShadowPerfSummary aggregates shadow trigger & 1m grading metrics per
// bucket. Every field carries an explicit gorm:"column:..." tag matching the
// SQL SELECT alias (§7.5 #1).
type BucketShadowPerfSummary struct {
	BucketID          string   `gorm:"column:bucket_id" json:"bucket_id"`
	TotalSignals      int      `gorm:"column:total_signals" json:"total_signals"`
	SignalsGraded12h  int      `gorm:"column:signals_graded_12h" json:"signals_graded_12h"`
	SignalsPending12h int      `gorm:"column:signals_pending_12h" json:"signals_pending_12h"`
	// SignalsExpired12h (P2-T2 / MF-42): ungradable stale rows marked
	// expired, so TotalSignals == graded + pending + expired is auditable.
	SignalsExpired12h int      `gorm:"column:signals_expired_12h" json:"signals_expired_12h"`
	TakerPositiveN    int      `gorm:"column:taker_positive_n" json:"taker_positive_n"`
	AvgTakerGrossR    *float64 `gorm:"column:avg_taker_gross_r" json:"avg_taker_gross_r,omitempty"`
	AvgTakerNetR      *float64 `gorm:"column:avg_taker_net_r" json:"avg_taker_net_r,omitempty"`
	MakerFill10mN     int      `gorm:"column:maker_fill_10m_n" json:"maker_fill_10m_n"`
	MakerFillRatePct  float64  `gorm:"column:-" json:"maker_fill_rate_pct"`
	AvgMakerGrossR    *float64 `gorm:"column:avg_maker_gross_r" json:"avg_maker_gross_r,omitempty"`
	AvgMakerNetR      *float64 `gorm:"column:avg_maker_net_r" json:"avg_maker_net_r,omitempty"`
}

// BucketTrailingCoverageSummary summarizes trailing hourly coverage health for
// a bucket over a window (e.g. trailing 6h per §7.4).
type BucketTrailingCoverageSummary struct {
	BucketID                 string  `gorm:"column:bucket_id" json:"bucket_id"`
	HoursEvaluated6h         int     `gorm:"column:hours_evaluated_6h" json:"hours_evaluated_6h"`
	EligibleSum6h            int     `gorm:"column:eligible_sum_6h" json:"eligible_sum_6h"`
	DataReadySum6h           int     `gorm:"column:data_ready_sum_6h" json:"data_ready_sum_6h"`
	TargetEligibleSum6h      int     `gorm:"column:target_eligible_sum_6h" json:"target_eligible_sum_6h"`
	TargetReadySum6h         int     `gorm:"column:target_ready_sum_6h" json:"target_ready_sum_6h"`
	TriggeredSum6h           int     `gorm:"column:triggered_sum_6h" json:"triggered_sum_6h"`
	CompromisedHours6h       int     `gorm:"column:compromised_hours_6h" json:"compromised_hours_6h"`
	ParadoxHours6h           int     `gorm:"column:paradox_hours_6h" json:"paradox_hours_6h"`
	GlobalDataReadyPct       float64 `gorm:"column:-" json:"global_data_ready_pct"`
	TargetCohortDataReadyPct float64 `gorm:"column:-" json:"target_cohort_data_ready_pct"`
	TargetCohortEmpty        bool    `gorm:"column:-" json:"target_cohort_empty"`
}

// BucketShadowStore manages SQLite/Postgres persistence for BucketShadowService.
type BucketShadowStore struct {
	db *gorm.DB
}

// NewBucketShadowStore creates a BucketShadowStore.
func NewBucketShadowStore(db *gorm.DB) *BucketShadowStore {
	return &BucketShadowStore{db: db}
}

func (s *BucketShadowStore) initTables() error {
	return s.db.AutoMigrate(&BucketShadowSignal{}, &BucketHourlyTelemetryRow{})
}

// UpsertSignal idempotently persists a shadow signal keyed by
// (bucket_id, symbol, direction, eval_hour_unix) without overwriting an already
// graded row's 1m outcomes. Populates sig.ID with the stored primary key.
func (s *BucketShadowStore) UpsertSignal(sig *BucketShadowSignal) error {
	if sig == nil {
		return fmt.Errorf("nil shadow signal")
	}
	sig.BucketID = strings.ToLower(strings.TrimSpace(sig.BucketID))
	sig.Symbol = strings.ToUpper(strings.TrimSpace(sig.Symbol))
	sig.Direction = strings.ToLower(strings.TrimSpace(sig.Direction))
	if sig.Status == "" {
		sig.Status = BucketShadowStatusPending
	}
	if sig.MakerSimStatus == "" {
		sig.MakerSimStatus = MakerSimStatusNotEvaluated
	}
	if sig.VetoStatus == "" {
		sig.VetoStatus = ShadowVetoNotEvaluated
	}
	if sig.RouteDisposition == "" {
		sig.RouteDisposition = "standalone"
	}
	if sig.CoBucketsJSON == "" {
		sig.CoBucketsJSON = "[]"
	}
	if sig.FeaturesJSON == "" {
		sig.FeaturesJSON = "[]"
	}

	cols := []clause.Column{
		{Name: "bucket_id"},
		{Name: "symbol"},
		{Name: "direction"},
		{Name: "eval_hour_unix"},
	}
	updateCols := []string{
		"rule_hash", "take_profit", "target_r", "btc_regime", "exit_mode",
		"route_disposition", "co_buckets_json", "is_breadth_storm",
		"veto_status", "features_json", "updated_at",
	}
	if err := s.db.Clauses(clause.OnConflict{
		Columns:   cols,
		DoUpdates: clause.AssignmentColumns(updateCols),
	}).Create(sig).Error; err != nil {
		return fmt.Errorf("failed to upsert bucket shadow signal: %w", err)
	}

	if sig.ID == 0 {
		var existing BucketShadowSignal
		if err := s.db.Where("bucket_id = ? AND symbol = ? AND direction = ? AND eval_hour_unix = ?",
			sig.BucketID, sig.Symbol, sig.Direction, sig.EvalHourUnix).
			First(&existing).Error; err == nil {
			sig.ID = existing.ID
		}
	}
	return nil
}

// SaveHourlyTelemetry idempotently upserts one bucket's hourly coverage and
// conservation telemetry row keyed by (bucket_id, eval_hour_unix).
func (s *BucketShadowStore) SaveHourlyTelemetry(row *BucketHourlyTelemetryRow) error {
	if row == nil {
		return fmt.Errorf("nil hourly telemetry row")
	}
	row.BucketID = strings.ToLower(strings.TrimSpace(row.BucketID))
	if row.ReasonCountsJSON == "" {
		row.ReasonCountsJSON = "{}"
	}
	cols := []clause.Column{
		{Name: "bucket_id"},
		{Name: "eval_hour_unix"},
	}
	updateCols := []string{
		"rule_hash", "universe_total", "eligible_n", "data_ready_n",
		"global_data_ready_pct", "target_cohort_eligible_n", "target_cohort_ready_n",
		"target_cohort_data_ready_pct", "triggered_n", "triggered_long_n",
		"triggered_short_n", "breadth_long_pct", "breadth_short_pct",
		"is_breadth_storm", "coverage_compromised", "conservation_ok",
		"reason_counts_json", "updated_at",
	}
	if err := s.db.Clauses(clause.OnConflict{
		Columns:   cols,
		DoUpdates: clause.AssignmentColumns(updateCols),
	}).Create(row).Error; err != nil {
		return fmt.Errorf("failed to save bucket hourly telemetry: %w", err)
	}
	return nil
}

// ListPendingMaturedSignals returns pending shadow signals whose time-exit
// horizon plus maturityBuffer (e.g. 12m for `t + 12h12m`) has elapsed as-of now.
func (s *BucketShadowStore) ListPendingMaturedSignals(now time.Time, maturityBuffer time.Duration, limit int) ([]BucketShadowSignal, error) {
	if limit <= 0 {
		limit = 20
	}
	cutoffUnix := now.UTC().Add(-maturityBuffer).Unix()
	var rows []BucketShadowSignal
	err := s.db.Where("status = ? AND (eval_hour_unix + CAST(time_exit_hours * 3600 AS INTEGER)) <= ?",
		BucketShadowStatusPending, cutoffUnix).
		Order("eval_hour_unix ASC, id ASC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query matured shadow signals: %w", err)
	}
	return rows, nil
}

// MarkSignalGraded persists 1m path & simulated Post-Only maker fill results.
func (s *BucketShadowStore) MarkSignalGraded(id int64, g BucketShadowGradeUpdate) error {
	gradedAt := g.GradedAt
	if gradedAt.IsZero() {
		gradedAt = time.Now().UTC()
	}
	fields := map[string]interface{}{
		"status":               BucketShadowStatusGraded,
		"taker_exit_reason":    g.TakerExitReason,
		"taker_exit_price":     g.TakerExitPrice,
		"taker_exit_time_unix": g.TakerExitTimeUnix,
		"taker_gross_r":        g.TakerGrossR,
		"taker_net_r":          g.TakerNetR,
		"taker_net_stress_r":   g.TakerNetStressR,
		"taker_gross_12h_r":    g.TakerGross12hR,
		"taker_net_12h_r":      g.TakerNet12hR,
		"taker_mfe_r":          g.TakerMFER,
		"taker_mae_r":          g.TakerMAER,
		"funding_r":            g.FundingR,
		"maker_sim_filled":     g.MakerSimFilled,
		"maker_sim_status":     g.MakerSimStatus,
		"maker_fill_time_unix": g.MakerFillTimeUnix,
		"maker_exit_reason":    g.MakerExitReason,
		"maker_exit_price":     g.MakerExitPrice,
		"maker_gross_r":        g.MakerGrossR,
		"maker_net_r":          g.MakerNetR,
		"graded_bars_1m":       g.GradedBars1m,
		"graded_at":            gradedAt,
		"updated_at":           gradedAt,
	}
	if err := s.db.Model(&BucketShadowSignal{}).Where("id = ?", id).Updates(fields).Error; err != nil {
		return fmt.Errorf("failed to mark shadow signal %d graded: %w", id, err)
	}
	return nil
}

// MarkSignalExpired marks an ungradable stale pending row expired with reason.
func (s *BucketShadowStore) MarkSignalExpired(id int64, reason string) error {
	now := time.Now().UTC()
	return s.db.Model(&BucketShadowSignal{}).Where("id = ?", id).Updates(map[string]interface{}{
		"status":      BucketShadowStatusExpired,
		"fail_reason": reason,
		"graded_at":   now,
		"updated_at":  now,
	}).Error
}

// FindSignalID returns the id of the shadow signal row keyed by
// (bucket_id, symbol, direction, eval_hour_unix), or 0 when none exists
// (P2-T2 / MF-42: live-to-shadow attribution).
func (s *BucketShadowStore) FindSignalID(bucketID, symbol, direction string, evalHourUnix int64) (int64, error) {
	var ids []int64
	err := s.db.Model(&BucketShadowSignal{}).
		Where("bucket_id = ? AND symbol = ? AND direction = ? AND eval_hour_unix = ?",
			strings.ToLower(strings.TrimSpace(bucketID)), strings.TrimSpace(symbol),
			strings.ToLower(strings.TrimSpace(direction)), evalHourUnix).
		Limit(1).
		Pluck("id", &ids).Error
	if err != nil {
		return 0, fmt.Errorf("failed to look up shadow signal: %w", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	return ids[0], nil
}

// UpdateVetoStatus records the live LLM veto outcome ("passed" / "vetoed")
// on a shadow signal row (P2-T2 / MF-42). Unknown statuses are rejected.
func (s *BucketShadowStore) UpdateVetoStatus(id int64, status string) error {
	if id <= 0 {
		return nil
	}
	switch status {
	case ShadowVetoPassed, ShadowVetoVetoed, ShadowVetoNotEvaluated:
	default:
		return fmt.Errorf("invalid shadow veto status %q", status)
	}
	return s.db.Model(&BucketShadowSignal{}).Where("id = ?", id).Updates(map[string]interface{}{
		"veto_status": status,
		"updated_at":  time.Now().UTC(),
	}).Error
}

// ListSignalsByBucket returns shadow signals for bucketID ordered newest-first.
func (s *BucketShadowStore) ListSignalsByBucket(bucketID string, limit int) ([]BucketShadowSignal, error) {
	if limit <= 0 {
		limit = 100
	}
	var rows []BucketShadowSignal
	q := s.db.Order("eval_hour_unix DESC, id DESC").Limit(limit)
	if strings.TrimSpace(bucketID) != "" {
		q = q.Where("bucket_id = ?", strings.ToLower(strings.TrimSpace(bucketID)))
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to list shadow signals: %w", err)
	}
	return rows, nil
}

// ListFreshSignalsSince performs a strictly read-only SELECT against
// bucket_shadow_signals for whitelisted buckets with eval_hour_unix >= minEvalHourUnix,
// ordered newest evaluation hour first and deterministic primary key ascending.
// Never mutates or writes to bucket_shadow_signals.
func (s *BucketShadowStore) ListFreshSignalsSince(buckets []string, minEvalHourUnix int64) ([]BucketShadowSignal, error) {
	if s == nil || s.db == nil || len(buckets) == 0 {
		return []BucketShadowSignal{}, nil
	}
	normBuckets := make([]string, 0, len(buckets))
	seen := make(map[string]bool, len(buckets))
	for _, raw := range buckets {
		b := strings.ToLower(strings.TrimSpace(raw))
		if b == "" || seen[b] {
			continue
		}
		seen[b] = true
		normBuckets = append(normBuckets, b)
	}
	if len(normBuckets) == 0 {
		return []BucketShadowSignal{}, nil
	}
	var rows []BucketShadowSignal
	err := s.db.Model(&BucketShadowSignal{}).
		Where("bucket_id IN ? AND eval_hour_unix >= ?", normBuckets, minEvalHourUnix).
		Order("eval_hour_unix DESC, id ASC").
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list fresh shadow signals: %w", err)
	}
	return rows, nil
}

// AggregateBucketPerformance summarizes per-bucket trigger counts, graded Taker
// R-multiples, and 10m Simulated Post-Only Maker fill rates since sinceEvalHourUnix.
func (s *BucketShadowStore) AggregateBucketPerformance(sinceEvalHourUnix int64) ([]BucketShadowPerfSummary, error) {
	type perfScanRow struct {
		BucketID          string   `gorm:"column:bucket_id"`
		TotalSignals      int      `gorm:"column:total_signals"`
		SignalsGraded12h  int      `gorm:"column:signals_graded_12h"`
		SignalsPending12h int      `gorm:"column:signals_pending_12h"`
		SignalsExpired12h int      `gorm:"column:signals_expired_12h"`
		TakerPositiveN    int      `gorm:"column:taker_positive_n"`
		AvgTakerGrossR    *float64 `gorm:"column:avg_taker_gross_r"`
		AvgTakerNetR      *float64 `gorm:"column:avg_taker_net_r"`
		MakerFill10mN     int      `gorm:"column:maker_fill_10m_n"`
		AvgMakerGrossR    *float64 `gorm:"column:avg_maker_gross_r"`
		AvgMakerNetR      *float64 `gorm:"column:avg_maker_net_r"`
	}

	var scanned []perfScanRow
	err := s.db.Model(&BucketShadowSignal{}).
		Select(`bucket_id,
			COUNT(*) AS total_signals,
			COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0) AS signals_graded_12h,
			COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0) AS signals_pending_12h,
			COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0) AS signals_expired_12h,
			COALESCE(SUM(CASE WHEN status = ? AND taker_net_r > 0 THEN 1 ELSE 0 END), 0) AS taker_positive_n,
			AVG(CASE WHEN status = ? THEN taker_gross_r ELSE NULL END) AS avg_taker_gross_r,
			AVG(CASE WHEN status = ? THEN taker_net_r ELSE NULL END) AS avg_taker_net_r,
			COALESCE(SUM(CASE WHEN status = ? AND maker_sim_filled = ? THEN 1 ELSE 0 END), 0) AS maker_fill_10m_n,
			AVG(CASE WHEN status = ? AND maker_sim_filled = ? THEN maker_gross_r ELSE NULL END) AS avg_maker_gross_r,
			AVG(CASE WHEN status = ? AND maker_sim_filled = ? THEN maker_net_r ELSE NULL END) AS avg_maker_net_r`,
			BucketShadowStatusGraded,
			BucketShadowStatusPending,
			BucketShadowStatusExpired,
			BucketShadowStatusGraded,
			BucketShadowStatusGraded,
			BucketShadowStatusGraded,
			BucketShadowStatusGraded, true,
			BucketShadowStatusGraded, true,
			BucketShadowStatusGraded, true).
		Where("eval_hour_unix >= ?", sinceEvalHourUnix).
		Group("bucket_id").
		Order("bucket_id ASC").
		Scan(&scanned).Error
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate bucket shadow performance: %w", err)
	}

	out := make([]BucketShadowPerfSummary, len(scanned))
	for i, r := range scanned {
		fillPct := 0.0
		if r.SignalsGraded12h > 0 {
			fillPct = float64(r.MakerFill10mN) * 100.0 / float64(r.SignalsGraded12h)
		}
		out[i] = BucketShadowPerfSummary{
			BucketID:          r.BucketID,
			TotalSignals:      r.TotalSignals,
			SignalsGraded12h:  r.SignalsGraded12h,
			SignalsPending12h: r.SignalsPending12h,
			SignalsExpired12h: r.SignalsExpired12h,
			TakerPositiveN:    r.TakerPositiveN,
			AvgTakerGrossR:    r.AvgTakerGrossR,
			AvgTakerNetR:      r.AvgTakerNetR,
			MakerFill10mN:     r.MakerFill10mN,
			MakerFillRatePct:  fillPct,
			AvgMakerGrossR:    r.AvgMakerGrossR,
			AvgMakerNetR:      r.AvgMakerNetR,
		}
	}
	return out, nil
}

// TrailingCoverageSummary aggregates hourly coverage honesty counters for
// bucketID over [sinceEvalHourUnix, +inf) (e.g. trailing 6h per §7.4).
func (s *BucketShadowStore) TrailingCoverageSummary(bucketID string, sinceEvalHourUnix int64) (BucketTrailingCoverageSummary, error) {
	type covScanRow struct {
		BucketID            string `gorm:"column:bucket_id"`
		HoursEvaluated6h    int    `gorm:"column:hours_evaluated_6h"`
		EligibleSum6h       int    `gorm:"column:eligible_sum_6h"`
		DataReadySum6h      int    `gorm:"column:data_ready_sum_6h"`
		TargetEligibleSum6h int    `gorm:"column:target_eligible_sum_6h"`
		TargetReadySum6h    int    `gorm:"column:target_ready_sum_6h"`
		TriggeredSum6h      int    `gorm:"column:triggered_sum_6h"`
		CompromisedHours6h  int    `gorm:"column:compromised_hours_6h"`
		ParadoxHours6h      int    `gorm:"column:paradox_hours_6h"`
	}

	normID := strings.ToLower(strings.TrimSpace(bucketID))
	var rows []covScanRow
	err := s.db.Model(&BucketHourlyTelemetryRow{}).
		Select(`bucket_id,
			COUNT(*) AS hours_evaluated_6h,
			COALESCE(SUM(eligible_n), 0) AS eligible_sum_6h,
			COALESCE(SUM(data_ready_n), 0) AS data_ready_sum_6h,
			COALESCE(SUM(target_cohort_eligible_n), 0) AS target_eligible_sum_6h,
			COALESCE(SUM(target_cohort_ready_n), 0) AS target_ready_sum_6h,
			COALESCE(SUM(triggered_n), 0) AS triggered_sum_6h,
			COALESCE(SUM(CASE WHEN coverage_compromised = ? THEN 1 ELSE 0 END), 0) AS compromised_hours_6h,
			COALESCE(SUM(CASE WHEN conservation_ok = ? THEN 1 ELSE 0 END), 0) AS paradox_hours_6h`,
			true, false).
		Where("bucket_id = ? AND eval_hour_unix >= ?", normID, sinceEvalHourUnix).
		Group("bucket_id").
		Scan(&rows).Error
	if err != nil {
		return BucketTrailingCoverageSummary{}, fmt.Errorf("failed to query trailing bucket coverage: %w", err)
	}
	if len(rows) == 0 {
		return BucketTrailingCoverageSummary{BucketID: normID, TargetCohortEmpty: true}, nil
	}
	r := rows[0]
	globalPct := 0.0
	if r.EligibleSum6h > 0 {
		globalPct = float64(r.DataReadySum6h) * 100.0 / float64(r.EligibleSum6h)
	}
	targetEmpty := r.TargetEligibleSum6h == 0
	targetPct := globalPct
	if !targetEmpty {
		targetPct = float64(r.TargetReadySum6h) * 100.0 / float64(r.TargetEligibleSum6h)
	}
	return BucketTrailingCoverageSummary{
		BucketID:                 r.BucketID,
		HoursEvaluated6h:         r.HoursEvaluated6h,
		EligibleSum6h:            r.EligibleSum6h,
		DataReadySum6h:           r.DataReadySum6h,
		TargetEligibleSum6h:      r.TargetEligibleSum6h,
		TargetReadySum6h:         r.TargetReadySum6h,
		TriggeredSum6h:           r.TriggeredSum6h,
		CompromisedHours6h:       r.CompromisedHours6h,
		ParadoxHours6h:           r.ParadoxHours6h,
		GlobalDataReadyPct:       globalPct,
		TargetCohortDataReadyPct: targetPct,
		TargetCohortEmpty:        targetEmpty,
	}, nil
}
