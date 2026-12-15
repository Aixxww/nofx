package binance

import (
	"context"
	"fmt"
	"nofx/logger"
	"strconv"
	"strings"
	"time"

	"github.com/adshao/go-binance/v2/futures"
)

// InvalidatePositionCache forces the next position read to hit the exchange.
func (t *FuturesTrader) InvalidatePositionCache() {
	t.positionsCacheMutex.Lock()
	t.cachedPositions = nil
	t.positionsCacheTime = time.Time{}
	t.positionsCacheMutex.Unlock()
}

// GetPositions gets all positions (with cache)
func (t *FuturesTrader) GetPositions() ([]map[string]interface{}, error) {
	// First check if cache is valid
	t.positionsCacheMutex.RLock()
	if t.cachedPositions != nil && time.Since(t.positionsCacheTime) < t.cacheDuration {
		cacheAge := time.Since(t.positionsCacheTime)
		t.positionsCacheMutex.RUnlock()
		logger.Infof("✓ Using cached position information (cache age: %.1f seconds ago)", cacheAge.Seconds())
		return t.cachedPositions, nil
	}
	t.positionsCacheMutex.RUnlock()

	// Cache expired or doesn't exist, call API
	logger.Infof("🔄 Cache expired, calling Binance API to get position information...")
	positions, err := t.client.NewGetPositionRiskService().Do(context.Background())
	if err != nil {
		return nil, fmt.Errorf("failed to get positions: %w", err)
	}

	result := make([]map[string]interface{}, 0) // P42.4: non-nil on flat accounts — syncLifecycles treats nil as "unknown", empty as "flat"
	for _, pos := range positions {
		posAmt, _ := strconv.ParseFloat(pos.PositionAmt, 64)
		if posAmt == 0 {
			continue // Skip positions with zero amount
		}

		posMap := make(map[string]interface{})
		posMap["symbol"] = pos.Symbol
		posMap["positionAmt"], _ = strconv.ParseFloat(pos.PositionAmt, 64)
		posMap["entryPrice"], _ = strconv.ParseFloat(pos.EntryPrice, 64)
		posMap["markPrice"], _ = strconv.ParseFloat(pos.MarkPrice, 64)
		posMap["unRealizedProfit"], _ = strconv.ParseFloat(pos.UnRealizedProfit, 64)
		posMap["leverage"], _ = strconv.ParseFloat(pos.Leverage, 64)
		posMap["liquidationPrice"], _ = strconv.ParseFloat(pos.LiquidationPrice, 64)
		// Exchange-reported occupied margin: only isolated positions
		// expose one in the V2 positionRisk payload as parsed by the
		// pinned SDK — isolatedMargin is the isolated wallet balance
		// (allocated margin + its unrealized PnL). The SDK's V2 struct
		// drops positionInitialMargin, and switching to the V3 endpoint
		// would lose the leverage field this map also serves, so cross
		// positions leave initialMargin unset and the shared margin
		// helper (trader.positionMarginUsed) falls back to the derived
		// positionValue/leverage estimate for them.
		if pos.MarginType == "isolated" {
			posMap["initialMargin"], _ = strconv.ParseFloat(pos.IsolatedMargin, 64)
		}
		// Note: Binance SDK doesn't expose updateTime field, will fallback to local tracking

		// Determine direction
		if posAmt > 0 {
			posMap["side"] = "long"
		} else {
			posMap["side"] = "short"
		}

		result = append(result, posMap)
	}

	// Update cache
	t.positionsCacheMutex.Lock()
	t.cachedPositions = result
	t.positionsCacheTime = time.Now()
	t.positionsCacheMutex.Unlock()

	return result, nil
}

