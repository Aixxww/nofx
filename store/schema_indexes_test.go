package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type sqliteEQPRow struct {
	ID      int    `gorm:"column:id"`
	Parent  int    `gorm:"column:parent"`
	NotUsed int    `gorm:"column:notused"`
	Detail  string `gorm:"column:detail"`
}

func TestSQLiteSchema_MarketSnapshotsLeadingSymbolIndexPlan(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_market.db")
	db, err := InitGorm(dbPath)
	if err != nil {
		t.Fatalf("InitGorm: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	// Seed legacy market_snapshots table with the inverted (captured_at, symbol)
	// composite index and redundant idx_market_snapshots_captured_at duplicate.
	if err := db.Exec(`
		CREATE TABLE market_snapshots (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			captured_at DATETIME NOT NULL,
			symbol TEXT NOT NULL,
			last_price REAL NOT NULL DEFAULT 0,
			price_change_pct REAL NOT NULL DEFAULT 0,
			quote_volume REAL NOT NULL DEFAULT 0,
			volume REAL NOT NULL DEFAULT 0,
			high_price REAL NOT NULL DEFAULT 0,
			low_price REAL NOT NULL DEFAULT 0,
			mark_price REAL NOT NULL DEFAULT 0,
			funding_rate REAL NOT NULL DEFAULT 0,
			open_interest REAL,
			open_interest_value REAL,
			created_at DATETIME
		)
	`).Error; err != nil {
		t.Fatalf("create legacy market_snapshots: %v", err)
	}
	if err := db.Exec(`CREATE INDEX idx_market_snapshot_symbol_time ON market_snapshots(captured_at, symbol)`).Error; err != nil {
		t.Fatalf("seed legacy inverted index: %v", err)
	}
	if err := db.Exec(`CREATE INDEX idx_market_snapshots_captured_at ON market_snapshots(captured_at)`).Error; err != nil {
		t.Fatalf("seed redundant captured_at index: %v", err)
	}

	preCols, err := sqliteIndexColumns(db, "idx_market_snapshot_symbol_time")
	if err != nil {
		t.Fatalf("pre-migration PRAGMA index_info: %v", err)
	}
	if len(preCols) != 2 || preCols[0].Seqno != 0 || preCols[0].Name != "captured_at" {
		t.Fatalf("expected seeded inverted index leading with captured_at, got %+v", preCols)
	}

	mds := NewMarketDataStore(db)
	if err := mds.InitTables(); err != nil {
		t.Fatalf("MarketDataStore.InitTables: %v", err)
	}

	postCols, err := sqliteIndexColumns(db, "idx_market_snapshot_symbol_time")
	if err != nil {
		t.Fatalf("post-migration PRAGMA index_info: %v", err)
	}
	if len(postCols) != 2 ||
		postCols[0].Seqno != 0 || postCols[0].Name != "symbol" ||
		postCols[1].Seqno != 1 || postCols[1].Name != "captured_at" {
		t.Fatalf("expected repaired index (0:symbol, 1:captured_at), got %+v", postCols)
	}

	dupCols, err := sqliteIndexColumns(db, "idx_market_snapshots_captured_at")
	if err != nil {
		t.Fatalf("PRAGMA index_info redundant index: %v", err)
	}
	if len(dupCols) != 0 {
		t.Fatalf("expected redundant idx_market_snapshots_captured_at to be dropped, got %+v", dupCols)
	}

	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := mds.SaveSnapshots([]MarketSnapshot{
		{CapturedAt: t0, Symbol: "BTCUSDT", LastPrice: 95000},
		{CapturedAt: t0.Add(5 * time.Minute), Symbol: "BTCUSDT", LastPrice: 95100},
		{CapturedAt: t0.Add(5 * time.Minute), Symbol: "ETHUSDT", LastPrice: 3600},
	}); err != nil {
		t.Fatalf("SaveSnapshots: %v", err)
	}

	// Verify EXPLAIN QUERY PLAN for SnapshotSeries uses leading-symbol index range scan.
	var planBounded []sqliteEQPRow
	if err := db.Raw(
		`EXPLAIN QUERY PLAN SELECT * FROM market_snapshots WHERE symbol = ? AND captured_at >= ? AND captured_at <= ? ORDER BY captured_at ASC`,
		"BTCUSDT", t0, t0.Add(time.Hour),
	).Scan(&planBounded).Error; err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN bounded: %v", err)
	}
	foundBounded := false
	for _, p := range planBounded {
		if strings.Contains(p.Detail, "SEARCH market_snapshots USING INDEX idx_market_snapshot_symbol_time (symbol=? AND captured_at>?") {
			foundBounded = true
		}
		if strings.Contains(p.Detail, "USE TEMP B-TREE") {
			t.Fatalf("unexpected temp B-tree sort in SnapshotSeries query plan: %+v", planBounded)
		}
	}
	if !foundBounded {
		t.Fatalf("SnapshotSeries bounded query plan did not use leading-symbol index: %+v", planBounded)
	}

	var planLowerOnly []sqliteEQPRow
	if err := db.Raw(
		`EXPLAIN QUERY PLAN SELECT * FROM market_snapshots WHERE symbol = ? AND captured_at >= ? ORDER BY captured_at ASC`,
		"BTCUSDT", t0,
	).Scan(&planLowerOnly).Error; err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN lower-bound: %v", err)
	}
	foundExact := false
	for _, p := range planLowerOnly {
		if strings.Contains(p.Detail, "SEARCH market_snapshots USING INDEX idx_market_snapshot_symbol_time (symbol=? AND captured_at>?)") {
			foundExact = true
		}
	}
	if !foundExact {
		t.Fatalf("expected SEARCH market_snapshots USING INDEX idx_market_snapshot_symbol_time (symbol=? AND captured_at>?), got %+v", planLowerOnly)
	}

	series, err := mds.SnapshotSeries("BTCUSDT", t0, t0.Add(time.Hour))
	if err != nil || len(series) != 2 || series[0].LastPrice != 95000 || series[1].LastPrice != 95100 {
		t.Fatalf("SnapshotSeries result mismatch: rows=%+v err=%v", series, err)
	}

	// Also verify fresh AutoMigrate creates (symbol, captured_at) via GORM priority tags directly.
	freshDB, err := InitGorm(filepath.Join(t.TempDir(), "fresh_market.db"))
	if err != nil {
		t.Fatalf("InitGorm fresh: %v", err)
	}
	freshSQL, _ := freshDB.DB()
	t.Cleanup(func() { _ = freshSQL.Close() })
	if err := freshDB.AutoMigrate(&MarketSnapshot{}); err != nil {
		t.Fatalf("fresh AutoMigrate: %v", err)
	}
	freshCols, err := sqliteIndexColumns(freshDB, "idx_market_snapshot_symbol_time")
	if err != nil {
		t.Fatalf("fresh PRAGMA index_info: %v", err)
	}
	if len(freshCols) != 2 || freshCols[0].Name != "symbol" || freshCols[1].Name != "captured_at" {
		t.Fatalf("fresh AutoMigrate GORM tags produced wrong column order: %+v", freshCols)
	}
}

