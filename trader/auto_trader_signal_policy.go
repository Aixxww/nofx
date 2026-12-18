package trader

import (
	"fmt"
	"strings"

	"nofx/logger"
	"nofx/trader/types"
)

type positionCacheInvalidator interface {
	InvalidatePositionCache()
}

func validateProtectionPrices(action string, marketPrice, stopLoss, takeProfit float64) error {
	if marketPrice <= 0 || stopLoss <= 0 {
		return fmt.Errorf("market price and stop loss must be positive")
	}
	switch action {
	case "open_long":
		if stopLoss >= marketPrice {
			return fmt.Errorf("long stop loss %.8f must be below market price %.8f", stopLoss, marketPrice)
		}
		if takeProfit <= marketPrice {
			return fmt.Errorf("long take profit %.8f must be above market price %.8f", takeProfit, marketPrice)
		}
	case "open_short":
		if stopLoss <= marketPrice {
			return fmt.Errorf("short stop loss %.8f must be above market price %.8f", stopLoss, marketPrice)
		}
		if takeProfit <= 0 || takeProfit >= marketPrice {
			return fmt.Errorf("short take profit %.8f must be positive and below market price %.8f", takeProfit, marketPrice)
		}
	default:
		return fmt.Errorf("unsupported open action %q", action)
	}
	return nil
}

func (at *AutoTrader) closeUnprotectedPosition(symbol, side string, quantity float64, protectionErr error) error {
	logger.Infof("  🚨 %v; emergency-closing %s %s", protectionErr, symbol, side)
	// P1-T10: alert the failed protection placement (15m dedup per symbol|side);
	// the emergency close below only alerts again if it fails.
	at.emitRuntimeRiskAlert(riskAlertSLPlacementFailed, symbol, side,
		"Mandatory protection order placement FAILED — emergency-closing the new position",
		protectionErr.Error())
	if closeErr := at.emergencyCloseVerifyAlertOnFailure(symbol, side, 0); closeErr != nil {
		return fmt.Errorf("%w; emergency close failed: %v", protectionErr, closeErr)
	}
	return fmt.Errorf("%w; opened position was emergency-closed", protectionErr)
}

func (at *AutoTrader) registerSystemCloseOrderResult(order map[string]interface{}, symbol, closeAction string) {
	if at == nil || at.store == nil || order == nil {
		return
	}
	rawID, ok := order["orderId"]
	if !ok || rawID == nil {
		return
	}
	orderID := strings.TrimSpace(fmt.Sprint(rawID))
	if orderID == "" || orderID == "0" || orderID == "<nil>" {
		return
	}
	_ = at.store.Order().RecordSystemOrderID(at.id, at.exchangeID, orderID, symbol, closeAction, 0)
}

// emergencyClosePositionAndVerify market-closes a position and verifies it is
// flat with no residual protection orders. P1-T10: every invocation raises a
// runtime-risk alert, and a failure raises a second (critical) one — both
// deduplicated for 15m per symbol|side.
func (at *AutoTrader) emergencyClosePositionAndVerify(symbol, side string, quantity float64) error {
	detail := "full position"
	if quantity > 0 {
		detail = fmt.Sprintf("quantity %.8f", quantity)
	}
	at.emitRuntimeRiskAlert(riskAlertEmergencyClose, symbol, side,
		"Emergency close invoked (protection missing/failed or stop breached)", detail)
	return at.emergencyCloseVerifyAlertOnFailure(symbol, side, quantity)
}

// emergencyCloseVerifyAlertOnFailure runs the close-and-verify loop and
// alerts only when it fails (the position may still be live and unprotected).
func (at *AutoTrader) emergencyCloseVerifyAlertOnFailure(symbol, side string, quantity float64) error {
	err := at.emergencyCloseAndVerifyAttempts(symbol, side, quantity)
	if err != nil {
		at.emitRuntimeRiskAlert(riskAlertEmergencyCloseFail, symbol, side,
			"EMERGENCY CLOSE FAILED — position may still be open and UNPROTECTED; manual intervention may be required",
			err.Error())
	}
	return err
}

func (at *AutoTrader) emergencyCloseAndVerifyAttempts(symbol, side string, quantity float64) error {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		var order map[string]interface{}
		var err error
		closeAction := "close_long"
		if side == "long" {
			order, err = at.trader.CloseLong(symbol, quantity)
		} else if side == "short" {
			closeAction = "close_short"
			order, err = at.trader.CloseShort(symbol, quantity)
		} else {
			return fmt.Errorf("unknown position direction: %s", side)
		}
		alreadyFlatErr := err != nil && quantity == 0 &&
			strings.Contains(strings.ToLower(err.Error()), "no "+strings.ToLower(side)+" position found")
		if err != nil && !alreadyFlatErr {
			lastErr = err
		} else {
			if err == nil {
				at.registerSystemCloseOrderResult(order, symbol, closeAction)
			}
			positions, posErr := getFreshPositions(at.trader)
			if posErr != nil {
				lastErr = fmt.Errorf("verify flat position: %w", posErr)
			} else {
				residual := false
				for _, pos := range positions {
					if universeBaseKey(fmt.Sprint(pos["symbol"])) == universeBaseKey(symbol) && strings.EqualFold(fmt.Sprint(pos["side"]), side) {
						residual = true
						break
					}
				}
				if !residual {
					if err := at.trader.CancelAllOrders(symbol); err != nil {
						return fmt.Errorf("position is flat but protection-order cleanup failed: %w", err)
					}
					openOrders, err := at.trader.GetOpenOrders(symbol)
					if err != nil {
						return fmt.Errorf("position is flat but protection-order verification failed: %w", err)
					}
					if len(openOrders) != 0 {
						return fmt.Errorf("position is flat but %d open orders remain for %s", len(openOrders), symbol)
					}
					at.invalidateBalanceCache()
					at.ClearPeakPnLCache(symbol, strings.ToLower(side))
					return nil
				}
				if err != nil {
					lastErr = err
				} else {
					lastErr = fmt.Errorf("residual %s position remains after close attempt %d", side, attempt)
				}
			}
		}
	}
	return lastErr
}

func getFreshPositions(tr types.Trader) ([]map[string]interface{}, error) {
	if invalidator, ok := tr.(positionCacheInvalidator); ok {
		invalidator.InvalidatePositionCache()
	}
	return tr.GetPositions()
}
