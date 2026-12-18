package trader

import (
	"errors"
	"fmt"
	"math"
	"nofx/kernel"
	"nofx/logger"
	"nofx/market"
	"nofx/notify"
	"nofx/store"
	"nofx/trader/binance"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// P47 Deliverable 2: Right-Tail Exit Mode + Post-Only (GTX) Maker Entry
//
// All behavior is strictly opt-in behind config flags that default OFF:
//   - p47_exit_mode (default false):
//       * Exchange-side algo stop-loss at actualFill ∓ 2.0*ATR14(1h), placed
//         IMMEDIATELY AFTER fill confirmation, explicitly sized to filled qty.
//       * No take-profit cap, no +1R partial, gates off P44 protector, P45
//         stagnation guard, and the legacy +5%/40% drawdown monitor close.
//       * Time exit at p47_time_exit_hours after fill (default 12h): market close.
//       * Optional wide trailing (activate >= 2.0R, trail 1.0R) behind separate
//         p47_wide_trailing_enabled flag (default false).
//       * Restart safety: time-exit deadline persisted (and derivable from fill
//         time if missing); SL algo order reconciled against exchange open orders
//         without duplicating.
//   - p47_maker_entry (default false; active only when p47_h1_enabled is true):
//       * Post-Only limit order (Binance futures GTX) at H1 entry reference price.
//       * No taker fallback: unfilled after p47_maker_timeout_minutes (default
//         10m) -> cancel and abandon signal (12h H1 cooldown remains committed).
//       * Would-cross rejection (ErrPostOnlyRejected / -5022) -> abandon, log
//         reason, never retry at a worse price or convert to market.
//       * Partial fills: accept filled qty if >= min notional & step rules allow,
//         cancel remainder at timeout, place sized SL for filled qty only.
// ============================================================================

const (
	p47DefaultTimeExitHours       = 12.0
	p47DefaultMakerTimeoutMinutes = 10.0
	p47DefaultMakerPollInterval   = 2 * time.Second
	p47WideTrailStartR            = 2.0
	p47WideTrailOffsetR           = 1.0
	p47WideTrailStopEpsilonR      = 0.02
	p47DefaultMinNotionalUSD      = 10.0
	makerFeeRateApprox            = 0.0004
)

// MakerEntryAbandonedError indicates a P47 Post-Only maker entry was cleanly
// abandoned per policy (post-only would-cross reject or unfilled timeout cancel)
// rather than an exchange/system fault.
type MakerEntryAbandonedError struct {
	Reason string
	Cause  error
}

func (e *MakerEntryAbandonedError) Error() string {
	return e.Reason
}

func (e *MakerEntryAbandonedError) Unwrap() error {
	return e.Cause
}

// IsMakerEntryAbandoned reports whether err is a policy-abandoned P47 maker entry.
func IsMakerEntryAbandoned(err error) bool {
	var target *MakerEntryAbandonedError
	return errors.As(err, &target)
}

func (at *AutoTrader) p47Now() time.Time {
	if at != nil && at.p47NowFunc != nil {
		return at.p47NowFunc().UTC()
	}
	return time.Now().UTC()
}

// p47Sleep waits for d unless the trader stops early. Returns false if aborted
// by stopMonitorCh. Unit tests inject p47SleepFunc for zero-latency polling.
func (at *AutoTrader) p47Sleep(d time.Duration) bool {
	if d <= 0 {
		return true
	}
	if at != nil && at.p47SleepFunc != nil {
		return at.p47SleepFunc(d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	if at != nil && at.stopMonitorCh != nil {
		select {
		case <-timer.C:
			return true
		case <-at.stopMonitorCh:
			return false
		}
	}
	<-timer.C
	return true
}

func (at *AutoTrader) p47MakerPollDur() time.Duration {
	if at != nil && at.p47PollInterval > 0 {
		return at.p47PollInterval
	}
	return p47DefaultMakerPollInterval
}

func (at *AutoTrader) isP47H1Enabled() bool {
	if at == nil {
		return false
	}
	at.configMu.RLock()
	defer at.configMu.RUnlock()
	return at.config.StrategyConfig != nil && at.config.StrategyConfig.CoinSource.P47H1Enabled
}

func (at *AutoTrader) isMultiRouteEnabled() bool {
	if at == nil {
		return false
	}
	at.configMu.RLock()
	defer at.configMu.RUnlock()
	return at.config.StrategyConfig != nil && kernel.HasActiveLiveRouteBuckets(at.config.StrategyConfig.CoinSource)
}

func (at *AutoTrader) p47ExitModeEnabledForDecision(decision *kernel.Decision) bool {
	if decision != nil && decision.Route != nil && decision.Route.ExitMode == store.RouteExitModeP47TimeSL {
		return true
	}
	return at.p47ExitModeEnabled()
}

func (at *AutoTrader) p47MakerEntryEnabledForDecision(decision *kernel.Decision) bool {
	if decision != nil && decision.Route != nil {
		return decision.Route.MakerEntry
	}
	return at.p47MakerEntryEnabled()
}

func (at *AutoTrader) p47TimeExitDurationForDecision(decision *kernel.Decision) time.Duration {
	if decision != nil && decision.Route != nil && decision.Route.TimeExitHours > 0 {
		return time.Duration(decision.Route.TimeExitHours * float64(time.Hour))
	}
	return at.p47TimeExitDuration()
}

func (at *AutoTrader) p47ExitModeEnabled() bool {
	if at == nil {
		return false
	}
	at.configMu.RLock()
	defer at.configMu.RUnlock()
	return at.config.StrategyConfig != nil && at.config.StrategyConfig.RiskControl.P47ExitMode
}

func (at *AutoTrader) p47MakerEntryEnabled() bool {
	if at == nil {
		return false
	}
	at.configMu.RLock()
	defer at.configMu.RUnlock()
	if at.config.StrategyConfig == nil {
		return false
	}
	return at.config.StrategyConfig.CoinSource.P47H1Enabled &&
		at.config.StrategyConfig.RiskControl.P47MakerEntry
}

func (at *AutoTrader) p47WideTrailingEnabled() bool {
	return at.p47WideTrailingEnabledForLifecycle(nil)
}

func (at *AutoTrader) p47WideTrailingEnabledForLifecycle(lc *store.PositionLifecycle) bool {
	if at == nil {
		return false
	}
	at.configMu.RLock()
	var wideEnabled bool
	if at.config.StrategyConfig != nil {
		wideEnabled = at.config.StrategyConfig.RiskControl.P47WideTrailingEnabled
	}
	at.configMu.RUnlock()
	return (at.p47ExitModeEnabled() || (lc != nil && lc.ExitMode == store.LifecycleExitModeP47)) && wideEnabled
}

func (at *AutoTrader) p47TimeExitDurationForLifecycle(lc *store.PositionLifecycle) time.Duration {
	if at != nil && lc != nil && strings.TrimSpace(lc.BucketID) != "" {
		bucketID := strings.TrimSpace(lc.BucketID)
		at.configMu.RLock()
		if at.config.StrategyConfig != nil && len(at.config.StrategyConfig.CoinSource.Routes) > 0 {
			if rcfg, ok := at.config.StrategyConfig.CoinSource.Routes[bucketID]; ok {
				hours := rcfg.EffectiveTimeExitHours()
				at.configMu.RUnlock()
				if hours > 0 {
					return time.Duration(hours * float64(time.Hour))
				}
				return at.p47TimeExitDuration()
			}
			for k, rcfg := range at.config.StrategyConfig.CoinSource.Routes {
				if strings.EqualFold(strings.TrimSpace(k), bucketID) {
					hours := rcfg.EffectiveTimeExitHours()
					at.configMu.RUnlock()
					if hours > 0 {
						return time.Duration(hours * float64(time.Hour))
					}
					return at.p47TimeExitDuration()
				}
			}
		}
		at.configMu.RUnlock()
	}
	return at.p47TimeExitDuration()
}

func (at *AutoTrader) p47TimeExitDuration() time.Duration {
	hours := p47DefaultTimeExitHours
	if at != nil {
		at.configMu.RLock()
		if at.config.StrategyConfig != nil && at.config.StrategyConfig.RiskControl.P47TimeExitHours > 0 {
			hours = at.config.StrategyConfig.RiskControl.P47TimeExitHours
		}
		at.configMu.RUnlock()
	}
	return time.Duration(hours * float64(time.Hour))
}

func (at *AutoTrader) p47MakerTimeoutDuration() time.Duration {
	mins := p47DefaultMakerTimeoutMinutes
	if at != nil {
		at.configMu.RLock()
		if at.config.StrategyConfig != nil && at.config.StrategyConfig.RiskControl.P47MakerTimeoutMinutes > 0 {
			mins = at.config.StrategyConfig.RiskControl.P47MakerTimeoutMinutes
		}
		at.configMu.RUnlock()
	}
	return time.Duration(mins * float64(time.Minute))
}

type inFlightP47MakerSlot struct {
	seq  uint64
	side string
}

// registerInFlightP47Maker records an active in-flight P47 Post-Only maker
// entry by both lifecycle intent ID (when > 0) and normalized symbol+side,
// returning an idempotent cleanup closure. Tracking by symbol in memory ensures
// opposite-side and same-side opens on that symbol are blocked across the
// fill-wait window even when store persistence is nil or unavailable.
func (at *AutoTrader) registerInFlightP47Maker(intentID int64, symbol, side string) func() {
	if at == nil {
		return func() {}
	}
	normSym := normalizedDecisionSymbol(symbol)
	normSide := strings.ToLower(strings.TrimSpace(side))

	at.inFlightP47MakerMu.Lock()
	at.inFlightP47MakerSeq++
	seq := at.inFlightP47MakerSeq
	if intentID > 0 {
		if at.inFlightP47MakerIntents == nil {
			at.inFlightP47MakerIntents = make(map[int64]bool)
		}
		at.inFlightP47MakerIntents[intentID] = true
	}
	if normSym != "" && normSide != "" {
		if at.inFlightP47MakerSymbols == nil {
			at.inFlightP47MakerSymbols = make(map[string]inFlightP47MakerSlot)
		}
		at.inFlightP47MakerSymbols[normSym] = inFlightP47MakerSlot{seq: seq, side: normSide}
	}
	at.inFlightP47MakerMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			at.inFlightP47MakerMu.Lock()
			if intentID > 0 {
				delete(at.inFlightP47MakerIntents, intentID)
			}
			if normSym != "" {
				if cur, ok := at.inFlightP47MakerSymbols[normSym]; ok && cur.seq == seq {
					delete(at.inFlightP47MakerSymbols, normSym)
				}
			}
			at.inFlightP47MakerMu.Unlock()
		})
	}
}

