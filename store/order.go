package store

import (
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// TraderOrder order record
// All time fields use int64 millisecond timestamps (UTC) to avoid timezone issues
type TraderOrder struct {
	ID                int64   `gorm:"primaryKey;autoIncrement" json:"id"`
	TraderID          string  `gorm:"column:trader_id;not null;index:idx_orders_trader_id" json:"trader_id"`
	ExchangeID        string  `gorm:"column:exchange_id;not null;default:'';uniqueIndex:idx_orders_exchange_unique,priority:1" json:"exchange_id"`
	ExchangeType      string  `gorm:"column:exchange_type;not null;default:''" json:"exchange_type"`
	ExchangeOrderID   string  `gorm:"column:exchange_order_id;not null;uniqueIndex:idx_orders_exchange_unique,priority:2" json:"exchange_order_id"`
	ClientOrderID     string  `gorm:"column:client_order_id;default:''" json:"client_order_id"`
	Symbol            string  `gorm:"column:symbol;not null;index:idx_orders_symbol" json:"symbol"`
	Side              string  `gorm:"column:side;not null" json:"side"`
	PositionSide      string  `gorm:"column:position_side;default:''" json:"position_side"`
	Type              string  `gorm:"column:type;not null" json:"type"`
	TimeInForce       string  `gorm:"column:time_in_force;default:GTC" json:"time_in_force"`
	Quantity          float64 `gorm:"column:quantity;not null" json:"quantity"`
	Price             float64 `gorm:"column:price;default:0" json:"price"`
	StopPrice         float64 `gorm:"column:stop_price;default:0" json:"stop_price"`
	Status            string  `gorm:"column:status;not null;default:NEW;index:idx_orders_status" json:"status"`
	FilledQuantity    float64 `gorm:"column:filled_quantity;default:0" json:"filled_quantity"`
	AvgFillPrice      float64 `gorm:"column:avg_fill_price;default:0" json:"avg_fill_price"`
	Commission        float64 `gorm:"column:commission;default:0" json:"commission"`
	CommissionAsset   string  `gorm:"column:commission_asset;default:USDT" json:"commission_asset"`
	Leverage          int     `gorm:"column:leverage;default:1" json:"leverage"`
	ReduceOnly        bool    `gorm:"column:reduce_only;default:false" json:"reduce_only"`
	ClosePosition     bool    `gorm:"column:close_position;default:false" json:"close_position"`
	WorkingType       string  `gorm:"column:working_type;default:CONTRACT_PRICE" json:"working_type"`
	PriceProtect      bool    `gorm:"column:price_protect;default:false" json:"price_protect"`
	OrderAction       string  `gorm:"column:order_action;default:''" json:"order_action"`
	RelatedPositionID int64   `gorm:"column:related_position_id;default:0" json:"related_position_id"`
	CreatedAt         int64   `gorm:"column:created_at" json:"created_at"`         // Unix milliseconds UTC
	UpdatedAt         int64   `gorm:"column:updated_at" json:"updated_at"`         // Unix milliseconds UTC
	FilledAt          int64   `gorm:"column:filled_at" json:"filled_at"`           // Unix milliseconds UTC
}

// TableName returns the table name for TraderOrder
func (TraderOrder) TableName() string {
	return "trader_orders"
}

// TraderFill trade record
// All time fields use int64 millisecond timestamps (UTC) to avoid timezone issues
type TraderFill struct {
	ID              int64   `gorm:"primaryKey;autoIncrement" json:"id"`
	TraderID        string  `gorm:"column:trader_id;not null;index:idx_fills_trader_id" json:"trader_id"`
	ExchangeID      string  `gorm:"column:exchange_id;not null;default:'';uniqueIndex:idx_fills_exchange_unique,priority:1;index:idx_fills_exchange_id;index:idx_fills_exch_sym,priority:1" json:"exchange_id"`
	ExchangeType    string  `gorm:"column:exchange_type;not null;default:''" json:"exchange_type"`
	OrderID         int64   `gorm:"column:order_id;not null;index:idx_fills_order_id" json:"order_id"`
	ExchangeOrderID string  `gorm:"column:exchange_order_id;not null" json:"exchange_order_id"`
	ExchangeTradeID string  `gorm:"column:exchange_trade_id;not null;uniqueIndex:idx_fills_exchange_unique,priority:2" json:"exchange_trade_id"`
	Symbol          string  `gorm:"column:symbol;not null;index:idx_fills_exch_sym,priority:2" json:"symbol"`
	Side            string  `gorm:"column:side;not null" json:"side"`
	Price           float64 `gorm:"column:price;not null" json:"price"`
	Quantity        float64 `gorm:"column:quantity;not null" json:"quantity"`
	QuoteQuantity   float64 `gorm:"column:quote_quantity;not null" json:"quote_quantity"`
	Commission      float64 `gorm:"column:commission;not null" json:"commission"`
	CommissionAsset string  `gorm:"column:commission_asset;not null" json:"commission_asset"`
	RealizedPnL     float64 `gorm:"column:realized_pnl;default:0" json:"realized_pnl"`
	IsMaker         bool    `gorm:"column:is_maker;default:false" json:"is_maker"`
	CreatedAt       int64   `gorm:"column:created_at" json:"created_at"` // Unix milliseconds UTC
}

// TableName returns the table name for TraderFill
func (TraderFill) TableName() string {
	return "trader_fills"
}

// SystemOrderID registers one exchange order ID that this system
// itself placed (P42.3). Exchanges with OrderSync skip immediate
// order recording, so without this registry nothing in the database
// distinguishes a system order from a manual one: OrderSync's
// trader_orders rows are keyed by TRADE id. PositionBuilder matches
// synced opens against this registry to set the position source.
type SystemOrderID struct {
	ID              int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	TraderID        string `gorm:"column:trader_id;not null;index" json:"trader_id"`
	ExchangeID      string `gorm:"column:exchange_id;not null;default:'';uniqueIndex:idx_system_orders_unique,priority:1" json:"exchange_id"`
	ExchangeOrderID string `gorm:"column:exchange_order_id;not null;uniqueIndex:idx_system_orders_unique,priority:2" json:"exchange_order_id"`
	Symbol          string `gorm:"column:symbol;not null;default:''" json:"symbol"`
	Action          string `gorm:"column:action;not null;default:''" json:"action"`
	// Leverage is the configured leverage the system placed the order
	// with (P2-T3 / MF-28). 0 = unknown (close orders, legacy rows).
	Leverage  int   `gorm:"column:leverage;not null;default:0" json:"leverage"`
	CreatedAt int64 `gorm:"column:created_at" json:"created_at"` // Unix milliseconds UTC
}

// TableName returns the table name for SystemOrderID
func (SystemOrderID) TableName() string {
	return "system_order_ids"
}

// TraderFundingEvent is one settled Binance FUNDING_FEE income row
// (P2-T3 / MF-37), deduplicated on (exchange_id, tran_id). Income is the
// raw signed exchange income (negative = fee paid); FundingFee is the
// signed COST convention used on positions (positive = fee paid,
// negative = rebate received), i.e. FundingFee = -Income.
type TraderFundingEvent struct {
	ID         int64   `gorm:"primaryKey;autoIncrement" json:"id"`
	TraderID   string  `gorm:"column:trader_id;not null;index:idx_funding_events_trader_symbol,priority:1" json:"trader_id"`
	ExchangeID string  `gorm:"column:exchange_id;not null;default:'';uniqueIndex:idx_funding_events_unique,priority:1" json:"exchange_id"`
	TranID     int64   `gorm:"column:tran_id;not null;uniqueIndex:idx_funding_events_unique,priority:2" json:"tran_id"`
	Symbol     string  `gorm:"column:symbol;not null;default:'';index:idx_funding_events_trader_symbol,priority:2" json:"symbol"`
	Asset      string  `gorm:"column:asset;not null;default:''" json:"asset"`
	Income     float64 `gorm:"column:income;not null;default:0" json:"income"`
	FundingFee float64 `gorm:"column:funding_fee;not null;default:0" json:"funding_fee"`
	EventTime  int64   `gorm:"column:event_time;not null;default:0" json:"event_time"` // Unix milliseconds UTC
	// AttributedPositions is the number of trader_positions rows the
	// event was credited to (0 = no position open at event time).
	AttributedPositions int   `gorm:"column:attributed_positions;not null;default:0" json:"attributed_positions"`
	CreatedAt           int64 `gorm:"column:created_at" json:"created_at"` // Unix milliseconds UTC
}

// TableName returns the table name for TraderFundingEvent
func (TraderFundingEvent) TableName() string {
	return "trader_funding_events"
}

// OrderStore order storage
type OrderStore struct {
	db *gorm.DB
}

// NewOrderStore creates order storage instance
func NewOrderStore(db *gorm.DB) *OrderStore {
	return &OrderStore{db: db}
}

// InitTables initializes order tables
func (s *OrderStore) InitTables() error {
	// P42.3: the system-order registry is new and has no legacy
	// migration baggage; create it on every dialect up front.
	if err := s.db.AutoMigrate(&SystemOrderID{}); err != nil {
		return fmt.Errorf("failed to migrate system order registry: %w", err)
	}
	// P2-T3: settled FUNDING_FEE ledger, new table on every dialect.
	if err := s.db.AutoMigrate(&TraderFundingEvent{}); err != nil {
		return fmt.Errorf("failed to migrate trader_funding_events: %w", err)
	}
	// For PostgreSQL, check if tables exist to avoid AutoMigrate index conflicts
	if s.db.Dialector.Name() == "postgres" {
		var ordersExist, fillsExist int64
		s.db.Raw(`SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'trader_orders'`).Scan(&ordersExist)
		s.db.Raw(`SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'trader_fills'`).Scan(&fillsExist)

		if ordersExist > 0 && fillsExist > 0 {
			// Tables exist - fix INTEGER columns to BOOLEAN (from earlier migrations)
			// Need to: drop default -> change type -> set new default
			boolColumns := []struct{ table, col string }{
				{"trader_orders", "reduce_only"},
				{"trader_orders", "close_position"},
				{"trader_orders", "price_protect"},
				{"trader_fills", "is_maker"},
			}
			for _, c := range boolColumns {
				s.db.Exec(fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP DEFAULT", c.table, c.col))
				s.db.Exec(fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE BOOLEAN USING %s::int::boolean", c.table, c.col, c.col))
				s.db.Exec(fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET DEFAULT false", c.table, c.col))
			}

			// Migrate timestamp columns to bigint (Unix milliseconds UTC)
			// Check if column is still timestamp type before migrating
			timestampColumns := []struct{ table, col string }{
				{"trader_orders", "created_at"},
				{"trader_orders", "updated_at"},
				{"trader_orders", "filled_at"},
				{"trader_fills", "created_at"},
			}
			for _, c := range timestampColumns {
				var dataType string
				s.db.Raw(`SELECT data_type FROM information_schema.columns WHERE table_name = ? AND column_name = ?`, c.table, c.col).Scan(&dataType)
				if dataType == "timestamp with time zone" || dataType == "timestamp without time zone" {
					// Convert timestamp to Unix milliseconds (bigint)
					s.db.Exec(fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN %s TYPE BIGINT USING EXTRACT(EPOCH FROM %s) * 1000`, c.table, c.col, c.col))
				}
			}

			// Ensure indexes exist
			s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_exchange_unique ON trader_orders(exchange_id, exchange_order_id)`)
			s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_fills_exchange_unique ON trader_fills(exchange_id, exchange_trade_id)`)
			s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_orders_trader_id ON trader_orders(trader_id)`)
			s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_orders_symbol ON trader_orders(symbol)`)
			s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_orders_status ON trader_orders(status)`)
			s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_fills_trader_id ON trader_fills(trader_id)`)
			s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_fills_order_id ON trader_fills(order_id)`)
			s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_fills_exchange_id ON trader_fills(exchange_id)`)
			s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_fills_exch_sym ON trader_fills(exchange_id, symbol)`)
			return nil
		}
	}

	if err := s.db.AutoMigrate(&TraderOrder{}, &TraderFill{}); err != nil {
		return fmt.Errorf("failed to migrate order tables: %w", err)
	}

	// Repair legacy 1-column unique indexes created when ExchangeID lacked priority:1 tags.
	if s.db.Dialector.Name() == "sqlite" {
		orderCols, err := sqliteIndexColumns(s.db, "idx_orders_exchange_unique")
		if err != nil {
			return fmt.Errorf("inspect idx_orders_exchange_unique: %w", err)
		}
		if len(orderCols) > 0 && (len(orderCols) < 2 || orderCols[0].Name != "exchange_id" || orderCols[1].Name != "exchange_order_id") {
			if err := s.db.Exec(`DROP INDEX IF EXISTS idx_orders_exchange_unique`).Error; err != nil {
				return fmt.Errorf("drop legacy idx_orders_exchange_unique: %w", err)
			}
		}

		fillCols, err := sqliteIndexColumns(s.db, "idx_fills_exchange_unique")
		if err != nil {
			return fmt.Errorf("inspect idx_fills_exchange_unique: %w", err)
		}
		if len(fillCols) > 0 && (len(fillCols) < 2 || fillCols[0].Name != "exchange_id" || fillCols[1].Name != "exchange_trade_id") {
			if err := s.db.Exec(`DROP INDEX IF EXISTS idx_fills_exchange_unique`).Error; err != nil {
				return fmt.Errorf("drop legacy idx_fills_exchange_unique: %w", err)
			}
		}
	}

	// Create unique composite index for exchange_id + exchange_order_id
	if err := s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_exchange_unique ON trader_orders(exchange_id, exchange_order_id)`).Error; err != nil {
		return fmt.Errorf("ensure idx_orders_exchange_unique: %w", err)
	}
	// Create unique composite index for exchange_id + exchange_trade_id
	if err := s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_fills_exchange_unique ON trader_fills(exchange_id, exchange_trade_id)`).Error; err != nil {
		return fmt.Errorf("ensure idx_fills_exchange_unique: %w", err)
	}
	if err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_fills_exchange_id ON trader_fills(exchange_id)`).Error; err != nil {
		return fmt.Errorf("ensure idx_fills_exchange_id: %w", err)
	}
	if err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_fills_exch_sym ON trader_fills(exchange_id, symbol)`).Error; err != nil {
		return fmt.Errorf("ensure idx_fills_exch_sym: %w", err)
	}

	return nil
}

