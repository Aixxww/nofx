package kernel

import (
	"encoding/json"
	"strings"
	"testing"
)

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

func p45ShortChecks() *primaryChecks {
	oi1, oi4 := 1.1, 0.9
	return &primaryChecks{
		Timeframe: "15m", ATR14: 2, EMA20: 100.6, DistATR: -0.3,
		SwingLow: 88, SwingHigh: 105, VolRatio: 1.25, VolBars: 20, OK: true,
		HTFOK: true, ShortAligned4h: true, ShortAligned1h: true,
		Dist1hATR: -1.1, RSI1h: 42.0,
		OIChange1h: &oi1, OIChange4h: &oi4,
		FundingRate: 0.0001, FundingKnown: true, FundingIntervalHours: 8,
	}
}

func p45ShortMeta(tags ...string) *candidateMeta {
	return &candidateMeta{BoardSide: "short", PatternTags: tags}
}

func TestShortCodeConfidenceStrongPasses(t *testing.T) {
	// Full marks: 70 (base) + 3 (home dist [-1.2, +0.5]) + 5 (active vol [1.0, 1.5) near EMA20)
	// + 4 (dual OI > 0) + 3 (1h headroom RSI=42 >= 35 & Dist1h=-1.1 >= -1.8)
	// + 2 (favorable positive funding +0.01%/8h >= +0.005%/8h)
	// + 3 (structural RR (100-88)/(105-100) = 2.4 >= 2.0) = 90.
	score, scored := computeShortCodeConfidence(p45ShortChecks(), p45ShortMeta("oversold_bounce"), 100)
	if !scored || score != 90 {
		t.Fatalf("full-marks short score = %d scored=%v, want 90/true", score, scored)
	}

	// Clean active rejection without OI/headroom/funding/RR extras:
	// 70 + 3 (home dist) + 5 (expansion vol 1.6) = 78 >= 75.
	clean := p45ShortChecks()
	clean.VolRatio = 1.6
	clean.OIChange1h, clean.OIChange4h = nil, nil
	clean.RSI1h = 31.0
	clean.FundingRate = -0.0001
	clean.SwingLow = 95 // structural RR (100-95)/(105-100) = 1.0 < 2.0
	if s, ok := computeShortCodeConfidence(clean, p45ShortMeta("oversold_bounce"), 100); !ok || s != 78 {
		t.Fatalf("clean active short score = %d ok=%v, want 78/true", s, ok)
	}

	// Quiet low-volume bounce (< 0.6 -> 0 pts, 0 soft fails) with dual OI confirmation:
	// 70 + 3 (home dist) + 0 (quiet vol) + 4 (dual OI) = 77 >= 75.
	quietConfirmed := *clean
	oi1, oi4 := 0.8, 0.5
	quietConfirmed.VolRatio = 0.45
	quietConfirmed.OIChange1h, quietConfirmed.OIChange4h = &oi1, &oi4
	if s, ok := computeShortCodeConfidence(&quietConfirmed, p45ShortMeta("oversold_bounce"), 100); !ok || s != 77 {
		t.Fatalf("quiet OI-confirmed short score = %d ok=%v, want 77/true", s, ok)
	}
}

