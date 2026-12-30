package kernel

import "testing"

// P45 / P1-1: deterministic rubric scoring (mirror of the P43
// prompt rubric over the Computed checks). Entry 100 throughout.

func p45Checks() *primaryChecks {
	oi1, oi4 := 1.2, 0.8
	return &primaryChecks{
		Timeframe: "15m", ATR14: 2, EMA20: 99, DistATR: 0.5,
		SwingLow: 95, SwingHigh: 112, VolRatio: 1.2, VolBars: 20, OK: true,
		HTFOK: true, Aligned4h: true, Aligned1h: true,
		OIChange1h: &oi1, OIChange4h: &oi4,
	}
}

func p45Meta(tags ...string) *candidateMeta {
	return &candidateMeta{BoardSide: "long", PatternTags: tags}
}

func TestCodeConfidenceFullMarksPullback(t *testing.T) {
	// 70 + 5 (healthy [1.0, 1.5) advance volume) + 4 (OI both up) + 3 (home
	// band) + 3 (structural RR 2.4) = 85.
	score, scored := computeCodeConfidence(p45Checks(), p45Meta("trend_continuation"), 100)
	if !scored || score != 85 {
		t.Fatalf("score = %d scored=%v, want 85/true", score, scored)
	}
}

func TestCodeConfidenceBreakout(t *testing.T) {
	c := p45Checks()
	c.VolRatio = 1.8
	c.OIChange1h, c.OIChange4h = nil, nil
	c.SwingHigh = 105 // structural RR (105-100)/(100-95) = 1.0: no points
	// 70 + 6 (breakout) + 5 (expansion volume) + 3 (home band) = 84.
	score, scored := computeCodeConfidence(c, p45Meta("strong_breakout"), 100)
	if !scored || score != 84 {
		t.Fatalf("score = %d scored=%v, want 84/true", score, scored)
	}
}

func TestCodeConfidenceMisalignedScoresZero(t *testing.T) {
	c := p45Checks()
	c.Aligned1h = false
	score, scored := computeCodeConfidence(c, p45Meta("trend_continuation"), 100)
	if !scored || score != 0 {
		t.Fatalf("score = %d scored=%v, want 0/true (base condition failed)", score, scored)
	}
}

func TestCodeConfidenceNoPatternNotScored(t *testing.T) {
	if _, scored := computeCodeConfidence(p45Checks(), p45Meta("squeeze_setup"), 100); scored {
		t.Fatal("non-playbook pattern must not be scored")
	}
	if _, scored := computeCodeConfidence(p45Checks(), nil, 100); scored {
		t.Fatal("missing metadata must not be scored")
	}
}

func TestCodeConfidenceExactlyOneSoftFail(t *testing.T) {
	c := p45Checks()
	c.VolRatio = 0.8 // [0.6, 1.0) stagnant churn band: one soft fail, no volume points
	// 70 + 0 + 4 + 3 + 3 - 5 = 75.
	score, _ := computeCodeConfidence(c, p45Meta("trend_continuation"), 100)
	if score != 75 {
		t.Fatalf("score = %d, want 75", score)
	}
}

func TestCodeConfidenceBreakoutWeakVolumeSoftFail(t *testing.T) {
	c := p45Checks()
	c.VolRatio = 0.8 // breakout in [0.6, 1.0) weak band: soft fail
	c.OIChange1h, c.OIChange4h = nil, nil
	c.SwingHigh = 105
	// 70 + 6 + 0 + 3 - 5 = 74.
	score, _ := computeCodeConfidence(c, p45Meta("strong_breakout"), 100)
	if score != 74 {
		t.Fatalf("score = %d, want 74", score)
	}
}

func TestCodeConfidenceExtensionSoftFail(t *testing.T) {
	c := p45Checks()
	c.DistATR = 1.5  // extension band: soft fail instead of home-band +3
	c.VolRatio = 1.2 // healthy [1.0, 1.5) advance volume: +5
	// 70 + 5 + 4 + 0 + 3 - 5 = 77.
	score, _ := computeCodeConfidence(c, p45Meta("trend_continuation"), 100)
	if score != 77 {
		t.Fatalf("score = %d, want 77", score)
	}
}