func (at *AutoTrader) isInFlightP47MakerIntent(id int64) bool {
	if at == nil || id <= 0 {
		return false
	}
	at.inFlightP47MakerMu.Lock()
	defer at.inFlightP47MakerMu.Unlock()
	return at.inFlightP47MakerIntents[id]
}

// isActiveRestingMakerLifecycle reports whether lc is an active in-flight or
// persisted resting Post-Only maker entry intent that occupies a portfolio slot
// and symbol exclusivity lock.
func (at *AutoTrader) isActiveRestingMakerLifecycle(lc *store.PositionLifecycle) bool {
	return lc != nil && lc.State == store.LifecycleStateIntent &&
		(at.isInFlightP47MakerIntent(lc.ID) || strings.TrimSpace(lc.EntryOrderID) != "")
}

// activeRestingMakerCount returns the number of distinct normalized symbols
// currently occupied by an active/resting Post-Only maker entry intent (either
// in-memory in-flight or persisted with EntryOrderID != "" across restarts),
// excluding excludeSymbol and any symbol already counted in live positions.
func (at *AutoTrader) activeRestingMakerCount(excludeSymbol string, livePositionLists ...[]map[string]interface{}) int {
	if at == nil {
		return 0
	}
	excluded := make(map[string]bool)
	if normEx := normalizedDecisionSymbol(excludeSymbol); normEx != "" {
		excluded[normEx] = true
	}
	for _, positions := range livePositionLists {
		for _, pos := range positions {
			if pos == nil {
				continue
			}
			rawSym, _ := pos["symbol"].(string)
			normSym := normalizedDecisionSymbol(rawSym)
			if normSym == "" {
				continue
			}
			if findExistingPositionSide(rawSym, []map[string]interface{}{pos}) != "" {
				excluded[normSym] = true
			}
		}
	}

	restingSyms := make(map[string]bool)
	at.inFlightP47MakerMu.Lock()
	for sym, slot := range at.inFlightP47MakerSymbols {
		if sym != "" && slot.side != "" && !excluded[sym] {
			restingSyms[sym] = true
		}
	}
	at.inFlightP47MakerMu.Unlock()

	if at.store != nil {
		if active, err := at.store.Lifecycle().ListActiveByTrader(at.id); err == nil {
			for _, lc := range active {
				if !at.isActiveRestingMakerLifecycle(lc) {
					continue
				}
				sym := normalizedDecisionSymbol(lc.Symbol)
				if sym != "" && !excluded[sym] {
					restingSyms[sym] = true
				}
			}
		}
	}
	return len(restingSyms)
}

// pendingP47MakerIntentSide returns the lowercase side ("long" or "short") of
// any active/resting P47 Post-Only maker entry intent on symbol, or "" if none.
// It checks both in-memory in-flight maker entries and persisted resting maker
// intents (State == "intent" with a submitted EntryOrderID, e.g. across a
// restart within the maker timeout window).
func (at *AutoTrader) pendingP47MakerIntentSide(symbol string) string {
	if at == nil {
		return ""
	}
	normSym := normalizedDecisionSymbol(symbol)
	if normSym == "" {
		return ""
	}

	at.inFlightP47MakerMu.Lock()
	if slot, ok := at.inFlightP47MakerSymbols[normSym]; ok && slot.side != "" {
		at.inFlightP47MakerMu.Unlock()
		return slot.side
	}
	at.inFlightP47MakerMu.Unlock()

	if at.store != nil {
		if active, err := at.store.Lifecycle().ListActiveByTrader(at.id); err == nil {
			for _, lc := range active {
				if !at.isActiveRestingMakerLifecycle(lc) {
					continue
				}
				if normalizedDecisionSymbol(lc.Symbol) != normSym {
					continue
				}
				if side := strings.ToLower(strings.TrimSpace(lc.Side)); side != "" {
					return side
				}
				return "open"
			}
		}
	}
	return ""
}

// isP47Position reports whether symbol+side is governed by P47 right-tail exit
// mode (either strategy p47_exit_mode is enabled or the position's persisted
// open/intent lifecycle carries exit_mode == "p47").
func (at *AutoTrader) isP47Position(symbol, side string) (*store.PositionLifecycle, bool) {
	var lc *store.PositionLifecycle
	if at != nil && at.store != nil {
		normSym := market.Normalize(symbol)
		upperSide := strings.ToUpper(side)
		lc, _ = at.store.Lifecycle().OpenBySymbolSide(at.id, normSym, upperSide)
		if lc == nil {
			if intent, err := at.store.Lifecycle().OldestOpenIntent(at.id, normSym, upperSide); err == nil && intent != nil {
				lc = intent
			}
		}
	}
	if lc != nil && lc.ExitMode == store.LifecycleExitModeP47 {
		return lc, true
	}
	if at.p47ExitModeEnabled() {
		return lc, true
	}
	return lc, false
}

// nextP47UTCHourDelay returns the duration from now until 5 seconds past the
// next UTC top-of-the-hour so an H1-enabled trader always evaluates on the UTC
// hour regardless of ScanInterval phase offset.
func nextP47UTCHourDelay(now time.Time) time.Duration {
	u := now.UTC()
	nextHour := u.Truncate(time.Hour).Add(time.Hour).Add(5 * time.Second)
	d := nextHour.Sub(u)
	if d <= 0 {
		d = time.Second
	}
	return d
}

// validateP47StopLossPrice verifies stop-loss geometry for P47 right-tail exit
// mode (where TakeProfit is intentionally 0).
func validateP47StopLossPrice(action string, refPrice, stopLoss float64) error {
	if refPrice <= 0 || stopLoss <= 0 {
		return fmt.Errorf("reference price and stop loss must be positive")
	}
	switch action {
	case "open_long":
		if stopLoss >= refPrice {
			return fmt.Errorf("long stop loss %.8f must be below reference price %.8f", stopLoss, refPrice)
		}
	case "open_short":
		if stopLoss <= refPrice {
			return fmt.Errorf("short stop loss %.8f must be above reference price %.8f", stopLoss, refPrice)
		}
	default:
		return fmt.Errorf("unsupported open action %q", action)
	}
	return nil
}

func resolveP47StopDist(action string, refPrice, stopLoss, decisionStopDist float64) float64 {
	if decisionStopDist > 0 {
		return decisionStopDist
	}
	if refPrice > 0 && stopLoss > 0 {
		if action == "open_long" && refPrice > stopLoss {
			return refPrice - stopLoss
		}
		if action == "open_short" && stopLoss > refPrice {
			return stopLoss - refPrice
		}
	}
	return 0
}

func computeP47FillAnchoredStop(action string, fillPrice, stopDist, fallbackSL float64) float64 {
	if fillPrice > 0 && stopDist > 0 {
		if action == "open_long" {
			return fillPrice - stopDist
		}
		return fillPrice + stopDist
	}
	return fallbackSL
}

func (at *AutoTrader) resolveP47SymbolStepSize(symbol string) float64 {
	if at == nil {
		return 0
	}
	if sp, ok := at.trader.(interface {
		GetSymbolStepSize(string) (float64, error)
	}); ok {
		if step, err := sp.GetSymbolStepSize(symbol); err == nil && step > 0 {
			return step
		}
	}
	return 0
}

func (at *AutoTrader) quantizeP47FilledQty(symbol string, qty float64) float64 {
	if qty <= 0 {
		return 0
	}
	if step := at.resolveP47SymbolStepSize(symbol); step > 0 {
		steps := math.Floor((qty + 1e-12) / step)
		q := steps * step
		if q <= 0 {
			return 0
		}
		return q
	}
	return qty
}

func (at *AutoTrader) resolveP47MinNotional(symbol string) float64 {
	if mn, ok := at.trader.(interface {
		GetMinNotional(string) float64
	}); ok {
		if v := mn.GetMinNotional(symbol); v > 0 {
			return v
		}
	}
	if at != nil {
		at.configMu.RLock()
		if at.config.StrategyConfig != nil && at.config.StrategyConfig.RiskControl.MinPositionSize > 0 {
			v := at.config.StrategyConfig.RiskControl.MinPositionSize
			at.configMu.RUnlock()
			if v < p47DefaultMinNotionalUSD {
				return v
			}
			return p47DefaultMinNotionalUSD
		}
		at.configMu.RUnlock()
	}
	return p47DefaultMinNotionalUSD
}

// placeP47SizedStopLoss places an exchange-side algo stop-loss explicitly sized
// to filledQty (using SizedStopLossTrader when supported, falling back to
// SetStopLoss on basic Trader adapters).
func (at *AutoTrader) placeP47SizedStopLoss(symbol, posSide string, filledQty, stopPrice float64) (string, error) {
	if sized, ok := at.trader.(SizedStopLossTrader); ok {
		return sized.SetSizedStopLoss(symbol, posSide, filledQty, stopPrice)
	}
	if err := at.trader.SetStopLoss(symbol, posSide, filledQty, stopPrice); err != nil {
		return "", err
	}
	return "legacy-sl", nil
}

