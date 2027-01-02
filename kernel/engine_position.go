package kernel

import (
	"fmt"
	"math"
	"nofx/logger"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"strings"
)

// ============================================================================
// Decision Validation
// ============================================================================

// priceLookup resolves the symbol's actual current market price from the
// engine's market-data context at validation time. ok=false means no
// trustworthy price exists for the symbol.
type priceLookup func(symbol string) (price float64, ok bool)

// checksLookup resolves the symbol's code-computed primary-timeframe
// checks (P42: ATR, swing points) from the market-data context. A nil
// or not-OK result means the checks could not be computed.
type checksLookup func(symbol string) *primaryChecks

// marketDataLookup resolves the symbol's full multi-timeframe market.Data
// from the cycle context for post-LLM structural barrier and candle timing checks.
type marketDataLookup func(symbol string) *market.Data

// candidateMeta carries the screener metadata (AI500 board side and
// pattern tags) the prompt prints for a candidate; the P43 H1 gate
// verifies long opens against it.
type candidateMeta struct {
	BoardSide   string
	PatternTags []string
}

// candidateMetaLookup resolves screener metadata by symbol. ok=false
// means the symbol was not among this cycle's candidates (the H1
// gate then has nothing to check and does not block on metadata).
type candidateMetaLookup func(symbol string) (candidateMeta, bool)

// decisionGateParams carries the strategy-configured validation inputs
// that used to be hard-coded or fabricated inside the validator
// (P32/#1/#29).
type decisionGateParams struct {
	minRiskRewardRatio float64
	// minConfidence is the strategy's configured min_confidence
	// (P41: until now it existed only as prompt text — the kernel
	// never checked it, unlike the risk/reward gate below). A value
	// of 0 disables the gate.
	minConfidence int
	// minCodeConfidence gates scored long and short opens on the P45
	// deterministic score; 0 = off, unscored opens pass.
	minCodeConfidence int
	relaxAlignment1hOnly bool
	// minPositionSize is the strategy's configured min_position_size —
	// the floor for every open, all symbols (P32/#29: the hard-coded
	// 12/60 constants are gone).
	minPositionSize float64
	// priceOf supplies real market prices for the risk/reward gate.
	priceOf priceLookup
	// P42 execution guards (all opt-in from the strategy's risk
	// control; zero/false = off, in which case none of this runs and
	// validation behaves exactly as before P42).
	// maxRiskPerTradePct caps one open's stop-loss risk at this
	// percent of equity by trimming the position size.
	maxRiskPerTradePct float64
	// minStopATRMultiple rejects stops closer than this multiple of
	// the primary timeframe's ATR14.
	minStopATRMultiple float64
	// requireStructuralStop rejects stops that are not beyond the
	// computed swing point (below swing_low long / above swing_high
	// short).
	requireStructuralStop bool
	// guardPricingMode (P42.3 + K-1) turns the structural and R:R gates
	// into pricing: no rejection for inside-structure stops or
	// sub-threshold R:R; when the model stop sits inside the 15m swing
	// (structuralDist > stopDist), d.StopLoss is pushed outward to the
	// structural swing level so sizing risk, exchange stop, and
	// protector 1R share the same denominator, and sub-threshold
	// admissions are recorded on PricingNotes. Only the R:R hard floor
	// (rrPricingHardFloor) still rejects.
	guardPricingMode bool
	// checksOf supplies the code-computed checks the ATR/structural
	// guards verify against.
	checksOf checksLookup
	// marketDataOf supplies the cycle's multi-timeframe market data for
	// post-LLM 4h structural barrier (G4) and 5m/15m entry-timing gates.
	marketDataOf marketDataLookup
	// p43HardGates (P43) enforces the prompt's H1-H6 and H8 entry
	// rules in the kernel for long opens (see validateP43LongGates).
	// Opt-in from the strategy's risk control; false = no P43 block
	// runs. (H7 was part of the original P43 landing and was
	// reverted by the user on 2026-12-09.)
	p43HardGates bool
	// candidateMetaOf supplies screener board/pattern metadata for
	// the H1 gate.
	candidateMetaOf candidateMetaLookup
	// P47 H1 pure-veto & right-tail exit mode (all opt-in, default false).
	p47H1Mode        bool
	p47ExitMode      bool
	p47H1Candidates  []P47H1Candidate
	p47H1CandidateOf func(symbol string) (*P47H1Candidate, bool)

	// Multi-route & symmetric short kernel gates (MULTI-ROUTE-DESIGN.md §5.2,
	// all opt-in, default false = exact 3bcfc139 behavior).
	symmetricShortGates bool
	ai500FunnelV2       bool
	routeMode           bool
	routeCandidates     []RouteSignal
	routeCandidateOf    func(symbol string) (*RouteSignal, bool)
}

// rrPricingHardFloor is the R:R below which even guard pricing mode
// rejects an open outright: the take-profit cannot repay even 1.2x
// the stop risk, so there is no geometry worth pricing.
const rrPricingHardFloor = 1.2

// minShortStopPctFloor is the minimum short stop-loss distance as a fraction
// of entry price (0.80%, FULLCHAIN-AUDIT-0102 §2.5 K-1). G4 short candidates
// with stopPct < 0.80% (n=7) carried 4h/24h net E[R] = -0.770R with round-trip
// fees consuming 0.13R–0.77R. No wide-stop upper cap is applied.
const minShortStopPctFloor = 0.008

// riskFeeSlipBuffer is the round-trip cost allowance folded into the
// risk-budget sizing denominator (P45/P1-3): estimated taker fees plus
// slippage as a fraction of notional (0.15%). A stop-out loses the stop
// distance PLUS these costs, so sizing on the bare stop distance
// systematically overshoots the budget — the reviewed book showed
// -1.10R..-1.27R post-fee stop-outs against a -1.00R plan.
const riskFeeSlipBuffer = 0.0015

