package trader

import (
	"fmt"
	"math"
	"nofx/logger"
	"nofx/market"
	"nofx/store"
	"strings"
	"time"
)

const (
	// The monitor arms only once the underlying PRICE has moved +5% in the
	// position's favor (leverage-independent — at 10x the old margin-basis
	// check armed at a +0.5% price wiggle and strangled every winner), then
	// closes if the position gives back 40% of its peak profit.
	drawdownClosePriceGainPct = 5.0
	drawdownCloseGivebackPct  = 40.0
	// Keep total planned margin below 100% so every configured slot retains
	// room for exchange overhead and fees. This is an allocation target, not
	// the per-position hard cap in RiskControlConfig.
	autopilotBookMarginBudget = 0.96
)

// shouldDrawdownClose reports whether the profit-protection close should fire.
// pricePnLPct is the price-basis move in the position's favor; drawdownPct is
// the relative giveback from the position's peak profit.
func shouldDrawdownClose(pricePnLPct, drawdownPct float64) bool {
	return pricePnLPct > drawdownClosePriceGainPct && drawdownPct >= drawdownCloseGivebackPct
}

// startDrawdownMonitor starts drawdown monitoring
func (at *AutoTrader) startDrawdownMonitor() {
	at.monitorWg.Add(1)
	go func() {
		defer at.monitorWg.Done()

		ticker := time.NewTicker(1 * time.Minute) // Check every minute
		defer ticker.Stop()

		logger.Info("📊 Started position drawdown monitoring (check every minute)")
		if pp, ok := at.protectorConfig(); ok {
			logger.Infof("🛡️ [P44] Profit protector active: mode=%s trigger=%.2fR partial=%.2f BE=+%.2fR trail=%.2fR/%.2fR",
				pp.Mode, pp.TriggerR, pp.PartialRatio, pp.BEBufferR, pp.TrailStartR, pp.TrailOffsetR)
		}

		for {
			select {
			case <-ticker.C:
				at.checkPositionDrawdown()
			case <-at.stopMonitorCh:
				logger.Info("⏹ Stopped position drawdown monitoring")
				return
			}
		}
	}()
}

