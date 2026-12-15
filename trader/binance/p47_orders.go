package binance

import (
	"context"
	"errors"
	"fmt"
	"math"
	"nofx/logger"
	"nofx/trader/types"
	"strconv"
	"strings"

	"github.com/adshao/go-binance/v2/common"
	"github.com/adshao/go-binance/v2/futures"
)

// IsPostOnlyRejectError reports whether err is a Binance Post-Only (GTX)
// would-cross rejection (API error -5022 or equivalent post-only rejection text).
func IsPostOnlyRejectError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, types.ErrPostOnlyRejected) {
		return true
	}
	var apiErr *common.APIError
	if errors.As(err, &apiErr) && apiErr.Code == -5022 {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "-5022") ||
		strings.Contains(msg, "post only order will be rejected") ||
		(strings.Contains(msg, "post-only") && strings.Contains(msg, "reject")) ||
		(strings.Contains(msg, "post only") && strings.Contains(msg, "taker"))
}

// IsDeterministicEntryRejectError reports whether err is a known deterministic
// business/validation rejection from Binance (or pre-submit local validation)
// where the exchange definitely rejected the order rather than an ambiguous
// transport/timeout error (-1007, context deadline, EOF, 5xx) where the order
// may have been accepted and must be reconciled via OrigClientOrderID.
func IsDeterministicEntryRejectError(err error) bool {
	if err == nil {
		return false
	}
	if IsPostOnlyRejectError(err) {
		return true
	}
	var apiErr *common.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case -2019, -4164, -1111, -2021, -5022, -4014, -4003, -1102, -1121, -2010, -4131:
			return true
		case -1007, -1001, -1008, -1000:
			return false
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "-2019") ||
		strings.Contains(msg, "margin is insufficient") ||
		strings.Contains(msg, "-4164") ||
		strings.Contains(msg, "notional must be no smaller") ||
		strings.Contains(msg, "below minimum") ||
		strings.Contains(msg, "-1111") ||
		strings.Contains(msg, "precision is over the maximum") ||
		strings.Contains(msg, "rounded to 0") ||
		strings.Contains(msg, "-2021") ||
		strings.Contains(msg, "order would immediately trigger")
}

// isImmediatePostOnlyExpire reports whether a GTX response status indicates the
// order was immediately expired/rejected by the matching engine without filling.
func isImmediatePostOnlyExpire(status string, executedQty float64) bool {
	if executedQty > 0 {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "EXPIRED", "EXPIRED_IN_MATCH", "REJECTED", "CANCELED":
		return true
	default:
		return false
	}
}

// quantizeStepQuantity floors quantity onto the symbol's LOT_SIZE step grid so
// a limit/algo order never rounds above the target size or fails -1111 precision.
func (t *FuturesTrader) quantizeStepQuantity(symbol string, quantity float64) (string, float64, error) {
	if quantity <= 0 {
		return "", 0, fmt.Errorf("quantity must be positive (got %.8f)", quantity)
	}
	if step, err := t.GetSymbolStepSize(symbol); err == nil && step > 0 {
		steps := math.Floor((quantity + 1e-12) / step)
		q := steps * step
		if q <= 0 {
			return "", 0, fmt.Errorf("position size %.8f below symbol %s stepSize %.8f", quantity, symbol, step)
		}
		stepStr := strconv.FormatFloat(step, 'f', -1, 64)
		prec := calculatePrecision(stepStr)
		formatted := strconv.FormatFloat(q, 'f', prec, 64)
		parsed, perr := strconv.ParseFloat(formatted, 64)
		if perr != nil || parsed <= 0 {
			return "", 0, fmt.Errorf("invalid quantized quantity %q for %s", formatted, symbol)
		}
		return formatted, parsed, nil
	}
	qtyStr, err := t.FormatQuantity(symbol, quantity)
	if err != nil {
		return "", 0, err
	}
	qtyFloat, perr := strconv.ParseFloat(qtyStr, 64)
	if perr != nil || qtyFloat <= 0 {
		return "", 0, fmt.Errorf("position size too small, rounded to 0 (original: %.8f -> formatted: %s)", quantity, qtyStr)
	}
	return qtyStr, qtyFloat, nil
}

// quantizeLimitPrice formats a limit order price onto the symbol's PRICE_FILTER tick grid.
func (t *FuturesTrader) quantizeLimitPrice(symbol string, price float64) (string, float64, error) {
	if price <= 0 {
		return "", 0, fmt.Errorf("limit price must be positive (got %.8f)", price)
	}
	tick, prec, err := triggerTickSize(t, symbol)
	if err != nil {
		return "", 0, fmt.Errorf("failed to resolve tick size for %s: %w", symbol, err)
	}
	formatted := quantizeTriggerPrice(price, tick, prec)
	parsed, perr := strconv.ParseFloat(formatted, 64)
	if formatted == "" || perr != nil || parsed <= 0 {
		return "", 0, fmt.Errorf("invalid quantized price %q for %s (raw %.8f)", formatted, symbol, price)
	}
	return formatted, parsed, nil
}

// PlacePostOnlyOrder submits a Binance USD-M Futures Post-Only (GTX) limit entry
// order in Hedge Mode. It never falls back to market/GTC and wraps -5022 or
// immediate GTX expiry in types.ErrPostOnlyRejected.
func (t *FuturesTrader) PlacePostOnlyOrder(symbol, side, positionSide string, price, quantity float64, leverage int) (*types.PostOnlyOrderResult, error) {
	return t.PlacePostOnlyOrderWithClientID(symbol, side, positionSide, price, quantity, leverage, "")
}

