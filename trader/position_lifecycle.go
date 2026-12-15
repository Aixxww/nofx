package trader

import (
	"fmt"
	"strings"
	"time"

	"nofx/logger"
	"nofx/market"
	"nofx/notify"
	"nofx/store"
)

// Position lifecycle wiring (P9a). Intent rows are written by the open
// paths BEFORE the order goes out; everything after that — fills, closes,
// peaks — is reconciled from the position book (trader_positions, kept
// current by OrderSync) and the live exchange book, so every close path
// (LLM close, drawdown emergency close, exchange-side SL/TP, manual close)
// lands on the same lifecycle row without each call site having to know.
//
// The reconciler runs once at trader start and then on the drawdown
// monitor's 1-minute tick.

const (
	// lifecycleIntentFillGrace is how long an intent may wait for the
	// position book to catch up before the reconciler fills it from the
	// live book instead (OrderSync normally lands within ~30s).
	lifecycleIntentFillGrace = 2 * time.Minute
	// lifecycleIntentTTL bounds an intent that never produced a position.
	lifecycleIntentTTL = 15 * time.Minute
	// lifecycleMissingGrace is how long a linked lifecycle's live
	// position must stay missing before the lifecycle is reconciled
	// as externally closed (P42.3).
	lifecycleMissingGrace = 10 * time.Minute
)

// lifecycleKey identifies one position slot: normalized symbol + side.
func lifecycleKey(symbol, side string) string {
	return market.Normalize(symbol) + "|" + strings.ToUpper(strings.TrimSpace(side))
}

// isPersistedRestingMakerIntent reports whether lc is an active P47 Post-Only
// maker intent that has already been submitted to the exchange (EntryOrderID != "")
// and must remain owned by reconcileP47RestingMakerIntents across restarts
// until confirmed filled or cancelled on the exchange.
func isPersistedRestingMakerIntent(lc *store.PositionLifecycle) bool {
	return lc != nil && lc.State == store.LifecycleStateIntent && strings.TrimSpace(lc.EntryOrderID) != ""
}

// recordLifecycleIntent persists the plan for an open that is about to be
// placed. Returns the row id (0 when lifecycles are unavailable — recording
// must never block or fail an order).
func (at *AutoTrader) recordLifecycleIntent(action string, decisionSymbol string, stopLoss, takeProfit, refPrice, quantity float64, leverage int) int64 {
	if at.store == nil {
		return 0
	}
	side := "LONG"
	if action == "open_short" {
		side = "SHORT"
	}
	lc := &store.PositionLifecycle{
		TraderID:          at.id,
		ExchangeID:        at.exchangeID,
		ExchangeType:      at.exchange,
		Symbol:            market.Normalize(decisionSymbol),
		Side:              side,
		PlannedEntryPrice: refPrice,
		PlannedQuantity:   quantity,
		Leverage:          leverage,
		StopLoss:          stopLoss,
		TakeProfit:        takeProfit,
	}
	if err := at.store.Lifecycle().CreateIntent(lc); err != nil {
		at.logWarnf("⚠ Failed to record lifecycle intent for %s %s: %v", decisionSymbol, action, err)
		return 0
	}
	return lc.ID
}

// failLifecycleIntent marks an intent failed when order placement itself
// returned an error (no position can ever appear for it).
func (at *AutoTrader) failLifecycleIntent(id int64, reason string) {
	if at.store == nil || id <= 0 {
		return
	}
	if err := at.store.Lifecycle().MarkFailed(id, reason); err != nil {
		at.logWarnf("⚠ Failed to mark lifecycle intent %d failed: %v", id, err)
	}
}

// hydratePeakCacheFromLifecycles restores the drawdown monitor's in-memory
// peak cache from persisted lifecycle rows at trader start, so a restart
// does not reset peaks (and with them the giveback arithmetic) to the
// current tick's PnL.
func (at *AutoTrader) hydratePeakCacheFromLifecycles() {
	if at.store == nil {
		return
	}
	rows, err := at.store.Lifecycle().ListActiveByTrader(at.id)
	if err != nil {
		at.logWarnf("⚠ Failed to load lifecycles for peak hydration: %v", err)
		return
	}
	at.peakPnLCacheMutex.Lock()
	defer at.peakPnLCacheMutex.Unlock()
	for _, lc := range rows {
		if lc.State != store.LifecycleStateOpen || lc.PeakPnLPct <= 0 {
			continue
		}
		// Cache keys use the live-book symbol + lowercase side; lifecycle
		// symbols are normalized, which matches the live form for the
		// USDT-perp universe the monitor trades.
		key := lc.Symbol + "_" + strings.ToLower(lc.Side)
		if cur, ok := at.peakPnLCache[key]; !ok || lc.PeakPnLPct > cur {
			at.peakPnLCache[key] = lc.PeakPnLPct
		}
	}
}