// checkPositionDrawdown checks position drawdown situation
func (at *AutoTrader) checkPositionDrawdown() {
	// Get current positions
	positions, err := at.trader.GetPositions()
	if err != nil {
		logger.Infof("❌ Drawdown monitoring: failed to get positions: %v", err)
		return
	}

	// Reconcile lifecycle rows against the book and the live positions
	// BEFORE peak/protector/stagnation evaluation (D-07): ensures
	// newly filled intents are open before peak persistence and any
	// closed row clears its stale peakPnLCache entry first.
	at.syncLifecycles(positions)
	if at.store != nil {
		at.reconcileP47RestingMakerIntents()
	}

	at.pruneNakedAdoptedAlerts(positions)

	// P44/P45 shadow and partial-guard housekeeping (audit F-11, D-09):
	// prune whenever any tracked map has entries/exceeds bounds, even
	// when protectorShadowState itself is empty.
	if len(at.protectorShadowState) > 0 || len(at.protectorShadowSeen) > 512 || len(at.stagnationShadowSeen) > 512 || len(at.protectorPartialDone) > 0 {
		liveKeys := make(map[string]bool, len(positions))
		for _, pos := range positions {
			if s, _ := pos["symbol"].(string); s != "" {
				if sd, _ := pos["side"].(string); sd != "" {
					liveKeys[s+"|"+strings.ToLower(sd)] = true
				}
			}
		}
		at.pruneProtectorShadow(liveKeys)
	}

	for _, pos := range positions {
		symbol := pos["symbol"].(string)
		side := pos["side"].(string)
		entryPrice := pos["entryPrice"].(float64)
		markPrice := pos["markPrice"].(float64)
		quantity := pos["positionAmt"].(float64)
		if quantity < 0 {
			quantity = -quantity // Short position quantity is negative, convert to positive
		}

		// Guard: skip if entry price is zero (prevents division by zero panic)
		if entryPrice <= 0 {
			logger.Warnf("⚠️ Drawdown monitoring: %s %s has zero entry price, skipping", symbol, side)
			continue
		}

		// Calculate current P&L percentage
		leverage := 10 // Default value
		if lev, ok := pos["leverage"].(float64); ok {
			leverage = int(lev)
		}

		// Price-basis move drives the close decision so the trigger point does
		// not tighten as leverage grows; the margin-basis (leveraged) value is
		// only kept for the peak cache shown alongside margin-based PnL% in
		// prompts.
		var pricePnLPct float64
		if side == "long" {
			pricePnLPct = ((markPrice - entryPrice) / entryPrice) * 100
		} else {
			pricePnLPct = ((entryPrice - markPrice) / entryPrice) * 100
		}
		currentPnLPct := pricePnLPct * float64(leverage)

		// Construct unique position identifier (distinguish long/short)
		posKey := symbol + "_" + side

		// Get historical peak profit for this position
		at.peakPnLCacheMutex.RLock()
		prevPeak, exists := at.peakPnLCache[posKey]
		at.peakPnLCacheMutex.RUnlock()

		peakImproved := !exists || currentPnLPct > prevPeak
		peakPnLPct := prevPeak
		if peakImproved {
			peakPnLPct = currentPnLPct
			at.UpdatePeakPnL(symbol, side, currentPnLPct)
		}

		// Persist the peak into the position's lifecycle row (P9a) ONLY
		// when THIS tick's currentPnLPct set a new peak (D-07), so a
		// prior tick's cached ROE is never paired with a later tick's
		// underwater markPrice.
		if peakImproved && currentPnLPct > 0 {
			at.persistLifecyclePeak(symbol, side, currentPnLPct, pricePnLPct, markPrice)
		}

		// Universal 1-minute StopConfirmed SL watchdog (C-F01 / P1-T8):
		// heals naked Stage==0 / unconfirmed intent positions (restoring SL or
		// emergency-closing if mark already breached activeStop) and emits a
		// deduplicated [CRITICAL][NAKED-ADOPTED-POSITION] alert for manual/adopted
		// positions missing an exchange stop without auto-closing them.
		if at.enforcePositionProtectionWatchdog(symbol, side, markPrice) {
			continue
		}

		// P47 right-tail exit mode: no +1R partial, no P44 protector, no P45
		// stagnation guard, and no +5%/40% drawdown monitor cut. Exits are
		// governed strictly by the fill-anchored 1R exchange SL + 12h time exit
		// (plus optional >=2R/1R wide trailing only if explicitly enabled).
		if _, p47Active := at.isP47Position(symbol, side); p47Active {
			at.checkP47PositionExit(pos)
			continue
		}

		// Calculate drawdown (magnitude of decline from peak)
		var drawdownPct float64
		if peakPnLPct > 0 && currentPnLPct < peakPnLPct {
			drawdownPct = ((peakPnLPct - currentPnLPct) / peakPnLPct) * 100
		}

		// Check close position condition: price move > +5% and drawdown >= 40%
		if shouldDrawdownClose(pricePnLPct, drawdownPct) {
			logger.Infof("🚨 Drawdown close position condition triggered: %s %s | Price move: %.2f%% | Current profit: %.2f%% | Peak profit: %.2f%% | Drawdown: %.2f%%",
				symbol, side, pricePnLPct, currentPnLPct, peakPnLPct, drawdownPct)

			// Execute close position (serialized against the
			// decision cycle's order execution; D-03 re-verifies against
			// fresh exchange positions under orderMu before sending close).
			at.orderMu.Lock()
			freshEntry, freshMark, freshQty, found, ferr := at.findFreshPosition(symbol, side)
			if ferr != nil {
				at.orderMu.Unlock()
				logger.Infof("⚠️ Drawdown monitoring: %s %s fresh position lookup failed: %v (skipping tick)", symbol, side, ferr)
				continue
			}
			if !found || freshQty <= 0 {
				at.ClearPeakPnLCache(symbol, side)
				at.orderMu.Unlock()
				continue
			}
			if freshEntry > 0 && freshMark > 0 {
				var freshPricePnLPct float64
				if side == "long" {
					freshPricePnLPct = ((freshMark - freshEntry) / freshEntry) * 100
				} else {
					freshPricePnLPct = ((freshEntry - freshMark) / freshEntry) * 100
				}
				freshCurrentPnLPct := freshPricePnLPct * float64(leverage)
				var freshDrawdownPct float64
				if peakPnLPct > 0 && freshCurrentPnLPct < peakPnLPct {
					freshDrawdownPct = ((peakPnLPct - freshCurrentPnLPct) / peakPnLPct) * 100
				}
				if !shouldDrawdownClose(freshPricePnLPct, freshDrawdownPct) {
					at.orderMu.Unlock()
					continue
				}
			}
			err := at.emergencyClosePosition(symbol, side)
			at.orderMu.Unlock()
			if err != nil {
				logger.Infof("❌ Drawdown close position failed (%s %s): %v", symbol, side, err)
			} else {
				logger.Infof("✅ Drawdown close position succeeded: %s %s", symbol, side)
				// Clear cache for this position after closing
				at.ClearPeakPnLCache(symbol, side)
				// Audit F-04: the position is flat — do not fall
				// through to the protector with the stale book row.
				continue
			}
		} else if pricePnLPct > drawdownClosePriceGainPct {
			// Record situations close to close position condition (for debugging)
			logger.Infof("📊 Drawdown monitoring: %s %s | Price move: %.2f%% | Profit: %.2f%% | Peak: %.2f%% | Drawdown: %.2f%%",
				symbol, side, pricePnLPct, currentPnLPct, peakPnLPct, drawdownPct)
		}

		// P44 profit protector (R-denominated partial + breakeven +
		// trail). Runs on this monitor's tick, outside the LLM
		// throttle; disabled unless the strategy opts in.
		stagPos := pos
		if pp, ok := at.protectorConfig(); ok {
			closed, updatedQty := at.checkProtector(pos, pp)
			if closed {
				continue
			}
			if updatedQty > 0 && updatedQty != quantity {
				cp := make(map[string]interface{}, len(pos))
				for k, v := range pos {
					cp[k] = v
				}
				if strings.EqualFold(side, "short") {
					cp["positionAmt"] = -updatedQty
				} else {
					cp["positionAmt"] = updatedQty
				}
				stagPos = cp
			}
		}

		// P45/P1-2 stagnation exit: positions that never developed
		// get their stop tightened to a floor (or a market exit when
		// already through it). Same tick, after the protector.
		if sp, ok := at.stagnationConfig(); ok {
			at.checkStagnation(stagPos, sp)
		}
	}
}

