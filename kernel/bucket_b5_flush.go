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
// Bucket B5 (`b5_oi_flush`): Forced Deleveraging / Contract-OI Capitulation
// Flush Reversal (MULTI-ROUTE-DESIGN.md §2.2, §4.1, §4.3, §5.1, [ASSUMPTION-A9])
//
// ⚠️ UNVALIDATED CANDIDATE PROPOSAL (MULTI-ROUTE-DESIGN.md §2.2 & §6.1):
// Parameters below are candidate pre-registration bounds verbatim from the
// design specification. This bucket has NOT yet passed Stage-1 offline
// screening or Stage-2 Virgin OOS validation and MUST remain default-off ("off")
// for live trading until evidence gates pass and user sign-off is granted.
//
// Candidate Pre-Registration Bound (<= 4 Free Parameters, Symmetric Reversal):
//   1. Deeper liquidity floor:  QV24h >= $20M (and §4.1/§4.3 OI_val >= $8M hygiene);
//   2. 4h contract destruction: OI_base(t) / OI_base(t-4h) - 1 <= -0.050 (-5.0% contracts);
//   3. 4h ATR price flush:      (Price(t) - Price(t-4h)) / ATR14(1h) <= -2.5 (LONG reversal)
//                               or >= +2.5 (SHORT reversal, gated by funding_rate > -0.0003);
//   4. 1h closed flow flip:     trailing 1h closed net_flow_quote ([H-1h, H), >= 10/12 buckets)
//                               > 0 (for LONG) or < 0 (for SHORT).
//   + Hygiene (§4.1, §4.3):     maturity >= 60x1h (LONG) / >= 168x1h (SHORT),
//                               short mark-last basis > -30 bps, stop_pct <= 15%,
//                               default maker_entry = false (§5.5).
// ============================================================================

const (
	B5MinQuoteVolumeUSD            = 20_000_000.0
	B5MinOIValueUSD                = 8_000_000.0
	B5OI4hDropMax                  = -0.050  // <= -5.0% base contracts destroyed in 4h
	B5DisplacementATRMin           = 2.5     // |Price(t) - Price(t-4h)| / ATR14(1h) >= 2.5
	B5ShortFundingFloorExclusive   = -0.0003 // short reversal requires funding_rate > -0.0003
	B5Lookback                     = 4 * time.Hour
	B5FlowWindow1hSec              = 3600
	B5MinFlowBuckets1h             = 10 // >= 10 of 12 closed 5m buckets in [H-1h, H)
)

const b5FlushCanonicalSpec = "B5:b5_oi_flush:candidate_v1:qv>=20000000;oival>=8000000;oi_4h<=-0.050;|dp_4h|/atr14>=2.5;short_funding>-0.0003;nf1h_flip_closed>=10/12;maturity>=60L_168S;stop<=0.15;sl=2.0*atr14_1h;exit=12h;maker=false;dedup=12h"

var b5FlushRuleHash = FrozenRuleHash(b5FlushCanonicalSpec)

// B5OIFlushEvaluator implements the design §2.2 candidate Contract-OI
// Capitulation Flush Reversal rule.
type B5OIFlushEvaluator struct{}

// NewB5OIFlushEvaluator constructs the pure B5 bucket evaluator.
func NewB5OIFlushEvaluator() *B5OIFlushEvaluator {
	return &B5OIFlushEvaluator{}
}

func (e *B5OIFlushEvaluator) BucketID() string             { return store.BucketIDB5OIFlush }
func (e *B5OIFlushEvaluator) RuleHash() string             { return b5FlushRuleHash }
func (e *B5OIFlushEvaluator) IsUnvalidatedCandidate() bool { return true }

