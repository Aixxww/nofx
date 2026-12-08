package kernel

import (
	"strings"
	"testing"

	"nofx/store"
)

// P43: hard entry gates H1-H8 in the kernel (long opens), plus the
// prompt-side coherence changes (volume doctrine seam fix, P43
// wording under pricing mode, HTF facts in the Computed checks
// line). Thresholds are the prompt's Playbook-B bounds; the
// Playbook-A bounds stay prompt-side.

func p43Checks() *primaryChecks {
	oi1, oi4 := 1.2, 0.8
	return &primaryChecks{
		Timeframe:    "15m",
		ATR14:        2,
		EMA20:        99.4,
		DistATR:      0.3,
		SwingLow:     95,
		SwingHigh:    110,
		VolRatio:     0.7,
		VolBars:      14,
		OK:           true,
		HTFOK:        true,
		Aligned4h:    true,
		Aligned1h:    true,
		Dist1hATR:    0.8,
		RSI1h:        55,
		OIChange1h:   &oi1,
		OIChange4h:   &oi4,
		FundingRate:  0.0001,
		FundingKnown: true,
	}
}

func p43Gates(checks *primaryChecks) decisionGateParams {
	return decisionGateParams{
		minPositionSize:    12,
		minRiskRewardRatio: 1.8,
		guardPricingMode:   true,
		p43HardGates:       true,
		priceOf:            func(string) (float64, bool) { return 100, true },
		checksOf:           func(string) *primaryChecks { return checks },
		candidateMetaOf: func(string) (candidateMeta, bool) {
			return candidateMeta{BoardSide: "long", PatternTags: []string{"trend_continuation"}}, true
		},
	}
}

// Clean reference open: stop 94 below swing low 95 (dist 6), TP 112
// → R:R 2.0. Passes every gate.
func p43Open() Decision {
	return Decision{
		Symbol:          "SOLUSDT",
		Action:          "open_long",
		Leverage:        5,
		PositionSizeUSD: 100,
		StopLoss:        94,
		TakeProfit:      112,
		Confidence:      90,
	}
}

func p43WantReject(t *testing.T, name string, gates decisionGateParams, want string) {
	t.Helper()
	d := p43Open()
	err := validateDecision(&d, 1000, 10, 10, 3, 3, gates)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s: err = %v, want rejection containing %q", name, err, want)
	}
}

func TestP43CleanOpenPasses(t *testing.T) {
	d := p43Open()
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, p43Gates(p43Checks())); err != nil {
		t.Fatalf("clean open: err = %v, want pass", err)
	}
}

func TestP43H1BoardAndPattern(t *testing.T) {
	gates := p43Gates(p43Checks())
	gates.candidateMetaOf = func(string) (candidateMeta, bool) {
		return candidateMeta{BoardSide: "short", PatternTags: []string{"trend_continuation"}}, true
	}
	p43WantReject(t, "short board", gates, "H1 board gate")

	gates = p43Gates(p43Checks())
	gates.candidateMetaOf = func(string) (candidateMeta, bool) {
		return candidateMeta{BoardSide: "long", PatternTags: []string{"trend_continuation", "overheated"}}, true
	}
	p43WantReject(t, "overheated", gates, "H1 pattern gate")
}

func TestP43H2Alignment(t *testing.T) {
	c := p43Checks()
	c.Aligned4h = false
	p43WantReject(t, "4h misaligned", p43Gates(c), "H2")

	c = p43Checks()
	c.HTFOK = false
	p43WantReject(t, "HTF unavailable", p43Gates(c), "fail-closed, H2")
}

func TestP43H3ExtensionBounds(t *testing.T) {
	c := p43Checks()
	c.DistATR = 2.0
	p43WantReject(t, "extended +2.0", p43Gates(c), "H3")

	c = p43Checks()
	c.DistATR = -1.0
	p43WantReject(t, "breakdown -1.0", p43Gates(c), "H3")
}

func TestP43H4OneHourCeilings(t *testing.T) {
	c := p43Checks()
	c.Dist1hATR = 2.6
	p43WantReject(t, "1h dist 2.6", p43Gates(c), "H4")

	c = p43Checks()
	c.RSI1h = 79
	p43WantReject(t, "1h RSI 79", p43Gates(c), "H4")
}

func TestP43H5OIGate(t *testing.T) {
	c := p43Checks()
	oi := -1.5
	c.OIChange1h = &oi
	p43WantReject(t, "OI 1h -1.5", p43Gates(c), "H5")

	c = p43Checks()
	oi1, oi4 := -0.2, -0.3
	c.OIChange1h, c.OIChange4h = &oi1, &oi4
	p43WantReject(t, "OI both falling", p43Gates(c), "H5")

	// Unavailable OI history does not hard-block (prompt-side soft
	// fail instead).
	c = p43Checks()
	c.OIChange1h, c.OIChange4h = nil, nil
	d := p43Open()
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, p43Gates(c)); err != nil {
		t.Fatalf("OI unavailable: err = %v, want pass", err)
	}
}

