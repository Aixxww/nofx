package trader

import (
	"fmt"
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
	at.reconcileP47RestingMakerIntents()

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

// isBTCETH checks if a symbol is BTC or ETH
func isBTCETH(symbol string) bool {
	symbol = strings.ToUpper(symbol)
	return strings.HasPrefix(symbol, "BTC") || strings.HasPrefix(symbol, "ETH")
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

// enforcePositionValueRatio checks and enforces position value ratio limits (CODE ENFORCED)
// Returns the adjusted position size (capped if necessary) and whether the position was capped
// positionSizeUSD: the original position size in USD
// equity: the account equity
// symbol: the trading symbol
func (at *AutoTrader) enforcePositionValueRatio(positionSizeUSD float64, equity float64, symbol string) (float64, bool) {
	if at.config.StrategyConfig == nil {
		return positionSizeUSD, false
	}

	riskControl := at.config.StrategyConfig.RiskControl

	// Get the appropriate position value ratio limit. BTC/ETH AND Hyperliquid
	// XYZ assets (US stocks etc.) use the higher tier; pure altcoins use the
	// lower tier.
	var maxPositionValueRatio float64
	if isMajorAsset(symbol) {
		maxPositionValueRatio = riskControl.BTCETHMaxPositionValueRatio
		if maxPositionValueRatio <= 0 {
			maxPositionValueRatio = 5.0 // Default: 5x for BTC/ETH and XYZ assets
		}
	} else {
		maxPositionValueRatio = riskControl.AltcoinMaxPositionValueRatio
		if maxPositionValueRatio <= 0 {
			maxPositionValueRatio = 1.0 // Default: 1x for altcoins
		}
	}
	// Universal hard cap, mirroring StrategyConfig.ClampLimits: no strategy
	// may size a single position beyond the autopilot maximum ratio.
	if maxPositionValueRatio > store.AutopilotMaxPositionValueRatio {
		maxPositionValueRatio = store.AutopilotMaxPositionValueRatio
	}

	// Calculate max allowed position value = equity × ratio
	maxPositionValue := equity * maxPositionValueRatio

	// Check if position size exceeds limit
	if positionSizeUSD > maxPositionValue {
		logger.Infof("  ⚠️ [RISK CONTROL] Position %.2f USDT exceeds limit (equity %.2f × %.1fx = %.2f USDT max for %s), capping",
			positionSizeUSD, equity, maxPositionValueRatio, maxPositionValue, symbol)
		return maxPositionValue, true
	}

	return positionSizeUSD, false
}

// enforceMinPositionSize checks minimum position size (CODE ENFORCED)
func (at *AutoTrader) enforceMinPositionSize(positionSizeUSD float64) error {
	if at.config.StrategyConfig == nil {
		return nil
	}

	minSize := at.config.StrategyConfig.RiskControl.MinPositionSize
	if minSize <= 0 {
		minSize = 12 // Default: 12 USDT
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
