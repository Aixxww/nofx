package kernel

import (
	"fmt"
	"math"
	"nofx/market"
	"nofx/store"
	"sort"
	"strings"
	"time"
)

// ============================================================================
// Bucket B3 (`b3_overhang_short`): Underwater Long Overhang / Passive-Bid Trap
// (MULTI-ROUTE-DESIGN.md §2.2, §4.3, §5.1, §7.4, [ASSUMPTION-A7])
//
// ⚠️ UNVALIDATED CANDIDATE PROPOSAL (MULTI-ROUTE-DESIGN.md §2.2 & §6.1):
// Parameters below are candidate pre-registration bounds verbatim from the
// design specification. This bucket has NOT yet passed Stage-1 offline
// screening or Stage-2 Virgin OOS validation and MUST remain default-off ("off")
// for live trading until evidence gates pass and user sign-off is granted.
//
// Candidate Pre-Registration Bound (<= 5 Free Parameters, SHORT-ONLY):
//   1. Liquidity & OI hygiene: QV24h >= $10M AND OI_value >= $5M (fail-closed on nil OI);
//   2. Retail long crowding:   global_ls_account - top_ls_position >= +0.40;
//   3. Calm funding partition: 0.0000 <= funding_rate < +0.0002 (100% disjoint from B1-short);
//   4. 4h contract-OI build:   OI_base(t) / OI_base(t-4h) - 1 >= +0.025 (+2.5%);
//   5. Normalized 4h selling:  closed net_flow_4h / QV24h <= -0.005 (>= 36/48 buckets in [H-4h, H))
//      + §4.3 short hygiene:   mark-last basis > -30 bps, >= 168 completed 1h bars (7d maturity),
//                              stop-width ceiling 2.0 * ATR14(1h) / entry <= 0.15 (15%).
// ============================================================================

const (
	B3MinQuoteVolumeUSD     = 10_000_000.0
	B3MinOIValueUSD         = 5_000_000.0
	B3RetailCrowdingDiffMin = 0.40   // global_ls_account - top_ls_position >= +0.40
	B3FundingMin            = 0.0000 // inclusive: >= 0.0000
	B3FundingMaxExclusive   = 0.0002 // exclusive: < +0.0002 (disjoint from B1-short >= +0.0002)
	B3OI4hGrowthMin         = 0.025  // +2.5% new base-contract build over 4h
	B3NetFlowToQVMax        = -0.005 // net_flow_4h / QV24h <= -0.5%
	B3OILookback            = 4 * time.Hour
	B3FlowWindowSec         = 4 * 3600
	B3MinFlowBuckets        = 36
)

const b3OverhangCanonicalSpec = "B3:b3_overhang_short:candidate_v1:short_only;qv>=10000000;oival>=5000000;global_ls-top_ls>=0.40;funding_in[0.0000,+0.0002);oi_4h>=+0.025;nf4h/qv24h<=-0.005;buckets>=36/48_closed;maturity>=168x1h;stop<=0.15;sl=2.0*atr14_1h;exit=12h;dedup=12h"

var b3OverhangRuleHash = FrozenRuleHash(b3OverhangCanonicalSpec)

// B3OverhangShortEvaluator implements the design §2.2 candidate SHORT-ONLY
// Underwater Long Overhang / Passive-Bid Trap rule.
type B3OverhangShortEvaluator struct{}

// NewB3OverhangShortEvaluator constructs the pure B3 bucket evaluator.
func NewB3OverhangShortEvaluator() *B3OverhangShortEvaluator {
	return &B3OverhangShortEvaluator{}
}

func (e *B3OverhangShortEvaluator) BucketID() string             { return store.BucketIDB3OverhangShort }
func (e *B3OverhangShortEvaluator) RuleHash() string             { return b3OverhangRuleHash }
func (e *B3OverhangShortEvaluator) IsUnvalidatedCandidate() bool { return true }