// emergencyClosePosition emergency close position function
func (at *AutoTrader) emergencyClosePosition(symbol, side string) error {
	var order map[string]interface{}
	var err error
	closeAction := "close_long"
	switch side {
	case "long":
		order, err = at.trader.CloseLong(symbol, 0) // 0 = close all
		if err != nil {
			return err
		}
		logger.Infof("✅ Emergency close long position succeeded, order ID: %v", order["orderId"])
	case "short":
		closeAction = "close_short"
		order, err = at.trader.CloseShort(symbol, 0) // 0 = close all
		if err != nil {
			return err
		}
		logger.Infof("✅ Emergency close short position succeeded, order ID: %v", order["orderId"])
	default:
		return fmt.Errorf("unknown position direction: %s", side)
	}

	at.registerSystemCloseOrderResult(order, symbol, closeAction)
	at.invalidateAccountCaches()
	at.recordFullClose(symbol, side, at.p47Now())
	return nil
}

func (at *AutoTrader) resolveWatchdogLifecycle(symbol, side string) (lc *store.PositionLifecycle, activeRestingMaker bool) {
	if at == nil || at.store == nil {
		return nil, false
	}
	normSym := market.Normalize(symbol)
	posSide := strings.ToUpper(strings.TrimSpace(side))
	lc, _ = at.store.Lifecycle().OpenBySymbolSide(at.id, normSym, posSide)
	if lc != nil {
		return lc, false
	}
	intent, _ := at.store.Lifecycle().OldestOpenIntent(at.id, normSym, posSide)
	if intent != nil {
		if at.isActiveRestingMakerLifecycle(intent) {
			return nil, true
		}
		return intent, false
	}
	return nil, false
}