// RecordSystemOrderID registers an exchange order ID the system
// itself placed (P42.3). Idempotent: re-recording the same
// (exchange, order) pair is a no-op (P42.4: single INSERT with
// ON CONFLICT DO NOTHING instead of a racy count-then-create).
// It also retro-stamps a synced position row that was built from
// this order before the registration landed (P42.4): OrderSync polls
// in the background and can process the fill during the placement
// HTTP round-trip, permanently stamping the position "sync"
// otherwise.
//
// P2-T3 (MF-28): leverage is the configured leverage the order was
// placed with (0 = unknown, e.g. close orders). It is stored on the
// registry row so PositionBuilder can stamp the real leverage on the
// synced position, and it retro-stamps a position row already built
// with the legacy fabricated 1 (or unknown 0).
func (s *OrderStore) RecordSystemOrderID(traderID, exchangeID, exchangeOrderID, symbol, action string, leverage int) error {
	if exchangeOrderID == "" {
		return nil
	}
	if leverage < 0 {
		leverage = 0
	}
	if err := s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&SystemOrderID{
		TraderID:        traderID,
		ExchangeID:      exchangeID,
		ExchangeOrderID: exchangeOrderID,
		Symbol:          symbol,
		Action:          action,
		Leverage:        leverage,
		CreatedAt:       time.Now().UTC().UnixMilli(),
	}).Error; err != nil {
		return err
	}
	if leverage > 0 {
		// Idempotent re-registration may carry the leverage an earlier
		// leverage-less registration lacked.
		if err := s.db.Exec("UPDATE system_order_ids SET leverage = ? WHERE exchange_id = ? AND exchange_order_id = ? AND leverage = 0",
			leverage, exchangeID, exchangeOrderID).Error; err != nil {
			return err
		}
	}
	if err := s.db.Exec("UPDATE trader_positions SET source = 'system' WHERE trader_id = ? AND entry_order_id = ? AND source = 'sync'",
		traderID, exchangeOrderID).Error; err != nil {
		return err
	}
	if leverage > 0 {
		return s.db.Exec("UPDATE trader_positions SET leverage = ? WHERE trader_id = ? AND entry_order_id = ? AND (leverage = 1 OR leverage = 0)",
			leverage, traderID, exchangeOrderID).Error
	}
	return nil
}

