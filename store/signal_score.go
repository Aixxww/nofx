package store

import (
	"fmt"
	"time"

	"gorm.io/gorm"
)

// Signal score kinds and statuses (P9b). A "plan" row grades one candidate
// the LLM turned into an open action with explicit SL/TP, by first-hit
// scoring at the plan's prices over a 24h tracking window. A "horizon"
// row grades a watch-only candidate at a fixed forward horizon (1h/4h/24h)
// with standardized return/MFE/MAE metrics.
const (
	SignalScoreKindPlan    = "plan"
	SignalScoreKindHorizon = "horizon"

	SignalScoreTracking = "tracking"
	SignalScoreDone     = "done"
	SignalScoreExpired  = "expired" // no price data could be obtained at all

	SignalOutcomeTPHit   = "tp_hit"
	SignalOutcomeSLHit   = "sl_hit"
	SignalOutcomeTimeout = "timeout"
	SignalOutcomeDone    = "done"
	SignalOutcomeNoData  = "no_data"

	// PlanTrackingWindow caps plan-row tracking: a plan that neither hits
	// TP nor SL within 24h of the decision finalizes as a timeout at the
	// last sampled price.
	PlanTrackingWindow = 24 * time.Hour
)

// SignalScore is one post-hoc score row for one candidate of one decision
// cycle. Rows are seeded by the tracker service from decision records and
// advanced as new market snapshots land.
type SignalScore struct {
	ID               int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	DecisionRecordID int64  `gorm:"not null;uniqueIndex:idx_score_seed" json:"decision_record_id"`
	TraderID         string `gorm:"column:trader_id;not null;index:idx_score_trader_time" json:"trader_id"`
	CycleNumber      int    `gorm:"column:cycle_number;default:0" json:"cycle_number"`
	Symbol           string `gorm:"not null;uniqueIndex:idx_score_seed" json:"symbol"`
	Source           string `gorm:"column:source;default:'';index" json:"source"` // primary coin source (ai500/oi_top/static/…)
	Sources          string `gorm:"column:sources;default:''" json:"sources"`     // full comma-joined source list
	// P30: ai500 pattern tags matched at selection time (comma-joined)
	// and the board side the candidate came from (long/short board).
	// Data only: future analysis groups forward returns by tag.
	PatternTags  string    `gorm:"column:pattern_tags;default:''" json:"pattern_tags"`
	BoardSide    string    `gorm:"column:board_side;default:''" json:"board_side"`
	DecisionTime time.Time `gorm:"not null;index:idx_score_trader_time" json:"decision_time"`
	Kind         string    `gorm:"not null;uniqueIndex:idx_score_seed" json:"kind"` // plan | horizon
	Action       string    `gorm:"column:action;default:''" json:"action"`          // LLM action for this symbol ("" if none)
	Side         string    `gorm:"column:side;default:''" json:"side"`              // long | short | "" (horizon rows: long perspective)
	HorizonHours int       `gorm:"column:horizon_hours;not null;uniqueIndex:idx_score_seed" json:"horizon_hours"`

	// Plan geometry (plan rows; horizon rows carry only the entry price).
	PlanEntry  float64 `gorm:"column:plan_entry;default:0" json:"plan_entry"` // decision-time reference price
	StopLoss   float64 `gorm:"column:stop_loss;default:0" json:"stop_loss"`
	TakeProfit float64 `gorm:"column:take_profit;default:0" json:"take_profit"`

	Status     string     `gorm:"column:status;not null;default:tracking;index;index:idx_signal_scores_status_adv,priority:1" json:"status"`
	// P38: Matured is set exactly when a row reaches its final state
	// (status done). It makes "this row's metrics are final" explicit
	// for API consumers; rows finalized before P38 keep false here
	// while their status already says done — treat status=done as
	// matured for those.
	Matured    bool       `gorm:"column:matured;default:false" json:"matured"`
	Outcome    string     `gorm:"column:outcome;default:''" json:"outcome"` // tp_hit | sl_hit | timeout | done | no_data
	FirstHitAt *time.Time `gorm:"column:first_hit_at" json:"first_hit_at,omitempty"`
	ExitPrice  float64    `gorm:"column:exit_price;default:0" json:"exit_price"`
	GrossR     *float64   `gorm:"column:gross_r" json:"gross_r,omitempty"`     // plan rows, when finalized
	FeeNetR    *float64   `gorm:"column:fee_net_r" json:"fee_net_r,omitempty"` // plan rows, when finalized

	MFEPct       float64   `gorm:"column:mfe_pct;default:0" json:"mfe_pct"`
	MAEPct       float64   `gorm:"column:mae_pct;default:0" json:"mae_pct"`
	FwdReturnPct float64   `gorm:"column:fwd_return_pct;default:0" json:"fwd_return_pct"`
	LastPrice    float64   `gorm:"column:last_price;default:0" json:"last_price"`
	SamplesUsed  int       `gorm:"column:samples_used;default:0" json:"samples_used"`
	LastAdvanced time.Time `gorm:"column:last_advanced_at;index:idx_signal_scores_status_adv,priority:2" json:"last_advanced_at"` // path processed up to here

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (SignalScore) TableName() string { return "signal_scores" }

// SignalScoreStore persists signal score rows.
type SignalScoreStore struct {
	db *gorm.DB
}

// NewSignalScoreStore creates a new SignalScoreStore.
func NewSignalScoreStore(db *gorm.DB) *SignalScoreStore {
	return &SignalScoreStore{db: db}
}

func (s *SignalScoreStore) initTables() error {
	if s.db.Dialector.Name() == "postgres" {
		var tableExists int64
		s.db.Raw(`SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'signal_scores'`).Scan(&tableExists)
		if tableExists > 0 {
			// P32/#6: idempotently add the P30 columns to a
			// pre-existing Postgres table (see decision.go).
			for _, stmt := range []string{
				`ALTER TABLE signal_scores ADD COLUMN IF NOT EXISTS pattern_tags TEXT NOT NULL DEFAULT ''`,
				`ALTER TABLE signal_scores ADD COLUMN IF NOT EXISTS board_side TEXT NOT NULL DEFAULT ''`,
				// P40: P38's matured column was missed here; without it
				// every SaveProgress on a pre-existing Postgres table
				// fails (SQLite takes the AutoMigrate path below).
				`ALTER TABLE signal_scores ADD COLUMN IF NOT EXISTS matured BOOLEAN NOT NULL DEFAULT FALSE`,
				`CREATE INDEX IF NOT EXISTS idx_signal_scores_status_adv ON signal_scores (status, last_advanced_at)`,
			} {
				if err := s.db.Exec(stmt).Error; err != nil {
					return err
				}
			}
			return nil
		}
	}
	return s.db.AutoMigrate(&SignalScore{})
}

// Seed inserts the row unless one already exists for the same
// (decision_record_id, symbol, kind, horizon_hours) — seeding is
// idempotent so the tracker can rescan safely after restarts.
func (s *SignalScoreStore) Seed(row *SignalScore) (bool, error) {
	res := s.db.Where("decision_record_id = ? AND symbol = ? AND kind = ? AND horizon_hours = ?",
		row.DecisionRecordID, row.Symbol, row.Kind, row.HorizonHours).
		FirstOrCreate(row)
	if res.Error != nil {
		return false, fmt.Errorf("failed to seed signal score: %w", res.Error)
	}
	return res.RowsAffected > 0, nil
}

// ListTracking returns rows still being tracked, least-recently-advanced first
// (tie-broken by oldest decision time) so >limit active rows advance round-robin.
func (s *SignalScoreStore) ListTracking(limit int) ([]*SignalScore, error) {
	if limit <= 0 {
		limit = 500
	}
	var rows []*SignalScore
	err := s.db.Where("status = ?", SignalScoreTracking).
		Order("last_advanced_at ASC, decision_time ASC").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list tracking signal scores: %w", err)
	}
	return rows, nil
}

