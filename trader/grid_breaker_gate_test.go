package trader

import (
	"strings"
	"testing"

	"nofx/kernel"
)

// P26 M1b: the trader-level daily-loss breaker gates the grid engine.
// With the breaker tripped, grid decisions that place new orders are
// refused at the decision point, while risk-reducing actions pass; an
// untripped or unconfigured breaker never gates.
func TestGridBreakerGate(t *testing.T) {
	kv := newFakeDailyLossKV()
	breaker := breakerAt(kv, 5, dayOne)
	breaker.Evaluate(1000)
	if st := breaker.Evaluate(900); !st.Tripped { // -10% vs the 5% limit
		t.Fatalf("breaker must be tripped: %+v", st)
	}
	at := &AutoTrader{dailyLossBreaker: breaker}

	for _, action := range []string{"place_buy_limit", "place_sell_limit"} {
		if !at.gridOpenBlocked(action) {
			t.Errorf("%s must be blocked while the breaker is tripped", action)
		}
		err := at.executeGridDecision(&kernel.Decision{Action: action, Symbol: "BTCUSDT"})
		if err == nil || !strings.Contains(err.Error(), "circuit breaker") {
			t.Errorf("%s: err = %v, want circuit-breaker refusal", action, err)
		}
	}
	for _, action := range []string{"close_long", "close_short", "cancel_order", "cancel_all_orders", "pause_grid", "hold"} {
		if at.gridOpenBlocked(action) {
			t.Errorf("%s is risk-reducing and must never be gated", action)
		}
	}
	// "hold" executes without touching the exchange, proving the
	// pass-through at the decision point itself.
	if err := at.executeGridDecision(&kernel.Decision{Action: "hold"}); err != nil {
		t.Errorf("hold must pass the gate: %v", err)
	}

	// Untripped breaker: no gating.
	kv2 := newFakeDailyLossKV()
	breaker2 := breakerAt(kv2, 5, dayOne)
	breaker2.Evaluate(1000)
	at2 := &AutoTrader{dailyLossBreaker: breaker2}
	if at2.gridOpenBlocked("place_buy_limit") {
		t.Error("untripped breaker must not gate grid opens")
	}

	// No breaker configured (MaxDailyLoss unset): no gating, ever.
	at3 := &AutoTrader{}
	if at3.gridOpenBlocked("place_buy_limit") || at3.gridOpenBlocked("place_sell_limit") {
		t.Error("trader without a breaker must not be gated")
	}
}
