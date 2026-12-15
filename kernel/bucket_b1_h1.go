package kernel

import (
	"fmt"
	"math"
	"nofx/market"
	"nofx/store"
	"strings"
	"time"
)

// ============================================================================
// Bucket B1 (`p47_h1`): Locked P47 H1 Retail-vs-Whale Positioning Crowding
// (MULTI-ROUTE-DESIGN.md §2.2, §5.1; P47-PREREGISTRATION.md; kernel/p47_h1.go)
//
// Status: LOCKED RULE (in Virgin Shadow evaluation; DO NOT modify thresholds
// or semantics in kernel/p47_h1.go).
// This evaluator wraps EvaluateP47H1 directly behind the uniform BucketEvaluator
// contract while enforcing the closed-bucket boundary (`b.Ts + 300 <= evalHourUnix`)
// on forwarded inputs so top-of-hour [HH:00, HH:05) buckets never leak.
// ============================================================================

const b1H1CanonicalSpec = "B1:p47_h1:v1:qv>=10000000;long:(top_ls_pos-global_ls_acc>=0.30,funding<=0,nf4h>0);short:(global_ls_acc-top_ls_pos>=0.30,funding>=0.0002,nf4h<0);buckets>=36/48;sl=2.0*atr14_1h;exit=12h;dedup=12h"

var b1H1RuleHash = FrozenRuleHash(b1H1CanonicalSpec)

// B1H1Evaluator adapts the locked P47 H1 rule (EvaluateP47H1) to BucketEvaluator.
type B1H1Evaluator struct{}

// NewB1H1Evaluator constructs the pure B1 (P47 H1) bucket evaluator.
func NewB1H1Evaluator() *B1H1Evaluator {
	return &B1H1Evaluator{}
}

func (e *B1H1Evaluator) BucketID() string               { return store.BucketIDP47H1 }
func (e *B1H1Evaluator) RuleHash() string               { return b1H1RuleHash }
func (e *B1H1Evaluator) IsUnvalidatedCandidate() bool   { return false }

