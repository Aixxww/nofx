package trader

import (
	"fmt"
	"math"
	"strings"
	"time"

	"nofx/logger"
	"nofx/market"
	"nofx/store"
)

// P44 profit protector. The 2026-12-09 full-chain review (15 system
// trades, net -5.78R) found the dominant leak was profit giveback:
// six P43.1 losers peaked at a combined +3.28R and closed at -3.74R
// because exits were a fixed entry-time SL/TP plus the LLM's
// discretionary closes. The pre-existing drawdown monitor could not
// help: it arms only after a +5% PRICE move, and all 15 trades
// peaked between +0.06% and +4.22% price — it has literally never
// fired. AiT's protector (trader/auto_trader_risk.go in the AiT
// repo) solves the same problem with staged take-profits, a
// breakeven stop rebuild and giveback closes; P44 ports that
// MECHANISM but denominates every threshold in R (planned stop
// distance), because raw ROE% distorts badly across leverage and
// stop widths (PEPE's +11.04% ROE was +0.94R; FIGHT's +42.21% ROE
// was only +0.62R).
//
// Offline replay over the 15 trades' 1-minute bars (2026-12-09,
// review-20261209/p44_replay.py) with trigger 1.0R / partial 50% /
// BE +0.05R / trail start 1.2R / offset 0.5R improved the ledger
// from -5.78R to -2.42R gross (≈+2.9R after the replay's
// perfect-stop-execution artifact); the P43.1 subset flipped from
// -2.27R to ≈+0.77R. The one clipped winner (ACT +1.59R → +1.02R)
// is the known cost of banking half at 1.0R.
//
// The protector runs inside the drawdown monitor's 1-minute tick,
// acts at kernel/exchange level, and never passes through the LLM
// trade throttle. Only intent-origin lifecycles (system opens with
// a recorded plan) are eligible; adopted/manual positions have no
// planned stop and are skipped. Binance SL/TP algo orders are
// closePosition orders, so moving a stop is cancel + re-place and
// a partial close must re-place both protections for the remainder.

const (
	protectorDefaultTriggerR   = 1.0
	protectorDefaultBEBufferR  = 0.05
	protectorDefaultTrailStart = 1.2
	protectorDefaultTrailOff   = 0.5
	// protectorMinNotionalUSD mirrors the exchange minimum order
	// value used elsewhere (12 USDT): a partial split that would
	// leave either leg below it degrades to breakeven-only.
	protectorMinNotionalUSD = 12.0
	// protectorStopEpsilonR is the minimum stop improvement, in R,
	// before an existing protector stop is replaced — avoids algo
	// order churn on every tick while the trail ratchets.
	protectorStopEpsilonR = 0.02
)

type protectorParams struct {
	Mode         string // "shadow" | "live"
	TriggerR     float64
	PartialRatio float64 // 0 = breakeven-only
	BEBufferR    float64
	TrailStartR  float64
	TrailOffsetR float64
}

// protectorConfig resolves the strategy's P44 settings, applying
// defaults for zero numeric fields. ok=false means the protector is
// disabled for this trader.
func (at *AutoTrader) protectorConfig() (protectorParams, bool) {
	if at.config.StrategyConfig == nil {
		return protectorParams{}, false
	}
	rc := at.config.StrategyConfig.RiskControl
	mode := strings.ToLower(strings.TrimSpace(rc.ProtectorMode))
	if mode != "shadow" && mode != "live" {
		return protectorParams{}, false
	}
	p := protectorParams{
		Mode:         mode,
		TriggerR:     rc.ProtectorTriggerR,
		PartialRatio: rc.ProtectorPartialRatio,
		BEBufferR:    rc.ProtectorBEBufferR,
		TrailStartR:  rc.ProtectorTrailStartR,
		TrailOffsetR: rc.ProtectorTrailOffsetR,
	}
	if p.TriggerR <= 0 {
		p.TriggerR = protectorDefaultTriggerR
	}
	if p.BEBufferR <= 0 {
		p.BEBufferR = protectorDefaultBEBufferR
	}
	if p.TrailStartR <= 0 {
		p.TrailStartR = protectorDefaultTrailStart
	}
	if p.TrailOffsetR <= 0 {
		p.TrailOffsetR = protectorDefaultTrailOff
	}
	if p.TrailStartR < p.TriggerR {
		p.TrailStartR = p.TriggerR
	}
	return p, true
}

type protectorEval struct {
	Side       string // "long" | "short" (live-book form)
	EntryPrice float64
	MarkPrice  float64
	PeakPrice  float64 // favorable extreme observed so far (persisted)
	StopLoss   float64 // planned stop from the lifecycle
	TakeProfit float64
	Quantity   float64 // current live quantity (absolute)
	Stage      int     // persisted protector stage
	ActiveStop float64 // last protector-placed stop, 0 = planned stop
}

