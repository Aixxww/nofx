package trader

import (
	"fmt"
	"nofx/kernel"
	"nofx/market"
	"nofx/store"
	"strings"
	"time"
)

const (
	// Exit gates. The original values were validated upstream by decision
	// replay (2026-07-26, 4154 cycles, 3-fold robustness). They were loosened
	// on 2026-12-08 by local user decision after the first live-trade review:
	// in both live stop-outs the AI repeatedly decided to close (10 attempts,
	// 0 executed) while the 90m hold + (-2%, +3%) noise band kept it locked
	// until the exchange stop-loss fired; the delayed exits cost ~56% of the
	// two trades' losses. Local values: min hold 30m, noise window 90m, noise
	// loss floor -1.0%. The hard bypasses and the +3.0% noise
	// profit ceiling are unchanged (no local evidence against them).
	// Thresholds are PRICE-move percentages (leverage-independent).
	//
	// P42.3 exemption gradient (same review, offline study of the 10
	// blocked close signals: in 9 of 10 the price was worse 30m after
	// the signal than at the signal): the hard loss bypass tightens
	// from -3.0% to -2.0% so a fast drop inside the first 30m can
	// exit, and a persistence release (see closeThrottleReason) lets
	// a close out when the AI has now asked for it in two consecutive
	// cycles with the price loss at or past -1.5%.
	autopilotMinHoldDuration        = 30 * time.Minute
	autopilotNoiseCloseHoldDuration = 30 * time.Minute // 2027-01-02 backtest: 30-90m noise band blocked closes that all improved if allowed (8/8, +27.62U); keep 30m min hold only
	legacyNoiseBandReviewWindow     = 90 * time.Minute // TH-1 telemetry-only window matching pre-11e644df noise band for 20-trade counterfactual review
	// Re-entering a just-closed symbol was a consistent loss source: the
	// replay's top-20 configs cluster tightly at ~4h.
	autopilotReentryCooldown      = 4 * time.Hour
	earlyCloseStopLossBypassPct   = -2.0
	earlyCloseTakeProfitBypassPct = 8.0
	noiseCloseLossFloorPct        = -1.0
	noiseCloseProfitCeilingPct    = 3.0
	persistentCloseLossPct        = -1.0 // 2026-12-31 user decision: align with noise-band floor, remove minute-30 cliff

	// TH-1 anti-forgery guard for held < 30m THESIS_INVALIDATED close exemptions.
	// >= 30m closes are completely unaffected by this guard.
	thesisInvalidatedMinHold   = 15 * time.Minute
	thesisInvalidatedMaxPnLPct = -0.8

	// TH-1 structured ExecutionLog telemetry reason tags (zero behavior change).
	throttleAuditNoiseBandReleased  = "noise_band_30_90m_released"
	throttleAuditThesisEarly        = "thesis_invalidated_early"
	throttleAuditP44Fade            = "p44_fade"
	throttleAuditPersistentLoss1Pct = "persistent_loss_1pct"
)

// positionPricePnLPct converts the margin-based UnrealizedPnLPct reported for
// a position into the underlying price-move percentage.
func positionPricePnLPct(pos *kernel.PositionInfo) float64 {
	if pos == nil {
		return 0
	}
	if pos.Leverage > 1 {
		return pos.UnrealizedPnLPct / float64(pos.Leverage)
	}
	return pos.UnrealizedPnLPct
}

func isOpenAction(action string) bool {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "open_long", "open_short":
		return true
	default:
		return false
	}
}

func isCloseAction(action string) bool {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "close_long", "close_short":
		return true
	default:
		return false
	}
}

func closeActionSide(action string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "close_long":
		return "long"
	case "close_short":
		return "short"
	default:
		return ""
	}
}

func openActionSide(action string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "open_long":
		return "long"
	case "open_short":
		return "short"
	default:
		return ""
	}
}

func normalizedDecisionSymbol(symbol string) string {
	return market.Normalize(strings.TrimSpace(symbol))
}

func (at *AutoTrader) tradeThrottleReason(decision kernel.Decision, ctx *kernel.Context) string {
	reason, _ := at.tradeThrottleEvaluate(decision, ctx)
	return reason
}