// IsSystemCloseOrder reports whether exchangeOrderID was registered by this
// system as an explicit close order (close_long or close_short).
func (s *OrderStore) IsSystemCloseOrder(traderID, exchangeID, exchangeOrderID string) bool {
	if s == nil || s.db == nil || exchangeOrderID == "" {
		return false
	}
	q := s.db.Model(&SystemOrderID{}).
		Where("exchange_order_id = ? AND action IN ?", exchangeOrderID, []string{"close_long", "close_short"})
	if exchangeID != "" {
		q = q.Where("exchange_id = ?", exchangeID)
	} else if traderID != "" {
		q = q.Where("trader_id = ?", traderID)
	} else {
		return false
	}
	var count int64
	if err := q.Count(&count).Error; err != nil {
		return false
	}
	return count > 0
}

// CreateOrderIfAbsent atomically inserts an order record using
// ON CONFLICT DO NOTHING on (exchange_id, exchange_order_id) and reports
// whether a new row was inserted. When the row already existed, order.ID,
// order.CreatedAt, and order.UpdatedAt are populated from the existing row.
func (s *OrderStore) CreateOrderIfAbsent(order *TraderOrder) (bool, error) {
	res := s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(order)
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected > 0 {
		return true, nil
	}
	existing, err := s.GetOrderByExchangeID(order.ExchangeID, order.ExchangeOrderID)
	if err != nil {
		return false, fmt.Errorf("failed to load existing order: %w", err)
	}
	if existing != nil {
		order.ID = existing.ID
		order.CreatedAt = existing.CreatedAt
		order.UpdatedAt = existing.UpdatedAt
	}
	return false, nil
}

