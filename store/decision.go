package store

import (
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// DecisionStore decision log storage
type DecisionStore struct {
	db *gorm.DB
}

// DecisionRecordDB internal GORM model for decision_records table
type DecisionRecordDB struct {
	ID                  int64     `gorm:"primaryKey;autoIncrement"`
	TraderID            string    `gorm:"column:trader_id;not null;index:idx_decision_records_trader_time"`
	CycleNumber         int       `gorm:"column:cycle_number;not null"`
	Timestamp           time.Time `gorm:"not null;index:idx_decision_records_trader_time,sort:desc;index:idx_decision_records_timestamp,sort:desc"`
	SystemPrompt        string    `gorm:"column:system_prompt;default:''"`
	InputPrompt         string    `gorm:"column:input_prompt;default:''"`
	CoTTrace            string    `gorm:"column:cot_trace;default:''"`
	DecisionJSON        string    `gorm:"column:decision_json;default:''"`
	RawResponse         string    `gorm:"column:raw_response;default:''"`
	CandidateCoins      string    `gorm:"column:candidate_coins;default:''"`
	CandidateSources    string    `gorm:"column:candidate_sources;default:''"` // JSON: symbol -> []source (P9b scorer tagging)
	CandidateMeta       string    `gorm:"column:candidate_meta;default:''"`    // JSON: symbol -> {tags, side} (P30 pattern tagging)
	ExecutionLog        string    `gorm:"column:execution_log;default:''"`
	Decisions           string    `gorm:"column:decisions;default:'[]'"`
	Success             bool      `gorm:"default:false"`
	ErrorMessage        string    `gorm:"column:error_message;default:''"`
	AIRequestDurationMs int64     `gorm:"column:ai_request_duration_ms;default:0"`
	// Token usage of the AI call that produced this record. Zero on all
	// three means "not measured" (historical records, or a provider that
	// returned no usage block) — readers must not present 0 as measured.
	InputTokens  int `gorm:"column:input_tokens;default:0"`
	OutputTokens int `gorm:"column:output_tokens;default:0"`
	TotalTokens  int `gorm:"column:total_tokens;default:0"`
	// P2-T2 (MF-27): additive structured columns. All TEXT DEFAULT ''.
	// cycle_skip_reason: non-empty when the cycle short-circuited
	// (no_candidates / engine_skipped / ...).
	// dropped_decisions_json: full kernel DroppedDecisions + P47
	// VetoedDecisions (with pre-mutation proposals) as JSON.
	// account_state_json / positions_json: the AccountState / Positions
	// snapshots that DecisionRecord always carried but never persisted.
	CycleSkipReason      string    `gorm:"column:cycle_skip_reason;default:''"`
	DroppedDecisionsJSON string    `gorm:"column:dropped_decisions_json;default:''"`
	AccountStateJSON     string    `gorm:"column:account_state_json;default:''"`
	PositionsJSON        string    `gorm:"column:positions_json;default:''"`
	CreatedAt            time.Time `json:"created_at"`
}

func (DecisionRecordDB) TableName() string { return "decision_records" }

// DecisionRecord decision record (external API struct)
type DecisionRecord struct {
	ID               int64               `json:"id"`
	TraderID         string              `json:"trader_id"`
	CycleNumber      int                 `json:"cycle_number"`
	Timestamp        time.Time           `json:"timestamp"`
	SystemPrompt     string              `json:"system_prompt"`
	InputPrompt      string              `json:"input_prompt"`
	CoTTrace         string              `json:"cot_trace"`
	DecisionJSON     string              `json:"decision_json"`
	RawResponse      string              `json:"raw_response"` // Raw AI response for debugging
	CandidateCoins   []string            `json:"candidate_coins"`
	CandidateSources map[string][]string `json:"candidate_sources,omitempty"`
	// P30: per-candidate ai500 pattern tags + board side, persisted so
	// the signal scorer can group forward returns by pattern tag.
	CandidateMeta       map[string]CandidateMeta `json:"candidate_meta,omitempty"`
	ExecutionLog        []string                 `json:"execution_log"`
	Success             bool                     `json:"success"`
	ErrorMessage        string                   `json:"error_message"`
	AIRequestDurationMs int64                    `json:"ai_request_duration_ms"`
	InputTokens         int                      `json:"input_tokens"`
	OutputTokens        int                      `json:"output_tokens"`
	TotalTokens         int                      `json:"total_tokens"`
	AccountState        AccountSnapshot          `json:"account_state"`
	Positions           []PositionSnapshot       `json:"positions"`
	Decisions           []DecisionAction         `json:"decisions"`
	// P2-T2 (MF-27): why the cycle short-circuited (empty on a full
	// evaluation) and the JSON array of kernel-dropped / P47-vetoed
	// proposals ("[]" when none, "" on records predating P2-T2).
	CycleSkipReason      string `json:"cycle_skip_reason,omitempty"`
	DroppedDecisionsJSON string `json:"dropped_decisions_json,omitempty"`
}

// CandidateMeta is one candidate's P30 selection metadata: the ai500
// pattern tags it matched at selection time and the board side it came
// from ("long"/"short"). Recorded on the decision record and copied
// onto signal-score rows by the tracker.
type CandidateMeta struct {
	Tags []string `json:"tags,omitempty"`
	Side string   `json:"side,omitempty"`
	// P38: whether this candidate actually reached the AI prompt after
	// the engine's market-data/OI filters, and if not, why it was
	// dropped (oi_below_threshold | market_data_fetch_failed |
	// no_market_data). Absent on records written before P38.
	Prompt     bool   `json:"prompt,omitempty"`
	DropReason string `json:"drop_reason,omitempty"`
	// Scheme C* supplement origin attribution (persisted in existing JSON TEXT
	// column decision_records.candidate_meta; omitted for regular candidates).
	ShadowBucket        string  `json:"shadow_bucket,omitempty"`
	ShadowDirection     string  `json:"shadow_direction,omitempty"`
	ShadowEvalHourUnix  int64   `json:"shadow_eval_hour_unix,omitempty"`
	ShadowEntryRefPrice float64 `json:"shadow_entry_ref_price,omitempty"`
	ShadowStopDistance  float64 `json:"shadow_stop_distance,omitempty"`
	// Revised AI500 funnel (Stage 0+1+2) validation metadata, serialized into
	// the existing decision_records.candidate_meta JSON TEXT column (no DDL).
	FunnelRegime       string  `json:"funnel_regime,omitempty"`
	FunnelRegimeDetail string  `json:"funnel_regime_detail,omitempty"`
	FunnelArchetype    string  `json:"funnel_archetype,omitempty"`
	FunnelStage1Score  float64 `json:"funnel_s1_score,omitempty"`
	FunnelStage2Score  float64 `json:"funnel_s2_score,omitempty"`
	FunnelGates        string  `json:"funnel_gates,omitempty"`
	FunnelShortClimax  bool    `json:"funnel_s4_climax,omitempty"`
}

// AccountSnapshot account state snapshot
type AccountSnapshot struct {
	TotalBalance          float64 `json:"total_balance"`
	AvailableBalance      float64 `json:"available_balance"`
	TotalUnrealizedProfit float64 `json:"total_unrealized_profit"`
	PositionCount         int     `json:"position_count"`
	MarginUsedPct         float64 `json:"margin_used_pct"`
	InitialBalance        float64 `json:"initial_balance"`
}

// PositionSnapshot position snapshot
type PositionSnapshot struct {
	Symbol           string  `json:"symbol"`
	Side             string  `json:"side"`
	PositionAmt      float64 `json:"position_amt"`
	EntryPrice       float64 `json:"entry_price"`
	MarkPrice        float64 `json:"mark_price"`
	UnrealizedProfit float64 `json:"unrealized_profit"`
	Leverage         float64 `json:"leverage"`
	LiquidationPrice float64 `json:"liquidation_price"`
}

// DecisionAction decision action
type DecisionAction struct {
	Action     string    `json:"action"`
	Symbol     string    `json:"symbol"`
	Quantity   float64   `json:"quantity"`
	Leverage   int       `json:"leverage"`
	Price      float64   `json:"price"`
	StopLoss   float64   `json:"stop_loss,omitempty"`   // Stop loss price
	TakeProfit float64   `json:"take_profit,omitempty"` // Take profit price
	Confidence int       `json:"confidence,omitempty"`  // AI confidence (0-100)
	Reasoning  string    `json:"reasoning,omitempty"`   // Brief reasoning
	OrderID    int64     `json:"order_id"`
	Timestamp  time.Time `json:"timestamp"`
	Success    bool      `json:"success"`
	Error      string    `json:"error"`
	// Blocked (P44) marks an action that a deterministic gate
	// (trade throttle, daily-loss breaker) refused before execution.
	// Blocked actions are policy outcomes, not execution failures:
	// the cycle summary does not count them as failed.
	Blocked bool `json:"blocked,omitempty"`
}

// Statistics statistics information
type Statistics struct {
	TotalCycles         int `json:"total_cycles"`
	SuccessfulCycles    int `json:"successful_cycles"`
	FailedCycles        int `json:"failed_cycles"`
	TotalOpenPositions  int `json:"total_open_positions"`
	TotalClosePositions int `json:"total_close_positions"`
}

// NewDecisionStore creates a new DecisionStore
func NewDecisionStore(db *gorm.DB) *DecisionStore {
	return &DecisionStore{db: db}
}

// initTables initializes AI decision log tables
func (s *DecisionStore) initTables() error {
	// For PostgreSQL with existing table, skip AutoMigrate
	if s.db.Dialector.Name() == "postgres" {
		var tableExists int64
		s.db.Raw(`SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'decision_records'`).Scan(&tableExists)
		if tableExists > 0 {
			// P32/#6: an existing Postgres table predating P30 never
			// gained candidate_meta (the early return skipped every
			// later column). Add new columns idempotently, mirroring
			// the users-table pattern.
			for _, col := range []string{
				"candidate_meta",
				// P2-T2 (MF-27): additive structured columns.
				"cycle_skip_reason",
				"dropped_decisions_json",
				"account_state_json",
				"positions_json",
			} {
				if err := s.db.Exec(`ALTER TABLE decision_records ADD COLUMN IF NOT EXISTS ` + col + ` TEXT NOT NULL DEFAULT ''`).Error; err != nil {
					return err
				}
			}
			return nil
		}
	}
	return s.db.AutoMigrate(&DecisionRecordDB{})
}

// toRecord converts DB model to API struct
func (db *DecisionRecordDB) toRecord() *DecisionRecord {
	record := &DecisionRecord{
		ID:                  db.ID,
		TraderID:            db.TraderID,
		CycleNumber:         db.CycleNumber,
		Timestamp:           db.Timestamp,
		SystemPrompt:        db.SystemPrompt,
		InputPrompt:         db.InputPrompt,
		CoTTrace:            db.CoTTrace,
		DecisionJSON:        db.DecisionJSON,
		RawResponse:         db.RawResponse,
		Success:             db.Success,
		ErrorMessage:        db.ErrorMessage,
		AIRequestDurationMs: db.AIRequestDurationMs,
		InputTokens:         db.InputTokens,
		OutputTokens:        db.OutputTokens,
		TotalTokens:         db.TotalTokens,

		CycleSkipReason:      db.CycleSkipReason,
		DroppedDecisionsJSON: db.DroppedDecisionsJSON,
	}
	if db.AccountStateJSON != "" {
		json.Unmarshal([]byte(db.AccountStateJSON), &record.AccountState)
	}
	if db.PositionsJSON != "" {
		json.Unmarshal([]byte(db.PositionsJSON), &record.Positions)
	}
	json.Unmarshal([]byte(db.CandidateCoins), &record.CandidateCoins)
	if db.CandidateSources != "" {
		json.Unmarshal([]byte(db.CandidateSources), &record.CandidateSources)
	}
	if db.CandidateMeta != "" {
		json.Unmarshal([]byte(db.CandidateMeta), &record.CandidateMeta)
	}
	json.Unmarshal([]byte(db.ExecutionLog), &record.ExecutionLog)
	json.Unmarshal([]byte(db.Decisions), &record.Decisions)
	return record
}

// LogDecision logs decision
func (s *DecisionStore) LogDecision(record *DecisionRecord) error {
	if record.Timestamp.IsZero() {
		record.Timestamp = time.Now().UTC()
	} else {
		record.Timestamp = record.Timestamp.UTC()
	}

	// Serialize arrays to JSON
	candidateCoinsJSON, _ := json.Marshal(record.CandidateCoins)
	candidateSourcesJSON, _ := json.Marshal(record.CandidateSources)
	candidateMetaJSON, _ := json.Marshal(record.CandidateMeta)
	executionLogJSON, _ := json.Marshal(record.ExecutionLog)
	decisionsJSON, _ := json.Marshal(record.Decisions)
	accountStateJSON, _ := json.Marshal(record.AccountState)
	positions := record.Positions
	if positions == nil {
		positions = []PositionSnapshot{}
	}
	positionsJSON, _ := json.Marshal(positions)

	dbRecord := &DecisionRecordDB{
		TraderID:            record.TraderID,
		CycleNumber:         record.CycleNumber,
		Timestamp:           record.Timestamp,
		SystemPrompt:        record.SystemPrompt,
		InputPrompt:         record.InputPrompt,
		CoTTrace:            record.CoTTrace,
		DecisionJSON:        record.DecisionJSON,
		RawResponse:         record.RawResponse,
		CandidateCoins:      string(candidateCoinsJSON),
		CandidateSources:    string(candidateSourcesJSON),
		CandidateMeta:       string(candidateMetaJSON),
		ExecutionLog:        string(executionLogJSON),
		Decisions:           string(decisionsJSON),
		Success:             record.Success,
		ErrorMessage:        record.ErrorMessage,
		AIRequestDurationMs: record.AIRequestDurationMs,
		InputTokens:         record.InputTokens,
		OutputTokens:        record.OutputTokens,
		TotalTokens:         record.TotalTokens,

		CycleSkipReason:      record.CycleSkipReason,
		DroppedDecisionsJSON: record.DroppedDecisionsJSON,
		AccountStateJSON:     string(accountStateJSON),
		PositionsJSON:        string(positionsJSON),
	}

	if err := s.db.Create(dbRecord).Error; err != nil {
		return fmt.Errorf("failed to insert decision record: %w", err)
	}
	record.ID = dbRecord.ID
	return nil
}

// ListRecordsAfter returns decision records with ID greater than afterID,
// oldest first. Used by the signal scorer (P9b) to seed score rows for new
// decision cycles without rescanning history.
func (s *DecisionStore) ListRecordsAfter(afterID int64, limit int) ([]*DecisionRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	var dbRecords []*DecisionRecordDB
	err := s.db.Where("id > ?", afterID).Order("id ASC").Limit(limit).Find(&dbRecords).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list decision records after %d: %w", afterID, err)
	}
	records := make([]*DecisionRecord, len(dbRecords))
	for i, db := range dbRecords {
		records[i] = db.toRecord()
	}
	return records, nil
}

