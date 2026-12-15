package trader

import (
	"errors"
	"fmt"
	"nofx/kernel"
	"nofx/logger"
	"nofx/market"
	"nofx/notify"
	"nofx/store"
	"nofx/trader/binance"
	"strconv"
	"strings"
	"time"
)

const (
	// marginOverheadFactor and takerFeeRate approximate the total funds an
	// exchange reserves when opening a position:
	// totalRequired ≈ positionSize/leverage + positionSize*takerFeeRate + positionSize/leverage*1%
	//              = positionSize * (marginOverheadFactor/leverage + takerFeeRate)
	marginOverheadFactor = 1.01
	takerFeeRate         = 0.001

	// positionSizeSafetyFactor leaves a buffer below the maximum affordable
	// position size so a price move between sizing and execution cannot
	// trigger an insufficient-margin rejection.
	positionSizeSafetyFactor = 0.98
)

// fetchOrderMarketDataFunc is indirection for execution-path unit tests;
// defaults to market.GetWithExchange.
var fetchOrderMarketDataFunc = market.GetWithExchange

// formatLifecycleEntryClientID builds a deterministic <=32-char clientOrderId
// bound to a persisted lifecycle intent.
func formatLifecycleEntryClientID(intentID, nowMs int64) string {
	clientID := fmt.Sprintf("nflc%d_%d", intentID, nowMs)
	if len(clientID) > 32 {
		clientID = clientID[:32]
	}
	return clientID
}

// prepareLifecycleEntryClientID generates and persists EntryClientID on the
// lifecycle intent BEFORE submitting the entry order to the exchange.
func (at *AutoTrader) prepareLifecycleEntryClientID(intentID int64) string {
	nowMs := at.p47Now().UnixMilli()
	clientID := formatLifecycleEntryClientID(intentID, nowMs)
	if intentID > 0 && at.store != nil {
		if err := at.store.Lifecycle().UpdateEntryClientID(intentID, clientID); err != nil {
			at.logWarnf("⚠ Failed to persist entry_client_id %s on lifecycle %d: %v", clientID, intentID, err)
		}
	}
	return clientID
}

// recoverEntryOrderByClientID queries GetOrderByClientID when an entry order
// submission fails with a non-business transport/timeout error. Returns the
// recovered order map and true if the exchange accepted the order.
func (at *AutoTrader) recoverEntryOrderByClientID(symbol, clientID string, submitErr error) (map[string]interface{}, bool) {
	if at == nil || at.trader == nil || strings.TrimSpace(clientID) == "" || submitErr == nil {
		return nil, false
	}
	if binance.IsDeterministicEntryRejectError(submitErr) || errors.Is(submitErr, ErrPostOnlyRejected) {
		return nil, false
	}
	lookupTrader, ok := at.trader.(ClientIDOrderLookupTrader)
	if !ok {
		return nil, false
	}
	recovered, lookupErr := lookupTrader.GetOrderByClientID(symbol, clientID)
	if lookupErr != nil || recovered == nil {
		return nil, false
	}
	status := strings.ToUpper(strings.TrimSpace(fmt.Sprint(recovered["status"])))
	switch status {
	case "NEW", "PARTIALLY_FILLED", "FILLED":
		logger.Warnf("🔄 [Entry Recovery] %s submit returned ambiguous error (%v), but clientOrderId=%s was accepted on exchange (orderId=%v status=%s executedQty=%v) — continuing open flow",
			symbol, submitErr, clientID, recovered["orderId"], status, recovered["executedQty"])
		return recovered, true
	default:
		if eq, ok := recovered["executedQty"].(float64); ok && eq > 0 {
			logger.Warnf("🔄 [Entry Recovery] %s submit returned ambiguous error (%v), and clientOrderId=%s partially filled before %s (orderId=%v executedQty=%.6f) — continuing open flow",
				symbol, submitErr, clientID, status, recovered["orderId"], eq)
			return recovered, true
		}
		return nil, false
	}
}

func parseActionOrderID(raw interface{}) (int64, bool) {
	switch v := raw.(type) {
	case int64:
		return v, v > 0
	case int:
		return int64(v), v > 0
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && parsed > 0 {
			return parsed, true
		}
	}
	return 0, false
}

