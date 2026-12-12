package trader

import (
	"errors"
	"fmt"
	"strings"
)

// minRemainingStopRatio is the minimum fraction of the decision-time stop
// distance (RefPrice to StopLoss) that must remain at execution time when
// the price-drift guard is enabled (P46 F-07). If an adverse move shrinks
// live stop distance below half the planned stop distance, executing at full
// pre-crash notional would both enter right against StopLoss and destroy the
// 1R denominator that the P44 profit protector and stagnation guard anchor to
// EntryPrice - StopLoss.
const minRemainingStopRatio = 0.50

// PriceDriftBlockedError signals that an open order was intentionally
// skipped because live market price drifted too far during LLM inference
// (P46-1). auto_trader_loop classifies it as Blocked (amber), not a fault.
type PriceDriftBlockedError struct {
	Reason string
}

func (e *PriceDriftBlockedError) Error() string {
	return e.Reason
}

// IsPriceDriftBlocked reports whether err is a P46-1 price-drift block.
func IsPriceDriftBlocked(err error) bool {
	var target *PriceDriftBlockedError
	return errors.As(err, &target)
}

type priceDriftParams struct {
	MaxDriftATR        float64 // 0 = disabled (favorable stale-chase cap)
	MaxAdverseDriftATR float64 // 0 = disabled (§5.2 G-S5 symmetric adverse latency drift cap, e.g. 0.25 ATR)
	MinLiveRR          float64 // 0 = disabled
}

type priceDriftEval struct {
	Action     string  // "open_long" | "open_short"
	Symbol     string
	RefPrice   float64 // price at decision/validation time
	LivePrice  float64 // fresh market price right before order placement
	ATR14      float64 // primary-timeframe ATR14 at decision time
	StopLoss   float64
	TakeProfit float64
}

func (at *AutoTrader) priceDriftConfig() priceDriftParams {
	at.configMu.RLock()
	defer at.configMu.RUnlock()
	if at.config.StrategyConfig == nil {
		return priceDriftParams{}
	}
	rc := at.config.StrategyConfig.RiskControl
	return priceDriftParams{
		MaxDriftATR:        rc.PriceDriftMaxATR,
		MaxAdverseDriftATR: rc.PriceDriftMaxAdverseATR,
		MinLiveRR:          rc.PriceDriftMinRR,
	}
}