// MaxRecordID returns the largest decision record ID (0 when empty).
func (s *DecisionStore) MaxRecordID() (int64, error) {
	var maxID *int64
	err := s.db.Model(&DecisionRecordDB{}).Select("MAX(id)").Scan(&maxID).Error
	if err != nil {
		return 0, fmt.Errorf("failed to query max decision record id: %w", err)
	}
	if maxID == nil {
		return 0, nil
	}
	return *maxID, nil
}

// GetLatestRecords gets the latest N records for specified trader (sorted by time in ascending order: old to new)
func (s *DecisionStore) GetLatestRecords(traderID string, n int) ([]*DecisionRecord, error) {
	var dbRecords []*DecisionRecordDB
	err := s.db.Where("trader_id = ?", traderID).
		Order("timestamp DESC").
		Limit(n).
		Find(&dbRecords).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query decision records: %w", err)
	}

	records := make([]*DecisionRecord, len(dbRecords))
	for i, db := range dbRecords {
		records[i] = db.toRecord()
	}

	// Reverse array to sort time from old to new
	for i, j := 0, len(records)-1; i < j; i, j = i+1, j-1 {
		records[i], records[j] = records[j], records[i]
	}

	return records, nil
}

// GetAllLatestRecords gets the latest N records for all traders
func (s *DecisionStore) GetAllLatestRecords(n int) ([]*DecisionRecord, error) {
	var dbRecords []*DecisionRecordDB
	err := s.db.Order("timestamp DESC").Limit(n).Find(&dbRecords).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query decision records: %w", err)
	}

	records := make([]*DecisionRecord, len(dbRecords))
	for i, db := range dbRecords {
		records[i] = db.toRecord()
	}

	// Reverse array
	for i, j := 0, len(records)-1; i < j; i, j = i+1, j-1 {
		records[i], records[j] = records[j], records[i]
	}

	return records, nil
}