// finalizeP47OpenAfterFill runs under at.orderMu IMMEDIATELY AFTER fill
// confirmation (never before fill). It places the exchange-side algo SL sized
// to filledQty at fillPrice ∓ 2.0*ATR14(1h) and persists P47 time-exit & SL IDs.
// commitOpenCooldownAndQuota commits the 12h per-(bucket, symbol, direction)
// cooldown + hourly open quota (MultiRoute) or 12h per-(symbol, direction)
// cooldown (P47 H1) strictly AFTER an open order is accepted by the exchange
// (market fill confirmed or Post-Only GTX Maker order resting on the book).
func (at *AutoTrader) commitOpenCooldownAndQuota(decision *kernel.Decision, fallbackTime time.Time) {
	if at == nil || at.strategyEngine == nil || decision == nil {
		return
	}
	dir := openActionSide(decision.Action)
	if dir == "" && decision.Route != nil {
		dir = strings.ToLower(strings.TrimSpace(decision.Route.Direction))
	}
	if dir == "" && decision.P47H1 != nil {
		dir = strings.ToLower(strings.TrimSpace(decision.P47H1.Direction))
	}
	if dir == "" {
		return
	}
	if fallbackTime.IsZero() {
		fallbackTime = at.p47Now()
	}

	if rt := decision.Route; rt != nil {
		trigTime := rt.TriggerTime
		if trigTime.IsZero() {
			trigTime = rt.EvalHour
		}
		if trigTime.IsZero() {
			trigTime = fallbackTime
		}
		at.strategyEngine.RecordMultiRouteOpen(rt.BucketID, decision.Symbol, dir, trigTime)
		for _, cb := range rt.CoBuckets {
			if cb != "" && !strings.EqualFold(cb, rt.BucketID) {
				at.strategyEngine.RecordMultiRouteOpen(cb, decision.Symbol, dir, trigTime)
			}
		}
		return
	}

	if decision.P47H1 != nil || at.isP47H1Enabled() {
		trigTime := fallbackTime
		if decision.P47H1 != nil && !decision.P47H1.TriggerTime.IsZero() {
			trigTime = decision.P47H1.TriggerTime
		}
		at.strategyEngine.RecordP47H1Cooldown(decision.Symbol, dir, trigTime)
	}
}

func (at *AutoTrader) finalizeP47OpenAfterFill(
	intentID int64,
	entryOrderID string,
	decision *kernel.Decision,
	fillPrice float64,
	filledQty float64,
	fillTime time.Time,
) error {
	isLong := decision.Action == "open_long"
	posSide := "LONG"
	sideLower := "long"
	if !isLong {
		posSide = "SHORT"
		sideLower = "short"
	}

	fillTimeMs := fillTime.UTC().UnixMilli()
	at.setFirstSeenMs(decision.Symbol+"_"+sideLower, fillTimeMs)
	at.commitOpenCooldownAndQuota(decision, fillTime)

	if !at.p47ExitModeEnabledForDecision(decision) {
		// Maker entry paired with legacy exit mode: place standard SL + TP.
		if err := at.setStopLossWithRetry(decision.Symbol, posSide, filledQty, decision.StopLoss); err != nil {
			return at.closeUnprotectedPosition(decision.Symbol, sideLower, filledQty, fmt.Errorf("failed to set mandatory stop loss: %w", err))
		}
		if at.store != nil && intentID > 0 {
			_ = at.store.Lifecycle().UpdateStopConfirmed(intentID, true)
		}
		if decision.TakeProfit > 0 {
			if err := at.setTakeProfitWithRetry(decision.Symbol, posSide, filledQty, decision.TakeProfit); err != nil {
				return at.closeUnprotectedPosition(decision.Symbol, sideLower, filledQty, fmt.Errorf("failed to set mandatory take profit: %w", err))
			}
		}
		at.invalidateAccountCaches()
		if at.store != nil && intentID > 0 {
			_ = at.store.Lifecycle().MarkFilled(intentID, 0, fillPrice, filledQty, fillTimeMs, entryOrderID)
		}
		return nil
	}

	stopDist := resolveP47StopDist(decision.Action, decision.DecisionRefPrice, decision.StopLoss, decision.DecisionStopDist)
	slPrice := computeP47FillAnchoredStop(decision.Action, fillPrice, stopDist, decision.StopLoss)
	if slPrice <= 0 || (isLong && slPrice >= fillPrice) || (!isLong && slPrice <= fillPrice) {
		return at.closeUnprotectedPosition(decision.Symbol, sideLower, filledQty,
			fmt.Errorf("invalid P47 fill-anchored stop loss %.8f for %s fill %.8f (stopDist=%.8f)", slPrice, decision.Action, fillPrice, stopDist))
	}
	decision.StopLoss = slPrice
	decision.TakeProfit = 0

	slOrderID, err := at.placeP47SizedStopLossWithRetry(decision.Symbol, posSide, filledQty, slPrice)
	if err != nil {
		return at.closeUnprotectedPosition(decision.Symbol, sideLower, filledQty,
			fmt.Errorf("failed to set mandatory P47 sized stop loss: %w", err))
	}
	if at.store != nil && intentID > 0 {
		_ = at.store.Lifecycle().UpdateStopConfirmed(intentID, true)
	}
	at.invalidateAccountCaches()

	timeExitAt := fillTime.UTC().Add(at.p47TimeExitDurationForDecision(decision))
	timeExitAtMs := timeExitAt.UnixMilli()

	if at.store != nil && intentID > 0 {
		if err := at.store.Lifecycle().MarkFilled(intentID, 0, fillPrice, filledQty, fillTimeMs, entryOrderID); err != nil {
			at.logWarnf("⚠ [P47 Exit] failed to mark lifecycle %d filled: %v", intentID, err)
		}
		if err := at.store.Lifecycle().UpdateP47State(intentID, store.LifecycleExitModeP47, timeExitAtMs, slOrderID, slPrice); err != nil {
			at.logWarnf("⚠ [P47 Exit] failed to persist P47 state on lifecycle %d: %v", intentID, err)
		}
		if decision != nil && decision.Route != nil {
			_ = at.store.Lifecycle().UpdateRouteAttribution(intentID, decision.Route.BucketID, decision.Route.ShadowSignalID)
		}
	}

	logger.Infof("🛡️ [P47 Exit] ARMED %s %s: qty=%.6f fill=%.6f sl=%.6f (1R=%.6f, slOrderId=%s) time_exit_at=%s",
		decision.Symbol, posSide, filledQty, fillPrice, slPrice, stopDist, slOrderID, timeExitAt.Format(time.RFC3339))
	return nil
}

// confirmMarketFill queries actual executed quantity and average fill price
// immediately after a market OpenLong/OpenShort when p47_exit_mode is active.
//
// P2-T1 (MF-35): when the RESULT response or GetOrderStatus reports a
// terminal EXPIRED / CANCELED / REJECTED status with executedQty == 0 and a
// fresh book read confirms no position, the lifecycle intent is failed with
// "market_order_zero_fill_<status>" and ErrMarketZeroFill is returned so the
// caller never places an orphan STOP_MARKET order. (Previously a 0 executed
// quantity was silently replaced by plannedQty.)
func (at *AutoTrader) confirmMarketFill(order map[string]interface{}, intentID int64, symbol, sideLower string, plannedQty, fallbackPrice float64) (filledQty, fillPrice float64, orderIDStr string, err error) {
	filledQty = plannedQty
	fillPrice = fallbackPrice
	if order != nil {
		switch v := order["orderId"].(type) {
		case int64:
			if v > 0 {
				orderIDStr = fmt.Sprintf("%d", v)
			}
		case string:
			orderIDStr = v
		}
		if eq, ok := orderMapFloat(order, "executedQty"); ok && eq > 0 {
			filledQty = eq
		}
		if ap, ok := orderMapFloat(order, "avgPrice"); ok && ap > 0 {
			fillPrice = ap
		}
	}
	zeroStatus := ""
	if st, zero := terminalZeroFill(order); zero {
		zeroStatus = st
	}
	if orderIDStr != "" {
		if st, serr := at.trader.GetOrderStatus(symbol, orderIDStr); serr == nil && st != nil {
			if zs, zero := terminalZeroFill(st); zero {
				zeroStatus = zs
			} else {
				zeroStatus = ""
				if eq, ok := st["executedQty"].(float64); ok && eq > 0 {
					filledQty = eq
				}
				if ap, ok := st["avgPrice"].(float64); ok && ap > 0 {
					fillPrice = ap
				}
				return filledQty, fillPrice, orderIDStr, nil
			}
		}
	}
	fEntry, _, fQty, found, ferr := at.findFreshPosition(symbol, sideLower)
	if zeroStatus != "" && ferr == nil && (!found || fQty <= 0) {
		return 0, fillPrice, orderIDStr, at.failMarketZeroFill(intentID, symbol, sideLower, zeroStatus)
	}
	if ferr == nil && found {
		if fQty > 0 {
			filledQty = fQty
		}
		if fEntry > 0 {
			fillPrice = fEntry
		}
	}
	return filledQty, fillPrice, orderIDStr, nil
}

