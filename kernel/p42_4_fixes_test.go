package kernel

import (
	"strings"
	"testing"

	"nofx/store"
)

// P42.4: pre-launch audit fixes — the R:R hard floor must hold for
// every pricing-mode configuration, pricing notes must not claim
// pricing that never ran, and the prompt must not contradict the
// pricing validator.

func TestP424HardFloorHoldsWhenMinRRBelowFloor(t *testing.T) {
	// minRR 1.0 < floor 1.2: an R:R of 1.1 passes the configured
	// ratio but must still be rejected by the hard floor. Before the
	// fix the floor check was nested inside the minRR comparison
	// and this slipped through.
	gates := p43PricingGates()
	gates.minRiskRewardRatio = 1.0
	d := p42Open("open_long", 100, 97, 103.3) // R:R = 3.3/3 = 1.1
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err == nil {
		t.Fatal("R:R 1.1 with minRR 1.0 under pricing mode: admitted, want hard-floor rejection")
	}
}

func TestP424HardFloorAppliesWhenMinRRDisabled(t *testing.T) {
	// minRR 0 + pricing mode: the floor still applies (the prompt
	// states it unconditionally under PRICING MODE).
	gates := p43PricingGates()
	gates.minRiskRewardRatio = 0
	d := p42Open("open_long", 100, 97, 102.7) // R:R = 2.7/3 = 0.9
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err == nil {
		t.Fatal("R:R 0.9 with minRR 0 under pricing mode: admitted, want hard-floor rejection")
	}
	// And a healthy R:R is admitted.
	d2 := p42Open("open_long", 100, 97, 106) // R:R = 2.0
	if err := validateDecision(&d2, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("R:R 2.0 with minRR 0 under pricing mode: err = %v, want admission", err)
	}
}

func TestP424UnpricedAdmissionNoteWhenNoRiskBudget(t *testing.T) {
	// Pricing mode on, risk budget 0: the clamp never runs, so the
	// notes must say the size was NOT priced instead of claiming
	// structural pricing (even though K-1 still pushes an inside-swing
	// stop outward to 95, where TP 108 gives R:R 1.60).
	gates := p43PricingGates()
	gates.maxRiskPerTradePct = 0
	d := p42Open("open_long", 666, 97, 108)
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("pricing without budget: err = %v, want admission", err)
	}
	if d.PositionSizeUSD != 666 {
		t.Fatalf("pricing without budget: size = %v, want untrimmed 666", d.PositionSizeUSD)
	}
	joined := strings.Join(d.PricingNotes, " | ")
	if !strings.Contains(joined, "size not priced") {
		t.Fatalf("pricing without budget: notes must disclose unpriced admission, got %q", joined)
	}
	if strings.Contains(joined, "priced on a risk distance") {
		t.Fatalf("pricing without budget: notes must not claim distance pricing, got %q", joined)
	}
}

func TestP424PromptPricingModeHasNoVetoWording(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.MaxRiskPerTradePct = 2.5
	cfg.RiskControl.MinStopATRMultiple = 1.2
	cfg.RiskControl.RequireStructuralStop = true
	cfg.RiskControl.GuardPricingMode = true
	cfg.RiskControl.MinRiskRewardRatio = 1.8
	prompt := NewStrategyEngine(&cfg).BuildSystemPrompt(1000, "balanced")

	for _, veto := range []string{
		"a stop closer than 1.2 × primary-timeframe ATR14 to the entry price is rejected",
		"a long stop must sit below the printed swing_low",
		"- Risk-Reward Ratio: ≥1:1.8 (take_profit / stop_loss)",
	} {
		if strings.Contains(prompt, veto) {
			t.Errorf("pricing-mode prompt still contains veto wording %q", veto)
		}
	}
	for _, want := range []string{
		"PRICING MODE (kernel)",
		"hard floor 1:1.2",
		"priced with the stop distance floored at 1.2 × primary-timeframe ATR14",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("pricing-mode prompt missing %q", want)
		}
	}

	// Same config with pricing off keeps the veto wording.
	cfg.RiskControl.GuardPricingMode = false
	promptOff := NewStrategyEngine(&cfg).BuildSystemPrompt(1000, "balanced")
	if !strings.Contains(promptOff, "a stop closer than 1.2 × primary-timeframe ATR14 to the entry price is rejected") {
		t.Error("non-pricing prompt lost the ATR veto wording")
	}
	if !strings.Contains(promptOff, "- Risk-Reward Ratio: ≥1:1.8 (take_profit / stop_loss)") {
		t.Error("non-pricing prompt lost the R:R gate wording")
	}
}