type protectorDecision struct {
	Triggered  bool
	PartialQty float64 // >0: market-close this quantity first
	NewStop    float64 // >0: stop to place for the remainder
	NewStage   int
	PeakR      float64
	CurR       float64
	Reason     string
}

// evaluateProtector is the pure decision core (unit-tested).
func evaluateProtector(ev protectorEval, p protectorParams) protectorDecision {
	long := strings.EqualFold(ev.Side, "long")
	var dist float64
	if long {
		dist = ev.EntryPrice - ev.StopLoss
	} else {
		dist = ev.StopLoss - ev.EntryPrice
	}
	if dist <= 0 || ev.EntryPrice <= 0 || ev.Quantity <= 0 {
		return protectorDecision{NewStage: ev.Stage}
	}
	peak := ev.PeakPrice
	if long {
		if ev.MarkPrice > peak {
			peak = ev.MarkPrice
		}
	} else if peak <= 0 || ev.MarkPrice < peak {
		peak = ev.MarkPrice
	}
	var peakR, curR float64
	if long {
		peakR = (peak - ev.EntryPrice) / dist
		curR = (ev.MarkPrice - ev.EntryPrice) / dist
	} else {
		peakR = (ev.EntryPrice - peak) / dist
		curR = (ev.EntryPrice - ev.MarkPrice) / dist
	}
	dec := protectorDecision{NewStage: ev.Stage, PeakR: peakR, CurR: curR}

	activeStop := ev.ActiveStop
	if activeStop <= 0 {
		activeStop = ev.StopLoss
	}
	// stopFor returns the protector stop implied by a peak of peakR:
	// breakeven+buffer once triggered, tightened by the trail once
	// the peak passes TrailStartR.
	stopFor := func() (float64, int) {
		var stop float64
		stage := 1
		if long {
			stop = ev.EntryPrice + p.BEBufferR*dist
			if peakR >= p.TrailStartR {
				if t := peak - p.TrailOffsetR*dist; t > stop {
					stop = t
				}
				stage = 2
			}
		} else {
			stop = ev.EntryPrice - p.BEBufferR*dist
			if peakR >= p.TrailStartR {
				if t := peak + p.TrailOffsetR*dist; t < stop {
					stop = t
				}
				stage = 2
			}
		}
		return stop, stage
	}
	improves := func(candidate float64) bool {
		if long {
			return candidate > activeStop+protectorStopEpsilonR*dist
		}
		return candidate < activeStop-protectorStopEpsilonR*dist
	}

	if ev.Stage <= 0 {
		if peakR < p.TriggerR {
			return dec
		}
		stop, stage := stopFor()
		dec.Triggered = true
		dec.NewStage = stage
		dec.NewStop = stop
		dec.Reason = fmt.Sprintf("peak %.2fR reached trigger %.2fR", peakR, p.TriggerR)
		if p.PartialRatio > 0 {
			qty := ev.Quantity * p.PartialRatio
			partialNotional := qty * ev.MarkPrice
			remainNotional := (ev.Quantity - qty) * ev.MarkPrice
			if partialNotional >= protectorMinNotionalUSD && remainNotional >= protectorMinNotionalUSD {
				dec.PartialQty = qty
			} else {
				dec.Reason += "; partial skipped (leg below min notional), breakeven-only"
			}
		}
		return dec
	}

	// Stage >= 1: ratchet the stop as the peak grows.
	stop, stage := stopFor()
	if stage > dec.NewStage {
		dec.NewStage = stage
	}
	if improves(stop) {
		dec.Triggered = true
		dec.NewStop = stop
		dec.Reason = fmt.Sprintf("trail ratchet at peak %.2fR", peakR)
	}
	return dec
}