// SetMarginMode sets margin mode
func (t *FuturesTrader) SetMarginMode(symbol string, isCrossMargin bool) error {
	var marginType futures.MarginType
	if isCrossMargin {
		marginType = futures.MarginTypeCrossed
	} else {
		marginType = futures.MarginTypeIsolated
	}

	// Try to set margin mode
	err := t.client.NewChangeMarginTypeService().
		Symbol(symbol).
		MarginType(marginType).
		Do(context.Background())

	marginModeStr := "Cross Margin"
	if !isCrossMargin {
		marginModeStr = "Isolated Margin"
	}

	if err != nil {
		// If error message contains "No need to change", margin mode is already set to target value
		if contains(err.Error(), "No need to change margin type") {
			logger.Infof("  ✓ %s margin mode is already %s", symbol, marginModeStr)
			return nil
		}
		// If there is an open position, margin mode cannot be changed, but this doesn't affect trading
		if contains(err.Error(), "Margin type cannot be changed if there exists position") {
			logger.Infof("  ⚠️ %s has open positions, cannot change margin mode, continuing with current mode", symbol)
			return nil
		}
		// Detect Multi-Assets mode (error code -4168)
		if contains(err.Error(), "Multi-Assets mode") || contains(err.Error(), "-4168") || contains(err.Error(), "4168") {
			logger.Infof("  ⚠️ %s detected Multi-Assets mode, forcing Cross Margin mode", symbol)
			logger.Infof("  💡 Tip: To use Isolated Margin mode, please disable Multi-Assets mode in Binance")
			return nil
		}
		// Detect Unified Account API (Portfolio Margin)
		if contains(err.Error(), "unified") || contains(err.Error(), "portfolio") || contains(err.Error(), "Portfolio") {
			logger.Infof("  ❌ %s detected Unified Account API, unable to trade futures", symbol)
			return fmt.Errorf("please use 'Spot & Futures Trading' API permission, do not use 'Unified Account API'")
		}
		logger.Infof("  ⚠️ Failed to set margin mode: %v", err)
		// Don't return error, let trading continue
		return nil
	}

	logger.Infof("  ✓ %s margin mode set to %s", symbol, marginModeStr)
	return nil
}

// SetLeverage sets leverage (P2-T1: leverage-cache short-circuit, no sleep).
//
// When the cached leverage (seeded from the /fapi/v2/account snapshot or a
// prior successful change) already equals the target, this makes zero REST
// calls and returns immediately. The former blocking 5s post-change sleep
// (held under the caller's orderMu) is removed: Binance applies leverage
// synchronously and the next order is accepted at the new leverage.
func (t *FuturesTrader) SetLeverage(symbol string, leverage int) error {
	if leverage > 0 && t.leverageCacheGet(symbol) == leverage {
		return nil
	}

	// Cache miss: fall back to the (15s-cached) position snapshot.
	currentLeverage := 0
	positions, err := t.GetPositions()
	if err == nil {
		for _, pos := range positions {
			if pos["symbol"] == symbol {
				if lev, ok := pos["leverage"].(float64); ok {
					currentLeverage = int(lev)
					break
				}
			}
		}
	}

	if currentLeverage == leverage && currentLeverage > 0 {
		t.leverageCacheSet(symbol, leverage)
		logger.Infof("  ✓ %s leverage is already %dx, no need to change", symbol, leverage)
		return nil
	}

	resp, err := t.client.NewChangeLeverageService().
		Symbol(symbol).
		Leverage(leverage).
		Do(context.Background())

	if err != nil {
		if contains(err.Error(), "No need to change") {
			t.leverageCacheSet(symbol, leverage)
			logger.Infof("  ✓ %s leverage is already %dx", symbol, leverage)
			return nil
		}
		return fmt.Errorf("failed to set leverage: %w", err)
	}

	applied := leverage
	if resp != nil && resp.Leverage > 0 {
		applied = resp.Leverage
	}
	t.leverageCacheSet(symbol, applied)
	logger.Infof("  ✓ %s leverage changed to %dx", symbol, applied)
	return nil
}

// GetMarketPrice gets market price
func (t *FuturesTrader) GetMarketPrice(symbol string) (float64, error) {
	prices, err := t.client.NewListPricesService().Symbol(symbol).Do(context.Background())
	if err != nil {
		return 0, fmt.Errorf("failed to get price: %w", err)
	}

	if len(prices) == 0 {
		return 0, fmt.Errorf("price not found")
	}

	price, err := strconv.ParseFloat(prices[0].Price, 64)
	if err != nil {
		return 0, err
	}

	return price, nil
}

// CalculatePositionSize calculates position size
func (t *FuturesTrader) CalculatePositionSize(balance, riskPercent, price float64, leverage int) float64 {
	riskAmount := balance * (riskPercent / 100.0)
	positionValue := riskAmount * float64(leverage)
	quantity := positionValue / price
	return quantity
}

// defaultMinNotional is the conservative fallback used only when the
// symbol's MIN_NOTIONAL filter cannot be resolved.
func defaultMinNotional(symbol string) float64 {
	switch symbol {
	case "BTCUSDT", "ETHUSDT":
		return 100.0
	default:
		return 10.0
	}
}

// GetMinNotional returns the symbol's real MIN_NOTIONAL ("notional") filter
// from the 1h exchangeInfo cache (P2-T1), falling back to 100 USDT for
// BTCUSDT/ETHUSDT and 10 USDT otherwise.
func (t *FuturesTrader) GetMinNotional(symbol string) float64 {
	if r, err := t.symbolRulesFor(symbol); err == nil && r.hasNotional && r.minNotional > 0 {
		return r.minNotional
	}
	return defaultMinNotional(symbol)
}