// tradeThrottleEvaluate evaluates open/close throttle rules and returns
// (blockReason, auditLine). When blockReason is empty and auditLine is
// non-empty, callers executing the cycle should emit auditLine to ExecutionLog.
func (at *AutoTrader) tradeThrottleEvaluate(decision kernel.Decision, ctx *kernel.Context) (string, string) {
	if ctx == nil {
		return "", ""
	}

	switch {
	case isOpenAction(decision.Action):
		return at.openThrottleReason(decision, ctx), ""
	case isCloseAction(decision.Action):
		return at.closeThrottleEvaluate(decision, ctx)
	default:
		return "", ""
	}
}

func (at *AutoTrader) openThrottleReason(decision kernel.Decision, ctx *kernel.Context) string {
	symbol := normalizedDecisionSymbol(decision.Symbol)
	if symbol == "" {
		return ""
	}

	if pos := findAnyContextPosition(ctx, symbol); pos != nil {
		return fmt.Sprintf("trade throttle: %s already has an open %s position; manage or close it before opening another side", symbol, pos.Side)
	}

	if pendingSide := at.pendingP47MakerIntentSide(symbol); pendingSide != "" {
		return fmt.Sprintf("trade throttle: %s already has a pending %s maker entry intent; wait for fill or cancel before opening", symbol, pendingSide)
	}

	// Exempt MultiRoute and standalone P47 H1 opens from the legacy discretionary
	// 4h re-entry cooldown so explicit 12h (bucket, symbol, direction) + 6h
	// post-stop cooldowns govern without post-LLM opposite-side collisions.
	if decision.Route != nil || at.isMultiRouteEnabled() || at.isP47H1Enabled() {
		return ""
	}

	side := openActionSide(decision.Action)
	if side == "" {
		return ""
	}
	now := at.p47Now()
	if closedAt := at.findRecentFullCloseTime(symbol, side, now.Add(-autopilotReentryCooldown)); !closedAt.IsZero() {
		age := now.Sub(closedAt)
		if age < 0 {
			age = 0
		}
		remaining := autopilotReentryCooldown - age
		if remaining < 0 {
			remaining = 0
		}
		return fmt.Sprintf("trade throttle: %s %s was closed %s ago; wait %s before re-entry", symbol, side, roundDuration(age), roundDuration(remaining))
	}

	return ""
}

func (at *AutoTrader) closeThrottleReason(decision kernel.Decision, ctx *kernel.Context) string {
	reason, _ := at.closeThrottleEvaluate(decision, ctx)
	return reason
}

