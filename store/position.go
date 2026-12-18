package store

import (
	"fmt"
	"math"
	"nofx/logger"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// adaptivePriceRound rounds a price based on its magnitude to preserve meaningful precision.
// For small prices (like meme coins), it preserves more decimal places.
// It detects the number of decimal places needed from the reference price(s).
func adaptivePriceRound(price float64, referencePrices ...float64) float64 {
	if price == 0 {
		return 0
	}

	// Find the minimum magnitude among all prices (including the price itself)
	minMagnitude := math.Abs(price)
	for _, ref := range referencePrices {
		if ref > 0 && ref < minMagnitude {
			minMagnitude = ref
		}
	}

	// Determine decimal places needed based on price magnitude
	// For price 0.000000541, we need ~15 decimal places
	// For price 0.0001, we need ~8 decimal places
	// For price 1.0, we need ~4 decimal places
	var multiplier float64
	switch {
	case minMagnitude < 0.000001: // Ultra small (meme coins like CHEEMS, SHIB)
		multiplier = 1e15 // 15 decimal places
	case minMagnitude < 0.0001: // Very small (PEPE, FLOKI)
		multiplier = 1e12 // 12 decimal places
	case minMagnitude < 0.01: // Small
		multiplier = 1e10 // 10 decimal places
	case minMagnitude < 1: // Medium
		multiplier = 1e8 // 8 decimal places
	default: // Large
		multiplier = 1e6 // 6 decimal places
	}

	return math.Round(price*multiplier) / multiplier
}

// getPriceDecimalPlaces returns the number of decimal places in a price string
func getPriceDecimalPlaces(price float64) int {
	if price == 0 {
		return 0
	}
	s := strconv.FormatFloat(price, 'f', -1, 64)
	idx := strings.Index(s, ".")
	if idx == -1 {
		return 0
	}
	return len(s) - idx - 1
}

// formatDuration formats a duration
func formatDuration(d time.Duration) string {
	return formatDurationMs(d.Milliseconds())
}

// formatDurationMs formats a duration in milliseconds
func formatDurationMs(ms int64) string {
	seconds := ms / 1000
	minutes := seconds / 60
	hours := minutes / 60
	days := hours / 24

	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	if minutes < 60 {
		return fmt.Sprintf("%dm", minutes)
	}
	if hours < 24 {
		remainingMins := minutes % 60
		if remainingMins == 0 {
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dh%dm", hours, remainingMins)
	}
	remainingHours := hours % 24
	if remainingHours == 0 {
		return fmt.Sprintf("%dd", days)
	}
	return fmt.Sprintf("%dd%dh", days, remainingHours)
}

// TraderPosition position record
// All time fields use int64 millisecond timestamps (UTC) to avoid timezone issues
type TraderPosition struct {
	ID                 int64   `gorm:"primaryKey;autoIncrement" json:"id"`
	TraderID           string  `gorm:"column:trader_id;not null;index:idx_positions_trader" json:"trader_id"`
	ExchangeID         string  `gorm:"column:exchange_id;not null;default:'';index:idx_positions_exchange" json:"exchange_id"`
	ExchangeType       string  `gorm:"column:exchange_type;not null;default:''" json:"exchange_type"`
	ExchangePositionID string  `gorm:"column:exchange_position_id;not null;default:''" json:"exchange_position_id"`
	Symbol             string  `gorm:"column:symbol;not null" json:"symbol"`
	Side               string  `gorm:"column:side;not null" json:"side"`
	EntryQuantity      float64 `gorm:"column:entry_quantity;default:0" json:"entry_quantity"`
	Quantity           float64 `gorm:"column:quantity;not null" json:"quantity"`
	EntryPrice         float64 `gorm:"column:entry_price;not null" json:"entry_price"`
	EntryOrderID       string  `gorm:"column:entry_order_id;default:''" json:"entry_order_id"`
	EntryTime          int64   `gorm:"column:entry_time;not null;index:idx_positions_entry" json:"entry_time"` // Unix milliseconds UTC
	ExitPrice          float64 `gorm:"column:exit_price;default:0" json:"exit_price"`
	ExitOrderID        string  `gorm:"column:exit_order_id;default:''" json:"exit_order_id"`
	ExitTime           int64   `gorm:"column:exit_time;index:idx_positions_exit" json:"exit_time"` // Unix milliseconds UTC, 0 means not set
	RealizedPnL        float64 `gorm:"column:realized_pnl;default:0" json:"realized_pnl"`
	Fee                float64 `gorm:"column:fee;default:0" json:"fee"`
	// FundingFee is the settled Binance FUNDING_FEE attributed to this
	// position (P2-T3 / MF-37), signed COST: positive = fee paid,
	// negative = rebate received. Net PnL = RealizedPnL - Fee - FundingFee.
	FundingFee         float64 `gorm:"column:funding_fee;not null;default:0" json:"funding_fee"`
	Leverage           int     `gorm:"column:leverage;default:1" json:"leverage"`
	Status             string  `gorm:"column:status;default:OPEN;index:idx_positions_status" json:"status"`
	CloseReason        string  `gorm:"column:close_reason;default:''" json:"close_reason"`
	Source             string  `gorm:"column:source;default:system" json:"source"`
	CreatedAt          int64   `gorm:"column:created_at" json:"created_at"` // Unix milliseconds UTC
	UpdatedAt          int64   `gorm:"column:updated_at" json:"updated_at"` // Unix milliseconds UTC
}

// TableName returns the table name
func (TraderPosition) TableName() string {
	return "trader_positions"
}

// PositionStore position storage
type PositionStore struct {
	db *gorm.DB
}

// NewPositionStore creates position storage instance
func NewPositionStore(db *gorm.DB) *PositionStore {
	return &PositionStore{db: db}
}

// isPostgres checks if the database is PostgreSQL
func (s *PositionStore) isPostgres() bool {
	return s.db.Dialector.Name() == "postgres"
}

// InitTables initializes position tables
func (s *PositionStore) InitTables() error {
	// For PostgreSQL with existing table, skip AutoMigrate
	if s.isPostgres() {
		var tableExists int64
		s.db.Raw(`SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'trader_positions'`).Scan(&tableExists)
		if tableExists > 0 {
			// Migrate timestamp columns to bigint (Unix milliseconds UTC)
			// Check if column is still timestamp type before migrating
			timestampColumns := []string{"entry_time", "exit_time", "created_at", "updated_at"}
			for _, col := range timestampColumns {
				var dataType string
				s.db.Raw(`SELECT data_type FROM information_schema.columns WHERE table_name = 'trader_positions' AND column_name = ?`, col).Scan(&dataType)
				if dataType == "timestamp with time zone" || dataType == "timestamp without time zone" {
					// Convert timestamp to Unix milliseconds (bigint)
					s.db.Exec(fmt.Sprintf(`ALTER TABLE trader_positions ALTER COLUMN %s TYPE BIGINT USING EXTRACT(EPOCH FROM %s) * 1000`, col, col))
				}
			}

			// Just ensure index exists
			s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_positions_exchange_pos_unique ON trader_positions(exchange_id, exchange_position_id) WHERE exchange_position_id != ''`)
			// P2-T3: the early return skips AutoMigrate, so add the
			// funding_fee column idempotently on existing Postgres tables.
			if err := s.db.Exec(`ALTER TABLE trader_positions ADD COLUMN IF NOT EXISTS funding_fee DOUBLE PRECISION NOT NULL DEFAULT 0`).Error; err != nil {
				return fmt.Errorf("failed to add trader_positions.funding_fee: %w", err)
			}
			return s.ensureSingleOpenPerSideIndex()
		}
	}

	if err := s.db.AutoMigrate(&TraderPosition{}); err != nil {
		return fmt.Errorf("failed to migrate trader_positions table: %w", err)
	}

	// Create unique partial index for exchange position deduplication
	var indexSQL string
	if s.isPostgres() {
		indexSQL = `CREATE UNIQUE INDEX IF NOT EXISTS idx_positions_exchange_pos_unique ON trader_positions(exchange_id, exchange_position_id) WHERE exchange_position_id != ''`
	} else {
		indexSQL = `CREATE UNIQUE INDEX IF NOT EXISTS idx_positions_exchange_pos_unique ON trader_positions(exchange_id, exchange_position_id) WHERE exchange_position_id != ''`
	}
	if err := s.db.Exec(indexSQL).Error; err != nil {
		if !strings.Contains(err.Error(), "already exists") && !strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return fmt.Errorf("failed to create unique index: %w", err)
		}
	}

	return s.ensureSingleOpenPerSideIndex()
}

// ensureSingleOpenPerSideIndex idempotently closes older duplicate OPEN rows
// within any (trader_id, exchange_id, symbol, side) group (keeping MAX(id) OPEN)
// and enforces at most one OPEN row per (trader_id, exchange_id, symbol, side).
func (s *PositionStore) ensureSingleOpenPerSideIndex() error {
	nowMs := time.Now().UTC().UnixMilli()
	dedupRes := s.db.Exec(`
		UPDATE trader_positions
		SET status = 'CLOSED',
		    close_reason = 'dedup_schema_migration',
		    updated_at = ?
		WHERE status = 'OPEN'
		  AND id NOT IN (
		      SELECT MAX(id)
		      FROM trader_positions
		      WHERE status = 'OPEN'
		      GROUP BY trader_id, exchange_id, symbol, side
		  )
	`, nowMs)
	if dedupRes.Error != nil {
		return fmt.Errorf("failed to deduplicate open positions: %w", dedupRes.Error)
	}
	if dedupRes.RowsAffected > 0 {
		logger.Warnf("dedup_schema_migration: closed %d legacy duplicate OPEN trader_positions row(s) before creating partial unique index", dedupRes.RowsAffected)
	}

	const openPerSideIdxSQL = `CREATE UNIQUE INDEX IF NOT EXISTS idx_positions_one_open_per_side ON trader_positions(trader_id, exchange_id, symbol, side) WHERE status = 'OPEN'`
	if err := s.db.Exec(openPerSideIdxSQL).Error; err != nil {
		if !strings.Contains(err.Error(), "already exists") {
			return fmt.Errorf("failed to create idx_positions_one_open_per_side: %w", err)
		}
	}

	_ = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_positions_trader_status_exit ON trader_positions(trader_id, status, exit_time DESC)`).Error

	return nil
}

// Create creates position record
func (s *PositionStore) Create(pos *TraderPosition) error {
	pos.Status = "OPEN"
	if pos.EntryQuantity == 0 {
		pos.EntryQuantity = pos.Quantity
	}
	return s.db.Create(pos).Error
}

// ClosePosition closes position
func (s *PositionStore) ClosePosition(id int64, exitPrice float64, exitOrderID string, realizedPnL float64, fee float64, closeReason string) error {
	nowMs := time.Now().UTC().UnixMilli()
	return s.db.Model(&TraderPosition{}).Where("id = ?", id).Updates(map[string]interface{}{
		"exit_price":    exitPrice,
		"exit_order_id": exitOrderID,
		"exit_time":     nowMs,
		"realized_pnl":  realizedPnL,
		"fee":           fee,
		"status":        "CLOSED",
		"close_reason":  closeReason,
		"updated_at":    nowMs,
	}).Error
}

// UpdatePositionQuantityAndPrice updates position quantity and recalculates entry price
func (s *PositionStore) UpdatePositionQuantityAndPrice(id int64, addQty float64, addPrice float64, addFee float64) error {
	var pos TraderPosition
	if err := s.db.First(&pos, id).Error; err != nil {
		return fmt.Errorf("failed to get current position: %w", err)
	}

	currentEntryQty := pos.EntryQuantity
	if currentEntryQty == 0 {
		currentEntryQty = pos.Quantity
	}

	newQty := math.Round((pos.Quantity+addQty)*10000) / 10000
	newEntryQty := math.Round((currentEntryQty+addQty)*10000) / 10000
	newEntryPrice := (pos.EntryPrice*pos.Quantity + addPrice*addQty) / newQty
	// Use adaptive precision based on price magnitude (for meme coins with very small prices)
	newEntryPrice = adaptivePriceRound(newEntryPrice, pos.EntryPrice, addPrice)
	newFee := pos.Fee + addFee
	nowMs := time.Now().UTC().UnixMilli()

	return s.db.Model(&TraderPosition{}).Where("id = ?", id).Updates(map[string]interface{}{
		"quantity":       newQty,
		"entry_quantity": newEntryQty,
		"entry_price":    newEntryPrice,
		"fee":            newFee,
		"updated_at":     nowMs,
	}).Error
}

// ReducePositionQuantity reduces position quantity for partial close
// If quantity reaches 0 (or near 0), automatically closes the position
func (s *PositionStore) ReducePositionQuantity(id int64, reduceQty float64, exitPrice float64, addFee float64, addPnL float64) error {
	var pos TraderPosition
	if err := s.db.First(&pos, id).Error; err != nil {
		return fmt.Errorf("failed to get current position: %w", err)
	}

	newQty := math.Round((pos.Quantity-reduceQty)*10000) / 10000
	newFee := pos.Fee + addFee
	newPnL := pos.RealizedPnL + addPnL

	closedQty := pos.EntryQuantity - pos.Quantity
	newClosedQty := closedQty + reduceQty

	var newExitPrice float64
	if newClosedQty > 0 {
		newExitPrice = (pos.ExitPrice*closedQty + exitPrice*reduceQty) / newClosedQty
		// Use adaptive precision based on price magnitude (for meme coins with very small prices)
		newExitPrice = adaptivePriceRound(newExitPrice, pos.ExitPrice, exitPrice, pos.EntryPrice)
	}

	nowMs := time.Now().UTC().UnixMilli()

	// Check if position should be fully closed (quantity reduced to ~0)
	const QUANTITY_TOLERANCE = 0.0001
	if newQty <= QUANTITY_TOLERANCE {
		// Auto-close: set status to CLOSED
		return s.db.Model(&TraderPosition{}).Where("id = ?", id).Updates(map[string]interface{}{
			"quantity":     0,
			"fee":          newFee,
			"exit_price":   newExitPrice,
			"realized_pnl": newPnL,
			"status":       "CLOSED",
			"exit_time":    nowMs,
			"close_reason": "sync",
			"updated_at":   nowMs,
		}).Error
	}

	return s.db.Model(&TraderPosition{}).Where("id = ?", id).Updates(map[string]interface{}{
		"quantity":     newQty,
		"fee":          newFee,
		"exit_price":   newExitPrice,
		"realized_pnl": newPnL,
		"updated_at":   nowMs,
	}).Error
}

// UpdatePositionExchangeInfo updates exchange_id and exchange_type
func (s *PositionStore) UpdatePositionExchangeInfo(id int64, exchangeID, exchangeType string) error {
	nowMs := time.Now().UTC().UnixMilli()
	return s.db.Model(&TraderPosition{}).Where("id = ?", id).Updates(map[string]interface{}{
		"exchange_id":   exchangeID,
		"exchange_type": exchangeType,
		"updated_at":    nowMs,
	}).Error
}

// ClosePositionFully marks position as fully closed
// exitTimeMs is Unix milliseconds UTC
func (s *PositionStore) ClosePositionFully(id int64, exitPrice float64, exitOrderID string, exitTimeMs int64, totalRealizedPnL float64, totalFee float64, closeReason string) error {
	var pos TraderPosition
	if err := s.db.First(&pos, id).Error; err != nil {
		return fmt.Errorf("failed to get position: %w", err)
	}

	quantity := pos.Quantity
	if pos.EntryQuantity > 0 {
		quantity = pos.EntryQuantity
	}

	return s.db.Model(&TraderPosition{}).Where("id = ?", id).Updates(map[string]interface{}{
		"quantity":      quantity,
		"exit_price":    exitPrice,
		"exit_order_id": exitOrderID,
		"exit_time":     exitTimeMs,
		"realized_pnl":  totalRealizedPnL,
		"fee":           totalFee,
		"status":        "CLOSED",
		"close_reason":  closeReason,
		"updated_at":    time.Now().UTC().UnixMilli(),
	}).Error
}

// DeleteAllOpenPositions deletes all OPEN positions for a trader
func (s *PositionStore) DeleteAllOpenPositions(traderID string) error {
	return s.db.Where("trader_id = ? AND status = ?", traderID, "OPEN").Delete(&TraderPosition{}).Error
}

// IsSystemOrder reports whether the given exchange order ID is in
// the system-order registry for the trader (P42.3): an order this
// system itself placed, as opposed to a manual order adopted through
// OrderSync. OrderSync's own trader_orders rows are keyed by TRADE
// id and can never collide with this registry.
func (s *PositionStore) IsSystemOrder(traderID, exchangeOrderID string) (bool, error) {
	if exchangeOrderID == "" {
		return false, nil
	}
	var count int64
	err := s.db.Table("system_order_ids").
		Where("trader_id = ? AND exchange_order_id = ?", traderID, exchangeOrderID).
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// SystemOrderLeverage returns the configured leverage recorded with a
// system-placed order (P2-T3 / MF-28); 0 when the order is not in the
// registry or was registered without leverage.
func (s *PositionStore) SystemOrderLeverage(traderID, exchangeOrderID string) (int, error) {
	if exchangeOrderID == "" {
		return 0, nil
	}
	var levs []int
	err := s.db.Table("system_order_ids").
		Where("trader_id = ? AND exchange_order_id = ?", traderID, exchangeOrderID).
		Order("leverage DESC").Limit(1).
		Pluck("leverage", &levs).Error
	if err != nil {
		return 0, err
	}
	if len(levs) == 0 || levs[0] < 0 {
		return 0, nil
	}
	return levs[0], nil
}

// SetPositionLeverage stamps a position's leverage (P2-T3). Non-positive
// values are ignored so a known leverage is never overwritten by unknown.
func (s *PositionStore) SetPositionLeverage(id int64, leverage int) error {
	if id <= 0 || leverage <= 0 {
		return nil
	}
	return s.db.Model(&TraderPosition{}).Where("id = ?", id).Updates(map[string]interface{}{
		"leverage":   leverage,
		"updated_at": time.Now().UTC().UnixMilli(),
	}).Error
}

// ApplyFundingEvent records one settled FUNDING_FEE income event and
// attributes it to the position(s) open on (trader_id, symbol) at the
// event time (P2-T3 / MF-37). It is idempotent on (exchange_id, tran_id):
// a replayed event returns inserted=false and changes nothing.
//
// Attribution: the newest position per side with entry_time <= event time
// that is still OPEN or exited at/after the event time (so a position
// closed by the same sync pass, after the settlement, still gets its
// funding). When both Hedge-Mode sides were open, the fee is split
// pro-rata by notional (quantity * entry_price). The same share is added
// to the matching position_lifecycles row (by position_id, else the open
// lifecycle on trader/symbol/side).
func (s *PositionStore) ApplyFundingEvent(ev *TraderFundingEvent) (bool, error) {
	if ev == nil || ev.TranID == 0 {
		return false, nil
	}
	if ev.CreatedAt == 0 {
		ev.CreatedAt = time.Now().UTC().UnixMilli()
	}
	inserted := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(ev)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil // already applied
		}
		inserted = true
		if ev.FundingFee == 0 || ev.Symbol == "" {
			return nil
		}

		var candidates []TraderPosition
		if err := tx.Where("trader_id = ? AND symbol = ? AND entry_time <= ? AND (status = ? OR exit_time >= ?)",
			ev.TraderID, ev.Symbol, ev.EventTime, "OPEN", ev.EventTime).
			Order("entry_time DESC, id DESC").
			Find(&candidates).Error; err != nil {
			return err
		}
		bySide := make(map[string]TraderPosition, 2)
		var sides []string
		for _, p := range candidates {
			side := strings.ToUpper(p.Side)
			if _, ok := bySide[side]; ok {
				continue
			}
			bySide[side] = p
			sides = append(sides, side)
		}
		if len(sides) == 0 {
			return nil
		}

		shares := make(map[string]float64, len(sides))
		if len(sides) == 1 {
			shares[sides[0]] = ev.FundingFee
		} else {
			var total float64
			for _, side := range sides {
				p := bySide[side]
				total += math.Abs(positionNotional(p))
			}
			for _, side := range sides {
				p := bySide[side]
				if total > 0 {
					shares[side] = ev.FundingFee * math.Abs(positionNotional(p)) / total
				} else {
					shares[side] = ev.FundingFee / float64(len(sides))
				}
			}
		}

		nowMs := time.Now().UTC().UnixMilli()
		for _, side := range sides {
			p := bySide[side]
			share := shares[side]
			if err := tx.Model(&TraderPosition{}).Where("id = ?", p.ID).Updates(map[string]interface{}{
				"funding_fee": gorm.Expr("funding_fee + ?", share),
				"updated_at":  nowMs,
			}).Error; err != nil {
				return err
			}
			lcRes := tx.Model(&PositionLifecycle{}).Where("position_id = ?", p.ID).
				Update("funding_fee", gorm.Expr("funding_fee + ?", share))
			if lcRes.Error != nil {
				return lcRes.Error
			}
			if lcRes.RowsAffected == 0 && strings.EqualFold(p.Status, "OPEN") {
				var lcIDs []int64
				if err := tx.Model(&PositionLifecycle{}).
					Where("trader_id = ? AND symbol = ? AND side = ? AND state = ?", p.TraderID, p.Symbol, side, LifecycleStateOpen).
					Order("created_at DESC, id DESC").Limit(1).
					Pluck("id", &lcIDs).Error; err != nil {
					return err
				}
				if len(lcIDs) > 0 {
					if err := tx.Model(&PositionLifecycle{}).Where("id = ?", lcIDs[0]).
						Update("funding_fee", gorm.Expr("funding_fee + ?", share)).Error; err != nil {
						return err
					}
				}
			}
		}
		ev.AttributedPositions = len(sides)
		return tx.Model(&TraderFundingEvent{}).Where("id = ?", ev.ID).
			Update("attributed_positions", len(sides)).Error
	})
	if err != nil {
		return false, fmt.Errorf("apply funding event %d: %w", ev.TranID, err)
	}
	return inserted, nil
}

// positionNotional is the entry notional of a position's remaining size.
func positionNotional(p TraderPosition) float64 {
	qty := p.Quantity
	if qty <= 0 {
		qty = p.EntryQuantity
	}
	return qty * p.EntryPrice
}

// GetLastFundingEventTime returns the newest recorded FUNDING_FEE event
// time (Unix ms) for an exchange account, 0 when none.
func (s *PositionStore) GetLastFundingEventTime(exchangeID string) (int64, error) {
	var ts []int64
	err := s.db.Model(&TraderFundingEvent{}).
		Where("exchange_id = ?", exchangeID).
		Order("event_time DESC").Limit(1).
		Pluck("event_time", &ts).Error
	if err != nil || len(ts) == 0 {
		return 0, err
	}
	return ts[0], nil
}

// GetPositionByID returns a position row by primary key, any status.
func (s *PositionStore) GetPositionByID(id int64) (*TraderPosition, error) {
	if id <= 0 {
		return nil, nil
	}
	var pos TraderPosition
	err := s.db.Where("id = ?", id).First(&pos).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &pos, nil
}

// GetOpenPositions gets all open positions
func (s *PositionStore) GetOpenPositions(traderID string) ([]*TraderPosition, error) {
	var positions []*TraderPosition
	err := s.db.Where("trader_id = ? AND status = ?", traderID, "OPEN").
		Order("entry_time DESC").
		Find(&positions).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query open positions: %w", err)
	}

	// Fix EntryQuantity if it's 0
	for _, pos := range positions {
		if pos.EntryQuantity == 0 {
			pos.EntryQuantity = pos.Quantity
		}
	}
	return positions, nil
}

