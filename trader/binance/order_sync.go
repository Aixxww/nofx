package binance

import (
	"context"
	"fmt"
	"math"
	"nofx/logger"
	"nofx/market"
	"nofx/store"
	"nofx/trader/syncloop"
	"nofx/trader/types"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adshao/go-binance/v2/futures"
)

// syncState stores the last sync time (Unix ms) for incremental sync
var (
	binanceSyncState      = make(map[string]int64) // exchangeID -> lastSyncTimeMs (Unix ms)
	binanceSyncStateMutex sync.RWMutex

	binanceSyncMutexes   = make(map[string]*sync.Mutex)
	binanceSyncMutexesMu sync.Mutex
)

func getBinanceSyncMutex(exchangeID string) *sync.Mutex {
	binanceSyncMutexesMu.Lock()
	defer binanceSyncMutexesMu.Unlock()
	mu, ok := binanceSyncMutexes[exchangeID]
	if !ok {
		mu = &sync.Mutex{}
		binanceSyncMutexes[exchangeID] = mu
	}
	return mu
}

// SyncOrdersFromBinance syncs Binance Futures trade history to local database
// Uses COMMISSION detection + fromId for efficient incremental sync
// Also creates/updates position records to ensure orders/fills/positions data consistency
func (t *FuturesTrader) SyncOrdersFromBinance(traderID string, exchangeID string, exchangeType string, st *store.Store) error {
	if st == nil {
		return fmt.Errorf("store is nil")
	}

	syncMu := getBinanceSyncMutex(exchangeID)
	syncMu.Lock()
	defer syncMu.Unlock()

	orderStore := st.Order()

	// Get last sync time (Unix ms) - first try memory, then database, then default
	binanceSyncStateMutex.RLock()
	lastSyncTimeMs, exists := binanceSyncState[exchangeID]
	binanceSyncStateMutex.RUnlock()

	nowMs := time.Now().UTC().UnixMilli()
	if !exists {
		// Try to get last fill time from database (persist across restarts)
		lastFillTimeMs, err := orderStore.GetLastFillTimeByExchange(exchangeID)
		if err == nil && lastFillTimeMs > 0 {
			// If recovered time is in the future, it's clearly wrong - use default
			if lastFillTimeMs > nowMs {
				logger.Infof("⚠️ DB sync time %d is in the future (now: %d), using default",
					lastFillTimeMs, nowMs)
				lastSyncTimeMs = nowMs - 24*60*60*1000 // 24 hours ago
			} else {
				// Overlap by 60 seconds on restart recovery so sub-second or lagging
				// fills around shutdown are never skipped (idempotent via FromID and
				// CreateOrderIfAbsent / CreateFillIfAbsent).
				lastSyncTimeMs = max(int64(0), lastFillTimeMs-60_000)
				logger.Infof("📅 Recovered last sync time from DB: %s (UTC)",
					time.UnixMilli(lastSyncTimeMs).UTC().Format("2006-01-02 15:04:05"))
			}
		} else {
			// First sync: go back 24 hours
			lastSyncTimeMs = nowMs - 24*60*60*1000
			logger.Infof("📅 First sync, starting from 24 hours ago: %s (UTC)",
				time.UnixMilli(lastSyncTimeMs).UTC().Format("2006-01-02 15:04:05"))
		}
	}

	logger.Infof("🔄 Syncing Binance trades from: %s (UTC) [ms: %d, now: %d]",
		time.UnixMilli(lastSyncTimeMs).UTC().Format("2006-01-02 15:04:05"), lastSyncTimeMs, nowMs)

	// P2-T3 (MF-37): after the trade pass (so positions closed in this
	// pass are already stamped with their exit time), ingest settled
	// FUNDING_FEE income and attribute it to the positions open at each
	// settlement. Skipped when any symbol's trade query failed, so a
	// position whose opening fill has not landed yet is never starved of
	// its funding by the (exchange_id, tran_id) dedup.
	fundingSyncOK := true
	defer func() {
		if fundingSyncOK {
			t.syncFundingFees(traderID, exchangeID, st, lastSyncTimeMs)
		}
	}()

	// Step 1: Get max trade IDs from local DB for incremental sync
	maxTradeIDs, err := orderStore.GetMaxTradeIDsByExchange(exchangeID)
	if err != nil {
		logger.Infof("  ⚠️ Failed to get max trade IDs: %v, will use time-based query", err)
		maxTradeIDs = make(map[string]int64)
	}

	// Step 2: Detect symbols to sync using multiple methods
	// COMMISSION detection may miss trades (VIP users, BNB discount, 0-fee trades)
	symbolMap := make(map[string]bool)
	lastSyncTime := time.UnixMilli(lastSyncTimeMs) // Convert to time.Time for API calls

	// Method 1: COMMISSION income detection
	commissionSymbols, err := t.GetCommissionSymbols(lastSyncTime)
	if err != nil {
		logger.Infof("  ⚠️ Failed to get commission symbols: %v", err)
	} else {
		logger.Infof("  📋 COMMISSION symbols found: %d - %v", len(commissionSymbols), commissionSymbols)
		for _, s := range commissionSymbols {
			symbolMap[s] = true
		}
	}

	// Method 2: Always include active positions (catches trades that COMMISSION missed)
	positionSymbols := t.getPositionSymbols()
	logger.Infof("  📋 Position symbols found: %d - %v", len(positionSymbols), positionSymbols)
	for _, s := range positionSymbols {
		symbolMap[s] = true
	}

	// Method 3: Include symbols from recent fills in DB (in case some were partially synced)
	recentSymbols, _ := orderStore.GetRecentFillSymbolsByExchange(exchangeID, lastSyncTimeMs)
	logger.Infof("  📋 Recent fill symbols found: %d - %v", len(recentSymbols), recentSymbols)
	for _, s := range recentSymbols {
		symbolMap[s] = true
	}

	// Method 4: ALWAYS query REALIZED_PNL income to find symbols with closed trades
	// This catches trades that COMMISSION missed (VIP users, BNB fee discount)
	// IMPORTANT: Must run always, not just when symbolMap is empty,
	// because a position might be fully closed (no active position) but have PnL
	pnlSymbols, err := t.GetPnLSymbols(lastSyncTime)
	if err != nil {
		logger.Infof("  ⚠️ Failed to get PnL symbols: %v", err)
	} else {
		logger.Infof("  📋 REALIZED_PNL symbols found: %d - %v", len(pnlSymbols), pnlSymbols)
		for _, s := range pnlSymbols {
			symbolMap[s] = true
		}
	}

	// Method 5: Always include symbols with OPEN rows in local DB (trader_positions)
	// so every DB-OPEN symbol is queried incrementally via FromID(lastID+1) even when
	// /fapi/v1/income lags or the position is already flat on Binance.
	openDBPositions, openDBErr := st.Position().GetOpenPositionsByExchange(exchangeID)
	if openDBErr != nil {
		logger.Infof("  ⚠️ Failed to get DB open positions: %v", openDBErr)
	} else if len(openDBPositions) > 0 {
		var dbOpenSymbols []string
		for _, p := range openDBPositions {
			if p != nil && p.Symbol != "" {
				sym := market.Normalize(p.Symbol)
				if sym != "" {
					symbolMap[sym] = true
					dbOpenSymbols = append(dbOpenSymbols, sym)
				}
			}
		}
		logger.Infof("  📋 DB OPEN position symbols found: %d - %v", len(dbOpenSymbols), dbOpenSymbols)
	}

	var changedSymbols []string
	for s := range symbolMap {
		changedSymbols = append(changedSymbols, s)
	}
	sort.Strings(changedSymbols)

	if len(changedSymbols) == 0 {
		logger.Infof("📭 No symbols with new trades to sync")
		// DON'T update lastSyncTime to current time here!
		// Keep using the last actual trade time from DB to avoid creating gaps
		// The lastSyncTimeMs from DB already has +1000ms buffer added
		return nil
	}

	logger.Infof("📊 Found %d symbols with new trades: %v", len(changedSymbols), changedSymbols)

	// Step 3: Query trades for changed symbols using fromId (incremental) or time-based (new symbols)
	var allTrades []types.TradeRecord
	var failedSymbols []string
	apiCalls := 0
	for _, symbol := range changedSymbols {
		var trades []types.TradeRecord
		var queryErr error

		if lastID, ok := maxTradeIDs[symbol]; ok && lastID > 0 {
			// Incremental sync: query from last known trade ID
			trades, queryErr = t.GetTradesForSymbolFromID(symbol, lastID+1, 500)
		} else {
			// New symbol or first sync: query by time
			trades, queryErr = t.GetTradesForSymbol(symbol, lastSyncTime, 500)
		}
		apiCalls++

		if queryErr != nil {
			logger.Infof("  ⚠️ Failed to get trades for %s: %v", symbol, queryErr)
			failedSymbols = append(failedSymbols, symbol)
			continue
		}
		allTrades = append(allTrades, trades...)
	}

	logger.Infof("📥 Received %d trades from Binance (%d API calls)", len(allTrades), apiCalls)
	if len(failedSymbols) > 0 {
		fundingSyncOK = false
	}

	if len(allTrades) == 0 {
		// No trades returned, but symbols were detected - might be false positive from
		// COMMISSION/PnL detection, OR a stale zombie OPEN row with no new userTrades.
		// Don't update lastSyncTime, keep using DB value.
		if len(failedSymbols) > 0 {
			logger.Infof("  ⚠️ %d symbols failed: %v", len(failedSymbols), failedSymbols)
		} else if len(openDBPositions) > 0 {
			if err := t.reconcilePositions(exchangeID, st.Position()); err != nil {
				logger.Infof("⚠️ Binance position reconcile skipped: %v", err)
			}
		}
		return nil
	}

	// Sort trades by time ASC (oldest first) for proper position building
	sort.Slice(allTrades, func(i, j int) bool {
		return allTrades[i].Time.UnixMilli() < allTrades[j].Time.UnixMilli()
	})

	// Process trades one by one
	positionStore := st.Position()
	posBuilder := store.NewPositionBuilder(positionStore)
	// P2-T3 (MF-28): live leverage fallback for opens that are not
	// registered system orders (manual/adopted positions).
	posBuilder.SetLiveLeverageResolver(t.liveSymbolLeverage)
	syncedCount := 0

	skippedCount := 0
	for _, trade := range allTrades {
		// Check if trade already exists
		existing, err := orderStore.GetOrderByExchangeID(exchangeID, trade.TradeID)
		if err == nil && existing != nil {
			skippedCount++
			continue // Trade already exists, skip
		}

		// Normalize symbol
		symbol := market.Normalize(trade.Symbol)

		// Determine order action based on side and position side
		orderAction := t.determineOrderAction(trade.Side, trade.PositionSide, trade.RealizedPnL)

		// Determine position side for position builder
		positionSide := trade.PositionSide
		if positionSide == "" || positionSide == "BOTH" {
			// Infer from order action
			if strings.Contains(orderAction, "long") {
				positionSide = "LONG"
			} else {
				positionSide = "SHORT"
			}
		}

		// Normalize side
		side := strings.ToUpper(trade.Side)

		// Create order record - use Unix milliseconds UTC
		tradeTimeMs := trade.Time.UTC().UnixMilli()
		orderRecord := &store.TraderOrder{
			TraderID:        traderID,
			ExchangeID:      exchangeID,
			ExchangeType:    exchangeType,
			ExchangeOrderID: trade.TradeID,
			Symbol:          symbol,
			Side:            side,
			PositionSide:    positionSide,
			Type:            "MARKET",
			OrderAction:     orderAction,
			Quantity:        trade.Quantity,
			Price:           trade.Price,
			Status:          "FILLED",
			FilledQuantity:  trade.Quantity,
			AvgFillPrice:    trade.Price,
			Commission:      trade.Fee,
			FilledAt:        tradeTimeMs,
			CreatedAt:       tradeTimeMs,
			UpdatedAt:       tradeTimeMs,
		}

		// Atomically insert order record; skip fill + position update on conflict.
		created, err := orderStore.CreateOrderIfAbsent(orderRecord)
		if err != nil {
			logger.Infof("  ⚠️ Failed to sync trade %s: %v", trade.TradeID, err)
			continue
		}
		if !created {
			skippedCount++
			continue
		}

		// Create fill record - use Unix milliseconds UTC
		fillRecord := &store.TraderFill{
			TraderID:        traderID,
			ExchangeID:      exchangeID,
			ExchangeType:    exchangeType,
			OrderID:         orderRecord.ID,
			ExchangeOrderID: trade.TradeID,
			ExchangeTradeID: trade.TradeID,
			Symbol:          symbol,
			Side:            side,
			Price:           trade.Price,
			Quantity:        trade.Quantity,
			QuoteQuantity:   trade.Price * trade.Quantity,
			Commission:      trade.Fee,
			CommissionAsset: "USDT",
			RealizedPnL:     trade.RealizedPnL,
			IsMaker:         false,
			CreatedAt:       tradeTimeMs,
		}

		fillCreated, err := orderStore.CreateFillIfAbsent(fillRecord)
		if err != nil {
			logger.Infof("  ⚠️ Failed to sync fill for trade %s: %v", trade.TradeID, err)
			continue
		}
		if !fillCreated {
			skippedCount++
			continue
		}

		// Create/update position record using PositionBuilder. Pass the
		// exchange ORDER id (P42.3): the builder matches it against
		// trader_orders to tell system-placed positions from manual
		// ones; the trade id cannot do that.
		positionOrderID := trade.OrderID
		if positionOrderID == "" {
			positionOrderID = trade.TradeID
		}
		if err := posBuilder.ProcessTrade(
			traderID, exchangeID, exchangeType,
			symbol, positionSide, orderAction,
			trade.Quantity, trade.Price, trade.Fee, trade.RealizedPnL,
			tradeTimeMs, positionOrderID,
		); err != nil {
			logger.Infof("  ⚠️ Failed to sync position for trade %s: %v", trade.TradeID, err)
		} else {
			logger.Infof("  📍 Position updated for trade: %s (action: %s, qty: %.6f)", trade.TradeID, orderAction, trade.Quantity)
		}

		syncedCount++
		logger.Infof("  ✅ Synced trade: %s %s %s qty=%.6f price=%.6f pnl=%.2f fee=%.6f action=%s time=%s(UTC)",
			trade.TradeID, symbol, side, trade.Quantity, trade.Price, trade.RealizedPnL, trade.Fee, orderAction,
			trade.Time.UTC().Format("01-02 15:04:05"))
	}

	// Update lastSyncTime to the LATEST trade time (not current time!)
	// This ensures next sync starts from where we left off, not from "now"
	// allTrades is already sorted by time ASC, so last element is the latest
	if len(allTrades) > 0 && len(failedSymbols) == 0 {
		latestTradeTimeMs := allTrades[len(allTrades)-1].Time.UTC().UnixMilli()
		binanceSyncStateMutex.Lock()
		binanceSyncState[exchangeID] = latestTradeTimeMs
		binanceSyncStateMutex.Unlock()
		logger.Infof("📅 Updated lastSyncTime to latest trade: %s (UTC)",
			time.UnixMilli(latestTradeTimeMs).UTC().Format("2006-01-02 15:04:05"))
	} else if len(failedSymbols) > 0 {
		logger.Infof("  ⚠️ %d symbols failed, not updating lastSyncTime to retry next time: %v", len(failedSymbols), failedSymbols)
	}

	logger.Infof("✅ Binance order sync completed: %d new trades synced, %d skipped (already exist)", syncedCount, skippedCount)

	if len(failedSymbols) == 0 {
		if err := t.reconcilePositions(exchangeID, positionStore); err != nil {
			logger.Infof("⚠️ Binance position reconcile skipped: %v", err)
		}
	}
	return nil
}

