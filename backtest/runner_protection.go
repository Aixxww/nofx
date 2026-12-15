package backtest

import (
	"fmt"
	"sort"
)

// Close reasons recorded on position-closing TradeEvents (P27).
const (
	CloseReasonDecision      = "decision_close"
	CloseReasonStopLoss      = "stop_loss"
	CloseReasonTakeProfit    = "take_profit"
	CloseReasonLiquidation   = "liquidation"
	CloseReasonGridLevelFill = "grid_level_fill"
	CloseReasonGridStopLoss  = "grid_stop_loss"
	CloseReasonGridEmergency = "grid_emergency_exit"
)

// checkProtectionTriggers evaluates the resting stop-loss / take-profit
// orders (registered by open decisions, see account.SetProtection) against
// the bar that closes at ts, for every position opened in an earlier step.
//
// Timing model: a decision made at bar i fills at bar i+1's open (default
// fill policy), so a position is first evaluated against bar i+1 — the
// first bar it was actually live for. Evaluation runs BEFORE the step's
// decision context is built, so the LLM sees the post-trigger account
// state, exactly as a live trader would at bar close.
//
// Trigger conventions (documented, deterministic):
//   - Long: SL triggers when bar.Low <= SL; TP when bar.High >= TP.
//     Short is the mirror image.
//   - If one bar's range covers BOTH the SL and the TP, the stop-loss
//     wins (conservative: assume the adverse extreme was visited first).
//   - Gap rule: if the bar OPENS beyond the trigger, the fill is the
//     open price (the trigger price was never tradable that bar);
//     otherwise the fill is the trigger price itself.
//   - The fill then goes through account.Close, which applies the run's
//     configured slippage on top, like every other close in this engine.
func (r *Runner) checkProtectionTriggers(ts int64, cycle int) ([]TradeEvent, []string, error) {
	positions := append([]*position(nil), r.account.Positions()...)
	sort.Slice(positions, func(i, j int) bool {
		if positions[i].Symbol == positions[j].Symbol {
			return positions[i].Side < positions[j].Side
		}
		return positions[i].Symbol < positions[j].Symbol
	})

	events := make([]TradeEvent, 0)
	logs := make([]string, 0)

	for _, pos := range positions {
		if pos.Quantity <= epsilon {
			continue
		}
		bar, _ := r.feed.decisionBarSnapshot(pos.Symbol, ts)
		if bar == nil {
			continue
		}
		// If intrabar liquidation is also reached on this bar and lies at or
		// closer to EntryPrice than StopLoss (or bar.Open gapped past
		// LiquidationPrice), liquidation fires first — yield to checkLiquidation.
		if liquidationPreemptsProtection(pos, bar, bar.Close) {
			continue
		}
		if pos.StopLoss <= 0 && pos.TakeProfit <= 0 {
			continue
		}

		reason, trigger, fill := protectionTrigger(pos.Side, pos.StopLoss, pos.TakeProfit, bar.Open, bar.High, bar.Low)
		if reason == "" {
			continue
		}

		qty := pos.Quantity
		lev := pos.Leverage
		realized, fee, execPrice, err := r.account.Close(pos.Symbol, pos.Side, qty, fill)
		if err != nil {
			return nil, nil, fmt.Errorf("protection close %s %s: %w", pos.Symbol, pos.Side, err)
		}

		action := "close_long"
		slippage := fill - execPrice
		if pos.Side == "short" {
			action = "close_short"
			slippage = execPrice - fill
		}

		note := fmt.Sprintf("%s triggered @ %.4f (bar %.4f-%.4f)", reasonLabel(reason), trigger, bar.Low, bar.High)
		if fill != trigger {
			note = fmt.Sprintf("%s gapped through: filled @ open %.4f (trigger %.4f, bar %.4f-%.4f)", reasonLabel(reason), bar.Open, trigger, bar.Low, bar.High)
		}

		events = append(events, TradeEvent{
			Timestamp:     ts,
			Symbol:        pos.Symbol,
			Action:        action,
			Side:          pos.Side,
			Quantity:      qty,
			Price:         execPrice,
			Fee:           fee,
			Slippage:      slippage,
			OrderValue:    execPrice * qty,
			RealizedPnL:   realized - fee,
			Leverage:      lev,
			Cycle:         cycle,
			PositionAfter: 0,
			CloseReason:   reason,
			Note:          note,
		})
		logs = append(logs, fmt.Sprintf("🛡 %s %s: %s", pos.Symbol, pos.Side, note))
	}

	return events, logs, nil
}

// protectionTrigger decides whether a resting SL/TP pair fires on one bar
// and at what price. Returns ("", 0, 0) when neither triggers. SL wins
// ties (both extremes inside the bar's range).
func protectionTrigger(side string, stopLoss, takeProfit, open, high, low float64) (reason string, trigger, fill float64) {
	if side == "long" {
		slHit := stopLoss > 0 && low <= stopLoss
		tpHit := takeProfit > 0 && high >= takeProfit
		switch {
		case slHit:
			fill = stopLoss
			if open < stopLoss {
				fill = open // gapped through the stop
			}
			return CloseReasonStopLoss, stopLoss, fill
		case tpHit:
			fill = takeProfit
			if open > takeProfit {
				fill = open // gapped through the target
			}
			return CloseReasonTakeProfit, takeProfit, fill
		}
		return "", 0, 0
	}

	// short
	slHit := stopLoss > 0 && high >= stopLoss
	tpHit := takeProfit > 0 && low <= takeProfit
	switch {
	case slHit:
		fill = stopLoss
		if open > stopLoss {
			fill = open
		}
		return CloseReasonStopLoss, stopLoss, fill
	case tpHit:
		fill = takeProfit
		if open < takeProfit {
			fill = open
		}
		return CloseReasonTakeProfit, takeProfit, fill
	}
	return "", 0, 0
}

func reasonLabel(reason string) string {
	switch reason {
	case CloseReasonStopLoss:
		return "stop loss"
	case CloseReasonTakeProfit:
		return "take profit"
	default:
		return reason
	}
}
