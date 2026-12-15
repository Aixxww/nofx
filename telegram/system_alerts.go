package telegram

import (
	"fmt"
	"time"

	"nofx/market/binancegate"
	"nofx/notify"
)

// NewBinanceGateAlertHook adapts Binance circuit-breaker trips into
// KindSystemAlert events on d (P1-T10). Installed from main via
// binancegate.SetAlertHook so binancegate stays a leaf package.
//
//   - HTTP 418: alerts immediately on every ban escalation level — the dedup
//     key carries the escalation level, so 30m -> 60m -> 120m each notify
//     once while a burst of concurrent 418s at the same level collapses.
//   - HTTP 429: 15m cooldown dedup per endpoint class.
func NewBinanceGateAlertHook(d *notify.Dispatcher) binancegate.AlertHook {
	return func(a binancegate.Alert) {
		if d == nil {
			return
		}
		switch a.Reason {
		case binancegate.ReasonBan418:
			ev := notify.SystemAlert("binancegate", notify.SeverityCritical,
				fmt.Sprintf("Binance HTTP 418 IP ban (escalation level %d): all Binance REST halted for %s",
					a.Consecutive, a.Remaining.Round(time.Second)),
				fmt.Sprintf("path=%s until=%s weight_1m=%d body=%s",
					a.Path, a.Until.UTC().Format(time.RFC3339), a.UsedWeight, a.Detail))
			d.EmitDedup(fmt.Sprintf("binancegate:418:level%d", a.Consecutive), notify.DefaultAlertCooldown, ev)
		case binancegate.ReasonRate429:
			ev := notify.SystemAlert("binancegate", notify.SeverityWarning,
				fmt.Sprintf("Binance HTTP 429 rate limit (%s): localdata cycle aborted for %s",
					a.EndpointClass, a.Remaining.Round(time.Second)),
				fmt.Sprintf("path=%s until=%s weight_1m=%d body=%s",
					a.Path, a.Until.UTC().Format(time.RFC3339), a.UsedWeight, a.Detail))
			d.EmitDedup("binancegate:429:"+a.EndpointClass, notify.DefaultAlertCooldown, ev)
		}
	}
}
