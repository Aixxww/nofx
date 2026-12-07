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
