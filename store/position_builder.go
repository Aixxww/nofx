package store

import (
	"fmt"
	"math"
	"nofx/logger"
	"strings"
	"time"
)

// PositionBuilder handles position creation and updates with support for:
// - Position averaging (merging multiple opens)
// - Partial closes (reducing quantity)
// - FIFO matching
// - Time-ordered processing
type PositionBuilder struct {
	positionStore *PositionStore
	// liveLeverage optionally resolves the exchange's current leverage
	// for a symbol (P2-T3): the fallback when the opening order is not a
	// registered system order carrying its configured leverage. Returns
	// 0 when unknown.
	liveLeverage func(symbol string) int
}

// SetLiveLeverageResolver installs the live symbol-leverage fallback used
// when a synced open is not in the system-order registry (P2-T3).
func (pb *PositionBuilder) SetLiveLeverageResolver(fn func(symbol string) int) {
	pb.liveLeverage = fn
}

// resolveLeverage returns the real leverage for an opening fill: the
// configured leverage recorded with the system order, else the live
// exchange leverage for the symbol, else 0 (unknown — never a fabricated
// 1x, which would mislabel unlevered PnL% as ROE).
func (pb *PositionBuilder) resolveLeverage(traderID, symbol, orderID string) int {
	if lev, err := pb.positionStore.SystemOrderLeverage(traderID, orderID); err != nil {
		logger.Infof("  ⚠️  Failed to read system order leverage for %s: %v", orderID, err)
	} else if lev > 0 {
		return lev
	}
	if pb.liveLeverage != nil {
		if lev := pb.liveLeverage(symbol); lev > 0 {
			return lev
		}
	}
	return 0
}

// NewPositionBuilder creates a new PositionBuilder
func NewPositionBuilder(positionStore *PositionStore) *PositionBuilder {
	return &PositionBuilder{
		positionStore: positionStore,
	}
}

// ProcessTrade processes a single trade and updates position accordingly
// tradeTimeMs is Unix milliseconds UTC
func (pb *PositionBuilder) ProcessTrade(
	traderID, exchangeID, exchangeType, symbol, side, action string,
	quantity, price, fee, realizedPnL float64,
	tradeTimeMs int64,
	orderID string,
) error {
	if strings.HasPrefix(action, "open_") {
		return pb.handleOpen(traderID, exchangeID, exchangeType, symbol, side, quantity, price, fee, tradeTimeMs, orderID)
	} else if strings.HasPrefix(action, "close_") {
		return pb.handleClose(traderID, exchangeID, exchangeType, symbol, side, quantity, price, fee, realizedPnL, tradeTimeMs, orderID)
	}
	return nil
}

// handleOpen handles opening positions (create new or average into existing)
// tradeTimeMs is Unix milliseconds UTC
func (pb *PositionBuilder) handleOpen(
	traderID, exchangeID, exchangeType, symbol, side string,
	quantity, price, fee float64,
	tradeTimeMs int64,
	orderID string,
) error {
	// Get existing OPEN position for (symbol, side)
	existing, err := pb.positionStore.GetOpenPositionBySymbol(traderID, symbol, side)
	if err != nil {
		return fmt.Errorf("failed to get open position: %w", err)
	}

	nowMs := time.Now().UTC().UnixMilli()
	if existing == nil {
		// P42.3: a synced open whose exchange order ID is in the
		// system-order registry is a system position, not an adopted
		// manual one. The prompt track record and the system stats
		// filter on source <> 'sync'; hardcoding "sync" here made
		// them permanently empty (every CEX position arrives through
		// sync, because the placement path defers recording to
		// OrderSync).
		source := "sync"
		if isSystem, err := pb.positionStore.IsSystemOrder(traderID, orderID); err != nil {
			logger.Infof("  ⚠️  Failed to classify position source for order %s: %v (defaulting to sync)", orderID, err)
		} else if isSystem {
			source = "system"
		}
		// Create new position
		position := &TraderPosition{
			TraderID:           traderID,
			ExchangeID:         exchangeID,
			ExchangeType:       exchangeType,
			ExchangePositionID: fmt.Sprintf("sync_%s_%s_%d", symbol, side, tradeTimeMs),
			Symbol:             symbol,
			Side:               side,
			Quantity:           quantity,
			EntryPrice:         price,
			EntryOrderID:       orderID,
			EntryTime:          tradeTimeMs,
			Leverage:           pb.resolveLeverage(traderID, symbol, orderID),
			Status:             "OPEN",
			Source:             source,
			Fee:                fee,
			CreatedAt:          nowMs,
			UpdatedAt:          nowMs,
		}
		return pb.positionStore.CreateOpenPosition(position)
	}

	// Merge: Calculate weighted average entry price and update position
	logger.Infof("  📊 Averaging position: %s %s %.6f @ %.2f + %.6f @ %.2f",
		symbol, side, existing.Quantity, existing.EntryPrice, quantity, price)

	// Also update exchange_id and exchange_type if they were empty
	if existing.ExchangeID == "" || existing.ExchangeType == "" {
		if err := pb.positionStore.UpdatePositionExchangeInfo(existing.ID, exchangeID, exchangeType); err != nil {
			logger.Infof("  ⚠️  Failed to update exchange info: %v", err)
		}
	}

	// P2-T3: heal an unknown (0) or legacy fabricated 1x leverage once a
	// real leverage becomes resolvable from an averaging fill.
	if existing.Leverage <= 1 {
		if lev := pb.resolveLeverage(traderID, symbol, orderID); lev > 1 || (lev == 1 && existing.Leverage == 0) {
			if err := pb.positionStore.SetPositionLeverage(existing.ID, lev); err != nil {
				logger.Infof("  ⚠️  Failed to update position leverage: %v", err)
			}
		}
	}

	return pb.positionStore.UpdatePositionQuantityAndPrice(existing.ID, quantity, price, fee)
}