// persistLifecyclePeak writes the monitor's peak tracking for one live
// position into its lifecycle row — only when the peak actually moved.
func (at *AutoTrader) persistLifecyclePeak(symbol, side string, peakPnLPct, pricePnLPct, markPrice float64) {
	if at.store == nil {
		return
	}
	lc, err := at.store.Lifecycle().OpenBySymbolSide(at.id, market.Normalize(symbol), strings.ToUpper(side))
	if err != nil || lc == nil {
		return
	}
	if peakPnLPct <= lc.PeakPnLPct {
		return // no new peak — nothing to persist
	}
	if err := at.store.Lifecycle().UpdatePeak(lc.ID, peakPnLPct, pricePnLPct, markPrice); err != nil {
		at.logWarnf("⚠ Failed to persist lifecycle peak for %s %s: %v", symbol, side, err)
	}
}

// syncLifecycles reconciles this trader's lifecycle rows against the
// position book and the live exchange book. live is the raw exchange
// position list (may be nil when the caller could not fetch it — book-only
// reconciliation still runs, live-dependent steps are skipped).
// lifecycleMissingLongEnough records (first call) or evaluates the
// first-miss time of a linked lifecycle whose live position has
// vanished, reporting whether the miss has lasted past the grace
// period (lifecycleMissingGrace).
func (at *AutoTrader) lifecycleMissingLongEnough(id int64) bool {
	now := at.p47Now()
	at.lifecycleMissingMutex.Lock()
	defer at.lifecycleMissingMutex.Unlock()
	if at.lifecycleMissingSince == nil {
		at.lifecycleMissingSince = make(map[int64]time.Time)
	}
	since, ok := at.lifecycleMissingSince[id]
	if !ok {
		at.lifecycleMissingSince[id] = now
		return false
	}
	return now.Sub(since) >= lifecycleMissingGrace
}

// clearLifecycleMissing drops a lifecycle's first-miss marker (the
// position was seen live again, or the lifecycle was closed through
// the book row).
func (at *AutoTrader) clearLifecycleMissing(id int64) {
	at.lifecycleMissingMutex.Lock()
	defer at.lifecycleMissingMutex.Unlock()
	delete(at.lifecycleMissingSince, id)
}

// resetLifecycleMissing drops every first-miss marker (the live set
// was unavailable this tick, voiding all absence evidence).
func (at *AutoTrader) resetLifecycleMissing() {
	at.lifecycleMissingMutex.Lock()
	defer at.lifecycleMissingMutex.Unlock()
	at.lifecycleMissingSince = nil
}