func (at *AutoTrader) pruneNakedAdoptedAlerts(positions []map[string]interface{}) {
	if at == nil {
		return
	}
	at.nakedAdoptedAlertMu.Lock()
	defer at.nakedAdoptedAlertMu.Unlock()
	if len(at.nakedAdoptedAlertSeen) == 0 {
		return
	}
	live := make(map[string]bool, len(positions))
	for _, pos := range positions {
		sym, _ := pos["symbol"].(string)
		sd, _ := pos["side"].(string)
		if sym != "" && sd != "" {
			live[market.Normalize(sym)+"|"+strings.ToUpper(strings.TrimSpace(sd))] = true
		}
	}
	for k := range at.nakedAdoptedAlertSeen {
		if !live[k] {
			delete(at.nakedAdoptedAlertSeen, k)
		}
	}
}

// enforcePositionProtectionWatchdog verifies exchange SL coverage on the 1m
// monitor tick before P47/P44/P45/drawdown branches. Returns true when the
// position was emergency-closed (or found already flat) so callers skip the
// remaining per-position checks on this tick.
func (at *AutoTrader) enforcePositionProtectionWatchdog(symbol, side string, markPrice float64) bool {
	if at == nil || at.trader == nil {
		return false
	}
	sideLower := strings.ToLower(strings.TrimSpace(side))
	posSide := strings.ToUpper(sideLower)
	isLong := sideLower == "long"

	lc, activeRestingMaker := at.resolveWatchdogLifecycle(symbol, side)
	if activeRestingMaker {
		return false
	}

	if lc != nil && lc.Origin == store.LifecycleOriginIntent && lc.StopLoss > 0 {
		if lc.StopConfirmed {
			return false
		}

		at.orderMu.Lock()
		defer at.orderMu.Unlock()

		_, fMark, fQty, found, ferr := at.findFreshPosition(symbol, sideLower)
		if ferr != nil {
			logger.Infof("⚠️ [SL Watchdog] %s %s fresh position check failed: %v (will retry next tick)", symbol, posSide, ferr)
			return false
		}
		if !found || fQty <= 0 {
			at.ClearPeakPnLCache(symbol, sideLower)
			return true
		}

		lcFresh, restingNow := at.resolveWatchdogLifecycle(symbol, side)
		if restingNow {
			return false
		}
		if lcFresh != nil {
			lc = lcFresh
		}
		if lc == nil || lc.Origin != store.LifecycleOriginIntent || lc.StopLoss <= 0 || lc.StopConfirmed {
			return false
		}

		openOrders, oErr := at.trader.GetOpenOrders(symbol)
		if oErr != nil {
			logger.Infof("⚠️ [SL Watchdog] %s %s open-order check failed: %v (keeping StopConfirmed=false)", symbol, posSide, oErr)
			return false
		}
		matches := matchingP47StopOrders(openOrders, posSide)
		if len(matches) > 0 {
			if at.store != nil {
				_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, true)
			}
			lc.StopConfirmed = true
			return false
		}

		activeStop := lc.StopLoss
		if lc.ProtectorStopPrice > 0 {
			activeStop = lc.ProtectorStopPrice
		}
		refMark := markPrice
		if fMark > 0 {
			refMark = fMark
		}
		breached := (isLong && refMark > 0 && refMark <= activeStop) || (!isLong && refMark > 0 && refMark >= activeStop)
		if breached {
			logger.Infof("🚨 [SL Watchdog] %s %s unconfirmed stop missing on exchange and mark %.6f breached activeStop %.6f — emergency closing",
				symbol, posSide, refMark, activeStop)
			if cerr := at.emergencyClosePositionAndVerify(symbol, sideLower, 0); cerr != nil {
				logger.Infof("❌ [SL Watchdog] %s %s emergency close failed: %v (will retry next tick)", symbol, posSide, cerr)
				return false
			}
			at.recordFullClose(symbol, sideLower, at.p47Now())
			if at.store != nil {
				_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, true)
			}
			return true
		}

		p47Active := lc.ExitMode == store.LifecycleExitModeP47 || at.p47ExitModeEnabled()
		if p47Active {
			slID, slErr := at.placeP47SizedStopLoss(symbol, posSide, fQty, activeStop)
			if slErr != nil {
				logger.Infof("⚠️ [SL Watchdog] %s %s failed to restore P47 sized SL @ %.6f: %v", symbol, posSide, activeStop, slErr)
				at.emitRuntimeRiskAlert(riskAlertSLRestoreFailed, symbol, posSide,
					fmt.Sprintf("SL watchdog FAILED to restore missing P47 stop-loss @ %.6f — position is NAKED (retrying every 1m)", activeStop),
					slErr.Error())
				return false
			}
			if at.store != nil {
				_ = at.store.Lifecycle().UpdateP47State(lc.ID, store.LifecycleExitModeP47, lc.TimeExitAt, slID, lc.StopLoss)
				_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, true)
			}
			lc.StopConfirmed = true
			logger.Infof("🛡️ [SL Watchdog] Restored missing P47 sized SL (id=%s) for %s %s qty=%.6f @ %.6f",
				slID, symbol, posSide, fQty, activeStop)
			return false
		}

		if slErr := at.trader.SetStopLoss(symbol, posSide, fQty, activeStop); slErr != nil {
			logger.Infof("⚠️ [SL Watchdog] %s %s failed to restore SL @ %.6f: %v", symbol, posSide, activeStop, slErr)
			at.emitRuntimeRiskAlert(riskAlertSLRestoreFailed, symbol, posSide,
				fmt.Sprintf("SL watchdog FAILED to restore missing stop-loss @ %.6f — position is NAKED (retrying every 1m)", activeStop),
				slErr.Error())
			return false
		}
		if at.store != nil {
			_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, true)
		}
		lc.StopConfirmed = true
		logger.Infof("🛡️ [SL Watchdog] Restored missing exchange SL for %s %s qty=%.6f @ %.6f (stage=%d)",
			symbol, posSide, fQty, activeStop, lc.ProtectorStage)
		return false
	}

	// lc == nil || lc.Origin == "adopted" || lc.StopLoss <= 0:
	// Verify exchange stop-loss and emit a deduplicated critical log alert when missing
	// (hooked to Telegram in P1-T10; never auto-close manual/adopted trades by default).
	_, hasStop, oErr := at.hasExchangeStopLoss(symbol, side)
	if oErr != nil {
		return false
	}
	dedupKey := market.Normalize(symbol) + "|" + posSide
	at.nakedAdoptedAlertMu.Lock()
	defer at.nakedAdoptedAlertMu.Unlock()
	if hasStop {
		delete(at.nakedAdoptedAlertSeen, dedupKey)
		return false
	}
	if at.nakedAdoptedAlertSeen == nil {
		at.nakedAdoptedAlertSeen = make(map[string]bool)
	}
	origin := "none"
	var lcID int64
	if lc != nil {
		origin = lc.Origin
		lcID = lc.ID
	}
	if !at.nakedAdoptedAlertSeen[dedupKey] {
		at.nakedAdoptedAlertSeen[dedupKey] = true
		at.logErrorf("[CRITICAL][NAKED-ADOPTED-POSITION] %s %s (origin=%s lifecycle_id=%d mark=%.6f) has NO working exchange stop-loss order (alert-only; manual/adopted trades are not auto-closed)",
			symbol, posSide, origin, lcID, markPrice)
	}
	// P1-T10: Telegram alert, re-raised at most every 15m per symbol|side
	// while the position stays naked (log line above stays once-per-episode).
	at.emitRuntimeRiskAlert(riskAlertNakedAdopted, symbol, posSide,
		"NAKED adopted/manual position: NO working exchange stop-loss (alert-only, not auto-closed)",
		fmt.Sprintf("origin=%s lifecycle_id=%d mark=%.6f", origin, lcID, markPrice))
	return false
}