// executeDecisionWithRecord executes AI decision and records detailed information
func (at *AutoTrader) executeDecisionWithRecord(decision *kernel.Decision, actionRecord *store.DecisionAction) error {
	var err error
	if (decision.Action == "open_long" || decision.Action == "open_short") && at.p47MakerEntryEnabledForDecision(decision) {
		// P47 Post-Only (GTX) maker entry manages orderMu internally around
		// submission and finalization so orderMu is never held across the 10m
		// maker fill-wait window.
		err = at.executeP47MakerOpen(decision, actionRecord)
	} else {
		// Serialize order execution against the 1-minute monitor's
		// protector / drawdown closes (audit F-05).
		at.orderMu.Lock()
		switch decision.Action {
		case "open_long":
			err = at.executeOpenLongWithRecord(decision, actionRecord)
		case "open_short":
			err = at.executeOpenShortWithRecord(decision, actionRecord)
		case "close_long":
			err = at.executeCloseLongWithRecord(decision, actionRecord)
		case "close_short":
			err = at.executeCloseShortWithRecord(decision, actionRecord)
		case "hold":
			at.orderMu.Unlock()
			return nil
		case "wait":
			at.orderMu.Unlock()
			return nil
		default:
			at.orderMu.Unlock()
			return fmt.Errorf("unknown action: %s", decision.Action)
		}
		at.orderMu.Unlock()
	}
	// Trade-open notification (P24b): fire-and-forget, emitted only after
	// the open fully succeeded (order placed + protection set). Closes are
	// notified from the lifecycle sync, where the authoritative realized
	// P/L lands — not here, where it is still an estimate.
	if err == nil && (decision.Action == "open_long" || decision.Action == "open_short") {
		side := "LONG"
		if decision.Action == "open_short" {
			side = "SHORT"
		}
		notify.Emit(notify.Event{
			Kind:       notify.KindTradeOpen,
			UserID:     at.userID,
			TraderID:   at.id,
			TraderName: at.config.Name,
			Symbol:     decision.Symbol,
			Side:       side,
			Action:     decision.Action,
			Quantity:   actionRecord.Quantity,
			Price:      actionRecord.Price,
			Leverage:   decision.Leverage,
		})
	}
	return err
}

// findExistingPositionSide returns the lowercase side ("long" or "short") of
// any active position on symbol in positions, or "" if none exists.
func findExistingPositionSide(symbol string, positions []map[string]interface{}) string {
	wantSym := normalizedDecisionSymbol(symbol)
	if wantSym == "" {
		return ""
	}
	for _, pos := range positions {
		if pos == nil {
			continue
		}
		rawSym, _ := pos["symbol"].(string)
		rawSym = strings.TrimSpace(rawSym)
		if rawSym == "" {
			continue
		}
		if rawSym != symbol && normalizedDecisionSymbol(rawSym) != wantSym {
			continue
		}
		var amt float64
		var hasAmt bool
		if rawAmt, exists := pos["positionAmt"]; exists && rawAmt != nil {
			switch v := rawAmt.(type) {
			case float64:
				amt, hasAmt = v, true
			case int:
				amt, hasAmt = float64(v), true
			case int64:
				amt, hasAmt = float64(v), true
			}
			if hasAmt && amt == 0 {
				continue
			}
		}
		side, _ := pos["side"].(string)
		side = strings.ToLower(strings.TrimSpace(side))
		if side == "" && hasAmt {
			if amt > 0 {
				side = "long"
			} else if amt < 0 {
				side = "short"
			}
		}
		if side == "" {
			side = "open"
		}
		return side
	}
	return ""
}

// checkSymbolOpenConflict enforces strict per-symbol exclusivity (Gap G-S1):
// opening either side (long or short, market or post-only maker) is rejected
// if ANY position (long or short) or ANY pending P47 maker-entry intent already
// exists on that symbol. Close and reduce paths do not call this check.
func (at *AutoTrader) checkSymbolOpenConflict(symbol string, positions []map[string]interface{}) error {
	if existingSide := findExistingPositionSide(symbol, positions); existingSide != "" {
		return fmt.Errorf("❌ %s already has %s position, close it first", symbol, existingSide)
	}
	if pendingSide := at.pendingP47MakerIntentSide(symbol); pendingSide != "" {
		return fmt.Errorf("❌ %s already has pending %s maker entry intent, wait for fill or cancel first", symbol, pendingSide)
	}
	return nil
}

