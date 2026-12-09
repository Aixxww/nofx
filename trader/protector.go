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
	at.configMu.RLock()
	defer at.configMu.RUnlock()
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
	// Safety floors (audit F-09): a trigger or trail offset small
	// enough to sit inside ordinary mark-price noise makes the
	// breakeven stop land on the wrong side of the market and turns
	// the protector into an emergency-close machine (-2021). The
	// breakeven buffer must also stay strictly below the trigger,
	// or the armed stop can cross the trigger price itself.
	if p.TriggerR < 0.2 {
		p.TriggerR = 0.2
	}
	if p.TrailOffsetR < 0.1 {
		p.TrailOffsetR = 0.1
	}
	if p.BEBufferR > p.TriggerR-0.05 {
		p.BEBufferR = p.TriggerR - 0.05
	}
	if p.BEBufferR < 0 {
		p.BEBufferR = 0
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
		// Audit F-02: the peak is history. Arming on a stale peak
		// after the price has faded would market-close a partial at
		// a loss and place the breakeven stop on the wrong side of
		// the market (Binance -2021 → emergency close). Arm only
		// while the CURRENT price still carries the trigger; the
		// peak stays recorded and a later re-rally can still arm.
		if curR < p.TriggerR {
			return dec
		}
		stop, stage := stopFor()
		// Defense in depth: never emit a stop that is not strictly
		// on the protective side of the current mark.
		if (long && stop >= ev.MarkPrice) || (!long && stop <= ev.MarkPrice) {
			return dec
		}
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
		// Audit F-02: if the mark has already gapped through the
		// trailed level, placing it would -2021; the active (less
		// aggressive) stop remains in force and will do the exit.
		if (long && stop >= ev.MarkPrice) || (!long && stop <= ev.MarkPrice) {
			return dec
		}
		dec.Triggered = true
		dec.NewStop = stop
		dec.Reason = fmt.Sprintf("trail ratchet at peak %.2fR", peakR)
	}
	return dec
}

