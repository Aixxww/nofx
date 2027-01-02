package kernel

import (
	"math"
	"strings"
	"testing"
)

// P42.3: guard pricing mode — the structural-stop and R:R gates stop
// vetoing and start pricing. Harness mirrors p42_gates_test.go:
// current price 100, swing low 95 / swing high 110, ATR14 2, equity
// 1000, min position size 12.

func p43PricingGates() decisionGateParams {
	gates := p42Gates()
	gates.guardPricingMode = true
	gates.maxRiskPerTradePct = 2.5
	gates.minStopATRMultiple = 1.2
	gates.minRiskRewardRatio = 2.0
	return gates
}

func TestP423PricingAdmitsInsideStructureStopAndPricesByStructuralDistance(t *testing.T) {
	// Stop 97 sits inside the swing low (95). Under K-1, guard pricing
	// mode pushes StopLoss outward to the structural swing (95, dist 5)
	// so sizing risk, exchange stop, R:R, and protector 1R share the
	// same denominator. With TP 108, unified R:R = (108-100)/(100-95)
	// = 1.60 < 2.0. Legacy guards would reject twice over; pricing mode
	// admits, sized by structural distance (5):
	// maxNotional = 1000 * 2.5% / (5/100 + 0.15% fee buffer) = 485.44.
	d := p42Open("open_long", 666, 97, 108)
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, p43PricingGates()); err != nil {
		t.Fatalf("pricing mode: err = %v, want admission", err)
	}
	if d.StopLoss != 95 {
		t.Fatalf("pricing mode: StopLoss = %v, want outward push to swing low 95", d.StopLoss)
	}
	if math.Abs(d.PositionSizeUSD-485.4369) > 0.01 {
		t.Fatalf("pricing mode: size = %v, want ~485.44 (structural-distance pricing incl. fee buffer)", d.PositionSizeUSD)
	}
	joined := strings.Join(d.PricingNotes, " | ")
	if !strings.Contains(joined, "stop_loss pushed outward") || !strings.Contains(joined, "structural/ATR pricing") || !strings.Contains(joined, "R:R 1.60 below the configured 2.00") {
		t.Fatalf("pricing mode: notes missing stop push, pricing basis, or R:R admission, got %q", joined)
	}
}

func TestP423PricingRejectsBelowHardFloor(t *testing.T) {
	// R:R = (103-100)/(100-97) = 1.0 < 1.2 hard floor: still rejected.
	d := p42Open("open_long", 300, 97, 103)
	err := validateDecision(&d, 1000, 10, 10, 3, 3, p43PricingGates())
	if err == nil || !strings.Contains(err.Error(), "hard floor") {
		t.Fatalf("pricing mode: err = %v, want hard-floor rejection", err)
	}
}

func TestP423PricingOffStillRejects(t *testing.T) {
	// Same geometry as the admission test, pricing off and the
	// structural guard on: the legacy veto must still fire.
	gates := p43PricingGates()
	gates.guardPricingMode = false
	gates.requireStructuralStop = true
	d := p42Open("open_long", 666, 97, 104.8)
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err == nil {
		t.Fatal("pricing off: want structural rejection, got admission")
	}
}

func TestP423PricingFallsBackToModelDistanceWithoutChecks(t *testing.T) {
	// Checks unavailable: pricing mode does not fail closed; it
	// prices on the model's stop distance (3): maxNotional =
	// 25 / 0.03 = 833, so the 666 size stands, with audit notes.
	gates := p43PricingGates()
	gates.checksOf = func(string) *primaryChecks { return nil }
	d := p42Open("open_long", 666, 97, 104.8)
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("pricing without checks: err = %v, want admission", err)
	}
	if d.PositionSizeUSD != 666 {
		t.Fatalf("pricing without checks: size = %v, want 666 (model-distance pricing)", d.PositionSizeUSD)
	}
	if !strings.Contains(strings.Join(d.PricingNotes, " | "), "computed checks unavailable") {
		t.Fatalf("pricing without checks: missing fallback note, got %v", d.PricingNotes)
	}
}

func TestP423PricingShortSide(t *testing.T) {
	// Short: stop 103 inside the swing high (110) → pushed outward to
	// 110 so structural distance 10 governs sizing, exchange SL, R:R,
	// and protector 1R:
	// maxNotional = 25 / (10/100 + 0.15% fee buffer) = 246.31.
	// Unified R:R = (100-84)/(110-100) = 1.6, admitted with a note.
	d := p42Open("open_short", 666, 103, 84)
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, p43PricingGates()); err != nil {
		t.Fatalf("pricing short: err = %v, want admission", err)
	}
	if d.StopLoss != 110 {
		t.Fatalf("pricing short: StopLoss = %v, want outward push to swing high 110", d.StopLoss)
	}
	if math.Abs(d.PositionSizeUSD-246.3054) > 0.01 {
		t.Fatalf("pricing short: size = %v, want ~246.31", d.PositionSizeUSD)
	}
}