// applyLiquidationLeverageClamp steps decision.Leverage down so the
// liquidation price stays beyond the stop plus kernel.LiquidationSafetyCushion
// (P1-T9 / MF-19). refPrice is the price the open will execute near (live
// price for market opens, the limit price for maker opens). Position size is
// unchanged. Returns true when the leverage was lowered.
func applyLiquidationLeverageClamp(decision *kernel.Decision, refPrice float64) bool {
	if decision == nil || refPrice <= 0 || decision.StopLoss <= 0 {
		return false
	}
	var stopDist float64
	switch decision.Action {
	case "open_long":
		stopDist = refPrice - decision.StopLoss
	case "open_short":
		stopDist = decision.StopLoss - refPrice
	default:
		return false
	}
	newLev, note := kernel.ClampLeverageForLiquidation(decision.Leverage, stopDist, refPrice)
	if note == "" {
		return false
	}
	logger.Infof("  ⚠️ [Liquidation Clamp] %s %s", decision.Symbol, note)
	decision.PricingNotes = append(decision.PricingNotes, fmt.Sprintf("%s %s %s (execution)", decision.Action, decision.Symbol, note))
	decision.Leverage = newLev
	return true
}

// executeOpenLongWithRecord executes open long position and records detailed information
func (at *AutoTrader) executeOpenLongWithRecord(decision *kernel.Decision, actionRecord *store.DecisionAction) error {
	logger.Infof("  📈 Open long: %s", decision.Symbol)

	// ⚠️ Get current positions from a fresh exchange read under orderMu (D-03)
	positions, err := getFreshPositions(at.trader)
	if err != nil {
		return fmt.Errorf("failed to get positions: %w", err)
	}

	// [CODE ENFORCED] Strict per-symbol exclusivity across both sides and pending maker intents (Gap G-S1)
	if err := at.checkSymbolOpenConflict(decision.Symbol, positions); err != nil {
		return err
	}

	// [CODE ENFORCED] Check max positions limit (including active resting maker intents)
	if err := at.enforceMaxPositions(len(positions) + at.activeRestingMakerCount(decision.Symbol, positions)); err != nil {
		return err
	}

	// Get current price and reject invalid protection before opening exposure.
	marketData, err := fetchOrderMarketDataFunc(decision.Symbol, at.exchange)
	if err != nil {
		return fmt.Errorf("failed to get market data for %s: %w", decision.Symbol, err)
	}
	p47Exit := at.p47ExitModeEnabledForDecision(decision)
	if p47Exit {
		if err := validateP47StopLossPrice(decision.Action, marketData.CurrentPrice, decision.StopLoss); err != nil {
			return err
		}
	} else {
		if err := validateProtectionPrices(decision.Action, marketData.CurrentPrice, decision.StopLoss, decision.TakeProfit); err != nil {
			return err
		}
	}
	driftCfg := at.priceDriftConfig()
	if p47Exit {
		driftCfg.MinLiveRR = 0
	}
	if blocked, reason := evaluatePriceDrift(priceDriftEval{
		Action:     decision.Action,
		Symbol:     decision.Symbol,
		RefPrice:   decision.DecisionRefPrice,
		LivePrice:  marketData.CurrentPrice,
		ATR14:      decision.DecisionATR14,
		StopLoss:   decision.StopLoss,
		TakeProfit: decision.TakeProfit,
	}, driftCfg); blocked {
		return &PriceDriftBlockedError{Reason: reason}
	}

	// Get balance (needed for multiple checks)
	balance, err := at.trader.GetBalance()
	if err != nil {
		return fmt.Errorf("failed to get account balance: %w", err)
	}
	availableBalance := 0.0
	if avail, ok := balance["availableBalance"].(float64); ok {
		availableBalance = avail
	}

	// Get equity for position value ratio check
	equity := 0.0
	if eq, ok := balance["totalEquity"].(float64); ok && eq > 0 {
		equity = eq
	} else if eq, ok := balance["totalWalletBalance"].(float64); ok && eq > 0 {
		equity = eq
	} else {
		equity = availableBalance // Fallback to available balance
	}


	// [CODE ENFORCED] Position Value Ratio Check: position_value <= equity × ratio
	adjustedPositionSize, wasCapped := at.enforcePositionValueRatio(decision.PositionSizeUSD, equity, decision.Symbol)
	if wasCapped {
		decision.PositionSizeUSD = adjustedPositionSize
	}

	// [CODE ENFORCED] P1-T9: liquidation-safe leverage auto-clamp against
	// the live price, so STOP_MARKET always triggers before liquidation.
	if applyLiquidationLeverageClamp(decision, marketData.CurrentPrice) && actionRecord != nil {
		actionRecord.Leverage = decision.Leverage
	}

	// [CODE ENFORCED] P1-T9: RiskControl.MaxMarginUsage caps the margin this
	// open may consume (no-op when max_margin_usage <= 0 or >= 1.0).
	usableMargin := at.applyMaxMarginUsage(decision.Symbol, equity, availableBalance, positions)

	// ⚠️ Auto-adjust position size if insufficient margin
	marginFactor := marginOverheadFactor/float64(decision.Leverage) + takerFeeRate
	maxAffordablePositionSize := usableMargin / marginFactor

	actualPositionSize := decision.PositionSizeUSD
	if actualPositionSize > maxAffordablePositionSize {
		adjustedSize := maxAffordablePositionSize * positionSizeSafetyFactor
		logger.Infof("  ⚠️ Position size %.2f exceeds max affordable %.2f, auto-reducing to %.2f",
			actualPositionSize, maxAffordablePositionSize, adjustedSize)
		actualPositionSize = adjustedSize
		decision.PositionSizeUSD = actualPositionSize
	}

	// [CODE ENFORCED] Minimum position size check
	if err := at.enforceMinPositionSize(decision.PositionSizeUSD); err != nil {
		return err
	}

	// Calculate quantity with adjusted position size
	quantity := actualPositionSize / marketData.CurrentPrice
	actionRecord.Quantity = quantity
	actionRecord.Price = marketData.CurrentPrice

	// Set margin mode
	if err := at.trader.SetMarginMode(decision.Symbol, at.config.IsCrossMargin); err != nil {
		logger.Infof("  ⚠️ Failed to set margin mode: %v", err)
		// Continue execution, doesn't affect trading
	}

	// Persist the lifecycle intent BEFORE the order goes out (P9a), so the
	// plan survives any crash between fill and bookkeeping.
	intentID := at.recordLifecycleIntent("open_long", decision.Symbol, decision.StopLoss, decision.TakeProfit, marketData.CurrentPrice, quantity, decision.Leverage)
	if intentID > 0 && at.store != nil {
		if p47Exit {
			_ = at.store.Lifecycle().UpdateP47State(intentID, store.LifecycleExitModeP47, 0, "", decision.StopLoss)
		}
		if decision.Route != nil {
			_ = at.store.Lifecycle().UpdateRouteAttribution(intentID, decision.Route.BucketID, decision.Route.ShadowSignalID)
		}
	}

	clientID := at.prepareLifecycleEntryClientID(intentID)

	// Open position
	var order map[string]interface{}
	if cidTrader, ok := at.trader.(EntryClientOrderTrader); ok {
		order, err = cidTrader.OpenLongWithClientID(decision.Symbol, quantity, decision.Leverage, clientID)
	} else {
		order, err = at.trader.OpenLong(decision.Symbol, quantity, decision.Leverage)
	}
	if err != nil {
		if recovered, ok := at.recoverEntryOrderByClientID(decision.Symbol, clientID, err); ok {
			order = recovered
			err = nil
			if eq, ok := order["executedQty"].(float64); ok && eq > 0 {
				quantity = eq
				actionRecord.Quantity = eq
			}
			if ap, ok := order["avgPrice"].(float64); ok && ap > 0 {
				actionRecord.Price = ap
			}
		} else {
			at.failLifecycleIntent(intentID, err.Error())
			return fmt.Errorf("failed to open long position for %s: %w", decision.Symbol, err)
		}
	}
	if eq, ok := orderMapFloat(order, "executedQty"); ok && eq > 0 {
		quantity = eq
		actionRecord.Quantity = eq
	}
	if ap, ok := orderMapFloat(order, "avgPrice"); ok && ap > 0 {
		actionRecord.Price = ap
	}
	at.invalidateAccountCaches()

	// Record order ID
	if orderID, ok := parseActionOrderID(order["orderId"]); ok {
		actionRecord.OrderID = orderID
	}

	if p47Exit {
		filledQty, fillPrice, orderIDStr, fillErr := at.confirmMarketFill(order, intentID, decision.Symbol, "long", quantity, actionRecord.Price)
		if fillErr != nil {
			return fillErr
		}
		quantity = filledQty
		actionRecord.Quantity = filledQty
		actionRecord.Price = fillPrice
		logger.Infof("  ✓ Position opened successfully, order ID: %v, quantity: %.4f", order["orderId"], quantity)
		at.recordAndConfirmOrder(order, decision.Symbol, "open_long", quantity, actionRecord.Price, decision.Leverage, 0)
		at.commitOpenCooldownAndQuota(decision, at.p47Now())
		return at.finalizeP47OpenAfterFill(intentID, orderIDStr, decision, fillPrice, filledQty, at.p47Now())
	}

	// P2-T1: a terminal zero-fill market order must not arm an orphan stop or record a phantom fill.
	if err := at.checkLegacyMarketZeroFill(order, intentID, decision.Symbol, "long"); err != nil {
		return err
	}

	logger.Infof("  ✓ Position opened successfully, order ID: %v, quantity: %.4f", order["orderId"], quantity)

	// Record order to database and poll for confirmation
	at.recordAndConfirmOrder(order, decision.Symbol, "open_long", quantity, actionRecord.Price, decision.Leverage, 0)
	at.commitOpenCooldownAndQuota(decision, at.p47Now())

	posKey := decision.Symbol + "_long"
	at.setFirstSeenMs(posKey, time.Now().UnixMilli())

	// Keep a protective stop and take-profit on the exchange (1 transient retry).
	if err := at.setStopLossWithRetry(decision.Symbol, "LONG", quantity, decision.StopLoss); err != nil {
		return at.closeUnprotectedPosition(decision.Symbol, "long", quantity, fmt.Errorf("failed to set mandatory stop loss: %w", err))
	}
	if intentID > 0 && at.store != nil {
		_ = at.store.Lifecycle().UpdateStopConfirmed(intentID, true)
	}
	if err := at.setTakeProfitWithRetry(decision.Symbol, "LONG", quantity, decision.TakeProfit); err != nil {
		return at.closeUnprotectedPosition(decision.Symbol, "long", quantity, fmt.Errorf("failed to set mandatory take profit: %w", err))
	}

	return nil
}

