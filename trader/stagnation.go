package trader

import (
	"fmt"
	"strings"
	"time"

	"nofx/logger"
	"nofx/market"
	"nofx/store"
)

// P45 / P1-2 stagnation exit. The 2026-12-09 review's long-tail
// losers (NEAR 201m -0.43R, MARSCOIN 125m -0.62R, PEPE 95m, ENA 90m)
// shared one shape: the trade never developed — the peak stayed
// small — and the position then bled slowly to its full stop while
// every 5-minute LLM cycle voted hold. Agy's prescription: once a
// position has been held long enough to have proven itself and has
// not (peak below the progress bar, current R below the stall
// bar), stop giving it the full -1R of room — tighten the stop to
// a floor (-0.4R by default), or exit at market when the price is
// already through the floor. Deterministic, in the 1-minute
// monitor, next to the P44 protector; the protector owns positions
// that DID make progress (peak >= trigger), this guard owns the
// ones that never did. Opt-in per strategy (stagnation_mode),
// shadow first, exactly like the protector.

const (
	stagnationDefaultHoldMinutes = 90
	stagnationDefaultPeakMaxR    = 0.8
	stagnationDefaultCurMaxR     = 0.25
	stagnationDefaultFloorR      = -0.4
	// stagnationStopEpsilonR mirrors the protector's improvement
	// epsilon: the floor must beat the active stop by at least this
	// much before an algo-order swap is worth doing.
	stagnationStopEpsilonR = 0.02
)

type stagnationParams struct {
	Mode         string // "shadow" | "live"
	HoldMinutes  int
	PeakMaxR     float64
	CurMaxR      float64
	FloorR       float64
}

// stagnationConfig resolves the strategy's P1-2 settings. ok=false
// means the guard is disabled for this trader.
func (at *AutoTrader) stagnationConfig() (stagnationParams, bool) {
	at.configMu.RLock()
	defer at.configMu.RUnlock()
	if at.config.StrategyConfig == nil {
		return stagnationParams{}, false
	}
	rc := at.config.StrategyConfig.RiskControl
	mode := strings.ToLower(strings.TrimSpace(rc.StagnationMode))
	if mode != "shadow" && mode != "live" {
		return stagnationParams{}, false
	}
	p := stagnationParams{
		Mode:        mode,
		HoldMinutes: rc.StagnationHoldMinutes,
		PeakMaxR:    rc.StagnationPeakMaxR,
		CurMaxR:     rc.StagnationCurMaxR,
		FloorR:      rc.StagnationFloorR,
	}
	if p.HoldMinutes <= 0 {
		p.HoldMinutes = stagnationDefaultHoldMinutes
	}
	if p.PeakMaxR <= 0 {
		p.PeakMaxR = stagnationDefaultPeakMaxR
	}
	if p.CurMaxR <= 0 {
		p.CurMaxR = stagnationDefaultCurMaxR
	}
	if p.FloorR >= 0 {
		p.FloorR = stagnationDefaultFloorR
	}
	// Safety floors (D-09, mirroring protector F-09): prevent
	// misconfigured values from turning stagnation into an immediate
	// emergency-close loop.
	if p.HoldMinutes < 15 {
		p.HoldMinutes = 15
	}
	if p.PeakMaxR < 0.2 {
		p.PeakMaxR = 0.2
	}
	if p.FloorR > -0.15 {
		p.FloorR = -0.15
	}
	return p, true
}

type stagnationEval struct {
	Side       string // "long" | "short"
	EntryPrice float64
	MarkPrice  float64
	PeakPrice  float64 // favorable extreme observed so far
	StopLoss   float64 // planned stop from the lifecycle
	ActiveStop float64 // tightest stop already placed (0 = planned)
	HeldFor    time.Duration
}

type stagnationDecision struct {
	Fires     bool
	CloseNow  bool    // mark already through the floor: exit at market
	FloorStop float64 // placeable floor stop when Fires && !CloseNow
	PeakR     float64
	CurR      float64
	Reason    string
}