func (at *AutoTrader) syncLifecycles(live []map[string]interface{}) {
	if at.store == nil {
		return
	}
	// P42.4: a nil live set means the positions fetch failed — the
	// absence evidence for the missing-grace is void, so reset all
	// first-miss markers. The grace must measure ~10 minutes of
	// OBSERVED absence; two glitches separated by an outage must not
	// add up to a fake close.
	if live == nil {
		at.resetLifecycleMissing()
	}
	ls := at.store.Lifecycle()
	ps := at.store.Position()

	liveByKey := make(map[string]map[string]interface{}, len(live))
	for _, pos := range live {
		sym, _ := pos["symbol"].(string)
		side, _ := pos["side"].(string)
		if sym == "" || side == "" {
			continue
		}
		liveByKey[lifecycleKey(sym, side)] = pos
	}

	// ── 1. Fills: match open book rows to intents / unlinked rows ──────
	bookOpen, err := ps.GetOpenPositions(at.id)
	if err != nil {
		at.logWarnf("⚠ Lifecycle sync: failed to list open book positions: %v", err)
		bookOpen = nil
	}
	for _, bp := range bookOpen {
		if lc, err := ls.GetByPositionID(bp.ID); err == nil && lc != nil {
			continue // already linked
		}
		key := lifecycleKey(bp.Symbol, bp.Side)
		if intent, err := ls.OldestOpenIntent(at.id, market.Normalize(bp.Symbol), strings.ToUpper(bp.Side)); err == nil && intent != nil {
			if at.isInFlightP47MakerIntent(intent.ID) || isPersistedRestingMakerIntent(intent) {
				continue
			}
			// The book row must not predate the intent by more than a
			// small clock/sync slack — otherwise it belongs to an older
			// position in the same slot.
			if bp.EntryTime >= intent.CreatedAt.Add(-10*time.Minute).UnixMilli() {
				if err := ls.MarkFilled(intent.ID, bp.ID, bp.EntryPrice, bp.Quantity, bp.EntryTime, bp.EntryOrderID); err != nil {
					at.logWarnf("⚠ Lifecycle sync: failed to fill intent %d: %v", intent.ID, err)
				}
				continue
			}
		}
		if open, err := ls.OpenBySymbolSide(at.id, market.Normalize(bp.Symbol), strings.ToUpper(bp.Side)); err == nil && open != nil && open.PositionID == 0 {
			if err := ls.LinkPosition(open.ID, bp.ID, bp.EntryPrice, bp.Quantity, bp.EntryTime, bp.EntryOrderID); err != nil {
				at.logWarnf("⚠ Lifecycle sync: failed to link position %d: %v", bp.ID, err)
			}
			continue
		}
		_ = key
		// No intent, no unlinked row: the book position appeared without
		// the trader's open path (grid, manual, pre-lifecycle history).
		adopted := &store.PositionLifecycle{
			TraderID:     at.id,
			ExchangeID:   at.exchangeID,
			ExchangeType: at.exchange,
			Symbol:       market.Normalize(bp.Symbol),
			Side:         strings.ToUpper(bp.Side),
			PositionID:   bp.ID,
			EntryPrice:   bp.EntryPrice,
			Quantity:     bp.Quantity,
			EntryTime:    bp.EntryTime,
			EntryOrderID: bp.EntryOrderID,
			Leverage:     bp.Leverage,
		}
		if err := ls.CreateAdopted(adopted); err != nil {
			at.logWarnf("⚠ Lifecycle sync: failed to adopt book position %d: %v", bp.ID, err)
		}
	}

	// ── 2. Live orphans: adopt positions the book has not caught up with,
	//       and fill aged intents straight from the live book ───────────
	active, err := ls.ListActiveByTrader(at.id)
	if err != nil {
		at.logWarnf("⚠ Lifecycle sync: failed to list active lifecycles: %v", err)
		return
	}
	openKeys := make(map[string]bool)
	intentByKey := make(map[string]*store.PositionLifecycle)
	for _, lc := range active {
		k := lifecycleKey(lc.Symbol, lc.Side)
		if lc.State == store.LifecycleStateOpen {
			openKeys[k] = true
		} else if lc.State == store.LifecycleStateIntent {
			if _, ok := intentByKey[k]; !ok {
				intentByKey[k] = lc
			}
		}
	}
	now := at.p47Now()
	for key, pos := range liveByKey {
		if openKeys[key] {
			continue
		}
		entryPrice, _ := pos["entryPrice"].(float64)
		qty, _ := pos["positionAmt"].(float64)
		if qty < 0 {
			qty = -qty
		}
		leverage := 0
		if lev, ok := pos["leverage"].(float64); ok {
			leverage = int(lev)
		}
		side := strings.ToUpper(pos["side"].(string))
		if intent := intentByKey[key]; intent != nil {
			if at.isInFlightP47MakerIntent(intent.ID) || isPersistedRestingMakerIntent(intent) {
				continue // active P47 post-only polling or restart resting-maker reconciler owns this intent until fill or timeout
			}
			if now.Sub(intent.CreatedAt) < lifecycleIntentFillGrace {
				continue // give OrderSync a chance to land the book row first
			}
			if err := ls.MarkFilled(intent.ID, 0, entryPrice, qty, now.UnixMilli(), ""); err != nil {
				at.logWarnf("⚠ Lifecycle sync: failed to fill intent %d from live book: %v", intent.ID, err)
			} else {
				openKeys[key] = true
			}
			continue
		}
		adopted := &store.PositionLifecycle{
			TraderID:     at.id,
			ExchangeID:   at.exchangeID,
			ExchangeType: at.exchange,
			Symbol:       market.Normalize(pos["symbol"].(string)),
			Side:         side,
			EntryPrice:   entryPrice,
			Quantity:     qty,
			EntryTime:    now.UnixMilli(),
			Leverage:     leverage,
		}
		if err := ls.CreateAdopted(adopted); err != nil {
			at.logWarnf("⚠ Lifecycle sync: failed to adopt live position %s: %v", key, err)
		} else {
			openKeys[key] = true
		}
	}

	// ── 3. Closes ────────────────────────────────────────────────────────
	active, err = ls.ListActiveByTrader(at.id)
	if err != nil {
		at.logWarnf("⚠ Lifecycle sync: failed to re-list active lifecycles for close reconciliation: %v", err)
		return
	}
	now = at.p47Now()
	for _, lc := range active {
		switch lc.State {
		case store.LifecycleStateIntent:
			if at.isInFlightP47MakerIntent(lc.ID) || isPersistedRestingMakerIntent(lc) {
				continue
			}
			if now.Sub(lc.CreatedAt) > lifecycleIntentTTL {
				if _, isLive := liveByKey[lifecycleKey(lc.Symbol, lc.Side)]; !isLive {
					if err := ls.MarkFailed(lc.ID, fmt.Sprintf("no fill reconciled within %s", lifecycleIntentTTL)); err != nil {
						at.logWarnf("⚠ Lifecycle sync: failed to expire intent %d: %v", lc.ID, err)
					}
				}
			}
		case store.LifecycleStateOpen:
			if lc.PositionID > 0 {
				row, err := ps.GetPositionByID(lc.PositionID)
				if err == nil && row != nil && row.Status == "CLOSED" {
					reason := at.classifyLifecycleCloseReason(lc, row.CloseReason, row.ExitPrice, row.ExitTime, row.ExitOrderID, row.RealizedPnL)
					if err := ls.MarkClosed(lc.ID, row.ExitPrice, row.ExitTime, row.ExitOrderID, reason, row.RealizedPnL, row.Fee); err != nil {
						at.logWarnf("⚠ Lifecycle sync: failed to close lifecycle %d: %v", lc.ID, err)
					} else {
						at.clearLifecycleMissing(lc.ID)
						at.ClearPeakPnLCache(lc.Symbol, strings.ToLower(lc.Side))
						at.orderMu.Lock()
						delete(at.protectorPartialDone, lc.ID)
						at.orderMu.Unlock()
						// Trade-close notification (P24b): row.RealizedPnL is
						// the authoritative settled P/L from the book.
						at.emitCloseNotification(lc, row.ExitPrice, row.RealizedPnL, row.Fee, reason)
					}
					continue
				}
				if live == nil {
					continue // cannot tell whether it is still open
				}
				if _, isLive := liveByKey[lifecycleKey(lc.Symbol, lc.Side)]; isLive {
					at.clearLifecycleMissing(lc.ID)
					continue // still open on the exchange
				}
				// P42.3: linked, but the live position is gone and the
				// book row never closed — fall through to the
				// external-close reconciliation below instead of
				// leaving the lifecycle open forever, but only once
				// the position has stayed missing past the grace
				// period (a single glitched positions response must
				// not fake a close).
				if !at.lifecycleMissingLongEnough(lc.ID) {
					continue
				}
			}
			// Adopted from the live book and never linked: if it is gone
			// from the live book, it closed outside our records. Exit
			// price is estimated from the current market price; PnL is
			// the gross price difference, fee unknown (0).
			if live != nil {
				if _, isLive := liveByKey[lifecycleKey(lc.Symbol, lc.Side)]; !isLive && lc.EntryPrice > 0 {
					exitPrice := lc.EntryPrice
					if md, err := market.GetWithExchange(lc.Symbol, at.exchange); err == nil && md.CurrentPrice > 0 {
						exitPrice = md.CurrentPrice
					}
					pnl := (exitPrice - lc.EntryPrice) * lc.Quantity
					if lc.Side == "SHORT" {
						pnl = -pnl
					}
					extReason := at.classifyLifecycleCloseReason(lc, "closed_external", exitPrice, now.UnixMilli(), "", pnl)
					if err := ls.MarkClosed(lc.ID, exitPrice, now.UnixMilli(), "", extReason, pnl, 0); err != nil {
						at.logWarnf("⚠ Lifecycle sync: failed to close external lifecycle %d: %v", lc.ID, err)
					} else {
						at.clearLifecycleMissing(lc.ID)
						at.ClearPeakPnLCache(lc.Symbol, strings.ToLower(lc.Side))
						at.orderMu.Lock()
						delete(at.protectorPartialDone, lc.ID)
						at.orderMu.Unlock()
						// Trade-close notification (P24b): external close
						// (exchange SL/TP or manual close outside the book);
						// pnl is the gross price-difference estimate computed
						// above — no settlement record exists for it.
						at.emitCloseNotification(lc, exitPrice, pnl, 0, extReason)
					}
				}
			}
		}
	}
}