// executeOpenShortWithRecord executes open short position and records detailed information
func (at *AutoTrader) executeOpenShortWithRecord(decision *kernel.Decision, actionRecord *store.DecisionAction) error {
	logger.Infof("  📉 Open short: %s", decision.Symbol)

	// ⚠️ Get current positions from a fresh exchange read under orderMu (D-03)
	positions, err := getFreshPositions(at.trader)
	if err != nil {
		return fmt.Errorf("failed to get positions: %w", err)
	}

	// [CODE ENFORCED] Strict per-symbol exclusivity across both sides and pending maker intents (Gap G-S1)
	if err := at.checkSymbolOpenConflict(decision.Symbol, positions); err != nil {
		return err
	}

	// [CODE ENFORCED] Check max positions limit (including active resting maker intents)
	if err := at.enforceMaxPositions(len(positions) + at.activeRestingMakerCount(decision.Symbol, positions)); err != nil {
		return err
	}

	// Get current price and reject invalid protection before opening exposure.
	marketData, err := fetchOrderMarketDataFunc(decision.Symbol, at.exchange)
	if err != nil {
		return fmt.Errorf("failed to get market data for %s: %w", decision.Symbol, err)
	}
	p47Exit := at.p47ExitModeEnabledForDecision(decision)
	if p47Exit {
		if err := validateP47StopLossPrice(decision.Action, marketData.CurrentPrice, decision.StopLoss); err != nil {
			return err
		}
	} else {
		if err := validateProtectionPrices(decision.Action, marketData.CurrentPrice, decision.StopLoss, decision.TakeProfit); err != nil {
			return err
		}
	}
	driftCfg := at.priceDriftConfig()
	if p47Exit {
		driftCfg.MinLiveRR = 0
	}
	if blocked, reason := evaluatePriceDrift(priceDriftEval{
		Action:     decision.Action,
		Symbol:     decision.Symbol,
		RefPrice:   decision.DecisionRefPrice,
		LivePrice:  marketData.CurrentPrice,
		ATR14:      decision.DecisionATR14,
		StopLoss:   decision.StopLoss,
		TakeProfit: decision.TakeProfit,
	}, driftCfg); blocked {
		return &PriceDriftBlockedError{Reason: reason}
	}

	// Get balance (needed for multiple checks)
	balance, err := at.trader.GetBalance()
	if err != nil {
		return fmt.Errorf("failed to get account balance: %w", err)
	}
	availableBalance := 0.0
	if avail, ok := balance["availableBalance"].(float64); ok {
		availableBalance = avail
	}

	// Get equity for position value ratio check
	equity := 0.0
	if eq, ok := balance["totalEquity"].(float64); ok && eq > 0 {
		equity = eq
	} else if eq, ok := balance["totalWalletBalance"].(float64); ok && eq > 0 {
		equity = eq
	} else {
		equity = availableBalance // Fallback to available balance
	}


	// [CODE ENFORCED] Position Value Ratio Check: position_value <= equity × ratio
	adjustedPositionSize, wasCapped := at.enforcePositionValueRatio(decision.PositionSizeUSD, equity, decision.Symbol)
	if wasCapped {
		decision.PositionSizeUSD = adjustedPositionSize
	}

	// [CODE ENFORCED] P1-T9: liquidation-safe leverage auto-clamp against
	// the live price, so STOP_MARKET always triggers before liquidation.
	if applyLiquidationLeverageClamp(decision, marketData.CurrentPrice) && actionRecord != nil {
		actionRecord.Leverage = decision.Leverage
	}

	// [CODE ENFORCED] P1-T9: RiskControl.MaxMarginUsage caps the margin this
	// open may consume (no-op when max_margin_usage <= 0 or >= 1.0).
	usableMargin := at.applyMaxMarginUsage(decision.Symbol, equity, availableBalance, positions)

	// ⚠️ Auto-adjust position size if insufficient margin
	marginFactor := marginOverheadFactor/float64(decision.Leverage) + takerFeeRate
	maxAffordablePositionSize := usableMargin / marginFactor

	actualPositionSize := decision.PositionSizeUSD
	if actualPositionSize > maxAffordablePositionSize {
		adjustedSize := maxAffordablePositionSize * positionSizeSafetyFactor
		logger.Infof("  ⚠️ Position size %.2f exceeds max affordable %.2f, auto-reducing to %.2f",
			actualPositionSize, maxAffordablePositionSize, adjustedSize)
		actualPositionSize = adjustedSize
		decision.PositionSizeUSD = actualPositionSize
	}

	// [CODE ENFORCED] Minimum position size check
	if err := at.enforceMinPositionSize(decision.PositionSizeUSD); err != nil {
		return err
	}

	// Calculate quantity with adjusted position size
	quantity := actualPositionSize / marketData.CurrentPrice
	actionRecord.Quantity = quantity
	actionRecord.Price = marketData.CurrentPrice

	// Set margin mode
	if err := at.trader.SetMarginMode(decision.Symbol, at.config.IsCrossMargin); err != nil {
		logger.Infof("  ⚠️ Failed to set margin mode: %v", err)
		// Continue execution, doesn't affect trading
	}

	// Persist the lifecycle intent BEFORE the order goes out (P9a), so the
	// plan survives any crash between fill and bookkeeping.
	intentID := at.recordLifecycleIntent("open_short", decision.Symbol, decision.StopLoss, decision.TakeProfit, marketData.CurrentPrice, quantity, decision.Leverage)
	if intentID > 0 && at.store != nil {
		if p47Exit {
			_ = at.store.Lifecycle().UpdateP47State(intentID, store.LifecycleExitModeP47, 0, "", decision.StopLoss)
		}
		if decision.Route != nil {
			_ = at.store.Lifecycle().UpdateRouteAttribution(intentID, decision.Route.BucketID, decision.Route.ShadowSignalID)
		}
	}

	clientID := at.prepareLifecycleEntryClientID(intentID)

	// Open position
	var order map[string]interface{}
	if cidTrader, ok := at.trader.(EntryClientOrderTrader); ok {
		order, err = cidTrader.OpenShortWithClientID(decision.Symbol, quantity, decision.Leverage, clientID)
	} else {
		order, err = at.trader.OpenShort(decision.Symbol, quantity, decision.Leverage)
	}
	if err != nil {
		if recovered, ok := at.recoverEntryOrderByClientID(decision.Symbol, clientID, err); ok {
			order = recovered
			err = nil
			if eq, ok := order["executedQty"].(float64); ok && eq > 0 {
				quantity = eq
				actionRecord.Quantity = eq
			}
			if ap, ok := order["avgPrice"].(float64); ok && ap > 0 {
				actionRecord.Price = ap
			}
		} else {
			at.failLifecycleIntent(intentID, err.Error())
			return fmt.Errorf("failed to open short position for %s: %w", decision.Symbol, err)
		}
	}
	if eq, ok := orderMapFloat(order, "executedQty"); ok && eq > 0 {
		quantity = eq
		actionRecord.Quantity = eq
	}
	if ap, ok := orderMapFloat(order, "avgPrice"); ok && ap > 0 {
		actionRecord.Price = ap
	}
	at.invalidateAccountCaches()

	// Record order ID
	if orderID, ok := parseActionOrderID(order["orderId"]); ok {
		actionRecord.OrderID = orderID
	}

	if p47Exit {
		filledQty, fillPrice, orderIDStr, fillErr := at.confirmMarketFill(order, intentID, decision.Symbol, "short", quantity, actionRecord.Price)
		if fillErr != nil {
			return fillErr
		}
		quantity = filledQty
		actionRecord.Quantity = filledQty
		actionRecord.Price = fillPrice
		logger.Infof("  ✓ Position opened successfully, order ID: %v, quantity: %.4f", order["orderId"], quantity)
		at.recordAndConfirmOrder(order, decision.Symbol, "open_short", quantity, actionRecord.Price, decision.Leverage, 0)
		at.commitOpenCooldownAndQuota(decision, at.p47Now())
		return at.finalizeP47OpenAfterFill(intentID, orderIDStr, decision, fillPrice, filledQty, at.p47Now())
	}

	// P2-T1: a terminal zero-fill market order must not arm an orphan stop or record a phantom fill.
	if err := at.checkLegacyMarketZeroFill(order, intentID, decision.Symbol, "short"); err != nil {
		return err
	}

	logger.Infof("  ✓ Position opened successfully, order ID: %v, quantity: %.4f", order["orderId"], quantity)

	// Record order to database and poll for confirmation
	at.recordAndConfirmOrder(order, decision.Symbol, "open_short", quantity, actionRecord.Price, decision.Leverage, 0)
	at.commitOpenCooldownAndQuota(decision, at.p47Now())

	posKey := decision.Symbol + "_short"
	at.setFirstSeenMs(posKey, time.Now().UnixMilli())

	// Keep a protective stop and take-profit on the exchange (1 transient retry).
	if err := at.setStopLossWithRetry(decision.Symbol, "SHORT", quantity, decision.StopLoss); err != nil {
		return at.closeUnprotectedPosition(decision.Symbol, "short", quantity, fmt.Errorf("failed to set mandatory stop loss: %w", err))
	}
	if intentID > 0 && at.store != nil {
		_ = at.store.Lifecycle().UpdateStopConfirmed(intentID, true)
	}
	if err := at.setTakeProfitWithRetry(decision.Symbol, "SHORT", quantity, decision.TakeProfit); err != nil {
		return at.closeUnprotectedPosition(decision.Symbol, "short", quantity, fmt.Errorf("failed to set mandatory take profit: %w", err))
	}

	return nil
}

