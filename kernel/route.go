package kernel

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"nofx/logger"
	"nofx/market"
	"nofx/store"
	"sort"
	"strings"
	"time"
)

// ============================================================================
// Multi-Route Architecture: Uniform RouteSignal & Pure BucketEvaluator Contract
// (MULTI-ROUTE-DESIGN.md §4.3, §5.1, §7.4, §7.5)
//
// All bucket evaluators operate as pure, deterministic, zero-lookahead
// functions over collected market_snapshots, Binance flow_stats_snapshots, and
// completed 1h klines. Every route ships 100% default-off.
// ============================================================================

const (
	RouteFlowBucketSeconds          int64   = 300 // 5m flow_stats_snapshots bucket width [ts, ts+300s)
	RouteMaxSnapshotStaleness               = 10 * time.Minute
	RouteMaxHistSnapshotStaleness           = 15 * time.Minute
	RouteMaxFlowOIFallbackStaleness         = 25 * time.Minute // 15m K=3 shard cadence + 5m bucket-open width + 5m openInterestHist publication lag
	RouteMaxLSStaleness                     = 2 * time.Hour
	RouteCooldownDuration                   = 12 * time.Hour
	RoutePostStopCooldownDuration           = 6 * time.Hour
	RouteOnHourWindow                       = 10 * time.Minute
	RouteStopATRMultiple            float64 = 2.0
	RouteMaxStopWidthRatio          float64 = 0.15 // §4.3 #4 & §5.2 G-S4: 2.0*ATR14(1h)/entry <= 15.0%
	RouteMinLongMaturity1hBars      int     = 60   // §4.3 #3: >= 60 completed 1h bars (2.5d, covers ATR56)
	RouteMinShortMaturity1hBars     int     = 168  // §4.3 #3: >= 168 completed 1h bars (7.0d)
	RouteMinShortOIValueUSD         float64 = 5_000_000.0
	RouteExtremeLongFundingMax      float64 = 0.0005  // §5.2 G-S2: reject open_long if funding >= +0.0005
	RouteExtremeShortFundingMin     float64 = -0.0005 // §4.3 #2 & §5.2 G-S2: reject open_short if funding <= -0.0005
	RouteMaxShortBackwardation      float64 = -0.0030 // §4.3 #2: reject short if (mark - last)/mark <= -30 bps
	RouteBreadthStormThresholdPct   float64 = 10.0    // §7.1 #2: >= 10% of data_ready symbols firing same dir
	RouteGlobalCoverageMinPct       float64 = 90.0    // §7.4: global_data_ready_pct alert threshold
	RouteTargetCoverageMinPct       float64 = 85.0    // §7.4: target_cohort_data_ready_pct alert threshold
)

// Common route suppression reason codes across bucket evaluators.
const (
	ReasonRouteNotOnHour            = "route_not_on_hour"
	ReasonRouteHourAlreadyEvaluated = "route_hour_already_evaluated"
	ReasonRouteExcludedCoin         = "route_excluded_coin"
	ReasonRouteInvalidPrice         = "route_invalid_price"
	ReasonRouteSnapshotStale        = "route_snapshot_stale"
	ReasonRouteLowQuoteVolume       = "route_low_quote_volume"
	ReasonRouteOIMissingOrLow       = "route_oi_missing_or_low"
	ReasonRouteFundingUnavailable   = "route_funding_unavailable"
	ReasonRouteShortSqueezeHazard   = "route_short_squeeze_hazard"
	ReasonRouteInsufficientMaturity = "route_insufficient_1h_maturity"
	ReasonRouteATRUnavailable       = "route_atr_unavailable"
	ReasonRouteHistPriceMissing     = "route_hist_price_missing"
	ReasonRouteContractOIMissing    = "route_contract_oi_missing"
	ReasonRouteLSMissingOrStale     = "route_ls_missing_or_stale"
	ReasonRouteFlowBucketShortage   = "route_flow_bucket_shortage"
	ReasonRouteRuleNotMatched       = "route_rule_not_matched"
	ReasonRouteCooldownActive       = "route_cooldown_active"
	ReasonRouteStopWidthExceeded    = "route_stop_width_exceeded"
	ReasonRouteInvalidStopGeometry  = "route_invalid_stop_geometry"
	ReasonRoutePromptCap            = "route_prompt_cap"
)