// reconcilePositions fetches fresh live positions from Binance, builds the
// LivePositionKey(symbol, side) -> abs(positionAmt) map, and reconciles any
// stale local OPEN rows on exchangeID.
func (t *FuturesTrader) reconcilePositions(exchangeID string, positionStore *store.PositionStore) error {
	if positionStore == nil || exchangeID == "" {
		return nil
	}
	openRows, err := positionStore.GetOpenPositionsByExchange(exchangeID)
	if err != nil {
		return fmt.Errorf("failed to list open positions: %w", err)
	}
	if len(openRows) == 0 {
		return nil
	}

	t.InvalidatePositionCache()
	livePositions, err := t.GetPositions()
	if err != nil {
		return fmt.Errorf("failed to get live positions: %w", err)
	}

	liveQty := make(map[string]float64, len(livePositions))
	for _, pos := range livePositions {
		symbol, _ := pos["symbol"].(string)
		side, _ := pos["side"].(string)
		rawAmt, _ := pos["positionAmt"].(float64)
		qty := rawAmt
		if qty < 0 {
			qty = -qty
		}
		if symbol == "" || qty <= 0 {
			continue
		}
		if side == "" {
			if rawAmt < 0 {
				side = "SHORT"
			} else {
				side = "LONG"
			}
		}
		liveQty[store.LivePositionKey(market.Normalize(symbol), side)] += qty
	}

	_, err = positionStore.ReconcileOpenPositionsWithLive(exchangeID, liveQty)
	return err
}

