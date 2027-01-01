package kernel

import (
	"fmt"
	"math"
	"nofx/logger"
	"nofx/provider/localdata"
	"strings"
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
// min_code_confidence rejects scored opens below the threshold,
// extended to oversold_bounce board shorts on 2026-12-31 after 3
// live shorts (POWER -2.47, FF -7.50, FIGHT +8.50). Unscored opens
// (non-playbook patterns, supplement/manual symbols without playbook
// metadata, and revised AI500 funnel archetypes funnel_long /
// short_downtrend / short_distribution) pass; the score still sizes nothing.
//
// IMPORTANT (FUNNEL-BACKTEST-0101 §4 & §7.1): DO NOT map revised AI500 funnel
// archetypes (funnel_long, short_downtrend, short_distribution) into the legacy
// P45 rubrics below or gate them with min_code_confidence. On the 328-round
// funnel survivor sample, legacy P45 scores exhibit a severe U-shaped inversion
// (<70 bucket p_res = 60.6% [+10.1pp lift] vs 70-79 bucket p_res = 28.6%-35.0%
// [-15.2pp lift]) because legacy P45 rewards dual-positive OI and 1.0-1.5x
// volume while penalizing DistATR > 1.2 and missing 4h alignment. Funnel
// archetypes therefore intentionally return scored=false and emit explicit
// telemetry/log notes whenever min_code_confidence > 0 is configured.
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

func computeCodeConfidence(checks *primaryChecks, meta *candidateMeta, entryPrice float64, relax1hOnly ...bool) (int, bool) {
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
	if !checks.Aligned1h || (!checks.Aligned4h && !(len(relax1hOnly) > 0 && relax1hOnly[0])) {
		return 0, true // base condition fails: rubric score is 0
	}
	score := 70
	if !checks.Aligned4h {
		score = 62 // 1h-only alignment penalty
	}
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

// Short-side P45 rubric constants for AI500 oversold_bounce short-board opens.
// ALL CONSTANTS BELOW ARE UNVALIDATED STARTING VALUES (2026-12-31, n=3 live
// shorts): chosen from short-side market mechanism and structural parity with
// the long P45 rubric + P43-S / P46 short bounds, NOT fitted to forward data.
// Note: microstructure fields (ls_div, netflow, tbr1h, room4h) are prompt-only
// locals inside BuildUserPrompt and are NOT accessible to the validation-time
// scorer without wiring new data paths; perp FundingRate serves as the
// scorer-accessible carry/crowding observable.
const (
	shortRubricBaseScore          = 70       // unvalidated starting value: 4h+1h short_aligned base
	shortHomeDistMinATR           = -1.2     // unvalidated starting value: primary EMA20 home band lower edge (mirrors +1.2 long)
	shortHomeDistMaxATR           = 0.5      // unvalidated starting value: primary EMA20 bounce upper edge (mirrors -0.5 long)
	shortRallyCeilATR             = 0.8      // unvalidated starting value: P43-S H3 primary rally ceiling (mirrors -0.8 long)
	shortHomeDistBonus            = 3        // unvalidated starting value: bonus for [-1.2, +0.5] ATR bounce/retest band
	shortVolExpansionMin          = 1.5      // unvalidated starting value: confirmed expansion volume ratio
	shortVolActiveMin             = 1.0      // unvalidated starting value: active right-side rejection volume floor
	shortVolQuietMax              = 0.6      // unvalidated starting value: upper edge of quiet low-volume bounce band
	shortChaseDistMaxATR          = -0.5     // unvalidated starting value: P43-S H6 chasing boundary for [1.0, 1.5) volume
	shortVolActiveBonus           = 5        // unvalidated starting value: bonus for active rejection / expansion volume
	shortDualOIBonus              = 4        // unvalidated starting value: bonus when 1h and 4h OI changes are both > 0
	shortHeadroomRSI1hMin         = 35.0     // unvalidated starting value: 1h RSI14 reset threshold for downside headroom
	shortHeadroomDist1hMinATR     = -1.8     // unvalidated starting value: 1h EMA20 distance floor for downside headroom
	shortHeadroomBonus            = 3        // unvalidated starting value: bonus for 1h exhaustion headroom
	shortCapitulationRSI1hMax     = 28.0     // unvalidated starting value: 1h RSI14 capitulation soft-fail ceiling (matches p46ShortRSI1hMin)
	shortCapitulationDist1hMaxATR = -2.0     // unvalidated starting value: 1h EMA20 waterfall stretch soft-fail threshold
	shortFavorableFunding8hMin    = 0.00005  // unvalidated starting value: +0.005%/8h carry (longs paying shorts in downtrend)
	shortCrowdedFunding8hMax      = -0.00025 // unvalidated starting value: -0.025%/8h crowded-short carry soft-fail threshold
	shortFavorableFundingBonus    = 2        // unvalidated starting value: bonus for favorable positive funding carry
	shortStructuralRRMin          = 2.0      // unvalidated starting value: primary pivot-box structural R:R threshold
	shortStructuralRRBonus        = 3        // unvalidated starting value: bonus for primary structural R:R >= 2.0
	shortSoftFailPenalty          = 5        // unvalidated starting value: monotonic penalty per soft-condition failure
)

// computeShortCodeConfidence evaluates the deterministic short-side rubric for
// open_short candidates carrying the oversold_bounce playbook pattern tag on
// non-long boards (AI500 short board). Candidates without oversold_bounce
// (e.g. squeeze_setup, Scheme C* shadow supplements, static/manual symbols)
// return (0, false) and pass min_code_confidence unscored.
func computeShortCodeConfidence(checks *primaryChecks, meta *candidateMeta, entryPrice float64, relax1hOnly ...bool) (int, bool) {
	if checks == nil || !checks.OK || !checks.HTFOK || meta == nil || entryPrice <= 0 {
		return 0, false
	}
	if strings.EqualFold(strings.TrimSpace(meta.BoardSide), "long") {
		return 0, false
	}
	oversoldBounce := false
	for _, tag := range meta.PatternTags {
		if tag == localdata.PatternOversoldBounce {
			oversoldBounce = true
			break
		}
	}
	if !oversoldBounce {
		return 0, false
	}
	if !checks.ShortAligned1h || (!checks.ShortAligned4h && !(len(relax1hOnly) > 0 && relax1hOnly[0])) {
		return 0, true // base condition fails: rubric score is 0
	}

	score := shortRubricBaseScore
	if !checks.ShortAligned4h {
		score -= 8 // 1h-only alignment penalty
	}
	softFails := 0

	dist := checks.DistATR
	switch {
	case dist >= shortHomeDistMinATR && dist <= shortHomeDistMaxATR:
		score += shortHomeDistBonus
	case dist < shortHomeDistMinATR || dist > shortRallyCeilATR:
		softFails++ // downside over-extension ("in the hole") or above P43-S rally ceiling
	}

	volPts, volSoftFail := scoreShortVolumeBand(checks.VolRatio, dist)
	score += volPts
	if volSoftFail {
		softFails++
	}

	if checks.OIChange1h != nil && checks.OIChange4h != nil && *checks.OIChange1h > 0 && *checks.OIChange4h > 0 {
		score += shortDualOIBonus
	}

	switch {
	case (checks.RSI1h > 0 && checks.RSI1h < shortCapitulationRSI1hMax) || checks.Dist1hATR < shortCapitulationDist1hMaxATR:
		softFails++ // late 1h capitulation / waterfall chase
	case checks.RSI1h >= shortHeadroomRSI1hMin && checks.Dist1hATR >= shortHeadroomDist1hMinATR:
		score += shortHeadroomBonus
	}

	if checks.FundingKnown && !math.IsNaN(checks.FundingRate) && !math.IsInf(checks.FundingRate, 0) {
		intervalHours := checks.FundingIntervalHours
		if intervalHours <= 0 {
			intervalHours = localdata.DefaultFundingIntervalHours
		}
		equiv8h := checks.FundingRate * (8.0 / float64(intervalHours))
		switch {
		case equiv8h >= shortFavorableFunding8hMin:
			score += shortFavorableFundingBonus
		case equiv8h <= shortCrowdedFunding8hMax:
			softFails++ // heavy negative carry / crowded-short squeeze hazard
		}
	}

	if checks.SwingLow > 0 && checks.SwingHigh > entryPrice && entryPrice > checks.SwingLow {
		structuralRR := (entryPrice - checks.SwingLow) / (checks.SwingHigh - entryPrice)
		if structuralRR >= shortStructuralRRMin {
			score += shortStructuralRRBonus
		}
	}

	if softFails >= 1 {
		score -= shortSoftFailPenalty * softFails
	}
	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	return score, true
}

// scoreShortVolumeBand mirrors Playbook A volume scoring for oversold_bounce
// downtrend retest/rejection shorts:
//   - vol >= 1.5: +5 pts (confirmed sell/rejection expansion)
//   - 1.0 <= vol < 1.5 with DistATR >= -0.5: +5 pts (active rejection near EMA20)
//   - 1.0 <= vol < 1.5 with DistATR < -0.5: 0 pts + 1 soft fail (downside chase)
//   - 0.6 <= vol < 1.0: 0 pts + 1 soft fail (stagnant mid-volume churn)
//   - vol < 0.6: 0 pts + 0 soft fails (quiet low-volume dead-cat bounce)
func scoreShortVolumeBand(vol, distATR float64) (pts int, softFail bool) {
	switch {
	case vol >= shortVolExpansionMin:
		return shortVolActiveBonus, false
	case vol >= shortVolActiveMin && distATR >= shortChaseDistMaxATR:
		return shortVolActiveBonus, false
	case vol >= shortVolActiveMin:
		return 0, true
	case vol >= shortVolQuietMax:
		return 0, true
	default:
		return 0, false
	}
}

// funnelV2UnscoredArchetype reports whether meta carries a revised AI500 funnel
// archetype tag (funnel_long, short_downtrend, short_distribution) without any
// legacy P45 playbook tag (trend_continuation, strong_breakout, oversold_bounce).
func funnelV2UnscoredArchetype(meta *candidateMeta) (string, bool) {
	if meta == nil {
		return "", false
	}
	var funnelTag string
	for _, tag := range meta.PatternTags {
		switch tag {
		case "trend_continuation", "strong_breakout", localdata.PatternOversoldBounce:
			return "", false
		case localdata.PatternFunnelLong, localdata.PatternShortDowntrend, localdata.PatternShortDistribution:
			if funnelTag == "" {
				funnelTag = tag
			}
		}
	}
	return funnelTag, funnelTag != ""
}

// scoreDecisionConfidence computes and records the P1-1 code score
// on a long or short open. Called from validation after hard gates.
// When min_code_confidence is configured, a scored open below the
// threshold is rejected; unscored opens pass. For revised AI500 funnel
// candidates (scored=false by design; FUNNEL-BACKTEST-0101 §4/§7.1),
// an explicit telemetry note and log line are emitted whenever
// min_code_confidence > 0 so the configured threshold never silently
// appears active. Never resizes.
func scoreDecisionConfidence(d *Decision, gates decisionGateParams) error {
	if d == nil || (d.Action != "open_long" && d.Action != "open_short") {
		return nil
	}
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
	var (
		score  int
		scored bool
	)
	switch d.Action {
	case "open_long":
		score, scored = computeCodeConfidence(checks, meta, entryPrice, gates.relaxAlignment1hOnly)
	case "open_short":
		score, scored = computeShortCodeConfidence(checks, meta, entryPrice, gates.relaxAlignment1hOnly)
	default:
		return nil
	}
	if !scored {
		if gates.minCodeConfidence > 0 {
			funnelArch, isFunnelArch := funnelV2UnscoredArchetype(meta)
			if isFunnelArch || gates.ai500FunnelV2 {
				if funnelArch == "" {
					funnelArch = "ai500_funnel"
				}
				note := fmt.Sprintf("[P45] %s (%s) funnel archetype %q unscored (scored=false): min_code_confidence=%d inactive (legacy P45 rubric exempted)",
					d.Symbol, d.Action, funnelArch, gates.minCodeConfidence)
				d.PricingNotes = append(d.PricingNotes, note)
				logger.Infof("ℹ️  %s", note)
			}
		}
		return nil
	}
	d.CodeConfidence = &score
	if gates.minCodeConfidence > 0 && score < gates.minCodeConfidence {
		return fmt.Errorf("%s code confidence %d below strategy minimum %d (min_code_confidence), rejecting open", d.Symbol, score, gates.minCodeConfidence)
	}
	if diff := score - d.Confidence; diff >= 10 || diff <= -10 {
		logger.Infof("📐 [P45] %s (%s) code confidence %d vs model self-report %d (Δ%+d)", d.Symbol, d.Action, score, d.Confidence, diff)
	}
	return nil
}
