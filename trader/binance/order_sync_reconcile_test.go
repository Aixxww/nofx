package binance

import (
	"encoding/json"
	"math"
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

// TestBinanceOrderSyncPropagatesConfiguredLeverageAndFundingFees (P2-T3 /
// MF-28 + MF-37) verifies:
//  1. A synced open whose order is a registered system order carries the
//     configured leverage recorded with it (7x), not the fabricated 1x and
//     not the live account leverage (20x).
//  2. A synced open that is NOT a registered system order falls back to the
//     live positionRisk leverage for the symbol (12x).
//  3. Settled FUNDING_FEE income is ingested once per tranId, stored with the
//     signed-cost convention (+ paid, - rebate), attributed to the positions
//     open at settlement time, split pro-rata by notional when both
//     Hedge-Mode sides are open, mirrored onto the matching lifecycles, and
//     never double-counted by a replayed sync pass.
func TestBinanceOrderSyncPropagatesConfiguredLeverageAndFundingFees(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "binance_sync_p2t3.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()

	const (
		traderID   = "trader-p2t3"
		exchangeID = "ex-bx-p2t3"
	)
	binanceSyncStateMutex.Lock()
	delete(binanceSyncState, exchangeID)
	binanceSyncStateMutex.Unlock()

	nowMs := time.Now().UTC().UnixMilli()
	shortOpenMs := nowMs - 10*60*1000
	ethOpenMs := nowMs - 5*60*1000
	bnbOpenMs := nowMs - 4*60*1000

	// The system registered its ETH open order with configured 7x leverage.
	if err := st.Order().RecordSystemOrderID(traderID, exchangeID, "7001", "ETHUSDT", "open_long", 7); err != nil {
		t.Fatalf("RecordSystemOrderID: %v", err)
	}

	// Hedge-Mode: an ETH SHORT (notional 0.5 * 2000 = 1000) is already open.
	ethShort := &store.TraderPosition{
		TraderID: traderID, ExchangeID: exchangeID, ExchangeType: "binance",
		Symbol: "ETHUSDT", Side: "SHORT", Quantity: 0.5, EntryQuantity: 0.5, EntryPrice: 2000,
		EntryOrderID: "6001", EntryTime: shortOpenMs, Leverage: 5, Status: "OPEN", Source: "system",
	}
	if err := st.Position().Create(ethShort); err != nil {
		t.Fatalf("seed ethShort: %v", err)
	}
	shortLC := &store.PositionLifecycle{TraderID: traderID, Symbol: "ETHUSDT", Side: "SHORT", PositionID: ethShort.ID}
	if err := st.Lifecycle().CreateAdopted(shortLC); err != nil {
		t.Fatalf("seed short lifecycle: %v", err)
	}
	// Open ETH LONG lifecycle not yet linked to a position row (position_id 0).
	longLC := &store.PositionLifecycle{TraderID: traderID, Symbol: "ETHUSDT", Side: "LONG"}
	if err := st.Lifecycle().CreateAdopted(longLC); err != nil {
		t.Fatalf("seed long lifecycle: %v", err)
	}

	var fundingCalls atomic.Int32
	fundingRows := []map[string]interface{}{
		// Settled before any position existed: recorded, attributed to none.
		{"symbol": "ETHUSDT", "incomeType": "FUNDING_FEE", "income": "-0.50", "asset": "USDT", "time": nowMs - 20*60*1000, "tranId": 9000},
		// Fee paid 0.30 while both ETH sides open: LONG 2/3, SHORT 1/3.
		{"symbol": "ETHUSDT", "incomeType": "FUNDING_FEE", "income": "-0.30", "asset": "USDT", "time": nowMs - 2*60*1000, "tranId": 9001},
		// Rebate received 0.06 while both ETH sides open.
		{"symbol": "ETHUSDT", "incomeType": "FUNDING_FEE", "income": "0.06", "asset": "USDT", "time": nowMs - 60*1000, "tranId": 9002},
		// BNB fee paid 0.012 while the manual BNB LONG is open.
		{"symbol": "BNBUSDT", "incomeType": "FUNDING_FEE", "income": "-0.012", "asset": "USDT", "time": nowMs - 60*1000, "tranId": 9003},
		// Symbol never held: recorded, attributed to none.
		{"symbol": "XRPUSDT", "incomeType": "FUNDING_FEE", "income": "-0.07", "asset": "USDT", "time": nowMs - 60*1000, "tranId": 9004},
	}

	tr, srv := newTestFuturesTrader(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/fapi/v1/income":
			switch r.URL.Query().Get("incomeType") {
			case "FUNDING_FEE":
				fundingCalls.Add(1)
				_ = json.NewEncoder(w).Encode(fundingRows)
			case "COMMISSION":
				_ = json.NewEncoder(w).Encode([]map[string]interface{}{
					{"symbol": "ETHUSDT", "incomeType": "COMMISSION", "income": "-0.8", "asset": "USDT", "time": ethOpenMs, "tranId": 8001},
					{"symbol": "BNBUSDT", "incomeType": "COMMISSION", "income": "-0.24", "asset": "USDT", "time": bnbOpenMs, "tranId": 8002},
				})
			default:
				_ = json.NewEncoder(w).Encode([]map[string]interface{}{})
			}

		case strings.Contains(r.URL.Path, "positionRisk"):
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{"symbol": "ETHUSDT", "positionAmt": "1", "entryPrice": "2000", "markPrice": "2000", "unRealizedProfit": "0", "leverage": "20", "marginType": "cross", "positionSide": "LONG"},
				{"symbol": "ETHUSDT", "positionAmt": "-0.5", "entryPrice": "2000", "markPrice": "2000", "unRealizedProfit": "0", "leverage": "20", "marginType": "cross", "positionSide": "SHORT"},
				{"symbol": "BNBUSDT", "positionAmt": "1", "entryPrice": "600", "markPrice": "600", "unRealizedProfit": "0", "leverage": "12", "marginType": "cross", "positionSide": "LONG"},
			})

		case r.URL.Path == "/fapi/v1/userTrades":
			switch r.URL.Query().Get("symbol") {
			case "ETHUSDT":
				_ = json.NewEncoder(w).Encode([]map[string]interface{}{
					{"id": 1001, "symbol": "ETHUSDT", "orderId": 7001, "side": "BUY", "positionSide": "LONG",
						"price": "2000", "qty": "1", "realizedPnl": "0", "commission": "0.8", "commissionAsset": "USDT", "time": ethOpenMs},
				})
			case "BNBUSDT":
				_ = json.NewEncoder(w).Encode([]map[string]interface{}{
					{"id": 2001, "symbol": "BNBUSDT", "orderId": 7002, "side": "BUY", "positionSide": "LONG",
						"price": "600", "qty": "1", "realizedPnl": "0", "commission": "0.24", "commissionAsset": "USDT", "time": bnbOpenMs},
				})
			default:
				_ = json.NewEncoder(w).Encode([]map[string]interface{}{})
			}

		default:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{})
		}
	})
	defer srv.Close()

	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

	verify := func(pass int) {
		t.Helper()
		ethLong, err := st.Position().GetOpenPositionBySymbol(traderID, "ETHUSDT", "LONG")
		if err != nil || ethLong == nil {
			t.Fatalf("pass %d: ETH LONG not built: %v %v", pass, ethLong, err)
		}
		if ethLong.Leverage != 7 {
			t.Fatalf("pass %d: ETH LONG leverage = %d, want configured 7 (not fabricated 1, not live 20)", pass, ethLong.Leverage)
		}
		if ethLong.Source != "system" {
			t.Fatalf("pass %d: ETH LONG source = %q, want system", pass, ethLong.Source)
		}
		bnbLong, err := st.Position().GetOpenPositionBySymbol(traderID, "BNBUSDT", "LONG")
		if err != nil || bnbLong == nil {
			t.Fatalf("pass %d: BNB LONG not built: %v %v", pass, bnbLong, err)
		}
		if bnbLong.Leverage != 12 {
			t.Fatalf("pass %d: BNB LONG leverage = %d, want live fallback 12", pass, bnbLong.Leverage)
		}

		// LONG: 0.30*2/3 - 0.06*2/3 = 0.16; SHORT: 0.30/3 - 0.06/3 = 0.08.
		if !near(ethLong.FundingFee, 0.16) {
			t.Fatalf("pass %d: ETH LONG funding_fee = %.12f, want 0.16", pass, ethLong.FundingFee)
		}
		shortAfter, err := st.Position().GetPositionByID(ethShort.ID)
		if err != nil || shortAfter == nil {
			t.Fatalf("pass %d: load ETH SHORT: %v %v", pass, shortAfter, err)
		}
		if !near(shortAfter.FundingFee, 0.08) {
			t.Fatalf("pass %d: ETH SHORT funding_fee = %.12f, want 0.08", pass, shortAfter.FundingFee)
		}
		if !near(bnbLong.FundingFee, 0.012) {
			t.Fatalf("pass %d: BNB LONG funding_fee = %.12f, want 0.012", pass, bnbLong.FundingFee)
		}

		lcShort, err := st.Lifecycle().GetByPositionID(ethShort.ID)
		if err != nil || lcShort == nil {
			t.Fatalf("pass %d: load short lifecycle: %v %v", pass, lcShort, err)
		}
		if !near(lcShort.FundingFee, 0.08) {
			t.Fatalf("pass %d: short lifecycle funding_fee = %.12f, want 0.08", pass, lcShort.FundingFee)
		}
		lcLong, err := st.Lifecycle().OpenBySymbolSide(traderID, "ETHUSDT", "LONG")
		if err != nil || lcLong == nil {
			t.Fatalf("pass %d: load long lifecycle: %v %v", pass, lcLong, err)
		}
		if !near(lcLong.FundingFee, 0.16) {
			t.Fatalf("pass %d: long lifecycle funding_fee = %.12f, want 0.16", pass, lcLong.FundingFee)
		}

		var events []store.TraderFundingEvent
		if err := st.GormDB().Where("exchange_id = ?", exchangeID).Order("tran_id ASC").Find(&events).Error; err != nil {
			t.Fatalf("pass %d: list funding events: %v", pass, err)
		}
		if len(events) != len(fundingRows) {
			t.Fatalf("pass %d: funding events = %d, want %d (deduplicated on tran_id)", pass, len(events), len(fundingRows))
		}
		wantAttributed := map[int64]int{9000: 0, 9001: 2, 9002: 2, 9003: 1, 9004: 0}
		for _, ev := range events {
			if ev.AttributedPositions != wantAttributed[ev.TranID] {
				t.Fatalf("pass %d: tran %d attributed_positions = %d, want %d", pass, ev.TranID, ev.AttributedPositions, wantAttributed[ev.TranID])
			}
			if !near(ev.FundingFee, -ev.Income) {
				t.Fatalf("pass %d: tran %d funding_fee %.6f must equal -income %.6f", pass, ev.TranID, ev.FundingFee, ev.Income)
			}
		}
	}

	if err := tr.SyncOrdersFromBinance(traderID, exchangeID, "binance", st); err != nil {
		t.Fatalf("SyncOrdersFromBinance #1: %v", err)
	}
	verify(1)

	// Replay: the same income rows come back; nothing may be double-counted.
	tr.InvalidatePositionCache()
	if err := tr.SyncOrdersFromBinance(traderID, exchangeID, "binance", st); err != nil {
		t.Fatalf("SyncOrdersFromBinance #2: %v", err)
	}
	if fundingCalls.Load() < 2 {
		t.Fatalf("expected FUNDING_FEE income queried on each pass, got %d calls", fundingCalls.Load())
	}
	verify(2)
}