// getPositionSymbols returns list of symbols that have active positions
// Used as fallback when COMMISSION detection fails
func (t *FuturesTrader) getPositionSymbols() []string {
	positions, err := t.GetPositions()
	if err != nil {
		return nil
	}

	var symbols []string
	for _, pos := range positions {
		if symbol, ok := pos["symbol"].(string); ok && symbol != "" {
			symbols = append(symbols, symbol)
		}
	}
	return symbols
}

// determineOrderAction determines the order action based on trade data
func (t *FuturesTrader) determineOrderAction(side, positionSide string, realizedPnL float64) string {
	side = strings.ToUpper(side)
	positionSide = strings.ToUpper(positionSide)

	// If there's realized PnL, it's likely a close trade
	isClose := realizedPnL != 0

	if positionSide == "LONG" || positionSide == "" {
		if side == "BUY" {
			if isClose {
				return "close_short" // Buying to close short
			}
			return "open_long"
		} else {
			if isClose {
				return "close_long" // Selling to close long
			}
			return "open_short"
		}
	} else if positionSide == "SHORT" {
		if side == "SELL" {
			if isClose {
				return "close_long"
			}
			return "open_short"
		} else {
			if isClose {
				return "close_short"
			}
			return "open_long"
		}
	}

	// Default fallback
	if side == "BUY" {
		return "open_long"
	}
	return "open_short"
}