// GetOpenPositionsByExchange returns every OPEN row on an exchange account,
// across all trader IDs. An exchange account is shared by every "NOFX
// Autopilot" relaunch (each relaunch mints a fresh trader_id), so reconciling
// must be scoped to the exchange — not the current trader_id — or rows left by
// prior incarnations become permanent orphans that never close.
func (s *PositionStore) GetOpenPositionsByExchange(exchangeID string) ([]*TraderPosition, error) {
	var positions []*TraderPosition
	err := s.db.Where("exchange_id = ? AND status = ?", exchangeID, "OPEN").
		Order("entry_time DESC").
		Find(&positions).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query open positions by exchange: %w", err)
	}
	for _, pos := range positions {
		if pos.EntryQuantity == 0 {
			pos.EntryQuantity = pos.Quantity
		}
	}
	return positions, nil
}

// GetOpenPositionBySymbol gets open position for specified symbol and direction
func (s *PositionStore) GetOpenPositionBySymbol(traderID, symbol, side string) (*TraderPosition, error) {
	var pos TraderPosition
	err := s.db.Where("trader_id = ? AND symbol = ? AND UPPER(side) = UPPER(?) AND status = ?", traderID, symbol, side, "OPEN").
		Order("entry_time DESC").
		First(&pos).Error

	if err == nil {
		if pos.EntryQuantity == 0 {
			pos.EntryQuantity = pos.Quantity
		}
		return &pos, nil
	}

	if err == gorm.ErrRecordNotFound {
		// Try without USDT suffix for backward compatibility
		if strings.HasSuffix(symbol, "USDT") {
			baseSymbol := strings.TrimSuffix(symbol, "USDT")
			err = s.db.Where("trader_id = ? AND symbol = ? AND UPPER(side) = UPPER(?) AND status = ?", traderID, baseSymbol, side, "OPEN").
				Order("entry_time DESC").
				First(&pos).Error
			if err == nil {
				if pos.EntryQuantity == 0 {
					pos.EntryQuantity = pos.Quantity
				}
				return &pos, nil
			}
		}
		return nil, nil
	}
	return nil, err
}