// evaluateStagnation is the pure decision core (unit-tested).
func evaluateStagnation(ev stagnationEval, p stagnationParams) stagnationDecision {
	long := strings.EqualFold(ev.Side, "long")
	var dist float64
	if long {
		dist = ev.EntryPrice - ev.StopLoss
	} else {
		dist = ev.StopLoss - ev.EntryPrice
	}
	if dist <= 0 || ev.EntryPrice <= 0 {
		return stagnationDecision{}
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
	dec := stagnationDecision{PeakR: peakR, CurR: curR}

	if ev.HeldFor < time.Duration(p.HoldMinutes)*time.Minute {
		return dec
	}
	if peakR >= p.PeakMaxR {
		return dec // it made real progress — the protector's domain
	}
	if curR >= p.CurMaxR {
		return dec // still working, give it room
	}
	// Floor price: entry + FloorR * dist in the trade's favor
	// direction (FloorR is negative, so below entry for a long).
	var floor float64
	if long {
		floor = ev.EntryPrice + p.FloorR*dist
	} else {
		floor = ev.EntryPrice - p.FloorR*dist
	}
	active := ev.ActiveStop
	if active <= 0 {
		active = ev.StopLoss
	}
	// Already protected at least this tightly: nothing to do (this
	// is also what makes the guard one-shot after it fires).
	if long {
		if floor <= active+stagnationStopEpsilonR*dist {
			return dec
		}
	} else if floor >= active-stagnationStopEpsilonR*dist {
		return dec
	}
	dec.Fires = true
	dec.Reason = fmt.Sprintf("held %s, peak %.2fR < %.2fR, now %.2fR < %.2fR",
		ev.HeldFor.Round(time.Minute), peakR, p.PeakMaxR, curR, p.CurMaxR)
	if (long && ev.MarkPrice <= floor) || (!long && ev.MarkPrice >= floor) {
		// The price is already through the floor: the floor stop
		// cannot be placed (it would immediately trigger), so the
		// exit has to be a market close.
		dec.CloseNow = true
		return dec
	}
	dec.FloorStop = floor
	return dec
}

// positionStalled reports whether the stagnation guard applies to this
// position right now. Used to annotate the LLM prompt in live mode only
// (D-01: shadow mode must never mutate live LLM prompts, and live mode
// decouples the annotation from ActiveStop so it remains true after the
// floor stop arms).
func (at *AutoTrader) positionStalled(symbol, side string, entryPrice, markPrice float64) bool {
	if at.store == nil || at.p47ExitModeEnabled() {
		return false
	}
	p, ok := at.stagnationConfig()
	if !ok || p.Mode != "live" {
		return false
	}
	lc, err := at.store.Lifecycle().OpenBySymbolSide(at.id, market.Normalize(symbol), strings.ToUpper(side))
	if err != nil || lc == nil || lc.ExitMode == store.LifecycleExitModeP47 || lc.Origin != store.LifecycleOriginIntent || lc.StopLoss <= 0 || lc.EntryTime <= 0 {
		return false
	}
	if lc.ProtectorStage > 0 {
		return false
	}
	dec := evaluateStagnation(stagnationEval{
		Side:       side,
		EntryPrice: entryPrice,
		MarkPrice:  markPrice,
		PeakPrice:  lc.PeakPrice,
		StopLoss:   lc.StopLoss,
		ActiveStop: 0,
		HeldFor:    time.Since(time.UnixMilli(lc.EntryTime)),
	}, p)
	return dec.Fires
}

// checkStagnation evaluates one live position against the P1-2
// stagnation guard. Called from the drawdown monitor's tick, after
// the P44 protector.
func (at *AutoTrader) checkStagnation(pos map[string]interface{}, p stagnationParams) {
	if at.store == nil || at.p47ExitModeEnabled() {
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
	if err != nil || lc == nil || lc.ExitMode == store.LifecycleExitModeP47 {
		return
	}
	if lc.Origin != store.LifecycleOriginIntent || lc.StopLoss <= 0 || lc.EntryTime <= 0 {
		return // no plan or unknown age: fail closed, never fire
	}
	ev := stagnationEval{
		Side:       side,
		EntryPrice: entryPrice,
		MarkPrice:  markPrice,
		PeakPrice:  lc.PeakPrice,
		StopLoss:   lc.StopLoss,
		ActiveStop: lc.ProtectorStopPrice,
		HeldFor:    time.Since(time.UnixMilli(lc.EntryTime)),
	}
	dec := evaluateStagnation(ev, p)
	if !dec.Fires {
		return
	}

	if p.Mode == "shadow" {
		key := fmt.Sprintf("%d:%.8f:%t", lc.ID, dec.FloorStop, dec.CloseNow)
		if at.stagnationShadowSeen == nil {
			at.stagnationShadowSeen = make(map[string]bool)
		}
		if at.stagnationShadowSeen[key] {
			return
		}
		at.stagnationShadowSeen[key] = true
		if dec.CloseNow {
			logger.Infof("🛡️ [P45 shadow] %s %s stagnated (%s): would close at market %.8f (floor %.2fR already crossed)",
				symbol, side, dec.Reason, markPrice, p.FloorR)
		} else {
			logger.Infof("🛡️ [P45 shadow] %s %s stagnated (%s): would tighten stop to %.8f (floor %.2fR)",
				symbol, side, dec.Reason, dec.FloorStop, p.FloorR)
		}
		return
	}

	at.orderMu.Lock()
	defer at.orderMu.Unlock()

	// D-03: re-validate against a fresh exchange position book and fresh
	// lifecycle row after acquiring orderMu so a stale 15s cache or
	// concurrent close cannot trigger a duplicate close or orphan stop.
	fEntry, fMark, fQty, found, ferr := at.findFreshPosition(symbol, side)
	if ferr != nil {
		logger.Infof("⚠️ [P45] %s %s fresh position lookup failed: %v (skipping tick)", symbol, side, ferr)
		return
	}
	if !found {
		at.ClearPeakPnLCache(symbol, strings.ToLower(side))
		return
	}
	if fEntry <= 0 || fMark <= 0 || fQty <= 0 {
		return
	}
	entryPrice, markPrice, quantity = fEntry, fMark, fQty

	lc, err = at.store.Lifecycle().OpenBySymbolSide(at.id, market.Normalize(symbol), strings.ToUpper(side))
	if err != nil || lc == nil || lc.Origin != store.LifecycleOriginIntent || lc.StopLoss <= 0 || lc.EntryTime <= 0 {
		return
	}
	ev = stagnationEval{
		Side:       side,
		EntryPrice: entryPrice,
		MarkPrice:  markPrice,
		PeakPrice:  lc.PeakPrice,
		StopLoss:   lc.StopLoss,
		ActiveStop: lc.ProtectorStopPrice,
		HeldFor:    time.Since(time.UnixMilli(lc.EntryTime)),
	}
	dec = evaluateStagnation(ev, p)
	if !dec.Fires {
		return
	}

	// D-04: verify the floor stop against live contract/last price
	// before cancelling the working stop. If contract price already
	// crossed the floor, close at market; if it sits within the
	// tick/spread buffer, skip this tick rather than triggering -2021.
	if !dec.CloseNow {
		contractPrice, perr := at.trader.GetMarketPrice(symbol)
		if perr != nil {
			logger.Infof("⚠️ [P45] %s %s contract price check failed: %v (keeping existing stop)", symbol, side, perr)
			return
		}
		long := strings.EqualFold(side, "long")
		if (long && contractPrice <= dec.FloorStop) || (!long && contractPrice >= dec.FloorStop) {
			dec.CloseNow = true
			dec.FloorStop = 0
		} else if !at.stopSafeAgainstPrices(symbol, side, dec.FloorStop, markPrice, contractPrice) {
			logger.Infof("⚠️ [P45] %s %s floor %.8f too close to mark %.8f / contract %.8f (keeping existing stop)",
				symbol, side, dec.FloorStop, markPrice, contractPrice)
			return
		}
	}

	if dec.CloseNow {
		logger.Infof("🛡️ [P45] %s %s stagnated (%s) and price is through the %.2fR floor — closing at market", symbol, side, dec.Reason, p.FloorR)
		if cerr := at.emergencyClosePositionAndVerify(symbol, strings.ToLower(side), 0); cerr != nil {
			logger.Infof("❌ [P45] stagnation close failed for %s %s: %v (will retry next tick)", symbol, side, cerr)
		}
		return
	}
	stopRemoved, err := at.replaceProtectorStop(lc.ID, symbol, side, quantity, dec.FloorStop, false)
	if err != nil {
		if !stopRemoved {
			logger.Infof("⚠️ [P45] stagnation stop list failed for %s %s: %v (existing stop intact, skipping)", symbol, side, err)
			return
		}
		_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, false)
		logger.Infof("🚨 [P45] stagnation stop placement failed for %s %s: %v — emergency closing", symbol, side, err)
		if cerr := at.emergencyClosePositionAndVerify(symbol, strings.ToLower(side), 0); cerr != nil {
			logger.Infof("❌ [P45] stagnation emergency close ALSO failed for %s %s: %v", symbol, side, cerr)
			_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, false)
			if lc.ProtectorStopPrice > 0 {
				_ = at.store.Lifecycle().UpdateProtector(lc.ID, lc.ProtectorStage, 0, lc.ProtectorPeakR)
			}
		}
		return
	}
	logger.Infof("🛡️ [P45] %s %s stagnated (%s): stop tightened to %.8f (floor %.2fR)", symbol, side, dec.Reason, dec.FloorStop, p.FloorR)
	// Record the floor as the active stop (stage untouched): the
	// protector's improvement test then measures against it, and
	// this guard's own one-shot check sees it next tick.
	if err := at.store.Lifecycle().UpdateProtector(lc.ID, lc.ProtectorStage, dec.FloorStop, lc.ProtectorPeakR); err != nil {
		at.logWarnf("⚠ [P45] failed to persist stagnation floor for %s %s: %v", symbol, side, err)
	}
}
