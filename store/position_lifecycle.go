package store

import (
	"fmt"
	"time"

	"gorm.io/gorm"
)

// Position lifecycle states. A row is born as an intent (written before the
// order goes out), becomes open when the fill is reconciled from the
// position book, and ends closed or failed. Rows the reconciler finds on
// the exchange without a preceding intent are born open with Origin
// "adopted" (manual trades, grid trades, sync gaps) — mirroring the
// record-level adoption idea from AiT's lifecycle table, without importing
// any of AiT's protector rules.
const (
	LifecycleStateIntent = "intent"
	LifecycleStateOpen   = "open"
	LifecycleStateClosed = "closed"
	LifecycleStateFailed = "failed"

	LifecycleOriginIntent  = "intent"
	LifecycleOriginAdopted = "adopted"

	LifecycleExitModeP47 = "p47"
)

// PositionLifecycle is one row per position, intent → open → closed.
// Plan fields are written BEFORE order placement so a crash between fill
// and bookkeeping can never lose what the trader meant to do; protection
// state (the drawdown monitor's peak tracking) is persisted here so a
// restart resumes peaks instead of re-arming from zero.
type PositionLifecycle struct {
	ID           int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	TraderID     string `gorm:"column:trader_id;not null;index:idx_lifecycle_trader_state" json:"trader_id"`
	ExchangeID   string `gorm:"column:exchange_id;not null;default:''" json:"exchange_id"`
	ExchangeType string `gorm:"column:exchange_type;not null;default:''" json:"exchange_type"`
	Symbol       string `gorm:"column:symbol;not null;index:idx_lifecycle_symbol_side" json:"symbol"` // normalized, as in trader_positions
	Side         string `gorm:"column:side;not null;index:idx_lifecycle_symbol_side" json:"side"`      // LONG | SHORT
	Origin       string `gorm:"column:origin;not null;default:intent" json:"origin"`                   // intent | adopted
	State        string `gorm:"column:state;not null;default:intent;index:idx_lifecycle_trader_state" json:"state"`

	// Plan, captured at intent time (zero for adopted rows).
	PlannedEntryPrice float64 `gorm:"column:planned_entry_price;default:0" json:"planned_entry_price"` // reference price when the intent was written
	PlannedQuantity   float64 `gorm:"column:planned_quantity;default:0" json:"planned_quantity"`
	Leverage          int     `gorm:"column:leverage;default:0" json:"leverage"`
	StopLoss          float64 `gorm:"column:stop_loss;default:0" json:"stop_loss"`
	TakeProfit        float64 `gorm:"column:take_profit;default:0" json:"take_profit"`
	EntryOrderID      string  `gorm:"column:entry_order_id;default:''" json:"entry_order_id"`
	EntryClientID     string  `gorm:"column:entry_client_id;default:''" json:"entry_client_id"`
	StopConfirmed     bool    `gorm:"column:stop_confirmed;default:false" json:"stop_confirmed"`

	// Fill, backfilled by reconciliation from trader_positions.
	PositionID int64   `gorm:"column:position_id;default:0;index" json:"position_id"` // trader_positions.id, 0 until matched
	EntryPrice float64 `gorm:"column:entry_price;default:0" json:"entry_price"`
	Quantity   float64 `gorm:"column:quantity;default:0" json:"quantity"`
	EntryTime  int64   `gorm:"column:entry_time;default:0" json:"entry_time"` // Unix milliseconds UTC

	// Protection state persisted for the drawdown monitor: the leveraged
	// peak PnL% the in-memory peakPnLCache tracks, plus the price-basis
	// peak and the mark price at which it was observed.
	PeakPnLPct      float64   `gorm:"column:peak_pnl_pct;default:0" json:"peak_pnl_pct"`
	PeakPricePnLPct float64   `gorm:"column:peak_price_pnl_pct;default:0" json:"peak_price_pnl_pct"`
	PeakPrice       float64   `gorm:"column:peak_price;default:0" json:"peak_price"`
	PeakUpdatedAt   time.Time `gorm:"column:peak_updated_at" json:"peak_updated_at"`

	// P44 protector state, persisted so a restart resumes mid-plan:
	// stage 0 = untouched, 1 = partial banked / breakeven armed,
	// 2 = trailing. ProtectorStopPrice is the last stop the protector
	// placed (0 = the planned stop still stands); ProtectorPeakR is
	// the highest R multiple observed (peak price vs planned stop).
	ProtectorStage     int     `gorm:"column:protector_stage;default:0" json:"protector_stage"`
	ProtectorStopPrice float64 `gorm:"column:protector_stop_price;default:0" json:"protector_stop_price"`
	ProtectorPeakR     float64 `gorm:"column:protector_peak_r;default:0" json:"protector_peak_r"`

	// P47 right-tail exit mode state (empty/0 when p47_exit_mode is off).
	ExitMode   string `gorm:"column:exit_mode;default:''" json:"exit_mode"`     // "" | "p47"
	TimeExitAt int64  `gorm:"column:time_exit_at;default:0" json:"time_exit_at"` // Unix milliseconds UTC
	SLOrderID  string `gorm:"column:sl_order_id;default:''" json:"sl_order_id"`   // Reconciled exchange SL order/algo ID

	// Multi-route bucket attribution (§5.3 #1, empty/0 under default-off paths).
	BucketID       string `gorm:"column:bucket_id;not null;default:''" json:"bucket_id,omitempty"`
	ShadowSignalID int64  `gorm:"column:shadow_signal_id;not null;default:0" json:"shadow_signal_id,omitempty"`

	// Close, mirrored from the matched trader_positions row when it closes
	// (or marked closed_external when the position vanishes from the live
	// book without a book row — exit price is then the last observed mark
	// and RealizedPnL is the gross price-difference PnL).
	ExitPrice   float64 `gorm:"column:exit_price;default:0" json:"exit_price"`
	ExitTime    int64   `gorm:"column:exit_time;default:0" json:"exit_time"` // Unix milliseconds UTC
	ExitOrderID string  `gorm:"column:exit_order_id;default:''" json:"exit_order_id"`
	CloseReason string  `gorm:"column:close_reason;default:''" json:"close_reason"`
	RealizedPnL float64 `gorm:"column:realized_pnl;default:0" json:"realized_pnl"` // gross price PnL, as in TraderPosition.RealizedPnL
	Fee         float64 `gorm:"column:fee;default:0" json:"fee"`                   // total position fee, as in TraderPosition.Fee
	// FundingFee mirrors TraderPosition.FundingFee (P2-T3 / MF-37): settled
	// FUNDING_FEE attributed while open, signed cost (+ paid, - rebate).
	FundingFee  float64 `gorm:"column:funding_fee;not null;default:0" json:"funding_fee"`
	FailReason  string  `gorm:"column:fail_reason;default:''" json:"fail_reason"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (PositionLifecycle) TableName() string { return "position_lifecycles" }

// PositionLifecycleStore persists position lifecycle rows.
type PositionLifecycleStore struct {
	db *gorm.DB
}

// NewPositionLifecycleStore creates a new PositionLifecycleStore.
func NewPositionLifecycleStore(db *gorm.DB) *PositionLifecycleStore {
	return &PositionLifecycleStore{db: db}
}

func (s *PositionLifecycleStore) initTables() error {
	// For PostgreSQL with existing table, skip AutoMigrate
	if s.db.Dialector.Name() == "postgres" {
		var tableExists int64
		s.db.Raw(`SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'position_lifecycles'`).Scan(&tableExists)
		if tableExists > 0 {
			// P44 audit F-14: an existing Postgres table predating
			// P44 never gained the protector columns (the early
			// return skipped every later column). Add them
			// idempotently, mirroring the decision_records pattern.
			err := s.db.Exec(`ALTER TABLE position_lifecycles
				ADD COLUMN IF NOT EXISTS protector_stage INTEGER NOT NULL DEFAULT 0,
				ADD COLUMN IF NOT EXISTS protector_stop_price DOUBLE PRECISION NOT NULL DEFAULT 0,
				ADD COLUMN IF NOT EXISTS protector_peak_r DOUBLE PRECISION NOT NULL DEFAULT 0,
				ADD COLUMN IF NOT EXISTS exit_mode TEXT NOT NULL DEFAULT '',
				ADD COLUMN IF NOT EXISTS time_exit_at BIGINT NOT NULL DEFAULT 0,
				ADD COLUMN IF NOT EXISTS sl_order_id TEXT NOT NULL DEFAULT '',
				ADD COLUMN IF NOT EXISTS bucket_id TEXT NOT NULL DEFAULT '',
				ADD COLUMN IF NOT EXISTS shadow_signal_id BIGINT NOT NULL DEFAULT 0,
				ADD COLUMN IF NOT EXISTS entry_client_id TEXT NOT NULL DEFAULT '',
				ADD COLUMN IF NOT EXISTS stop_confirmed BOOLEAN NOT NULL DEFAULT FALSE,
				ADD COLUMN IF NOT EXISTS funding_fee DOUBLE PRECISION NOT NULL DEFAULT 0`).Error
			if err != nil {
				return err
			}
			_ = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_lifecycle_trader_state_exit ON position_lifecycles(trader_id, state, exit_time DESC)`).Error
			return nil
		}
	}
	if err := s.db.AutoMigrate(&PositionLifecycle{}); err != nil {
		return err
	}
	_ = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_lifecycle_trader_state_exit ON position_lifecycles(trader_id, state, exit_time DESC)`).Error
	return nil
}

// CreateIntent inserts a new lifecycle row in state "intent".
func (s *PositionLifecycleStore) CreateIntent(lc *PositionLifecycle) error {
	lc.State = LifecycleStateIntent
	if lc.Origin == "" {
		lc.Origin = LifecycleOriginIntent
	}
	if err := s.db.Create(lc).Error; err != nil {
		return fmt.Errorf("failed to create position lifecycle intent: %w", err)
	}
	return nil
}

// CreateAdopted inserts a lifecycle row that is already open (no intent was
// ever written for it — manual/grid/external position).
func (s *PositionLifecycleStore) CreateAdopted(lc *PositionLifecycle) error {
	lc.State = LifecycleStateOpen
	lc.Origin = LifecycleOriginAdopted
	if err := s.db.Create(lc).Error; err != nil {
		return fmt.Errorf("failed to create adopted position lifecycle: %w", err)
	}
	return nil
}

// OldestOpenIntent returns the oldest unfilled intent for trader+symbol+side.
func (s *PositionLifecycleStore) OldestOpenIntent(traderID, symbol, side string) (*PositionLifecycle, error) {
	var lc PositionLifecycle
	err := s.db.Where("trader_id = ? AND symbol = ? AND side = ? AND state = ?",
		traderID, symbol, side, LifecycleStateIntent).
		Order("created_at ASC").First(&lc).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query open intent: %w", err)
	}
	return &lc, nil
}

// OpenBySymbolSide returns the open lifecycle row for trader+symbol+side.
func (s *PositionLifecycleStore) OpenBySymbolSide(traderID, symbol, side string) (*PositionLifecycle, error) {
	var lc PositionLifecycle
	err := s.db.Where("trader_id = ? AND symbol = ? AND side = ? AND state = ?",
		traderID, symbol, side, LifecycleStateOpen).
		Order("created_at DESC, id DESC").First(&lc).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query open lifecycle: %w", err)
	}
	return &lc, nil
}

// GetByPositionID returns the lifecycle row matched to a trader_positions id.
func (s *PositionLifecycleStore) GetByPositionID(positionID int64) (*PositionLifecycle, error) {
	if positionID <= 0 {
		return nil, nil
	}
	var lc PositionLifecycle
	err := s.db.Where("position_id = ?", positionID).First(&lc).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query lifecycle by position: %w", err)
	}
	return &lc, nil
}

// ListActiveByTrader returns intent+open rows for a trader (reconciler input).
func (s *PositionLifecycleStore) ListActiveByTrader(traderID string) ([]*PositionLifecycle, error) {
	var rows []*PositionLifecycle
	err := s.db.Where("trader_id = ? AND state IN ?", traderID,
		[]string{LifecycleStateIntent, LifecycleStateOpen}).
		Order("created_at ASC").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list active lifecycles: %w", err)
	}
	return rows, nil
}

// ListByTrader returns the most recent lifecycle rows for a trader.
func (s *PositionLifecycleStore) ListByTrader(traderID string, limit int) ([]*PositionLifecycle, error) {
	if limit <= 0 {
		limit = 100
	}
	var rows []*PositionLifecycle
	err := s.db.Where("trader_id = ?", traderID).
		Order("created_at DESC").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list lifecycles: %w", err)
	}
	return rows, nil
}

func (s *PositionLifecycleStore) update(id int64, fields map[string]interface{}) error {
	if err := s.db.Model(&PositionLifecycle{}).Where("id = ?", id).Updates(fields).Error; err != nil {
		return fmt.Errorf("failed to update position lifecycle %d: %w", id, err)
	}
	return nil
}

// MarkFilled transitions an intent (or an unlinked adopted row) to open with
// the fill data reconciled from the position book. When positionID <= 0, any
// position_id already linked by syncLifecycles is preserved.
func (s *PositionLifecycleStore) MarkFilled(id int64, positionID int64, entryPrice, quantity float64, entryTimeMs int64, entryOrderID string) error {
	fields := map[string]interface{}{
		"state":       LifecycleStateOpen,
		"entry_price": entryPrice,
		"quantity":    quantity,
		"entry_time":  entryTimeMs,
	}
	if positionID > 0 {
		fields["position_id"] = positionID
	}
	if entryOrderID != "" {
		fields["entry_order_id"] = entryOrderID
	}
	return s.update(id, fields)
}

// LinkPosition attaches a trader_positions row to an open lifecycle that was
// adopted from the live book before the book row existed.
func (s *PositionLifecycleStore) LinkPosition(id int64, positionID int64, entryPrice, quantity float64, entryTimeMs int64, entryOrderID string) error {
	return s.update(id, map[string]interface{}{
		"position_id":    positionID,
		"entry_price":    entryPrice,
		"quantity":       quantity,
		"entry_time":     entryTimeMs,
		"entry_order_id": entryOrderID,
	})
}

// MarkClosed transitions an open row to closed with exit/outcome data.
func (s *PositionLifecycleStore) MarkClosed(id int64, exitPrice float64, exitTimeMs int64, exitOrderID, closeReason string, realizedPnL, fee float64) error {
	return s.update(id, map[string]interface{}{
		"state":        LifecycleStateClosed,
		"exit_price":   exitPrice,
		"exit_time":    exitTimeMs,
		"exit_order_id": exitOrderID,
		"close_reason": closeReason,
		"realized_pnl": realizedPnL,
		"fee":          fee,
	})
}

// MarkFailed transitions an intent to failed (order rejected, or no fill
// reconciled within the intent TTL).
func (s *PositionLifecycleStore) MarkFailed(id int64, reason string) error {
	return s.update(id, map[string]interface{}{
		"state":       LifecycleStateFailed,
		"fail_reason": reason,
	})
}

// UpdateProtector persists the P44 protector's stage, active stop and
// peak R for an open row.
func (s *PositionLifecycleStore) UpdateProtector(id int64, stage int, stopPrice, peakR float64) error {
	return s.update(id, map[string]interface{}{
		"protector_stage":      stage,
		"protector_stop_price": stopPrice,
		"protector_peak_r":     peakR,
	})
}

// UpdatePeak persists the drawdown monitor's peak tracking for an open row.
// Callers only invoke it when the peak actually moved, so the write rate is
// bounded by peak changes, not by the monitor tick.
func (s *PositionLifecycleStore) UpdatePeak(id int64, peakPnLPct, peakPricePnLPct, peakPrice float64) error {
	return s.update(id, map[string]interface{}{
		"peak_pnl_pct":       peakPnLPct,
		"peak_price_pnl_pct": peakPricePnLPct,
		"peak_price":         peakPrice,
		"peak_updated_at":    time.Now().UTC(),
	})
}

// UpdateEntryOrderID records the exchange order ID on an intent row immediately
// after order submission (e.g. a resting P47 Post-Only limit order) so a restart
// can locate or cancel it cleanly.
func (s *PositionLifecycleStore) UpdateEntryOrderID(id int64, entryOrderID string) error {
	return s.update(id, map[string]interface{}{
		"entry_order_id": entryOrderID,
	})
}

// UpdateEntryClientID persists the deterministic clientOrderId on an intent row
// BEFORE submitting the entry order so an ambiguous HTTP timeout can look up
// whether the exchange accepted the order via OrigClientOrderID.
func (s *PositionLifecycleStore) UpdateEntryClientID(id int64, entryClientID string) error {
	return s.update(id, map[string]interface{}{
		"entry_client_id": entryClientID,
	})
}

// UpdateStopConfirmed records whether a protective stop-loss order is currently
// confirmed live on the exchange for this lifecycle row.
func (s *PositionLifecycleStore) UpdateStopConfirmed(id int64, confirmed bool) error {
	return s.update(id, map[string]interface{}{
		"stop_confirmed": confirmed,
	})
}

// UpdateP47State persists P47 right-tail exit metadata (exit mode marker,
// time-exit deadline, reconciled SL algo order ID, and optionally the
// fill-anchored 1R stop price when stopLoss > 0).
func (s *PositionLifecycleStore) UpdateP47State(id int64, exitMode string, timeExitAt int64, slOrderID string, stopLoss float64) error {
	fields := map[string]interface{}{
		"exit_mode":    exitMode,
		"time_exit_at": timeExitAt,
		"sl_order_id":  slOrderID,
	}
	if stopLoss > 0 {
		fields["stop_loss"] = stopLoss
	}
	return s.update(id, fields)
}

// UpdateRouteAttribution persists multi-route bucket_id and shadow_signal_id
// attribution on a position lifecycle row (§5.3 #1).
func (s *PositionLifecycleStore) UpdateRouteAttribution(id int64, bucketID string, shadowSignalID int64) error {
	return s.update(id, map[string]interface{}{
		"bucket_id":        bucketID,
		"shadow_signal_id": shadowSignalID,
	})
}

// ListRecentStopLossCloses returns closed lifecycle rows for traderID whose
// close_reason is "stop_loss" and exit_time >= sinceUnixMs, backing §7.2 #2's
// 6h cross-bucket post-stop live cooldown.
func (s *PositionLifecycleStore) ListRecentStopLossCloses(traderID string, sinceUnixMs int64) ([]*PositionLifecycle, error) {
	var rows []*PositionLifecycle
	err := s.db.Where("trader_id = ? AND state = ? AND close_reason = ? AND exit_time >= ?",
		traderID, LifecycleStateClosed, "stop_loss", sinceUnixMs).
		Order("exit_time DESC").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list recent stop_loss lifecycles: %w", err)
	}
	return rows, nil
}

// ListClosedSince returns full-exit closed lifecycle rows for traderID with
// exit_time >= sinceUnixMs, ordered newest first via idx_lifecycle_trader_state_exit.
func (s *PositionLifecycleStore) ListClosedSince(traderID string, sinceUnixMs int64) ([]*PositionLifecycle, error) {
	var rows []*PositionLifecycle
	err := s.db.Where("trader_id = ? AND state = ? AND exit_time >= ?",
		traderID, LifecycleStateClosed, sinceUnixMs).
		Order("exit_time DESC").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list closed lifecycles since %d: %w", sinceUnixMs, err)
	}
	return rows, nil
}

// LatestClosedExitTimeBySymbolSide returns the newest full-exit timestamp (ms UTC)
// >= sinceUnixMs for (traderID, symbol, side), or 0 when no matching closed
// lifecycle exists.
func (s *PositionLifecycleStore) LatestClosedExitTimeBySymbolSide(traderID string, symbols []string, sides []string, sinceUnixMs int64) (int64, error) {
	if len(symbols) == 0 || len(sides) == 0 {
		return 0, nil
	}
	var lc PositionLifecycle
	err := s.db.Select("exit_time").
		Where("trader_id = ? AND state = ? AND exit_time >= ? AND symbol IN ? AND side IN ?",
			traderID, LifecycleStateClosed, sinceUnixMs, symbols, sides).
		Order("exit_time DESC").
		First(&lc).Error
	if err == gorm.ErrRecordNotFound {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("failed to query latest closed lifecycle exit_time: %w", err)
	}
	return lc.ExitTime, nil
}