func TestCodeConfidenceHTFUnavailableUnscored(t *testing.T) {
	c := p45Checks()
	c.HTFOK = false
	c.Aligned4h = false
	c.Aligned1h = false
	score, scored := computeCodeConfidence(c, p45Meta("trend_continuation"), 100)
	if scored || score != 0 {
		t.Fatalf("HTFOK=false must be unscored (0, false), got (%d, %v)", score, scored)
	}
}

func TestCodeConfidenceMonotonicSoftFailPenalty(t *testing.T) {
	// 1 soft fail on breakout (vol=0.8 < 1.5, dist=0.5 in home band):
	// 70 + 6 (breakout) + 0 (vol) + 3 (home dist) - 5 = 74.
	c1 := p45Checks()
	c1.VolRatio = 0.8
	c1.DistATR = 0.5
	c1.OIChange1h, c1.OIChange4h = nil, nil
	c1.SwingHigh = 105
	s1, ok1 := computeCodeConfidence(c1, p45Meta("strong_breakout"), 100)
	if !ok1 || s1 != 74 {
		t.Fatalf("1 soft fail score = %d ok=%v, want 74/true", s1, ok1)
	}

	// 2 soft fails on breakout (vol=0.8 < 1.5, dist=1.5 in extension band):
	// 70 + 6 (breakout) + 0 (vol) + 0 (dist) - 10 = 66.
	c2 := p45Checks()
	c2.VolRatio = 0.8
	c2.DistATR = 1.5
	c2.OIChange1h, c2.OIChange4h = nil, nil
	c2.SwingHigh = 105
	s2, ok2 := computeCodeConfidence(c2, p45Meta("strong_breakout"), 100)
	if !ok2 || s2 != 66 {
		t.Fatalf("2 soft fails score = %d ok=%v, want 66/true", s2, ok2)
	}
	if s2 >= s1 {
		t.Fatalf("2-soft-fail score %d must be strictly less than 1-soft-fail score %d", s2, s1)
	}
}

func TestCodeConfidenceVolumeBandCoverage(t *testing.T) {
	// Round 2 aligned doctrine:
	// 1. Continuation with expansion volume (>= 1.5) earns +5 (no soft fail):
	//    70 + 5 (vol) + 4 (OI) + 3 (home) + 3 (RR) = 85.
	pbExp := p45Checks()
	pbExp.VolRatio = 1.6
	if s, ok := computeCodeConfidence(pbExp, p45Meta("trend_continuation"), 100); !ok || s != 85 {
		t.Fatalf("trend_continuation vol=1.6 score = %d ok=%v, want 85/true", s, ok)
	}

	// 2. Continuation with quiet volume (< 0.6) is neutral (0 vol pts, 0 soft fails):
	//    70 + 0 (vol) + 4 (OI) + 3 (home) + 3 (RR) = 80.
	pbQuiet := p45Checks()
	pbQuiet.VolRatio = 0.45
	if s, ok := computeCodeConfidence(pbQuiet, p45Meta("trend_continuation"), 100); !ok || s != 80 {
		t.Fatalf("trend_continuation vol=0.45 score = %d ok=%v, want 80/true", s, ok)
	}

	// 3. Breakout with 1.0 <= vol < 1.5 earns +3 (healthy advance, NOT a soft fail):
	//    70 + 6 (breakout) + 3 (vol) + 3 (home) = 82.
	boAdv := p45Checks()
	boAdv.VolRatio = 1.2
	boAdv.OIChange1h, boAdv.OIChange4h = nil, nil
	boAdv.SwingHigh = 105
	if s, ok := computeCodeConfidence(boAdv, p45Meta("strong_breakout"), 100); !ok || s != 82 {
		t.Fatalf("strong_breakout vol=1.2 score = %d ok=%v, want 82/true", s, ok)
	}

	// 4. Breakout with dry volume (< 0.6) is unconfirmed (soft fail -5):
	//    70 + 6 (breakout) + 0 (vol) + 3 (home) - 5 = 74.
	boDry := p45Checks()
	boDry.VolRatio = 0.45
	boDry.OIChange1h, boDry.OIChange4h = nil, nil
	boDry.SwingHigh = 105
	if s, ok := computeCodeConfidence(boDry, p45Meta("strong_breakout"), 100); !ok || s != 74 {
		t.Fatalf("strong_breakout vol=0.45 score = %d ok=%v, want 74/true", s, ok)
	}
}