// GetPeakPnLCache gets peak profit cache
func (at *AutoTrader) GetPeakPnLCache() map[string]float64 {
	at.peakPnLCacheMutex.RLock()
	defer at.peakPnLCacheMutex.RUnlock()

	// Return a copy of the cache
	cache := make(map[string]float64)
	for k, v := range at.peakPnLCache {
		cache[k] = v
	}
	return cache
}

// UpdatePeakPnL updates peak profit cache
func (at *AutoTrader) UpdatePeakPnL(symbol, side string, currentPnLPct float64) {
	at.peakPnLCacheMutex.Lock()
	defer at.peakPnLCacheMutex.Unlock()

	posKey := symbol + "_" + side
	if peak, exists := at.peakPnLCache[posKey]; exists {
		// Update peak (if long, take larger value; if short, currentPnLPct is negative, also compare)
		if currentPnLPct > peak {
			at.peakPnLCache[posKey] = currentPnLPct
		}
	} else {
		// First time recording
		at.peakPnLCache[posKey] = currentPnLPct
	}
}

// ClearPeakPnLCache clears peak cache for specified position
func (at *AutoTrader) ClearPeakPnLCache(symbol, side string) {
	at.peakPnLCacheMutex.Lock()
	defer at.peakPnLCacheMutex.Unlock()

	delete(at.peakPnLCache, symbol+"_"+strings.ToLower(side))
	delete(at.peakPnLCache, symbol+"_"+side)
}

