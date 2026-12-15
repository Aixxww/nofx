package binance

import (
	"encoding/json"
	"net/http"
	"nofx/store"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBinanceOrderSyncClosesSymbolWhenIncomeLagsAndReconcilesZombieRow verifies:
//  1. Method 5 queries DB-OPEN symbols via FromID(lastID+1) even when /fapi/v1/income
//     lags (returns []) and /fapi/v2/positionRisk is already flat, closing SOLUSDT.
//  2. Single-flight getBinanceSyncMutex + CreateOrderIfAbsent/CreateFillIfAbsent
//     prevent duplicate fills or double ProcessTrade when concurrent syncs race.
//  3. ReconcileOpenPositionsWithLive at the end of SyncOrdersFromBinance force-closes
//     stale zombie OPEN rows (EDENUSDT id=20) that are flat on Binance with no new trades.
//  4. InvalidateBalanceCache clears the 15s cached balance so the next GetBalance hits API.
func TestBinanceOrderSyncClosesSymbolWhenIncomeLagsAndReconcilesZombieRow(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "binance_sync_reconcile.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()

	const (
		traderID   = "trader-bx"
		exchangeID = "ex-bx-p1t7"
	)

	// Reset package-level sync state for isolated exchangeID.
	binanceSyncStateMutex.Lock()
	delete(binanceSyncState, exchangeID)
	binanceSyncStateMutex.Unlock()

	nowMs := time.Now().UTC().UnixMilli()
	openTimeMs := nowMs - 10*60*1000
	latestFillTimeMs := nowMs - 2*60*1000

	// Seed a more recent unrelated BTCUSDT fill (2m ago) so lastSyncTimeMs
	// recovers to latestFillTimeMs - 60_000 (3m ago), ensuring Method 3
	// (GetRecentFillSymbolsByExchange) does NOT include SOLUSDT (opened 10m ago)
	// and SOLUSDT is discovered exclusively via Method 5 (DB OPEN rows).
	btcFill := &store.TraderFill{
		TraderID:        traderID,
		ExchangeID:      exchangeID,
		ExchangeType:    "binance",
		ExchangeOrderID: "900",
		ExchangeTradeID: "900",
		Symbol:          "BTCUSDT",
		Side:            "SELL",
		Price:           90000.0,
		Quantity:        0.01,
		QuoteQuantity:   900.0,
		Commission:      0.36,
		CommissionAsset: "USDT",
		CreatedAt:       latestFillTimeMs,
	}
	if _, err := st.Order().CreateFillIfAbsent(btcFill); err != nil {
		t.Fatalf("seed btcFill: %v", err)
	}

	// Seed SOLUSDT OPEN position + prior open fill (trade id 500) in local DB.
	solOpenOrder := &store.TraderOrder{
		TraderID:        traderID,
		ExchangeID:      exchangeID,
		ExchangeType:    "binance",
		ExchangeOrderID: "500",
		Symbol:          "SOLUSDT",
		Side:            "BUY",
		PositionSide:    "LONG",
		Type:            "MARKET",
		OrderAction:     "open_long",
		Quantity:        2.0,
		Price:           100.0,
		Status:          "FILLED",
		FilledQuantity:  2.0,
		AvgFillPrice:    100.0,
		Commission:      0.08,
		FilledAt:        openTimeMs,
		CreatedAt:       openTimeMs,
		UpdatedAt:       openTimeMs,
	}
	if _, err := st.Order().CreateOrderIfAbsent(solOpenOrder); err != nil {
		t.Fatalf("seed solOpenOrder: %v", err)
	}
	solOpenFill := &store.TraderFill{
		TraderID:        traderID,
		ExchangeID:      exchangeID,
		ExchangeType:    "binance",
		OrderID:         solOpenOrder.ID,
		ExchangeOrderID: "500",
		ExchangeTradeID: "500",
		Symbol:          "SOLUSDT",
		Side:            "BUY",
		Price:           100.0,
		Quantity:        2.0,
		QuoteQuantity:   200.0,
		Commission:      0.08,
		CommissionAsset: "USDT",
		CreatedAt:       openTimeMs,
	}
	if _, err := st.Order().CreateFillIfAbsent(solOpenFill); err != nil {
		t.Fatalf("seed solOpenFill: %v", err)
	}
	solPos := &store.TraderPosition{
		TraderID:      traderID,
		ExchangeID:    exchangeID,
		ExchangeType:  "binance",
		Symbol:        "SOLUSDT",
		Side:          "LONG",
		Quantity:      2.0,
		EntryQuantity: 2.0,
		EntryPrice:    100.0,
		EntryOrderID:  "9500",
		EntryTime:     openTimeMs,
		Leverage:      5,
		Fee:           0.08,
		Status:        "OPEN",
		Source:        "system",
	}
	if err := st.Position().Create(solPos); err != nil {
		t.Fatalf("seed solPos: %v", err)
	}

	// Seed EDENUSDT zombie OPEN row (id=20 archetype: flat on Binance, no new userTrades).
	edenPos := &store.TraderPosition{
		ID:            20,
		TraderID:      traderID,
		ExchangeID:    exchangeID,
		ExchangeType:  "binance",
		Symbol:        "EDENUSDT",
		Side:          "LONG",
		Quantity:      100.0,
		EntryQuantity: 100.0,
		EntryPrice:    0.50,
		EntryOrderID:  "8100",
		EntryTime:     nowMs - 48*60*60*1000,
		UpdatedAt:     nowMs - 36*60*60*1000,
		Leverage:      3,
		RealizedPnL:   -4.25,
		Fee:           0.04,
		Status:        "OPEN",
		Source:        "system",
	}
	if err := st.Position().Create(edenPos); err != nil {
		t.Fatalf("seed edenPos: %v", err)
	}

	var (
		solFromIDSeen  atomic.Int64
		accountFetches atomic.Int32
		incomeStartMs  atomic.Int64
	)

	tr, srv := newTestFuturesTrader(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/fapi/v1/income":
			if stParam := r.URL.Query().Get("startTime"); stParam != "" {
				var parsed int64
				_, _ = json.Number(stParam).Int64()
				if v, err := json.Number(stParam).Int64(); err == nil && parsed == 0 {
					incomeStartMs.CompareAndSwap(0, v)
				}
			}
			// Simulate lagging Binance income API: returns 0 symbols for COMMISSION & REALIZED_PNL!
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{})

		case strings.Contains(r.URL.Path, "positionRisk"):
			// Both SOLUSDT and EDENUSDT are completely flat on Binance!
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{
					"symbol":           "EDENUSDT",
					"positionAmt":      "0",
					"entryPrice":       "0.0",
					"markPrice":        "0.45",
					"unRealizedProfit": "0.0",
					"leverage":         "3",
					"marginType":       "cross",
				},
			})

		case r.URL.Path == "/fapi/v1/userTrades":
			sym := r.URL.Query().Get("symbol")
			fromIDStr := r.URL.Query().Get("fromId")
			if fromIDStr == "" {
				fromIDStr = r.URL.Query().Get("fromID")
			}
			if sym == "SOLUSDT" {
				if v, err := json.Number(fromIDStr).Int64(); err == nil {
					solFromIDSeen.CompareAndSwap(0, v)
				}
				_ = json.NewEncoder(w).Encode([]map[string]interface{}{
					{
						"id":              501,
						"symbol":          "SOLUSDT",
						"orderId":         9501,
						"side":            "SELL",
						"positionSide":    "LONG",
						"price":           "95.00",
						"qty":             "2.00",
						"realizedPnl":     "-10.00",
						"commission":      "0.08",
						"commissionAsset": "USDT",
						"time":            nowMs - 60*1000,
					},
				})
				return
			}
			// EDENUSDT has no new userTrades (aged/missed fill -> zombie row).
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{})

		case strings.Contains(r.URL.Path, "account"):
			n := accountFetches.Add(1)
			avail := "250.00"
			if n > 1 {
				avail = "190.00"
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"totalWalletBalance":    "300.00",
				"availableBalance":      avail,
				"totalUnrealizedProfit": "0.00",
			})

		default:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{})
		}
	})
	defer srv.Close()

	// Race 4 concurrent SyncOrdersFromBinance calls (simulating initial sync goroutine + 30s loop overlap).
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := tr.SyncOrdersFromBinance(traderID, exchangeID, "binance", st); err != nil {
				t.Errorf("SyncOrdersFromBinance failed: %v", err)
			}
		}()
	}
	wg.Wait()

	// 1. Verify restart recovery used max(0, lastFillTimeMs - 60_000) rather than +1000ms.
	if gotStart := incomeStartMs.Load(); gotStart != latestFillTimeMs-60_000 {
		t.Fatalf("expected restart sync startTime = %d (lastFillTimeMs - 60_000), got %d", latestFillTimeMs-60_000, gotStart)
	}

	// 2. Verify Method 5 queried SOLUSDT incrementally via FromID(500+1 = 501) and closed the row once!
	if gotFromID := solFromIDSeen.Load(); gotFromID != 501 {
		t.Fatalf("expected SOLUSDT incremental query fromId=501, got %d", gotFromID)
	}
	solAfter, err := st.Position().GetPositionByID(solPos.ID)
	if err != nil || solAfter == nil {
		t.Fatalf("load solPos after sync: %v %v", solAfter, err)
	}
	if solAfter.Status != "CLOSED" {
		t.Fatalf("expected SOLUSDT status CLOSED when income lagged, got %s", solAfter.Status)
	}
	if solAfter.ExitOrderID != "9501" || solAfter.ExitPrice != 95.0 || solAfter.RealizedPnL != -10.0 {
		t.Fatalf("unexpected SOLUSDT closed metrics (must be applied once): %+v", solAfter)
	}

	// 3. Verify EDENUSDT id=20 zombie OPEN row was reconciled to CLOSED with close_reason='reconcile'!
	edenAfter, err := st.Position().GetPositionByID(edenPos.ID)
	if err != nil || edenAfter == nil {
		t.Fatalf("load edenPos after sync: %v %v", edenAfter, err)
	}
	if edenAfter.Status != "CLOSED" || edenAfter.CloseReason != "reconcile" {
		t.Fatalf("expected EDENUSDT id=20 CLOSED with close_reason='reconcile', got status=%q reason=%q",
			edenAfter.Status, edenAfter.CloseReason)
	}

	// 4. Verify InvalidateBalanceCache forces a fresh balance fetch instead of stale 15s cache.
	bal1, err := tr.GetBalance()
	if err != nil {
		t.Fatalf("GetBalance #1: %v", err)
	}
	if bal1["availableBalance"] != 250.0 {
		t.Fatalf("expected first availableBalance=250.0, got %v", bal1["availableBalance"])
	}
	balCached, err := tr.GetBalance()
	if err != nil || accountFetches.Load() != 1 || balCached["availableBalance"] != 250.0 {
		t.Fatalf("expected second GetBalance served from cache (fetches=%d, bal=%v)", accountFetches.Load(), balCached)
	}
	tr.InvalidateBalanceCache()
	balFresh, err := tr.GetBalance()
	if err != nil {
		t.Fatalf("GetBalance after InvalidateBalanceCache: %v", err)
	}
	if accountFetches.Load() != 2 || balFresh["availableBalance"] != 190.0 {
		t.Fatalf("expected InvalidateBalanceCache to force fresh balance=190.0 (fetches=%d, got=%v)",
			accountFetches.Load(), balFresh["availableBalance"])
	}
}