// P43 hard-gate thresholds. These mirror the prompt's H-rules
// (entry standards) at their Playbook-B bounds; see the P43 block in
// validateDecisionForMode for why the kernel uses the looser bound.
const (
	p43DistATRMin      = -0.8 // H3: below this a "pullback" is a breakdown
	p43DistATRMax      = 1.8  // H3: Playbook-B extension ceiling (primary TF)
	p43Dist1hATRMax    = 2.5  // H4: Playbook-B 1h extension ceiling
	p43RSI1hMax        = 78.0 // H4: Playbook-B 1h RSI ceiling
	p43OI1hHardDropPct = -1.0 // H5: 1h OI falling faster than this rejects
	p43ChaseVolMin     = 1.0  // H6: chasing band lower edge (inclusive)
	p43ChaseVolMax     = 1.5  // H6: chasing band upper edge (exclusive)
	p43ChaseDistMin    = 0.5  // H6: ...while price is extended beyond this
	p43FundingMax      = 0.0005

	// Symmetric short P43 hard-gate thresholds (MULTI-ROUTE-DESIGN.md §5.2 G-S3),
	// mirroring the Playbook-B long bounds when symmetric_short_gates is enabled.
	p43ShortDistATRMin   = -1.8 // H3 mirror: extension floor below EMA20
	p43ShortDistATRMax   = 0.8  // H3 mirror: rally ceiling above EMA20
	p43ShortDist1hATRMin = -2.5 // H4 mirror: 1h downside extension floor
	p43ShortRSI1hMin     = 22.0 // H4 mirror: 1h RSI floor (mirrors 78 ceiling)
	p43ShortChaseDistMax = -0.5 // H6 mirror: [1.0, 1.5) vol-chase while DistATR < -0.5
	p43ShortFundingMin   = -0.0005
)

// validateP43LongGates enforces the H1-H6 and H8 entry rules for
// one long open. Verification data (current price, computed checks)
// must exist — fail-closed, the same doctrine as the P42 guards: a
// gate that cannot be verified must not pass on invented data.
// (H7 — structural stop and R:R — is deliberately NOT enforced
// here: the user reverted it on 2026-12-09, so both halves stay
// with the P42 guard block, priced under guard pricing mode. H8's
// soft-fail cap and the confidence rubric are reasoning-side
// duties the kernel cannot observe, so they stay prompt-only.)
func validateP43LongGates(d *Decision, gates decisionGateParams) error {
	// H1: board & pattern hygiene, from the screener metadata the
	// prompt printed. A symbol that was not a candidate this cycle
	// has no metadata; H1 then does not block (the remaining gates
	// still apply).
	if gates.candidateMetaOf != nil {
		if meta, ok := gates.candidateMetaOf(d.Symbol); ok {
			if meta.BoardSide == "short" {
				return fmt.Errorf("%s is a short-board candidate, rejecting long open (P43 H1 board gate)", d.Symbol)
			}
			for _, tag := range meta.PatternTags {
				if tag == "overheated" {
					return fmt.Errorf("%s carries the overheated pattern tag, rejecting open (P43 H1 pattern gate)", d.Symbol)
				}
			}
		}
	}
	entryPrice, ok := 0.0, false
	if gates.priceOf != nil {
		entryPrice, ok = gates.priceOf(d.Symbol)
	}
	if !ok || entryPrice <= 0 {
		return fmt.Errorf("cannot verify P43 gates for %s: no current market price available, rejecting open (fail-closed)", d.Symbol)
	}
	var checks *primaryChecks
	if gates.checksOf != nil {
		checks = gates.checksOf(d.Symbol)
	}
	if checks == nil || !checks.OK {
		return fmt.Errorf("cannot verify P43 gates for %s: computed primary-timeframe checks unavailable, rejecting open (fail-closed, H3)", d.Symbol)
	}
	// H2: higher-timeframe alignment (4h and 1h: price above EMA20,
	// EMA20 above EMA50). "Early recovery" is a hard fail — the
	// pre-P43 prompt waived it at half size and that waiver produced
	// the system's core loser signature.
	if !checks.HTFOK {
		return fmt.Errorf("cannot verify P43 gates for %s: 4h/1h series unavailable for alignment check, rejecting open (fail-closed, H2)", d.Symbol)
	}
	if !checks.Aligned1h || (!checks.Aligned4h && !gates.relaxAlignment1hOnly) {
		return fmt.Errorf("%s higher-timeframe misalignment (4h_aligned=%v, 1h_aligned=%v), rejecting open (P43 H2)", d.Symbol, checks.Aligned4h, checks.Aligned1h)
	}
	// H3: primary-timeframe extension bounds.
	if checks.DistATR < p43DistATRMin || checks.DistATR > p43DistATRMax {
		return fmt.Errorf("%s dist_to_ema20 %+.2f ATR outside the P43 H3 bounds [%.1f, +%.1f], rejecting open", d.Symbol, checks.DistATR, p43DistATRMin, p43DistATRMax)
	}
	// H4: 1h extension and RSI ceilings.
	if checks.Dist1hATR > p43Dist1hATRMax {
		return fmt.Errorf("%s 1h dist_to_ema20 %+.2f ATR exceeds the P43 H4 ceiling +%.1f, rejecting open", d.Symbol, checks.Dist1hATR, p43Dist1hATRMax)
	}
	if checks.RSI1h > p43RSI1hMax {
		return fmt.Errorf("%s 1h RSI14 %.1f exceeds the P43 H4 ceiling %.0f, rejecting open", d.Symbol, checks.RSI1h, p43RSI1hMax)
	}
	// H5: OI participation. Unavailable OI history (nil) does not
	// block here — the prompt treats it as a soft fail; what the
	// kernel blocks is measured OI bleeding into the entry.
	if checks.OIChange1h != nil {
		oi1 := *checks.OIChange1h
		if oi1 <= p43OI1hHardDropPct {
			return fmt.Errorf("%s 1h OI change %.2f%% is a hard bleed, rejecting open (P43 H5)", d.Symbol, oi1)
		}
		if oi1 <= 0 && checks.OIChange4h != nil && *checks.OIChange4h <= 0 {
			return fmt.Errorf("%s OI falling on both horizons (1h %.2f%%, 4h %.2f%%), rejecting open (P43 H5)", d.Symbol, oi1, *checks.OIChange4h)
		}
	}
	// H6: volume-chasing block — the 1.0-1.5 ratio band while price
	// is extended above EMA20 was the worst forward bucket in the
	// system's own matured-candidate study.
	if checks.VolRatio >= p43ChaseVolMin && checks.VolRatio < p43ChaseVolMax && checks.DistATR > p43ChaseDistMin {
		return fmt.Errorf("%s volume ratio %.2f in the chasing band [%.1f, %.1f) with dist_to_ema20 %+.2f ATR, rejecting open (P43 H6)", d.Symbol, checks.VolRatio, p43ChaseVolMin, p43ChaseVolMax, checks.DistATR)
	}
	// H7 (structural stop / R:R) is NOT kernel-enforced here: the
	// user reverted it on 2026-12-09 after the P43 replay showed it
	// was the binding constraint that zeroed the open rate. The
	// structural stop and the R:R stay with the P42 guard block —
	// priced under guard pricing mode, hard only when pricing is
	// off and the structural-stop switch is on.
	// H8: extreme positive funding against longs (fail-closed when funding unknown).
	if !checks.FundingKnown || math.IsNaN(checks.FundingRate) || math.IsInf(checks.FundingRate, 0) {
		return fmt.Errorf("cannot verify P43 H8 funding gate for %s: funding unknown, rejecting long open (fail-closed)", d.Symbol)
	}
	if checks.FundingRate >= p43FundingMax {
		return fmt.Errorf("%s funding rate %.4f%% is extreme against longs, rejecting open (P43 H8)", d.Symbol, checks.FundingRate*100)
	}
	return nil
}