// ============================================================================
// Risk Control Helpers
// ============================================================================

// isBTCETH checks if a symbol is BTC or ETH. It delegates to the exact-base
// classifier market.IsBTCOrETH (P1-T5) so prefix look-alikes such as ETHFI,
// BTCDOM or ETHW are NOT promoted into the BTC/ETH tier (P1-T9).
func isBTCETH(symbol string) bool {
	return market.IsBTCOrETH(symbol)
}

// marginUsageCappedBalance applies RiskControl.MaxMarginUsage (CODE ENFORCED)
// to the margin a new open may consume. It returns the usable margin budget
// for the open and whether the MaxMarginUsage cap was the binding limit.
//
//	occupiedMargin     = max(sumPositionMarginUsed, totalEquity - availableBalance)
//	remainingMarginCap = max(0, totalEquity*maxMarginUsage - occupiedMargin)
//	usableMargin       = min(availableBalance*0.98, remainingMarginCap)
//
// maxMarginUsage <= 0 or >= 1.0 is a no-op: usableMargin = availableBalance.
func marginUsageCappedBalance(maxMarginUsage, totalEquity, availableBalance, sumPositionMarginUsed float64) (usableMargin float64, capped bool) {
	if maxMarginUsage <= 0 || maxMarginUsage >= 1.0 || totalEquity <= 0 {
		return availableBalance, false
	}
	occupiedMargin := math.Max(sumPositionMarginUsed, totalEquity-availableBalance)
	remainingMarginCap := math.Max(0, totalEquity*maxMarginUsage-occupiedMargin)
	usableMargin = math.Min(availableBalance*0.98, remainingMarginCap)
	if usableMargin < 0 {
		usableMargin = 0
	}
	return usableMargin, remainingMarginCap < availableBalance*0.98
}

