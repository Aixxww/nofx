package trader

import (
	"path/filepath"
	"testing"
	"time"

	"nofx/store"
)

// newLifecycleTestTrader builds a minimal AutoTrader backed by a real
// (temp-file) store with all tables initialized.
func newLifecycleTestTrader(t *testing.T) *AutoTrader {
	t.Helper()
	st, err := store.New(filepath.Join(t.TempDir(), "lifecycle.db"))
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return &AutoTrader{
		id:         "trader-1",
		name:       "lifecycle-test",
		exchangeID: "ex-1",
		exchange:   "binance",
		store:      st,
	}
}

func livePos(symbol, side string, entryPrice, qty float64) map[string]interface{} {
	return map[string]interface{}{
		"symbol":      symbol,
		"side":        side,
		"entryPrice":  entryPrice,
		"markPrice":   entryPrice,
		"positionAmt": qty,
		"leverage":    10.0,
	}
}

// TestSyncLifecyclesFillsIntentFromBook: an intent written before the
// order is filled by reconciliation once OrderSync lands the book row,
// and closes when the book row closes.
func TestSyncLifecyclesFillsIntentFromBook(t *testing.T) {
	at := newLifecycleTestTrader(t)
	st := at.store

	intentID := at.recordLifecycleIntent("open_long", "BTCUSDT", 58000, 66000, 60000, 0.5, 10)
	if intentID == 0 {
		t.Fatal("intent was not recorded")
	}

	// Book row lands (as OrderSync would write it).
	pos := &store.TraderPosition{
		TraderID: "trader-1", ExchangeID: "ex-1", ExchangeType: "binance",
		Symbol: "BTCUSDT", Side: "LONG", Quantity: 0.5, EntryPrice: 60100,
		EntryOrderID: "ord-1", EntryTime: time.Now().UTC().UnixMilli(),
		Leverage: 10, Status: "OPEN",
	}
	if err := st.Position().Create(pos); err != nil {
		t.Fatalf("create book position: %v", err)
	}

	at.syncLifecycles([]map[string]interface{}{livePos("BTCUSDT", "long", 60100, 0.5)})

	lc, err := st.Lifecycle().GetByPositionID(pos.ID)
	if err != nil || lc == nil {
		t.Fatalf("lifecycle not linked to book row: %v %v", lc, err)
	}
	if lc.State != store.LifecycleStateOpen || lc.EntryPrice != 60100 || lc.StopLoss != 58000 || lc.TakeProfit != 66000 {
		t.Fatalf("filled lifecycle wrong: %+v", lc)
	}

	// Book row closes → lifecycle closes with the book's outcome.
	if err := st.Position().ClosePositionFully(pos.ID, 63000, "ord-2", time.Now().UTC().UnixMilli(), 1450, 30, "take_profit"); err != nil {
		t.Fatalf("close book position: %v", err)
	}
	at.syncLifecycles(nil)

	rows, _ := st.Lifecycle().ListByTrader("trader-1", 10)
	if len(rows) != 1 {
		t.Fatalf("expected 1 lifecycle row, got %d", len(rows))
	}
	closed := rows[0]
	if closed.State != store.LifecycleStateClosed || closed.ExitPrice != 63000 ||
		closed.RealizedPnL != 1450 || closed.Fee != 30 || closed.CloseReason != "take_profit" {
		t.Fatalf("closed lifecycle wrong: %+v", closed)
	}
}

// TestSyncLifecyclesAdoptsOrphans: a live position with no intent and no
// book row is adopted; a second sync must not duplicate it.
func TestSyncLifecyclesAdoptsOrphans(t *testing.T) {
	at := newLifecycleTestTrader(t)
	st := at.store

	live := []map[string]interface{}{livePos("ETHUSDT", "short", 3000, -2)}
	at.syncLifecycles(live)
	at.syncLifecycles(live)

	rows, _ := st.Lifecycle().ListByTrader("trader-1", 10)
	if len(rows) != 1 {
		t.Fatalf("expected exactly 1 adopted row, got %d", len(rows))
	}
	adopted := rows[0]
	if adopted.Origin != store.LifecycleOriginAdopted || adopted.State != store.LifecycleStateOpen ||
		adopted.Side != "SHORT" || adopted.Quantity != 2 || adopted.EntryPrice != 3000 {
		t.Fatalf("adopted row wrong: %+v", adopted)
	}
}

// TestSyncLifecyclesExpiresStaleIntent: an intent that never fills and is
// not live is failed after the TTL.
func TestSyncLifecyclesExpiresStaleIntent(t *testing.T) {
	at := newLifecycleTestTrader(t)
	st := at.store

	lc := &store.PositionLifecycle{
		TraderID: "trader-1", Symbol: "SOLUSDT", Side: "LONG",
	}
	if err := st.Lifecycle().CreateIntent(lc); err != nil {
		t.Fatalf("create intent: %v", err)
	}
	// Age the intent beyond the TTL.
	st.GormDB().Model(&store.PositionLifecycle{}).Where("id = ?", lc.ID).
		Update("created_at", time.Now().UTC().Add(-time.Hour))

	at.syncLifecycles(nil)

	rows, _ := st.Lifecycle().ListByTrader("trader-1", 10)
	if len(rows) != 1 || rows[0].State != store.LifecycleStateFailed {
		t.Fatalf("stale intent not failed: %+v", rows)
	}
}