// CreateOrder creates order record (idempotent via CreateOrderIfAbsent).
func (s *OrderStore) CreateOrder(order *TraderOrder) error {
	_, err := s.CreateOrderIfAbsent(order)
	return err
}

// UpdateOrderStatus updates order status
func (s *OrderStore) UpdateOrderStatus(id int64, status string, filledQty, avgPrice, commission float64) error {
	updates := map[string]interface{}{
		"status":          status,
		"filled_quantity": filledQty,
		"avg_fill_price":  avgPrice,
		"commission":      commission,
		"updated_at":      time.Now().UTC().UnixMilli(),
	}

	if status == "FILLED" {
		updates["filled_at"] = time.Now().UTC().UnixMilli()
	}

	return s.db.Model(&TraderOrder{}).Where("id = ?", id).Updates(updates).Error
}

// CreateFillIfAbsent atomically inserts a fill record using
// ON CONFLICT DO NOTHING on (exchange_id, exchange_trade_id) and reports
// whether a new row was inserted. When the row already existed, fill.ID and
// fill.CreatedAt are populated from the existing row.
func (s *OrderStore) CreateFillIfAbsent(fill *TraderFill) (bool, error) {
	res := s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(fill)
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected > 0 {
		return true, nil
	}
	existing, err := s.GetFillByExchangeTradeID(fill.ExchangeID, fill.ExchangeTradeID)
	if err != nil {
		return false, fmt.Errorf("failed to load existing fill: %w", err)
	}
	if existing != nil {
		fill.ID = existing.ID
		fill.CreatedAt = existing.CreatedAt
	}
	return false, nil
}