// CountAllTracking returns how many rows are still tracking across all traders.
func (s *SignalScoreStore) CountAllTracking() (int64, error) {
	var n int64
	err := s.db.Model(&SignalScore{}).
		Where("status = ?", SignalScoreTracking).Count(&n).Error
	return n, err
}

// PruneOldScores deletes finalized or expired signal_scores rows whose
// decision_time is strictly before cutoff. Active tracking rows are never
// deleted, and EVIDENCE_RETENTION_FREEZE=true|1 disables pruning.
func (s *SignalScoreStore) PruneOldScores(cutoff time.Time) (int64, error) {
	if IsEvidenceRetentionFrozen() {
		return 0, nil
	}
	res := s.db.Where("status IN ? AND decision_time < ?", []string{SignalScoreDone, SignalScoreExpired}, cutoff.UTC()).
		Delete(&SignalScore{})
	if res.Error != nil {
		return 0, fmt.Errorf("failed to prune signal scores: %w", res.Error)
	}
	return res.RowsAffected, nil
}

// CountTracking returns how many rows are still tracking (panel display).
func (s *SignalScoreStore) CountTracking(traderID string) (int64, error) {
	var n int64
	err := s.db.Model(&SignalScore{}).
		Where("trader_id = ? AND status = ?", traderID, SignalScoreTracking).Count(&n).Error
	return n, err
}