// GetRecordsByDate gets all records for a specified trader on a specified date
func (s *DecisionStore) GetRecordsByDate(traderID string, date time.Time) ([]*DecisionRecord, error) {
	dateStr := date.Format("2006-01-02")

	var dbRecords []*DecisionRecordDB
	err := s.db.Where("trader_id = ? AND DATE(timestamp) = ?", traderID, dateStr).
		Order("timestamp ASC").
		Find(&dbRecords).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query decision records: %w", err)
	}

	records := make([]*DecisionRecord, len(dbRecords))
	for i, db := range dbRecords {
		records[i] = db.toRecord()
	}

	return records, nil
}

// CleanOldRecords cleans old records from N days ago
func (s *DecisionStore) CleanOldRecords(traderID string, days int) (int64, error) {
	cutoffTime := time.Now().AddDate(0, 0, -days)

	result := s.db.Where("trader_id = ? AND timestamp < ?", traderID, cutoffTime).
		Delete(&DecisionRecordDB{})
	if result.Error != nil {
		return 0, fmt.Errorf("failed to clean old records: %w", result.Error)
	}
	return result.RowsAffected, nil
}

// GetStatistics gets statistics information for specified trader
func (s *DecisionStore) GetStatistics(traderID string) (*Statistics, error) {
	stats := &Statistics{}

	var totalCount, successCount int64
	s.db.Model(&DecisionRecordDB{}).Where("trader_id = ?", traderID).Count(&totalCount)
	s.db.Model(&DecisionRecordDB{}).Where("trader_id = ? AND success = ?", traderID, true).Count(&successCount)

	stats.TotalCycles = int(totalCount)
	stats.SuccessfulCycles = int(successCount)
	stats.FailedCycles = stats.TotalCycles - stats.SuccessfulCycles

	// Count from trader_positions table using raw query for cross-table.
	// P2-T2 (MF-40): TotalOpenPositions counts OPEN rows only (it used
	// to count every row ever written, OPEN + CLOSED).
	s.db.Raw("SELECT COUNT(*) FROM trader_positions WHERE trader_id = ? AND status = 'OPEN'", traderID).Scan(&stats.TotalOpenPositions)
	s.db.Raw("SELECT COUNT(*) FROM trader_positions WHERE trader_id = ? AND status = 'CLOSED'", traderID).Scan(&stats.TotalClosePositions)

	return stats, nil
}