// classifyLifecycleCloseReason upgrades generic sync/reconcile/external close
// reasons to "stop_loss" when a position closed at a realized loss at or beyond
// its effective stop-loss price (within 0.3% tolerance, or matching SLOrderID)
// and the close was not an explicit system-time / LLM / protector / emergency close.
func (at *AutoTrader) classifyLifecycleCloseReason(
	lc *store.PositionLifecycle,
	rawReason string,
	exitPrice float64,
	exitTimeMs int64,
	exitOrderID string,
	realizedPnL float64,
) string {
	reason := strings.TrimSpace(rawReason)
	isGeneric := reason == "" || reason == "exchange_sync" || reason == "sync" || reason == "reconcile" || reason == "closed_external"
	if isGeneric && lc != nil && realizedPnL < 0 && !at.isExplicitSystemClose(lc, exitOrderID, exitTimeMs) {
		effSL := lc.StopLoss
		if lc.ProtectorStopPrice > 0 {
			effSL = lc.ProtectorStopPrice
		}
		ordID := strings.TrimSpace(exitOrderID)
		slID := strings.TrimSpace(lc.SLOrderID)
		slOrderMatched := ordID != "" && slID != "" && ordID == slID
		priceReachedSL := false
		if effSL > 0 && exitPrice > 0 {
			if strings.EqualFold(lc.Side, "LONG") {
				priceReachedSL = exitPrice <= effSL*1.003
			} else if strings.EqualFold(lc.Side, "SHORT") {
				priceReachedSL = exitPrice >= effSL*0.997
			}
		}
		if effSL > 0 && (slOrderMatched || priceReachedSL) {
			return "stop_loss"
		}
	}
	if reason == "" {
		return "exchange_sync"
	}
	return reason
}