// CheckMinNotional checks if order meets minimum notional value requirement
func (t *FuturesTrader) CheckMinNotional(symbol string, quantity float64) error {
	price, err := t.GetMarketPrice(symbol)
	if err != nil {
		return fmt.Errorf("failed to get market price: %w", err)
	}

	notionalValue := quantity * price
	minNotional := t.GetMinNotional(symbol)

	if notionalValue < minNotional {
		return fmt.Errorf(
			"order amount %.2f USDT is below minimum requirement %.2f USDT (quantity: %.4f, price: %.4f)",
			notionalValue, minNotional, quantity, price,
		)
	}

	return nil
}

// GetSymbolPrecision gets the quantity precision for a trading pair
// (from the 1h exchangeInfo cache).
func (t *FuturesTrader) GetSymbolPrecision(symbol string) (int, error) {
	r, err := t.symbolRulesFor(symbol)
	if err != nil {
		if strings.Contains(err.Error(), "failed to get trading rules") {
			return 0, err
		}
		logger.Infof("  ⚠ %s precision information not found, using default precision 3", symbol)
		return 3, nil // Default precision is 3
	}
	if !r.hasStep {
		logger.Infof("  ⚠ %s precision information not found, using default precision 3", symbol)
		return 3, nil
	}
	return r.qtyPrec, nil
}

// FormatQuantity floors quantity onto the symbol's exact LOT_SIZE step grid
// (P2-T1 / MF-34). It delegates to quantizeStepQuantity and fails closed when
// the symbol rules are unavailable instead of round-nearest "%.3f" fallbacks
// that could exceed the intended size or violate a non-decimal step.
func (t *FuturesTrader) FormatQuantity(symbol string, quantity float64) (string, error) {
	qtyStr, _, err := t.quantizeStepQuantity(symbol, quantity)
	if err != nil {
		return "", err
	}
	return qtyStr, nil
}

// GetSymbolPricePrecision gets the price precision for a trading pair
func (t *FuturesTrader) GetSymbolPricePrecision(symbol string) (int, error) {
	r, err := t.symbolRulesFor(symbol)
	if err != nil {
		if strings.Contains(err.Error(), "failed to get trading rules") {
			return 0, err
		}
		return 0, fmt.Errorf("price precision not found for symbol %s", symbol)
	}
	if !r.hasTick {
		// P42.4: an unknown symbol is an error, not a silent 2-decimal
		// default — callers that price protective orders must be able to
		// tell "precision 2" apart from "no information".
		return 0, fmt.Errorf("price precision not found for symbol %s", symbol)
	}
	return r.pricePrec, nil
}

// GetSymbolTickSize returns the symbol's PRICE_FILTER tick size and
// its decimal precision (P42.4). Any failure — transport error,
// unknown symbol, missing or unparsable filter — is an error.
func (t *FuturesTrader) GetSymbolTickSize(symbol string) (float64, int, error) {
	r, err := t.symbolRulesFor(symbol)
	if err != nil {
		if strings.Contains(err.Error(), "failed to get trading rules") {
			return 0, 0, err
		}
		return 0, 0, fmt.Errorf("tick size not found for symbol %s", symbol)
	}
	if r.priceTickErr != "" && !r.hasTick {
		return 0, 0, fmt.Errorf("%s for symbol %s", r.priceTickErr, symbol)
	}
	if !r.hasTick {
		return 0, 0, fmt.Errorf("tick size not found for symbol %s", symbol)
	}
	return r.tickSize, r.pricePrec, nil
}

// GetSymbolStepSize returns the symbol's LOT_SIZE stepSize (D-05).
// Any failure — transport error, unknown symbol, missing or unparsable
// filter — is an error so callers can fail closed rather than emitting
// off-step partial quantities.
func (t *FuturesTrader) GetSymbolStepSize(symbol string) (float64, error) {
	r, err := t.symbolRulesFor(symbol)
	if err != nil {
		if strings.Contains(err.Error(), "failed to get trading rules") {
			return 0, err
		}
		return 0, fmt.Errorf("step size not found for symbol %s", symbol)
	}
	if r.stepErr != "" && !r.hasStep {
		return 0, fmt.Errorf("%s for symbol %s", r.stepErr, symbol)
	}
	if !r.hasStep {
		return 0, fmt.Errorf("step size not found for symbol %s", symbol)
	}
	return r.stepSize, nil
}

// FormatPrice formats price to correct precision
func (t *FuturesTrader) FormatPrice(symbol string, price float64) (string, error) {
	precision, err := t.GetSymbolPricePrecision(symbol)
	if err != nil {
		// If retrieval fails, use default format
		return fmt.Sprintf("%.2f", price), nil
	}

	format := fmt.Sprintf("%%.%df", precision)
	return fmt.Sprintf(format, price), nil
}