func TestP43H6ChasingBlock(t *testing.T) {
	c := p43Checks()
	c.VolRatio = 1.25
	c.DistATR = 0.6
	p43WantReject(t, "chasing band extended", p43Gates(c), "H6")

	// Same ratio band but price near EMA20 (a pullback, not a
	// chase): not blocked.
	c = p43Checks()
	c.VolRatio = 1.25
	c.DistATR = 0.3
	d := p43Open()
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, p43Gates(c)); err != nil {
		t.Fatalf("chasing band not extended: err = %v, want pass", err)
	}
}

func TestP43H7StructuralStopHardUnderPricing(t *testing.T) {
	// Stop 96 sits inside swing low 95: pricing mode alone would
	// price it; P43 rejects it outright.
	gates := p43Gates(p43Checks())
	d := p43Open()
	d.StopLoss = 96
	d.TakeProfit = 118 // keep R:R ≥ 1.8 so only H7 can reject
	err := validateDecision(&d, 1000, 10, 10, 3, 3, gates)
	if err == nil || !strings.Contains(err.Error(), "H7") {
		t.Fatalf("inside-structure stop under pricing+P43: err = %v, want H7 rejection", err)
	}
}

func TestP43H7RRHardUnderPricing(t *testing.T) {
	// R:R 1.5 (stop 94 dist 6, TP 109): with P43 on, pricing mode
	// must NOT admit it below the configured 1.8.
	gates := p43Gates(p43Checks())
	d := p43Open()
	d.TakeProfit = 109
	err := validateDecision(&d, 1000, 10, 10, 3, 3, gates)
	if err == nil || !strings.Contains(err.Error(), "risk/reward ratio too low") {
		t.Fatalf("sub-threshold R:R under pricing+P43: err = %v, want rejection", err)
	}

	// Same geometry with P43 off: pricing mode still admits it
	// (pre-P43 behavior preserved).
	gates.p43HardGates = false
	d2 := p43Open()
	d2.TakeProfit = 109
	if err := validateDecision(&d2, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("sub-threshold R:R under pricing without P43: err = %v, want priced admission", err)
	}
	if len(d2.PricingNotes) == 0 {
		t.Fatal("priced admission should carry a pricing note")
	}
}

func TestP43H8FundingCap(t *testing.T) {
	c := p43Checks()
	c.FundingRate = 0.0006
	p43WantReject(t, "funding 0.06%", p43Gates(c), "H8")
}

func TestP43FailClosedOnMissingChecks(t *testing.T) {
	gates := p43Gates(nil)
	p43WantReject(t, "nil checks", gates, "fail-closed, H3")
}

func TestP43ShortOpensUnaffected(t *testing.T) {
	// The H-gates encode long-playbook geometry; a short open with
	// long-hostile checks is not the P43 block's business (other
	// gates still apply, all off here).
	c := p43Checks()
	c.Aligned4h = false
	gates := p43Gates(c)
	d := Decision{
		Symbol: "SOLUSDT", Action: "open_short", Leverage: 5,
		PositionSizeUSD: 100, StopLoss: 106, TakeProfit: 88, Confidence: 90,
	}
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("short open: err = %v, want pass (P43 is long-only)", err)
	}
}

func TestP43ComputedChecksPrintHTF(t *testing.T) {
	line := formatComputedChecks(p43Checks())
	for _, want := range []string{"4h_aligned = yes", "1h_aligned = yes", "1h dist_to_ema20 = +0.80 ATR", "1h RSI14 = 55.0"} {
		if !strings.Contains(line, want) {
			t.Errorf("computed checks line missing %q: %s", want, line)
		}
	}
}

func TestP43PromptCoherence(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.GuardPricingMode = true
	cfg.RiskControl.P43HardGates = true
	cfg.RiskControl.MinRiskRewardRatio = 1.8
	cfg.RiskControl.RequireStructuralStop = true
	prompt := NewStrategyEngine(&cfg).BuildSystemPrompt(1000, "balanced")

	for _, want := range []string{
		"P43 HARD GATES (kernel)",
		"P43 Entry Gates",
		"confirmed only by true expansion (ratio ≥ 1.5)",
		"chasing 1.0-1.5 / expanding >= 1.5",
		"Kernel-enforced (P43 H7)",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("P43 prompt missing %q", want)
		}
	}
	for _, gone := range []string{
		"must show expansion (ratio ≥ 1.0)",
		"are NOT rejected — the kernel prices your position size by the STRUCTURAL risk distance",
		"when your stop sits inside the printed swing point, position size is priced by the full distance",
	} {
		if strings.Contains(prompt, gone) {
			t.Errorf("P43 prompt still contains pricing-superseded wording %q", gone)
		}
	}
}