// GetAllStatistics gets statistics information for all traders
func (s *DecisionStore) GetAllStatistics() (*Statistics, error) {
	stats := &Statistics{}

	var totalCount, successCount int64
	s.db.Model(&DecisionRecordDB{}).Count(&totalCount)
	s.db.Model(&DecisionRecordDB{}).Where("success = ?", true).Count(&successCount)

	stats.TotalCycles = int(totalCount)
	stats.SuccessfulCycles = int(successCount)
	stats.FailedCycles = stats.TotalCycles - stats.SuccessfulCycles

	// Count from trader_positions table
	s.db.Raw("SELECT COUNT(*) FROM trader_positions WHERE status = 'OPEN'").Scan(&stats.TotalOpenPositions)
	s.db.Raw("SELECT COUNT(*) FROM trader_positions WHERE status = 'CLOSED'").Scan(&stats.TotalClosePositions)

	return stats, nil
}

// GetLastCycleNumber gets the last cycle number for specified trader
func (s *DecisionStore) GetLastCycleNumber(traderID string) (int, error) {
	var cycleNumber *int
	err := s.db.Model(&DecisionRecordDB{}).
		Where("trader_id = ?", traderID).
		Select("MAX(cycle_number)").
		Scan(&cycleNumber).Error
	if err != nil {
		return 0, err
	}
	if cycleNumber == nil {
		return 0, nil
	}
	return *cycleNumber, nil
}