// protectorShadowSim is the in-memory state machine shadow mode
// runs per position (audit F-11): shadow must observe without
// writing lifecycle rows or touching the exchange, so the stage,
// active stop and peak live here and are pruned when the position
// leaves the book.
type protectorShadowSim struct {
	Stage      int
	ActiveStop float64
	PeakR      float64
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

	if p.Mode == "shadow" {
		at.checkProtectorShadow(symbol, side, lc.ID, ev, p)
		return
	}

	dec := evaluateProtector(ev, p)
	// Persist the peak R whenever it moved (live mode only — it is
	// protector-owned state; shadow keeps its peak in memory).
	if dec.PeakR > lc.ProtectorPeakR {
		_ = at.store.Lifecycle().UpdateProtector(lc.ID, lc.ProtectorStage, lc.ProtectorStopPrice, dec.PeakR)
	}
	if !dec.Triggered {
		return
	}

	// Live execution, serialized against the decision cycle's own
	// order execution (audit F-05).
	at.orderMu.Lock()
	defer at.orderMu.Unlock()

	remaining := quantity
	partialFilled := false
	if dec.PartialQty > 0 {
		if at.protectorPartialDone[lc.ID] {
			// The partial already filled in this process but its
			// stage persistence failed (audit F-03): never fire it
			// twice — fall through to the stop placement only.
			logger.Infof("⚠️ [P44] %s %s partial already filled this session; skipping re-fire, placing stop only", symbol, side)
			dec.PartialQty = 0
		} else {
			// Audit F-08: quantize the partial DOWN to the symbol's
			// step decimals — the exchange formatter rounds to
			// nearest, which can turn a 50% close of a 1-lot
			// position into a 100% close.
			if q := at.quantizePartialDown(symbol, dec.PartialQty, quantity); q != dec.PartialQty {
				if q <= 0 {
					logger.Infof("🛡️ [P44] %s %s partial %.4f quantizes to %.4f — degrading to breakeven-only", symbol, side, dec.PartialQty, q)
				}
				dec.PartialQty = q
			}
		}
	}
	if dec.PartialQty > 0 {
		// Audit F-03 write-ahead: mark the stage transition BEFORE
		// the close fills, so a crash or a later persistence failure
		// can never re-fire the partial. The stop price stays 0
		// ("not yet placed" — evaluation falls back to the planned
		// stop) until the breakeven stop actually lands below.
		if at.protectorPartialDone == nil {
			at.protectorPartialDone = make(map[int64]bool)
		}
		at.protectorPartialDone[lc.ID] = true
		_ = at.store.Lifecycle().UpdateProtector(lc.ID, dec.NewStage, 0, dec.PeakR)
		var err error
		if strings.EqualFold(side, "long") {
			_, err = at.trader.CloseLong(symbol, dec.PartialQty)
		} else {
			_, err = at.trader.CloseShort(symbol, dec.PartialQty)
		}
		if err != nil {
			// Roll the write-ahead back so a later tick can retry;
			// if the rollback itself fails, the in-memory guard
			// above still prevents a double fire in this process.
			_ = at.store.Lifecycle().UpdateProtector(lc.ID, lc.ProtectorStage, lc.ProtectorStopPrice, dec.PeakR)
			delete(at.protectorPartialDone, lc.ID)
			logger.Infof("❌ [P44] partial close failed for %s %s: %v (will retry next tick)", symbol, side, err)
			return
		}
		partialFilled = true
		logger.Infof("🛡️ [P44] %s %s banked partial %.4f at peak %.2fR — %s", symbol, side, dec.PartialQty, dec.PeakR, dec.Reason)
		at.invalidatePositionCache()
		// The close cancels the symbol's pending orders on Binance;
		// re-read the true remainder before re-placing protections.
		time.Sleep(1 * time.Second)
		qty, qerr := at.livePositionQty(symbol, side)
		if qerr != nil {
			// Audit F-01: an unreadable book is NOT a flat book.
			// Fall back to the arithmetic remainder and still place
			// the stop — SetStopLoss is closePosition-sized anyway.
			remaining = quantity - dec.PartialQty
			logger.Infof("⚠️ [P44] %s %s position re-read failed (%v); assuming remainder %.4f and placing stop", symbol, side, qerr, remaining)
		} else if qty <= 0 {
			// Confirmed flat (e.g. the planned stop filled in the
			// same window): nothing left to protect.
			_ = at.store.Lifecycle().UpdateProtector(lc.ID, dec.NewStage, 0, dec.PeakR)
			return
		} else {
			remaining = qty
		}
	}
	if dec.NewStop > 0 {
		// Audit F-07: the stop goes back FIRST (the remainder is
		// naked without it); the take-profit is re-placed after.
		// When a partial close just ran, CancelAllOrders already
		// cleared the symbol, so the first attempt can skip the
		// cancel round-trip entirely.
		if err := at.replaceProtectorStop(symbol, side, remaining, dec.NewStop, partialFilled); err != nil {
			// A live position without a working stop is the one
			// outcome worse than closing early: fail safe. Persist
			// the stage either way — the partial already banked.
			logger.Infof("🚨 [P44] stop placement failed for %s %s: %v — emergency closing remainder", symbol, side, err)
			if cerr := at.emergencyClosePositionAndVerify(symbol, strings.ToLower(side), 0); cerr != nil {
				logger.Infof("❌ [P44] emergency close ALSO failed for %s %s: %v", symbol, side, cerr)
			}
			_ = at.store.Lifecycle().UpdateProtector(lc.ID, dec.NewStage, lc.ProtectorStopPrice, math.Max(dec.PeakR, lc.ProtectorPeakR))
			return
		}
		logger.Infof("🛡️ [P44] %s %s stop moved to %.8f (stage %d, peak %.2fR)", symbol, side, dec.NewStop, dec.NewStage, dec.PeakR)
		if partialFilled && lc.TakeProfit > 0 {
			// Re-place the take-profit the partial close cancelled
			// (one retry; a missing TP is recoverable, a missing
			// stop was not — hence this order).
			if err := at.trader.SetTakeProfit(symbol, strings.ToUpper(side), remaining, lc.TakeProfit); err != nil {
				time.Sleep(1 * time.Second)
				if err2 := at.trader.SetTakeProfit(symbol, strings.ToUpper(side), remaining, lc.TakeProfit); err2 != nil {
					logger.Infof("⚠️ [P44] failed to re-place take-profit for %s %s: %v", symbol, side, err2)
				}
			}
		}
	}
	if err := at.store.Lifecycle().UpdateProtector(lc.ID, dec.NewStage, dec.NewStop, math.Max(dec.PeakR, lc.ProtectorPeakR)); err != nil {
		at.logWarnf("⚠ [P44] failed to persist protector state for %s %s: %v", symbol, side, err)
	}
}