func (at *AutoTrader) closeThrottleEvaluate(decision kernel.Decision, ctx *kernel.Context) (string, string) {
	symbol := normalizedDecisionSymbol(decision.Symbol)
	side := closeActionSide(decision.Action)
	if symbol == "" || side == "" {
		return "", ""
	}

	pos := findContextPosition(ctx, symbol, side)
	pnlPct := 0.0
	entryTime := int64(0)
	markPrice := 0.0
	entryPrice := 0.0
	stopLoss := 0.0
	if pos != nil {
		pnlPct = positionPricePnLPct(pos)
		entryTime = pos.UpdateTime
		markPrice = pos.MarkPrice
		entryPrice = pos.EntryPrice
		stopLoss = pos.StopLoss
	}

	var lc *store.PositionLifecycle
	if at != nil && at.store != nil {
		if openLC, err := at.store.Lifecycle().OpenBySymbolSide(at.id, symbol, strings.ToUpper(side)); err == nil && openLC != nil {
			lc = openLC
		}
	}

	now := at.p47Now()
	if order := at.findRecentOpenOrder(symbol, side, now.Add(-autopilotNoiseCloseHoldDuration)); order != nil && order.CreatedAt > entryTime {
		entryTime = order.CreatedAt
	}
	if entryTime <= 0 && lc != nil && lc.EntryTime > 0 {
		entryTime = lc.EntryTime
	}
	if stopLoss <= 0 && lc != nil && lc.StopLoss > 0 {
		stopLoss = lc.StopLoss
	}
	if entryTime <= 0 {
		return "", ""
	}

	heldFor := now.Sub(time.UnixMilli(entryTime))
	if heldFor < 0 {
		heldFor = 0
	}

	// P44 fade exemption (review P0-2): a position that already
	// banked real progress (peak >= +0.35R against its planned stop)
	// and has since faded back to <= +0.10R is not noise — it is a
	// winner round-tripping. The LLM may close it immediately,
	// without waiting out the min-hold or the noise band. (ENA,
	// 2026-12-09: peak +0.89R, close attempt at +0.11% blocked,
	// later stopped out at -0.85R.)
	if at.positionFadedFromPeakWithLC(pos, side, heldFor, lc) {
		return "", formatThrottleAuditLine(symbol, side, throttleAuditP44Fade, heldFor, pnlPct, markPrice, entryPrice, stopLoss, "")
	}

	hasThesisTag := strings.Contains(strings.ToUpper(decision.Reasoning), "THESIS_INVALIDATED")

	if heldFor >= autopilotMinHoldDuration {
		if heldFor >= autopilotNoiseCloseHoldDuration ||
			pnlPct <= noiseCloseLossFloorPct ||
			pnlPct >= noiseCloseProfitCeilingPct {
			// TH-1 telemetry (zero behavior change): tag closes passing inside the
			// pre-11e644df 30-90m (-1%, +3%) noise band for the 20-trade review.
			if heldFor < legacyNoiseBandReviewWindow && pnlPct > noiseCloseLossFloorPct && pnlPct < noiseCloseProfitCeilingPct {
				detail := ""
				if hasThesisTag {
					detail = "thesis_tag=true"
				}
				return "", formatThrottleAuditLine(symbol, side, throttleAuditNoiseBandReleased, heldFor, pnlPct, markPrice, entryPrice, stopLoss, detail)
			}
			return "", ""
		}

		remaining := autopilotNoiseCloseHoldDuration - heldFor
		return fmt.Sprintf(
			"trade throttle: %s %s has been held for %s with price PnL %.2f%%; it is still inside the noise band %.1f%% to %.1f%%, so wait about %s before a flat/small close",
			symbol,
			side,
			roundDuration(heldFor),
			pnlPct,
			noiseCloseLossFloorPct,
			noiseCloseProfitCeilingPct,
			roundDuration(remaining),
		), ""
	}

	// Thesis-invalidation exemption (2026-12-31 user decision, hardened by TH-1):
	// for held < 30m, require held >= 15m AND (pnlPct <= -0.8% OR latest completed
	// 15m close crossed 15m EMA20 / entry swing). When 15m candle data is unavailable
	// in ctx.MarketDataMap, only the pnlPct <= -0.8% leg (with held >= 15m) applies.
	// >= 30m closes already passed above and are completely unaffected.
	thesisBlockNote := ""
	if hasThesisTag {
		allowed, legDetail := evaluateEarlyThesisInvalidation(ctx, pos, symbol, side, heldFor, pnlPct, stopLoss)
		if allowed {
			return "", formatThrottleAuditLine(symbol, side, throttleAuditThesisEarly, heldFor, pnlPct, markPrice, entryPrice, stopLoss, legDetail)
		}
		thesisBlockNote = "; THESIS_INVALIDATED <30m anti-forgery rejected (" + legDetail + ")"
	}

	// Do not block true risk exits or unusually strong take-profit exits.
	if pnlPct <= earlyCloseStopLossBypassPct || pnlPct >= earlyCloseTakeProfitBypassPct {
		return "", ""
	}

	// P42.3 persistence release: the AI asked to close this same
	// position in the previous cycle too, and the loss has reached
	// -1.0%. Two consecutive independent exit decisions are a
	// signal, not noise — the min-hold no longer applies.
	if pnlPct <= persistentCloseLossPct && at.previousCycleCloseAttempt(symbol, side) {
		return "", formatThrottleAuditLine(symbol, side, throttleAuditPersistentLoss1Pct, heldFor, pnlPct, markPrice, entryPrice, stopLoss, "")
	}

	remaining := autopilotMinHoldDuration - heldFor
	return fmt.Sprintf(
		"trade throttle: %s %s has only been held for %s with price PnL %.2f%%; min AI-managed hold is %s unless price loss <= %.1f%% or price profit >= %.1f%%",
		symbol,
		side,
		roundDuration(heldFor),
		pnlPct,
		roundDuration(autopilotMinHoldDuration),
		earlyCloseStopLossBypassPct,
		earlyCloseTakeProfitBypassPct,
	) + fmt.Sprintf("; wait about %s", roundDuration(remaining)) + thesisBlockNote, ""
}

