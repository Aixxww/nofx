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
// Bucket B2 (`p47_h5`): Locked P47 H5 Volatility-Compressed Stealth Contract-OI Build
// (P47-H45-EVAL.md:197-454; MULTI-ROUTE-DESIGN.md §2.2, §5.1, §7.4)
//
// Status: LOCKED 5-PARAMETER RULE (shelved pre-decoupling due to AI500Pool coil
// starvation; DO NOT retune thresholds).
//
// Locked Free Thresholds (5/5):
//   1. H5ATRCompMax   = 0.80    (ATR14(1h) / ATR56(1h) <= 0.80)
//   2. H5Range24Max   = 3.8     ((High24h - Low24h) / ATR56(1h) <= 3.8)
//   3. H5OI6hMin      = 0.030   (contract_OI(t) / contract_OI(t-6h) - 1 >= +3.0%)
//   4. H5LSSkewMin    = 0.10    (top_ls_pos - global_ls_acc >= +0.10 long / <= -0.10 short)
//   5. H5FundTol      = 0.00010 around +0.00005 midpoint (long <= +0.00015, short >= -0.00005)
//
// Locked Hygiene & Zero-Lookahead Semantics:
//   - QV24h >= $10M; snapshot staleness <= 10m at t, <= 15m at t-6h; LS <= 2h;
//   - Closed 5m net_flow_quote buckets in [H-4h, H) (`b.Ts + 300 <= evalHourUnix`), >= 36/48;
//   - Dual-table contract OI lookup (market_snapshots -> flow_stats_snapshots);
//   - Completed 1h bars (`Time + 3600_000 <= evalHourMs`), >= 57 completed bars;
//   - 1R = 2.0 * ATR14(1h), 12h per-(symbol, direction) cooldown.
// ============================================================================

const (
	P47H5MinQuoteVolumeUSD = 10_000_000.0
	P47H5ATRCompMax        = 0.80
	P47H5Range24Max        = 3.8
	P47H5OI6hMin           = 0.030
	P47H5LSSkewMin         = 0.10
	P47H5FundMid           = 0.00005
	P47H5FundTol           = 0.00010 // long <= +0.00015, short >= -0.00005
	P47H5LongFundingMax    = P47H5FundMid + P47H5FundTol
	P47H5ShortFundingMin   = P47H5FundMid - P47H5FundTol
	P47H5OILookback        = 6 * time.Hour
	P47H5FlowWindowSec     = 4 * 3600
	P47H5MinFlowBuckets    = 36
)

const b2H5CanonicalSpec = "B2:p47_h5:v1:qv>=10000000;atr14/atr56<=0.80;range24/atr56<=3.8;oi_6h>=+0.030;|top_ls-global_ls|>=0.10_aligned_nf4h;funding_in[-0.00005,+0.00015];buckets>=36/48_closed;sl=2.0*atr14_1h;exit=12h;dedup=12h"

var b2H5RuleHash = FrozenRuleHash(b2H5CanonicalSpec)

// B2H5Evaluator implements the locked P47 H5 stealth contract-OI coil rule.
type B2H5Evaluator struct{}

// NewB2H5Evaluator constructs the pure B2 (P47 H5) bucket evaluator.
func NewB2H5Evaluator() *B2H5Evaluator {
	return &B2H5Evaluator{}
}

func (e *B2H5Evaluator) BucketID() string             { return store.BucketIDP47H5 }
func (e *B2H5Evaluator) RuleHash() string             { return b2H5RuleHash }
func (e *B2H5Evaluator) IsUnvalidatedCandidate() bool { return false }