// GetClosedPositions gets closed positions
func (s *PositionStore) GetClosedPositions(traderID string, limit int) ([]*TraderPosition, error) {
	return s.GetClosedPositionsByTraderFilters([]string{traderID}, nil, limit)
}

// ListClosedSince returns full-exit CLOSED trader_positions rows for traderID
// with exit_time >= sinceUnixMs (excluding schema-dedup migration rows), ordered
// newest first via idx_positions_trader_status_exit.
func (s *PositionStore) ListClosedSince(traderID string, sinceUnixMs int64) ([]*TraderPosition, error) {
	var rows []*TraderPosition
	err := s.db.Where("trader_id = ? AND status = ? AND close_reason <> ? AND exit_time >= ?",
		traderID, "CLOSED", "dedup_schema_migration", sinceUnixMs).
		Order("exit_time DESC").
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list closed positions since %d: %w", sinceUnixMs, err)
	}
	return rows, nil
}

// LatestClosedExitTimeBySymbolSide returns the newest full-exit timestamp (ms UTC)
// >= sinceUnixMs for (traderID, symbol, side) in trader_positions, or 0 when
// none exists. Partial closes keep status = 'OPEN' until full exit, so partial
// TP fills never match this query.
func (s *PositionStore) LatestClosedExitTimeBySymbolSide(traderID string, symbols []string, sides []string, sinceUnixMs int64) (int64, error) {
	if len(symbols) == 0 || len(sides) == 0 {
		return 0, nil
	}
	var pos TraderPosition
	err := s.db.Select("exit_time").
		Where("trader_id = ? AND status = ? AND close_reason <> ? AND exit_time >= ? AND symbol IN ? AND side IN ?",
			traderID, "CLOSED", "dedup_schema_migration", sinceUnixMs, symbols, sides).
		Order("exit_time DESC").
		First(&pos).Error
	if err == gorm.ErrRecordNotFound {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("failed to query latest closed position exit_time: %w", err)
	}
	return pos.ExitTime, nil
}