// sumPositionsMarginUsed sums the per-position initial margin of the live
// positions, using the same positionMarginUsed rule as GetAccountInfo
// (exchange-reported "initialMargin" wins; else notional/leverage).
func sumPositionsMarginUsed(positions []map[string]interface{}) float64 {
	total := 0.0
	for _, pos := range positions {
		if pos == nil {
			continue
		}
		qty, _ := pos["positionAmt"].(float64)
		mark, _ := pos["markPrice"].(float64)
		lev := 0
		if l, ok := pos["leverage"].(float64); ok {
			lev = int(l)
		}
		total += positionMarginUsed(pos, math.Abs(qty), mark, lev)
	}
	return total
}

// applyMaxMarginUsage wraps marginUsageCappedBalance with the trader's live
// strategy config and logs when the cap binds.
func (at *AutoTrader) applyMaxMarginUsage(symbol string, equity, availableBalance float64, positions []map[string]interface{}) float64 {
	at.configMu.RLock()
	cfg := at.config.StrategyConfig
	mmu := 0.0
	if cfg != nil {
		mmu = cfg.RiskControl.MaxMarginUsage
	}
	at.configMu.RUnlock()
	if cfg == nil {
		return availableBalance
	}
	usable, capped := marginUsageCappedBalance(mmu, equity, availableBalance, sumPositionsMarginUsed(positions))
	if capped {
		logger.Infof("  ⚠️ [RISK CONTROL] %s max_margin_usage %.0f%%: usable margin capped %.2f -> %.2f USDT (equity %.2f)",
			symbol, mmu*100, availableBalance, usable, equity)
	}
	return usable
}

// isMajorAsset returns true for assets that should use the BTC/ETH higher
// position-value tier rather than the altcoin (1x equity) tier. This covers
// BTC/ETH crypto perps AND Hyperliquid XYZ assets (US equities, commodities,
// forex) — none of which are "altcoins" and all of which deserve the higher
// per-position cap so the AI can actually take meaningful positions.
func isMajorAsset(symbol string) bool {
	if isBTCETH(symbol) {
		return true
	}
	return market.IsXyzDexAsset(symbol)
}

// resolvePositionValueCap computes the per-position USD notional cap
// (equity × configured tier ratio, clamped by store.AutopilotMaxPositionValueRatio)
// and returns (maxPositionValue, ratio, true). Returns ok=false when no
// strategy config is attached or equity <= 0 (matching kernel engine_position.go).
func (at *AutoTrader) resolvePositionValueCap(equity float64, symbol string) (maxPositionValue float64, ratio float64, ok bool) {
	if at == nil || equity <= 0 {
		return 0, 0, false
	}
	at.configMu.RLock()
	cfg := at.config.StrategyConfig
	var riskControl store.RiskControlConfig
	if cfg != nil {
		riskControl = cfg.RiskControl
	}
	at.configMu.RUnlock()
	if cfg == nil {
		return 0, 0, false
	}

	// BTC/ETH AND Hyperliquid XYZ assets (US stocks etc.) use the higher tier;
	// pure altcoins use the configured altcoin ratio.
	if isMajorAsset(symbol) {
		ratio = riskControl.BTCETHMaxPositionValueRatio
		if ratio <= 0 {
			ratio = 5.0 // Default: 5x for BTC/ETH and XYZ assets
		}
	} else {
		ratio = riskControl.AltcoinMaxPositionValueRatio
		if ratio <= 0 {
			ratio = 1.0 // Default: 1x for altcoins
		}
	}
	// Universal hard cap, mirroring StrategyConfig.ClampLimits: no strategy
	// may size a single position beyond the autopilot maximum ratio.
	if ratio > store.AutopilotMaxPositionValueRatio {
		ratio = store.AutopilotMaxPositionValueRatio
	}

	return equity * ratio, ratio, true
}

