package store

import (
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func newLifecycleStore(t *testing.T) *PositionLifecycleStore {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	s := NewPositionLifecycleStore(db)
	if err := s.initTables(); err != nil {
		t.Fatalf("init lifecycle tables: %v", err)
	}
	return s
}

// TestLifecycleTransitions walks one row through the full state machine:
// intent → filled (open) → peak persisted → closed with outcome mirrored.
func TestLifecycleTransitions(t *testing.T) {
	s := newLifecycleStore(t)

	lc := &PositionLifecycle{
		TraderID: "trader-1", ExchangeID: "ex-1", ExchangeType: "binance",
		Symbol: "BTCUSDT", Side: "LONG",
		PlannedEntryPrice: 60000, PlannedQuantity: 0.5, Leverage: 10,
		StopLoss: 58000, TakeProfit: 66000,
	}
	if err := s.CreateIntent(lc); err != nil {
		t.Fatalf("create intent: %v", err)
	}
	if lc.ID == 0 || lc.State != LifecycleStateIntent || lc.Origin != LifecycleOriginIntent {
		t.Fatalf("intent not initialized: %+v", lc)
	}

	// The intent is findable as the oldest open intent for its slot.
	got, err := s.OldestOpenIntent("trader-1", "BTCUSDT", "LONG")
	if err != nil || got == nil || got.ID != lc.ID {
		t.Fatalf("oldest open intent: got=%v err=%v", got, err)
	}

	entryMs := time.Now().UTC().UnixMilli()
	if err := s.MarkFilled(lc.ID, 42, 60100, 0.5, entryMs, "ord-1"); err != nil {
		t.Fatalf("mark filled: %v", err)
	}
	open, err := s.OpenBySymbolSide("trader-1", "BTCUSDT", "LONG")
	if err != nil || open == nil {
		t.Fatalf("open by symbol/side: %v %v", open, err)
	}
	if open.State != LifecycleStateOpen || open.PositionID != 42 || open.EntryPrice != 60100 || open.EntryTime != entryMs {
		t.Fatalf("filled row wrong: %+v", open)
	}
	if byPos, _ := s.GetByPositionID(42); byPos == nil || byPos.ID != lc.ID {
		t.Fatalf("get by position id: %v", byPos)
	}
	// No intent remains for the slot once filled.
	if again, _ := s.OldestOpenIntent("trader-1", "BTCUSDT", "LONG"); again != nil {
		t.Fatalf("intent still open after fill: %+v", again)
	}

	if err := s.UpdatePeak(lc.ID, 25.5, 2.55, 61500); err != nil {
		t.Fatalf("update peak: %v", err)
	}
	if err := s.MarkClosed(lc.ID, 63000, entryMs+3600_000, "ord-2", "take_profit", 1450, 30); err != nil {
		t.Fatalf("mark closed: %v", err)
	}
	rows, err := s.ListByTrader("trader-1", 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("list by trader: rows=%d err=%v", len(rows), err)
	}
	closed := rows[0]
	if closed.State != LifecycleStateClosed || closed.PeakPnLPct != 25.5 || closed.PeakPrice != 61500 ||
		closed.ExitPrice != 63000 || closed.RealizedPnL != 1450 || closed.Fee != 30 || closed.CloseReason != "take_profit" {
		t.Fatalf("closed row wrong: %+v", closed)
	}
	// Closed rows leave the active set.
	if active, _ := s.ListActiveByTrader("trader-1"); len(active) != 0 {
		t.Fatalf("closed row still active: %v", active)
	}
}

// TestLifecycleAdoptedAndFailed covers the two side exits: adopted rows are
// born open, and intents can be failed with a reason.
func TestLifecycleAdoptedAndFailed(t *testing.T) {
	s := newLifecycleStore(t)

	adopted := &PositionLifecycle{
		TraderID: "trader-1", Symbol: "ETHUSDT", Side: "SHORT",
		EntryPrice: 3000, Quantity: 2, EntryTime: time.Now().UTC().UnixMilli(),
	}
	if err := s.CreateAdopted(adopted); err != nil {
		t.Fatalf("create adopted: %v", err)
	}
	if adopted.State != LifecycleStateOpen || adopted.Origin != LifecycleOriginAdopted {
		t.Fatalf("adopted row wrong: %+v", adopted)
	}

	doomed := &PositionLifecycle{TraderID: "trader-1", Symbol: "SOLUSDT", Side: "LONG"}
	if err := s.CreateIntent(doomed); err != nil {
		t.Fatalf("create intent: %v", err)
	}
	if err := s.MarkFailed(doomed.ID, "order rejected"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	rows, _ := s.ListByTrader("trader-1", 10)
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(rows))
	}
	for _, r := range rows {
		if r.ID == doomed.ID && (r.State != LifecycleStateFailed || r.FailReason != "order rejected") {
			t.Fatalf("failed row wrong: %+v", r)
		}
	}
	if active, _ := s.ListActiveByTrader("trader-1"); len(active) != 1 || active[0].ID != adopted.ID {
		t.Fatalf("active set wrong: %v", active)
	}
}

func TestOpenBySymbolSideReturnsNewest(t *testing.T) {
	s := newLifecycleStore(t)

	older := &PositionLifecycle{
		TraderID: "trader-1", Symbol: "EDENUSDT", Side: "LONG",
		EntryPrice: 1.0, Quantity: 10, EntryTime: time.Now().UTC().Add(-2 * time.Hour).UnixMilli(),
	}
	if err := s.CreateAdopted(older); err != nil {
		t.Fatalf("create older: %v", err)
	}
	s.db.Model(&PositionLifecycle{}).Where("id = ?", older.ID).Update("created_at", time.Now().UTC().Add(-2*time.Hour))

	newer := &PositionLifecycle{
		TraderID: "trader-1", Symbol: "EDENUSDT", Side: "LONG",
		EntryPrice: 2.0, Quantity: 20, EntryTime: time.Now().UTC().UnixMilli(),
	}
	if err := s.CreateAdopted(newer); err != nil {
		t.Fatalf("create newer: %v", err)
	}

	got, err := s.OpenBySymbolSide("trader-1", "EDENUSDT", "LONG")
	if err != nil || got == nil {
		t.Fatalf("OpenBySymbolSide: got=%v err=%v", got, err)
	}
	if got.ID != newer.ID {
		t.Fatalf("OpenBySymbolSide returned ID %d (entry=%.1f), want newest ID %d (entry=%.1f)", got.ID, got.EntryPrice, newer.ID, newer.EntryPrice)
	}
}