func (s *PositionStore) closedPositionsByTraderFilters(traderIDs []string, traderIDPatterns []string) *gorm.DB {
	query := s.db.Where("status = ?", "CLOSED")

	conditions := make([]string, 0, len(traderIDs)+len(traderIDPatterns))
	args := make([]interface{}, 0, len(traderIDs)+len(traderIDPatterns))

	cleanTraderIDs := make([]string, 0, len(traderIDs))
	for _, traderID := range traderIDs {
		traderID = strings.TrimSpace(traderID)
		if traderID != "" {
			cleanTraderIDs = append(cleanTraderIDs, traderID)
		}
	}
	if len(cleanTraderIDs) > 0 {
		conditions = append(conditions, "trader_id IN ?")
		args = append(args, cleanTraderIDs)
	}

	for _, pattern := range traderIDPatterns {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		conditions = append(conditions, "trader_id LIKE ?")
		args = append(args, pattern)
	}

	if len(conditions) == 0 {
		return query.Where("1 = 0")
	}

	return query.Where("("+strings.Join(conditions, " OR ")+")", args...)
}

// GetClosedPositionsByTraderFilters gets closed positions for explicit trader IDs
// and legacy trader ID patterns. Patterns are used only for same-user Autopilot
// history continuity when an old trader row was deleted but its position records remain.
func (s *PositionStore) GetClosedPositionsByTraderFilters(traderIDs []string, traderIDPatterns []string, limit int) ([]*TraderPosition, error) {
	var positions []*TraderPosition
	query := s.closedPositionsByTraderFilters(traderIDs, traderIDPatterns).Order("exit_time DESC")
	if limit > 0 {
		query = query.Limit(limit)
	}

	err := query.Find(&positions).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query closed positions: %w", err)
	}

	for _, pos := range positions {
		if pos.EntryQuantity == 0 {
			pos.EntryQuantity = pos.Quantity
		}
	}
	return positions, nil
}