// executeCloseLongWithRecord executes close long position and records detailed information
func (at *AutoTrader) executeCloseLongWithRecord(decision *kernel.Decision, actionRecord *store.DecisionAction) error {
	logger.Infof("  🔄 Close long: %s", decision.Symbol)

	// Get current price
	marketData, err := fetchOrderMarketDataFunc(decision.Symbol, at.exchange)
	if err != nil {
		return fmt.Errorf("failed to get market data for %s: %w", decision.Symbol, err)
	}
	actionRecord.Price = marketData.CurrentPrice

	// Normalize symbol for database lookup
	normalizedSymbol := market.Normalize(decision.Symbol)

	// Get entry price and quantity - prioritize local database for accurate quantity
	var entryPrice float64
	var quantity float64

	// First try to get from local database (more accurate for quantity)
	if at.store != nil {
		if openPos, err := at.store.Position().GetOpenPositionBySymbol(at.id, normalizedSymbol, "LONG"); err == nil && openPos != nil {
			quantity = openPos.Quantity
			entryPrice = openPos.EntryPrice
			logger.Infof("  📊 Using local position data: qty=%.8f, entry=%.2f", quantity, entryPrice)
		}
	}

	// Fallback to exchange API if local data not found
	if quantity == 0 {
		positions, err := getFreshPositions(at.trader)
		if err == nil {
			for _, pos := range positions {
				if pos["symbol"] == decision.Symbol && pos["side"] == "long" {
					if ep, ok := pos["entryPrice"].(float64); ok {
						entryPrice = ep
					}
					if amt, ok := pos["positionAmt"].(float64); ok && amt > 0 {
						quantity = amt
					}
					break
				}
			}
		}
		logger.Infof("  📊 Using exchange position data: qty=%.8f, entry=%.2f", quantity, entryPrice)
	}

	// Close position
	order, err := at.trader.CloseLong(decision.Symbol, 0) // 0 = close all
	if err != nil {
		return fmt.Errorf("failed to close long position for %s: %w", decision.Symbol, err)
	}
	at.invalidateAccountCaches()
	at.ClearPeakPnLCache(decision.Symbol, "long")
	at.recordFullClose(decision.Symbol, "long", at.p47Now())

	// Record order ID
	if orderID, ok := order["orderId"].(int64); ok {
		actionRecord.OrderID = orderID
	}

	// Record order to database and poll for confirmation
	at.recordAndConfirmOrder(order, decision.Symbol, "close_long", quantity, marketData.CurrentPrice, 0, entryPrice)

	logger.Infof("  ✓ Position closed successfully")
	return nil
}