// RouteFeatureKV captures one deterministic key-value diagnostic feature on a
// fired RouteSignal for pure-veto prompt rendering and DB features_json storage (§5.1).
type RouteFeatureKV struct {
	Key     string  `json:"key"`
	Value   float64 `json:"value"`
	Display string  `json:"display,omitempty"`
	Unit    string  `json:"unit,omitempty"`
}

// RouteSignal is the uniform routed trade candidate contract (§5.1), attached
// to CandidateCoin.Route and Decision.Route when multi-route execution is active,
// and persisted to bucket_shadow_signals by BucketShadowService.
type RouteSignal struct {
	// Identity & audit
	BucketID               string    `json:"bucket_id"`
	RuleHash               string    `json:"rule_hash"`
	IsUnvalidatedCandidate bool      `json:"is_unvalidated_candidate,omitempty"`
	CoBuckets              []string  `json:"co_buckets,omitempty"`
	TriggerTime            time.Time `json:"trigger_time"`
	EvalHour               time.Time `json:"eval_hour"`
	SnapshotAt             time.Time `json:"snapshot_at"`

	// Locked trade plan
	Symbol        string  `json:"symbol"`
	Direction     string  `json:"direction"` // "long" | "short"
	EntryRefPrice float64 `json:"entry_ref_price"`
	MarkPrice     float64 `json:"mark_price,omitempty"`
	ATR14_1h      float64 `json:"atr14_1h"`
	StopDistance  float64 `json:"stop_distance"` // 1R = 2.0 * ATR14(1h) (or structural/ATR stop for TP1 bucket)
	StopLoss      float64 `json:"stop_loss"`
	TakeProfit    float64 `json:"take_profit,omitempty"`
	TargetR       float64 `json:"target_r,omitempty"`
	BTCRegime     string  `json:"btc_regime,omitempty"`

	// Universe & telemetry context
	QuoteVolume24h       float64  `json:"quote_volume_24h"`
	OpenInterestValueUSD *float64 `json:"open_interest_value_usd,omitempty"`
	FundingRate          float64  `json:"funding_rate"`
	FundingKnown         bool     `json:"funding_known,omitempty"`
	IsBreadthStorm       bool     `json:"is_breadth_storm,omitempty"`
	Pass1DataReadyN      int      `json:"pass1_data_ready_n,omitempty"`
	ShadowSignalID       int64    `json:"shadow_signal_id,omitempty"`

	// Per-route execution profile
	GovernanceMode       string  `json:"governance_mode,omitempty"` // "off" | "shadow" | "live_probation" | "live_full"
	ExitMode             string  `json:"exit_mode"`                 // "p47_time_sl"
	TimeExitHours        float64 `json:"time_exit_hours"`           // default 12.0
	MakerEntry           bool    `json:"maker_entry"`               // true = Post-Only GTX, no taker fallback
	VetoMode             string  `json:"veto_mode"`                 // "pure_veto" | "none"
	RiskPctOverride      float64 `json:"risk_pct_override,omitempty"`
	ExemptExtremeFunding bool    `json:"exempt_extreme_funding,omitempty"`

	// Explainability features (deterministic order)
	Features []RouteFeatureKV `json:"features,omitempty"`
}

// Clone returns a deep copy of RouteSignal.
func (r *RouteSignal) Clone() *RouteSignal {
	if r == nil {
		return nil
	}
	cp := *r
	if r.CoBuckets != nil {
		cp.CoBuckets = append([]string(nil), r.CoBuckets...)
	}
	if r.OpenInterestValueUSD != nil {
		v := *r.OpenInterestValueUSD
		cp.OpenInterestValueUSD = &v
	}
	if r.Features != nil {
		cp.Features = append([]RouteFeatureKV(nil), r.Features...)
	}
	return &cp
}

// RouteSnapshotPoint represents one historical or current market_snapshots row
// for a symbol. Pointer fields distinguish NULL ("not sampled") from 0.
type RouteSnapshotPoint struct {
	CapturedAt           time.Time
	LastPrice            float64
	MarkPrice            float64
	High24h              float64
	Low24h               float64
	Range24hKnown        bool
	PriceChange24hPct    float64
	QuoteVolume24h       float64
	FundingRate          float64
	FundingKnown         bool
	OpenInterestBase     *float64
	OpenInterestValueUSD *float64
}

// RouteFlowBucket represents one 5-minute Binance flow_stats_snapshots row
// covering the half-open interval [Ts, Ts + 300s).
type RouteFlowBucket struct {
	Ts                int64
	OpenInterest      *float64 // base contract units
	OpenInterestValue *float64 // USDT notional
	GlobalLSAccount   *float64
	TopLSPosition     *float64
	NetFlowQuote      *float64
}