func TestShortCodeConfidenceWeakBelow75(t *testing.T) {
	// 1. Quiet unconfirmed dead-tape drift: 70 + 3 (home dist) = 73 < 75.
	deadTape := p45ShortChecks()
	deadTape.VolRatio = 0.45
	deadTape.OIChange1h, deadTape.OIChange4h = nil, nil
	deadTape.RSI1h = 31.0
	deadTape.FundingRate = -0.0001
	deadTape.SwingLow = 96
	if s, ok := computeShortCodeConfidence(deadTape, p45ShortMeta("oversold_bounce"), 100); !ok || s != 73 {
		t.Fatalf("dead-tape quiet short score = %d ok=%v, want 73/true", s, ok)
	}

	// 2. Churn volume [0.6, 1.0) soft fail even with dual OI: 70 + 3 + 4 - 5 = 72 < 75.
	churn := *deadTape
	oi1, oi4 := 0.7, 0.4
	churn.VolRatio = 0.80
	churn.OIChange1h, churn.OIChange4h = &oi1, &oi4
	if s, ok := computeShortCodeConfidence(&churn, p45ShortMeta("oversold_bounce"), 100); !ok || s != 72 {
		t.Fatalf("churn short score = %d ok=%v, want 72/true", s, ok)
	}

	// 3. Downside-extended "shorting in the hole" (DistATR = -1.6 < -1.2):
	// 70 + 0 (ext dist) + 0 (quiet vol) - 5 (ext soft fail) = 65 < 75.
	inHole := *deadTape
	inHole.DistATR = -1.60
	inHole.SwingLow = 101 // entry < SwingLow: no structural box RR
	if s, ok := computeShortCodeConfidence(&inHole, p45ShortMeta("oversold_bounce"), 100); !ok || s != 65 {
		t.Fatalf("downside-extended short score = %d ok=%v, want 65/true", s, ok)
	}

	// 4. Crowded capitulation squeeze trap (rising OI +4 offset by 1h RSI=24 < 28
	// capitulation soft fail AND 4h-settled -0.015% -> -0.030%/8h crowded funding soft fail):
	// 70 + 3 (home) + 0 (quiet vol) + 4 (OI) - 10 (2 soft fails) = 67 < 75.
	crowded := *deadTape
	crowded.OIChange1h, crowded.OIChange4h = &oi1, &oi4
	crowded.RSI1h = 24.0
	crowded.FundingRate = -0.00015
	crowded.FundingIntervalHours = 4 // equiv8h = -0.00030 <= -0.00025
	if s, ok := computeShortCodeConfidence(&crowded, p45ShortMeta("oversold_bounce"), 100); !ok || s != 67 {
		t.Fatalf("crowded capitulation short score = %d ok=%v, want 67/true", s, ok)
	}

	// 5. HTF short misalignment scores 0 (scored=true).
	misaligned := p45ShortChecks()
	misaligned.ShortAligned1h = false
	if s, ok := computeShortCodeConfidence(misaligned, p45ShortMeta("oversold_bounce"), 100); !ok || s != 0 {
		t.Fatalf("misaligned short score = %d ok=%v, want 0/true", s, ok)
	}
}

func TestShortCodeConfidenceScopeAndUnscored(t *testing.T) {
	// Non-playbook pattern (squeeze_setup) must stay unscored.
	if _, scored := computeShortCodeConfidence(p45ShortChecks(), p45ShortMeta("squeeze_setup"), 100); scored {
		t.Fatal("squeeze_setup short must not be scored")
	}
	// Scheme C* supplement shape (empty BoardSide, nil PatternTags) must stay unscored.
	if _, scored := computeShortCodeConfidence(p45ShortChecks(), &candidateMeta{}, 100); scored {
		t.Fatal("untagged supplement short must not be scored")
	}
	// Missing candidate metadata must stay unscored.
	if _, scored := computeShortCodeConfidence(p45ShortChecks(), nil, 100); scored {
		t.Fatal("nil metadata short must not be scored")
	}
	// Long-board candidate must not be scored by the short rubric.
	longBoard := &candidateMeta{BoardSide: "long", PatternTags: []string{"oversold_bounce"}}
	if _, scored := computeShortCodeConfidence(p45ShortChecks(), longBoard, 100); scored {
		t.Fatal("long-board candidate must not be scored by short rubric")
	}
	// HTF unavailable must stay unscored.
	noHTF := p45ShortChecks()
	noHTF.HTFOK = false
	if _, scored := computeShortCodeConfidence(noHTF, p45ShortMeta("oversold_bounce"), 100); scored {
		t.Fatal("HTFOK=false short must not be scored")
	}
}