// enforcePositionValueRatio checks and enforces position value ratio limits
// (CODE ENFORCED, unified with kernel soft-clip in engine_position.go, K-1).
// Returns the adjusted position size (soft-clipped to equity × ratio if
// necessary) and whether the position was capped. Callers follow with
// enforceMinPositionSize (or call enforcePositionValueCap) so a clipped size
// below min_position_size is rejected.
func (at *AutoTrader) enforcePositionValueRatio(positionSizeUSD float64, equity float64, symbol string) (float64, bool) {
	maxPositionValue, maxPositionValueRatio, ok := at.resolvePositionValueCap(equity, symbol)
	if !ok {
		return positionSizeUSD, false
	}

	if positionSizeUSD > maxPositionValue {
		capped := positionSizeUSD-maxPositionValue > 1e-6
		if capped {
			logger.Infof("  ⚠️ [RISK CONTROL] Position %.2f USDT exceeds limit (equity %.2f × %.1fx = %.2f USDT max for %s), capping",
				positionSizeUSD, equity, maxPositionValueRatio, maxPositionValue, symbol)
		}
		return maxPositionValue, capped
	}

	return positionSizeUSD, false
}

// enforcePositionValueCap unifies notional soft-clipping and the minimum
// position size floor (K-1, matching kernel validateDecisionForMode):
// PositionSizeUSD > maxPositionValue soft-clips to maxPositionValue using the
// existing configured ratio, and rejects only when the clipped size is below
// min_position_size.
func (at *AutoTrader) enforcePositionValueCap(positionSizeUSD float64, equity float64, symbol string) (float64, bool, error) {
	adjusted, capped := at.enforcePositionValueRatio(positionSizeUSD, equity, symbol)
	if err := at.enforceMinPositionSize(adjusted); err != nil {
		return adjusted, capped, err
	}
	return adjusted, capped, nil
}

// enforceMinPositionSize checks minimum position size (CODE ENFORCED, unified
// with kernel validateDecisionForMode fallback to store.MinPositionSize).
func (at *AutoTrader) enforceMinPositionSize(positionSizeUSD float64) error {
	if at == nil {
		return nil
	}
	at.configMu.RLock()
	cfg := at.config.StrategyConfig
	minSize := 0.0
	if cfg != nil {
		minSize = cfg.RiskControl.MinPositionSize
	}
	at.configMu.RUnlock()
	if cfg == nil {
		return nil
	}
	if minSize <= 0 {
		minSize = store.MinPositionSize
	}

	if positionSizeUSD < minSize {
		return fmt.Errorf("❌ [RISK CONTROL] Position %.2f USDT below minimum (%.2f USDT)", positionSizeUSD, minSize)
	}
	at.invalidatePositionCache()
	return nil
}

// enforceMaxPositions checks maximum positions count (CODE ENFORCED)
func (at *AutoTrader) enforceMaxPositions(currentPositionCount int) error {
	if at.config.StrategyConfig == nil {
		return nil
	}

	maxPositions := at.config.StrategyConfig.RiskControl.MaxPositions
	if maxPositions <= 0 {
		maxPositions = 3 // Default: 3 positions
	}

	if currentPositionCount >= maxPositions {
		return fmt.Errorf("❌ [RISK CONTROL] Already at max positions (%d/%d)", currentPositionCount, maxPositions)
	}
	at.invalidatePositionCache()
	return nil
}

// getSideFromAction converts order action to side (BUY/SELL)
func getSideFromAction(action string) string {
	switch action {
	case "open_long", "close_short":
		return "BUY"
	case "open_short", "close_long":
		return "SELL"
	default:
		return "BUY"
	}
}