func formatThrottleAuditLine(symbol, side, reasonTag string, heldFor time.Duration, pnlPct, markPrice, entryPrice, stopLoss float64, detail string) string {
	line := fmt.Sprintf(
		"[Throttle-Audit] reason=%s symbol=%s side=%s heldFor=%s pnlPct=%.2f%% markPrice=%.8g entryPrice=%.8g stopLoss=%.8g",
		reasonTag, symbol, side, roundDuration(heldFor), pnlPct, markPrice, entryPrice, stopLoss,
	)
	if detail != "" {
		line += " detail=" + detail
	}
	return line
}

// evaluateEarlyThesisInvalidation verifies TH-1's anti-forgery guard for
// held < 30m THESIS_INVALIDATED close exemptions: requires held >= 15m AND
// (pnlPct <= -0.8% OR latest completed 15m close crossed 15m EMA20 / entry swing).
// If 15m candle data is unavailable in ctx.MarketDataMap, only the pnlPct leg
// (plus held >= 15m) can qualify the exemption.
func evaluateEarlyThesisInvalidation(ctx *kernel.Context, pos *kernel.PositionInfo, symbol, side string, heldFor time.Duration, pnlPct, entrySwingStop float64) (bool, string) {
	if heldFor < thesisInvalidatedMinHold {
		return false, fmt.Sprintf("held %s < %s", roundDuration(heldFor), roundDuration(thesisInvalidatedMinHold))
	}

	var legs []string
	if pnlPct <= thesisInvalidatedMaxPnLPct {
		legs = append(legs, "pnl")
	}

	candleAvailable := false
	var data *market.Data
	if ctx != nil && len(ctx.MarketDataMap) > 0 {
		if pos != nil {
			data = ctx.MarketDataMap[pos.Symbol]
		}
		if data == nil {
			data = ctx.MarketDataMap[symbol]
		}
	}
	if data != nil {
		if s15, ok := data.TimeframeData["15m"]; ok && s15 != nil {
			bars := s15.FullKlines
			if len(bars) == 0 {
				bars = s15.Klines
			}
			if len(bars) >= 2 {
				lastClose := bars[len(bars)-2].Close // exclude still-forming tail bar
				if lastClose > 0 {
					candleAvailable = true
					ema20 := 0.0
					if n := len(s15.EMA20Values); n > 0 {
						ema20 = s15.EMA20Values[n-1]
					}
					isShort := strings.EqualFold(side, "short")
					if ema20 > 0 {
						if (!isShort && lastClose < ema20) || (isShort && lastClose > ema20) {
							legs = append(legs, "15m_ema20_cross")
						}
					}
					if entrySwingStop > 0 {
						if (!isShort && lastClose < entrySwingStop) || (isShort && lastClose > entrySwingStop) {
							legs = append(legs, "15m_swing_cross")
						}
					}
				}
			}
		}
	}

	if len(legs) > 0 {
		detail := "leg=" + strings.Join(legs, "+")
		if !candleAvailable {
			detail += ",candles=unavailable"
		}
		return true, detail
	}
	if !candleAvailable {
		return false, fmt.Sprintf("pnlPct %.2f%% > %.1f%%,candles=unavailable", pnlPct, thesisInvalidatedMaxPnLPct)
	}
	return false, fmt.Sprintf("pnlPct %.2f%% > %.1f%%,no_15m_ema20_or_swing_cross", pnlPct, thesisInvalidatedMaxPnLPct)
}

const (
	// P44 fade-exemption bounds, in R against the position's planned
	// stop (from its lifecycle row).
	fadeExemptPeakR = 0.35
	fadeExemptCurR  = 0.10
	// Audit F-12: on tight altcoin stops +0.35R is a +0.4–0.6% price
	// move — a single 1-minute wick can set the peak. The exemption
	// therefore only applies once the position has been held at
	// least this long (the ENA case it was built for was at ~55m;
	// the plain min-hold remains 30m for everything else).
	fadeExemptMinHold = 15 * time.Minute
)