// RouteSymbolInput carries all collected per-symbol inputs for pure offline or
// shadow/live bucket evaluation at EvalTime. Zero external I/O occurs inside
// any BucketEvaluator.
type RouteSymbolInput struct {
	Symbol               string
	SnapshotAt           time.Time
	LastPrice            float64
	MarkPrice            float64
	High24h              float64
	Low24h               float64
	Range24hKnown        bool
	PriceChange24hPct    float64
	QuoteVolume24h       float64
	FundingRate          float64
	FundingKnown         bool
	OpenInterestBase     *float64
	OpenInterestValueUSD *float64

	// Historical snapshots (e.g. covering [evalHour-6h15m, evalTime]) for 4h/6h
	// base-contract OI and 4h price displacement lookups.
	HistorySnapshots []RouteSnapshotPoint
	// Binance flow_stats_snapshots rows (e.g. covering [evalHour-6h15m, evalTime]).
	FlowBuckets []RouteFlowBucket

	// Completed 1h kline inputs. Callers normally supply Bars1h; synthetic unit
	// tests may optionally inject precomputed ATR14_1h / ATR56_1h / Completed1hBars.
	Bars1h          []market.KlineBar
	ATR14_1h        float64
	ATR56_1h        float64
	Completed1hBars int

	// Optional closed multi-timeframe & raw 1h kline inputs (for buckets such as
	// tp1_aligned_continuation requiring closed 4h BTC regime / HTF fractals,
	// closed 15m EMA20/ATR14 pullback corridors, and closed 1h TakerBuyQuote/QuoteVolume).
	Bars4h   []market.KlineBar
	Bars15m  []market.KlineBar
	Klines1h []market.Kline
}

// RouteSuppression records why a symbol (or cycle) did not emit a RouteSignal.
type RouteSuppression struct {
	BucketID  string
	Symbol    string
	Direction string
	Reason    string
	Detail    string
}

// BucketCoverageTelemetry captures §7.4 dual-denominator & target-cohort
// coverage honesty metrics and §7.5 conservation-law checks for one bucket
// at one UTC evaluation hour.
type BucketCoverageTelemetry struct {
	BucketID                 string         `json:"bucket_id"`
	RuleHash                 string         `json:"rule_hash"`
	EvalHour                 time.Time      `json:"eval_hour"`
	UniverseTotal            int            `json:"universe_total"`
	EligibleN                int            `json:"eligible_n"`
	DataReadyN               int            `json:"data_ready_n"`
	GlobalDataReadyPct       float64        `json:"global_data_ready_pct"`
	TargetCohortEligibleN    int            `json:"target_cohort_eligible_n"`
	TargetCohortReadyN       int            `json:"target_cohort_ready_n"`
	TargetCohortDataReadyPct float64        `json:"target_cohort_data_ready_pct"`
	TriggeredN               int            `json:"triggered_n"`
	TriggeredLongN           int            `json:"triggered_long_n"`
	TriggeredShortN          int            `json:"triggered_short_n"`
	BreadthLongPct           float64        `json:"breadth_long_pct"`
	BreadthShortPct          float64        `json:"breadth_short_pct"`
	IsBreadthStorm           bool           `json:"is_breadth_storm"`
	CoverageCompromised      bool           `json:"coverage_compromised"`
	ConservationOK           bool           `json:"conservation_ok"`
	ReasonCounts             map[string]int `json:"reason_counts"`
}

// RouteEvalInput configures one pure evaluation pass of a BucketEvaluator.
type RouteEvalInput struct {
	EvalTime             time.Time
	EnforceHourlyCadence bool
	OnHourWindow         time.Duration
	LastEvaluatedHour    time.Time
	Symbols              []RouteSymbolInput
	ExcludedSymbols      map[string]bool
	Cooldowns            map[string]time.Time // keyed by P47CooldownKey(symbol, direction)
	DeferATR             bool                 // pre-kline-fetch screening pass when true
}

// RouteEvalOutput is the deterministic output of one BucketEvaluator pass.
type RouteEvalOutput struct {
	BucketID        string
	RuleHash        string
	EvalTime        time.Time
	EvaluatedHour   time.Time
	CycleSuppressed bool
	CycleReason     string
	Signals         []RouteSignal
	Suppressions    []RouteSuppression
	ReasonCounts    map[string]int
	NextCooldowns   map[string]time.Time
	Telemetry       BucketCoverageTelemetry
}