// executeP47MakerOpen executes a Post-Only (GTX) limit entry at the H1 entry
// reference price without holding orderMu across the fill-wait timeout window.
func (at *AutoTrader) executeP47MakerOpen(decision *kernel.Decision, actionRecord *store.DecisionAction) error {
	isLong := decision.Action == "open_long"
	orderSide := "BUY"
	posSide := "LONG"
	sideLower := "long"
	if !isLong {
		orderSide = "SELL"
		posSide = "SHORT"
		sideLower = "short"
	}

	makerTrader, ok := at.trader.(PostOnlyEntryTrader)
	if !ok {
		return fmt.Errorf("exchange trader %T does not support Post-Only (GTX) maker entry (no taker fallback)", at.trader)
	}

	entryRefPrice := decision.DecisionRefPrice
	if entryRefPrice <= 0 {
		return fmt.Errorf("P47 maker entry requires positive H1 entry reference price for %s (got %.8f)", decision.Symbol, entryRefPrice)
	}
	stopDist := resolveP47StopDist(decision.Action, entryRefPrice, decision.StopLoss, decision.DecisionStopDist)
	if stopDist <= 0 {
		return fmt.Errorf("P47 maker entry requires positive 1R stop distance for %s", decision.Symbol)
	}
	plannedSL := computeP47FillAnchoredStop(decision.Action, entryRefPrice, stopDist, decision.StopLoss)
	if err := validateP47StopLossPrice(decision.Action, entryRefPrice, plannedSL); err != nil {
		return err
	}

	// ── Step 1: Pre-checks & Post-Only GTX submission under orderMu ──────
	at.orderMu.Lock()
	positions, err := getFreshPositions(at.trader)
	if err != nil {
		at.orderMu.Unlock()
		return fmt.Errorf("failed to get positions: %w", err)
	}
	if err := at.checkSymbolOpenConflict(decision.Symbol, positions); err != nil {
		at.orderMu.Unlock()
		return err
	}
	if err := at.enforceMaxPositions(len(positions) + at.activeRestingMakerCount(decision.Symbol, positions)); err != nil {
		at.orderMu.Unlock()
		return err
	}

	balance, err := at.trader.GetBalance()
	if err != nil {
		at.orderMu.Unlock()
		return fmt.Errorf("failed to get account balance: %w", err)
	}
	availableBalance := 0.0
	if avail, ok := balance["availableBalance"].(float64); ok {
		availableBalance = avail
	}
	equity := 0.0
	if eq, ok := balance["totalEquity"].(float64); ok && eq > 0 {
		equity = eq
	} else if eq, ok := balance["totalWalletBalance"].(float64); ok && eq > 0 {
		equity = eq
	} else {
		equity = availableBalance
	}

	adjustedPositionSize, wasCapped := at.enforcePositionValueRatio(decision.PositionSizeUSD, equity, decision.Symbol)
	if wasCapped {
		decision.PositionSizeUSD = adjustedPositionSize
	}

	// [CODE ENFORCED] P1-T9: liquidation-safe leverage auto-clamp at the
	// maker limit price and the resolved 1R stop distance.
	if newLev, note := kernel.ClampLeverageForLiquidation(decision.Leverage, stopDist, entryRefPrice); note != "" {
		logger.Infof("  ⚠️ [P47 Maker] [Liquidation Clamp] %s %s", decision.Symbol, note)
		decision.PricingNotes = append(decision.PricingNotes, fmt.Sprintf("%s %s %s (execution)", decision.Action, decision.Symbol, note))
		decision.Leverage = newLev
		if actionRecord != nil {
			actionRecord.Leverage = newLev
		}
	}

	// [CODE ENFORCED] P1-T9: RiskControl.MaxMarginUsage caps the margin this
	// open may consume (no-op when max_margin_usage <= 0 or >= 1.0).
	usableMargin := at.applyMaxMarginUsage(decision.Symbol, equity, availableBalance, positions)

	marginFactor := marginOverheadFactor/float64(decision.Leverage) + makerFeeRateApprox
	maxAffordablePositionSize := usableMargin / marginFactor
	actualPositionSize := decision.PositionSizeUSD
	if actualPositionSize > maxAffordablePositionSize {
		adjustedSize := maxAffordablePositionSize * positionSizeSafetyFactor
		logger.Infof("  ⚠️ [P47 Maker] Position size %.2f exceeds max affordable %.2f, auto-reducing to %.2f",
			actualPositionSize, maxAffordablePositionSize, adjustedSize)
		actualPositionSize = adjustedSize
		decision.PositionSizeUSD = actualPositionSize
	}
	if err := at.enforceMinPositionSize(decision.PositionSizeUSD); err != nil {
		at.orderMu.Unlock()
		return err
	}

	quantity := actualPositionSize / entryRefPrice
	actionRecord.Quantity = quantity
	actionRecord.Price = entryRefPrice

	if err := at.trader.SetMarginMode(decision.Symbol, at.config.IsCrossMargin); err != nil {
		logger.Infof("  ⚠️ [P47 Maker] Failed to set margin mode: %v", err)
	}

	tpForIntent := decision.TakeProfit
	if at.p47ExitModeEnabledForDecision(decision) {
		tpForIntent = 0
	}
	intentID := at.recordLifecycleIntent(decision.Action, decision.Symbol, plannedSL, tpForIntent, entryRefPrice, quantity, decision.Leverage)
	if intentID > 0 && at.store != nil {
		if at.p47ExitModeEnabledForDecision(decision) {
			_ = at.store.Lifecycle().UpdateP47State(intentID, store.LifecycleExitModeP47, 0, "", plannedSL)
		}
		if decision.Route != nil {
			_ = at.store.Lifecycle().UpdateRouteAttribution(intentID, decision.Route.BucketID, decision.Route.ShadowSignalID)
		}
	}
	clientID := at.prepareLifecycleEntryClientID(intentID)
	clearInFlight := at.registerInFlightP47Maker(intentID, decision.Symbol, sideLower)
	defer clearInFlight()

	timeout := at.p47MakerTimeoutDuration()
	logger.Infof("📤 [P47 Maker] SUBMIT %s %s (%s) qty=%.6f @ ref=%.6f leverage=%dx timeout=%s (GTX Post-Only)",
		decision.Symbol, orderSide, posSide, quantity, entryRefPrice, decision.Leverage, timeout)

	var res *PostOnlyOrderResult
	if cidMaker, ok := at.trader.(PostOnlyClientOrderTrader); ok {
		res, err = cidMaker.PlacePostOnlyOrderWithClientID(decision.Symbol, orderSide, posSide, entryRefPrice, quantity, decision.Leverage, clientID)
	} else {
		res, err = makerTrader.PlacePostOnlyOrder(decision.Symbol, orderSide, posSide, entryRefPrice, quantity, decision.Leverage)
	}
	if err != nil {
		if binance.IsPostOnlyRejectError(err) || errors.Is(err, ErrPostOnlyRejected) {
			reason := fmt.Sprintf("post-only order rejected for %s %s @ %.6f (would cross book; signal abandoned, no taker fallback): %v",
				decision.Symbol, posSide, entryRefPrice, err)
			logger.Infof("🚫 [P47 Maker] REJECTED_POST_ONLY %s", reason)
			at.failLifecycleIntent(intentID, "post_only_rejected: "+err.Error())
			clearInFlight()
			at.orderMu.Unlock()
			return &MakerEntryAbandonedError{Reason: reason, Cause: ErrPostOnlyRejected}
		}
		if recovered, ok := at.recoverEntryOrderByClientID(decision.Symbol, clientID, err); ok {
			recID := strings.TrimSpace(fmt.Sprint(recovered["orderId"]))
			if recID == "" || recID == "<nil>" || recID == "0" {
				recID = ""
			}
			recPrice, _ := recovered["price"].(float64)
			if recPrice <= 0 {
				recPrice = entryRefPrice
			}
			recQty, _ := recovered["origQty"].(float64)
			if recQty <= 0 {
				recQty = quantity
			}
			recExecQty, _ := recovered["executedQty"].(float64)
			recAvgPrice, _ := recovered["avgPrice"].(float64)
			recStatus := strings.ToUpper(strings.TrimSpace(fmt.Sprint(recovered["status"])))
			if recID != "" {
				res = &PostOnlyOrderResult{
					OrderID:      recID,
					Symbol:       decision.Symbol,
					Side:         orderSide,
					PositionSide: posSide,
					Price:        recPrice,
					Quantity:     recQty,
					ExecutedQty:  recExecQty,
					AvgPrice:     recAvgPrice,
					Status:       recStatus,
				}
				err = nil
			}
		}
		if err != nil {
			logger.Infof("❌ [P47 Maker] SUBMIT_ERROR %s %s @ %.6f: %v", decision.Symbol, posSide, entryRefPrice, err)
			at.failLifecycleIntent(intentID, err.Error())
			clearInFlight()
			at.orderMu.Unlock()
			return fmt.Errorf("failed to place P47 post-only order for %s: %w", decision.Symbol, err)
		}
	}
	if res == nil || strings.TrimSpace(res.OrderID) == "" {
		at.failLifecycleIntent(intentID, "empty post-only order ID")
		clearInFlight()
		at.orderMu.Unlock()
		return fmt.Errorf("post-only order for %s returned empty order ID", decision.Symbol)
	}
	at.invalidateAccountCaches()

	orderID := strings.TrimSpace(res.OrderID)
	if parsedID, perr := strconv.ParseInt(orderID, 10, 64); perr == nil {
		actionRecord.OrderID = parsedID
	}
	if res.Quantity > 0 {
		quantity = res.Quantity
		actionRecord.Quantity = res.Quantity
	}
	if res.Price > 0 {
		entryRefPrice = res.Price
		actionRecord.Price = res.Price
	}
	if at.store != nil {
		if intentID > 0 {
			_ = at.store.Lifecycle().UpdateEntryOrderID(intentID, orderID)
		}
		_ = at.store.Order().RecordSystemOrderID(at.id, at.exchangeID, orderID, decision.Symbol, decision.Action, decision.Leverage)
	}

	curStatus := strings.ToUpper(strings.TrimSpace(res.Status))
	execQty := res.ExecutedQty
	avgPrice := res.AvgPrice
	if !(execQty <= 0 && (curStatus == "EXPIRED" || curStatus == "EXPIRED_IN_MATCH" || curStatus == "REJECTED")) {
		at.commitOpenCooldownAndQuota(decision, at.p47Now())
	}
	logger.Infof("📋 [P47 Maker] ACCEPTED %s orderId=%s status=%s executedQty=%.6f/%.6f price=%.6f",
		decision.Symbol, orderID, curStatus, execQty, quantity, entryRefPrice)
	at.orderMu.Unlock()

	// ── Step 2: Poll for fill confirmation without holding orderMu ───────
	submitTime := at.p47Now()
	deadline := submitTime.Add(timeout)
	pollInterval := at.p47MakerPollDur()

	isTerminalStatus := func(st string) bool {
		switch st {
		case "FILLED", "CANCELED", "CANCELLED", "EXPIRED", "EXPIRED_IN_MATCH", "REJECTED":
			return true
		default:
			return false
		}
	}

	for !isTerminalStatus(curStatus) && at.p47Now().Before(deadline) {
		waitDur := pollInterval
		if rem := deadline.Sub(at.p47Now()); rem < waitDur {
			waitDur = rem
		}
		if !at.p47Sleep(waitDur) {
			logger.Infof("⏹ [P47 Maker] Trader stopping while waiting on %s orderId=%s — cancelling resting order", decision.Symbol, orderID)
			break
		}
		stMap, sErr := at.trader.GetOrderStatus(decision.Symbol, orderID)
		if sErr != nil {
			logger.Infof("⚠️ [P47 Maker] POLL_WARN %s orderId=%s: %v", decision.Symbol, orderID, sErr)
			continue
		}
		nextStatus := strings.ToUpper(strings.TrimSpace(fmt.Sprint(stMap["status"])))
		nextQty, _ := stMap["executedQty"].(float64)
		nextAvg, _ := stMap["avgPrice"].(float64)
		if nextStatus != curStatus || math.Abs(nextQty-execQty) > 1e-12 {
			logger.Infof("🔄 [P47 Maker] TRANSITION %s orderId=%s: %s (%.6f) -> %s (%.6f/%.6f @ avg=%.6f)",
				decision.Symbol, orderID, curStatus, execQty, nextStatus, nextQty, quantity, nextAvg)
		}
		curStatus = nextStatus
		execQty = nextQty
		if nextAvg > 0 {
			avgPrice = nextAvg
		}
		if isTerminalStatus(curStatus) {
			break
		}
	}

	// ── Step 3: Finalize cancel / partial fill / full fill + SL under orderMu ──
	at.orderMu.Lock()
	defer func() {
		clearInFlight()
		at.orderMu.Unlock()
	}()

	// One authoritative status read before deciding whether to cancel.
	if !isTerminalStatus(curStatus) {
		if stMap, sErr := at.trader.GetOrderStatus(decision.Symbol, orderID); sErr == nil && stMap != nil {
			curStatus = strings.ToUpper(strings.TrimSpace(fmt.Sprint(stMap["status"])))
			if nq, ok := stMap["executedQty"].(float64); ok {
				execQty = nq
			}
			if na, ok := stMap["avgPrice"].(float64); ok && na > 0 {
				avgPrice = na
			}
		}
	}

	if !isTerminalStatus(curStatus) {
		logger.Infof("⏱️ [P47 Maker] TIMEOUT_CANCEL %s orderId=%s status=%s executedQty=%.6f/%.6f after %s — cancelling remainder",
			decision.Symbol, orderID, curStatus, execQty, quantity, timeout)
		cancelErr := makerTrader.CancelOrder(decision.Symbol, orderID)
		if cancelErr != nil {
			logger.Infof("⚠️ [P47 Maker] CancelOrder %s orderId=%s returned: %v (verifying authoritative status)",
				decision.Symbol, orderID, cancelErr)
		}
		// Always re-read authoritative post-cancel status in case a fill raced with CancelOrder.
		if stMap, sErr := at.trader.GetOrderStatus(decision.Symbol, orderID); sErr == nil && stMap != nil {
			curStatus = strings.ToUpper(strings.TrimSpace(fmt.Sprint(stMap["status"])))
			if nq, ok := stMap["executedQty"].(float64); ok {
				execQty = nq
			}
			if na, ok := stMap["avgPrice"].(float64); ok && na > 0 {
				avgPrice = na
			}
		}
		if !isTerminalStatus(curStatus) && cancelErr != nil {
			// Retry cancel once so a transient error does not leave a resting order behind.
			if retryErr := makerTrader.CancelOrder(decision.Symbol, orderID); retryErr == nil {
				curStatus = "CANCELED"
			}
			if stMap, sErr := at.trader.GetOrderStatus(decision.Symbol, orderID); sErr == nil && stMap != nil {
				curStatus = strings.ToUpper(strings.TrimSpace(fmt.Sprint(stMap["status"])))
				if nq, ok := stMap["executedQty"].(float64); ok {
					execQty = nq
				}
				if na, ok := stMap["avgPrice"].(float64); ok && na > 0 {
					avgPrice = na
				}
			}
		}
	}

	at.invalidateAccountCaches()

	if !isTerminalStatus(curStatus) {
		// Both CancelOrder attempts failed and the order remains non-terminal on
		// the exchange: do NOT call failLifecycleIntent! Keep State = "intent"
		// with EntryOrderID intact so reconcileP47RestingMakerIntents() retries
		// cancellation on the next 1-minute monitor tick.
		if execQty > 0 {
			fillPrice := avgPrice
			if fillPrice <= 0 {
				fillPrice = entryRefPrice
			}
			acceptedQty := at.quantizeP47FilledQty(decision.Symbol, execQty)
			if acceptedQty > 0 {
				slPrice := computeP47FillAnchoredStop(decision.Action, fillPrice, stopDist, plannedSL)
				if slPrice > 0 {
					var partialSLErr error
					if at.p47ExitModeEnabledForDecision(decision) {
						if slID, slErr := at.placeP47SizedStopLoss(decision.Symbol, posSide, acceptedQty, slPrice); slErr == nil {
							if at.store != nil && intentID > 0 {
								_ = at.store.Lifecycle().UpdateP47State(intentID, store.LifecycleExitModeP47, 0, slID, slPrice)
								_ = at.store.Lifecycle().UpdateStopConfirmed(intentID, true)
							}
						} else {
							partialSLErr = slErr
						}
					} else {
						if slErr := at.trader.SetStopLoss(decision.Symbol, posSide, acceptedQty, slPrice); slErr == nil {
							if at.store != nil && intentID > 0 {
								_ = at.store.Lifecycle().UpdateStopConfirmed(intentID, true)
							}
						} else {
							partialSLErr = slErr
						}
					}
					if partialSLErr != nil {
						// P1-T10: partial maker fill left without a stop (watchdog retries).
						at.emitRuntimeRiskAlert(riskAlertSLPlacementFailed, decision.Symbol, posSide,
							fmt.Sprintf("Stop-loss placement FAILED for partially filled maker entry (qty %.6f @ SL %.6f) — SL watchdog will retry", acceptedQty, slPrice),
							partialSLErr.Error())
					}
				}
			}
		}
		logger.Warnf("⚠️ [P47 Maker] CANCEL_RETRY_QUEUED %s orderId=%s remains non-terminal (%s, executedQty=%.6f/%.6f) after timeout cancel attempts — retaining intent %d for 1m reconciler",
			decision.Symbol, orderID, curStatus, execQty, quantity, intentID)
		return fmt.Errorf("post-only order %s for %s %s timed out after %s and cancel failed (status=%s executedQty=%.6f); intent retained for 1m reconciler",
			orderID, decision.Symbol, posSide, timeout, curStatus, execQty)
	}

	if execQty <= 0 {
		if curStatus == "EXPIRED" || curStatus == "EXPIRED_IN_MATCH" || curStatus == "REJECTED" {
			reason := fmt.Sprintf("post-only order %s for %s %s expired/rejected without fill (status=%s; signal abandoned)",
				orderID, decision.Symbol, posSide, curStatus)
			logger.Infof("🚫 [P47 Maker] REJECTED_POST_ONLY %s", reason)
			at.failLifecycleIntent(intentID, "post_only_rejected: "+curStatus)
			return &MakerEntryAbandonedError{Reason: reason, Cause: ErrPostOnlyRejected}
		}
		reason := fmt.Sprintf("post-only order %s for %s %s unfilled after %s (status=%s) — cancelled and abandoned (12h cooldown still applies)",
			orderID, decision.Symbol, posSide, timeout, curStatus)
		logger.Infof("🚫 [P47 Maker] ABANDONED_TIMEOUT %s", reason)
		at.failLifecycleIntent(intentID, "maker_timeout_unfilled")
		return &MakerEntryAbandonedError{Reason: reason}
	}

	fillPrice := avgPrice
	if fillPrice <= 0 {
		fillPrice = entryRefPrice
	}
	fillTime := at.p47Now()

	acceptedQty := at.quantizeP47FilledQty(decision.Symbol, execQty)
	minNotional := at.resolveP47MinNotional(decision.Symbol)
	isPartial := execQty+1e-9 < quantity

	if acceptedQty <= 0 || acceptedQty*fillPrice < minNotional {
		logger.Infof("⚠️ [P47 Maker] PARTIAL_BELOW_MIN_NOTIONAL %s orderId=%s execQty=%.8f quantized=%.8f notional=%.2f < min=%.2f — flattening dust and abandoning",
			decision.Symbol, orderID, execQty, acceptedQty, acceptedQty*fillPrice, minNotional)
		if isLong {
			_, _ = at.trader.CloseLong(decision.Symbol, execQty)
		} else {
			_, _ = at.trader.CloseShort(decision.Symbol, execQty)
		}
		at.invalidateAccountCaches()
		at.failLifecycleIntent(intentID, "partial_fill_below_min_notional")
		return &MakerEntryAbandonedError{
			Reason: fmt.Sprintf("post-only partial fill %.8f for %s (%.2f USDT) below min notional %.2f USDT — dust flattened",
				execQty, decision.Symbol, execQty*fillPrice, minNotional),
		}
	}

	if isPartial {
		logger.Infof("✅ [P47 Maker] PARTIAL_FILL_ACCEPTED %s %s orderId=%s filledQty=%.6f/%.6f @ %.6f (remainder cancelled; sizing SL strictly to filled qty)",
			decision.Symbol, posSide, orderID, acceptedQty, quantity, fillPrice)
	} else {
		logger.Infof("✅ [P47 Maker] FILL_CONFIRMED %s %s orderId=%s filledQty=%.6f @ %.6f",
			decision.Symbol, posSide, orderID, acceptedQty, fillPrice)
	}

	actionRecord.Quantity = acceptedQty
	actionRecord.Price = fillPrice

	// Record order/position for non-OrderSync adapters (OrderSync exchanges already
	// registered orderID via RecordSystemOrderID above).
	at.recordAndConfirmOrder(map[string]interface{}{
		"orderId": orderID,
		"symbol":  decision.Symbol,
		"status":  "FILLED",
	}, decision.Symbol, decision.Action, acceptedQty, fillPrice, decision.Leverage, 0)

	// Place sized exchange-side SL strictly AFTER fill confirmation.
	return at.finalizeP47OpenAfterFill(intentID, orderID, decision, fillPrice, acceptedQty, fillTime)
}