// executeCloseShortWithRecord executes close short position and records detailed information
func (at *AutoTrader) executeCloseShortWithRecord(decision *kernel.Decision, actionRecord *store.DecisionAction) error {
	logger.Infof("  🔄 Close short: %s", decision.Symbol)

	// Get current price
	marketData, err := fetchOrderMarketDataFunc(decision.Symbol, at.exchange)
	if err != nil {
		return fmt.Errorf("failed to get market data for %s: %w", decision.Symbol, err)
	}
	actionRecord.Price = marketData.CurrentPrice

	// Normalize symbol for database lookup
	normalizedSymbol := market.Normalize(decision.Symbol)

	// Get entry price and quantity - prioritize local database for accurate quantity
	var entryPrice float64
	var quantity float64

	// First try to get from local database (more accurate for quantity)
	if at.store != nil {
		if openPos, err := at.store.Position().GetOpenPositionBySymbol(at.id, normalizedSymbol, "SHORT"); err == nil && openPos != nil {
			quantity = openPos.Quantity
			entryPrice = openPos.EntryPrice
			logger.Infof("  📊 Using local position data: qty=%.8f, entry=%.2f", quantity, entryPrice)
		}
	}

	// Fallback to exchange API if local data not found
	if quantity == 0 {
		positions, err := getFreshPositions(at.trader)
		if err == nil {
			for _, pos := range positions {
				if pos["symbol"] == decision.Symbol && pos["side"] == "short" {
					if ep, ok := pos["entryPrice"].(float64); ok {
						entryPrice = ep
					}
					if amt, ok := pos["positionAmt"].(float64); ok {
						quantity = -amt // positionAmt is negative for short
					}
					break
				}
			}
		}
		logger.Infof("  📊 Using exchange position data: qty=%.8f, entry=%.2f", quantity, entryPrice)
	}

	// Close position
	order, err := at.trader.CloseShort(decision.Symbol, 0) // 0 = close all
	if err != nil {
		return fmt.Errorf("failed to close short position for %s: %w", decision.Symbol, err)
	}
	at.invalidateAccountCaches()
	at.ClearPeakPnLCache(decision.Symbol, "short")
	at.recordFullClose(decision.Symbol, "short", at.p47Now())

	// Record order ID
	if orderID, ok := order["orderId"].(int64); ok {
		actionRecord.OrderID = orderID
	}

	// Record order to database and poll for confirmation
	at.recordAndConfirmOrder(order, decision.Symbol, "close_short", quantity, marketData.CurrentPrice, 0, entryPrice)

	logger.Infof("  ✓ Position closed successfully")
	return nil
}