// CreateFill creates fill record (idempotent via CreateFillIfAbsent).
func (s *OrderStore) CreateFill(fill *TraderFill) error {
	_, err := s.CreateFillIfAbsent(fill)
	return err
}

// GetFillByExchangeTradeID gets fill by exchange trade ID
func (s *OrderStore) GetFillByExchangeTradeID(exchangeID, exchangeTradeID string) (*TraderFill, error) {
	var fill TraderFill
	err := s.db.Where("exchange_id = ? AND exchange_trade_id = ?", exchangeID, exchangeTradeID).First(&fill).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get fill: %w", err)
	}
	return &fill, nil
}

// GetOrderByExchangeID gets order by exchange order ID
func (s *OrderStore) GetOrderByExchangeID(exchangeID, exchangeOrderID string) (*TraderOrder, error) {
	var order TraderOrder
	err := s.db.Where("exchange_id = ? AND exchange_order_id = ?", exchangeID, exchangeOrderID).First(&order).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get order: %w", err)
	}
	return &order, nil
}

// GetTraderOrders gets trader's order list
func (s *OrderStore) GetTraderOrders(traderID string, limit int) ([]*TraderOrder, error) {
	var orders []*TraderOrder
	err := s.db.Where("trader_id = ?", traderID).
		Order("created_at DESC").
		Limit(limit).
		Find(&orders).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query orders: %w", err)
	}
	return orders, nil
}