// GetAllOpenPositions gets all traders' open positions
func (s *PositionStore) GetAllOpenPositions() ([]*TraderPosition, error) {
	var positions []*TraderPosition
	err := s.db.Where("status = ?", "OPEN").
		Order("trader_id, entry_time DESC").
		Find(&positions).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query all open positions: %w", err)
	}

	for _, pos := range positions {
		if pos.EntryQuantity == 0 {
			pos.EntryQuantity = pos.Quantity
		}
	}
	return positions, nil
}

// ExistsWithExchangePositionID checks if a position exists
func (s *PositionStore) ExistsWithExchangePositionID(exchangeID, exchangePositionID string) (bool, error) {
	if exchangePositionID == "" {
		return false, nil
	}

	var count int64
	err := s.db.Model(&TraderPosition{}).
		Where("exchange_id = ? AND exchange_position_id = ?", exchangeID, exchangePositionID).
		Count(&count).Error
	if err != nil {
		return false, fmt.Errorf("failed to check position existence: %w", err)
	}
	return count > 0, nil
}

// GetOpenPositionByExchangePositionID gets an OPEN position by exchange_position_id
func (s *PositionStore) GetOpenPositionByExchangePositionID(exchangeID, exchangePositionID string) (*TraderPosition, error) {
	if exchangePositionID == "" {
		return nil, nil
	}

	var pos TraderPosition
	err := s.db.Where("exchange_id = ? AND exchange_position_id = ? AND status = ?", exchangeID, exchangePositionID, "OPEN").
		First(&pos).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}

	if pos.EntryQuantity == 0 {
		pos.EntryQuantity = pos.Quantity
	}
	return &pos, nil
}