// positionFadedFromPeak reports whether the position's lifecycle
// shows a peak of at least fadeExemptPeakR that has since faded to
// at most fadeExemptCurR. Needs a planned stop (intent-origin
// lifecycle); anything else is not exempt.
func (at *AutoTrader) positionFadedFromPeak(symbol, side string, pos *kernel.PositionInfo, heldFor time.Duration) bool {
	if at == nil || at.store == nil || pos == nil || pos.EntryPrice <= 0 || pos.MarkPrice <= 0 {
		return false
	}
	if heldFor < fadeExemptMinHold {
		return false
	}
	lc, err := at.store.Lifecycle().OpenBySymbolSide(at.id, symbol, strings.ToUpper(side))
	if err != nil || lc == nil {
		return false
	}
	return at.positionFadedFromPeakWithLC(pos, side, heldFor, lc)
}

func (at *AutoTrader) positionFadedFromPeakWithLC(pos *kernel.PositionInfo, side string, heldFor time.Duration, lc *store.PositionLifecycle) bool {
	if pos == nil || pos.EntryPrice <= 0 || pos.MarkPrice <= 0 || lc == nil {
		return false
	}
	if heldFor < fadeExemptMinHold {
		return false
	}
	if lc.StopLoss <= 0 || lc.Origin != store.LifecycleOriginIntent {
		return false
	}
	var dist, curR float64
	if strings.EqualFold(side, "long") {
		dist = pos.EntryPrice - lc.StopLoss
		curR = (pos.MarkPrice - pos.EntryPrice) / dist
	} else {
		dist = lc.StopLoss - pos.EntryPrice
		curR = (pos.EntryPrice - pos.MarkPrice) / dist
	}
	if dist <= 0 {
		return false
	}
	// Audit F-06: lc.PeakPrice is 0 until the monitor observes a
	// favorable tick — for a short, (Entry − 0)/dist fabricates an
	// enormous peakR and would exempt every underwater short from
	// minute zero. Only convert a real, positive peak.
	peakR := lc.ProtectorPeakR
	if lc.PeakPrice > 0 {
		var pricePeakR float64
		if strings.EqualFold(side, "long") {
			pricePeakR = (lc.PeakPrice - pos.EntryPrice) / dist
		} else {
			pricePeakR = (pos.EntryPrice - lc.PeakPrice) / dist
		}
		if pricePeakR > peakR {
			peakR = pricePeakR
		}
	}
	return peakR >= fadeExemptPeakR && curR <= fadeExemptCurR
}

// recordHasCloseAttempt reports whether a saved decision record
// contains a close decision for the symbol on the given side.
func recordHasCloseAttempt(rec *store.DecisionRecord, symbol, side string) bool {
	if rec == nil {
		return false
	}
	for _, a := range rec.Decisions {
		if isCloseAction(a.Action) && closeActionSide(a.Action) == side && normalizedDecisionSymbol(a.Symbol) == symbol {
			return true
		}
	}
	return false
}

// previousCycleCloseAttempt reports whether the trader's most recent
// saved decision cycle (within the last 30 minutes — older records
// are stale restarts, not persistence) also tried to close the same
// symbol/side. P42.4: the attempt must also postdate the current
// position's first-seen time — a close aimed at a PREVIOUS trade in
// the same symbol must not arm the persistence release for a freshly
// reopened position.
func (at *AutoTrader) previousCycleCloseAttempt(symbol, side string) bool {
	if at == nil || at.store == nil {
		return false
	}
	records, err := at.store.Decision().GetLatestRecords(at.id, 1)
	if err != nil || len(records) == 0 {
		return false
	}
	if time.Since(records[0].Timestamp) > 30*time.Minute {
		return false
	}
	if firstSeen, ok := at.getFirstSeenMs(symbol + "_" + side); ok && firstSeen > 0 &&
		records[0].Timestamp.UnixMilli() < firstSeen {
		return false
	}
	return recordHasCloseAttempt(records[0], symbol, side)
}

func findContextPosition(ctx *kernel.Context, symbol string, side string) *kernel.PositionInfo {
	if ctx == nil {
		return nil
	}
	for i := range ctx.Positions {
		pos := &ctx.Positions[i]
		if normalizedDecisionSymbol(pos.Symbol) == symbol && strings.EqualFold(pos.Side, side) {
			return pos
		}
	}
	return nil
}

func findAnyContextPosition(ctx *kernel.Context, symbol string) *kernel.PositionInfo {
	if ctx == nil {
		return nil
	}
	for i := range ctx.Positions {
		pos := &ctx.Positions[i]
		if normalizedDecisionSymbol(pos.Symbol) == symbol {
			return pos
		}
	}
	return nil
}