// checkProtectorShadow runs the protector state machine against
// the in-memory simulation and logs would-be actions. It performs
// no exchange calls and no DB writes (audit F-11).
func (at *AutoTrader) checkProtectorShadow(symbol, side string, lcID int64, ev protectorEval, p protectorParams) {
	key := symbol + "|" + strings.ToLower(side)
	if at.protectorShadowState == nil {
		at.protectorShadowState = make(map[string]*protectorShadowSim)
	}
	sim := at.protectorShadowState[key]
	if sim == nil {
		sim = &protectorShadowSim{Stage: ev.Stage, ActiveStop: ev.ActiveStop}
		at.protectorShadowState[key] = sim
	}
	ev.Stage = sim.Stage
	ev.ActiveStop = sim.ActiveStop
	dec := evaluateProtector(ev, p)
	if dec.PeakR > sim.PeakR {
		sim.PeakR = dec.PeakR
	}
	if !dec.Triggered {
		return
	}
	// Advance the simulation so subsequent ticks ratchet from the
	// simulated stop (this also restores the improvement-epsilon
	// behavior the DB-backed stage provided in live mode).
	sim.Stage = dec.NewStage
	if dec.NewStop > 0 {
		sim.ActiveStop = dec.NewStop
	}
	dedup := fmt.Sprintf("%d:%d:%.8f:%.8f", lcID, dec.NewStage, dec.PartialQty, dec.NewStop)
	if at.protectorShadowSeen == nil {
		at.protectorShadowSeen = make(map[string]bool)
	}
	if at.protectorShadowSeen[dedup] {
		return
	}
	at.protectorShadowSeen[dedup] = true
	logger.Infof("🛡️ [P44 shadow] %s %s peak %.2fR (now %.2fR): would close %.4f qty and set stop %.8f (stage %d) — %s",
		symbol, side, dec.PeakR, dec.CurR, dec.PartialQty, dec.NewStop, dec.NewStage, dec.Reason)
}

// pruneProtectorShadow drops shadow-simulation state for positions
// no longer on the book (audit F-11: unbounded growth). Called from
// the monitor tick with the set of live symbol|side keys.
func (at *AutoTrader) pruneProtectorShadow(liveKeys map[string]bool) {
	for key := range at.protectorShadowState {
		if !liveKeys[key] {
			delete(at.protectorShadowState, key)
		}
	}
	// Dedup keys are "<lcID>:..." — they cannot be matched to a
	// position key here; bound the map by clearing it when it grows
	// past a generous ceiling (a cleared dedup only costs a repeated
	// shadow log line).
	if len(at.protectorShadowSeen) > 512 {
		at.protectorShadowSeen = make(map[string]bool)
	}
	if len(at.stagnationShadowSeen) > 512 {
		at.stagnationShadowSeen = make(map[string]bool)
	}
}

// quantizePartialDown floors a partial-close quantity to the
// symbol's step decimals (audit F-08). Returns the input unchanged
// when the trader cannot report precision; returns 0 when the
// floored quantity is unusable (caller degrades to breakeven-only).
func (at *AutoTrader) quantizePartialDown(symbol string, qty, fullQty float64) float64 {
	pp, ok := at.trader.(interface {
		GetSymbolPrecision(string) (int, error)
	})
	if !ok {
		return qty
	}
	prec, err := pp.GetSymbolPrecision(symbol)
	if err != nil || prec < 0 {
		return qty
	}
	factor := math.Pow(10, float64(prec))
	floored := math.Floor(qty*factor) / factor
	if floored <= 0 || floored >= fullQty {
		return 0
	}
	return floored
}

// invalidatePositionCache drops the trader's cached position book
// after a protector-initiated close, when the trader supports it
// (audit F-05: a concurrent cycle close must not size off the
// pre-partial quantity).
func (at *AutoTrader) invalidatePositionCache() {
	if ic, ok := at.trader.(interface{ InvalidatePositionCache() }); ok {
		ic.InvalidatePositionCache()
	}
}

// replaceProtectorStop swaps the position's stop-loss algo order for
// one at the protector's price (cancel + place, one retry). When
// skipCancelFirst is set (a partial close just ran CancelAllOrders),
// the first attempt places directly, skipping the cancel round-trip
// (audit F-07).
func (at *AutoTrader) replaceProtectorStop(symbol, side string, quantity, stopPrice float64, skipCancelFirst bool) error {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			time.Sleep(1 * time.Second)
		}
		if !(attempt == 0 && skipCancelFirst) {
			if err := at.trader.CancelStopLossOrders(symbol); err != nil {
				lastErr = err
				continue
			}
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
// absolute quantity for symbol+side. A successful read that finds
// no position returns (0, nil) — confirmed flat. Only a failed read
// (after one retry) returns an error, so callers can distinguish
// "flat" from "unknown" (audit F-01).
func (at *AutoTrader) livePositionQty(symbol, side string) (float64, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			time.Sleep(1 * time.Second)
		}
		positions, err := getFreshPositions(at.trader)
		if err != nil {
			lastErr = err
			continue
		}
		for _, pos := range positions {
			if pos["symbol"] == symbol && strings.EqualFold(fmt.Sprint(pos["side"]), side) {
				qty, _ := pos["positionAmt"].(float64)
				if qty < 0 {
					qty = -qty
				}
				return qty, nil
			}
		}
		return 0, nil
	}
	return 0, lastErr
}