// BucketEvaluator is the uniform pure-function contract implemented by every
// signal bucket (B1, B2, B3, B5 per MULTI-ROUTE-DESIGN.md §5.1).
type BucketEvaluator interface {
	BucketID() string
	RuleHash() string
	IsUnvalidatedCandidate() bool
	Evaluate(in RouteEvalInput) RouteEvalOutput
}

// FrozenRuleHash returns sha256(canonicalSpec)[:12] for pre-registration &
// audit attribution (§1.2).
func FrozenRuleHash(canonicalSpec string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(canonicalSpec)))
	return hex.EncodeToString(sum[:])[:12]
}

func roundPct(num, den int) float64 {
	if den <= 0 {
		return 0
	}
	return math.Round((100.0*float64(num)/float64(den))*100) / 100
}

// ComputeCompleted1hATRs computes ATR14(1h), ATR56(1h), and the count of
// strictly completed 1h bars ending at or before evalHour (`Time + 3600_000 <= evalHourMs`).
// Forming bars (`Time >= evalHourMs`) are excluded unconditionally so poison
// top-of-hour bars can never leak into ATR or maturity checks (§5.1, §7.5 #4).
func ComputeCompleted1hATRs(bars []market.KlineBar, evalHour time.Time) (atr14, atr56 float64, completedCount int, ok14, ok56 bool) {
	if len(bars) == 0 {
		return 0, 0, 0, false, false
	}
	hasTimestamps := false
	for i := range bars {
		if bars[i].Time > 0 {
			hasTimestamps = true
			break
		}
	}

	var completed []market.KlineBar
	if hasTimestamps && !evalHour.IsZero() {
		cutoffMs := evalHour.UTC().Truncate(time.Hour).UnixMilli()
		const hourMs int64 = 3600 * 1000
		completed = make([]market.KlineBar, 0, len(bars))
		for _, b := range bars {
			if b.Time > 0 && b.Time+hourMs <= cutoffMs {
				completed = append(completed, b)
			}
		}
		sort.SliceStable(completed, func(i, j int) bool {
			return completed[i].Time < completed[j].Time
		})
		// Deduplicate identical bar OpenTime timestamps if present.
		if len(completed) > 1 {
			dedup := completed[:1]
			for i := 1; i < len(completed); i++ {
				if completed[i].Time != dedup[len(dedup)-1].Time {
					dedup = append(dedup, completed[i])
				} else {
					dedup[len(dedup)-1] = completed[i]
				}
			}
			completed = dedup
		}
	} else {
		if len(bars) < 2 {
			return 0, 0, 0, false, false
		}
		completed = bars[:len(bars)-1]
	}

	completedCount = len(completed)
	if completedCount < 2 {
		return 0, 0, completedCount, false, false
	}

	trs := make([]float64, 0, completedCount-1)
	for i := 1; i < completedCount; i++ {
		cur, prev := completed[i], completed[i-1]
		if cur.High <= 0 || cur.Low <= 0 || prev.Close <= 0 || cur.High < cur.Low {
			return 0, 0, completedCount, false, false
		}
		tr1 := cur.High - cur.Low
		tr2 := math.Abs(cur.High - prev.Close)
		tr3 := math.Abs(cur.Low - prev.Close)
		trs = append(trs, math.Max(tr1, math.Max(tr2, tr3)))
	}

	if len(trs) >= 14 {
		sum14 := 0.0
		for _, v := range trs[len(trs)-14:] {
			sum14 += v
		}
		cand14 := sum14 / 14.0
		if cand14 > 0 && !math.IsNaN(cand14) && !math.IsInf(cand14, 0) {
			atr14 = cand14
			ok14 = true
		}
	}
	if len(trs) >= 56 {
		sum56 := 0.0
		for _, v := range trs[len(trs)-56:] {
			sum56 += v
		}
		cand56 := sum56 / 56.0
		if cand56 > 0 && !math.IsNaN(cand56) && !math.IsInf(cand56, 0) {
			atr56 = cand56
			ok56 = true
		}
	}
	return atr14, atr56, completedCount, ok14, ok56
}

