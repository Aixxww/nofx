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
	autopilotNoiseCloseHoldDuration = 90 * time.Minute
	// Re-entering a just-closed symbol was a consistent loss source: the
	// replay's top-20 configs cluster tightly at ~4h.
	autopilotReentryCooldown      = 4 * time.Hour
	earlyCloseStopLossBypassPct   = -2.0
	earlyCloseTakeProfitBypassPct = 8.0
	noiseCloseLossFloorPct        = -1.0
	noiseCloseProfitCeilingPct    = 3.0
	persistentCloseLossPct        = -1.5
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
	if ctx == nil {
		return ""
	}

	switch {
	case isOpenAction(decision.Action):
		return at.openThrottleReason(decision, ctx)
	case isCloseAction(decision.Action):
		return at.closeThrottleReason(decision, ctx)
	default:
		return ""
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

	if order := at.findRecentCloseOrder(symbol, time.Now().Add(-autopilotReentryCooldown)); order != nil {
		age := time.Since(time.UnixMilli(order.CreatedAt))
		remaining := autopilotReentryCooldown - age
		if remaining < 0 {
			remaining = 0
		}
		return fmt.Sprintf("trade throttle: %s was closed %s ago; wait %s before re-entry", symbol, roundDuration(age), roundDuration(remaining))
	}

	return ""
}

func (at *AutoTrader) closeThrottleReason(decision kernel.Decision, ctx *kernel.Context) string {
	symbol := normalizedDecisionSymbol(decision.Symbol)
	side := closeActionSide(decision.Action)
	if symbol == "" || side == "" {
		return ""
	}

	pos := findContextPosition(ctx, symbol, side)
	pnlPct := 0.0
	entryTime := int64(0)
	if pos != nil {
		pnlPct = positionPricePnLPct(pos)
		entryTime = pos.UpdateTime
	}

	if order := at.findRecentOpenOrder(symbol, side, time.Now().Add(-autopilotNoiseCloseHoldDuration)); order != nil && order.CreatedAt > entryTime {
		entryTime = order.CreatedAt
	}
	if entryTime <= 0 {
		return ""
	}

	heldFor := time.Since(time.UnixMilli(entryTime))
	if heldFor < 0 {
		heldFor = 0
	}
	if heldFor >= autopilotMinHoldDuration {
		if heldFor >= autopilotNoiseCloseHoldDuration ||
			pnlPct <= noiseCloseLossFloorPct ||
			pnlPct >= noiseCloseProfitCeilingPct {
			return ""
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
		)
	}

	// Do not block true risk exits or unusually strong take-profit exits.
	if pnlPct <= earlyCloseStopLossBypassPct || pnlPct >= earlyCloseTakeProfitBypassPct {
		return ""
	}

	// P42.3 persistence release: the AI asked to close this same
	// position in the previous cycle too, and the loss has reached
	// -1.5%. Two consecutive independent exit decisions are a
	// signal, not noise — the min-hold no longer applies. (Offline
	// study of the 2026-12-07 blocked closes: in 9 of 10 the price
	// was worse 30 minutes after the first blocked signal.)
	if pnlPct <= persistentCloseLossPct && at.previousCycleCloseAttempt(symbol, side) {
		return ""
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
	) + fmt.Sprintf("; wait about %s", roundDuration(remaining))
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
	if firstSeen, ok := at.positionFirstSeenTime[symbol+"_"+side]; ok && firstSeen > 0 &&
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

func (at *AutoTrader) findRecentCloseOrder(symbol string, since time.Time) *store.TraderOrder {
	orders, err := at.recentOrders(100)
	if err != nil {
		at.logWarnf("⚠️ Trade throttle could not read recent close orders: %v", err)
		return nil
	}
	sinceMs := since.UTC().UnixMilli()
	for _, order := range orders {
		if order == nil || order.CreatedAt < sinceMs || isCanceledOrder(order) {
			continue
		}
		if normalizedDecisionSymbol(order.Symbol) == symbol && isCloseAction(order.OrderAction) {
			return order
		}
	}
	return nil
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
	if d < time.Minute {
		return "0m"
	}
	return d.Round(time.Minute).String()
}