// Evaluate runs the locked P47 H1 rule over collected inputs without modifying
// any H1 threshold or semantic rule.
func (e *B1H1Evaluator) Evaluate(in RouteEvalInput) RouteEvalOutput {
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

	if in.EnforceHourlyCadence {
		win := in.OnHourWindow
		if win <= 0 {
			win = P47H1OnHourWindow
		}
		if !IsOnUTCHourWindow(evalTime, win) {
			out.CycleSuppressed = true
			out.CycleReason = ReasonP47H1NotOnHour
			out.Suppressions = append(out.Suppressions, RouteSuppression{
				BucketID: e.BucketID(),
				Reason:   ReasonP47H1NotOnHour,
				Detail:   fmt.Sprintf("eval_time=%s outside UTC top-of-hour window (%s)", evalTime.Format(time.RFC3339), win),
			})
			out.ReasonCounts[ReasonP47H1NotOnHour]++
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

	h1Symbols := make([]P47H1SymbolInput, 0, len(in.Symbols))
	oiValBySym := make(map[string]*float64, len(in.Symbols))
	markBySym := make(map[string]float64, len(in.Symbols))

	universeTotal := 0
	eligibleN := 0
	dataReadyN := 0
	targetEligibleN := 0
	targetReadyN := 0

	for _, symIn := range in.Symbols {
		normSym := market.Normalize(strings.TrimSpace(symIn.Symbol))
		if normSym == "" {
			continue
		}
		universeTotal++

		// Resolve latest causal snapshot <= evalHour for H1 input forwarding so
		// B1H1Evaluator and standalone LoadH1UniverseData observe identical
		// pre-hour snapshots across any intra-hour offset in [HH:00, HH:10).
		curSnap := RouteSnapshotPoint{
			CapturedAt:           symIn.SnapshotAt,
			LastPrice:            symIn.LastPrice,
			MarkPrice:            symIn.MarkPrice,
			QuoteVolume24h:       symIn.QuoteVolume24h,
			FundingRate:          symIn.FundingRate,
			FundingKnown:         symIn.FundingKnown,
			OpenInterestBase:     symIn.OpenInterestBase,
			OpenInterestValueUSD: symIn.OpenInterestValueUSD,
		}
		if resolved, ok := ResolveSnapshotAsOf(symIn, evalHour, evalTime, P47H1MaxSnapshotStaleness); ok {
			curSnap = resolved
		}
		markBySym[normSym] = curSnap.MarkPrice
		if oiVal, ok := ExtractDualTableOIValueUSD(symIn, curSnap, evalHour, P47H1MaxSnapshotStaleness); ok {
			v := oiVal
			oiValBySym[normSym] = &v
		}

		// Filter flow buckets strictly to closed 5m buckets ending at or before evalHour
		// (`b.Ts + 300 <= evalHourUnix`) so [HH:00, HH:05) never leaks at exact HH:00:00.
		closedBuckets := make([]P47H1FlowBucket, 0, len(symIn.FlowBuckets))
		for j := range symIn.FlowBuckets {
			fb := &symIn.FlowBuckets[j]
			if fb.Ts+RouteFlowBucketSeconds > evalHourUnix {
				continue
			}
			closedBuckets = append(closedBuckets, P47H1FlowBucket{
				Ts:              fb.Ts,
				GlobalLSAccount: fb.GlobalLSAccount,
				TopLSPosition:   fb.TopLSPosition,
				NetFlowQuote:    fb.NetFlowQuote,
			})
		}

		// Filter 1h klines to bars ending at or before evalHour when timestamped.
		var filteredBars []market.KlineBar
		if len(symIn.Bars1h) > 0 {
			hasTs := false
			for k := range symIn.Bars1h {
				if symIn.Bars1h[k].Time > 0 {
					hasTs = true
					break
				}
			}
			if hasTs {
				cutoffMs := evalHour.UnixMilli()
				const hourMs int64 = 3600 * 1000
				filteredBars = make([]market.KlineBar, 0, len(symIn.Bars1h))
				for _, b := range symIn.Bars1h {
					if b.Time > 0 && b.Time+hourMs <= cutoffMs {
						filteredBars = append(filteredBars, b)
					}
				}
			} else {
				filteredBars = symIn.Bars1h
			}
		}

		// Compute coverage honesty counters (§7.4) without altering H1 filtering.
		isExcluded := len(in.ExcludedSymbols) > 0 && in.ExcludedSymbols[normSym]
		snapFresh := !curSnap.CapturedAt.IsZero() && !curSnap.CapturedAt.After(evalHour) && evalHour.Sub(curSnap.CapturedAt) <= P47H1MaxSnapshotStaleness
		priceOK := curSnap.LastPrice > 0 && !math.IsNaN(curSnap.LastPrice) && !math.IsInf(curSnap.LastPrice, 0)
		fundOK := curSnap.FundingKnown && !math.IsNaN(curSnap.FundingRate) && !math.IsInf(curSnap.FundingRate, 0)
		if !isExcluded && snapFresh && priceOK && curSnap.QuoteVolume24h >= P47H1MinQuoteVolumeUSD && fundOK {
			eligibleN++
			inTargetFunding := curSnap.FundingRate <= P47H1LongFundingMax || curSnap.FundingRate >= P47H1ShortFundingMin
			if inTargetFunding {
				targetEligibleN++
			}
			_, _, _, lsOK := extractLatestLSRatios(closedBuckets, evalHourUnix, P47H1MaxLSStaleness)
			_, nfCount := computeNetFlow4h(closedBuckets, evalHourUnix)
			atrOK := in.DeferATR || symIn.ATR14_1h > 0
			if !atrOK && len(filteredBars) > 0 {
				_, atrOK = ComputeCompleted1hATR14(filteredBars, evalHour)
			}
			if lsOK && nfCount >= P47H1MinNetFlowBuckets && atrOK {
				dataReadyN++
				if inTargetFunding {
					targetReadyN++
				}
			}
		}

		h1Symbols = append(h1Symbols, P47H1SymbolInput{
			Symbol:       normSym,
			SnapshotAt:   curSnap.CapturedAt,
			LastPrice:    curSnap.LastPrice,
			QuoteVolume:  curSnap.QuoteVolume24h,
			FundingRate:  curSnap.FundingRate,
			FundingKnown: curSnap.FundingKnown,
			FlowBuckets:  closedBuckets,
			ATR14_1h:     symIn.ATR14_1h,
			Bars1h:       filteredBars,
		})
	}

	var h1Cooldowns map[string]time.Time
	if len(in.Cooldowns) > 0 {
		h1Cooldowns = make(map[string]time.Time, len(in.Cooldowns))
		for k, v := range in.Cooldowns {
			if !v.IsZero() {
				h1Cooldowns[k] = v.UTC().Truncate(time.Hour)
			}
		}
	}

	h1Res := EvaluateP47H1(P47H1EvalInput{
		EvalTime:             evalHour,
		EnforceHourlyCadence: in.EnforceHourlyCadence,
		OnHourWindow:         in.OnHourWindow,
		LastEvaluatedHour:    in.LastEvaluatedHour,
		Symbols:              h1Symbols,
		ExcludedSymbols:      in.ExcludedSymbols,
		Cooldowns:            h1Cooldowns,
		DeferATR:             in.DeferATR,
	})

	out.CycleSuppressed = h1Res.CycleSuppressed
	out.CycleReason = h1Res.CycleReason
	out.NextCooldowns = h1Res.NextCooldowns
	for k, v := range h1Res.ReasonCounts {
		out.ReasonCounts[k] = v
	}
	for _, sup := range h1Res.Suppressions {
		out.Suppressions = append(out.Suppressions, RouteSuppression{
			BucketID:  e.BucketID(),
			Symbol:    sup.Symbol,
			Direction: sup.Direction,
			Reason:    sup.Reason,
			Detail:    sup.Detail,
		})
	}

	revertCooldown := func(sym, dir string) {
		cdKey := P47CooldownKey(sym, dir)
		if prev, hadPrev := h1Cooldowns[cdKey]; hadPrev {
			out.NextCooldowns[cdKey] = prev
		} else {
			delete(out.NextCooldowns, cdKey)
		}
	}
	suppressCandidate := func(sym, dir, reason, detail string) {
		revertCooldown(sym, dir)
		out.Suppressions = append(out.Suppressions, RouteSuppression{
			BucketID:  e.BucketID(),
			Symbol:    sym,
			Direction: dir,
			Reason:    reason,
			Detail:    detail,
		})
		out.ReasonCounts[reason]++
	}

	for _, c := range h1Res.Candidates {
		// Enforce 100% gate parity with finalizeMultiRouteCandidates / G-S4
		// (15% stop-width ceiling and $5M short OI floor).
		if !in.DeferATR || c.StopDistance > 0 {
			if c.EntryRefPrice <= 0 || c.StopDistance <= 0 || (c.StopDistance/c.EntryRefPrice) > RouteMaxStopWidthRatio {
				suppressCandidate(c.Symbol, c.Direction, ReasonRouteStopWidthExceeded,
					fmt.Sprintf("stop_pct=%.2f%% > %.1f%% ceiling", (c.StopDistance/math.Max(c.EntryRefPrice, 1e-12))*100, RouteMaxStopWidthRatio*100))
				continue
			}
		}
		if c.Direction == "short" {
			oiPtr := oiValBySym[c.Symbol]
			if (oiPtr != nil && *oiPtr < RouteMinShortOIValueUSD) || (!in.DeferATR && oiPtr == nil) {
				gotOI := 0.0
				if oiPtr != nil {
					gotOI = *oiPtr
				}
				suppressCandidate(c.Symbol, c.Direction, ReasonRouteOIMissingOrLow,
					fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", gotOI, oiPtr != nil, RouteMinShortOIValueUSD))
				continue
			}
		}

		features := []RouteFeatureKV{
			{Key: "top_ls_position", Value: c.TopLSPosition, Display: fmt.Sprintf("%.4f", c.TopLSPosition)},
			{Key: "global_ls_account", Value: c.GlobalLSAccount, Display: fmt.Sprintf("%.4f", c.GlobalLSAccount)},
			{Key: "ls_divergence", Value: c.LSDivergence, Display: fmt.Sprintf("%+.4f", c.LSDivergence)},
			{Key: "funding_rate", Value: c.FundingRate, Display: fmt.Sprintf("%.6f", c.FundingRate), Unit: "per_8h"},
			{Key: "net_flow_4h_quote", Value: c.NetFlow4hQuote, Display: fmt.Sprintf("%+.2f", c.NetFlow4hQuote), Unit: "USDT"},
			{Key: "net_flow_buckets_4h", Value: float64(c.NetFlowBuckets), Display: fmt.Sprintf("%d/48", c.NetFlowBuckets)},
			{Key: "quote_volume_24h", Value: c.QuoteVolume24h, Display: fmt.Sprintf("%.2fM", c.QuoteVolume24h/1e6), Unit: "USDT"},
		}
		out.Signals = append(out.Signals, RouteSignal{
			BucketID:               e.BucketID(),
			RuleHash:               e.RuleHash(),
			IsUnvalidatedCandidate: false,
			TriggerTime:            evalTime,
			EvalHour:               evalHour,
			SnapshotAt:             c.SnapshotAt,
			Symbol:                 c.Symbol,
			Direction:              c.Direction,
			EntryRefPrice:          c.EntryRefPrice,
			MarkPrice:              markBySym[c.Symbol],
			ATR14_1h:               c.ATR14_1h,
			StopDistance:           c.StopDistance,
			StopLoss:               c.StopLoss,
			QuoteVolume24h:         c.QuoteVolume24h,
			OpenInterestValueUSD:   oiValBySym[c.Symbol],
			FundingRate:            c.FundingRate,
			FundingKnown:           true,
			ExitMode:               store.RouteExitModeP47TimeSL,
			TimeExitHours:          store.DefaultRouteTimeExitHours,
			MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()),
			VetoMode:               store.RouteVetoModePureVeto,
			Features:               features,
		})
	}

	if out.CycleSuppressed {
		out.Telemetry = BucketCoverageTelemetry{
			BucketID:       e.BucketID(),
			RuleHash:       e.RuleHash(),
			EvalHour:       evalHour,
			ConservationOK: true,
			ReasonCounts:   out.ReasonCounts,
		}
		return out
	}

	out.Telemetry = FinalizeBucketCoverageTelemetry(
		e.BucketID(), e.RuleHash(), evalHour,
		universeTotal, eligibleN, dataReadyN,
		targetEligibleN, targetReadyN,
		out.Signals, out.ReasonCounts,
	)
	return out
}