// ResolveSymbol1hMetrics derives ATR14(1h), ATR56(1h), and completed 1h bar
// count from Bars1h (falling back to explicitly injected synthetic test fields
// when Bars1h is empty).
func ResolveSymbol1hMetrics(symIn RouteSymbolInput, evalHour time.Time) (atr14, atr56 float64, completedBars int, ok14, ok56 bool) {
	if len(symIn.Bars1h) > 0 {
		atr14, atr56, completedBars, ok14, ok56 = ComputeCompleted1hATRs(symIn.Bars1h, evalHour)
	}
	if !ok14 && symIn.ATR14_1h > 0 && !math.IsNaN(symIn.ATR14_1h) && !math.IsInf(symIn.ATR14_1h, 0) {
		atr14 = symIn.ATR14_1h
		ok14 = true
	}
	if !ok56 && symIn.ATR56_1h > 0 && !math.IsNaN(symIn.ATR56_1h) && !math.IsInf(symIn.ATR56_1h, 0) {
		atr56 = symIn.ATR56_1h
		ok56 = true
	}
	if symIn.Completed1hBars > completedBars {
		completedBars = symIn.Completed1hBars
	}
	return atr14, atr56, completedBars, ok14, ok56
}

// ExtractClosedNetFlowWindow sums NetFlowQuote across distinct strictly CLOSED
// 5m buckets in [evalHourUnix - windowSec, evalHourUnix), i.e.:
//
//	evalHourUnix - windowSec <= b.Ts && b.Ts + 300 <= evalHourUnix
//
// Timestamps are sorted ascending before summation for bit-identical IEEE-754
// determinism (§5.1, §7.5 #4).
func ExtractClosedNetFlowWindow(buckets []RouteFlowBucket, evalHourUnix int64, windowSec int64) (sum float64, count int) {
	if len(buckets) == 0 || windowSec <= 0 {
		return 0, 0
	}
	winStart := evalHourUnix - windowSec
	byTs := make(map[int64]float64, int(windowSec/RouteFlowBucketSeconds)+2)
	for i := range buckets {
		b := &buckets[i]
		if b.NetFlowQuote == nil || math.IsNaN(*b.NetFlowQuote) || math.IsInf(*b.NetFlowQuote, 0) {
			continue
		}
		if b.Ts >= winStart && b.Ts+RouteFlowBucketSeconds <= evalHourUnix {
			byTs[b.Ts] = *b.NetFlowQuote
		}
	}
	if len(byTs) == 0 {
		return 0, 0
	}
	keys := make([]int64, 0, len(byTs))
	for ts := range byTs {
		keys = append(keys, ts)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, ts := range keys {
		sum += byTs[ts]
	}
	return sum, len(keys)
}

// ExtractClosedLSAsOf finds the newest strictly closed 5m Binance flow bucket
// (`b.Ts + 300 <= evalHourUnix` and `evalHourUnix - b.Ts <= maxStaleSec`)
// carrying non-nil, finite GlobalLSAccount and TopLSPosition values.
func ExtractClosedLSAsOf(buckets []RouteFlowBucket, evalHourUnix int64, maxStaleSec int64) (globalLS, topLSPos float64, ts int64, ok bool) {
	if len(buckets) == 0 {
		return 0, 0, 0, false
	}
	var best *RouteFlowBucket
	for i := range buckets {
		b := &buckets[i]
		if b.Ts+RouteFlowBucketSeconds > evalHourUnix || evalHourUnix-b.Ts > maxStaleSec {
			continue
		}
		if b.GlobalLSAccount == nil || b.TopLSPosition == nil {
			continue
		}
		g, t := *b.GlobalLSAccount, *b.TopLSPosition
		if math.IsNaN(g) || math.IsInf(g, 0) || math.IsNaN(t) || math.IsInf(t, 0) || g <= 0 || t <= 0 {
			continue
		}
		if best == nil || b.Ts >= best.Ts {
			best = b
		}
	}
	if best == nil {
		return 0, 0, 0, false
	}
	return *best.GlobalLSAccount, *best.TopLSPosition, best.Ts, true
}

// ResolveSnapshotAsOf returns the newest snapshot for symIn with
// `CapturedAt <= targetTime`, `CapturedAt <= evalTime`, and
// `targetTime - CapturedAt <= maxStale`, requiring positive LastPrice.
func ResolveSnapshotAsOf(symIn RouteSymbolInput, targetTime, evalTime time.Time, maxStale time.Duration) (RouteSnapshotPoint, bool) {
	var best RouteSnapshotPoint
	hasBest := false

	consider := func(pt RouteSnapshotPoint) {
		if pt.CapturedAt.IsZero() || pt.CapturedAt.After(targetTime) || pt.CapturedAt.After(evalTime) {
			return
		}
		if targetTime.Sub(pt.CapturedAt) > maxStale {
			return
		}
		if pt.LastPrice <= 0 || math.IsNaN(pt.LastPrice) || math.IsInf(pt.LastPrice, 0) {
			return
		}
		if !hasBest || !pt.CapturedAt.Before(best.CapturedAt) {
			best = pt
			hasBest = true
		}
	}

	if !symIn.SnapshotAt.IsZero() {
		consider(RouteSnapshotPoint{
			CapturedAt:           symIn.SnapshotAt,
			LastPrice:            symIn.LastPrice,
			MarkPrice:            symIn.MarkPrice,
			High24h:              symIn.High24h,
			Low24h:               symIn.Low24h,
			Range24hKnown:        symIn.Range24hKnown,
			PriceChange24hPct:    symIn.PriceChange24hPct,
			QuoteVolume24h:       symIn.QuoteVolume24h,
			FundingRate:          symIn.FundingRate,
			FundingKnown:         symIn.FundingKnown,
			OpenInterestBase:     symIn.OpenInterestBase,
			OpenInterestValueUSD: symIn.OpenInterestValueUSD,
		})
	}
	for i := range symIn.HistorySnapshots {
		consider(symIn.HistorySnapshots[i])
	}
	return best, hasBest
}

// ExtractDualTableContractOIAsOf resolves base-unit contract open interest at
// targetTime using the mandatory dual-table lookup (§7.4, P47-H45-EVAL.md:309):
//  1. market_snapshots.open_interest (base units; fallback deflated open_interest_value/price
//     only when base open_interest is absent on historical pre-cutover rows);
//  2. flow_stats_snapshots.open_interest across closed 5m buckets (`b.Ts + 300 <= evalHourUnix`).
func ExtractDualTableContractOIAsOf(symIn RouteSymbolInput, targetTime, evalTime, evalHour time.Time, maxStale time.Duration) (oiBase float64, source string, ok bool) {
	if snap, hasSnap := ResolveSnapshotAsOf(symIn, targetTime, evalTime, maxStale); hasSnap {
		if snap.OpenInterestBase != nil && *snap.OpenInterestBase > 0 && !math.IsNaN(*snap.OpenInterestBase) && !math.IsInf(*snap.OpenInterestBase, 0) {
			return *snap.OpenInterestBase, "market_snapshots.open_interest", true
		}
		if snap.OpenInterestValueUSD != nil && *snap.OpenInterestValueUSD > 0 && !math.IsNaN(*snap.OpenInterestValueUSD) && !math.IsInf(*snap.OpenInterestValueUSD, 0) {
			refP := snap.LastPrice
			if snap.MarkPrice > 0 && !math.IsNaN(snap.MarkPrice) && !math.IsInf(snap.MarkPrice, 0) {
				refP = snap.MarkPrice
			}
			if refP > 0 {
				return *snap.OpenInterestValueUSD / refP, "market_snapshots.deflated_oi_value", true
			}
		}
	}

	targetUnix := targetTime.UTC().Unix()
	evalHourUnix := evalHour.UTC().Unix()
	anchorUnix := targetUnix
	if anchorUnix > evalHourUnix {
		anchorUnix = evalHourUnix
	}
	flowMaxStale := maxStale
	if RouteMaxFlowOIFallbackStaleness > flowMaxStale {
		flowMaxStale = RouteMaxFlowOIFallbackStaleness
	}
	flowMaxStaleSec := int64(flowMaxStale.Seconds())
	var best *RouteFlowBucket
	for i := range symIn.FlowBuckets {
		b := &symIn.FlowBuckets[i]
		if b.Ts > anchorUnix || b.Ts+RouteFlowBucketSeconds > evalHourUnix || anchorUnix-b.Ts > flowMaxStaleSec {
			continue
		}
		if b.OpenInterest == nil || *b.OpenInterest <= 0 || math.IsNaN(*b.OpenInterest) || math.IsInf(*b.OpenInterest, 0) {
			continue
		}
		if best == nil || b.Ts >= best.Ts {
			best = b
		}
	}
	if best != nil {
		return *best.OpenInterest, "flow_stats_snapshots.open_interest", true
	}
	return 0, "", false
}

// ExtractDualTableOIValueUSD resolves current USD open-interest notional at
// evalTime via market_snapshots -> closed flow_stats_snapshots fallback.
// Missing OI returns ok=false (never fabricated; fail-closed for shorts per §4.3 #1).
func ExtractDualTableOIValueUSD(symIn RouteSymbolInput, curSnap RouteSnapshotPoint, evalHour time.Time, maxStale time.Duration) (float64, bool) {
	refPrice := curSnap.LastPrice
	if curSnap.MarkPrice > 0 && !math.IsNaN(curSnap.MarkPrice) && !math.IsInf(curSnap.MarkPrice, 0) {
		refPrice = curSnap.MarkPrice
	}
	if curSnap.OpenInterestValueUSD != nil && *curSnap.OpenInterestValueUSD > 0 && !math.IsNaN(*curSnap.OpenInterestValueUSD) && !math.IsInf(*curSnap.OpenInterestValueUSD, 0) {
		return *curSnap.OpenInterestValueUSD, true
	}
	if curSnap.OpenInterestBase != nil && *curSnap.OpenInterestBase > 0 && refPrice > 0 && !math.IsNaN(*curSnap.OpenInterestBase) {
		return (*curSnap.OpenInterestBase) * refPrice, true
	}

	evalHourUnix := evalHour.UTC().Unix()
	flowMaxStale := maxStale
	if RouteMaxFlowOIFallbackStaleness > flowMaxStale {
		flowMaxStale = RouteMaxFlowOIFallbackStaleness
	}
	flowMaxStaleSec := int64(flowMaxStale.Seconds())
	var bestVal float64
	var bestTs int64 = -1
	for i := range symIn.FlowBuckets {
		b := &symIn.FlowBuckets[i]
		if b.Ts+RouteFlowBucketSeconds > evalHourUnix || evalHourUnix-b.Ts > flowMaxStaleSec {
			continue
		}
		var v float64
		if b.OpenInterestValue != nil && *b.OpenInterestValue > 0 && !math.IsNaN(*b.OpenInterestValue) {
			v = *b.OpenInterestValue
		} else if b.OpenInterest != nil && *b.OpenInterest > 0 && refPrice > 0 && !math.IsNaN(*b.OpenInterest) {
			v = (*b.OpenInterest) * refPrice
		}
		if v > 0 && b.Ts >= bestTs {
			bestTs = b.Ts
			bestVal = v
		}
	}
	if bestTs >= 0 && bestVal > 0 {
		return bestVal, true
	}
	return 0, false
}

// CheckShortSqueezeBan enforces §4.3 #2: hard-reject SHORT whenever
// `funding_rate <= -0.0005` OR instant mark-last backwardation
// `(mark_price - last_price) / mark_price <= -0.0030` (-30 bps).
func CheckShortSqueezeBan(curSnap RouteSnapshotPoint) (blocked bool, detail string) {
	if curSnap.FundingRate <= RouteExtremeShortFundingMin {
		return true, fmt.Sprintf("funding_rate=%.6f <= %.6f (negative-funding squeeze ban)", curSnap.FundingRate, RouteExtremeShortFundingMin)
	}
	if curSnap.MarkPrice > 0 && curSnap.LastPrice > 0 && !math.IsNaN(curSnap.MarkPrice) {
		basis := (curSnap.MarkPrice - curSnap.LastPrice) / curSnap.MarkPrice
		if basis <= RouteMaxShortBackwardation {
			return true, fmt.Sprintf("mark_last_basis=%.6f <= %.6f (perp backwardation squeeze ban)", basis, RouteMaxShortBackwardation)
		}
	}
	return false, ""
}

// FinalizeBucketCoverageTelemetry computes §7.4 coverage percentages, §7.1 #2
// breadth-storm flags, and §7.5 #3 conservation-law verification.
func FinalizeBucketCoverageTelemetry(
	bucketID, ruleHash string,
	evalHour time.Time,
	universeTotal, eligibleN, dataReadyN int,
	targetEligibleN, targetReadyN int,
	signals []RouteSignal,
	reasonCounts map[string]int,
) BucketCoverageTelemetry {
	longN, shortN := 0, 0
	for i := range signals {
		if signals[i].Direction == "short" {
			shortN++
		} else {
			longN++
		}
	}

	globalPct := 100.0
	if eligibleN > 0 {
		globalPct = roundPct(dataReadyN, eligibleN)
	} else if universeTotal > 0 {
		globalPct = 0.0
	}
	targetPct := 100.0
	if targetEligibleN > 0 {
		targetPct = roundPct(targetReadyN, targetEligibleN)
	}

	breadthLong := roundPct(longN, dataReadyN)
	breadthShort := roundPct(shortN, dataReadyN)
	isStorm := dataReadyN > 0 && (breadthLong >= RouteBreadthStormThresholdPct || breadthShort >= RouteBreadthStormThresholdPct)
	if isStorm {
		for i := range signals {
			if (signals[i].Direction == "long" && breadthLong >= RouteBreadthStormThresholdPct) ||
				(signals[i].Direction == "short" && breadthShort >= RouteBreadthStormThresholdPct) {
				signals[i].IsBreadthStorm = true
			}
		}
	}

	compromised := (universeTotal > 0 && eligibleN == 0) ||
		(eligibleN > 0 && globalPct < RouteGlobalCoverageMinPct) ||
		(targetEligibleN > 0 && targetPct < RouteTargetCoverageMinPct)

	sumReasons := 0
	for _, cnt := range reasonCounts {
		sumReasons += cnt
	}
	conservationOK := universeTotal == (len(signals) + sumReasons)
	if !conservationOK {
		logger.Errorf("[CRITICAL][TELEMETRY-PARADOX] bucket=%s hour=%s conservation mismatch: universe_total=%d != triggered_n=%d + sum(reason_counts)=%d",
			bucketID, evalHour.UTC().Format(time.RFC3339), universeTotal, len(signals), sumReasons)
	}

	cpCounts := make(map[string]int, len(reasonCounts))
	for k, v := range reasonCounts {
		cpCounts[k] = v
	}

	return BucketCoverageTelemetry{
		BucketID:                 bucketID,
		RuleHash:                 ruleHash,
		EvalHour:                 evalHour.UTC(),
		UniverseTotal:            universeTotal,
		EligibleN:                eligibleN,
		DataReadyN:               dataReadyN,
		GlobalDataReadyPct:       globalPct,
		TargetCohortEligibleN:    targetEligibleN,
		TargetCohortReadyN:       targetReadyN,
		TargetCohortDataReadyPct: targetPct,
		TriggeredN:               len(signals),
		TriggeredLongN:           longN,
		TriggeredShortN:          shortN,
		BreadthLongPct:           breadthLong,
		BreadthShortPct:          breadthShort,
		IsBreadthStorm:           isStorm,
		CoverageCompromised:      compromised,
		ConservationOK:           conservationOK,
		ReasonCounts:             cpCounts,
	}
}

// DefaultBucketEvaluators returns the registered pure bucket evaluators
// (B1=p47_h1, B3=b3_overhang_short, B2=p47_h5, B5=b5_oi_flush, plus shadow
// candidates tp1_aligned_continuation, amp_momentum, pos_retest_momentum, and
// amp_structure_momentum). All ship 100% default-off.
func DefaultBucketEvaluators() []BucketEvaluator {
	return []BucketEvaluator{
		NewB1H1Evaluator(),
		NewB3OverhangShortEvaluator(),
		NewB2H5Evaluator(),
		NewB5OIFlushEvaluator(),
		NewTP1AlignedContinuationEvaluator(),
		NewAmpMomentumEvaluator(),
		NewPosRetestMomentumEvaluator(),
		NewAmpStructureMomentumEvaluator(),
	}
}

// LookupBucketEvaluator resolves a canonical BucketEvaluator by bucket_id.
func LookupBucketEvaluator(bucketID string) (BucketEvaluator, bool) {
	norm := strings.ToLower(strings.TrimSpace(bucketID))
	for _, ev := range DefaultBucketEvaluators() {
		if ev.BucketID() == norm {
			return ev, true
		}
	}
	return nil, false
}

// ApplyBucketConfigToSignal populates execution-profile fields on a RouteSignal
// from the bucket's StrategyConfig settings and risk controls.
func ApplyBucketConfigToSignal(sig *RouteSignal, bcfg store.RouteBucketConfig, rc store.RiskControlConfig) {
	if sig == nil {
		return
	}
	mode := bcfg.EffectiveMode()
	sig.GovernanceMode = mode
	sig.ExitMode = store.DefaultBucketExitMode(sig.BucketID)
	sig.TimeExitHours = bcfg.EffectiveTimeExitHoursForBucket(sig.BucketID)
	sig.MakerEntry = bcfg.EffectiveMakerEntry(sig.BucketID)
	sig.VetoMode = bcfg.EffectiveVetoMode()

	switch mode {
	case store.RouteModeLiveProbation:
		prob := rc.RouteProbationRiskPct
		if prob <= 0 {
			prob = store.DefaultRouteProbationRiskPct
		}
		sig.RiskPctOverride = prob
	case store.RouteModeLiveFull:
		full := rc.MaxRiskPerTradePct
		if full <= 0 {
			full = store.DefaultRouteFullRiskPct
		}
		sig.RiskPctOverride = full
	}
}