// validateSymmetricFundingGate enforces §5.2 G-S2 universally across open_long
// and open_short whenever symmetric_short_gates or multi-route mode is active:
//   - Fail-closed when funding_rate is unknown;
//   - Normalize sub-8h (1h/2h/4h) settlement rates to 8h-equivalent carry:
//     equiv8hRate = fundingRate * (8.0 / float64(intervalHours));
//   - Reject open_long if equiv8hRate >= +0.0005;
//   - Reject open_short if equiv8hRate <= -0.0005 (unless audited route exemption).
func validateSymmetricFundingGate(d *Decision, route *RouteSignal, gates decisionGateParams) error {
	if route != nil && route.ExemptExtremeFunding {
		return nil
	}
	fundingKnown := false
	fundingRate := 0.0
	intervalHours := 0
	if gates.checksOf != nil {
		if checks := gates.checksOf(d.Symbol); checks != nil {
			if checks.FundingIntervalHours > 0 {
				intervalHours = checks.FundingIntervalHours
			}
			if checks.FundingKnown {
				fundingKnown = true
				fundingRate = checks.FundingRate
			}
		}
	}
	if !fundingKnown && route != nil && route.FundingKnown && !math.IsNaN(route.FundingRate) && !math.IsInf(route.FundingRate, 0) {
		fundingKnown = true
		fundingRate = route.FundingRate
	}
	if !fundingKnown || math.IsNaN(fundingRate) || math.IsInf(fundingRate, 0) {
		return fmt.Errorf("cannot verify G-S2 funding safety gate for %s: funding_rate unknown, rejecting %s (fail-closed)", d.Symbol, d.Action)
	}
	if intervalHours <= 0 {
		intervalHours = localdata.FundingIntervalHours(d.Symbol)
	}
	if intervalHours <= 0 {
		intervalHours = localdata.DefaultFundingIntervalHours
	}
	equiv8hRate := fundingRate * (8.0 / float64(intervalHours))
	if d.Action == "open_long" && equiv8hRate >= RouteExtremeLongFundingMax {
		return fmt.Errorf("%s funding rate %.4f%%/%dh (8h-equiv %.4f%%) >= +0.05%% extreme adverse carry, rejecting open_long (G-S2 funding gate)",
			d.Symbol, fundingRate*100, intervalHours, equiv8hRate*100)
	}
	if d.Action == "open_short" && equiv8hRate <= RouteExtremeShortFundingMin {
		return fmt.Errorf("%s funding rate %.4f%%/%dh (8h-equiv %.4f%%) <= -0.05%% extreme short-squeeze hazard, rejecting open_short (G-S2 funding gate)",
			d.Symbol, fundingRate*100, intervalHours, equiv8hRate*100)
	}
	return nil
}

// validateP43ShortGates enforces §5.2 G-S3 symmetric discretionary short trend
// gates when route == nil && p43HardGates && symmetricShortGates.
// Bypassed when route != nil so contrarian/coil/flush route physics are preserved.
func validateP43ShortGates(d *Decision, gates decisionGateParams) error {
	if gates.candidateMetaOf != nil {
		if meta, ok := gates.candidateMetaOf(d.Symbol); ok {
			if meta.BoardSide == "long" {
				return fmt.Errorf("%s is a long-board candidate, rejecting short open (P43-S H1 board gate)", d.Symbol)
			}
		}
	}
	entryPrice, ok := 0.0, false
	if gates.priceOf != nil {
		entryPrice, ok = gates.priceOf(d.Symbol)
	}
	if !ok || entryPrice <= 0 {
		return fmt.Errorf("cannot verify P43 short gates for %s: no current market price available, rejecting open (fail-closed)", d.Symbol)
	}
	var checks *primaryChecks
	if gates.checksOf != nil {
		checks = gates.checksOf(d.Symbol)
	}
	if checks == nil || !checks.OK {
		return fmt.Errorf("cannot verify P43 short gates for %s: computed primary-timeframe checks unavailable, rejecting open (fail-closed, H3)", d.Symbol)
	}
	if !checks.HTFOK {
		return fmt.Errorf("cannot verify P43 short gates for %s: 4h/1h series unavailable for alignment check, rejecting open (fail-closed, H2)", d.Symbol)
	}
	if !checks.ShortAligned1h || (!checks.ShortAligned4h && !gates.relaxAlignment1hOnly) {
		return fmt.Errorf("%s higher-timeframe short misalignment (4h_short_aligned=%v, 1h_short_aligned=%v; requires price < EMA20 < EMA50), rejecting open (P43-S H2)",
			d.Symbol, checks.ShortAligned4h, checks.ShortAligned1h)
	}
	if checks.DistATR < p43ShortDistATRMin || checks.DistATR > p43ShortDistATRMax {
		return fmt.Errorf("%s dist_to_ema20 %+.2f ATR outside the P43-S H3 bounds [%.1f, +%.1f], rejecting open",
			d.Symbol, checks.DistATR, p43ShortDistATRMin, p43ShortDistATRMax)
	}
	if checks.Dist1hATR < p43ShortDist1hATRMin {
		return fmt.Errorf("%s 1h dist_to_ema20 %+.2f ATR below the P43-S H4 floor %.1f, rejecting open",
			d.Symbol, checks.Dist1hATR, p43ShortDist1hATRMin)
	}
	if checks.RSI1h <= 0 || checks.RSI1h < p43ShortRSI1hMin {
		return fmt.Errorf("%s 1h RSI14 %.1f below the P43-S H4 floor %.0f, rejecting open",
			d.Symbol, checks.RSI1h, p43ShortRSI1hMin)
	}
	if checks.OIChange1h != nil {
		oi1 := *checks.OIChange1h
		if oi1 <= p43OI1hHardDropPct {
			return fmt.Errorf("%s 1h OI change %.2f%% <= %.1f%% hard bleed, rejecting short open (P43-S H5)", d.Symbol, oi1, p43OI1hHardDropPct)
		}
		if oi1 <= 0 && checks.OIChange4h != nil && *checks.OIChange4h <= 0 {
			return fmt.Errorf("%s OI falling on both horizons (1h %.2f%%, 4h %.2f%%), rejecting short open (P43-S H5)", d.Symbol, oi1, *checks.OIChange4h)
		}
	}
	if checks.VolRatio >= p43ChaseVolMin && checks.VolRatio < p43ChaseVolMax && checks.DistATR < p43ShortChaseDistMax {
		return fmt.Errorf("%s volume ratio %.2f in chasing band [%.1f, %.1f) with dist_to_ema20 %+.2f ATR, rejecting short open (P43-S H6)",
			d.Symbol, checks.VolRatio, p43ChaseVolMin, p43ChaseVolMax, checks.DistATR)
	}
	if !checks.FundingKnown {
		return fmt.Errorf("cannot verify P43-S H8 funding gate for %s: funding unknown, rejecting short open (fail-closed)", d.Symbol)
	}
	if checks.FundingRate <= p43ShortFundingMin {
		return fmt.Errorf("%s funding rate %.4f%% <= -0.05%% extreme against shorts, rejecting open (P43-S H8)", d.Symbol, checks.FundingRate*100)
	}
	return nil
}

