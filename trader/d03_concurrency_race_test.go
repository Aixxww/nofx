package trader

import (
	"errors"
	"fmt"
	"nofx/kernel"
	"nofx/market"
	"nofx/notify"
	"nofx/store"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type threadSafeD03Exchange struct {
	mu                  sync.RWMutex
	availableBalance    float64
	cachedBalance       float64
	balanceCacheValid   bool
	positions           []map[string]interface{}
	cachedPositions     []map[string]interface{}
	posCacheValid       bool
	orderSeq            int64
	orderStatusErr      error
	orderStatusMap      map[string]map[string]interface{}
	cancelCalls         atomic.Int64
	invalidatePosCount  atomic.Int64
	invalidateBalCount  atomic.Int64
	getBalanceLiveCount atomic.Int64
}

func newThreadSafeD03Exchange() *threadSafeD03Exchange {
	return &threadSafeD03Exchange{
		availableBalance: 1000.0,
		orderStatusMap:   make(map[string]map[string]interface{}),
	}
}

func (e *threadSafeD03Exchange) InvalidatePositionCache() {
	e.invalidatePosCount.Add(1)
	e.mu.Lock()
	e.posCacheValid = false
	e.cachedPositions = nil
	e.mu.Unlock()
}

func (e *threadSafeD03Exchange) InvalidateBalanceCache() {
	e.invalidateBalCount.Add(1)
	e.mu.Lock()
	e.balanceCacheValid = false
	e.mu.Unlock()
}

func (e *threadSafeD03Exchange) GetBalance() (map[string]interface{}, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.balanceCacheValid {
		e.cachedBalance = e.availableBalance
		e.balanceCacheValid = true
		e.getBalanceLiveCount.Add(1)
	}
	return map[string]interface{}{
		"totalWalletBalance":    1000.0,
		"availableBalance":      e.cachedBalance,
		"totalUnrealizedProfit": 0.0,
	}, nil
}

func (e *threadSafeD03Exchange) GetPositions() ([]map[string]interface{}, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.posCacheValid {
		cp := make([]map[string]interface{}, 0, len(e.positions))
		for _, p := range e.positions {
			m := make(map[string]interface{}, len(p))
			for k, v := range p {
				m[k] = v
			}
			cp = append(cp, m)
		}
		e.cachedPositions = cp
		e.posCacheValid = true
	}
	out := make([]map[string]interface{}, 0, len(e.cachedPositions))
	for _, p := range e.cachedPositions {
		m := make(map[string]interface{}, len(p))
		for k, v := range p {
			m[k] = v
		}
		out = append(out, m)
	}
	return out, nil
}

func (e *threadSafeD03Exchange) OpenLong(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.orderSeq++
	id := e.orderSeq
	margin := (quantity * 100.0) / float64(max(1, leverage))
	if e.availableBalance >= margin {
		e.availableBalance -= margin
	}
	e.positions = append(e.positions, map[string]interface{}{
		"symbol":      symbol,
		"side":        "long",
		"entryPrice":  100.0,
		"markPrice":   100.0,
		"positionAmt": quantity,
		"leverage":    float64(leverage),
	})
	return map[string]interface{}{"orderId": id, "symbol": symbol, "status": "FILLED"}, nil
}

func (e *threadSafeD03Exchange) OpenShort(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.orderSeq++
	id := e.orderSeq
	margin := (quantity * 100.0) / float64(max(1, leverage))
	if e.availableBalance >= margin {
		e.availableBalance -= margin
	}
	e.positions = append(e.positions, map[string]interface{}{
		"symbol":      symbol,
		"side":        "short",
		"entryPrice":  100.0,
		"markPrice":   100.0,
		"positionAmt": -quantity,
		"leverage":    float64(leverage),
	})
	return map[string]interface{}{"orderId": id, "symbol": symbol, "status": "FILLED"}, nil
}

func (e *threadSafeD03Exchange) CloseLong(symbol string, quantity float64) (map[string]interface{}, error) {
	return e.closeSide(symbol, "long")
}

func (e *threadSafeD03Exchange) CloseShort(symbol string, quantity float64) (map[string]interface{}, error) {
	return e.closeSide(symbol, "short")
}

func (e *threadSafeD03Exchange) closeSide(symbol, side string) (map[string]interface{}, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.orderSeq++
	id := e.orderSeq
	kept := e.positions[:0]
	for _, p := range e.positions {
		if fmt.Sprint(p["symbol"]) == symbol && strings.EqualFold(fmt.Sprint(p["side"]), side) {
			e.availableBalance = min(1000.0, e.availableBalance+40.0)
			continue
		}
		kept = append(kept, p)
	}
	e.positions = kept
	return map[string]interface{}{"orderId": id, "symbol": symbol, "status": "FILLED"}, nil
}

func (e *threadSafeD03Exchange) SetLeverage(string, int) error                         { return nil }
func (e *threadSafeD03Exchange) GetMarketPrice(string) (float64, error)                { return 100.0, nil }
func (e *threadSafeD03Exchange) SetStopLoss(string, string, float64, float64) error    { return nil }
func (e *threadSafeD03Exchange) SetTakeProfit(string, string, float64, float64) error  { return nil }
func (e *threadSafeD03Exchange) CancelStopLossOrders(string) error                     { return nil }
func (e *threadSafeD03Exchange) CancelTakeProfitOrders(string) error                   { return nil }
func (e *threadSafeD03Exchange) CancelAllOrders(string) error                          { return nil }
func (e *threadSafeD03Exchange) CancelStopOrders(string) error                         { return nil }
func (e *threadSafeD03Exchange) SetMarginMode(string, bool) error                       { return nil }
func (e *threadSafeD03Exchange) FormatQuantity(_ string, quantity float64) (string, error) {
	return fmt.Sprintf("%.4f", quantity), nil
}
func (e *threadSafeD03Exchange) GetOrderStatus(symbol, orderID string) (map[string]interface{}, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.orderStatusErr != nil {
		return nil, e.orderStatusErr
	}
	if st, ok := e.orderStatusMap[orderID]; ok {
		cp := make(map[string]interface{}, len(st))
		for k, v := range st {
			cp[k] = v
		}
		return cp, nil
	}
	return map[string]interface{}{
		"orderId":     orderID,
		"symbol":      symbol,
		"status":      "FILLED",
		"executedQty": 1.0,
		"avgPrice":    100.0,
	}, nil
}
func (e *threadSafeD03Exchange) GetClosedPnL(time.Time, int) ([]ClosedPnLRecord, error) {
	return nil, nil
}
func (e *threadSafeD03Exchange) GetTrades(time.Time, int) ([]TradeRecord, error) { return nil, nil }
func (e *threadSafeD03Exchange) GetOpenOrders(string) ([]OpenOrder, error)       { return nil, nil }
func (e *threadSafeD03Exchange) CancelOrder(symbol, orderID string) error {
	e.cancelCalls.Add(1)
	e.mu.Lock()
	e.orderStatusMap[orderID] = map[string]interface{}{
		"orderId":     orderID,
		"symbol":      symbol,
		"status":      "CANCELED",
		"executedQty": 0.0,
		"avgPrice":    0.0,
	}
	e.mu.Unlock()
	return nil
}
func (e *threadSafeD03Exchange) PlacePostOnlyOrder(symbol, side, positionSide string, price, quantity float64, leverage int) (*PostOnlyOrderResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.orderSeq++
	oid := fmt.Sprintf("po-%d", e.orderSeq)
	return &PostOnlyOrderResult{
		OrderID:     oid,
		Status:      "FILLED",
		Price:       price,
		Quantity:    quantity,
		ExecutedQty: quantity,
		AvgPrice:    price,
	}, nil
}

// TestD03ConcurrentCycleMonitorAndOrderSyncRace exercises concurrent cycle
// execution, 1-minute monitor ticks, HTTP GetStatus reads, firstSeenMu map
// operations, balance/position cache invalidation, non-destructive MarkFilled,
// and atomic CreateOrderIfAbsent / CreateFillIfAbsent under -race.
func TestD03ConcurrentCycleMonitorAndOrderSyncRace(t *testing.T) {
	origDispatcher := notify.Default
	notify.Default = notify.NewDispatcher(256)
	defer func() { notify.Default = origDispatcher }()

	origFetch := fetchOrderMarketDataFunc
	defer func() { fetchOrderMarketDataFunc = origFetch }()
	fetchOrderMarketDataFunc = func(symbol, exchange string) (*market.Data, error) {
		return &market.Data{Symbol: symbol, CurrentPrice: 100.0}, nil
	}

	st, err := store.New(filepath.Join(t.TempDir(), "d03_race.db"))
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer st.Close()

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.MaxPositions = 4
	cfg.RiskControl.MinPositionSize = 12
	ex := newThreadSafeD03Exchange()

	at := &AutoTrader{
		id:                    "trader-d03",
		name:                  "D03 Race Trader",
		aiModel:               "deepseek",
		exchange:              "binance",
		exchangeID:            "ex-d03",
		config:                AutoTraderConfig{ID: "trader-d03", Name: "D03 Race Trader", StrategyConfig: &cfg},
		trader:                ex,
		store:                 st,
		initialBalance:        1000.0,
		startTime:             time.Now().UTC(),
		positionFirstSeenTime: make(map[string]int64),
		stopMonitorCh:         make(chan struct{}),
		peakPnLCache:          make(map[string]float64),
		lastClosedAt:          make(map[string]time.Time),
	}

	// 1. Verify non-destructive MarkFilled(id, 0, ...) preserves position_id already linked by syncLifecycles.
	seedIntent := &store.PositionLifecycle{
		TraderID:          at.id,
		ExchangeID:        at.exchangeID,
		ExchangeType:      at.exchange,
		Symbol:            "BTCUSDT",
		Side:              "LONG",
		PlannedEntryPrice: 100.0,
		PlannedQuantity:   1.0,
		Leverage:          5,
		StopLoss:          95.0,
	}
	if err := st.Lifecycle().CreateIntent(seedIntent); err != nil {
		t.Fatalf("CreateIntent: %v", err)
	}
	bookPos := &store.TraderPosition{
		TraderID:     at.id,
		ExchangeID:   at.exchangeID,
		ExchangeType: at.exchange,
		Symbol:       "BTCUSDT",
		Side:         "LONG",
		Quantity:     1.0,
		EntryPrice:   100.0,
		EntryOrderID: "ord-btc-1",
		EntryTime:    time.Now().UTC().UnixMilli(),
		Leverage:     5,
		Status:       "OPEN",
	}
	if err := st.Position().Create(bookPos); err != nil {
		t.Fatalf("create bookPos: %v", err)
	}
	at.syncLifecycles([]map[string]interface{}{
		{"symbol": "BTCUSDT", "side": "long", "entryPrice": 100.0, "markPrice": 100.0, "positionAmt": 1.0, "leverage": 5.0},
	})
	// Simulate finalizeP47OpenAfterFill arriving after OrderSync+syncLifecycles already linked bookPos.ID.
	if err := st.Lifecycle().MarkFilled(seedIntent.ID, 0, 100.0, 1.0, bookPos.EntryTime, "ord-btc-1"); err != nil {
		t.Fatalf("MarkFilled(0): %v", err)
	}
	linked, err := st.Lifecycle().GetByPositionID(bookPos.ID)
	if err != nil || linked == nil || linked.ID != seedIntent.ID || linked.PositionID != bookPos.ID {
		t.Fatalf("MarkFilled with positionID=0 clobbered linked position_id: got %+v (err=%v)", linked, err)
	}

	// 2. Hammer concurrent cycle, drawdown monitor, GetStatus, firstSeenMu, and atomic OrderStore inserts.
	var wg sync.WaitGroup
	const iterations = 25

	// Goroutine A: cycle loop opens/closes + callCount increments + cache invalidations.
	wg.Add(1)
	go func() {
		defer wg.Done()
		symbols := []string{"SOLUSDT", "ETHUSDT", "ADAUSDT"}
		for i := 0; i < iterations; i++ {
			at.callCount.Add(1)
			sym := symbols[i%len(symbols)]
			_ = at.executeDecisionWithRecord(&kernel.Decision{
				Symbol:          sym,
				Action:          "open_long",
				Leverage:        5,
				PositionSizeUSD: 100.0,
				StopLoss:        95.0,
				TakeProfit:      110.0,
			}, &store.DecisionAction{})
			_, _ = ex.GetBalance()
			_ = at.executeDecisionWithRecord(&kernel.Decision{
				Symbol: sym,
				Action: "close_long",
			}, &store.DecisionAction{})
		}
	}()

	// Goroutine B: 1-minute monitor loop (checkPositionDrawdown + deriveP47FillTimeMs + pruneFirstSeen).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			at.checkPositionDrawdown()
			_ = at.deriveP47FillTimeMs("SOLUSDT", "LONG", map[string]interface{}{}, nil)
			_ = at.getOrSetFirstSeenMs("ETHUSDT_long", time.Now().UTC().UnixMilli())
			_, _ = at.getFirstSeenMs("SOLUSDT_long")
			at.pruneFirstSeen(map[string]bool{"BTCUSDT_long": true, "SOLUSDT_long": i%2 == 0})
		}
	}()

	// Goroutine C: HTTP status polling reading callCount.Load() concurrently.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations*2; i++ {
			status := at.GetStatus()
			if cc, ok := status["call_count"].(int); !ok || cc < 0 {
				t.Errorf("unexpected call_count in GetStatus: %v", status["call_count"])
			}
		}
	}()

	// Goroutines D1 & D2: racing OrderSync writers inserting overlapping trades via CreateOrderIfAbsent / CreateFillIfAbsent.
	var createdOrders atomic.Int64
	var createdFills atomic.Int64
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				tid := fmt.Sprintf("race-trade-%d", i)
				nowMs := time.Now().UTC().UnixMilli()
				ord := &store.TraderOrder{
					TraderID:        at.id,
					ExchangeID:      at.exchangeID,
					ExchangeType:    at.exchange,
					ExchangeOrderID: tid,
					Symbol:          "SOLUSDT",
					Side:            "BUY",
					PositionSide:    "LONG",
					Type:            "MARKET",
					OrderAction:     "open_long",
					Quantity:        1.0,
					Price:           100.0,
					Status:          "FILLED",
					FilledQuantity:  1.0,
					AvgFillPrice:    100.0,
					FilledAt:        nowMs,
					CreatedAt:       nowMs,
					UpdatedAt:       nowMs,
				}
				ordCreated, oErr := st.Order().CreateOrderIfAbsent(ord)
				if oErr != nil {
					t.Errorf("CreateOrderIfAbsent(%s): %v", tid, oErr)
					continue
				}
				if ordCreated {
					createdOrders.Add(1)
				}
				if !ordCreated {
					continue
				}
				fill := &store.TraderFill{
					TraderID:        at.id,
					ExchangeID:      at.exchangeID,
					ExchangeType:    at.exchange,
					OrderID:         ord.ID,
					ExchangeOrderID: tid,
					ExchangeTradeID: tid,
					Symbol:          "SOLUSDT",
					Side:            "BUY",
					Price:           100.0,
					Quantity:        1.0,
					QuoteQuantity:   100.0,
					CreatedAt:       nowMs,
				}
				fillCreated, fErr := st.Order().CreateFillIfAbsent(fill)
				if fErr != nil {
					t.Errorf("CreateFillIfAbsent(%s): %v", tid, fErr)
					continue
				}
				if fillCreated {
					createdFills.Add(1)
				}
			}
		}()
	}

	wg.Wait()

	if got := createdOrders.Load(); got != iterations {
		t.Fatalf("CreateOrderIfAbsent created %d orders across 2 racing writers, want %d", got, iterations)
	}
	if got := createdFills.Load(); got != iterations {
		t.Fatalf("CreateFillIfAbsent created %d fills across 2 racing writers, want %d", got, iterations)
	}
	if ex.invalidateBalCount.Load() == 0 || ex.invalidatePosCount.Load() == 0 {
		t.Fatalf("expected both balance and position caches invalidated during order lifecycle (bal=%d pos=%d)",
			ex.invalidateBalCount.Load(), ex.invalidatePosCount.Load())
	}

	// 3. Cross-side protection across restart past lifecycleIntentTTL (20m > 15m):
	//    until reconcileP47RestingMakerIntents confirms/cancels the exchange order,
	//    syncLifecycles MUST NOT drop the resting maker intent.
	t.Run("persisted_resting_maker_intent_survives_past_intent_ttl_until_exchange_order_reconciled", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 6, 0, 0, 0, time.UTC)
		now := t0.Add(20 * time.Minute) // > 15m lifecycleIntentTTL AND > 10m maker timeout
		st2, err := store.New(filepath.Join(t.TempDir(), "resting_ttl.db"))
		if err != nil {
			t.Fatalf("store.New: %v", err)
		}
		defer st2.Close()

		makerCfg := store.GetDefaultStrategyConfig("en")
		makerCfg.CoinSource.P47H1Enabled = true
		makerCfg.RiskControl.P47ExitMode = true
		makerCfg.RiskControl.P47MakerEntry = true
		makerCfg.RiskControl.P47MakerTimeoutMinutes = 10
		makerCfg.RiskControl.MaxPositions = 3
		makerCfg.RiskControl.MinPositionSize = 12

		restingLC := &store.PositionLifecycle{
			TraderID:          "trader-p47",
			ExchangeID:        "ex-p47",
			ExchangeType:      "binance",
			Symbol:            "LINKUSDT",
			Side:              "SHORT",
			PlannedEntryPrice: 100.0,
			PlannedQuantity:   2.0,
			Leverage:          5,
			StopLoss:          105.0,
			ExitMode:          store.LifecycleExitModeP47,
			EntryOrderID:      "8888",
		}
		if err := st2.Lifecycle().CreateIntent(restingLC); err != nil {
			t.Fatalf("CreateIntent: %v", err)
		}
		_ = st2.GormDB().Model(&store.PositionLifecycle{}).Where("id = ?", restingLC.ID).Update("created_at", t0).Error

		ex2 := newThreadSafeD03Exchange()
		ex2.orderStatusMap["8888"] = map[string]interface{}{
			"orderId": "8888", "symbol": "LINKUSDT", "status": "NEW", "executedQty": 0.0, "avgPrice": 0.0,
		}
		// Simulate transient GetOrderStatus outage on initial boot: order "8888" is NOT yet cancelled!
		ex2.orderStatusErr = errors.New("temporary exchange timeout")

		at2 := &AutoTrader{
			id:                    "trader-p47",
			name:                  "P47 Test Trader",
			exchangeID:            "ex-p47",
			exchange:              "binance",
			config:                AutoTraderConfig{ID: "trader-p47", Name: "P47 Test Trader", StrategyConfig: &makerCfg},
			trader:                ex2,
			store:                 st2,
			strategyEngine:        kernel.NewStrategyEngine(&makerCfg),
			positionFirstSeenTime: make(map[string]int64),
			peakPnLCache:          make(map[string]float64),
			p47PollInterval:       2 * time.Minute,
			p47NowFunc:            func() time.Time { return now },
			p47SleepFunc: func(d time.Duration) bool {
				now = now.Add(d)
				return true
			},
		}
		at2.startLifecycleSync()

		// Even at age=20m (>15m TTL), opposing open_long MUST remain blocked because order 8888 is not yet reconciled!
		errBlocked := at2.executeDecisionWithRecord(&kernel.Decision{
			Symbol:           "LINKUSDT",
			Action:           "open_long",
			Leverage:         5,
			PositionSizeUSD:  150.0,
			StopLoss:         95.0,
			Confidence:       85,
			DecisionRefPrice: 100.0,
			DecisionStopDist: 5.0,
		}, &store.DecisionAction{})
		if errBlocked == nil || !strings.Contains(strings.ToLower(errBlocked.Error()), "short") {
			t.Fatalf("expected opposing open_long blocked while uncancelled resting SHORT intent awaits reconcile, got: %v", errBlocked)
		}

		// Exchange recovers -> reconcileP47RestingMakerIntents cancels order 8888 and marks intent failed -> LINKUSDT unblocked!
		ex2.mu.Lock()
		ex2.orderStatusErr = nil
		ex2.mu.Unlock()
		at2.reconcileP47RestingMakerIntents()
		if ex2.cancelCalls.Load() != 1 {
			t.Fatalf("expected 1 CancelOrder call on expired resting order 8888, got %d", ex2.cancelCalls.Load())
		}
		if pending := at2.pendingP47MakerIntentSide("LINKUSDT"); pending != "" {
			t.Fatalf("expected pending maker intent cleared after CancelOrder + reconcile, got %q", pending)
		}
	})
}
