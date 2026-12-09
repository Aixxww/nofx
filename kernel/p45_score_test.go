package kernel

import "testing"

// P45 / P1-1: deterministic rubric scoring (mirror of the P43
// prompt rubric over the Computed checks). Entry 100 throughout.

func p45Checks() *primaryChecks {
	oi1, oi4 := 1.2, 0.8
	return &primaryChecks{
		Timeframe: "15m", ATR14: 2, EMA20: 99, DistATR: 0.5,
		SwingLow: 95, SwingHigh: 112, VolRatio: 0.5, VolBars: 20, OK: true,
		HTFOK: true, Aligned4h: true, Aligned1h: true,
		OIChange1h: &oi1, OIChange4h: &oi4,
	}
}

func p45Meta(tags ...string) *candidateMeta {
	return &candidateMeta{BoardSide: "long", PatternTags: tags}
}

func TestCodeConfidenceFullMarksPullback(t *testing.T) {
	// 70 + 5 (quiet pullback volume) + 4 (OI both up) + 3 (home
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
	c.VolRatio = 1.2 // chase band on a pullback: one soft fail, no volume points
	// 70 + 0 + 4 + 3 + 3 - 5 = 75.
	score, _ := computeCodeConfidence(c, p45Meta("trend_continuation"), 100)
	if score != 75 {
		t.Fatalf("score = %d, want 75", score)
	}
}

func TestCodeConfidenceBreakoutWeakVolumeSoftFail(t *testing.T) {
	c := p45Checks()
	c.VolRatio = 0.8 // breakout without expansion: soft fail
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
	c.DistATR = 1.5 // extension band: soft fail instead of home-band +3
	c.VolRatio = 0.8 // normal pullback volume: +3
	// 70 + 3 + 4 + 0 + 3 - 5 = 75.
	score, _ := computeCodeConfidence(c, p45Meta("trend_continuation"), 100)
	if score != 75 {
		t.Fatalf("score = %d, want 75", score)
	}
}
