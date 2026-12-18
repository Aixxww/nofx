package store

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// P42.3: PositionBuilder classifies a synced open as source="system"
// when its exchange ORDER id is in the system-order registry, and as
// "sync" (adopted/manual) otherwise. Before the fix every synced
// position was hardcoded "sync", which emptied the system track
// record (source <> 'sync') permanently.
func TestPositionBuilderSourceClassification(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	positions := NewPositionStore(db)
	if err := positions.InitTables(); err != nil {
		t.Fatalf("init position table: %v", err)
	}
	if err := db.AutoMigrate(&SystemOrderID{}); err != nil {
		t.Fatalf("migrate system order registry: %v", err)
	}
	// A system-placed order, registered by the placement path under
	// its exchange ORDER id.
	if err := db.Create(&SystemOrderID{
		TraderID: "trader-1", ExchangeID: "ex-1", ExchangeOrderID: "order-123", Symbol: "SOLUSDT", Action: "open_long",
	}).Error; err != nil {
		t.Fatalf("seed system order: %v", err)
	}

	builder := NewPositionBuilder(positions)
	nowMs := int64(1796650000000)
	if err := builder.ProcessTrade("trader-1", "ex-1", "binance", "SOLUSDT", "LONG", "open_long", 10, 100, 0.05, 0, nowMs, "order-123"); err != nil {
		t.Fatalf("process system open: %v", err)
	}
	pos, err := positions.GetOpenPositionBySymbol("trader-1", "SOLUSDT", "LONG")
	if err != nil || pos == nil {
		t.Fatalf("get system position: %v / %v", pos, err)
	}
	if pos.Source != "system" {
		t.Fatalf("source = %q, want system", pos.Source)
	}

	if err := builder.ProcessTrade("trader-1", "ex-1", "binance", "DOGEUSDT", "LONG", "open_long", 100, 0.2, 0.01, 0, nowMs, "order-999"); err != nil {
		t.Fatalf("process manual open: %v", err)
	}
	pos2, err := positions.GetOpenPositionBySymbol("trader-1", "DOGEUSDT", "LONG")
	if err != nil || pos2 == nil {
		t.Fatalf("get manual position: %v / %v", pos2, err)
	}
	if pos2.Source != "sync" {
		t.Fatalf("source = %q, want sync", pos2.Source)
	}
}

// P42.4: OrderSync can process a fill before the placement path
// registers the order ID (background 30s poll vs placement HTTP
// round-trip), stamping the position "sync". RecordSystemOrderID
// must retro-stamp that row when the registration lands, and stay
// idempotent on re-recording.
func TestRecordSystemOrderIDRetroStampsSyncedPosition(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	positions := NewPositionStore(db)
	if err := positions.InitTables(); err != nil {
		t.Fatalf("init position table: %v", err)
	}
	orders := NewOrderStore(db)
	if err := orders.InitTables(); err != nil {
		t.Fatalf("init order tables: %v", err)
	}

	builder := NewPositionBuilder(positions)
	nowMs := int64(1796650000000)
	// The fill syncs BEFORE registration: classified "sync".
	if err := builder.ProcessTrade("trader-1", "ex-1", "binance", "NEARUSDT", "LONG", "open_long", 126, 2.996, 0.1, 0, nowMs, "order-777"); err != nil {
		t.Fatalf("process open: %v", err)
	}
	pos, err := positions.GetOpenPositionBySymbol("trader-1", "NEARUSDT", "LONG")
	if err != nil || pos == nil {
		t.Fatalf("get position: %v / %v", pos, err)
	}
	if pos.Source != "sync" {
		t.Fatalf("pre-registration source = %q, want sync", pos.Source)
	}

	// Registration lands late: the row must flip to "system".
	if err := orders.RecordSystemOrderID("trader-1", "ex-1", "order-777", "NEARUSDT", "open_long", 0); err != nil {
		t.Fatalf("record system order: %v", err)
	}
	pos, err = positions.GetOpenPositionBySymbol("trader-1", "NEARUSDT", "LONG")
	if err != nil || pos == nil {
		t.Fatalf("get position after registration: %v / %v", pos, err)
	}
	if pos.Source != "system" {
		t.Fatalf("post-registration source = %q, want system (retro-stamp)", pos.Source)
	}

	// Idempotent: recording again changes nothing and errors nothing.
	if err := orders.RecordSystemOrderID("trader-1", "ex-1", "order-777", "NEARUSDT", "open_long", 0); err != nil {
		t.Fatalf("re-record system order: %v", err)
	}
	var count int64
	if err := db.Model(&SystemOrderID{}).Count(&count).Error; err != nil {
		t.Fatalf("count registry: %v", err)
	}
	if count != 1 {
		t.Fatalf("registry rows = %d, want 1", count)
	}
}