// SaveProgress persists the mutable tracking fields of a row.
func (s *SignalScoreStore) SaveProgress(row *SignalScore) error {
	fields := map[string]interface{}{
		"status":           row.Status,
		"matured":          row.Matured,
		"outcome":          row.Outcome,
		"first_hit_at":     row.FirstHitAt,
		"exit_price":       row.ExitPrice,
		"gross_r":          row.GrossR,
		"fee_net_r":        row.FeeNetR,
		"mfe_pct":          row.MFEPct,
		"mae_pct":          row.MAEPct,
		"fwd_return_pct":   row.FwdReturnPct,
		"last_price":       row.LastPrice,
		"samples_used":     row.SamplesUsed,
		"last_advanced_at": row.LastAdvanced,
	}
	if err := s.db.Model(&SignalScore{}).Where("id = ?", row.ID).Updates(fields).Error; err != nil {
		return fmt.Errorf("failed to save signal score %d: %w", row.ID, err)
	}
	return nil
}

// ListHorizonGroup returns every horizon row of one signal (same
// decision record + symbol), across all horizons — the sibling set
// the P38 finalization reconciliation works on.
func (s *SignalScoreStore) ListHorizonGroup(decisionRecordID int64, symbol string) ([]*SignalScore, error) {
	var rows []*SignalScore
	err := s.db.Where("decision_record_id = ? AND symbol = ? AND kind = ?",
		decisionRecordID, symbol, SignalScoreKindHorizon).
		Order("horizon_hours ASC").
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list horizon group %d/%s: %w", decisionRecordID, symbol, err)
	}
	return rows, nil
}

// SignalScoreGroup is one aggregated scoreboard line (per source or per
// symbol). AvgFeeNetR is nil when the group has no finalized plan rows —
// callers must render that as "no data", never as 0.
type SignalScoreGroup struct {
	Key         string   `json:"key"`
	PlanN       int      `json:"plan_n"`
	PlanWins    int      `json:"plan_wins"`
	PlanWinRate float64  `json:"plan_win_rate"` // percent, over plan_n
	AvgFeeNetR  *float64 `json:"avg_fee_net_r,omitempty"`
	HorizonN    int      `json:"horizon_n"` // finalized 24h horizon rows
	AvgFwdPct   *float64 `json:"avg_fwd_pct,omitempty"`
	AvgMFEPct   *float64 `json:"avg_mfe_pct,omitempty"`
	AvgMAEPct   *float64 `json:"avg_mae_pct,omitempty"`
}