// handleClose handles closing positions (partial or full)
// tradeTimeMs is Unix milliseconds UTC
func (pb *PositionBuilder) handleClose(
	traderID, exchangeID, exchangeType, symbol, side string,
	quantity, price, fee, realizedPnL float64,
	tradeTimeMs int64,
	orderID string,
) error {
	// Get OPEN position
	position, err := pb.positionStore.GetOpenPositionBySymbol(traderID, symbol, side)
	if err != nil {
		return fmt.Errorf("failed to get open position: %w", err)
	}

	if position == nil {
		// The reconciler may have force-closed the row before this fill
		// synced (stop fill lagging the live-position check). Amend that
		// row so the realized PnL is not lost.
		if amended, err := pb.positionStore.AmendReconcileClosedClose(traderID, symbol, side, quantity, price, fee, realizedPnL, tradeTimeMs, orderID); err != nil {
			return fmt.Errorf("failed to amend reconcile-closed position: %w", err)
		} else if amended {
			return nil
		}
		logger.Infof("  ⚠️  No matching open position for %s %s (orderID: %s), skipping", symbol, side, orderID)
		return nil
	}

	const QUANTITY_TOLERANCE = 0.0001

	// Calculate realized PnL if not provided (some exchanges like Lighter don't return it)
	if realizedPnL == 0 && position.EntryPrice > 0 {
		if side == "LONG" {
			realizedPnL = (price - position.EntryPrice) * quantity
		} else {
			realizedPnL = (position.EntryPrice - price) * quantity
		}
		// Round to 2 decimal places
		realizedPnL = math.Round(realizedPnL*100) / 100
	}

	if quantity < position.Quantity-QUANTITY_TOLERANCE {
		// Partial close: reduce quantity and update weighted average exit price
		logger.Infof("  📉 Partial close: %s %s %.6f → %.6f (closed %.6f @ %.2f, PnL: %.2f)",
			symbol, side, position.Quantity, position.Quantity-quantity, quantity, price, realizedPnL)
		return pb.positionStore.ReducePositionQuantity(position.ID, quantity, price, fee, realizedPnL)
	} else {
		// Full close (or close with tolerance): mark as CLOSED
		closeQty := quantity
		if quantity > position.Quantity {
			logger.Infof("  ⚠️  Over-close detected: %s %s trying to close %.6f but only %.6f open, closing full position",
				symbol, side, quantity, position.Quantity)
			closeQty = position.Quantity
		}

		// Calculate final weighted average exit price
		// Include previously accumulated partial close prices + this final close
		closedBefore := position.EntryQuantity - position.Quantity
		totalClosed := closedBefore + closeQty
		var finalExitPrice float64
		if totalClosed > 0 {
			finalExitPrice = (position.ExitPrice*closedBefore + price*closeQty) / totalClosed
			// Use adaptive precision based on price magnitude (for meme coins with very small prices)
			finalExitPrice = adaptivePriceRound(finalExitPrice, position.ExitPrice, price, position.EntryPrice)
		} else {
			finalExitPrice = price
		}

		// Calculate total PnL (existing + new)
		totalPnL := position.RealizedPnL + realizedPnL

		// Calculate total fee (existing + new)
		totalFee := position.Fee + fee

		logger.Infof("  ✅ Full close: %s %s %.6f @ %.2f (avg exit: %.2f, entry: %.2f, PnL: %.2f)",
			symbol, side, closeQty, price, finalExitPrice, position.EntryPrice, totalPnL)

		return pb.positionStore.ClosePositionFully(
			position.ID,
			finalExitPrice,
			orderID,
			tradeTimeMs,
			totalPnL,
			totalFee,
			"sync",
		)
	}
}

// quantitiesMatch checks if two quantities are close enough (within tolerance)
func quantitiesMatch(a, b float64) bool {
	const QUANTITY_TOLERANCE = 0.0001
	return math.Abs(a-b) < QUANTITY_TOLERANCE
}