// GetTraderOrdersFiltered gets trader's order list with optional symbol and status filters
func (s *OrderStore) GetTraderOrdersFiltered(traderID string, symbol string, status string, limit int) ([]*TraderOrder, error) {
	var orders []*TraderOrder
	query := s.db.Where("trader_id = ?", traderID)

	if symbol != "" {
		query = query.Where("symbol = ?", symbol)
	}
	if status != "" {
		query = query.Where("status = ?", status)
	}

	err := query.Order("created_at DESC").
		Limit(limit).
		Find(&orders).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query orders: %w", err)
	}
	return orders, nil
}

// GetOrderFills gets fill records for a specific order. The traderID arg
// scopes the join so a caller cannot read fills for an order that does not
// belong to their trader (IDOR boundary). Pass an empty traderID only from
// trusted internal callers that have already verified ownership.
func (s *OrderStore) GetOrderFills(traderID string, orderID int64) ([]*TraderFill, error) {
	q := s.db.Where("order_id = ?", orderID)
	if traderID != "" {
		q = q.Where("trader_id = ?", traderID)
	}
	var fills []*TraderFill
	err := q.Order("created_at ASC").Find(&fills).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query fills: %w", err)
	}
	return fills, nil
}

// GetTraderOrderStats gets trader's order statistics
func (s *OrderStore) GetTraderOrderStats(traderID string) (map[string]interface{}, error) {
	type result struct {
		TotalOrders     int     `gorm:"column:total_orders"`
		FilledOrders    int     `gorm:"column:filled_orders"`
		CanceledOrders  int     `gorm:"column:canceled_orders"`
		TotalCommission float64 `gorm:"column:total_commission"`
		TotalVolume     float64 `gorm:"column:total_volume"`
	}
	var r result

	err := s.db.Model(&TraderOrder{}).
		Select(`COUNT(*) as total_orders,
				SUM(CASE WHEN status = 'FILLED' THEN 1 ELSE 0 END) as filled_orders,
				SUM(CASE WHEN status = 'CANCELED' THEN 1 ELSE 0 END) as canceled_orders,
				SUM(commission) as total_commission,
				SUM(filled_quantity * avg_fill_price) as total_volume`).
		Where("trader_id = ?", traderID).
		Scan(&r).Error
	if err != nil {
		return nil, fmt.Errorf("failed to get order stats: %w", err)
	}

	return map[string]interface{}{
		"total_orders":     r.TotalOrders,
		"filled_orders":    r.FilledOrders,
		"canceled_orders":  r.CanceledOrders,
		"total_commission": r.TotalCommission,
		"total_volume":     r.TotalVolume,
	}, nil
}

// CleanupDuplicateOrders cleans up duplicate order records
func (s *OrderStore) CleanupDuplicateOrders() (int, error) {
	result := s.db.Exec(`
		DELETE FROM trader_orders
		WHERE id NOT IN (
			SELECT MIN(id)
			FROM trader_orders
			GROUP BY exchange_id, exchange_order_id
		)
	`)
	if result.Error != nil {
		return 0, fmt.Errorf("failed to cleanup duplicate orders: %w", result.Error)
	}
	return int(result.RowsAffected), nil
}