func TestScoreDecisionConfidenceOnlyAfterAllGatesPass(t *testing.T) {
	gates := decisionGateParams{
		minPositionSize:    12,
		minRiskRewardRatio: 2.0,
		priceOf:            func(string) (float64, bool) { return 100, true },
		checksOf:           func(string) *primaryChecks { return p45Checks() },
		candidateMetaOf: func(string) (candidateMeta, bool) {
			return *p45Meta("trend_continuation"), true
		},
	}

	// Fails R:R gate (risk=5, reward=5 -> R:R 1.0 < 2.0): CodeConfidence must stay nil.
	rejected := Decision{
		Symbol: "SOLUSDT", Action: "open_long", Leverage: 5,
		PositionSizeUSD: 100, StopLoss: 95, TakeProfit: 105, Confidence: 85,
	}
	if err := validateDecisionForMode(&rejected, 1000, 10, 10, 3, 3, false, gates); err == nil {
		t.Fatal("expected R:R gate rejection")
	}
	if rejected.CodeConfidence != nil {
		t.Fatalf("rejected open must not be scored, got CodeConfidence=%d", *rejected.CodeConfidence)
	}

	// Passes all gates (R:R = 2.0): CodeConfidence must be populated.
	passed := Decision{
		Symbol: "SOLUSDT", Action: "open_long", Leverage: 5,
		PositionSizeUSD: 100, StopLoss: 95, TakeProfit: 110, Confidence: 85,
	}
	if err := validateDecisionForMode(&passed, 1000, 10, 10, 3, 3, false, gates); err != nil {
		t.Fatalf("expected pass, got %v", err)
	}
	if passed.CodeConfidence == nil || *passed.CodeConfidence != 85 {
		t.Fatalf("passed open CodeConfidence = %v, want 85", passed.CodeConfidence)
	}

	// Signal-managed exit passing all gates: CodeConfidence must be populated.
	sig := Decision{
		Symbol: "SOLUSDT", Action: "open_long", Leverage: 5,
		PositionSizeUSD: 100, StopLoss: 95, TakeProfit: 0, Confidence: 85,
	}
	if err := validateDecisionForMode(&sig, 1000, 10, 10, 3, 3, true, gates); err != nil {
		t.Fatalf("expected signal-managed pass, got %v", err)
	}
	if sig.CodeConfidence == nil || *sig.CodeConfidence != 85 {
		t.Fatalf("signal-managed open CodeConfidence = %v, want 85", sig.CodeConfidence)
	}
}

func TestCodeConfidenceGate(t *testing.T) {
	mk := func(c *primaryChecks, tags ...string) (*Decision, decisionGateParams) {
		d := &Decision{Symbol: "TESTUSDT", Action: "open_long", Confidence: 76}
		g := decisionGateParams{
			minCodeConfidence: 75,
			checksOf:          func(string) *primaryChecks { return c },
			priceOf:           func(string) (float64, bool) { return 100, true },
			candidateMetaOf: func(string) (candidateMeta, bool) {
				return *p45Meta(tags...), true
			},
		}
		return d, g
	}
	// Score 74 (breakout weak volume): rejected, score still recorded.
	c := p45Checks()
	c.VolRatio = 0.8
	c.OIChange1h, c.OIChange4h = nil, nil
	c.SwingHigh = 105
	d, g := mk(c, "strong_breakout")
	if err := scoreDecisionConfidence(d, g); err == nil {
		t.Fatal("score 74 below gate 75 must reject")
	}
	if d.CodeConfidence == nil || *d.CodeConfidence != 74 {
		t.Fatalf("recorded score = %v, want 74", d.CodeConfidence)
	}
	// Score 85: admitted.
	d, g = mk(p45Checks(), "trend_continuation")
	if err := scoreDecisionConfidence(d, g); err != nil {
		t.Fatalf("score 85 must pass gate: %v", err)
	}
	// Unscored pattern: passes regardless of gate.
	d, g = mk(p45Checks(), "squeeze_setup")
	if err := scoreDecisionConfidence(d, g); err != nil {
		t.Fatalf("unscored open must pass: %v", err)
	}
	// Gate off: low score passes.
	d, g = mk(c, "strong_breakout")
	g.minCodeConfidence = 0
	if err := scoreDecisionConfidence(d, g); err != nil {
		t.Fatalf("gate off must pass: %v", err)
	}
}