// PlacePostOnlyOrderWithClientID submits a Post-Only (GTX) limit entry order
// with a caller-supplied deterministic clientOrderId (falling back to
// getBrOrderID() only when clientID is empty).
func (t *FuturesTrader) PlacePostOnlyOrderWithClientID(symbol, side, positionSide string, price, quantity float64, leverage int, clientID string) (*types.PostOnlyOrderResult, error) {
	if leverage > 0 {
		if err := t.SetLeverage(symbol, leverage); err != nil {
			return nil, err
		}
	}

	priceStr, priceFloat, err := t.quantizeLimitPrice(symbol, price)
	if err != nil {
		return nil, err
	}
	qtyStr, qtyFloat, err := t.quantizeStepQuantity(symbol, quantity)
	if err != nil {
		return nil, err
	}
	if qtyFloat*priceFloat < t.GetMinNotional(symbol) {
		return nil, fmt.Errorf("post-only order notional %.2f USDT below minimum %.2f USDT (%s qty=%s price=%s)",
			qtyFloat*priceFloat, t.GetMinNotional(symbol), symbol, qtyStr, priceStr)
	}

	var fSide futures.SideType
	switch strings.ToUpper(strings.TrimSpace(side)) {
	case "BUY":
		fSide = futures.SideTypeBuy
	case "SELL":
		fSide = futures.SideTypeSell
	default:
		return nil, fmt.Errorf("invalid post-only order side %q", side)
	}

	var fPosSide futures.PositionSideType
	switch strings.ToUpper(strings.TrimSpace(positionSide)) {
	case "LONG":
		fPosSide = futures.PositionSideTypeLong
	case "SHORT":
		fPosSide = futures.PositionSideTypeShort
	default:
		return nil, fmt.Errorf("invalid post-only positionSide %q", positionSide)
	}

	effectiveClientID := resolveEntryClientOrderID(clientID)
	order, err := t.client.NewCreateOrderService().
		Symbol(symbol).
		Side(fSide).
		PositionSide(fPosSide).
		Type(futures.OrderTypeLimit).
		TimeInForce(futures.TimeInForceTypeGTX).
		Quantity(qtyStr).
		Price(priceStr).
		NewOrderResponseType(futures.NewOrderRespTypeRESULT).
		NewClientOrderID(effectiveClientID).
		Do(context.Background())
	if err != nil {
		if IsPostOnlyRejectError(err) {
			return nil, fmt.Errorf("%w: %v", types.ErrPostOnlyRejected, err)
		}
		return nil, fmt.Errorf("failed to place post-only order for %s: %w", symbol, err)
	}

	t.InvalidatePositionCache()
	t.InvalidateBalanceCache()

	execQty, _ := strconv.ParseFloat(order.ExecutedQuantity, 64)
	avgPrice, _ := strconv.ParseFloat(order.AvgPrice, 64)
	status := string(order.Status)

	if isImmediatePostOnlyExpire(status, execQty) {
		return nil, fmt.Errorf("%w: status=%s orderId=%d", types.ErrPostOnlyRejected, status, order.OrderID)
	}

	logger.Infof("✓ [P47 Maker] Placed GTX limit order: %s %s (%s) qty=%s @ %s -> orderId=%d status=%s",
		symbol, side, positionSide, qtyStr, priceStr, order.OrderID, status)

	return &types.PostOnlyOrderResult{
		OrderID:      fmt.Sprintf("%d", order.OrderID),
		Symbol:       order.Symbol,
		Side:         string(order.Side),
		PositionSide: string(order.PositionSide),
		Price:        priceFloat,
		Quantity:     qtyFloat,
		ExecutedQty:  execQty,
		AvgPrice:     avgPrice,
		Status:       status,
	}, nil
}

// SetSizedStopLoss places a Binance Algo STOP_MARKET order explicitly sized to
// quantity (rather than ClosePosition(true)) in Hedge Mode and returns the
// created AlgoId as a string. Note: in Hedge Mode (PositionSide LONG/SHORT),
// Binance Algo STOP_MARKET must NOT set ReduceOnly(true) alongside PositionSide.
func (t *FuturesTrader) SetSizedStopLoss(symbol, positionSide string, quantity, stopPrice float64) (string, error) {
	qtyStr, qtyFloat, err := t.quantizeStepQuantity(symbol, quantity)
	if err != nil {
		return "", fmt.Errorf("failed to format sized stop-loss quantity for %s: %w", symbol, err)
	}

	var side futures.SideType
	var posSide futures.PositionSideType
	if strings.EqualFold(positionSide, "LONG") {
		side = futures.SideTypeSell
		posSide = futures.PositionSideTypeLong
	} else {
		side = futures.SideTypeBuy
		posSide = futures.PositionSideTypeShort
	}

	triggerStr := t.formatTriggerPrice(symbol, stopPrice)
	resp, err := t.client.NewCreateAlgoOrderService().
		Symbol(symbol).
		Side(side).
		PositionSide(posSide).
		Type(futures.AlgoOrderTypeStopMarket).
		Quantity(qtyStr).
		TriggerPrice(triggerStr).
		WorkingType(futures.WorkingTypeContractPrice).
		ClientAlgoId(getBrOrderID()).
		Do(context.Background())
	if err != nil {
		return "", fmt.Errorf("failed to set sized stop-loss for %s (%s qty=%.8f @ %s): %w",
			symbol, positionSide, qtyFloat, triggerStr, err)
	}

	algoID := fmt.Sprintf("%d", resp.AlgoId)
	logger.Infof("  ✓ [P47 Exit] Sized stop-loss set (AlgoId=%s): %s %s qty=%s trigger=%s",
		algoID, symbol, positionSide, qtyStr, triggerStr)
	return algoID, nil
}