func TestOrderStore_CompositeExchangeUniqueIndexesAndMaxTradeIDs(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_orders.db")
	db, err := InitGorm(dbPath)
	if err != nil {
		t.Fatalf("InitGorm: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	// Seed legacy tables with 1-column unique indexes (missing exchange_id).
	if err := db.Exec(`
		CREATE TABLE trader_orders (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			trader_id TEXT NOT NULL,
			exchange_id TEXT NOT NULL DEFAULT '',
			exchange_type TEXT NOT NULL DEFAULT '',
			exchange_order_id TEXT NOT NULL,
			symbol TEXT NOT NULL,
			side TEXT NOT NULL,
			type TEXT NOT NULL,
			quantity REAL NOT NULL,
			status TEXT NOT NULL DEFAULT 'NEW'
		)
	`).Error; err != nil {
		t.Fatalf("create legacy trader_orders: %v", err)
	}
	if err := db.Exec(`CREATE UNIQUE INDEX idx_orders_exchange_unique ON trader_orders(exchange_order_id)`).Error; err != nil {
		t.Fatalf("seed 1-col idx_orders_exchange_unique: %v", err)
	}

	if err := db.Exec(`
		CREATE TABLE trader_fills (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			trader_id TEXT NOT NULL,
			exchange_id TEXT NOT NULL DEFAULT '',
			exchange_type TEXT NOT NULL DEFAULT '',
			order_id INTEGER NOT NULL,
			exchange_order_id TEXT NOT NULL,
			exchange_trade_id TEXT NOT NULL,
			symbol TEXT NOT NULL,
			side TEXT NOT NULL,
			price REAL NOT NULL,
			quantity REAL NOT NULL,
			quote_quantity REAL NOT NULL,
			commission REAL NOT NULL,
			commission_asset TEXT NOT NULL
		)
	`).Error; err != nil {
		t.Fatalf("create legacy trader_fills: %v", err)
	}
	if err := db.Exec(`CREATE UNIQUE INDEX idx_fills_exchange_unique ON trader_fills(exchange_trade_id)`).Error; err != nil {
		t.Fatalf("seed 1-col idx_fills_exchange_unique: %v", err)
	}

	orders := NewOrderStore(db)
	if err := orders.InitTables(); err != nil {
		t.Fatalf("OrderStore.InitTables: %v", err)
	}

	orderIdxCols, err := sqliteIndexColumns(db, "idx_orders_exchange_unique")
	if err != nil || len(orderIdxCols) != 2 || orderIdxCols[0].Name != "exchange_id" || orderIdxCols[1].Name != "exchange_order_id" {
		t.Fatalf("expected 2-col idx_orders_exchange_unique (exchange_id, exchange_order_id), got %+v err=%v", orderIdxCols, err)
	}
	fillIdxCols, err := sqliteIndexColumns(db, "idx_fills_exchange_unique")
	if err != nil || len(fillIdxCols) != 2 || fillIdxCols[0].Name != "exchange_id" || fillIdxCols[1].Name != "exchange_trade_id" {
		t.Fatalf("expected 2-col idx_fills_exchange_unique (exchange_id, exchange_trade_id), got %+v err=%v", fillIdxCols, err)
	}
	exchSymCols, err := sqliteIndexColumns(db, "idx_fills_exch_sym")
	if err != nil || len(exchSymCols) != 2 || exchSymCols[0].Name != "exchange_id" || exchSymCols[1].Name != "symbol" {
		t.Fatalf("expected 2-col idx_fills_exch_sym (exchange_id, symbol), got %+v err=%v", exchSymCols, err)
	}

	// Same exchange_order_id="1001" under two distinct exchange_ids must both succeed.
	ordA := &TraderOrder{
		TraderID:        "trader-a",
		ExchangeID:      "ex-alpha",
		ExchangeType:    "binance",
		ExchangeOrderID: "1001",
		Symbol:          "BTCUSDT",
		Side:            "BUY",
		Type:            "MARKET",
		Quantity:        0.1,
		Status:          "FILLED",
	}
	ordB := &TraderOrder{
		TraderID:        "trader-b",
		ExchangeID:      "ex-beta",
		ExchangeType:    "binance",
		ExchangeOrderID: "1001",
		Symbol:          "BTCUSDT",
		Side:            "BUY",
		Type:            "MARKET",
		Quantity:        0.2,
		Status:          "FILLED",
	}
	if err := db.Create(ordA).Error; err != nil {
		t.Fatalf("insert order 1001 on ex-alpha: %v", err)
	}
	if err := db.Create(ordB).Error; err != nil {
		t.Fatalf("insert order 1001 on ex-beta failed (1-col unique index not migrated?): %v", err)
	}
	// Duplicate (exchange_id, exchange_order_id) on the SAME exchange must still fail unique constraint.
	ordADup := *ordA
	ordADup.ID = 0
	if err := db.Create(&ordADup).Error; err == nil {
		t.Fatal("expected duplicate (ex-alpha, 1001) order insert to fail unique constraint")
	}

	// Seed fills across two exchanges, including 64-bit IDs (>2.1B), lexicographic traps ("99" vs "1000"),
	// and non-numeric trade IDs ("abc_non_numeric", "999999999999_bad").
	fills := []TraderFill{
		{TraderID: "trader-a", ExchangeID: "ex-alpha", OrderID: ordA.ID, ExchangeOrderID: "1001", ExchangeTradeID: "99", Symbol: "BTCUSDT", Side: "BUY", Price: 90000, Quantity: 0.01, QuoteQuantity: 900, Commission: 0.1, CommissionAsset: "USDT"},
		{TraderID: "trader-a", ExchangeID: "ex-alpha", OrderID: ordA.ID, ExchangeOrderID: "1001", ExchangeTradeID: "1000", Symbol: "BTCUSDT", Side: "BUY", Price: 90000, Quantity: 0.01, QuoteQuantity: 900, Commission: 0.1, CommissionAsset: "USDT"},
		{TraderID: "trader-a", ExchangeID: "ex-alpha", OrderID: ordA.ID, ExchangeOrderID: "1001", ExchangeTradeID: "5123456789", Symbol: "BTCUSDT", Side: "BUY", Price: 90000, Quantity: 0.01, QuoteQuantity: 900, Commission: 0.1, CommissionAsset: "USDT"},
		{TraderID: "trader-a", ExchangeID: "ex-alpha", OrderID: ordA.ID, ExchangeOrderID: "1001", ExchangeTradeID: "abc_non_numeric", Symbol: "BTCUSDT", Side: "BUY", Price: 90000, Quantity: 0.01, QuoteQuantity: 900, Commission: 0.1, CommissionAsset: "USDT"},
		{TraderID: "trader-a", ExchangeID: "ex-alpha", OrderID: ordA.ID, ExchangeOrderID: "1001", ExchangeTradeID: "999999999999_bad", Symbol: "BTCUSDT", Side: "BUY", Price: 90000, Quantity: 0.01, QuoteQuantity: 900, Commission: 0.1, CommissionAsset: "USDT"},
		{TraderID: "trader-a", ExchangeID: "ex-alpha", OrderID: ordA.ID, ExchangeOrderID: "1001", ExchangeTradeID: "42", Symbol: "ETHUSDT", Side: "BUY", Price: 3500, Quantity: 0.1, QuoteQuantity: 350, Commission: 0.05, CommissionAsset: "USDT"},
		{TraderID: "trader-a", ExchangeID: "ex-alpha", OrderID: ordA.ID, ExchangeOrderID: "1001", ExchangeTradeID: "250", Symbol: "ETHUSDT", Side: "BUY", Price: 3500, Quantity: 0.1, QuoteQuantity: 350, Commission: 0.05, CommissionAsset: "USDT"},
		{TraderID: "trader-a", ExchangeID: "ex-alpha", OrderID: ordA.ID, ExchangeOrderID: "1001", ExchangeTradeID: "abc_only_symbol", Symbol: "SOLUSDT", Side: "BUY", Price: 200, Quantity: 1, QuoteQuantity: 200, Commission: 0.02, CommissionAsset: "USDT"},
		// Same exchange_trade_id="250" under ex-beta (verifies composite fill uniqueness) + higher BTC trade ID on ex-beta.
		{TraderID: "trader-b", ExchangeID: "ex-beta", OrderID: ordB.ID, ExchangeOrderID: "1001", ExchangeTradeID: "250", Symbol: "ETHUSDT", Side: "BUY", Price: 3500, Quantity: 0.1, QuoteQuantity: 350, Commission: 0.05, CommissionAsset: "USDT"},
		{TraderID: "trader-b", ExchangeID: "ex-beta", OrderID: ordB.ID, ExchangeOrderID: "1001", ExchangeTradeID: "88888888888", Symbol: "BTCUSDT", Side: "BUY", Price: 90000, Quantity: 0.01, QuoteQuantity: 900, Commission: 0.1, CommissionAsset: "USDT"},
	}
	for i := range fills {
		if err := db.Create(&fills[i]).Error; err != nil {
			t.Fatalf("insert fill[%d] (%s/%s): %v", i, fills[i].ExchangeID, fills[i].ExchangeTradeID, err)
		}
	}

	maxAlpha, err := orders.GetMaxTradeIDsByExchange("ex-alpha")
	if err != nil {
		t.Fatalf("GetMaxTradeIDsByExchange(ex-alpha): %v", err)
	}
	if len(maxAlpha) != 2 || maxAlpha["BTCUSDT"] != 5123456789 || maxAlpha["ETHUSDT"] != 250 {
		t.Fatalf("unexpected max trade IDs for ex-alpha: %+v", maxAlpha)
	}
	if _, hasSOL := maxAlpha["SOLUSDT"]; hasSOL {
		t.Fatalf("expected SOLUSDT with only non-numeric trade IDs to be ignored, got %+v", maxAlpha)
	}

	maxBeta, err := orders.GetMaxTradeIDsByExchange("ex-beta")
	if err != nil {
		t.Fatalf("GetMaxTradeIDsByExchange(ex-beta): %v", err)
	}
	if len(maxBeta) != 2 || maxBeta["BTCUSDT"] != 88888888888 || maxBeta["ETHUSDT"] != 250 {
		t.Fatalf("unexpected max trade IDs for ex-beta: %+v", maxBeta)
	}

	// Verify SQLite uses idx_fills_exch_sym for the grouped max-trade-id query.
	var fillPlan []sqliteEQPRow
	if err := db.Raw(`
		EXPLAIN QUERY PLAN
		SELECT symbol, MAX(CAST(exchange_trade_id AS INTEGER)) AS max_trade_id
		FROM trader_fills
		WHERE exchange_id = ?
		  AND symbol <> ''
		  AND exchange_trade_id GLOB '[0-9]*'
		  AND exchange_trade_id NOT GLOB '*[^0-9]*'
		GROUP BY symbol
	`, "ex-alpha").Scan(&fillPlan).Error; err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN GetMaxTradeIDsByExchange: %v", err)
	}
	usedExchSymIdx := false
	for _, p := range fillPlan {
		if strings.Contains(p.Detail, "idx_fills_exch_sym") {
			usedExchSymIdx = true
		}
	}
	if !usedExchSymIdx {
		t.Fatalf("expected GetMaxTradeIDsByExchange query plan to use idx_fills_exch_sym, got %+v", fillPlan)
	}
}

func TestPositionStore_PartialUniqueIndexBlocksDuplicateOpen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "positions.db")
	db, err := InitGorm(dbPath)
	if err != nil {
		t.Fatalf("InitGorm: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	// First create table without partial index to verify legacy duplicate OPEN safeguard migration.
	if err := db.AutoMigrate(&TraderPosition{}); err != nil {
		t.Fatalf("pre-migration AutoMigrate: %v", err)
	}
	nowMs := time.Now().UTC().UnixMilli()
	dupOld1 := &TraderPosition{TraderID: "t1", ExchangeID: "ex1", Symbol: "ETHUSDT", Side: "SHORT", Quantity: 1, EntryPrice: 3000, EntryTime: nowMs - 3000, Status: "OPEN"}
	dupOld2 := &TraderPosition{TraderID: "t1", ExchangeID: "ex1", Symbol: "ETHUSDT", Side: "SHORT", Quantity: 2, EntryPrice: 3100, EntryTime: nowMs - 2000, Status: "OPEN"}
	dupNewest := &TraderPosition{TraderID: "t1", ExchangeID: "ex1", Symbol: "ETHUSDT", Side: "SHORT", Quantity: 3, EntryPrice: 3200, EntryTime: nowMs - 1000, Status: "OPEN"}
	singleOpen := &TraderPosition{TraderID: "t1", ExchangeID: "ex1", Symbol: "EDENUSDT", Side: "LONG", Quantity: 10, EntryPrice: 0.5, EntryTime: nowMs - 5000, Status: "OPEN"}
	for _, row := range []*TraderPosition{dupOld1, dupOld2, dupNewest, singleOpen} {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed pre-migration position: %v", err)
		}
	}

	positions := NewPositionStore(db)
	if err := positions.InitTables(); err != nil {
		t.Fatalf("PositionStore.InitTables (first run): %v", err)
	}
	// Re-run InitTables to confirm idempotency.
	if err := positions.InitTables(); err != nil {
		t.Fatalf("PositionStore.InitTables (second run): %v", err)
	}

	checkPos := func(id int64) TraderPosition {
		t.Helper()
		var p TraderPosition
		if err := db.First(&p, id).Error; err != nil {
			t.Fatalf("load position %d: %v", id, err)
		}
		return p
	}
	if p1 := checkPos(dupOld1.ID); p1.Status != "CLOSED" || p1.CloseReason != "dedup_schema_migration" {
		t.Fatalf("expected dupOld1 closed with dedup_schema_migration, got %+v", p1)
	}
	if p2 := checkPos(dupOld2.ID); p2.Status != "CLOSED" || p2.CloseReason != "dedup_schema_migration" {
		t.Fatalf("expected dupOld2 closed with dedup_schema_migration, got %+v", p2)
	}
	if p3 := checkPos(dupNewest.ID); p3.Status != "OPEN" {
		t.Fatalf("expected newest duplicate row to stay OPEN, got %+v", p3)
	}
	if single := checkPos(singleOpen.ID); single.Status != "OPEN" {
		t.Fatalf("expected single OPEN row (COUNT=1) to remain untouched by schema dedup, got %+v", single)
	}

	// Two CLOSED rows for (t1, ex1, BTCUSDT, LONG) must succeed.
	closed1 := &TraderPosition{
		TraderID:    "t1",
		ExchangeID:  "ex1",
		Symbol:      "BTCUSDT",
		Side:        "LONG",
		Quantity:    0.1,
		EntryPrice:  90000,
		EntryTime:   nowMs - 10000,
		ExitPrice:   91000,
		ExitTime:    nowMs - 9000,
		Status:      "CLOSED",
		CloseReason: "tp",
	}
	closed2 := &TraderPosition{
		TraderID:    "t1",
		ExchangeID:  "ex1",
		Symbol:      "BTCUSDT",
		Side:        "LONG",
		Quantity:    0.2,
		EntryPrice:  92000,
		EntryTime:   nowMs - 8000,
		ExitPrice:   91500,
		ExitTime:    nowMs - 7000,
		Status:      "CLOSED",
		CloseReason: "sl",
	}
	if err := db.Create(closed1).Error; err != nil {
		t.Fatalf("first CLOSED row failed: %v", err)
	}
	if err := db.Create(closed2).Error; err != nil {
		t.Fatalf("second CLOSED row for (t1, ex1, BTCUSDT, LONG) failed: %v", err)
	}

	// First OPEN row for (t1, ex1, BTCUSDT, LONG) must succeed.
	open1 := &TraderPosition{
		TraderID:   "t1",
		ExchangeID: "ex1",
		Symbol:     "BTCUSDT",
		Side:       "LONG",
		Quantity:   0.15,
		EntryPrice: 93000,
		EntryTime:  nowMs - 500,
		Status:     "OPEN",
	}
	if err := db.Create(open1).Error; err != nil {
		t.Fatalf("first OPEN row for (t1, ex1, BTCUSDT, LONG) failed: %v", err)
	}

	// Second OPEN row for (t1, ex1, BTCUSDT, LONG) must fail unique constraint.
	open2 := &TraderPosition{
		TraderID:   "t1",
		ExchangeID: "ex1",
		Symbol:     "BTCUSDT",
		Side:       "LONG",
		Quantity:   0.25,
		EntryPrice: 93500,
		EntryTime:  nowMs,
		Status:     "OPEN",
	}
	err = db.Create(open2).Error
	if err == nil {
		t.Fatal("expected second OPEN row for (t1, ex1, BTCUSDT, LONG) to fail unique constraint")
	}
	if !strings.Contains(strings.ToUpper(err.Error()), "UNIQUE") {
		t.Fatalf("expected UNIQUE constraint failure, got: %v", err)
	}
}
