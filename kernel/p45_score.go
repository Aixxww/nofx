package kernel

import (
	"fmt"
	"nofx/logger"
)

// P45 / P1-1: deterministic confidence scoring. The P43 prompt
// rubric asks a small LLM to do arithmetic over the Computed
// checks and report the sum as its confidence; the reviewed book
// showed the self-reported numbers carry no information (every
// open self-reported 80–88, winners and losers alike, and at least
// one trade's stated risk_usd did not match its own size × stop).
// This file computes the SAME rubric in code from the SAME inputs
// and records it on the decision (code_confidence) next to the
// model's self-report, so the two can be calibrated against
// forward returns offline.
//
// Per agy's prescription the code score was RECORDED ONLY until
// calibration showed whether it discriminates. WIN live review
// 2026-12-31 (12 closed: 7 losses all scored 73-74, 4 wins +
// breakeven all 78-88; model self-report 76-78 throughout, no
// discrimination) led the user to enable an opt-in gate:
// min_code_confidence rejects scored long opens below the
// threshold. Unscored opens (shorts, non-playbook patterns)
// pass; the score still sizes nothing.
//
// Rubric mapping (prompt text → code), with the interpretation
// choices made explicit:
//   - Base 70 requires the hard-rule context: HTF alignment from
//     the checks (H2) and a playbook pattern tag (trend_continuation
//     = Playbook A pullback, strong_breakout = Playbook B breakout).
//     Without pattern metadata the rubric is undefined → not scored.
//   - +6 strong_breakout tag.
//   - Volume points aligned with P46 Round 2 bucket evidence (in-sample,
//     n=361 dedup events: VolRatio >= 1.5 least-bad expectancy, [1.0, 1.5)
//     highest +1R touch rate, [0.6, 1.0) worst expectancy):
//       * vol >= 1.5: +5 (confirmed expansion, both playbooks)
//       * 1.0 <= vol < 1.5: +5 on trend_continuation, +3 on strong_breakout
//         (healthy advance, never a soft fail)
//       * 0.6 <= vol < 1.0: soft fail on both playbooks (stagnant churn band)
//       * vol < 0.6: neutral (0 pts, 0 soft fails) on trend_continuation;
//         soft fail on strong_breakout (unconfirmed dry breakout).
//   - +4 when 1h and 4h OI changes are both > 0 (unknown OI scores
//     nothing, either way).
//   - +3 when dist_to_ema20 sits in the playbook's home band
//     (A: [-0.5, +1.2] ATR; B: [0.0, +1.2] ATR). Dist in the
//     extension band (+1.2, +1.8] is a soft fail.
//   - +3 when structural R:R >= 2.0, defined as (swing high −
//     entry) / (entry − swing low) on the primary timeframe — the
//     only R:R the kernel can compute without trusting the model's
//     own target.
//   - −5 per soft condition failure (monotonic: −5 * softFails when
//     softFails >= 1).

func computeCodeConfidence(checks *primaryChecks, meta *candidateMeta, entryPrice float64) (int, bool) {
	if checks == nil || !checks.OK || !checks.HTFOK || meta == nil || entryPrice <= 0 {
		return 0, false
	}
	breakout := false
	pullback := false
	for _, tag := range meta.PatternTags {
		switch tag {
		case "strong_breakout":
			breakout = true
		case "trend_continuation":
			pullback = true
		}
	}
	if !breakout && !pullback {
		return 0, false
	}
	if !checks.Aligned4h || !checks.Aligned1h {
		return 0, true // base condition fails: rubric score is 0
	}
	score := 70
	if breakout {
		score += 6
	}
	softFails := 0
	volPts, volSoftFail := scorePlaybookVolumeBand(checks.VolRatio, breakout)
	score += volPts
	if volSoftFail {
		softFails++
	}
	if checks.OIChange1h != nil && checks.OIChange4h != nil && *checks.OIChange1h > 0 && *checks.OIChange4h > 0 {
		score += 4
	}
	dist := checks.DistATR
	homeLow := -0.5
	if breakout {
		homeLow = 0.0
	}
	switch {
	case dist >= homeLow && dist <= 1.2:
		score += 3
	case dist > 1.2 && dist <= 1.8:
		softFails++ // extension band
	}
	if checks.SwingLow > 0 && checks.SwingHigh > entryPrice && entryPrice > checks.SwingLow {
		structuralRR := (checks.SwingHigh - entryPrice) / (entryPrice - checks.SwingLow)
		if structuralRR >= 2.0 {
			score += 3
		}
	}
	if softFails >= 1 {
		score -= 5 * softFails
	}
	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	return score, true
}

// scorePlaybookVolumeBand encodes the playbook-specific volume-ratio scoring
// shared with BuildSystemPrompt Decision Discipline #3 (engine_prompt.go:176):
//   - vol >= 1.5: +5 pts on both playbooks (confirmed expansion)
//   - 1.0 <= vol < 1.5: +5 pts on trend_continuation (right-side advance near EMA20),
//     +3 pts on strong_breakout (constructive participation, no soft fail)
//   - 0.6 <= vol < 1.0: 0 pts + 1 soft fail (-5 pts) on both playbooks (churn band)
//   - vol < 0.6: 0 pts + 0 soft fails on trend_continuation (healthy quiet pullback);
//     0 pts + 1 soft fail (-5 pts) on strong_breakout (unconfirmed dry breakout).
func scorePlaybookVolumeBand(vol float64, breakout bool) (pts int, softFail bool) {
	switch {
	case vol >= 1.5:
		return 5, false
	case !breakout && vol >= 1.0:
		return 5, false
	case breakout && vol >= 1.0:
		return 3, false
	case vol >= 0.6:
		return 0, true
	case breakout:
		return 0, true
	default:
		return 0, false
	}
}

// scoreDecisionConfidence computes and records the P1-1 code score
// on a long open. Called from validation after the P43 hard gates.
// When min_code_confidence is configured, a scored open below the
// threshold is rejected; unscored opens pass. Never resizes.
func scoreDecisionConfidence(d *Decision, gates decisionGateParams) error {
	if gates.checksOf == nil || gates.priceOf == nil {
		return nil
	}
	checks := gates.checksOf(d.Symbol)
	if checks == nil || !checks.OK {
		return nil
	}
	entryPrice, ok := gates.priceOf(d.Symbol)
	if !ok || entryPrice <= 0 {
		return nil
	}
	var meta *candidateMeta
	if gates.candidateMetaOf != nil {
		if m, found := gates.candidateMetaOf(d.Symbol); found {
			meta = &m
		}
	}
	score, scored := computeCodeConfidence(checks, meta, entryPrice)
	if !scored {
		return nil
	}
	d.CodeConfidence = &score
	if gates.minCodeConfidence > 0 && score < gates.minCodeConfidence {
		return fmt.Errorf("%s code confidence %d below strategy minimum %d (min_code_confidence), rejecting open", d.Symbol, score, gates.minCodeConfidence)
	}
	if diff := score - d.Confidence; diff >= 10 || diff <= -10 {
		logger.Infof("📐 [P45] %s code confidence %d vs model self-report %d (Δ%+d)", d.Symbol, score, d.Confidence, diff)
	}
	return nil
}
