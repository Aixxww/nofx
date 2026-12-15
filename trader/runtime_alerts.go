package trader

import (
	"fmt"
	"strings"

	"nofx/notify"
)

// P1-T10: runtime-risk Telegram alerting helpers. Every helper is
// fire-and-forget (notify never blocks or panics into a trade path).

// Runtime-risk alert categories (part of the dedup key).
const (
	riskAlertSLPlacementFailed  = "sl_placement_failed"
	riskAlertSLRestoreFailed    = "sl_restore_failed"
	riskAlertEmergencyClose     = "emergency_close"
	riskAlertEmergencyCloseFail = "emergency_close_failed"
	riskAlertNakedAdopted       = "naked_adopted_position"
)

// emitSafeModeAlert notifies (immediately, no dedup) that AI Safe Mode was
// activated after consecutive AI failures. Fires once per activation since
// the caller only invokes it on the inactive -> active transition.
func (at *AutoTrader) emitSafeModeAlert(failures int, cause error) {
	if at == nil {
		return
	}
	detail := fmt.Sprintf("🛡️ AI Safe Mode ACTIVATED after %d consecutive AI failures — no new positions will be opened; existing positions keep their protection. Auto-deactivates when the AI recovers.", failures)
	if cause != nil {
		detail += "\nCause: " + cause.Error()
	}
	notify.Emit(notify.Event{
		Kind:       notify.KindTraderError,
		UserID:     at.userID,
		TraderID:   at.id,
		TraderName: at.alertTraderName(),
		Err:        detail,
	})
}

// emitRuntimeRiskAlert emits a KindSystemAlert for a runtime-risk condition
// (failed SL placement/restore, emergency close, naked adopted position),
// deduplicated for 15 minutes per trader|category|symbol|side. The alert is
// routed to the trader owner's Telegram (or broadcast when ownerless).
func (at *AutoTrader) emitRuntimeRiskAlert(category, symbol, side, title, detail string) bool {
	if at == nil {
		return false
	}
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	side = strings.ToUpper(strings.TrimSpace(side))
	key := fmt.Sprintf("trader:%s:%s:%s|%s", at.id, category, symbol, side)
	return notify.EmitDedup(key, notify.DefaultAlertCooldown, notify.Event{
		Kind:       notify.KindSystemAlert,
		UserID:     at.userID,
		TraderID:   at.id,
		TraderName: at.alertTraderName(),
		Severity:   notify.SeverityCritical,
		Component:  "trader-risk",
		Title:      title,
		Symbol:     symbol,
		Side:       side,
		Err:        detail,
	})
}

func (at *AutoTrader) alertTraderName() string {
	if at.config.Name != "" {
		return at.config.Name
	}
	return at.name
}