func (at *AutoTrader) recentOrders(limit int) ([]*store.TraderOrder, error) {
	if at == nil || at.store == nil {
		return nil, nil
	}
	return at.store.Order().GetTraderOrders(at.id, limit)
}

func fullCloseLookupKey(symbol, side string) string {
	normSym := normalizedDecisionSymbol(symbol)
	normSide := strings.ToLower(strings.TrimSpace(side))
	if normSym == "" || (normSide != "long" && normSide != "short") {
		return ""
	}
	return normSym + "|" + normSide
}

// recordFullClose stamps an in-memory side-aware full-close timestamp
// synchronously when AutoTrader executes a full position close, eliminating the
// 30s OrderSync blind window before trader_positions / position_lifecycles update.
func (at *AutoTrader) recordFullClose(symbol, side string, closedAt time.Time) {
	if at == nil {
		return
	}
	key := fullCloseLookupKey(symbol, side)
	if key == "" {
		return
	}
	if closedAt.IsZero() {
		closedAt = at.p47Now()
	} else {
		closedAt = closedAt.UTC()
	}
	at.lastClosedAtMu.Lock()
	if at.lastClosedAt == nil {
		at.lastClosedAt = make(map[string]time.Time)
	}
	if prev, exists := at.lastClosedAt[key]; !exists || closedAt.After(prev) {
		at.lastClosedAt[key] = closedAt
	}
	at.lastClosedAtMu.Unlock()
}

func symbolLookupVariants(normSym string) []string {
	if normSym == "" {
		return nil
	}
	variants := []string{normSym}
	if strings.HasSuffix(normSym, "USDT") && len(normSym) > 4 {
		variants = append(variants, strings.TrimSuffix(normSym, "USDT"))
	}
	return variants
}

func sideLookupVariants(normSide string) []string {
	s := strings.ToLower(strings.TrimSpace(normSide))
	if s != "long" && s != "short" {
		return nil
	}
	return []string{strings.ToUpper(s), s}
}

// findRecentFullCloseTime returns the newest full-exit timestamp >= since for
// (symbol, side) across synchronous in-memory full-close stamps, closed
// position_lifecycles rows, and CLOSED trader_positions rows (ignoring partial
// TP fills, which keep lifecycle/position state OPEN).
func (at *AutoTrader) findRecentFullCloseTime(symbol, side string, since time.Time) time.Time {
	if at == nil {
		return time.Time{}
	}
	key := fullCloseLookupKey(symbol, side)
	if key == "" {
		return time.Time{}
	}
	normSym := normalizedDecisionSymbol(symbol)
	sinceUTC := since.UTC()
	sinceMs := sinceUTC.UnixMilli()

	var latest time.Time
	at.lastClosedAtMu.RLock()
	if ts, ok := at.lastClosedAt[key]; ok && !ts.Before(sinceUTC) {
		latest = ts
	}
	at.lastClosedAtMu.RUnlock()

	if at.store != nil {
		syms := symbolLookupVariants(normSym)
		sides := sideLookupVariants(side)
		if exitMs, err := at.store.Lifecycle().LatestClosedExitTimeBySymbolSide(at.id, syms, sides, sinceMs); err != nil {
			at.logWarnf("⚠️ Trade throttle could not query closed lifecycles: %v", err)
		} else if exitMs >= sinceMs {
			if t := time.UnixMilli(exitMs).UTC(); t.After(latest) {
				latest = t
			}
		}
		if exitMs, err := at.store.Position().LatestClosedExitTimeBySymbolSide(at.id, syms, sides, sinceMs); err != nil {
			at.logWarnf("⚠️ Trade throttle could not query closed positions: %v", err)
		} else if exitMs >= sinceMs {
			if t := time.UnixMilli(exitMs).UTC(); t.After(latest) {
				latest = t
			}
		}
	}
	return latest
}