func validateDecisions(decisions []Decision, accountEquity float64, btcEthLeverage, altcoinLeverage int, btcEthPosRatio, altcoinPosRatio float64, gates decisionGateParams) error {
	for i := range decisions {
		if err := validateDecisionForMode(&decisions[i], accountEquity, btcEthLeverage, altcoinLeverage, btcEthPosRatio, altcoinPosRatio, false, gates); err != nil {
			return fmt.Errorf("decision #%d validation failed: %w", i+1, err)
		}
	}
	return nil
}

func validateDecision(d *Decision, accountEquity float64, btcEthLeverage, altcoinLeverage int, btcEthPosRatio, altcoinPosRatio float64, gates decisionGateParams) error {
	return validateDecisionForMode(d, accountEquity, btcEthLeverage, altcoinLeverage, btcEthPosRatio, altcoinPosRatio, false, gates)
}

func validateDecisionForMode(d *Decision, accountEquity float64, btcEthLeverage, altcoinLeverage int, btcEthPosRatio, altcoinPosRatio float64, signalManagedExit bool, gates decisionGateParams) error {
	validActions := map[string]bool{
		"open_long":   true,
		"open_short":  true,
		"close_long":  true,
		"close_short": true,
		"hold":        true,
		"wait":        true,
	}

	if !validActions[d.Action] {
		return fmt.Errorf("invalid action: %s", d.Action)
	}

	if d.Action == "open_long" || d.Action == "open_short" || d.Action == "close_long" || d.Action == "close_short" {
		trimmedSym := strings.TrimSpace(d.Symbol)
		upperSym := strings.ToUpper(trimmedSym)
		norm := ""
		if trimmedSym != "" {
			norm = market.Normalize(trimmedSym)
		}
		if trimmedSym == "" || upperSym == "ALL" || norm == "" || norm == "ALL" || norm == "ALLUSDT" || norm == "USDT" || strings.EqualFold(norm, "xyz:ALL") {
			return fmt.Errorf("invalid symbol %q for action %s: concrete trading symbol required", d.Symbol, d.Action)
		}
	}

	if ((gates.p47H1Mode && gates.p47ExitMode) || gates.routeMode) && (d.Action == "close_long" || d.Action == "close_short") {
		return fmt.Errorf("discretionary %s for %s disabled in P47 H1 + right-tail exit mode (exits are mechanical 1R SL + 12h time exit)", d.Action, d.Symbol)
	}

	if d.Action == "open_long" || d.Action == "open_short" {
		// P46-1: record decision-time reference price and primary-TF ATR14
		// for execution-side price-drift protection (best-effort, non-blocking).
		if gates.priceOf != nil {
			if refPrice, ok := gates.priceOf(d.Symbol); ok && refPrice > 0 {
				d.DecisionRefPrice = refPrice
			}
		}
		if gates.checksOf != nil {
			if checks := gates.checksOf(d.Symbol); checks != nil && checks.ATR14 > 0 {
				d.DecisionATR14 = checks.ATR14
			}
		}

		// §5.2 G-S4: Pre-registered Multi-Route candidate lock, direction lock,
		// symmetric 15% stop-width ceiling, and fail-closed short OI hygiene.
		var routeCand *RouteSignal
		if gates.routeMode {
			if gates.routeCandidateOf == nil {
				return fmt.Errorf("cannot verify routed candidate for %s (fail-closed, G-S4)", d.Symbol)
			}
			rcand, ok := gates.routeCandidateOf(d.Symbol)
			if !ok || rcand == nil {
				return fmt.Errorf("%s is not a pre-selected multi-route candidate this cycle (G-S4)", d.Symbol)
			}
			wantAction := "open_long"
			if strings.EqualFold(rcand.Direction, "short") {
				wantAction = "open_short"
			}
			if d.Action != wantAction {
				return fmt.Errorf("%s direction is locked to %s by bucket %s, rejecting %s (G-S4)",
					d.Symbol, strings.ToUpper(rcand.Direction), rcand.BucketID, d.Action)
			}
			if rcand.EntryRefPrice <= 0 || rcand.StopDistance <= 0 {
				return fmt.Errorf("%s route %s carries invalid entry/stop geometry (ref=%.6g stopDist=%.6g, G-S4)",
					d.Symbol, rcand.BucketID, rcand.EntryRefPrice, rcand.StopDistance)
			}
			if (rcand.StopDistance / rcand.EntryRefPrice) > RouteMaxStopWidthRatio {
				return fmt.Errorf("%s route %s stop width %.2f%% exceeds symmetric %.1f%% ceiling (G-S4)",
					d.Symbol, rcand.BucketID, (rcand.StopDistance/rcand.EntryRefPrice)*100, RouteMaxStopWidthRatio*100)
			}
			if d.Action == "open_short" {
				minOI := RouteMinShortOIValueUSD
				if rcand.BucketID == store.BucketIDB5OIFlush {
					minOI = B5MinOIValueUSD
				}
				if rcand.OpenInterestValueUSD == nil || *rcand.OpenInterestValueUSD < minOI {
					gotOI := 0.0
					if rcand.OpenInterestValueUSD != nil {
						gotOI = *rcand.OpenInterestValueUSD
					}
					return fmt.Errorf("%s route %s short OI value %.2fM USD (known=%v) below %.1fM USD floor (fail-closed, G-S4)",
						d.Symbol, rcand.BucketID, gotOI/1e6, rcand.OpenInterestValueUSD != nil, minOI/1e6)
				}
			}
			routeCand = rcand.Clone()
			d.Symbol = routeCand.Symbol
			d.Confidence = P47VetoFixedConfidence
			d.DecisionRefPrice = routeCand.EntryRefPrice
			if routeCand.ATR14_1h > 0 {
				d.DecisionATR14 = routeCand.ATR14_1h
			}
			d.DecisionStopDist = routeCand.StopDistance
			if routeCand.StopLoss > 0 {
				d.StopLoss = routeCand.StopLoss
			}
			d.Route = routeCand
		}

		// P47 H1 pure-Veto enforcement: direction, candidate membership,
		// locked 1R = 2.0*ATR14(1h) stop distance, and fixed confidence (85).
		var h1Cand *P47H1Candidate
		if gates.p47H1Mode && !gates.routeMode {
			if gates.p47H1CandidateOf == nil {
				return fmt.Errorf("cannot verify P47 H1 candidate for %s (fail-closed)", d.Symbol)
			}
			cand, ok := gates.p47H1CandidateOf(d.Symbol)
			if !ok || cand == nil {
				return fmt.Errorf("%s is not a pre-selected P47 H1 candidate this cycle (no alternative candidates allowed)", d.Symbol)
			}
			wantAction := "open_long"
			if strings.EqualFold(cand.Direction, "short") {
				wantAction = "open_short"
			}
			if d.Action != wantAction {
				return fmt.Errorf("%s direction is locked to %s by P47 H1 selector, rejecting %s", d.Symbol, strings.ToUpper(cand.Direction), d.Action)
			}
			h1Cand = cand
			candCopy := *cand
			d.P47H1 = &candCopy
			d.Symbol = cand.Symbol
			d.Confidence = P47VetoFixedConfidence
			if cand.EntryRefPrice > 0 {
				d.DecisionRefPrice = cand.EntryRefPrice
			}
			if cand.ATR14_1h > 0 {
				d.DecisionATR14 = cand.ATR14_1h
			}
			if cand.StopDistance > 0 {
				d.DecisionStopDist = cand.StopDistance
			}
			if cand.StopLoss > 0 {
				d.StopLoss = cand.StopLoss
			}
		}
		// Asset tiering for validation:
		//   - BTC/ETH crypto perps use the BTC/ETH tier (typically 5x equity).
		//   - Hyperliquid XYZ assets (US equities, commodities, forex) are
		//     also treated as the higher tier — they are not crypto altcoins
		//     and the user's quick-trade flow shows them at the higher cap,
		//     so the validator must match.
		//   - Everything else is altcoin (1x equity by default).
		isMajor := market.IsBTCOrETH(d.Symbol) || market.IsXyzDexAsset(d.Symbol)
		maxLeverage := altcoinLeverage
		posRatio := altcoinPosRatio
		if isMajor {
			maxLeverage = btcEthLeverage
			posRatio = btcEthPosRatio
		}
		if posRatio <= 0 {
			if isMajor {
				posRatio = 5.0
			} else {
				posRatio = 1.0
			}
		}
		maxPositionValue := accountEquity * posRatio

		if gates.routeMode && routeCand != nil {
			origLev, origSize := d.Leverage, d.PositionSizeUSD
			d.Leverage, d.PositionSizeUSD = computeDeterministicRouteOrP47Sizing(
				d.Symbol, routeCand.EntryRefPrice, routeCand.StopDistance, accountEquity,
				btcEthLeverage, altcoinLeverage, btcEthPosRatio, altcoinPosRatio,
				gates.minPositionSize, gates.maxRiskPerTradePct, routeCand.RiskPctOverride,
			)
			if origLev != d.Leverage || math.Abs(origSize-d.PositionSizeUSD) > 1e-6 {
				d.PricingNotes = append(d.PricingNotes, fmt.Sprintf("%s %s pure-veto deterministic sizing locked (%s): size %.2f -> %.2f USDT, leverage %d -> %dx",
					d.Action, d.Symbol, routeCand.BucketID, origSize, d.PositionSizeUSD, origLev, d.Leverage))
			}
		} else if gates.p47H1Mode && h1Cand != nil {
			origLev, origSize := d.Leverage, d.PositionSizeUSD
			d.Leverage, d.PositionSizeUSD = computeDeterministicRouteOrP47Sizing(
				d.Symbol, h1Cand.EntryRefPrice, h1Cand.StopDistance, accountEquity,
				btcEthLeverage, altcoinLeverage, btcEthPosRatio, altcoinPosRatio,
				gates.minPositionSize, gates.maxRiskPerTradePct, 0,
			)
			if origLev != d.Leverage || math.Abs(origSize-d.PositionSizeUSD) > 1e-6 {
				d.PricingNotes = append(d.PricingNotes, fmt.Sprintf("%s %s pure-veto deterministic sizing locked (p47_h1): size %.2f -> %.2f USDT, leverage %d -> %dx",
					d.Action, d.Symbol, origSize, d.PositionSizeUSD, origLev, d.Leverage))
			}
		}

		if d.Leverage <= 0 {
			return fmt.Errorf("leverage must be greater than 0: %d", d.Leverage)
		}
		if maxLeverage > 0 && d.Leverage > maxLeverage {
			logger.Infof("⚠️  [Leverage Fallback] %s leverage exceeded (%dx > %dx), auto-adjusting to limit %dx",
				d.Symbol, d.Leverage, maxLeverage, maxLeverage)
			d.Leverage = maxLeverage
		}
		if d.PositionSizeUSD <= 0 {
			return fmt.Errorf("position size must be greater than 0: %.2f", d.PositionSizeUSD)
		}

		// Minimum position size: the strategy's configured
		// min_position_size is the floor for ALL opens (P32/#29). The
		// validator previously hard-coded 12 (general) / 60 (BTC-ETH)
		// and never saw the configured value, so a user's 100 USDT
		// minimum was unenforced and a user's allowed 10 was rejected.
		// A non-positive gate value means an unclamped direct caller;
		// fall back to the store floor so the check never silently
		// disappears.
		minPositionSize := gates.minPositionSize
		if minPositionSize <= 0 {
			minPositionSize = store.MinPositionSize
		}
		if d.PositionSizeUSD < minPositionSize {
			return fmt.Errorf("%s opening amount too small (%.2f USDT), must be ≥%.2f USDT (strategy min_position_size)", d.Symbol, d.PositionSizeUSD, minPositionSize)
		}
		if d.StopLoss <= 0 {
			return fmt.Errorf("stop loss must be greater than 0")
		}

		// P1-T9 / MF-19: liquidation-safe leverage auto-clamp. Whenever the
		// stop distance and a reference price are known, step leverage down
		// so the liquidation price stays beyond the stop plus a
		// LiquidationSafetyCushion (maintenance margin + mark/last basis).
		// Only leverage changes — PositionSizeUSD / risk budget is untouched.
		{
			var liqRef, liqStop float64
			switch {
			case gates.routeMode && routeCand != nil:
				liqRef, liqStop = routeCand.EntryRefPrice, routeCand.StopDistance
			case gates.p47H1Mode && h1Cand != nil:
				liqRef, liqStop = h1Cand.EntryRefPrice, h1Cand.StopDistance
			}
			if liqRef <= 0 || liqStop <= 0 {
				liqRef = d.DecisionRefPrice
				if liqRef <= 0 && gates.priceOf != nil {
					if p, ok := gates.priceOf(d.Symbol); ok && p > 0 {
						liqRef = p
					}
				}
				liqStop = 0
				if liqRef > 0 {
					if d.Action == "open_long" {
						liqStop = liqRef - d.StopLoss
					} else {
						liqStop = d.StopLoss - liqRef
					}
				}
			}
			if newLev, note := ClampLeverageForLiquidation(d.Leverage, liqStop, liqRef); note != "" {
				logger.Infof("⚠️  [Liquidation Clamp] %s %s", d.Symbol, note)
				d.PricingNotes = append(d.PricingNotes, fmt.Sprintf("%s %s %s", d.Action, d.Symbol, note))
				d.Leverage = newLev
			}
		}

		// The confidence gate is the strategy's configured
		// min_confidence — the same value written into the AI prompt
		// (P41). It was prompt-only until now: the model was told
		// "confidence ≥ N required" but nothing enforced it, so a
		// self-reported 40 could open under a minimum of 80. The
		// check sits BEFORE the signalManagedExit early return: it
		// does not depend on take-profit, so signal-managed opens
		// must not bypass it. (The kernel honors 0 = disabled, but
		// strategy normalization floors min_confidence at 50, so a
		// saved strategy always has the gate on at 50–100.)
		if gates.minConfidence > 0 && d.Confidence < gates.minConfidence {
			return fmt.Errorf("%s confidence %d below strategy minimum %d (min_confidence), rejecting open", d.Symbol, d.Confidence, gates.minConfidence)
		}

		// §5.2 G-S2: Universal symmetric extreme funding safety gate when
		// symmetric_short_gates or multi-route mode is active.
		if gates.symmetricShortGates || gates.routeMode {
			if err := validateSymmetricFundingGate(d, routeCand, gates); err != nil {
				return err
			}
		}

		// P43 hard gates (H1-H8). Bypassed when routeCand != nil (§5.2 G-S3).
		// When revised AI500 funnel (selection_mode="funnel") is active, Stage 2
		// already enforced L1..L5 / S1..S5 pre-LLM; post-LLM enforces board-side
		// consistency and Opus §5.2 funding safety without contradicting L1/L3/S1.
		if gates.ai500FunnelV2 && !gates.p47H1Mode && !gates.routeMode {
			if err := validateFunnelV2PostLLMGates(d, gates); err != nil {
				return err
			}
		} else if gates.p43HardGates && !gates.p47H1Mode && !gates.routeMode {
			if d.Action == "open_long" {
				if err := validateP43LongGates(d, gates); err != nil {
					return err
				}
			} else if d.Action == "open_short" && gates.symmetricShortGates {
				if err := validateP43ShortGates(d, gates); err != nil {
					return err
				}
			}
		}

		// Discretionary P42 execution guards, short minimum stop floor (K-1), &
		// risk-budget sizing run BEFORE the maxPositionValue soft-clip check.
		p42GuardsActive := gates.maxRiskPerTradePct > 0 || gates.minStopATRMultiple > 0 || gates.requireStructuralStop || gates.guardPricingMode || gates.ai500FunnelV2
		if !gates.routeMode && !gates.p47H1Mode && (p42GuardsActive || (d.Action == "open_short" && gates.priceOf != nil)) {
			entryPrice, ok := 0.0, false
			if gates.priceOf != nil {
				entryPrice, ok = gates.priceOf(d.Symbol)
			}
			if !ok || entryPrice <= 0 {
				if p42GuardsActive {
					return fmt.Errorf("cannot verify execution guards for %s: no current market price available, rejecting open (fail-closed)", d.Symbol)
				}
			} else {
				var stopDist float64
				if d.Action == "open_long" {
					stopDist = entryPrice - d.StopLoss
				} else {
					stopDist = d.StopLoss - entryPrice
				}
				if stopDist <= 0 {
					return fmt.Errorf("for %s, stop loss %.4f is not beyond the current price %.4f, rejecting open", d.Action, d.StopLoss, entryPrice)
				}
				// K-1: reject microstructure-noise short stops narrower than 0.80%
				// of entry price (no upper wide-stop cap).
				if d.Action == "open_short" {
					stopPct := stopDist / entryPrice
					if stopPct+1e-9 < minShortStopPctFloor {
						return fmt.Errorf("%s short stop distance %.4f (%.2f%% of entry %.4f) is below the %.2f%% minimum short stop floor, rejecting open",
							d.Symbol, stopDist, stopPct*100, entryPrice, minShortStopPctFloor*100)
					}
				}
				if p42GuardsActive {
					// riskDist is the distance the risk-budget clamp prices
					// the position on. Outside pricing mode it is always the
					// model's own stop distance; in pricing mode, when the
					// model stop sits inside the 15m structural swing
					// (structuralDist > stopDist), d.StopLoss is pushed
					// outward to the structural swing level so sizing risk,
					// exchange STOP_MARKET, and protector/stagnation 1R share
					// the exact same denominator (K-1).
					riskDist := stopDist
					if gates.minStopATRMultiple > 0 || gates.requireStructuralStop || gates.guardPricingMode {
						var checks *primaryChecks
						if gates.checksOf != nil {
							checks = gates.checksOf(d.Symbol)
						}
						if gates.guardPricingMode {
							// P42.4: pricing notes must not claim the size was
							// priced when no risk budget is configured — with
							// maxRiskPerTradePct == 0 the clamp below never
							// runs and the admission is unpriced.
							priced := gates.maxRiskPerTradePct > 0
							if !priced {
								d.PricingNotes = append(d.PricingNotes, fmt.Sprintf("%s %s admitted under guard pricing mode with NO risk budget configured (max_risk_per_trade_pct=0) — size not priced", d.Action, d.Symbol))
							}
							if checks == nil || !checks.OK {
								if priced {
									d.PricingNotes = append(d.PricingNotes, fmt.Sprintf("%s %s admitted under guard pricing mode with computed checks unavailable — size priced on the model's stop distance", d.Action, d.Symbol))
								}
							} else {
								var structuralDist, structuralStop float64
								if d.Action == "open_long" && checks.SwingLow > 0 && checks.SwingLow < entryPrice {
									structuralDist = entryPrice - checks.SwingLow
									structuralStop = checks.SwingLow
								} else if d.Action == "open_short" && checks.SwingHigh > entryPrice {
									structuralDist = checks.SwingHigh - entryPrice
									structuralStop = checks.SwingHigh
								}
								modelStop := d.StopLoss
								modelStopDist := stopDist
								if structuralDist > stopDist {
									d.StopLoss = structuralStop
									stopDist = structuralDist
									riskDist = structuralDist
									tf := checks.Timeframe
									if tf == "" {
										tf = "15m"
									}
									logger.Infof("🛡️  [Guard Pricing] %s %s stop_loss pushed outward %.4f -> %.4f (%s structural swing, dist %.4f / %.2f%% of entry vs model %.4f / %.2f%%) to unify sizing/stop/protector 1R",
										d.Action, d.Symbol, modelStop, d.StopLoss, tf, structuralDist, structuralDist/entryPrice*100, modelStopDist, modelStopDist/entryPrice*100)
									d.PricingNotes = append(d.PricingNotes, fmt.Sprintf("%s %s stop_loss pushed outward %.4f -> %.4f (%s structural swing, dist %.4f / %.2f%% of entry vs model %.4f) to unify sizing/stop/protector 1R",
										d.Action, d.Symbol, modelStop, d.StopLoss, tf, structuralDist, structuralDist/entryPrice*100, modelStopDist))
									if newLev, note := ClampLeverageForLiquidation(d.Leverage, stopDist, entryPrice); note != "" {
										logger.Infof("⚠️  [Liquidation Clamp] %s %s", d.Symbol, note)
										d.PricingNotes = append(d.PricingNotes, fmt.Sprintf("%s %s %s", d.Action, d.Symbol, note))
										d.Leverage = newLev
									}
								}
								if gates.minStopATRMultiple > 0 {
									if atrDist := gates.minStopATRMultiple * checks.ATR14; atrDist > riskDist {
										riskDist = atrDist
									}
								}
								if riskDist > modelStopDist && priced {
									d.PricingNotes = append(d.PricingNotes, fmt.Sprintf("%s %s priced on a risk distance of %.4f (%.2f%% of entry) instead of the model stop distance %.4f — structural/ATR pricing under guard pricing mode", d.Action, d.Symbol, riskDist, riskDist/entryPrice*100, modelStopDist))
								}
							}
						} else {
							if checks == nil || !checks.OK {
								return fmt.Errorf("cannot verify execution guards for %s: computed primary-timeframe checks unavailable, rejecting open (fail-closed)", d.Symbol)
							}
							if gates.minStopATRMultiple > 0 && stopDist < gates.minStopATRMultiple*checks.ATR14 {
								return fmt.Errorf("%s stop distance %.4f is tighter than %.1f×ATR14(%s) %.4f, rejecting open (min_stop_atr_multiple)",
									d.Symbol, stopDist, gates.minStopATRMultiple, checks.Timeframe, gates.minStopATRMultiple*checks.ATR14)
							}
							if gates.requireStructuralStop {
								if d.Action == "open_long" && (checks.SwingLow <= 0 || !(d.StopLoss < checks.SwingLow)) {
									return fmt.Errorf("%s long stop %.4f is not below the %s swing low %.4f, rejecting open (require_structural_stop)",
										d.Symbol, d.StopLoss, checks.Timeframe, checks.SwingLow)
								}
								if d.Action == "open_short" && (checks.SwingHigh <= 0 || !(d.StopLoss > checks.SwingHigh)) {
									return fmt.Errorf("%s short stop %.4f is not above the %s swing high %.4f, rejecting open (require_structural_stop)",
										d.Symbol, d.StopLoss, checks.Timeframe, checks.SwingHigh)
								}
							}
						}
					}
					if gates.maxRiskPerTradePct > 0 {
						// Risk-anchored sizing: the widest stop the budget
						// allows decides the size, not the other way round.
						// maxNotional × (riskDist/entryPrice + fee/slip buffer)
						// = budget, so a stop-out's all-in loss (price + fees)
						// fits the budget instead of just the price leg (P1-3).
						maxNotional := accountEquity * gates.maxRiskPerTradePct / 100 / (riskDist/entryPrice + riskFeeSlipBuffer)
						if d.PositionSizeUSD > maxNotional {
							if maxNotional < minPositionSize {
								return fmt.Errorf("%s risk budget %.1f%% of equity allows at most %.2f USDT at this stop distance, below the minimum position size %.2f USDT, rejecting open (max_risk_per_trade_pct)",
									d.Symbol, gates.maxRiskPerTradePct, maxNotional, minPositionSize)
							}
							logger.Infof("✂️  [Risk Budget Trim] %s size %.2f exceeds the %.1f%%-of-equity stop-risk budget at effective risk distance %.2f%% (stop %.2f%% + fee/slip buffer %.2f%%), trimming to %.2f USDT",
								d.Symbol, d.PositionSizeUSD, gates.maxRiskPerTradePct, (riskDist/entryPrice+riskFeeSlipBuffer)*100, riskDist/entryPrice*100, riskFeeSlipBuffer*100, maxNotional)
							d.PositionSizeUSD = maxNotional
						}
					}
				}
			}
		}

		// K-1: Notional cap soft-clip (unified with trader.enforcePositionValueRatio):
		// PositionSizeUSD > maxPositionValue clips to maxPositionValue using the
		// strategy's configured ratio; reject only when the clipped size falls
		// below minPositionSize.
		if accountEquity > 0 && maxPositionValue > 0 && d.PositionSizeUSD > maxPositionValue {
			if maxPositionValue < minPositionSize {
				return fmt.Errorf("%s position value cap %.2f USDT (%.1fx account equity %.2f) is below minimum position size %.2f USDT (strategy min_position_size), rejecting open",
					d.Symbol, maxPositionValue, posRatio, accountEquity, minPositionSize)
			}
			origSize := d.PositionSizeUSD
			d.PositionSizeUSD = maxPositionValue
			if origSize-maxPositionValue > 1e-6 {
				tierLabel := "altcoin"
				switch {
				case market.IsBTCOrETH(d.Symbol):
					tierLabel = "BTC/ETH"
				case market.IsXyzDexAsset(d.Symbol):
					tierLabel = d.Symbol
				}
				logger.Infof("✂️  [Notional Cap Clip] %s (%s) position size %.2f USDT exceeds %.1fx equity cap %.2f USDT, clipping to %.2f USDT",
					d.Symbol, tierLabel, origSize, posRatio, maxPositionValue, maxPositionValue)
				d.PricingNotes = append(d.PricingNotes, fmt.Sprintf("%s %s (%s) notional %.2f USDT clipped to %.1fx equity cap %.2f USDT",
					d.Action, d.Symbol, tierLabel, origSize, posRatio, maxPositionValue))
			}
		}

		if gates.p47ExitMode || (gates.routeMode && routeCand != nil && routeCand.ExitMode == store.RouteExitModeP47TimeSL) {
			// P47 / Multi-route right-tail exit mode: validated exit is 1R stop-loss + 12h
			// time exit with NO take-profit cap.
			if d.DecisionStopDist <= 0 && d.DecisionRefPrice > 0 && d.StopLoss > 0 {
				if d.Action == "open_long" && d.DecisionRefPrice > d.StopLoss {
					d.DecisionStopDist = d.DecisionRefPrice - d.StopLoss
				} else if d.Action == "open_short" && d.StopLoss > d.DecisionRefPrice {
					d.DecisionStopDist = d.StopLoss - d.DecisionRefPrice
				}
			}
			d.TakeProfit = 0
			return nil
		}
		if gates.p47H1Mode && h1Cand != nil && d.TakeProfit <= 0 && h1Cand.EntryRefPrice > 0 && h1Cand.StopDistance > 0 {
			// Compatibility fallback when p47_h1_enabled is tested with legacy
			// TP/SL exit mode (p47_exit_mode=false): synthesize a target clearing
			// min_risk_reward_ratio (floored at 3.0R).
			rr := gates.minRiskRewardRatio
			if rr < 3.0 {
				rr = 3.0
			}
			if d.Action == "open_long" {
				d.TakeProfit = h1Cand.EntryRefPrice + rr*h1Cand.StopDistance
			} else {
				tp := h1Cand.EntryRefPrice - rr*h1Cand.StopDistance
				if tp > 0 {
					d.TakeProfit = tp
				}
			}
		}
		if signalManagedExit {
			if d.TakeProfit != 0 {
				return fmt.Errorf("take profit must be 0 when exits are signal-managed")
			}
			// P45/P1-1: record deterministic code confidence only after
			// all hard gates pass.
			if d.Action == "open_long" || d.Action == "open_short" {
				if err := scoreDecisionConfidence(d, gates); err != nil {
					return err
				}
			}
			return nil
		}
		if d.TakeProfit <= 0 {
			return fmt.Errorf("stop loss and take profit must be greater than 0")
		}

		if d.Action == "open_long" {
			if d.StopLoss >= d.TakeProfit {
				return fmt.Errorf("for long positions, stop loss price must be less than take profit price")
			}
		} else {
			if d.StopLoss <= d.TakeProfit {
				return fmt.Errorf("for short positions, stop loss price must be greater than take profit price")
			}
		}

		// The risk/reward gate is the strategy's configured
		// min_risk_reward_ratio — the same value written into the AI
		// prompt. A configured value of 0 disables the gate (the user's
		// explicit choice).
		//
		// P32/#1: the ratio is computed from the symbol's ACTUAL current
		// market price. The previous implementation fabricated an entry
		// price at SL ± 0.2·(TP−SL), which made the ratio identically
		// 4.0 for every open — a gate ≤4 never rejected anything and a
		// gate in (4,10] rejected everything. When no trustworthy price
		// exists for the symbol the open is rejected (fail-closed):
		// an unverifiable risk/reward must never pass on invented data.
		// P42.4: pricing mode keeps an R:R hard floor even when the
		// configured ratio is 0, so the gate also runs when only
		// pricing mode is on (the prompt states the floor
		// unconditionally under PRICING MODE).
		if gates.minRiskRewardRatio > 0 || gates.guardPricingMode {
			entryPrice, ok := 0.0, false
			if gates.priceOf != nil {
				entryPrice, ok = gates.priceOf(d.Symbol)
			}
			if !ok || entryPrice <= 0 {
				return fmt.Errorf("cannot verify risk/reward for %s: no current market price available, rejecting open (fail-closed)", d.Symbol)
			}
			var risk, reward float64
			if d.Action == "open_long" {
				if !(d.StopLoss < entryPrice && entryPrice < d.TakeProfit) {
					return fmt.Errorf("for long positions, current price %.4f must be between stop loss %.4f and take profit %.4f", entryPrice, d.StopLoss, d.TakeProfit)
				}
				risk = entryPrice - d.StopLoss
				reward = d.TakeProfit - entryPrice
			} else {
				if !(d.TakeProfit < entryPrice && entryPrice < d.StopLoss) {
					return fmt.Errorf("for short positions, current price %.4f must be between take profit %.4f and stop loss %.4f", entryPrice, d.TakeProfit, d.StopLoss)
				}
				risk = d.StopLoss - entryPrice
				reward = entryPrice - d.TakeProfit
			}
			riskRewardRatio := reward / risk
			// P42.4: the pricing-mode hard floor is checked BEFORE the
			// configured-ratio comparison, so it holds even when
			// 0 < minRiskRewardRatio < floor (previously an R:R in
			// [minRR, 1.2) slipped past the floor).
			if gates.guardPricingMode && riskRewardRatio < rrPricingHardFloor {
				return fmt.Errorf("risk/reward ratio too low (%.2f:1), below the pricing-mode hard floor %.1f:1 [entry: %.4f stop loss: %.4f take profit: %.4f]",
					riskRewardRatio, rrPricingHardFloor, entryPrice, d.StopLoss, d.TakeProfit)
			}
			if riskRewardRatio < gates.minRiskRewardRatio {
				if gates.guardPricingMode {
					// P42.3 pricing mode: a sub-threshold R:R is
					// admitted (the guard block above already priced
					// the size by the structural risk distance); the
					// admission is recorded so the cycle log shows
					// the trade was taken knowingly below the
					// configured ratio. (P43 briefly made this a
					// hard rejection when the H-gates were on — H7;
					// reverted by the user on 2026-12-09.)
					d.PricingNotes = append(d.PricingNotes, fmt.Sprintf("%s %s admitted under guard pricing mode with R:R %.2f below the configured %.2f — size priced by structural risk distance", d.Action, d.Symbol, riskRewardRatio, gates.minRiskRewardRatio))
				} else {
					return fmt.Errorf("risk/reward ratio too low (%.2f:1), must be ≥%.1f:1 [entry: %.4f stop loss: %.4f take profit: %.4f]",
						riskRewardRatio, gates.minRiskRewardRatio, entryPrice, d.StopLoss, d.TakeProfit)
				}
			}
		}

		// P45/P1-1: record deterministic code confidence only after all
		// hard gates (including P42, R:R, and TP) pass.
		if d.Action == "open_long" || d.Action == "open_short" {
			if err := scoreDecisionConfidence(d, gates); err != nil {
				return err
			}
		}
	}

	return nil
}