// ============================================================================
// P47 Right-Tail Monitor: 12h Time Exit, SL Reconciliation & Optional Wide Trail
// ============================================================================

type p47WideTrailEval struct {
	Side       string  // "long" | "short"
	EntryPrice float64 // position entry price
	MarkPrice  float64 // current mark price
	PeakPrice  float64 // favorable extreme observed so far
	InitialSL  float64 // initial 1R stop-loss price (1R = |EntryPrice - InitialSL|)
	ActiveStop float64 // current working stop price (0 => InitialSL)
}

type p47WideTrailDecision struct {
	Triggered bool
	NewStop   float64
	PeakR     float64
	CurR      float64
	Reason    string
}

// evaluateP47WideTrail implements the optional wide trailing rule
// (p47_wide_trailing_enabled, default OFF): activate at >= 2.0R, trail 1.0R.
func evaluateP47WideTrail(ev p47WideTrailEval) p47WideTrailDecision {
	long := strings.EqualFold(ev.Side, "long")
	var dist float64
	if long {
		dist = ev.EntryPrice - ev.InitialSL
	} else {
		dist = ev.InitialSL - ev.EntryPrice
	}
	if dist <= 0 || ev.EntryPrice <= 0 || ev.MarkPrice <= 0 {
		return p47WideTrailDecision{}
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
	dec := p47WideTrailDecision{PeakR: peakR, CurR: curR}
	if peakR < p47WideTrailStartR {
		return dec
	}

	active := ev.ActiveStop
	if active <= 0 {
		active = ev.InitialSL
	}

	var candidate float64
	if long {
		candidate = peak - p47WideTrailOffsetR*dist
		if candidate <= active+p47WideTrailStopEpsilonR*dist {
			return dec
		}
		if candidate >= ev.MarkPrice {
			return dec
		}
	} else {
		candidate = peak + p47WideTrailOffsetR*dist
		if candidate >= active-p47WideTrailStopEpsilonR*dist {
			return dec
		}
		if candidate <= ev.MarkPrice {
			return dec
		}
	}

	dec.Triggered = true
	dec.NewStop = candidate
	dec.Reason = fmt.Sprintf("P47 wide trail at peak %.2fR (trail %.1fR)", peakR, p47WideTrailOffsetR)
	return dec
}

// deriveP47FillTimeMs determines the authoritative fill timestamp (ms UTC) for
// a P47 position, surviving backend restarts even if TimeExitAt was not yet saved.
func (at *AutoTrader) deriveP47FillTimeMs(symbol, side string, pos map[string]interface{}, lc *store.PositionLifecycle) int64 {
	if lc != nil && lc.EntryTime > 0 {
		return lc.EntryTime
	}
	if at.store != nil {
		if bp, err := at.store.Position().GetOpenPositionBySymbol(at.id, market.Normalize(symbol), strings.ToUpper(side)); err == nil && bp != nil && bp.EntryTime > 0 {
			return bp.EntryTime
		}
	}
	if pos != nil {
		if ct, ok := pos["createdTime"].(int64); ok && ct > 0 {
			return ct
		}
		if ut, ok := pos["updateTime"].(int64); ok && ut > 0 {
			return ut
		}
	}
	if lc != nil && !lc.CreatedAt.IsZero() {
		return lc.CreatedAt.UTC().UnixMilli()
	}
	posKey := symbol + "_" + strings.ToLower(side)
	return at.getOrSetFirstSeenMs(posKey, at.p47Now().UnixMilli())
}

func matchingP47StopOrders(orders []OpenOrder, side string) []OpenOrder {
	wantSide := strings.ToUpper(strings.TrimSpace(side))
	var matches []OpenOrder
	for _, o := range orders {
		typ := strings.ToUpper(strings.TrimSpace(o.Type))
		if typ != "STOP_MARKET" && typ != "STOP" {
			continue
		}
		ps := strings.ToUpper(strings.TrimSpace(o.PositionSide))
		if ps != "" && ps != "BOTH" && ps != wantSide {
			continue
		}
		matches = append(matches, o)
	}
	return matches
}

func (at *AutoTrader) cancelP47StopOrdersForSide(symbol, side string) error {
	if sideCanceler, ok := at.trader.(interface {
		CancelStopLossOrdersForSide(symbol, positionSide string) error
	}); ok {
		return sideCanceler.CancelStopLossOrdersForSide(symbol, strings.ToUpper(side))
	}
	return at.trader.CancelStopLossOrders(symbol)
}

// checkP47PositionExit manages one open position under P47 right-tail exit mode:
//  1. Enforces the 12h (configurable) post-fill market time exit.
//  2. Reconciles the exchange-side algo SL order after restarts without duplicating.
//  3. Applies optional >=2R / 1R wide trailing ONLY when p47_wide_trailing_enabled=true.
func (at *AutoTrader) checkP47PositionExit(pos map[string]interface{}) {
	if at == nil || pos == nil {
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
	if symbol == "" || side == "" || entryPrice <= 0 || quantity <= 0 {
		return
	}
	sideLower := strings.ToLower(side)
	posSide := strings.ToUpper(side)
	isLong := sideLower == "long"

	var lc *store.PositionLifecycle
	if at.store != nil {
		normSym := market.Normalize(symbol)
		lc, _ = at.store.Lifecycle().OpenBySymbolSide(at.id, normSym, posSide)
		if lc == nil {
			if intent, err := at.store.Lifecycle().OldestOpenIntent(at.id, normSym, posSide); err == nil && intent != nil {
				if at.isActiveRestingMakerLifecycle(intent) {
					return
				}
				lc = intent
			}
		}
	}

	now := at.p47Now()
	nowMs := now.UnixMilli()
	timeExitDur := at.p47TimeExitDurationForLifecycle(lc)

	// 1. Resolve or derive time-exit deadline from fill time (restart safety).
	var timeExitAtMs int64
	if lc != nil && lc.TimeExitAt > 0 {
		timeExitAtMs = lc.TimeExitAt
	} else {
		fillTimeMs := at.deriveP47FillTimeMs(symbol, sideLower, pos, lc)
		timeExitAtMs = fillTimeMs + timeExitDur.Milliseconds()
		if lc != nil && at.store != nil {
			_ = at.store.Lifecycle().UpdateP47State(lc.ID, store.LifecycleExitModeP47, timeExitAtMs, lc.SLOrderID, lc.StopLoss)
			lc.ExitMode = store.LifecycleExitModeP47
			lc.TimeExitAt = timeExitAtMs
		}
	}

	// 2. Time Exit check (default 12h after fill -> market close).
	if timeExitAtMs > 0 && nowMs >= timeExitAtMs {
		at.orderMu.Lock()
		fEntry, fMark, fQty, found, ferr := at.findFreshPosition(symbol, sideLower)
		if ferr != nil {
			at.orderMu.Unlock()
			logger.Infof("⚠️ [P47 Time Exit] %s %s fresh position check failed: %v (will retry next tick)", symbol, sideLower, ferr)
			return
		}
		if !found || fQty <= 0 {
			at.ClearPeakPnLCache(symbol, sideLower)
			at.orderMu.Unlock()
			return
		}
		if fEntry > 0 {
			entryPrice = fEntry
		}
		if fMark > 0 {
			markPrice = fMark
		}
		quantity = fQty

		logger.Infof("⏰ [P47 Time Exit] %s %s reached time-exit deadline (%s; entry=%.6f mark=%.6f qty=%.6f) — closing at market",
			symbol, posSide, time.UnixMilli(timeExitAtMs).UTC().Format(time.RFC3339), entryPrice, markPrice, quantity)

		var closeOrder map[string]interface{}
		var closeErr error
		closeAction := "close_long"
		if isLong {
			closeOrder, closeErr = at.trader.CloseLong(symbol, 0)
		} else {
			closeAction = "close_short"
			closeOrder, closeErr = at.trader.CloseShort(symbol, 0)
		}
		if closeErr != nil {
			at.orderMu.Unlock()
			logger.Infof("❌ [P47 Time Exit] market close failed for %s %s: %v (will retry next tick)", symbol, posSide, closeErr)
			return
		}
		_ = at.cancelP47StopOrdersForSide(symbol, posSide)
		at.invalidateAccountCaches()
		at.ClearPeakPnLCache(symbol, sideLower)
		at.recordFullClose(symbol, sideLower, now)
		if closeOrder != nil {
			at.recordAndConfirmOrder(closeOrder, symbol, closeAction, quantity, markPrice, 0, entryPrice)
		}
		at.orderMu.Unlock()
		logger.Infof("✅ [P47 Time Exit] %s %s closed at market", symbol, posSide)
		return
	}

	// 3. Reconcile exchange-side SL order (never duplicate an existing working SL).
	openOrders, oErr := at.trader.GetOpenOrders(symbol)
	if oErr != nil {
		logger.Infof("⚠️ [P47 Reconcile] %s %s open-order query failed: %v (skipping SL reconciliation this tick)", symbol, posSide, oErr)
		return
	}
	slMatches := matchingP47StopOrders(openOrders, posSide)

	targetSL := 0.0
	if lc != nil {
		if lc.ProtectorStopPrice > 0 {
			targetSL = lc.ProtectorStopPrice
		} else if lc.StopLoss > 0 {
			targetSL = lc.StopLoss
		}
	}

	if len(slMatches) > 0 {
		// Reconcile persisted SLOrderID against existing exchange SL without duplicating.
		chosen := slMatches[0]
		if lc != nil && lc.SLOrderID != "" {
			for _, m := range slMatches {
				if m.OrderID == lc.SLOrderID {
					chosen = m
					break
				}
			}
		}

		// P2-T1 (MF-35 / C-F08): if a fixed-size P47 stop drifted from live
		// positionAmt by more than half a step (e.g. manual partial trim on
		// Binance, which would reject -2022 at trigger time, or manual add),
		// refresh live qty under orderMu, cancel the stale stop and place a
		// resized stop.
		stepSize := at.resolveP47SymbolStepSize(symbol)
		resizeSL := targetSL
		if resizeSL <= 0 && chosen.StopPrice > 0 {
			resizeSL = chosen.StopPrice
		}
		if resizeSL > 0 && p47SizedStopNeedsResize(chosen.Quantity, quantity, stepSize) {
			at.orderMu.Lock()
			_, fMark, fQty, found, ferr := at.findFreshPosition(symbol, sideLower)
			if ferr == nil && found && fQty > 0 {
				qQty := at.quantizeP47FilledQty(symbol, fQty)
				if qQty <= 0 {
					qQty = fQty
				}
				reOrders, reErr := at.trader.GetOpenOrders(symbol)
				if reErr == nil {
					reMatches := matchingP47StopOrders(reOrders, posSide)
					if len(reMatches) > 0 {
						reChosen := reMatches[0]
						for _, m := range reMatches {
							if (lc != nil && lc.SLOrderID != "" && m.OrderID == lc.SLOrderID) || m.OrderID == chosen.OrderID {
								reChosen = m
								break
							}
						}
						if p47SizedStopNeedsResize(reChosen.Quantity, qQty, stepSize) {
							refMark := markPrice
							if fMark > 0 {
								refMark = fMark
							}
							breached := (isLong && refMark > 0 && refMark <= resizeSL) || (!isLong && refMark > 0 && refMark >= resizeSL)
							if breached {
								logger.Infof("🚨 [P47 Reconcile] %s %s drifted SL (stopQty=%.6f liveQty=%.6f) and mark %.6f already breached stop %.6f — closing at market",
									symbol, posSide, reChosen.Quantity, qQty, refMark, resizeSL)
								_ = at.emergencyClosePositionAndVerify(symbol, sideLower, 0)
								at.orderMu.Unlock()
								return
							}
							cancelErr := at.cancelP47StopOrdersForSide(symbol, posSide)
							if cancelErr != nil && errors.Is(cancelErr, binance.ErrStopListFailed) {
								logger.Infof("⚠️ [P47 Reconcile] %s %s stop list failed before resize (%v) — existing stop intact",
									symbol, posSide, cancelErr)
							} else {
								if lc != nil && at.store != nil {
									_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, false)
									lc.StopConfirmed = false
								}
								newSLID, slErr := at.placeP47SizedStopLossWithRetry(symbol, posSide, qQty, resizeSL)
								if slErr != nil {
									logger.Infof("⚠️ [P47 Reconcile] failed to place resized SL for %s %s qty=%.6f @ %.6f: %v",
										symbol, posSide, qQty, resizeSL, slErr)
									at.emitRuntimeRiskAlert(riskAlertSLRestoreFailed, symbol, posSide,
										fmt.Sprintf("P47 reconcile FAILED to place resized stop-loss (qty %.6f @ %.6f) — position is NAKED (retrying every 1m)", qQty, resizeSL),
										slErr.Error())
									at.orderMu.Unlock()
									return
								}
								oldID := reChosen.OrderID
								chosen = OpenOrder{
									OrderID:      newSLID,
									Symbol:       symbol,
									PositionSide: posSide,
									Type:         reChosen.Type,
									StopPrice:    resizeSL,
									Quantity:     qQty,
									Status:       "NEW",
								}
								quantity = qQty
								logger.Infof("🔄 [P47 Reconcile] Resized exchange SL %s -> %s for %s %s qty %.6f -> %.6f @ %.6f",
									oldID, newSLID, symbol, posSide, reChosen.Quantity, qQty, resizeSL)
							}
						}
					}
				}
			}
			at.orderMu.Unlock()
		}

		if lc != nil && at.store != nil && !lc.StopConfirmed {
			_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, true)
			lc.StopConfirmed = true
		}
		if lc != nil && at.store != nil && (lc.SLOrderID != chosen.OrderID || lc.ExitMode != store.LifecycleExitModeP47) {
			slToSave := lc.StopLoss
			if slToSave <= 0 && chosen.StopPrice > 0 {
				slToSave = chosen.StopPrice
			}
			_ = at.store.Lifecycle().UpdateP47State(lc.ID, store.LifecycleExitModeP47, timeExitAtMs, chosen.OrderID, slToSave)
			lc.SLOrderID = chosen.OrderID
			lc.ExitMode = store.LifecycleExitModeP47
			if lc.StopLoss <= 0 && slToSave > 0 {
				lc.StopLoss = slToSave
			}
			logger.Infof("🔄 [P47 Reconcile] Reconciled existing exchange SL order %s for %s %s @ %.6f",
				chosen.OrderID, symbol, posSide, chosen.StopPrice)
		}
	} else if targetSL > 0 {
		// Missing working SL on exchange: restore sized SL under orderMu (or market-close if already breached).
		at.orderMu.Lock()
		fEntry, fMark, fQty, found, ferr := at.findFreshPosition(symbol, sideLower)
		if ferr == nil && found && fQty > 0 {
			// Re-verify open orders under lock so two ticks never double-place.
			reOrders, reErr := at.trader.GetOpenOrders(symbol)
			if reErr == nil && len(matchingP47StopOrders(reOrders, posSide)) == 0 {
				refMark := markPrice
				if fMark > 0 {
					refMark = fMark
				}
				breached := (isLong && refMark > 0 && refMark <= targetSL) || (!isLong && refMark > 0 && refMark >= targetSL)
				if breached {
					logger.Infof("🚨 [P47 Reconcile] %s %s missing exchange SL and mark %.6f already breached stop %.6f — closing at market",
						symbol, posSide, refMark, targetSL)
					_ = at.emergencyClosePositionAndVerify(symbol, sideLower, 0)
					at.orderMu.Unlock()
					return
				}
				slID, slErr := at.placeP47SizedStopLoss(symbol, posSide, fQty, targetSL)
				if slErr != nil {
					logger.Infof("⚠️ [P47 Reconcile] failed to restore sized SL for %s %s @ %.6f: %v", symbol, posSide, targetSL, slErr)
					at.emitRuntimeRiskAlert(riskAlertSLRestoreFailed, symbol, posSide,
						fmt.Sprintf("P47 reconcile FAILED to restore missing sized stop-loss @ %.6f — position is NAKED (retrying every 1m)", targetSL),
						slErr.Error())
				} else {
					if lc != nil && at.store != nil {
						_ = at.store.Lifecycle().UpdateP47State(lc.ID, store.LifecycleExitModeP47, timeExitAtMs, slID, lc.StopLoss)
						_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, true)
						lc.SLOrderID = slID
						lc.StopConfirmed = true
					}
					logger.Infof("🛡️ [P47 Reconcile] Restored missing sized SL (id=%s) for %s %s qty=%.6f @ %.6f (entry=%.6f)",
						slID, symbol, posSide, fQty, targetSL, fEntry)
				}
			}
		}
		at.orderMu.Unlock()
	}

	// 4. Optional Wide Trailing (activate >= 2.0R, trail 1.0R) — default OFF.
	if !at.p47WideTrailingEnabledForLifecycle(lc) || lc == nil || lc.StopLoss <= 0 || markPrice <= 0 {
		return
	}
	dec := evaluateP47WideTrail(p47WideTrailEval{
		Side:       sideLower,
		EntryPrice: entryPrice,
		MarkPrice:  markPrice,
		PeakPrice:  lc.PeakPrice,
		InitialSL:  lc.StopLoss,
		ActiveStop: lc.ProtectorStopPrice,
	})
	if !dec.Triggered || dec.NewStop <= 0 {
		return
	}

	at.orderMu.Lock()
	defer at.orderMu.Unlock()

	fEntry, fMark, fQty, found, ferr := at.findFreshPosition(symbol, sideLower)
	if ferr != nil || !found || fQty <= 0 {
		return
	}
	if fEntry > 0 {
		entryPrice = fEntry
	}
	if fMark > 0 {
		markPrice = fMark
	}
	contractPrice, pErr := at.trader.GetMarketPrice(symbol)
	if pErr != nil || !at.stopSafeAgainstPrices(symbol, sideLower, dec.NewStop, markPrice, contractPrice) {
		logger.Infof("⚠️ [P47 Wide Trail] %s %s skipping stop %.6f (mark=%.6f contract=%.6f err=%v) — keeping existing stop",
			symbol, posSide, dec.NewStop, markPrice, contractPrice, pErr)
		return
	}
	if err := at.cancelP47StopOrdersForSide(symbol, posSide); err != nil {
		if errors.Is(err, binance.ErrStopListFailed) {
			logger.Infof("⚠️ [P47 Wide Trail] %s %s stop list failed (%v) — existing stop intact", symbol, posSide, err)
			return
		}
	}
	if at.store != nil {
		_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, false)
	}
	newSLID, slErr := at.placeP47SizedStopLoss(symbol, posSide, fQty, dec.NewStop)
	if slErr != nil {
		logger.Infof("🚨 [P47 Wide Trail] %s %s trailed stop placement failed (%v) — emergency closing", symbol, posSide, slErr)
		_ = at.emergencyClosePositionAndVerify(symbol, sideLower, 0)
		return
	}
	if at.store != nil {
		_ = at.store.Lifecycle().UpdateProtector(lc.ID, 2, dec.NewStop, math.Max(dec.PeakR, lc.ProtectorPeakR))
		_ = at.store.Lifecycle().UpdateP47State(lc.ID, store.LifecycleExitModeP47, timeExitAtMs, newSLID, lc.StopLoss)
		_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, true)
	}
	logger.Infof("🛡️ [P47 Wide Trail] %s %s stop ratcheted to %.6f (slOrderId=%s, peak=%.2fR)",
		symbol, posSide, dec.NewStop, newSLID, dec.PeakR)
}