// evaluatePriceDrift checks whether execution latency eroded the entry
// geometry between LLM decision time and live order placement (P46-1, F-07).
//
// When either threshold (MaxDriftATR > 0 or MinLiveRR > 0) is enabled:
//  1. Fail-closed verification: blocks if RefPrice <= 0, ATR14 <= 0,
//     LivePrice <= 0, or StopLoss geometry is missing/invalid.
//  2. Adverse stop-collapse guard: blocks when live stop distance has shrunk
//     below minRemainingStopRatio (50%) of the decision-time stop distance,
//     preventing knife-catching near StopLoss and 1R collapse.
//  3. MaxDriftATR (when > 0): blocks when live price moved FAVORABLY away from
//     RefPrice by more than MaxDriftATR * ATR14 (chasing a stale move).
//  4. MinLiveRR (when > 0): recomputes reward/risk at LivePrice and blocks if
//     it degraded below MinLiveRR.
func evaluatePriceDrift(ev priceDriftEval, cfg priceDriftParams) (bool, string) {
	if cfg.MaxDriftATR <= 0 && cfg.MaxAdverseDriftATR <= 0 && cfg.MinLiveRR <= 0 {
		return false, ""
	}
	isLong := strings.EqualFold(ev.Action, "open_long")
	isShort := strings.EqualFold(ev.Action, "open_short")
	if !isLong && !isShort {
		return false, ""
	}

	// 1. Fail-closed when verification inputs are missing (F-07).
	if ev.RefPrice <= 0 || ev.ATR14 <= 0 {
		return true, fmt.Sprintf(
			"price drift guard: %s %s missing decision reference inputs (ref=%.6g, atr14=%.6g) — blocking open (fail-closed)",
			ev.Symbol, ev.Action, ev.RefPrice, ev.ATR14,
		)
	}
	if ev.LivePrice <= 0 {
		return true, fmt.Sprintf(
			"price drift guard: %s %s missing live market price (%.6g) — blocking open (fail-closed)",
			ev.Symbol, ev.Action, ev.LivePrice,
		)
	}
	if ev.StopLoss <= 0 {
		return true, fmt.Sprintf(
			"price drift guard: %s %s missing stop loss (%.6g) — blocking open (fail-closed)",
			ev.Symbol, ev.Action, ev.StopLoss,
		)
	}

	// 2. Adverse drift protection: preserve at least half of decision-time 1R (F-07).
	var refStopDist, liveStopDist float64
	if isLong {
		refStopDist = ev.RefPrice - ev.StopLoss
		liveStopDist = ev.LivePrice - ev.StopLoss
	} else {
		refStopDist = ev.StopLoss - ev.RefPrice
		liveStopDist = ev.StopLoss - ev.LivePrice
	}
	if refStopDist <= 0 {
		return true, fmt.Sprintf(
			"price drift guard: %s %s invalid decision stop geometry (ref %.6g vs SL %.6g) — blocking open (fail-closed)",
			ev.Symbol, ev.Action, ev.RefPrice, ev.StopLoss,
		)
	}
	if liveStopDist < minRemainingStopRatio*refStopDist {
		return true, fmt.Sprintf(
			"price drift guard: %s %s adverse drift collapsed stop distance to %.4g (%.0f%% of planned %.4g, below %.0f%% floor; ref %.6g -> live %.6g, SL %.6g) — skipping collapsed-R entry",
			ev.Symbol, ev.Action, liveStopDist, (liveStopDist/refStopDist)*100, refStopDist, minRemainingStopRatio*100, ev.RefPrice, ev.LivePrice, ev.StopLoss,
		)
	}

	// 3. Favorable drift cap (stale-chase protection).
	if cfg.MaxDriftATR > 0 {
		var favorableDrift float64
		if isLong {
			favorableDrift = ev.LivePrice - ev.RefPrice
		} else {
			favorableDrift = ev.RefPrice - ev.LivePrice
		}
		driftATR := favorableDrift / ev.ATR14
		if driftATR > cfg.MaxDriftATR {
			return true, fmt.Sprintf(
				"price drift guard: %s %s drifted %+.2f ATR (ref %.6g -> live %.6g, ATR14 %.6g) > max %.2f ATR — skipping stale chase",
				ev.Symbol, ev.Action, driftATR, ev.RefPrice, ev.LivePrice, ev.ATR14, cfg.MaxDriftATR,
			)
		}
	}

	// 3b. Symmetric adverse drift cap (§5.2 G-S5: blocks fills worse than
	// MaxAdverseDriftATR * ATR14 toward stop from EntryRefPrice on non-maker opens).
	if cfg.MaxAdverseDriftATR > 0 {
		var adverseDrift float64
		if isLong {
			adverseDrift = ev.RefPrice - ev.LivePrice
		} else {
			adverseDrift = ev.LivePrice - ev.RefPrice
		}
		adverseATR := adverseDrift / ev.ATR14
		if adverseATR > cfg.MaxAdverseDriftATR {
			return true, fmt.Sprintf(
				"price drift guard: %s %s moved adversely by %.2f ATR toward stop (ref %.6g -> live %.6g, ATR14 %.6g) > max adverse %.2f ATR — skipping adverse latency drift (G-S5)",
				ev.Symbol, ev.Action, adverseATR, ev.RefPrice, ev.LivePrice, ev.ATR14, cfg.MaxAdverseDriftATR,
			)
		}
	}

	// 4. Live R:R floor.
	if cfg.MinLiveRR > 0 {
		if ev.TakeProfit <= 0 {
			return true, fmt.Sprintf(
				"price drift guard: %s %s missing take profit (%.6g) for live R:R check — blocking open (fail-closed)",
				ev.Symbol, ev.Action, ev.TakeProfit,
			)
		}
		var risk, reward float64
		if isLong {
			risk = ev.LivePrice - ev.StopLoss
			reward = ev.TakeProfit - ev.LivePrice
		} else {
			risk = ev.StopLoss - ev.LivePrice
			reward = ev.LivePrice - ev.TakeProfit
		}
		if risk <= 0 || reward <= 0 {
			return true, fmt.Sprintf(
				"price drift guard: %s %s live price %.6g invalidated SL %.6g / TP %.6g geometry",
				ev.Symbol, ev.Action, ev.LivePrice, ev.StopLoss, ev.TakeProfit,
			)
		}
		liveRR := reward / risk
		if liveRR < cfg.MinLiveRR {
			return true, fmt.Sprintf(
				"price drift guard: %s %s live R:R %.2f (at %.6g) degraded below min %.2f",
				ev.Symbol, ev.Action, liveRR, ev.LivePrice, cfg.MinLiveRR,
			)
		}
	}

	return false, ""
}
