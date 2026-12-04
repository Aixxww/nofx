package trader

import (
	"nofx/store"
	"testing"
)

func TestEnforcePositionValueRatioCapsAutopilotAtFiveTimesEquity(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.BTCETHMaxPositionValueRatio = 10
	cfg.RiskControl.AltcoinMaxPositionValueRatio = 10
	at := &AutoTrader{config: AutoTraderConfig{StrategyConfig: &cfg}}

	adjusted, capped := at.enforcePositionValueRatio(900, 100, "xyz:INTC")
	if !capped || adjusted != 500 {
		t.Fatalf("expected final order guard to cap at 5x equity, got capped=%v adjusted=%.2f", capped, adjusted)
	}
}