type scoreAggRow struct {
	Key    string   `gorm:"column:key"`
	N      int      `gorm:"column:n"`
	Wins   int      `gorm:"column:wins"`
	AvgR   *float64 `gorm:"column:avg_r"`
	AvgFwd *float64 `gorm:"column:avg_fwd"`
	AvgMFE *float64 `gorm:"column:avg_mfe"`
	AvgMAE *float64 `gorm:"column:avg_mae"`
}

// AggregateScores groups finalized score rows for one trader since `since`
// by source and by symbol. Plan aggregates come from plan rows; forward
// aggregates from finalized 24h horizon rows (the standardized horizon).
func (s *SignalScoreStore) AggregateScores(traderID string, since time.Time) (bySource, bySymbol []SignalScoreGroup, err error) {
	bySource, err = s.aggregate(traderID, since, "source")
	if err != nil {
		return nil, nil, err
	}
	bySymbol, err = s.aggregate(traderID, since, "symbol")
	if err != nil {
		return nil, nil, err
	}
	return bySource, bySymbol, nil
}

func (s *SignalScoreStore) aggregate(traderID string, since time.Time, groupCol string) ([]SignalScoreGroup, error) {
	groups := make(map[string]*SignalScoreGroup)
	var order []string
	get := func(key string) *SignalScoreGroup {
		g, ok := groups[key]
		if !ok {
			g = &SignalScoreGroup{Key: key}
			groups[key] = g
			order = append(order, key)
		}
		return g
	}

	var planRows []scoreAggRow
	// P32/#37: the win-rate denominator counts only rows that HAVE an
	// R value (COUNT(fee_net_r) skips NULLs) — wins and AVG already
	// skip NULL fee_net_r, so a COUNT(*) denominator understated the
	// win rate for degenerate-geometry rows whose R is NULL.
	err := s.db.Model(&SignalScore{}).
		Select(fmt.Sprintf("%s AS key, COUNT(fee_net_r) AS n, COALESCE(SUM(CASE WHEN fee_net_r > 0 THEN 1 ELSE 0 END), 0) AS wins, AVG(fee_net_r) AS avg_r", groupCol)).
		Where("trader_id = ? AND decision_time >= ? AND kind = ? AND status = ?", traderID, since, SignalScoreKindPlan, SignalScoreDone).
		Group(groupCol).Scan(&planRows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate plan scores by %s: %w", groupCol, err)
	}
	for _, r := range planRows {
		g := get(r.Key)
		g.PlanN = r.N
		g.PlanWins = r.Wins
		if r.N > 0 {
			g.PlanWinRate = float64(r.Wins) / float64(r.N) * 100
		}
		g.AvgFeeNetR = r.AvgR
	}

	var horizonRows []scoreAggRow
	err = s.db.Model(&SignalScore{}).
		Select(fmt.Sprintf("%s AS key, COUNT(*) AS n, AVG(fwd_return_pct) AS avg_fwd, AVG(mfe_pct) AS avg_mfe, AVG(mae_pct) AS avg_mae", groupCol)).
		Where("trader_id = ? AND decision_time >= ? AND kind = ? AND status = ? AND horizon_hours = 24", traderID, since, SignalScoreKindHorizon, SignalScoreDone).
		Group(groupCol).Scan(&horizonRows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate horizon scores by %s: %w", groupCol, err)
	}
	for _, r := range horizonRows {
		g := get(r.Key)
		g.HorizonN = r.N
		g.AvgFwdPct = r.AvgFwd
		g.AvgMFEPct = r.AvgMFE
		g.AvgMAEPct = r.AvgMAE
	}

	out := make([]SignalScoreGroup, 0, len(order))
	for _, k := range order {
		out = append(out, *groups[k])
	}
	// Busiest groups first so the panel can truncate deterministically.
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].PlanN+out[j].HorizonN > out[i].PlanN+out[i].HorizonN {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out, nil
}
