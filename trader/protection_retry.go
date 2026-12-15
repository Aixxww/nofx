package trader

// P2-T1 (MF-35 / C-F08): one transient-error retry around mandatory
// protective-order placement before falling back to closeUnprotectedPosition,
// plus market-order zero-fill detection so a terminal EXPIRED / CANCELED /
// REJECTED market order with executedQty == 0 never arms an orphan
// STOP_MARKET order.

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"nofx/logger"
)

// protectionRetryBackoff is the pause before the single protective-order
// retry. A variable so tests can shrink it.
var protectionRetryBackoff = 500 * time.Millisecond

// deterministicProtectionRejects are Binance rejections that will not
// succeed on an immediate identical retry.
var deterministicProtectionRejects = []string{
	"-2021",                         // order would immediately trigger
	"order would immediately trigger",
	"-4014", "-1111", "-1102", "-1121", "-4003", // price/qty/param validation
	"-2019", "margin is insufficient",
	"-4045", // max stop orders reached
	"-4130", // existing closePosition stop in this direction
	"-2014", "-2015", "-1022", // credential / signature
	"invalid stop", "invalid take profit",
	"quantity must be positive", "rounded to 0",
}

// isTransientProtectionError reports whether a protective-order placement
// error is plausibly transient (timeouts, transport errors, 5xx, -1001,
// -1007, rate-limit) and therefore worth exactly one retry.
func isTransientProtectionError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, d := range deterministicProtectionRejects {
		if strings.Contains(msg, d) {
			return false
		}
	}
	return true
}

// symbolRulesRefresher is implemented by exchange traders that cache
// exchangeInfo filters (binance.FuturesTrader).
type symbolRulesRefresher interface {
	RefreshSymbolRules()
}

// withProtectionRetry runs place once and, on a transient error, waits
// protectionRetryBackoff, refreshes cached symbol rules and retries once.
func (at *AutoTrader) withProtectionRetry(what, symbol string, place func() error) error {
	err := place()
	if err == nil || !isTransientProtectionError(err) {
		return err
	}
	logger.Infof("  ⚠ %s for %s failed (%v); retrying once in %s", what, symbol, err, protectionRetryBackoff)
	if protectionRetryBackoff > 0 {
		time.Sleep(protectionRetryBackoff)
	}
	if at != nil {
		if r, ok := at.trader.(symbolRulesRefresher); ok {
			r.RefreshSymbolRules()
		}
	}
	if err2 := place(); err2 != nil {
		return fmt.Errorf("%w (retry: %v)", err, err2)
	}
	logger.Infof("  ✓ %s for %s succeeded on retry", what, symbol)
	return nil
}

// setStopLossWithRetry places the mandatory stop-loss with one transient retry.
func (at *AutoTrader) setStopLossWithRetry(symbol, posSide string, qty, stop float64) error {
	return at.withProtectionRetry("stop-loss placement", symbol, func() error {
		return at.trader.SetStopLoss(symbol, posSide, qty, stop)
	})
}

// setTakeProfitWithRetry places the mandatory take-profit with one transient retry.
func (at *AutoTrader) setTakeProfitWithRetry(symbol, posSide string, qty, tp float64) error {
	return at.withProtectionRetry("take-profit placement", symbol, func() error {
		return at.trader.SetTakeProfit(symbol, posSide, qty, tp)
	})
}

// placeP47SizedStopLossWithRetry places the P47 sized stop with one transient retry.
func (at *AutoTrader) placeP47SizedStopLossWithRetry(symbol, posSide string, qty, stop float64) (string, error) {
	var id string
	err := at.withProtectionRetry("sized stop-loss placement", symbol, func() error {
		var e error
		id, e = at.placeP47SizedStopLoss(symbol, posSide, qty, stop)
		return e
	})
	return id, err
}

// ErrMarketZeroFill is returned when a market entry reached a terminal
// status without any execution and no position exists on the exchange.
var ErrMarketZeroFill = errors.New("market order terminal with zero fill")

// isTerminalNoFillStatus reports EXPIRED / CANCELED / REJECTED statuses.
func isTerminalNoFillStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "EXPIRED", "EXPIRED_IN_MATCH", "CANCELED", "CANCELLED", "REJECTED":
		return true
	}
	return false
}

func orderMapFloat(m map[string]interface{}, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		return v, true
	case int64:
		return float64(v), true
	case int:
		return float64(v), true
	}
	return 0, false
}

// orderMapStatus returns the RESULT fill status of an order map.
func orderMapStatus(m map[string]interface{}) string {
	if m == nil {
		return ""
	}
	for _, k := range []string{"fillStatus", "status"} {
		if v, ok := m[k]; ok && v != nil {
			s := strings.ToUpper(strings.TrimSpace(fmt.Sprint(v)))
			if s != "" && s != "<NIL>" {
				return s
			}
		}
	}
	return ""
}

// terminalZeroFill reports (status, true) when m describes a terminal
// no-fill order with executedQty == 0 (explicitly present).
func terminalZeroFill(m map[string]interface{}) (string, bool) {
	status := orderMapStatus(m)
	if !isTerminalNoFillStatus(status) {
		return "", false
	}
	eq, ok := orderMapFloat(m, "executedQty")
	if !ok || eq > 0 {
		return "", false
	}
	return status, true
}

// confirmNoPosition re-reads the exchange book and reports true only when
// the read succeeded and no position exists for symbol/side.
func (at *AutoTrader) confirmNoPosition(symbol, sideLower string) bool {
	_, _, qty, found, err := at.findFreshPosition(symbol, sideLower)
	return err == nil && (!found || qty <= 0)
}

// failMarketZeroFill marks the lifecycle intent failed and returns the
// zero-fill error (no protective order is placed).
func (at *AutoTrader) failMarketZeroFill(intentID int64, symbol, sideLower, status string) error {
	reason := "market_order_zero_fill_" + strings.ToLower(status)
	at.failLifecycleIntent(intentID, reason)
	logger.Infof("  🚫 %s %s market entry ended %s with executedQty=0 and no position — no stop-loss placed", symbol, sideLower, status)
	return fmt.Errorf("%w: %s %s status=%s", ErrMarketZeroFill, symbol, sideLower, status)
}

// checkLegacyMarketZeroFill inspects the RESULT order map from a legacy
// executeOpen* market entry. When the order is terminal with zero fill and
// the book confirms no position, it fails the intent and returns an error.
func (at *AutoTrader) checkLegacyMarketZeroFill(order map[string]interface{}, intentID int64, symbol, sideLower string) error {
	status, zero := terminalZeroFill(order)
	if !zero {
		return nil
	}
	if !at.confirmNoPosition(symbol, sideLower) {
		return nil
	}
	return at.failMarketZeroFill(intentID, symbol, sideLower, status)
}

// p47SizedStopNeedsResize reports whether a live sized stop's quantity
// drifted from the live position quantity by more than half a step.
func p47SizedStopNeedsResize(stopQty, liveQty, step float64) bool {
	if stopQty <= 0 || liveQty <= 0 {
		// closePosition=true stops (qty 0) already cover the whole position.
		return false
	}
	tol := step * 0.5
	if step <= 0 {
		tol = 1e-9
	}
	return math.Abs(stopQty-liveQty) > tol
}