// recentFullClosesSince batch-loads all full-exit close timestamps >= since
// keyed by "SYMBOL|side" ("long"|"short") for pre-prompt candidate filtering.
func (at *AutoTrader) recentFullClosesSince(since time.Time) map[string]time.Time {
	out := make(map[string]time.Time)
	if at == nil {
		return out
	}
	sinceUTC := since.UTC()
	sinceMs := sinceUTC.UnixMilli()

	merge := func(sym, side string, t time.Time) {
		if t.Before(sinceUTC) {
			return
		}
		k := fullCloseLookupKey(sym, side)
		if k == "" {
			return
		}
		if prev, ok := out[k]; !ok || t.After(prev) {
			out[k] = t
		}
	}

	at.lastClosedAtMu.RLock()
	for k, t := range at.lastClosedAt {
		if !t.Before(sinceUTC) {
			out[k] = t
		}
	}
	at.lastClosedAtMu.RUnlock()

	if at.store != nil {
		if lcs, err := at.store.Lifecycle().ListClosedSince(at.id, sinceMs); err == nil {
			for _, lc := range lcs {
				if lc != nil && lc.ExitTime >= sinceMs {
					merge(lc.Symbol, lc.Side, time.UnixMilli(lc.ExitTime).UTC())
				}
			}
		}
		if poss, err := at.store.Position().ListClosedSince(at.id, sinceMs); err == nil {
			for _, p := range poss {
				if p != nil && p.ExitTime >= sinceMs {
					merge(p.Symbol, p.Side, time.UnixMilli(p.ExitTime).UTC())
				}
			}
		}
	}
	return out
}

// applyReentryCooldownFilter pre-filters discretionary candidate coins that are
// currently blocked by the 4h side-aware re-entry cooldown before prompt
// generation. MultiRoute and standalone P47 H1 modes are exempt.
func (at *AutoTrader) applyReentryCooldownFilter(coins []kernel.CandidateCoin) ([]kernel.CandidateCoin, map[string]string) {
	if at == nil || len(coins) == 0 || at.isMultiRouteEnabled() || at.isP47H1Enabled() {
		return coins, nil
	}
	now := at.p47Now()
	closed := at.recentFullClosesSince(now.Add(-autopilotReentryCooldown))
	if len(closed) == 0 {
		return coins, nil
	}

	longOnly := false
	at.configMu.RLock()
	if at.config.StrategyConfig != nil {
		rc := at.config.StrategyConfig.RiskControl
		longOnly = rc.P43HardGates && !rc.SymmetricShortGates
	}
	at.configMu.RUnlock()

	kept := make([]kernel.CandidateCoin, 0, len(coins))
	var drops map[string]string
	for _, coin := range coins {
		sym := normalizedDecisionSymbol(coin.Symbol)
		boardSide := strings.ToLower(strings.TrimSpace(coin.BoardSide))
		blocked := false
		switch boardSide {
		case "long", "short":
			_, blocked = closed[sym+"|"+boardSide]
		default:
			_, longClosed := closed[sym+"|long"]
			_, shortClosed := closed[sym+"|short"]
			if longOnly {
				blocked = longClosed
			} else {
				blocked = longClosed && shortClosed
			}
		}
		if blocked {
			if drops == nil {
				drops = make(map[string]string)
			}
			drops[coin.Symbol] = "reentry_cooldown_4h"
			continue
		}
		kept = append(kept, coin)
	}
	return kept, drops
}

func (at *AutoTrader) findRecentOpenOrder(symbol string, side string, since time.Time) *store.TraderOrder {
	orders, err := at.recentOrders(100)
	if err != nil {
		at.logWarnf("⚠️ Trade throttle could not read recent open orders: %v", err)
		return nil
	}
	sinceMs := since.UTC().UnixMilli()
	for _, order := range orders {
		if order == nil || order.CreatedAt < sinceMs || isCanceledOrder(order) {
			continue
		}
		if normalizedDecisionSymbol(order.Symbol) == symbol &&
			strings.EqualFold(openActionSide(order.OrderAction), side) {
			return order
		}
	}
	return nil
}

func isCanceledOrder(order *store.TraderOrder) bool {
	status := strings.ToUpper(strings.TrimSpace(order.Status))
	return status == "CANCELED" || status == "CANCELLED" || status == "REJECTED" || status == "EXPIRED"
}

func roundDuration(d time.Duration) string {
	// P44: sub-hour durations print with second precision. The old
	// minute rounding made a 29m31s hold read as "30m0s" in the log,
	// which the 2026-12-09 review misread as a strict-> boundary bug
	// at exactly 30m0s (the comparison was already >=).
	if d < time.Hour {
		return d.Round(time.Second).String()
	}
	return d.Round(time.Minute).String()
}