func (e *B3OverhangShortEvaluator) Evaluate(in RouteEvalInput) RouteEvalOutput {
	evalTime := in.EvalTime.UTC()
	evalHour := evalTime.Truncate(time.Hour)
	evalHourUnix := evalHour.Unix()

	out := RouteEvalOutput{
		BucketID:      e.BucketID(),
		RuleHash:      e.RuleHash(),
		EvalTime:      evalTime,
		EvaluatedHour: evalHour,
		ReasonCounts:  make(map[string]int),
		NextCooldowns: make(map[string]time.Time, len(in.Cooldowns)),
	}
	for k, v := range in.Cooldowns {
		out.NextCooldowns[k] = v
	}

	addSuppression := func(sym, reason, detail string) {
		out.Suppressions = append(out.Suppressions, RouteSuppression{
			BucketID:  e.BucketID(),
			Symbol:    sym,
			Direction: "short",
			Reason:    reason,
			Detail:    detail,
		})
		out.ReasonCounts[reason]++
	}

	if in.EnforceHourlyCadence {
		win := in.OnHourWindow
		if win <= 0 {
			win = RouteOnHourWindow
		}
		if !IsOnUTCHourWindow(evalTime, win) {
			out.CycleSuppressed = true
			out.CycleReason = ReasonRouteNotOnHour
			addSuppression("", ReasonRouteNotOnHour,
				fmt.Sprintf("eval_time=%s outside UTC top-of-hour window (%s)", evalTime.Format(time.RFC3339), win))
			out.Telemetry = BucketCoverageTelemetry{
				BucketID:       e.BucketID(),
				RuleHash:       e.RuleHash(),
				EvalHour:       evalHour,
				ConservationOK: true,
				ReasonCounts:   out.ReasonCounts,
			}
			return out
		}
		if !in.LastEvaluatedHour.IsZero() && in.LastEvaluatedHour.UTC().Truncate(time.Hour).Equal(evalHour) {
			out.CycleSuppressed = true
			out.CycleReason = ReasonRouteHourAlreadyEvaluated
			addSuppression("", ReasonRouteHourAlreadyEvaluated,
				fmt.Sprintf("hour=%s already evaluated", evalHour.Format(time.RFC3339)))
			out.Telemetry = BucketCoverageTelemetry{
				BucketID:       e.BucketID(),
				RuleHash:       e.RuleHash(),
				EvalHour:       evalHour,
				ConservationOK: true,
				ReasonCounts:   out.ReasonCounts,
			}
			return out
		}
	}

	universeTotal := 0
	eligibleN := 0
	dataReadyN := 0
	targetEligibleN := 0 // §7.4 #3: negative-24h-return eligible symbols (`PriceChange24hPct < 0`)
	targetReadyN := 0

	for _, symIn := range in.Symbols {
		sym := market.Normalize(strings.TrimSpace(symIn.Symbol))
		if sym == "" {
			continue
		}
		universeTotal++

		if len(in.ExcludedSymbols) > 0 && in.ExcludedSymbols[sym] {
			addSuppression(sym, ReasonRouteExcludedCoin, "excluded by strategy config")
			continue
		}

		curSnap, hasSnap := ResolveSnapshotAsOf(symIn, evalTime, evalTime, RouteMaxSnapshotStaleness)
		if !hasSnap {
			if symIn.LastPrice <= 0 || math.IsNaN(symIn.LastPrice) || math.IsInf(symIn.LastPrice, 0) {
				addSuppression(sym, ReasonRouteInvalidPrice, fmt.Sprintf("last_price=%.6g", symIn.LastPrice))
			} else {
				addSuppression(sym, ReasonRouteSnapshotStale, "no causal snapshot within 10m")
			}
			continue
		}
		if curSnap.QuoteVolume24h < B3MinQuoteVolumeUSD {
			addSuppression(sym, ReasonRouteLowQuoteVolume,
				fmt.Sprintf("quote_vol=%.2f < %.2f", curSnap.QuoteVolume24h, B3MinQuoteVolumeUSD))
			continue
		}

		// §4.3 #1: Separate true size ineligibility (known OI < $5M) from missing OI
		// telemetry (!hasOIVal) so OI starvation on $10M+ coins degrades coverage
		// percentages rather than shrinking EligibleN, while rejecting trades fail-closed.
		oiValUSD, hasOIVal := ExtractDualTableOIValueUSD(symIn, curSnap, evalHour, RouteMaxSnapshotStaleness)
		if hasOIVal && oiValUSD < B3MinOIValueUSD {
			addSuppression(sym, ReasonRouteOIMissingOrLow,
				fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", oiValUSD, hasOIVal, B3MinOIValueUSD))
			continue
		}

		if !curSnap.FundingKnown || math.IsNaN(curSnap.FundingRate) || math.IsInf(curSnap.FundingRate, 0) {
			addSuppression(sym, ReasonRouteFundingUnavailable, "funding_rate unavailable")
			continue
		}

		// §4.3 #2: Hard-reject cornered-spot / negative-funding / perp backwardation squeezes.
		if sqBlocked, sqDetail := CheckShortSqueezeBan(curSnap); sqBlocked {
			addSuppression(sym, ReasonRouteShortSqueezeHazard, sqDetail)
			continue
		}

		atr14, _, completedBars, ok14, _ := ResolveSymbol1hMetrics(symIn, evalHour)
		if !in.DeferATR && completedBars < RouteMinShortMaturity1hBars {
			addSuppression(sym, ReasonRouteInsufficientMaturity,
				fmt.Sprintf("completed_1h_bars=%d < %d (7d short listing maturity floor)", completedBars, RouteMinShortMaturity1hBars))
			continue
		}

		eligibleN++
		isNeg24h := curSnap.PriceChange24hPct < 0
		if isNeg24h {
			targetEligibleN++
		}

		oiNow, _, okOINow := ExtractDualTableContractOIAsOf(symIn, evalTime, evalTime, evalHour, RouteMaxSnapshotStaleness)
		oi4h, _, okOI4h := ExtractDualTableContractOIAsOf(symIn, evalHour.Add(-B3OILookback), evalTime, evalHour, RouteMaxHistSnapshotStaleness)
		globalLS, topLS, _, okLS := ExtractClosedLSAsOf(symIn.FlowBuckets, evalHourUnix, int64(RouteMaxLSStaleness.Seconds()))
		nf4h, nfBuckets := ExtractClosedNetFlowWindow(symIn.FlowBuckets, evalHourUnix, B3FlowWindowSec)
		okFlow := nfBuckets >= B3MinFlowBuckets

		if hasOIVal && okOINow && okOI4h && oi4h > 0 && okLS && okFlow && (in.DeferATR || (ok14 && atr14 > 0)) {
			dataReadyN++
			if isNeg24h {
				targetReadyN++
			}
		}

		// §4.3 #1: Fail-closed on missing OI after recording coverage denominators.
		if !hasOIVal {
			addSuppression(sym, ReasonRouteOIMissingOrLow,
				fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", oiValUSD, hasOIVal, B3MinOIValueUSD))
			continue
		}

		// Parameter #3: 0.0000 <= funding_rate < +0.0002
		if curSnap.FundingRate < B3FundingMin || curSnap.FundingRate >= B3FundingMaxExclusive {
			addSuppression(sym, ReasonRouteRuleNotMatched,
				fmt.Sprintf("funding=%.6f outside [%.4f, +%.4f)", curSnap.FundingRate, B3FundingMin, B3FundingMaxExclusive))
			continue
		}

		// Parameter #2: global_ls_account - top_ls_position >= +0.40
		if !okLS {
			addSuppression(sym, ReasonRouteLSMissingOrStale, "no closed Binance LS row within 2h")
			continue
		}
		retailOverhang := globalLS - topLS
		if retailOverhang < B3RetailCrowdingDiffMin {
			addSuppression(sym, ReasonRouteRuleNotMatched,
				fmt.Sprintf("global_ls-top_ls=%+.4f < +%.2f", retailOverhang, B3RetailCrowdingDiffMin))
			continue
		}

		// Parameter #4: Base-contract OI(t)/OI(t-4h) - 1 >= +0.025
		if !okOINow || !okOI4h || oi4h <= 0 {
			addSuppression(sym, ReasonRouteContractOIMissing, "missing current or t-4h base contract OI")
			continue
		}
		oiGrowth4h := oiNow/oi4h - 1.0
		if oiGrowth4h < B3OI4hGrowthMin {
			addSuppression(sym, ReasonRouteRuleNotMatched,
				fmt.Sprintf("oi_4h_growth=%+.4f < +%.4f", oiGrowth4h, B3OI4hGrowthMin))
			continue
		}

		// Parameter #5: Closed-bucket net_flow_4h / QV24h <= -0.005 (>= 36/48 buckets)
		if !okFlow {
			addSuppression(sym, ReasonRouteFlowBucketShortage,
				fmt.Sprintf("closed_flow_buckets=%d < %d in [H-4h, H)", nfBuckets, B3MinFlowBuckets))
			continue
		}
		normFlow := nf4h / curSnap.QuoteVolume24h
		if normFlow > B3NetFlowToQVMax {
			addSuppression(sym, ReasonRouteRuleNotMatched,
				fmt.Sprintf("nf4h/qv24h=%+.5f > %.5f", normFlow, B3NetFlowToQVMax))
			continue
		}

		cdKey := P47CooldownKey(sym, "short")
		if lastTrig, hasCD := out.NextCooldowns[cdKey]; hasCD && !evalTime.Before(lastTrig) && evalTime.Sub(lastTrig) < RouteCooldownDuration {
			rem := RouteCooldownDuration - evalTime.Sub(lastTrig)
			addSuppression(sym, ReasonRouteCooldownActive,
				fmt.Sprintf("last_trigger=%s remaining=%s", lastTrig.UTC().Format(time.RFC3339), rem.Round(time.Minute)))
			continue
		}

		var stopDist, stopLoss float64
		if !in.DeferATR {
			if !ok14 || atr14 <= 0 {
				addSuppression(sym, ReasonRouteATRUnavailable, "completed 1h ATR14 unavailable")
				continue
			}
			stopDist = RouteStopATRMultiple * atr14
			if stopDist/curSnap.LastPrice > RouteMaxStopWidthRatio {
				addSuppression(sym, ReasonRouteStopWidthExceeded,
					fmt.Sprintf("stop_pct=%.2f%% > %.1f%% ceiling", (stopDist/curSnap.LastPrice)*100, RouteMaxStopWidthRatio*100))
				continue
			}
			stopLoss = curSnap.LastPrice + stopDist
			if stopLoss <= 0 {
				addSuppression(sym, ReasonRouteInvalidStopGeometry, "non-positive stop_loss")
				continue
			}
			out.NextCooldowns[cdKey] = evalTime
		} else if ok14 && atr14 > 0 {
			stopDist = RouteStopATRMultiple * atr14
			if stopDist/curSnap.LastPrice > RouteMaxStopWidthRatio {
				addSuppression(sym, ReasonRouteStopWidthExceeded,
					fmt.Sprintf("stop_pct=%.2f%% > %.1f%% ceiling", (stopDist/curSnap.LastPrice)*100, RouteMaxStopWidthRatio*100))
				continue
			}
			stopLoss = curSnap.LastPrice + stopDist
		}

		oiValCopy := oiValUSD
		features := []RouteFeatureKV{
			{Key: "retail_overhang_ls_diff", Value: retailOverhang, Display: fmt.Sprintf("%+.4f", retailOverhang)},
			{Key: "global_ls_account", Value: globalLS, Display: fmt.Sprintf("%.4f", globalLS)},
			{Key: "top_ls_position", Value: topLS, Display: fmt.Sprintf("%.4f", topLS)},
			{Key: "funding_rate", Value: curSnap.FundingRate, Display: fmt.Sprintf("%.6f", curSnap.FundingRate), Unit: "per_8h"},
			{Key: "contract_oi_4h_growth", Value: oiGrowth4h, Display: fmt.Sprintf("%+.2f%%", oiGrowth4h*100), Unit: "ratio"},
			{Key: "net_flow_4h_to_qv24h", Value: normFlow, Display: fmt.Sprintf("%+.3f%%", normFlow*100), Unit: "ratio"},
			{Key: "net_flow_4h_quote", Value: nf4h, Display: fmt.Sprintf("%+.2f", nf4h), Unit: "USDT"},
			{Key: "net_flow_buckets_4h", Value: float64(nfBuckets), Display: fmt.Sprintf("%d/48", nfBuckets)},
			{Key: "oi_value_usd", Value: oiValUSD, Display: fmt.Sprintf("%.2fM", oiValUSD/1e6), Unit: "USDT"},
			{Key: "quote_volume_24h", Value: curSnap.QuoteVolume24h, Display: fmt.Sprintf("%.2fM", curSnap.QuoteVolume24h/1e6), Unit: "USDT"},
		}

		out.Signals = append(out.Signals, RouteSignal{
			BucketID:               e.BucketID(),
			RuleHash:               e.RuleHash(),
			IsUnvalidatedCandidate: true,
			TriggerTime:            evalTime,
			EvalHour:               evalHour,
			SnapshotAt:             curSnap.CapturedAt.UTC(),
			Symbol:                 sym,
			Direction:              "short",
			EntryRefPrice:          curSnap.LastPrice,
			MarkPrice:              curSnap.MarkPrice,
			ATR14_1h:               atr14,
			StopDistance:           stopDist,
			StopLoss:               stopLoss,
			QuoteVolume24h:         curSnap.QuoteVolume24h,
			OpenInterestValueUSD:   &oiValCopy,
			FundingRate:            curSnap.FundingRate,
			FundingKnown:           curSnap.FundingKnown,
			ExitMode:               store.RouteExitModeP47TimeSL,
			TimeExitHours:          store.DefaultRouteTimeExitHours,
			MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()),
			VetoMode:               store.RouteVetoModePureVeto,
			Features:               features,
		})
	}

	sort.SliceStable(out.Signals, func(i, j int) bool {
		if !out.Signals[i].EvalHour.Equal(out.Signals[j].EvalHour) {
			return out.Signals[i].EvalHour.Before(out.Signals[j].EvalHour)
		}
		return out.Signals[i].Symbol < out.Signals[j].Symbol
	})

	out.Telemetry = FinalizeBucketCoverageTelemetry(
		e.BucketID(), e.RuleHash(), evalHour,
		universeTotal, eligibleN, dataReadyN,
		targetEligibleN, targetReadyN,
		out.Signals, out.ReasonCounts,
	)
	return out
}
