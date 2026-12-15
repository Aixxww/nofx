package store

import (
	"encoding/json"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func newDecisionTestDB(t *testing.T) (*gorm.DB, *DecisionStore) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	decisions := NewDecisionStore(db)
	if err := decisions.initTables(); err != nil {
		t.Fatalf("init decision table: %v", err)
	}
	return db, decisions
}

// TestDecisionStoreGetStatistics_CountsOnlyOpenPositions (P2-T2 / MF-40):
// TotalOpenPositions used to count every trader_positions row (OPEN +
// CLOSED). It must count status='OPEN' only, per trader and globally.
func TestDecisionStoreGetStatistics_CountsOnlyOpenPositions(t *testing.T) {
	db, decisions := newDecisionTestDB(t)
	positions := NewPositionStore(db)
	if err := positions.InitTables(); err != nil {
		t.Fatalf("init position table: %v", err)
	}

	now := time.Now().UnixMilli()
	rows := []*TraderPosition{
		{TraderID: "t1", ExchangeID: "ex", Symbol: "BTCUSDT", Side: "LONG", Quantity: 1, EntryPrice: 100, EntryTime: now, Status: "OPEN", CreatedAt: now, UpdatedAt: now},
		{TraderID: "t1", ExchangeID: "ex", Symbol: "ETHUSDT", Side: "LONG", Quantity: 1, EntryPrice: 10, EntryTime: now - 10, ExitTime: now - 5, Status: "CLOSED", CreatedAt: now, UpdatedAt: now},
		{TraderID: "t1", ExchangeID: "ex", Symbol: "SOLUSDT", Side: "SHORT", Quantity: 1, EntryPrice: 10, EntryTime: now - 20, ExitTime: now - 15, Status: "CLOSED", CreatedAt: now, UpdatedAt: now},
		{TraderID: "t2", ExchangeID: "ex", Symbol: "BTCUSDT", Side: "SHORT", Quantity: 1, EntryPrice: 100, EntryTime: now, Status: "OPEN", CreatedAt: now, UpdatedAt: now},
		{TraderID: "t2", ExchangeID: "ex", Symbol: "XRPUSDT", Side: "LONG", Quantity: 1, EntryPrice: 1, EntryTime: now - 20, ExitTime: now - 15, Status: "CLOSED", CreatedAt: now, UpdatedAt: now},
	}
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create position: %v", err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := decisions.LogDecision(&DecisionRecord{TraderID: "t1", CycleNumber: i + 1, Success: i != 2}); err != nil {
			t.Fatalf("log decision: %v", err)
		}
	}

	stats, err := decisions.GetStatistics("t1")
	if err != nil {
		t.Fatalf("GetStatistics: %v", err)
	}
	if stats.TotalOpenPositions != 1 {
		t.Fatalf("t1 TotalOpenPositions = %d, want 1 (OPEN only)", stats.TotalOpenPositions)
	}
	if stats.TotalClosePositions != 2 {
		t.Fatalf("t1 TotalClosePositions = %d, want 2", stats.TotalClosePositions)
	}
	if stats.TotalCycles != 3 || stats.SuccessfulCycles != 2 || stats.FailedCycles != 1 {
		t.Fatalf("t1 cycles = %+v, want 3/2/1", stats)
	}

	all, err := decisions.GetAllStatistics()
	if err != nil {
		t.Fatalf("GetAllStatistics: %v", err)
	}
	if all.TotalOpenPositions != 2 {
		t.Fatalf("all TotalOpenPositions = %d, want 2 (OPEN only)", all.TotalOpenPositions)
	}
	if all.TotalClosePositions != 3 {
		t.Fatalf("all TotalClosePositions = %d, want 3", all.TotalClosePositions)
	}
}

// TestDecisionStore_StructuredColumnsRoundTrip (P2-T2 / MF-27): the new
// additive columns persist and read back; AccountState / Positions are
// no longer silently discarded; "[]" decision_json stays unmarshalable.
func TestDecisionStore_StructuredColumnsRoundTrip(t *testing.T) {
	_, decisions := newDecisionTestDB(t)

	rec := &DecisionRecord{
		TraderID:             "t1",
		CycleNumber:          1,
		Success:              true,
		DecisionJSON:         "[]",
		DroppedDecisionsJSON: `[{"symbol":"BTCUSDT","action":"open_long","reason":"confidence","kind":"dropped"}]`,
		AccountState:         AccountSnapshot{TotalBalance: 1000, AvailableBalance: 800, PositionCount: 1, InitialBalance: 900},
		Positions:            []PositionSnapshot{{Symbol: "ETHUSDT", Side: "long", PositionAmt: 2, EntryPrice: 3000, MarkPrice: 3100, Leverage: 3}},
	}
	if err := decisions.LogDecision(rec); err != nil {
		t.Fatalf("log: %v", err)
	}
	legacy := &DecisionRecord{TraderID: "t1", CycleNumber: 2, Success: true, CycleSkipReason: "no_candidates", Timestamp: time.Now().Add(time.Minute)}
	if err := decisions.LogDecision(legacy); err != nil {
		t.Fatalf("log legacy: %v", err)
	}

	got, err := decisions.GetLatestRecords("t1", 10)
	if err != nil || len(got) != 2 {
		t.Fatalf("GetLatestRecords: %v (n=%d)", err, len(got))
	}
	first := got[0]
	if first.AccountState.TotalBalance != 1000 || first.AccountState.PositionCount != 1 {
		t.Fatalf("AccountState not persisted: %+v", first.AccountState)
	}
	if len(first.Positions) != 1 || first.Positions[0].Symbol != "ETHUSDT" {
		t.Fatalf("Positions not persisted: %+v", first.Positions)
	}
	if first.DroppedDecisionsJSON != rec.DroppedDecisionsJSON {
		t.Fatalf("DroppedDecisionsJSON mismatch: %q", first.DroppedDecisionsJSON)
	}
	var decs []map[string]any
	if err := json.Unmarshal([]byte(first.DecisionJSON), &decs); err != nil || len(decs) != 0 {
		t.Fatalf("decision_json \"[]\" must unmarshal into a slice: %v", err)
	}
	if got[1].CycleSkipReason != "no_candidates" {
		t.Fatalf("CycleSkipReason = %q", got[1].CycleSkipReason)
	}
	if got[1].Positions == nil || len(got[1].Positions) != 0 {
		t.Fatalf("nil Positions should round-trip as empty slice, got %#v", got[1].Positions)
	}
}