func (e *B2H5Evaluator) Evaluate(in RouteEvalInput) RouteEvalOutput {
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
	targetEligibleN := 0 // §7.4 #3 "The H5 Guard": compressed coil cohort (ATR14/56 <= 0.80 & Range24/56 <= 3.8)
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
		if curSnap.QuoteVolume24h < P47H5MinQuoteVolumeUSD {
			addSuppression(sym, "", ReasonRouteLowQuoteVolume,
				fmt.Sprintf("quote_vol=%.2f < %.2f", curSnap.QuoteVolume24h, P47H5MinQuoteVolumeUSD))
			continue
		}
		if !curSnap.FundingKnown || math.IsNaN(curSnap.FundingRate) || math.IsInf(curSnap.FundingRate, 0) {
			addSuppression(sym, "", ReasonRouteFundingUnavailable, "funding_rate unavailable")
			continue
		}
		rangeKnown := curSnap.Range24hKnown || (curSnap.High24h > 0 && curSnap.Low24h > 0)
		if !rangeKnown || curSnap.High24h <= 0 || curSnap.Low24h <= 0 || curSnap.High24h < curSnap.Low24h ||
			math.IsNaN(curSnap.High24h) || math.IsNaN(curSnap.Low24h) {
			addSuppression(sym, "", ReasonRouteInvalidPrice, "24h high/low range unavailable or invalid")
			continue
		}

		eligibleN++

		// Precompute all required data domains for honest coverage telemetry (§7.4)
		// BEFORE filtering on setup conditions, so missing flow/OI on compressed
		// coils is caught by target_cohort_data_ready_pct ("The H5 Guard").
		atr14, atr56, _, ok14, ok56 := ResolveSymbol1hMetrics(symIn, evalHour)
		oiNow, _, okOINow := ExtractDualTableContractOIAsOf(symIn, evalTime, evalTime, evalHour, RouteMaxSnapshotStaleness)
		oi6h, _, okOI6h := ExtractDualTableContractOIAsOf(symIn, evalHour.Add(-P47H5OILookback), evalTime, evalHour, RouteMaxHistSnapshotStaleness)
		globalLS, topLS, _, okLS := ExtractClosedLSAsOf(symIn.FlowBuckets, evalHourUnix, int64(RouteMaxLSStaleness.Seconds()))
		nf4h, nfBuckets := ExtractClosedNetFlowWindow(symIn.FlowBuckets, evalHourUnix, P47H5FlowWindowSec)
		okFlow := nfBuckets >= P47H5MinFlowBuckets

		hasAllDBFeatures := okOINow && okOI6h && oi6h > 0 && okLS && okFlow
		atrReady := (in.DeferATR && len(symIn.Bars1h) == 0 && symIn.ATR14_1h <= 0 && symIn.ATR56_1h <= 0) ||
			(ok14 && ok56 && atr14 > 0 && atr56 > 0)
		hasAllFeatures := hasAllDBFeatures && atrReady
		if hasAllFeatures {
			dataReadyN++
		}

		isCompressedCoil := false
		if ok14 && ok56 && atr14 > 0 && atr56 > 0 {
			range24 := curSnap.High24h - curSnap.Low24h
			if (atr14/atr56) <= P47H5ATRCompMax && (range24/atr56) <= P47H5Range24Max {
				isCompressedCoil = true
				targetEligibleN++
				if hasAllDBFeatures {
					targetReadyN++
				}
			}
		}

		// When DeferATR=true without pre-warmed 1h bars, check DB features first;
		// when rolling 1h bars are pre-populated across $10M+ symbols, exact coil
		// compression is evaluated across 100% of eligible coins ("The H5 Guard").
		if !in.DeferATR {
			if !ok14 || !ok56 || atr14 <= 0 || atr56 <= 0 {
				addSuppression(sym, "", ReasonRouteATRUnavailable, "completed 1h ATR14/ATR56 unavailable (requires >=57 completed 1h bars)")
				continue
			}
			if !isCompressedCoil {
				addSuppression(sym, "", ReasonRouteRuleNotMatched,
					fmt.Sprintf("not compressed: atr14/56=%.3f (max %.2f), range24/atr56=%.2f (max %.1f)",
						atr14/atr56, P47H5ATRCompMax, (curSnap.High24h-curSnap.Low24h)/atr56, P47H5Range24Max))
				continue
			}
		} else if ok14 && ok56 && !isCompressedCoil {
			addSuppression(sym, "", ReasonRouteRuleNotMatched, "not compressed on available 1h ATR14/ATR56")
			continue
		}

		// Gate 2: Stealth Contract-OI Build over 6h (>= +3.0%)
		if !okOINow || !okOI6h || oi6h <= 0 {
			addSuppression(sym, "", ReasonRouteContractOIMissing, "missing current or t-6h base contract OI")
			continue
		}
		oiGrowth6h := oiNow/oi6h - 1.0
		if oiGrowth6h < P47H5OI6hMin {
			addSuppression(sym, "", ReasonRouteRuleNotMatched,
				fmt.Sprintf("oi_6h_growth=%+.4f < +%.4f", oiGrowth6h, P47H5OI6hMin))
			continue
		}

		// Gate 3: Directional Anchor (4h Closed Net Flow + Top-vs-Global LS + Calm Funding)
		if !okLS {
			addSuppression(sym, "", ReasonRouteLSMissingOrStale, "no closed Binance LS row within 2h")
			continue
		}
		if !okFlow {
			addSuppression(sym, "", ReasonRouteFlowBucketShortage,
				fmt.Sprintf("closed_flow_buckets=%d < %d in [H-4h, H)", nfBuckets, P47H5MinFlowBuckets))
			continue
		}

		lsSkew := topLS - globalLS
		fund := curSnap.FundingRate
		var direction string
		if nf4h > 0.0 && lsSkew >= P47H5LSSkewMin && fund <= P47H5LongFundingMax {
			direction = "long"
		} else if nf4h < 0.0 && lsSkew <= -P47H5LSSkewMin && fund >= P47H5ShortFundingMin {
			direction = "short"
		}
		if direction == "" {
			addSuppression(sym, "", ReasonRouteRuleNotMatched,
				fmt.Sprintf("anchor mismatch: nf4h=%+.2f ls_skew=%+.4f funding=%.6f", nf4h, lsSkew, fund))
			continue
		}

		cdKey := P47CooldownKey(sym, direction)
		if lastTrig, hasCD := out.NextCooldowns[cdKey]; hasCD && !evalTime.Before(lastTrig) && evalTime.Sub(lastTrig) < RouteCooldownDuration {
			rem := RouteCooldownDuration - evalTime.Sub(lastTrig)
			addSuppression(sym, direction, ReasonRouteCooldownActive,
				fmt.Sprintf("last_trigger=%s remaining=%s", lastTrig.UTC().Format(time.RFC3339), rem.Round(time.Minute)))
			continue
		}

		var oiValPtr *float64
		if oiVal, ok := ExtractDualTableOIValueUSD(symIn, curSnap, evalHour, RouteMaxSnapshotStaleness); ok {
			v := oiVal
			oiValPtr = &v
		}
		if direction == "short" {
			if (oiValPtr != nil && *oiValPtr < RouteMinShortOIValueUSD) || (!in.DeferATR && oiValPtr == nil) {
				gotOI := 0.0
				if oiValPtr != nil {
					gotOI = *oiValPtr
				}
				addSuppression(sym, direction, ReasonRouteOIMissingOrLow,
					fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", gotOI, oiValPtr != nil, RouteMinShortOIValueUSD))
				continue
			}
		}

		var stopDist, stopLoss float64
		if !in.DeferATR {
			stopDist = RouteStopATRMultiple * atr14
			if curSnap.LastPrice <= 0 || (stopDist/curSnap.LastPrice) > RouteMaxStopWidthRatio {
				addSuppression(sym, direction, ReasonRouteStopWidthExceeded,
					fmt.Sprintf("stop_pct=%.2f%% > %.1f%% ceiling", (stopDist/math.Max(curSnap.LastPrice, 1e-12))*100, RouteMaxStopWidthRatio*100))
				continue
			}
			if direction == "long" {
				stopLoss = curSnap.LastPrice - stopDist
			} else {
				stopLoss = curSnap.LastPrice + stopDist
			}
			if stopLoss <= 0 {
				addSuppression(sym, direction, ReasonRouteInvalidStopGeometry,
					fmt.Sprintf("entry=%.6g stop_dist=%.6g -> sl=%.6g", curSnap.LastPrice, stopDist, stopLoss))
				continue
			}
			out.NextCooldowns[cdKey] = evalTime
		} else if ok14 && atr14 > 0 {
			stopDist = RouteStopATRMultiple * atr14
			if curSnap.LastPrice <= 0 || (stopDist/curSnap.LastPrice) > RouteMaxStopWidthRatio {
				addSuppression(sym, direction, ReasonRouteStopWidthExceeded,
					fmt.Sprintf("stop_pct=%.2f%% > %.1f%% ceiling", (stopDist/math.Max(curSnap.LastPrice, 1e-12))*100, RouteMaxStopWidthRatio*100))
				continue
			}
			if direction == "long" {
				stopLoss = curSnap.LastPrice - stopDist
			} else {
				stopLoss = curSnap.LastPrice + stopDist
			}
		}

		range24Raw := curSnap.High24h - curSnap.Low24h
		atrRatio := 0.0
		rangeRatio := 0.0
		if atr56 > 0 {
			atrRatio = atr14 / atr56
			rangeRatio = range24Raw / atr56
		}
		features := []RouteFeatureKV{
			{Key: "atr14_to_atr56", Value: atrRatio, Display: fmt.Sprintf("%.4f", atrRatio)},
			{Key: "range24_to_atr56", Value: rangeRatio, Display: fmt.Sprintf("%.4f", rangeRatio)},
			{Key: "range_24h", Value: range24Raw, Display: formatCompactPrice(range24Raw)},
			{Key: "contract_oi_6h_growth", Value: oiGrowth6h, Display: fmt.Sprintf("%+.2f%%", oiGrowth6h*100), Unit: "ratio"},
			{Key: "ls_divergence", Value: lsSkew, Display: fmt.Sprintf("%+.4f", lsSkew)},
			{Key: "funding_rate", Value: fund, Display: fmt.Sprintf("%.6f", fund), Unit: "per_8h"},
			{Key: "net_flow_4h_quote", Value: nf4h, Display: fmt.Sprintf("%+.2f", nf4h), Unit: "USDT"},
			{Key: "net_flow_buckets_4h", Value: float64(nfBuckets), Display: fmt.Sprintf("%d/48", nfBuckets)},
			{Key: "quote_volume_24h", Value: curSnap.QuoteVolume24h, Display: fmt.Sprintf("%.2fM", curSnap.QuoteVolume24h/1e6), Unit: "USDT"},
		}

		out.Signals = append(out.Signals, RouteSignal{
			BucketID:               e.BucketID(),
			RuleHash:               e.RuleHash(),
			IsUnvalidatedCandidate: false,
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
			OpenInterestValueUSD:   oiValPtr,
			FundingRate:            fund,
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