// StartOrderSync starts background order sync task for Binance and returns a
// channel that closes once both the initial sync and periodic sync loop exit.
func (t *FuturesTrader) StartOrderSync(traderID string, exchangeID string, exchangeType string, st *store.Store, interval time.Duration, stop <-chan struct{}) <-chan struct{} {
	var wg sync.WaitGroup
	// Run first sync immediately unless already stopped.
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-stop:
			return
		default:
		}
		logger.Infof("🔄 Running initial Binance order sync...")
		if err := t.SyncOrdersFromBinance(traderID, exchangeID, exchangeType, st); err != nil {
			logger.Infof("⚠️  Initial Binance order sync failed: %v", err)
		}
	}()

	// Then run periodically
	loopDone := syncloop.Run(stop, interval, "Binance", func() error {
		return t.SyncOrdersFromBinance(traderID, exchangeID, exchangeType, st)
	})

	done := make(chan struct{})
	go func() {
		wg.Wait()
		<-loopDone
		close(done)
	}()
	return done
}

// fundingLookbackMaxMs bounds the FUNDING_FEE income window (Binance
// returns the most recent 7 days when no startTime is sent).
const fundingLookbackMaxMs = int64(7 * 24 * 60 * 60 * 1000)

// fundingIncomePageLimit is the /fapi/v1/income page size; at most
// fundingIncomeMaxPages pages are read per sync pass.
const (
	fundingIncomePageLimit = 1000
	fundingIncomeMaxPages  = 5
)