// reconcileP47RestingMakerIntents recovers any orphaned resting Post-Only GTX
// entry intent after a backend restart (cancelling expired remainders and
// arming SL + time-exit for any partial/full fill that occurred while down).
func (at *AutoTrader) reconcileP47RestingMakerIntents() {
	if at == nil || at.store == nil {
		return
	}
	active, err := at.store.Lifecycle().ListActiveByTrader(at.id)
	if err != nil {
		return
	}
	now := at.p47Now()
	timeout := at.p47MakerTimeoutDuration()

	for _, lc := range active {
		if lc.State != store.LifecycleStateIntent || strings.TrimSpace(lc.EntryOrderID) == "" {
			continue
		}
		if at.isInFlightP47MakerIntent(lc.ID) {
			continue
		}

		stMap, sErr := at.trader.GetOrderStatus(lc.Symbol, lc.EntryOrderID)
		if sErr != nil {
			continue
		}
		status := strings.ToUpper(strings.TrimSpace(fmt.Sprint(stMap["status"])))
		execQty, _ := stMap["executedQty"].(float64)
		avgPrice, _ := stMap["avgPrice"].(float64)
		age := now.Sub(lc.CreatedAt)

		isTerminalMakerStatus := func(st string) bool {
			return st == "FILLED" || st == "CANCELED" || st == "CANCELLED" ||
				st == "EXPIRED" || st == "EXPIRED_IN_MATCH" || st == "REJECTED"
		}
		isTerminal := isTerminalMakerStatus(status)
		if !isTerminal && age < timeout {
			// Still within timeout window after restart: leave resting until filled or timed out.
			continue
		}

		at.orderMu.Lock()
		if !isTerminal {
			var cancelErr error
			if canceller, ok := at.trader.(PostOnlyEntryTrader); ok {
				logger.Infof("⏱️ [P47 Reconcile] Cancelling expired resting maker order %s for %s (age=%s >= %s)",
					lc.EntryOrderID, lc.Symbol, age.Round(time.Second), timeout)
				cancelErr = canceller.CancelOrder(lc.Symbol, lc.EntryOrderID)
				at.invalidateAccountCaches()
			} else {
				cancelErr = fmt.Errorf("trader %T does not support PostOnlyEntryTrader.CancelOrder", at.trader)
			}
			if stAfter, err2 := at.trader.GetOrderStatus(lc.Symbol, lc.EntryOrderID); err2 == nil && stAfter != nil {
				status = strings.ToUpper(strings.TrimSpace(fmt.Sprint(stAfter["status"])))
				if nq, ok := stAfter["executedQty"].(float64); ok {
					execQty = nq
				}
				if na, ok := stAfter["avgPrice"].(float64); ok && na > 0 {
					avgPrice = na
				}
			}
			if !isTerminalMakerStatus(status) && cancelErr == nil {
				status = "CANCELED"
			}
			isTerminal = isTerminalMakerStatus(status)
		}

		if !isTerminal {
			// CancelOrder failed again: retain State = "intent" so the next 1m
			// tick retries cancellation, while ensuring any partial fill is SL-covered.
			if execQty > 0 {
				fillPrice := avgPrice
				if fillPrice <= 0 {
					fillPrice = lc.PlannedEntryPrice
				}
				sideLower := strings.ToLower(lc.Side)
				action := "open_long"
				if sideLower == "short" {
					action = "open_short"
				}
				acceptedQty := at.quantizeP47FilledQty(lc.Symbol, execQty)
				stopDist := resolveP47StopDist(action, lc.PlannedEntryPrice, lc.StopLoss, 0)
				slPrice := computeP47FillAnchoredStop(action, fillPrice, stopDist, lc.StopLoss)
				if acceptedQty > 0 && slPrice > 0 {
					if openOrders, oErr := at.trader.GetOpenOrders(lc.Symbol); oErr == nil {
						matches := matchingP47StopOrders(openOrders, lc.Side)
						if len(matches) == 0 {
							if lc.ExitMode == store.LifecycleExitModeP47 || at.p47ExitModeEnabled() {
								if placedID, pErr := at.placeP47SizedStopLoss(lc.Symbol, lc.Side, acceptedQty, slPrice); pErr == nil {
									_ = at.store.Lifecycle().UpdateP47State(lc.ID, store.LifecycleExitModeP47, 0, placedID, slPrice)
									_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, true)
								}
							} else if sErr := at.trader.SetStopLoss(lc.Symbol, lc.Side, acceptedQty, slPrice); sErr == nil {
								_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, true)
							}
						}
					}
				}
			}
			at.orderMu.Unlock()
			logger.Warnf("⚠️ [P47 Reconcile] Expired maker order %s for %s still non-terminal (%s, executedQty=%.6f); keeping intent %d for next tick cancel retry",
				lc.EntryOrderID, lc.Symbol, status, execQty, lc.ID)
			continue
		}

		if execQty <= 0 {
			_ = at.store.Lifecycle().MarkFailed(lc.ID, fmt.Sprintf("reconciled_unfilled_%s", strings.ToLower(status)))
			at.orderMu.Unlock()
			logger.Infof("🚫 [P47 Reconcile] Marked unfilled resting maker intent %d (%s orderId=%s status=%s) as failed",
				lc.ID, lc.Symbol, lc.EntryOrderID, status)
			continue
		}

		fillPrice := avgPrice
		if fillPrice <= 0 {
			fillPrice = lc.PlannedEntryPrice
		}
		sideLower := strings.ToLower(lc.Side)
		action := "open_long"
		if sideLower == "short" {
			action = "open_short"
		}
		acceptedQty := at.quantizeP47FilledQty(lc.Symbol, execQty)
		minNotional := at.resolveP47MinNotional(lc.Symbol)
		if acceptedQty <= 0 || acceptedQty*fillPrice < minNotional {
			if sideLower == "long" {
				_, _ = at.trader.CloseLong(lc.Symbol, execQty)
			} else {
				_, _ = at.trader.CloseShort(lc.Symbol, execQty)
			}
			at.invalidateAccountCaches()
			_ = at.store.Lifecycle().MarkFailed(lc.ID, "reconciled_partial_below_min_notional")
			at.orderMu.Unlock()
			continue
		}

		p47Exit := lc.ExitMode == store.LifecycleExitModeP47 || at.p47ExitModeEnabled()
		stopDist := resolveP47StopDist(action, lc.PlannedEntryPrice, lc.StopLoss, 0)
		slPrice := computeP47FillAnchoredStop(action, fillPrice, stopDist, lc.StopLoss)
		fillTimeMs := lc.CreatedAt.UTC().UnixMilli()
		timeExitAtMs := fillTimeMs + at.p47TimeExitDurationForLifecycle(lc).Milliseconds()

		// Check if an exchange SL already exists before placing one (re-sizing if partial fill grew).
		slOrderID := lc.SLOrderID
		slConfirmed := false
		if openOrders, oErr := at.trader.GetOpenOrders(lc.Symbol); oErr == nil {
			matches := matchingP47StopOrders(openOrders, lc.Side)
			if len(matches) > 0 && (matches[0].Quantity <= 0 || math.Abs(matches[0].Quantity-acceptedQty) <= 1e-6) {
				slOrderID = matches[0].OrderID
				slConfirmed = true
			} else {
				if len(matches) > 0 {
					_ = at.cancelP47StopOrdersForSide(lc.Symbol, lc.Side)
				}
				if slPrice > 0 {
					if p47Exit {
						if placedID, pErr := at.placeP47SizedStopLoss(lc.Symbol, lc.Side, acceptedQty, slPrice); pErr == nil {
							slOrderID = placedID
							slConfirmed = true
						}
					} else if sErr := at.trader.SetStopLoss(lc.Symbol, lc.Side, acceptedQty, slPrice); sErr == nil {
						slConfirmed = true
					}
				}
			}
		}
		if !p47Exit && lc.TakeProfit > 0 {
			_ = at.trader.SetTakeProfit(lc.Symbol, lc.Side, acceptedQty, lc.TakeProfit)
		}
		_ = at.store.Lifecycle().MarkFilled(lc.ID, 0, fillPrice, acceptedQty, fillTimeMs, lc.EntryOrderID)
		if p47Exit {
			_ = at.store.Lifecycle().UpdateP47State(lc.ID, store.LifecycleExitModeP47, timeExitAtMs, slOrderID, slPrice)
		}
		if slConfirmed {
			_ = at.store.Lifecycle().UpdateStopConfirmed(lc.ID, true)
		} else if slPrice > 0 {
			// P1-T10: reconciled maker fill is live without a confirmed stop.
			at.emitRuntimeRiskAlert(riskAlertSLPlacementFailed, lc.Symbol, lc.Side,
				fmt.Sprintf("Stop-loss placement FAILED for reconciled maker fill (qty %.6f @ SL %.6f) — SL watchdog will retry", acceptedQty, slPrice),
				"exchange stop-loss order could not be placed")
		}
		at.orderMu.Unlock()

		notify.Emit(notify.Event{
			Kind:       notify.KindTradeOpen,
			UserID:     at.userID,
			TraderID:   at.id,
			TraderName: at.config.Name,
			Symbol:     lc.Symbol,
			Side:       lc.Side,
			Action:     action,
			Quantity:   acceptedQty,
			Price:      fillPrice,
			Leverage:   lc.Leverage,
		})
		logger.Infof("🛡️ [P47 Reconcile] Recovered filled maker intent %d: %s %s qty=%.6f @ %.6f sl=%.6f (slOrderId=%s)",
			lc.ID, lc.Symbol, lc.Side, acceptedQty, fillPrice, slPrice, slOrderID)
	}
}