// CleanupDuplicateFills cleans up duplicate fill records
func (s *OrderStore) CleanupDuplicateFills() (int, error) {
	result := s.db.Exec(`
		DELETE FROM trader_fills
		WHERE id NOT IN (
			SELECT MIN(id)
			FROM trader_fills
			GROUP BY exchange_id, exchange_trade_id
		)
	`)
	if result.Error != nil {
		return 0, fmt.Errorf("failed to cleanup duplicate fills: %w", result.Error)
	}
	return int(result.RowsAffected), nil
}

// GetDuplicateOrdersCount gets duplicate orders count
func (s *OrderStore) GetDuplicateOrdersCount() (int, error) {
	var total, distinct int64
	s.db.Model(&TraderOrder{}).Count(&total)

	// Count distinct combinations
	var distinctResult struct{ Count int64 }
	s.db.Model(&TraderOrder{}).
		Select("COUNT(DISTINCT exchange_id || ',' || exchange_order_id) as count").
		Scan(&distinctResult)
	distinct = distinctResult.Count

	return int(total - distinct), nil
}

// GetDuplicateFillsCount gets duplicate fills count
func (s *OrderStore) GetDuplicateFillsCount() (int, error) {
	var total, distinct int64
	s.db.Model(&TraderFill{}).Count(&total)

	var distinctResult struct{ Count int64 }
	s.db.Model(&TraderFill{}).
		Select("COUNT(DISTINCT exchange_id || ',' || exchange_trade_id) as count").
		Scan(&distinctResult)
	distinct = distinctResult.Count

	return int(total - distinct), nil
}

// GetMaxTradeIDsByExchange returns max numeric trade ID for each symbol for a given exchange.
func (s *OrderStore) GetMaxTradeIDsByExchange(exchangeID string) (map[string]int64, error) {
	type symbolMaxTradeID struct {
		Symbol     string `gorm:"column:symbol"`
		MaxTradeID int64  `gorm:"column:max_trade_id"`
	}
	var rows []symbolMaxTradeID

	var query string
	if s.db.Dialector.Name() == "postgres" {
		query = `
			SELECT symbol, MAX(CAST(exchange_trade_id AS BIGINT)) AS max_trade_id
			FROM trader_fills
			WHERE exchange_id = ?
			  AND symbol <> ''
			  AND exchange_trade_id ~ '^[0-9]{1,18}$'
			GROUP BY symbol
		`
	} else {
		query = `
			SELECT symbol, MAX(CAST(exchange_trade_id AS INTEGER)) AS max_trade_id
			FROM trader_fills
			WHERE exchange_id = ?
			  AND symbol <> ''
			  AND exchange_trade_id GLOB '[0-9]*'
			  AND exchange_trade_id NOT GLOB '*[^0-9]*'
			GROUP BY symbol
		`
	}

	if err := s.db.Raw(query, exchangeID).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to query trade IDs: %w", err)
	}

	result := make(map[string]int64, len(rows))
	for _, r := range rows {
		if r.MaxTradeID > 0 {
			result[r.Symbol] = r.MaxTradeID
		}
	}

	return result, nil
}

// GetLastFillTimeByExchange returns the most recent fill time (Unix ms) for a given exchange
// Used to recover sync state after service restart
func (s *OrderStore) GetLastFillTimeByExchange(exchangeID string) (int64, error) {
	var fill TraderFill
	err := s.db.Where("exchange_id = ?", exchangeID).
		Order("created_at DESC").
		First(&fill).Error
	if err != nil {
		return 0, err
	}
	return fill.CreatedAt, nil
}

// GetRecentFillSymbolsByExchange returns distinct symbols with fills since given time (Unix ms)
func (s *OrderStore) GetRecentFillSymbolsByExchange(exchangeID string, sinceMs int64) ([]string, error) {
	var symbols []string
	err := s.db.Model(&TraderFill{}).
		Select("DISTINCT symbol").
		Where("exchange_id = ? AND created_at >= ?", exchangeID, sinceMs).
		Pluck("symbol", &symbols).Error
	if err != nil {
		return nil, err
	}
	return symbols, nil
}