// TestPersistAndHydratePeak: peaks written by the monitor path survive a
// (simulated) restart — a fresh trader over the same store hydrates its
// cache from the lifecycle row.
func TestPersistAndHydratePeak(t *testing.T) {
	at := newLifecycleTestTrader(t)
	st := at.store

	adopted := &store.PositionLifecycle{
		TraderID: "trader-1", Symbol: "BTCUSDT", Side: "LONG",
		EntryPrice: 60000, Quantity: 0.5, EntryTime: time.Now().UTC().UnixMilli(),
	}
	if err := st.Lifecycle().CreateAdopted(adopted); err != nil {
		t.Fatalf("adopt: %v", err)
	}

	at.persistLifecyclePeak("BTCUSDT", "long", 25.5, 2.55, 61500)
	// A lower peak must not overwrite.
	at.persistLifecyclePeak("BTCUSDT", "long", 10, 1, 60600)

	row, _ := st.Lifecycle().OpenBySymbolSide("trader-1", "BTCUSDT", "LONG")
	if row == nil || row.PeakPnLPct != 25.5 || row.PeakPrice != 61500 {
		t.Fatalf("peak not persisted: %+v", row)
	}

	fresh := &AutoTrader{
		id: "trader-1", exchangeID: "ex-1", exchange: "binance", store: st,
		peakPnLCache: make(map[string]float64),
	}
	fresh.hydratePeakCacheFromLifecycles()
	if got := fresh.peakPnLCache["BTCUSDT_long"]; got != 25.5 {
		t.Fatalf("peak not hydrated after restart: cache=%v", fresh.peakPnLCache)
	}
}

// D-07: closing a lifecycle row clears peakPnLCache so a later trade on the
// same symbol+side does not inherit the old trade's peak.
func TestPeakCacheClearedOnLifecycleClose(t *testing.T) {
	at := newLifecycleTestTrader(t)
	at.peakPnLCache = map[string]float64{"BTCUSDT_long": 45.0}
	at.protectorPartialDone = map[int64]bool{}

	lc := &store.PositionLifecycle{
		TraderID: "trader-1", Symbol: "BTCUSDT", Side: "LONG",
		EntryPrice: 60000, Quantity: 0.5, EntryTime: time.Now().UTC().UnixMilli(),
	}
	if err := at.store.Lifecycle().CreateAdopted(lc); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	at.protectorPartialDone[lc.ID] = true

	// Empty (non-nil) live slice: adopted row is missing from live book -> closed_external.
	at.syncLifecycles([]map[string]interface{}{})

	at.peakPnLCacheMutex.RLock()
	_, stillCached := at.peakPnLCache["BTCUSDT_long"]
	at.peakPnLCacheMutex.RUnlock()
	if stillCached {
		t.Fatal("expected BTCUSDT_long cleared from peakPnLCache on lifecycle close")
	}
	if at.protectorPartialDone[lc.ID] {
		t.Fatal("expected protectorPartialDone cleared on lifecycle close")
	}
}

// D-07: tick 1 spikes while intent is not yet open (populating peakPnLCache);
// tick 2 fills the intent when mark is underwater. PeakPrice must NOT be
// poisoned with tick 2's underwater markPrice.
func TestCheckPositionDrawdownDoesNotPoisonPeakPriceWithUnderwaterMark(t *testing.T) {
	at := newLifecycleTestTrader(t)
	at.peakPnLCache = make(map[string]float64)
	mock := &p45MockTrader{
		positions: []map[string]interface{}{
			{
				"symbol":      "ETHUSDT",
				"side":        "long",
				"entryPrice":  100.0,
				"markPrice":   101.8, // +0.9R spike on tick 1
				"positionAmt": 1.0,
				"leverage":    10.0,
			},
		},
	}
	at.trader = mock

	// Intent exists on tick 1, book row not synced yet (still within grace).
	_ = at.recordLifecycleIntent("open_long", "ETHUSDT", 98, 106, 100, 1, 10)
	at.checkPositionDrawdown()

	// Book row lands before tick 2, and mark drops underwater to 99.6 (-0.2R).
	pos := &store.TraderPosition{
		TraderID: "trader-1", ExchangeID: "ex-1", ExchangeType: "binance",
		Symbol: "ETHUSDT", Side: "LONG", Quantity: 1, EntryPrice: 100,
		EntryOrderID: "ord-1", EntryTime: time.Now().UTC().UnixMilli(),
		Leverage: 10, Status: "OPEN",
	}
	if err := at.store.Position().Create(pos); err != nil {
		t.Fatalf("create book pos: %v", err)
	}
	mock.positions[0]["markPrice"] = 99.6
	at.checkPositionDrawdown()

	lc, err := at.store.Lifecycle().OpenBySymbolSide("trader-1", "ETHUSDT", "LONG")
	if err != nil || lc == nil {
		t.Fatalf("open lc: %v %v", lc, err)
	}
	if lc.PeakPrice != 0 {
		t.Fatalf("underwater mark 99.6 poisoned PeakPrice = %v, want 0", lc.PeakPrice)
	}
}