// checkProtector evaluates one live position against the P44
// protector and executes (live mode) or logs (shadow mode) the
// resulting actions. Called from the drawdown monitor's tick.
func (at *AutoTrader) checkProtector(pos map[string]interface{}, p protectorParams) {
	if at.store == nil {
		return
	}
	symbol, _ := pos["symbol"].(string)
	side, _ := pos["side"].(string)
	entryPrice, _ := pos["entryPrice"].(float64)
	markPrice, _ := pos["markPrice"].(float64)
	quantity, _ := pos["positionAmt"].(float64)
	if quantity < 0 {
		quantity = -quantity
	}
	if symbol == "" || entryPrice <= 0 || markPrice <= 0 || quantity <= 0 {
		return
	}
	lc, err := at.store.Lifecycle().OpenBySymbolSide(at.id, market.Normalize(symbol), strings.ToUpper(side))
	if err != nil || lc == nil {
		return
	}
	// Only planned system opens are protected: adopted/manual rows
	// carry no planned stop, so there is no R to denominate in.
	if lc.Origin != store.LifecycleOriginIntent || lc.StopLoss <= 0 {
		return
	}
	ev := protectorEval{
		Side:       side,
		EntryPrice: entryPrice,
		MarkPrice:  markPrice,
		PeakPrice:  lc.PeakPrice,
		StopLoss:   lc.StopLoss,
		TakeProfit: lc.TakeProfit,
		Quantity:   quantity,
		Stage:      lc.ProtectorStage,
		ActiveStop: lc.ProtectorStopPrice,
	}
	dec := evaluateProtector(ev, p)
	// Persist the peak R whenever it moved (both modes — it is
	// observation state, and the throttle's fade exemption reads it).
	if dec.PeakR > lc.ProtectorPeakR {
		_ = at.store.Lifecycle().UpdateProtector(lc.ID, lc.ProtectorStage, lc.ProtectorStopPrice, dec.PeakR)
	}
	if !dec.Triggered {
		return
	}

	if p.Mode == "shadow" {
		key := fmt.Sprintf("%d:%d:%.6f:%.6f", lc.ID, dec.NewStage, dec.PartialQty, dec.NewStop)
		if at.protectorShadowSeen == nil {
			at.protectorShadowSeen = make(map[string]bool)
		}
		if at.protectorShadowSeen[key] {
			return
		}
		at.protectorShadowSeen[key] = true
		logger.Infof("🛡️ [P44 shadow] %s %s peak %.2fR (now %.2fR): would close %.4f qty and set stop %.8f (stage %d) — %s",
			symbol, side, dec.PeakR, dec.CurR, dec.PartialQty, dec.NewStop, dec.NewStage, dec.Reason)
		return
	}

	// Live execution.
	remaining := quantity
	if dec.PartialQty > 0 {
		var err error
		if strings.EqualFold(side, "long") {
			_, err = at.trader.CloseLong(symbol, dec.PartialQty)
		} else {
			_, err = at.trader.CloseShort(symbol, dec.PartialQty)
		}
		if err != nil {
			logger.Infof("❌ [P44] partial close failed for %s %s: %v (will retry next tick)", symbol, side, err)
			return
		}
		logger.Infof("🛡️ [P44] %s %s banked partial %.4f at peak %.2fR — %s", symbol, side, dec.PartialQty, dec.PeakR, dec.Reason)
		// The close cancels the symbol's pending orders on Binance;
		// re-read the true remainder before re-placing protections.
		time.Sleep(1 * time.Second)
		remaining = at.livePositionQty(symbol, side)
		if remaining <= 0 {
			_ = at.store.Lifecycle().UpdateProtector(lc.ID, dec.NewStage, dec.NewStop, dec.PeakR)
			return
		}
		// Re-place the take-profit for the remainder (the stop is
		// placed by replaceProtectorStop below).
		if lc.TakeProfit > 0 {
			if err := at.trader.SetTakeProfit(symbol, strings.ToUpper(side), remaining, lc.TakeProfit); err != nil {
				logger.Infof("⚠️ [P44] failed to re-place take-profit for %s %s: %v", symbol, side, err)
			}
		}
	}
	if dec.NewStop > 0 {
		if err := at.replaceProtectorStop(symbol, side, remaining, dec.NewStop); err != nil {
			// A live position without a working stop is the one
			// outcome worse than closing early: fail safe.
			logger.Infof("🚨 [P44] stop placement failed for %s %s: %v — emergency closing remainder", symbol, side, err)
			if cerr := at.emergencyClosePositionAndVerify(symbol, strings.ToLower(side), 0); cerr != nil {
				logger.Infof("❌ [P44] emergency close ALSO failed for %s %s: %v", symbol, side, cerr)
			}
			return
		}
		logger.Infof("🛡️ [P44] %s %s stop moved to %.8f (stage %d, peak %.2fR)", symbol, side, dec.NewStop, dec.NewStage, dec.PeakR)
	}
	if err := at.store.Lifecycle().UpdateProtector(lc.ID, dec.NewStage, dec.NewStop, math.Max(dec.PeakR, lc.ProtectorPeakR)); err != nil {
		at.logWarnf("⚠ [P44] failed to persist protector state for %s %s: %v", symbol, side, err)
	}
}

// replaceProtectorStop swaps the position's stop-loss algo order for
// one at the protector's price (cancel + place, one retry).
func (at *AutoTrader) replaceProtectorStop(symbol, side string, quantity, stopPrice float64) error {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			time.Sleep(1 * time.Second)
		}
		if err := at.trader.CancelStopLossOrders(symbol); err != nil {
			lastErr = err
			continue
		}
		if err := at.trader.SetStopLoss(symbol, strings.ToUpper(side), quantity, stopPrice); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	return lastErr
}

// livePositionQty re-reads the exchange book and returns the current
// absolute quantity for symbol+side (0 when flat or unreadable).
func (at *AutoTrader) livePositionQty(symbol, side string) float64 {
	positions, err := getFreshPositions(at.trader)
	if err != nil {
		return 0
	}
	for _, pos := range positions {
		if pos["symbol"] == symbol && strings.EqualFold(fmt.Sprint(pos["side"]), side) {
			qty, _ := pos["positionAmt"].(float64)
			if qty < 0 {
				qty = -qty
			}
			return qty
		}
	}
	return 0
}