// ── AI cost aggregation (P9c) ────────────────────────────────────────────
//
// Burn-rate only, by design: AiT's EstimateRunway divided a provider
// balance by recent spend, but no LLM provider client in this codebase
// exposes a balance the code can fetch (the only GetBalance is the
// exchange trading account), and per-model price tables are deliberately
// NOT hardcoded. So the cost surface reports token burn — today / last
// 7 days, per-decision averages, latency, decisions per day — and no
// money figure is invented.

// DecisionCostWindow aggregates decision records over one time window.
// Averages are computed over MEASURED records only: total_tokens = 0
// means the provider returned no usage for that cycle (see the token
// fields on DecisionRecord), and folding those in as zeros would
// understate the true per-decision cost.
type DecisionCostWindow struct {
	Decisions            int     `json:"decisions"`
	MeasuredDecisions    int     `json:"measured_decisions"`
	TotalTokens          int64   `json:"total_tokens"`
	InputTokens          int64   `json:"input_tokens"`
	OutputTokens         int64   `json:"output_tokens"`
	AvgTokensPerDecision float64 `json:"avg_tokens_per_decision"`
	AvgLatencyMs         float64 `json:"avg_latency_ms"`
}

// DecisionCostStats is the per-trader AI burn-rate summary.
type DecisionCostStats struct {
	TraderID        string             `json:"trader_id"`
	Today           DecisionCostWindow `json:"today"`
	Last7Days       DecisionCostWindow `json:"last_7_days"`
	DecisionsPerDay float64            `json:"decisions_per_day"` // last-7d average
	TokensPerDay    float64            `json:"tokens_per_day"`    // last-7d burn rate
}