// CreateOpenPosition creates an open position
func (s *PositionStore) CreateOpenPosition(pos *TraderPosition) error {
	if pos.ExchangePositionID != "" && pos.ExchangeID != "" {
		existingPos, err := s.GetOpenPositionByExchangePositionID(pos.ExchangeID, pos.ExchangePositionID)
		if err != nil {
			return err
		}
		if existingPos != nil {
			return s.UpdatePositionQuantityAndPrice(existingPos.ID, pos.Quantity, pos.EntryPrice, pos.Fee)
		}
		exists, err := s.ExistsWithExchangePositionID(pos.ExchangeID, pos.ExchangePositionID)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
	}

	if pos.Status == "" {
		pos.Status = "OPEN"
	}
	if pos.Source == "" {
		pos.Source = "system"
	}
	if pos.EntryQuantity == 0 {
		pos.EntryQuantity = pos.Quantity
	}

	err := s.db.Create(pos).Error
	if err == nil && pos.Leverage <= 0 && pos.ID > 0 {
		// P2-T3: GORM skips zero-valued fields carrying a default tag, so
		// an unknown (0) leverage would silently become the column
		// default 1 (a fabricated 1x). Persist the honest 0.
		err = s.db.Model(&TraderPosition{}).Where("id = ?", pos.ID).Update("leverage", 0).Error
	}
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			existingPos, findErr := s.GetOpenPositionByExchangePositionID(pos.ExchangeID, pos.ExchangePositionID)
			if findErr != nil {
				return findErr
			}
			if existingPos != nil {
				return s.UpdatePositionQuantityAndPrice(existingPos.ID, pos.Quantity, pos.EntryPrice, pos.Fee)
			}
			return nil
		}
		return fmt.Errorf("failed to create open position: %w", err)
	}

	return nil
}

// ClosePositionWithAccurateData closes a position with accurate data from exchange
// exitTimeMs is Unix milliseconds UTC
func (s *PositionStore) ClosePositionWithAccurateData(id int64, exitPrice float64, exitOrderID string, exitTimeMs int64, realizedPnL float64, fee float64, closeReason string) error {
	return s.db.Model(&TraderPosition{}).Where("id = ?", id).Updates(map[string]interface{}{
		"exit_price":    exitPrice,
		"exit_order_id": exitOrderID,
		"exit_time":     exitTimeMs,
		"realized_pnl":  realizedPnL,
		"fee":           fee,
		"status":        "CLOSED",
		"close_reason":  closeReason,
		"updated_at":    time.Now().UTC().UnixMilli(),
	}).Error
}