// liveSymbolLeverage resolves the account's current leverage for symbol
// (P2-T3 / MF-28): the SetLeverage/account-seeded leverage cache first,
// then the (cached) positionRisk snapshot. 0 when unknown.
func (t *FuturesTrader) liveSymbolLeverage(symbol string) int {
	norm := market.Normalize(symbol)
	if lev := t.leverageCacheGet(symbol); lev > 0 {
		return lev
	}
	if norm != symbol {
		if lev := t.leverageCacheGet(norm); lev > 0 {
			return lev
		}
	}
	if t.client == nil {
		return 0
	}
	positions, err := t.GetPositions()
	if err != nil {
		return 0
	}
	for _, pos := range positions {
		sym, _ := pos["symbol"].(string)
		if sym == "" || market.Normalize(sym) != norm {
			continue
		}
		if lev, ok := pos["leverage"].(float64); ok && lev >= 1 {
			return int(lev)
		}
	}
	return 0
}

// syncFundingFees ingests settled FUNDING_FEE income since the last
// recorded event (P2-T3 / MF-37) and attributes each new event, exactly
// once per (exchange_id, tran_id), to the position(s) open on
// (trader_id, symbol) at settlement time. Best-effort: failures are
// logged and retried on the next pass.
func (t *FuturesTrader) syncFundingFees(traderID, exchangeID string, st *store.Store, fallbackStartMs int64) {
	if st == nil || t.client == nil {
		return
	}
	positionStore := st.Position()
	nowMs := time.Now().UTC().UnixMilli()

	startMs := fallbackStartMs
	if last, err := positionStore.GetLastFundingEventTime(exchangeID); err != nil {
		logger.Infof("  ⚠️ Failed to read last funding event time: %v", err)
	} else if last > 0 {
		startMs = last - 60_000 // overlap; replay is deduplicated on tran_id
	} else if openRows, err := positionStore.GetOpenPositionsByExchange(exchangeID); err == nil {
		// First funding pass: cover the whole life of currently open rows.
		for _, p := range openRows {
			if p != nil && p.EntryTime > 0 && p.EntryTime < startMs {
				startMs = p.EntryTime
			}
		}
	}
	if floor := nowMs - fundingLookbackMaxMs; startMs < floor {
		startMs = floor
	}
	if startMs < 0 {
		startMs = 0
	}

	var incomes []*futures.IncomeHistory
	cursor := startMs
	for page := 0; page < fundingIncomeMaxPages; page++ {
		batch, err := t.client.NewGetIncomeHistoryService().
			IncomeType("FUNDING_FEE").
			StartTime(cursor).
			Limit(fundingIncomePageLimit).
			Do(context.Background())
		if err != nil {
			logger.Infof("  ⚠️ Failed to get FUNDING_FEE income: %v", err)
			break
		}
		incomes = append(incomes, batch...)
		if len(batch) < fundingIncomePageLimit {
			break
		}
		next := cursor
		for _, inc := range batch {
			if inc != nil && inc.Time > next {
				next = inc.Time
			}
		}
		if next <= cursor {
			break
		}
		cursor = next
	}
	if len(incomes) == 0 {
		return
	}
	sort.SliceStable(incomes, func(i, j int) bool { return incomes[i].Time < incomes[j].Time })

	applied, attributed := 0, 0
	for _, inc := range incomes {
		if inc == nil || inc.TranID == 0 || !strings.EqualFold(inc.IncomeType, "FUNDING_FEE") && inc.IncomeType != "" {
			continue
		}
		amount, err := strconv.ParseFloat(strings.TrimSpace(inc.Income), 64)
		if err != nil || math.IsNaN(amount) || math.IsInf(amount, 0) {
			continue
		}
		ev := &store.TraderFundingEvent{
			TraderID:   traderID,
			ExchangeID: exchangeID,
			TranID:     inc.TranID,
			Symbol:     market.Normalize(inc.Symbol),
			Asset:      inc.Asset,
			Income:     amount,
			FundingFee: -amount, // signed cost: + paid, - rebate received
			EventTime:  inc.Time,
		}
		inserted, err := positionStore.ApplyFundingEvent(ev)
		if err != nil {
			logger.Infof("  ⚠️ Failed to apply funding event %d (%s): %v", inc.TranID, ev.Symbol, err)
			continue
		}
		if inserted {
			applied++
			if ev.AttributedPositions > 0 {
				attributed++
			}
		}
	}
	if applied > 0 {
		logger.Infof("💸 Binance FUNDING_FEE sync: %d new settlement(s), %d attributed to positions", applied, attributed)
	}
}