func TestShortCodeConfidenceGateAndDecisionJSON(t *testing.T) {
	mkGates := func(c *primaryChecks, minCode int, meta *candidateMeta) decisionGateParams {
		g := decisionGateParams{
			minPositionSize:     12,
			minRiskRewardRatio:  2.0,
			minCodeConfidence:   minCode,
			p43HardGates:        true,
			symmetricShortGates: true,
			priceOf:             func(string) (float64, bool) { return 100, true },
			checksOf:            func(string) *primaryChecks { return c },
		}
		if meta != nil {
			mCopy := *meta
			g.candidateMetaOf = func(string) (candidateMeta, bool) {
				return mCopy, true
			}
		}
		return g
	}

	rawShortResp := `<reasoning>short check</reasoning><decision>[{"symbol":"POWERUSDT","action":"open_short","leverage":5,"position_size_usd":100,"stop_loss":105,"take_profit":90,"confidence":76,"reasoning":"bounce rejection"}]</decision>`

	// 1. Strong scored short (score 90 >= 75): passes full validation, and serialized
	// decision_json carries code_confidence.
	strongGates := mkGates(p45ShortChecks(), 75, p45ShortMeta("oversold_bounce"))
	fd, err := parseFullDecisionResponse(rawShortResp, 1000, 10, 10, 3, 3, strongGates)
	if err != nil {
		t.Fatalf("parseFullDecisionResponse strong short error: %v", err)
	}
	if len(fd.Decisions) != 1 || fd.Decisions[0].CodeConfidence == nil || *fd.Decisions[0].CodeConfidence != 90 {
		t.Fatalf("strong short Decisions = %+v, want 1 kept with CodeConfidence=90", fd.Decisions)
	}
	decisionJSON, err := json.Marshal(fd.Decisions)
	if err != nil {
		t.Fatalf("marshal decision_json: %v", err)
	}
	if !strings.Contains(string(decisionJSON), `"code_confidence":90`) {
		t.Fatalf("decision_json %s missing code_confidence:90", string(decisionJSON))
	}

	// Signal-managed exit mode also populates CodeConfidence for open_short.
	sigShort := Decision{
		Symbol: "POWERUSDT", Action: "open_short", Leverage: 5,
		PositionSizeUSD: 100, StopLoss: 105, TakeProfit: 0, Confidence: 76,
	}
	if err := validateDecisionForMode(&sigShort, 1000, 10, 10, 3, 3, true, strongGates); err != nil {
		t.Fatalf("signal-managed strong short failed: %v", err)
	}
	if sigShort.CodeConfidence == nil || *sigShort.CodeConfidence != 90 {
		t.Fatalf("signal-managed short CodeConfidence = %v, want 90", sigShort.CodeConfidence)
	}

	// 2. Weak scored short (score 73 < 75): gate rejects, DroppedDecisions records
	// min_code_confidence rejection and preserves Proposal.CodeConfidence = 73.
	weakChecks := p45ShortChecks()
	weakChecks.VolRatio = 0.45
	weakChecks.OIChange1h, weakChecks.OIChange4h = nil, nil
	weakChecks.RSI1h = 31.0
	weakChecks.FundingRate = -0.0001
	weakChecks.SwingLow = 96
	weakGates := mkGates(weakChecks, 75, p45ShortMeta("oversold_bounce"))
	fdWeak, err := parseFullDecisionResponse(rawShortResp, 1000, 10, 10, 3, 3, weakGates)
	if err != nil {
		t.Fatalf("parseFullDecisionResponse weak short unexpected parse error: %v", err)
	}
	if len(fdWeak.Decisions) != 0 || len(fdWeak.DroppedDecisions) != 1 {
		t.Fatalf("weak short kept=%d dropped=%d, want 0/1", len(fdWeak.Decisions), len(fdWeak.DroppedDecisions))
	}
	if !strings.Contains(fdWeak.DroppedDecisions[0].Reason, "code confidence 73 below strategy minimum 75 (min_code_confidence)") {
		t.Fatalf("unexpected rejection reason: %q", fdWeak.DroppedDecisions[0].Reason)
	}
	if fdWeak.DroppedDecisions[0].Proposal == nil || fdWeak.DroppedDecisions[0].Proposal.CodeConfidence == nil || *fdWeak.DroppedDecisions[0].Proposal.CodeConfidence != 73 {
		t.Fatalf("dropped proposal CodeConfidence = %+v, want 73", fdWeak.DroppedDecisions[0].Proposal)
	}

	// 3. Unscored short (squeeze_setup and untagged C* supplement): passes gate with CodeConfidence == nil.
	for _, meta := range []*candidateMeta{p45ShortMeta("squeeze_setup"), {BoardSide: "", PatternTags: nil}} {
		unscoredGates := mkGates(weakChecks, 75, meta)
		fdUnscored, err := parseFullDecisionResponse(rawShortResp, 1000, 10, 10, 3, 3, unscoredGates)
		if err != nil {
			t.Fatalf("unscored short parse error: %v", err)
		}
		if len(fdUnscored.Decisions) != 1 || fdUnscored.Decisions[0].CodeConfidence != nil {
			t.Fatalf("unscored short must pass with nil CodeConfidence, got %+v", fdUnscored.Decisions)
		}
	}

	// 4. Gate off (minCodeConfidence = 0): weak scored short (73) passes and still records code_confidence in decision_json.
	gateOff := mkGates(weakChecks, 0, p45ShortMeta("oversold_bounce"))
	fdOff, err := parseFullDecisionResponse(rawShortResp, 1000, 10, 10, 3, 3, gateOff)
	if err != nil {
		t.Fatalf("gate-off short parse error: %v", err)
	}
	if len(fdOff.Decisions) != 1 || fdOff.Decisions[0].CodeConfidence == nil || *fdOff.Decisions[0].CodeConfidence != 73 {
		t.Fatalf("gate-off short must pass with CodeConfidence=73, got %+v", fdOff.Decisions)
	}
	offJSON, err := json.Marshal(fdOff.Decisions)
	if err != nil {
		t.Fatalf("marshal gate-off decision_json: %v", err)
	}
	if !strings.Contains(string(offJSON), `"code_confidence":73`) {
		t.Fatalf("gate-off decision_json %s missing code_confidence:73", string(offJSON))
	}
}

