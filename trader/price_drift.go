package trader

import (
	"errors"
	"fmt"
	"strings"
)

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
	MaxDriftATR float64 // 0 = disabled
	MinLiveRR   float64 // 0 = disabled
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
		MaxDriftATR: rc.PriceDriftMaxATR,
		MinLiveRR:   rc.PriceDriftMinRR,
	}
}

// evaluatePriceDrift checks whether execution latency eroded the entry
// geometry between LLM decision time and live order placement (P46-1).
//
// Two independent opt-in checks:
//  1. MaxDriftATR: blocks when live price moved FAVORABLY away from
//     RefPrice by more than MaxDriftATR * ATR14 (chasing a move that
//     already happened during inference). Adverse pullbacks toward the
//     stop (still above stop) are NOT blocked by drift alone — MinLiveRR
//     and validateProtectionPrices govern those.
//  2. MinLiveRR: recomputes reward/risk at LivePrice and blocks if it
//     degraded below MinLiveRR.
func evaluatePriceDrift(ev priceDriftEval, cfg priceDriftParams) (bool, string) {
	if cfg.MaxDriftATR <= 0 && cfg.MinLiveRR <= 0 {
		return false, ""
	}
	if ev.LivePrice <= 0 {
		return false, ""
	}
	isLong := strings.EqualFold(ev.Action, "open_long")
	isShort := strings.EqualFold(ev.Action, "open_short")
	if !isLong && !isShort {
		return false, ""
	}

	if cfg.MaxDriftATR > 0 && ev.RefPrice > 0 && ev.ATR14 > 0 {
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

	if cfg.MinLiveRR > 0 && ev.StopLoss > 0 && ev.TakeProfit > 0 {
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