func (at *AutoTrader) isExplicitSystemClose(lc *store.PositionLifecycle, exitOrderID string, exitTimeMs int64) bool {
	if at == nil || lc == nil {
		return false
	}
	ordID := strings.TrimSpace(exitOrderID)
	slID := strings.TrimSpace(lc.SLOrderID)
	if ordID != "" {
		if slID != "" && ordID == slID {
			return false
		}
		if at.store != nil {
			exID := lc.ExchangeID
			if exID == "" {
				exID = at.exchangeID
			}
			trID := lc.TraderID
			if trID == "" {
				trID = at.id
			}
			if at.store.Order().IsSystemCloseOrder(trID, exID, ordID) {
				return true
			}
		}
		return false
	}
	key := fullCloseLookupKey(lc.Symbol, lc.Side)
	if key == "" {
		return false
	}
	at.lastClosedAtMu.RLock()
	closedAt, ok := at.lastClosedAt[key]
	at.lastClosedAtMu.RUnlock()
	if !ok || closedAt.IsZero() {
		return false
	}
	closedMs := closedAt.UTC().UnixMilli()
	if lc.EntryTime > 0 && closedMs < lc.EntryTime {
		return false
	}
	if exitTimeMs > 0 && exitTimeMs-closedMs > (10*time.Minute).Milliseconds() {
		return false
	}
	return true
}

// emitCloseNotification fires the P24b trade-close event for a lifecycle
// that has just been marked closed. Fire-and-forget: notify.Emit never
// blocks, so notification delivery can never slow the reconciler.
func (at *AutoTrader) emitCloseNotification(lc *store.PositionLifecycle, exitPrice, pnl, fee float64, reason string) {
	notify.Emit(notify.Event{
		Kind:       notify.KindTradeClose,
		UserID:     at.userID,
		TraderID:   at.id,
		TraderName: at.config.Name,
		Symbol:     lc.Symbol,
		Side:       lc.Side,
		Quantity:   lc.Quantity,
		EntryPrice: lc.EntryPrice,
		Price:      exitPrice,
		PnL:        pnl,
		Fee:        fee,
		Reason:     reason,
	})
}

// startLifecycleSync runs the initial reconciliation at trader start:
// orphan live positions are adopted and persisted peaks are restored
// before the decision loop begins.
func (at *AutoTrader) startLifecycleSync() {
	if at.store == nil {
		return
	}
	live, err := at.trader.GetPositions()
	if err != nil {
		at.logWarnf("⚠ Lifecycle sync: failed to fetch live positions at start: %v", err)
		live = nil
	}
	at.syncLifecycles(live)
	at.hydratePeakCacheFromLifecycles()
	at.reconcileP47RestingMakerIntents()
	for _, pos := range live {
		sym, _ := pos["symbol"].(string)
		sd, _ := pos["side"].(string)
		if sym != "" && sd != "" {
			if _, p47Active := at.isP47Position(sym, sd); p47Active {
				at.checkP47PositionExit(pos)
			}
		}
	}
	logger.Info("📒 Position lifecycle sync complete (intents reconciled, orphans adopted, peaks restored)")
}