func TestFunnelArchetypes_RemainUnscoredWithExplicitTelemetry(t *testing.T) {
	// Funnel archetypes (funnel_long, short_downtrend, short_distribution) must NOT
	// bind the inverted legacy P45 rubric (scored=false, CodeConfidence=nil), and
	// must emit an explicit PricingNotes telemetry note whenever min_code_confidence > 0.
	cases := []struct {
		action string
		side   string
		tag    string
		checks *primaryChecks
	}{
		{action: "open_long", side: "long", tag: "funnel_long", checks: p45Checks()},
		{action: "open_short", side: "short", tag: "short_downtrend", checks: p45ShortChecks()},
		{action: "open_short", side: "short", tag: "short_distribution", checks: p45ShortChecks()},
	}
	for _, tc := range cases {
		// Force checks that would score < 75 under legacy P45 (e.g. misaligned 4h) to prove no legacy gate fires!
		chk := *tc.checks
		chk.Aligned4h = false
		chk.ShortAligned4h = false

		d := &Decision{Symbol: "SUIUSDT", Action: tc.action, Confidence: 82}
		g := decisionGateParams{
			minCodeConfidence: 75,
			ai500FunnelV2:     true,
			checksOf:          func(string) *primaryChecks { return &chk },
			priceOf:           func(string) (float64, bool) { return 100, true },
			candidateMetaOf: func(string) (candidateMeta, bool) {
				return candidateMeta{BoardSide: tc.side, PatternTags: []string{tc.tag}}, true
			},
		}
		if err := scoreDecisionConfidence(d, g); err != nil {
			t.Fatalf("%s (%s) unexpectedly rejected by legacy P45 gate: %v", tc.tag, tc.action, err)
		}
		if d.CodeConfidence != nil {
			t.Fatalf("%s expected CodeConfidence=nil (scored=false), got %d", tc.tag, *d.CodeConfidence)
		}
		if len(d.PricingNotes) != 1 || !strings.Contains(d.PricingNotes[0], "min_code_confidence=75 inactive") || !strings.Contains(d.PricingNotes[0], tc.tag) {
			t.Fatalf("%s expected explicit inactive min_code_confidence telemetry note, got %v", tc.tag, d.PricingNotes)
		}

		// When min_code_confidence == 0, no note is needed.
		dOff := &Decision{Symbol: "SUIUSDT", Action: tc.action, Confidence: 82}
		g.minCodeConfidence = 0
		if err := scoreDecisionConfidence(dOff, g); err != nil {
			t.Fatalf("%s (gate off) unexpected err: %v", tc.tag, err)
		}
		if dOff.CodeConfidence != nil || len(dOff.PricingNotes) != 0 {
			t.Fatalf("%s (gate off) expected nil CodeConfidence & empty PricingNotes, got %v / %v", tc.tag, dOff.CodeConfidence, dOff.PricingNotes)
		}
	}
}