type costAggRow struct {
	Decisions   int   `gorm:"column:decisions"`
	Measured    int   `gorm:"column:measured"`
	TotalTokens int64 `gorm:"column:total_tokens"`
	InputTokens int64 `gorm:"column:input_tokens"`
	OutputTok   int64 `gorm:"column:output_tokens"`
	LatencySum  int64 `gorm:"column:latency_sum"`
	LatencyN    int   `gorm:"column:latency_n"`
}

func (s *DecisionStore) costWindow(traderID string, since time.Time) (DecisionCostWindow, error) {
	var row costAggRow
	err := s.db.Model(&DecisionRecordDB{}).
		Select(`COUNT(*) AS decisions,
			COALESCE(SUM(CASE WHEN total_tokens > 0 THEN 1 ELSE 0 END), 0) AS measured,
			COALESCE(SUM(total_tokens), 0) AS total_tokens,
			COALESCE(SUM(input_tokens), 0) AS input_tokens,
			COALESCE(SUM(output_tokens), 0) AS output_tokens,
			COALESCE(SUM(ai_request_duration_ms), 0) AS latency_sum,
			COALESCE(SUM(CASE WHEN ai_request_duration_ms > 0 THEN 1 ELSE 0 END), 0) AS latency_n`).
		Where("trader_id = ? AND timestamp >= ?", traderID, since).
		Scan(&row).Error
	if err != nil {
		return DecisionCostWindow{}, fmt.Errorf("failed to aggregate decision costs: %w", err)
	}
	w := DecisionCostWindow{
		Decisions:         row.Decisions,
		MeasuredDecisions: row.Measured,
		TotalTokens:       row.TotalTokens,
		InputTokens:       row.InputTokens,
		OutputTokens:      row.OutputTok,
	}
	if row.Measured > 0 {
		w.AvgTokensPerDecision = float64(row.TotalTokens) / float64(row.Measured)
	}
	if row.LatencyN > 0 {
		w.AvgLatencyMs = float64(row.LatencySum) / float64(row.LatencyN)
	}
	return w, nil
}

// CostStats aggregates a trader's AI usage: today's window (UTC) and the
// trailing 7 days, plus per-day burn rates derived from the 7-day window.
func (s *DecisionStore) CostStats(traderID string, now time.Time) (*DecisionCostStats, error) {
	now = now.UTC()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	today, err := s.costWindow(traderID, dayStart)
	if err != nil {
		return nil, err
	}
	week, err := s.costWindow(traderID, now.AddDate(0, 0, -7))
	if err != nil {
		return nil, err
	}
	return &DecisionCostStats{
		TraderID:        traderID,
		Today:           today,
		Last7Days:       week,
		DecisionsPerDay: float64(week.Decisions) / 7,
		TokensPerDay:    float64(week.TotalTokens) / 7,
	}, nil
}