func (e *B5OIFlushEvaluator) Evaluate(in RouteEvalInput) RouteEvalOutput {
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

	addSuppression := func(sym, dir, reason, detail string) {
		out.Suppressions = append(out.Suppressions, RouteSuppression{
			BucketID:  e.BucketID(),
			Symbol:    sym,
			Direction: dir,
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
			addSuppression("", "", ReasonRouteNotOnHour,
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
			addSuppression("", "", ReasonRouteHourAlreadyEvaluated,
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
	targetEligibleN := 0 // §7.4 #3: |4h dP| >= 2.5 * ATR14(1h) movers
	targetReadyN := 0

	for _, symIn := range in.Symbols {
		sym := market.Normalize(strings.TrimSpace(symIn.Symbol))
		if sym == "" {
			continue
		}
		universeTotal++

		if len(in.ExcludedSymbols) > 0 && in.ExcludedSymbols[sym] {
			addSuppression(sym, "", ReasonRouteExcludedCoin, "excluded by strategy config")
			continue
		}

		curSnap, hasSnap := ResolveSnapshotAsOf(symIn, evalTime, evalTime, RouteMaxSnapshotStaleness)
		if !hasSnap {
			if symIn.LastPrice <= 0 || math.IsNaN(symIn.LastPrice) || math.IsInf(symIn.LastPrice, 0) {
				addSuppression(sym, "", ReasonRouteInvalidPrice, fmt.Sprintf("last_price=%.6g", symIn.LastPrice))
			} else {
				addSuppression(sym, "", ReasonRouteSnapshotStale, "no causal snapshot within 10m")
			}
			continue
		}

		// Parameter #1: QV24h >= $20M and §4.1/§4.3 OI_val >= $8M
		if curSnap.QuoteVolume24h < B5MinQuoteVolumeUSD {
			addSuppression(sym, "", ReasonRouteLowQuoteVolume,
				fmt.Sprintf("quote_vol=%.2f < %.2f", curSnap.QuoteVolume24h, B5MinQuoteVolumeUSD))
			continue
		}
		oiValUSD, hasOIVal := ExtractDualTableOIValueUSD(symIn, curSnap, evalHour, RouteMaxSnapshotStaleness)
		if hasOIVal && oiValUSD < B5MinOIValueUSD {
			addSuppression(sym, "", ReasonRouteOIMissingOrLow,
				fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", oiValUSD, hasOIVal, B5MinOIValueUSD))
			continue
		}
		if !curSnap.FundingKnown || math.IsNaN(curSnap.FundingRate) || math.IsInf(curSnap.FundingRate, 0) {
			addSuppression(sym, "", ReasonRouteFundingUnavailable, "funding_rate unavailable")
			continue
		}

		eligibleN++

		prevSnap, hasPrevSnap := ResolveSnapshotAsOf(symIn, evalHour.Add(-B5Lookback), evalTime, RouteMaxHistSnapshotStaleness)
		atr14, _, completedBars, ok14, _ := ResolveSymbol1hMetrics(symIn, evalHour)
		oiNow, _, okOINow := ExtractDualTableContractOIAsOf(symIn, evalTime, evalTime, evalHour, RouteMaxSnapshotStaleness)
		oi4h, _, okOI4h := ExtractDualTableContractOIAsOf(symIn, evalHour.Add(-B5Lookback), evalTime, evalHour, RouteMaxHistSnapshotStaleness)
		nf1h, nf1hBuckets := ExtractClosedNetFlowWindow(symIn.FlowBuckets, evalHourUnix, B5FlowWindow1hSec)
		okFlow1h := nf1hBuckets >= B5MinFlowBuckets1h

		hasAllDB := hasOIVal && hasPrevSnap && okOINow && okOI4h && oi4h > 0 && okFlow1h
		if hasAllDB && (in.DeferATR || (ok14 && atr14 > 0)) {
			dataReadyN++
		}

		var zDP float64
		hasDisp := false
		if hasPrevSnap && ok14 && atr14 > 0 {
			zDP = (curSnap.LastPrice - prevSnap.LastPrice) / atr14
			hasDisp = true
			if math.Abs(zDP) >= B5DisplacementATRMin {
				targetEligibleN++
				if hasAllDB {
					targetReadyN++
				}
			}
		}

		// §4.1 / §4.3 #1: Fail-closed on missing OI after recording coverage denominators.
		if !hasOIVal {
			addSuppression(sym, "", ReasonRouteOIMissingOrLow,
				fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", oiValUSD, hasOIVal, B5MinOIValueUSD))
			continue
		}

		if !hasPrevSnap {
			addSuppression(sym, "", ReasonRouteHistPriceMissing, "missing t-4h snapshot price within 15m")
			continue
		}

		// Parameter #2: Base-contract OI(t)/OI(t-4h) - 1 <= -0.050 (-5.0% destroyed)
		if !okOINow || !okOI4h || oi4h <= 0 {
			addSuppression(sym, "", ReasonRouteContractOIMissing, "missing current or t-4h base contract OI")
			continue
		}
		oiDelta4h := oiNow/oi4h - 1.0
		if oiDelta4h > B5OI4hDropMax {
			addSuppression(sym, "", ReasonRouteRuleNotMatched,
				fmt.Sprintf("oi_4h_change=%+.4f > %.4f", oiDelta4h, B5OI4hDropMax))
			continue
		}

		// Parameter #4: Trailing 1h closed net_flow_quote (>= 10/12 buckets in [H-1h, H))
		if !okFlow1h {
			addSuppression(sym, "", ReasonRouteFlowBucketShortage,
				fmt.Sprintf("closed_flow_buckets_1h=%d < %d in [H-1h, H)", nf1hBuckets, B5MinFlowBuckets1h))
			continue
		}
		if nf1h == 0 {
			addSuppression(sym, "", ReasonRouteRuleNotMatched, "net_flow_1h == 0 (no directional sign flip)")
			continue
		}

		// Parameter #3: 4h price displacement / ATR14(1h) + 1h flow sign flip
		var direction string
		if !in.DeferATR || hasDisp {
			if !ok14 || atr14 <= 0 {
				addSuppression(sym, "", ReasonRouteATRUnavailable, "completed 1h ATR14 unavailable")
				continue
			}
			if zDP <= -B5DisplacementATRMin && nf1h > 0 {
				direction = "long"
			} else if zDP >= B5DisplacementATRMin && nf1h < 0 {
				direction = "short"
			} else {
				addSuppression(sym, "", ReasonRouteRuleNotMatched,
					fmt.Sprintf("displacement/flow mismatch: z_dp=%+.2f ATR, nf1h=%+.2f", zDP, nf1h))
				continue
			}
		} else {
			// DeferATR=true without precomputed ATR14: infer potential reversal side
			// strictly from sign of 4h price displacement + opposing 1h flow flip
			// so 1h klines are fetched for exact z_dp & maturity verification.
			dp := curSnap.LastPrice - prevSnap.LastPrice
			if dp < 0 && nf1h > 0 {
				direction = "long"
			} else if dp > 0 && nf1h < 0 {
				direction = "short"
			} else {
				addSuppression(sym, "", ReasonRouteRuleNotMatched,
					fmt.Sprintf("4h dp=%+.6g and 1h net_flow=%+.2f do not form reversal flip", dp, nf1h))
				continue
			}
		}

		// Short-side anti-squeeze & maturity hygiene (§2.2 #3, §4.3 #2/#3)
		if direction == "short" {
			if curSnap.FundingRate <= B5ShortFundingFloorExclusive {
				addSuppression(sym, "short", ReasonRouteShortSqueezeHazard,
					fmt.Sprintf("funding_rate=%.6f <= %.6f (B5 short squeeze floor)", curSnap.FundingRate, B5ShortFundingFloorExclusive))
				continue
			}
			if sqBlocked, sqDetail := CheckShortSqueezeBan(curSnap); sqBlocked {
				addSuppression(sym, "short", ReasonRouteShortSqueezeHazard, sqDetail)
				continue
			}
		}

		if !in.DeferATR {
			reqBars := RouteMinLongMaturity1hBars
			if direction == "short" {
				reqBars = RouteMinShortMaturity1hBars
			}
			if completedBars < reqBars {
				addSuppression(sym, direction, ReasonRouteInsufficientMaturity,
					fmt.Sprintf("completed_1h_bars=%d < %d (%s maturity floor)", completedBars, reqBars, direction))
				continue
			}
		}

		cdKey := P47CooldownKey(sym, direction)
		if lastTrig, hasCD := out.NextCooldowns[cdKey]; hasCD && !evalTime.Before(lastTrig) && evalTime.Sub(lastTrig) < RouteCooldownDuration {
			rem := RouteCooldownDuration - evalTime.Sub(lastTrig)
			addSuppression(sym, direction, ReasonRouteCooldownActive,
				fmt.Sprintf("last_trigger=%s remaining=%s", lastTrig.UTC().Format(time.RFC3339), rem.Round(time.Minute)))
			continue
		}

		var stopDist, stopLoss float64
		if !in.DeferATR {
			stopDist = RouteStopATRMultiple * atr14
			if stopDist/curSnap.LastPrice > RouteMaxStopWidthRatio {
				addSuppression(sym, direction, ReasonRouteStopWidthExceeded,
					fmt.Sprintf("stop_pct=%.2f%% > %.1f%% ceiling", (stopDist/curSnap.LastPrice)*100, RouteMaxStopWidthRatio*100))
				continue
			}
			if direction == "long" {
				stopLoss = curSnap.LastPrice - stopDist
			} else {
				stopLoss = curSnap.LastPrice + stopDist
			}
			if stopLoss <= 0 {
				addSuppression(sym, direction, ReasonRouteInvalidStopGeometry, "non-positive stop_loss")
				continue
			}
			out.NextCooldowns[cdKey] = evalTime
		} else if ok14 && atr14 > 0 {
			stopDist = RouteStopATRMultiple * atr14
			if stopDist/curSnap.LastPrice > RouteMaxStopWidthRatio {
				addSuppression(sym, direction, ReasonRouteStopWidthExceeded,
					fmt.Sprintf("stop_pct=%.2f%% > %.1f%% ceiling", (stopDist/curSnap.LastPrice)*100, RouteMaxStopWidthRatio*100))
				continue
			}
			if direction == "long" {
				stopLoss = curSnap.LastPrice - stopDist
			} else {
				stopLoss = curSnap.LastPrice + stopDist
			}
		}

		oiValCopy := oiValUSD
		features := []RouteFeatureKV{
			{Key: "contract_oi_4h_change", Value: oiDelta4h, Display: fmt.Sprintf("%+.2f%%", oiDelta4h*100), Unit: "ratio"},
			{Key: "price_disp_4h_atr", Value: zDP, Display: fmt.Sprintf("%+.2f", zDP), Unit: "ATR14_1h"},
			{Key: "price_4h_ago", Value: prevSnap.LastPrice, Display: formatCompactPrice(prevSnap.LastPrice)},
			{Key: "net_flow_1h_quote", Value: nf1h, Display: fmt.Sprintf("%+.2f", nf1h), Unit: "USDT"},
			{Key: "net_flow_buckets_1h", Value: float64(nf1hBuckets), Display: fmt.Sprintf("%d/12", nf1hBuckets)},
			{Key: "funding_rate", Value: curSnap.FundingRate, Display: fmt.Sprintf("%.6f", curSnap.FundingRate), Unit: "per_8h"},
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
			Direction:              direction,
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
			MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()), // false per §5.5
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
