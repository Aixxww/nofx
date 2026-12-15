package kernel

import (
	"encoding/json"
	"fmt"
	"math"
	"nofx/logger"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"sort"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// P47 Deliverable 1: H1 Microstructure Crowding Selector (1h Timeframe)
//
// Pre-registered rules (locked 2026-12-10, see P47-PREREGISTRATION.md &
// p47_screen.py):
//   - Cadence: hourly, on the hour (UTC).
//   - Universe: 24h quote volume >= $10M.
//   - Entry reference price: latest snapshot last_price (staleness <= 10m).
//   - LS values: latest Binance flow_stats_snapshots row as-of evaluation time
//     carrying both top_ls_position and global_ls_account, staleness <= 2h.
//   - 4h net flow: sum(net_flow_quote over (t-4h, t]), requiring >= 36 of 48
//     5-minute buckets present.
//   - LONG trigger:  top_ls_position - global_ls_account >= +0.30
//                    AND funding_rate <= 0
//                    AND net_flow_4h > 0.
//   - SHORT trigger: global_ls_account - top_ls_position >= +0.30
//                    AND funding_rate >= +0.0002
//                    AND net_flow_4h < 0.
//   - Dedup / cooldown: per (symbol, direction), 12h non-overlap.
//   - Stop distance: 2.0 * ATR14(1h) from completed 1h bars (R = stop distance).
//   - Ordering: first-come-first-served (FCFS) by trigger time — never ranked
//     by divergence magnitude or any unvalidated score.
// ============================================================================

const (
	P47H1MinQuoteVolumeUSD    = 10_000_000.0
	P47H1LSDivergenceMin      = 0.30
	P47H1LongFundingMax       = 0.0
	P47H1ShortFundingMin      = 0.0002
	P47H1NetFlowWindow        = 4 * time.Hour
	P47H1MinNetFlowBuckets    = 36
	P47H1MaxLSStaleness       = 2 * time.Hour
	P47H1MaxSnapshotStaleness = 10 * time.Minute
	P47H1CooldownDuration     = 12 * time.Hour
	P47H1StopATRMultiple      = 2.0
	P47H1ATRPeriod            = 14
	P47H1OnHourWindow         = 10 * time.Minute
	P47VetoFixedConfidence    = 85
)

// P47 H1 suppression and drop reason codes (mirroring P46 drop-reason style).
const (
	ReasonP47H1NotOnHour            = "p47_h1_not_on_hour"
	ReasonP47H1HourAlreadyEvaluated = "p47_h1_hour_already_evaluated"
	ReasonP47H1ExcludedCoin         = "p47_h1_excluded_coin"
	ReasonP47H1InvalidPrice         = "p47_h1_invalid_price"
	ReasonP47H1SnapshotStale        = "p47_h1_snapshot_stale"
	ReasonP47H1LowQuoteVolume       = "p47_h1_low_quote_volume"
	ReasonP47H1FundingUnavailable   = "p47_h1_funding_unavailable"
	ReasonP47H1LSMissingOrStale     = "p47_h1_ls_missing_or_stale"
	ReasonP47H1NoLSFundingSignal    = "p47_h1_no_ls_funding_signal"
	ReasonP47H1BucketShortage       = "p47_h1_bucket_shortage"
	ReasonP47H1NetFlowMismatch      = "p47_h1_netflow_mismatch"
	ReasonP47H1CooldownActive       = "p47_h1_cooldown_active"
	ReasonP47H1ATRUnavailable       = "p47_h1_atr_unavailable"
	ReasonP47H1InvalidStopGeometry  = "p47_h1_invalid_stop_geometry"
	ReasonP47H1PromptCap            = "p47_h1_prompt_cap"
)

// P47H1FlowBucket is one 5-minute Binance flow-statistics bucket injected into
// the pure H1 selector. Pointer fields preserve nil ("not reported") vs zero.
type P47H1FlowBucket struct {
	Ts              int64
	GlobalLSAccount *float64
	TopLSPosition   *float64
	NetFlowQuote    *float64
}

// P47H1SymbolInput holds all injected per-symbol data for pure offline H1
// evaluation at EvalTime.
type P47H1SymbolInput struct {
	Symbol       string
	SnapshotAt   time.Time
	LastPrice    float64
	QuoteVolume  float64
	FundingRate  float64
	FundingKnown bool
	FlowBuckets  []P47H1FlowBucket
	// Callers may inject ATR14_1h > 0 directly or supply Bars1h so the pure
	// selector derives completed-bar ATR14(1h) itself.
	ATR14_1h float64
	Bars1h   []market.KlineBar
}

// P47H1Candidate carries one fired H1 microstructure crowding signal and all
// feature values that triggered it.
type P47H1Candidate struct {
	Symbol          string    `json:"symbol"`
	Direction       string    `json:"direction"` // "long" | "short"
	EntryRefPrice   float64   `json:"entry_ref_price"`
	ATR14_1h        float64   `json:"atr14_1h"`
	StopDistance    float64   `json:"stop_distance"` // 1R = 2.0 * ATR14(1h)
	StopLoss        float64   `json:"stop_loss"`
	TriggerTime     time.Time `json:"trigger_time"`
	SnapshotAt      time.Time `json:"snapshot_at"`
	QuoteVolume24h  float64   `json:"quote_volume_24h"`
	FundingRate     float64   `json:"funding_rate"`
	TopLSPosition   float64   `json:"top_ls_position"`
	GlobalLSAccount float64   `json:"global_ls_account"`
	LSDivergence    float64   `json:"ls_divergence"` // top - global (signed)
	LSTimestamp     int64     `json:"ls_timestamp"`
	NetFlow4hQuote  float64   `json:"net_flow_4h_quote"`
	NetFlowBuckets  int       `json:"net_flow_buckets"`
}

// P47H1Suppression records why a symbol (or evaluation cycle) did not trigger.
type P47H1Suppression struct {
	Symbol    string
	Direction string // optional: populated once directional stage is reached
	Reason    string
	Detail    string
}

// P47H1EvalInput configures one pure H1 evaluation pass.
type P47H1EvalInput struct {
	EvalTime             time.Time
	EnforceHourlyCadence bool
	OnHourWindow         time.Duration      // 0 => P47H1OnHourWindow (10m)
	LastEvaluatedHour    time.Time          // UTC hour truncated; prevents duplicate runs within the same hour
	Symbols              []P47H1SymbolInput // evaluated in FCFS order
	ExcludedSymbols      map[string]bool    // normalized symbols excluded by strategy config
	Cooldowns            map[string]time.Time
	// RequireATR=true (default when !DeferATR) requires completed-1h ATR14 > 0
	// inside EvaluateP47H1. DeferATR=true allows pre-kline-fetch DB screening
	// so 1h klines only need to be fetched for surviving triggers.
	DeferATR bool
}

// P47H1EvalOutput is the deterministic output of EvaluateP47H1.
type P47H1EvalOutput struct {
	EvalTime          time.Time
	EvaluatedHour     time.Time
	CycleSuppressed   bool
	CycleReason       string
	Candidates        []P47H1Candidate
	Suppressions      []P47H1Suppression
	ReasonCounts      map[string]int
	NextCooldowns     map[string]time.Time
}

// P47CooldownKey returns the canonical "(symbol, direction)" cooldown key.
func P47CooldownKey(symbol, direction string) string {
	return market.Normalize(strings.TrimSpace(symbol)) + "|" + strings.ToLower(strings.TrimSpace(direction))
}

// IsOnUTCHourWindow reports whether t falls within [HH:00:00, HH:00:00 + window) UTC.
func IsOnUTCHourWindow(t time.Time, window time.Duration) bool {
	if t.IsZero() {
		return false
	}
	if window <= 0 {
		window = P47H1OnHourWindow
	}
	u := t.UTC()
	hourStart := u.Truncate(time.Hour)
	elapsed := u.Sub(hourStart)
	return elapsed >= 0 && elapsed < window
}

// ComputeCompleted1hATR14 computes ATR14(1h) strictly from completed 1h bars
// as-of evalTime, matching the pre-registered offline screen (p47_screen.py:105-113):
//   - When bars carry positive OpenTime timestamps (Time in Unix ms), only bars
//     with Time + 3600_000 <= evalTime.UnixMilli() are included.
//   - For synthetic bars without timestamps (Time == 0), the final forming bar
//     is stripped (bars[:len(bars)-1]).
//   - Requires >= 15 completed 1h bars (>= 14 True Range observations) and
//     returns the 14-bar simple mean of True Range over the most recent 14
//     completed transitions.
func ComputeCompleted1hATR14(bars []market.KlineBar, evalTime time.Time) (float64, bool) {
	if len(bars) < P47H1ATRPeriod+1 {
		return 0, false
	}
	hasTimestamps := false
	for i := range bars {
		if bars[i].Time > 0 {
			hasTimestamps = true
			break
		}
	}

	var completed []market.KlineBar
	if hasTimestamps && !evalTime.IsZero() {
		cutoffMs := evalTime.UTC().UnixMilli()
		const hourMs = 3600 * 1000
		completed = make([]market.KlineBar, 0, len(bars))
		for _, b := range bars {
			if b.Time > 0 && b.Time+hourMs <= cutoffMs {
				completed = append(completed, b)
			}
		}
		sort.SliceStable(completed, func(i, j int) bool {
			return completed[i].Time < completed[j].Time
		})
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
		if len(bars) < P47H1ATRPeriod+2 {
			return 0, false
		}
		completed = bars[:len(bars)-1]
	}

	if len(completed) < P47H1ATRPeriod+1 {
		return 0, false
	}

	start := len(completed) - (P47H1ATRPeriod + 1)
	window := completed[start:]
	sumTR := 0.0
	for i := 1; i < len(window); i++ {
		cur, prev := window[i], window[i-1]
		if cur.High <= 0 || cur.Low <= 0 || prev.Close <= 0 || cur.High < cur.Low {
			return 0, false
		}
		tr1 := cur.High - cur.Low
		tr2 := math.Abs(cur.High - prev.Close)
		tr3 := math.Abs(cur.Low - prev.Close)
		sumTR += math.Max(tr1, math.Max(tr2, tr3))
	}
	atr := sumTR / float64(P47H1ATRPeriod)
	if atr <= 0 || math.IsNaN(atr) || math.IsInf(atr, 0) {
		return 0, false
	}
	return atr, true
}

// ComputeCompleted1hATR14FromMarketData extracts the 1h kline series from d
// (preferring un-truncated FullKlines) and computes completed-bar ATR14(1h).
func ComputeCompleted1hATR14FromMarketData(d *market.Data, evalTime time.Time) (float64, bool) {
	if d == nil {
		return 0, false
	}
	s1h, ok := d.TimeframeData["1h"]
	if !ok || s1h == nil {
		return 0, false
	}
	bars := seriesBarsForChecks(s1h)
	return ComputeCompleted1hATR14(bars, evalTime)
}

// extractLatestLSRatios walks flow buckets at or before evalUnix within
// maxStaleness and returns the newest bucket where BOTH GlobalLSAccount and
// TopLSPosition are non-nil (matching flow_asof in p47_screen.py).
func extractLatestLSRatios(buckets []P47H1FlowBucket, evalUnix int64, maxStaleness time.Duration) (globalLS, topLSPos float64, ts int64, ok bool) {
	if len(buckets) == 0 {
		return 0, 0, 0, false
	}
	maxStaleSec := int64(maxStaleness.Seconds())
	var best *P47H1FlowBucket
	for i := range buckets {
		b := &buckets[i]
		if b.Ts > evalUnix || evalUnix-b.Ts > maxStaleSec {
			continue
		}
		if b.GlobalLSAccount == nil || b.TopLSPosition == nil {
			continue
		}
		if math.IsNaN(*b.GlobalLSAccount) || math.IsNaN(*b.TopLSPosition) {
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

// hasUnclosedCurrentHourBucket reports whether buckets contain an unclosed
// top-of-hour 5m row (`b.Ts + 300 > evalHourUnix` with `b.Ts <= evalUnix`),
// allowing hour-anchored causal callers (`B1H1Evaluator`, `LoadH1UniverseData`)
// to evaluate the exact 48-bucket `[H-4h, H)` window while keeping legacy
// synthetic `(t-4h, t]` unit-test fixtures backward-compatible.
func hasUnclosedCurrentHourBucket(buckets []P47H1FlowBucket, evalUnix, evalHourUnix int64) bool {
	for i := range buckets {
		b := &buckets[i]
		if b.Ts <= evalUnix && b.Ts+RouteFlowBucketSeconds > evalHourUnix {
			if b.NetFlowQuote != nil || (b.GlobalLSAccount != nil && b.TopLSPosition != nil) {
				return true
			}
		}
	}
	return false
}

// computeNetFlow4h sums NetFlowQuote across distinct 5m buckets in `[H-4h, H)`
// (`b.Ts >= evalHourUnix - 14400 && b.Ts + 300 <= evalHourUnix`, exact 48 closed
// 5m buckets matching ExtractClosedNetFlowWindow) when evaluating hour-anchored
// closed buckets, or `(evalUnix - 4h, evalUnix]` on legacy unclosed fixtures.
// Timestamp keys are sorted ascending before summation for bit-identical
// IEEE-754 float determinism (MF-43).
func computeNetFlow4h(buckets []P47H1FlowBucket, evalUnix int64) (sum float64, count int) {
	if len(buckets) == 0 {
		return 0, 0
	}
	windowSec := int64(P47H1NetFlowWindow.Seconds())
	evalHourUnix := evalUnix - (evalUnix % 3600)
	if evalUnix < 0 && evalUnix%3600 != 0 {
		evalHourUnix -= 3600
	}

	hourAnchoredClosed := !hasUnclosedCurrentHourBucket(buckets, evalUnix, evalHourUnix)
	byTs := make(map[int64]float64, 48)
	if hourAnchoredClosed {
		winStart := evalHourUnix - windowSec
		for i := range buckets {
			b := &buckets[i]
			if b.NetFlowQuote == nil || math.IsNaN(*b.NetFlowQuote) || math.IsInf(*b.NetFlowQuote, 0) {
				continue
			}
			if b.Ts >= winStart && b.Ts+RouteFlowBucketSeconds <= evalHourUnix {
				byTs[b.Ts] = *b.NetFlowQuote
			}
		}
	} else {
		windowStart := evalUnix - windowSec
		for i := range buckets {
			b := &buckets[i]
			if b.NetFlowQuote == nil || math.IsNaN(*b.NetFlowQuote) || math.IsInf(*b.NetFlowQuote, 0) {
				continue
			}
			if b.Ts > windowStart && b.Ts <= evalUnix {
				byTs[b.Ts] = *b.NetFlowQuote
			}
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

// EvaluateP47H1 runs the locked P47 H1 microstructure crowding rules as a pure
// function over injected inputs. Never mutates the caller's Cooldowns map.
func EvaluateP47H1(in P47H1EvalInput) P47H1EvalOutput {
	evalTime := in.EvalTime.UTC()
	evalHour := evalTime.Truncate(time.Hour)
	out := P47H1EvalOutput{
		EvalTime:      evalTime,
		EvaluatedHour: evalHour,
		ReasonCounts:  make(map[string]int),
		NextCooldowns: make(map[string]time.Time, len(in.Cooldowns)),
	}
	for k, v := range in.Cooldowns {
		out.NextCooldowns[k] = v
	}

	addSuppression := func(sym, dir, reason, detail string) {
		out.Suppressions = append(out.Suppressions, P47H1Suppression{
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
			win = P47H1OnHourWindow
		}
		if !IsOnUTCHourWindow(evalTime, win) {
			out.CycleSuppressed = true
			out.CycleReason = ReasonP47H1NotOnHour
			addSuppression("", "", ReasonP47H1NotOnHour,
				fmt.Sprintf("eval_time=%s outside UTC top-of-hour window (%s)", evalTime.Format(time.RFC3339), win))
			return out
		}
		if !in.LastEvaluatedHour.IsZero() && in.LastEvaluatedHour.UTC().Truncate(time.Hour).Equal(evalHour) {
			out.CycleSuppressed = true
			out.CycleReason = ReasonP47H1HourAlreadyEvaluated
			addSuppression("", "", ReasonP47H1HourAlreadyEvaluated,
				fmt.Sprintf("hour=%s already evaluated", evalHour.Format(time.RFC3339)))
			return out
		}
	}

	evalUnix := evalTime.Unix()
	evalHourUnix := evalHour.Unix()
	onHourAnchor := IsOnUTCHourWindow(evalTime, in.OnHourWindow)

	for _, symIn := range in.Symbols {
		sym := market.Normalize(strings.TrimSpace(symIn.Symbol))
		if sym == "" {
			continue
		}
		if len(in.ExcludedSymbols) > 0 && in.ExcludedSymbols[sym] {
			addSuppression(sym, "", ReasonP47H1ExcludedCoin, "excluded by strategy config")
			continue
		}
		if symIn.LastPrice <= 0 || math.IsNaN(symIn.LastPrice) || math.IsInf(symIn.LastPrice, 0) {
			addSuppression(sym, "", ReasonP47H1InvalidPrice, fmt.Sprintf("last_price=%.6g", symIn.LastPrice))
			continue
		}
		snapAnchor := evalTime
		if onHourAnchor && !symIn.SnapshotAt.IsZero() && !symIn.SnapshotAt.After(evalHour) {
			snapAnchor = evalHour
		}
		if symIn.SnapshotAt.IsZero() || symIn.SnapshotAt.After(evalTime) || snapAnchor.Sub(symIn.SnapshotAt) > P47H1MaxSnapshotStaleness {
			age := snapAnchor.Sub(symIn.SnapshotAt)
			addSuppression(sym, "", ReasonP47H1SnapshotStale,
				fmt.Sprintf("snapshot_at=%s age=%s > %s", symIn.SnapshotAt.UTC().Format(time.RFC3339), age.Round(time.Second), P47H1MaxSnapshotStaleness))
			continue
		}
		if symIn.QuoteVolume < P47H1MinQuoteVolumeUSD {
			addSuppression(sym, "", ReasonP47H1LowQuoteVolume,
				fmt.Sprintf("quote_vol=%.2f < %.2f", symIn.QuoteVolume, P47H1MinQuoteVolumeUSD))
			continue
		}
		if !symIn.FundingKnown || math.IsNaN(symIn.FundingRate) || math.IsInf(symIn.FundingRate, 0) {
			addSuppression(sym, "", ReasonP47H1FundingUnavailable, "funding_rate unavailable")
			continue
		}

		lsAnchorUnix := evalUnix
		if onHourAnchor && !hasUnclosedCurrentHourBucket(symIn.FlowBuckets, evalUnix, evalHourUnix) {
			lsAnchorUnix = evalHourUnix
		}
		globalLS, topLS, lsTs, lsOK := extractLatestLSRatios(symIn.FlowBuckets, lsAnchorUnix, P47H1MaxLSStaleness)
		if !lsOK {
			addSuppression(sym, "", ReasonP47H1LSMissingOrStale,
				fmt.Sprintf("no Binance LS row within %s of %s", P47H1MaxLSStaleness, evalTime.Format(time.RFC3339)))
			continue
		}

		lsDiff := topLS - globalLS
		var direction string
		if lsDiff >= P47H1LSDivergenceMin && symIn.FundingRate <= P47H1LongFundingMax {
			direction = "long"
		} else if (-lsDiff) >= P47H1LSDivergenceMin && symIn.FundingRate >= P47H1ShortFundingMin {
			direction = "short"
		}
		if direction == "" {
			addSuppression(sym, "", ReasonP47H1NoLSFundingSignal,
				fmt.Sprintf("top_ls=%.4f global_ls=%.4f diff=%+.4f funding=%.6f", topLS, globalLS, lsDiff, symIn.FundingRate))
			continue
		}

		nfSum, nfBuckets := computeNetFlow4h(symIn.FlowBuckets, evalUnix)
		if nfBuckets < P47H1MinNetFlowBuckets {
			addSuppression(sym, direction, ReasonP47H1BucketShortage,
				fmt.Sprintf("buckets=%d < %d in (t-4h, t]", nfBuckets, P47H1MinNetFlowBuckets))
			continue
		}
		if direction == "long" && !(nfSum > 0) {
			addSuppression(sym, direction, ReasonP47H1NetFlowMismatch,
				fmt.Sprintf("long requires 4h net_flow > 0, got %.2f (%d buckets)", nfSum, nfBuckets))
			continue
		}
		if direction == "short" && !(nfSum < 0) {
			addSuppression(sym, direction, ReasonP47H1NetFlowMismatch,
				fmt.Sprintf("short requires 4h net_flow < 0, got %.2f (%d buckets)", nfSum, nfBuckets))
			continue
		}

		cdKey := P47CooldownKey(sym, direction)
		if lastTrig, hasCD := out.NextCooldowns[cdKey]; hasCD && !evalTime.Before(lastTrig) && evalTime.Sub(lastTrig) < P47H1CooldownDuration {
			rem := P47H1CooldownDuration - evalTime.Sub(lastTrig)
			addSuppression(sym, direction, ReasonP47H1CooldownActive,
				fmt.Sprintf("last_trigger=%s remaining=%s", lastTrig.UTC().Format(time.RFC3339), rem.Round(time.Minute)))
			continue
		}

		atr1h := symIn.ATR14_1h
		if atr1h <= 0 && len(symIn.Bars1h) > 0 {
			if computed, ok := ComputeCompleted1hATR14(symIn.Bars1h, evalTime); ok {
				atr1h = computed
			}
		}

		var stopDist, stopLoss float64
		if !in.DeferATR {
			if atr1h <= 0 || math.IsNaN(atr1h) || math.IsInf(atr1h, 0) {
				addSuppression(sym, direction, ReasonP47H1ATRUnavailable, "completed 1h ATR14 unavailable or <= 0")
				continue
			}
			stopDist = P47H1StopATRMultiple * atr1h
			if direction == "long" {
				stopLoss = symIn.LastPrice - stopDist
			} else {
				stopLoss = symIn.LastPrice + stopDist
			}
			if stopLoss <= 0 {
				addSuppression(sym, direction, ReasonP47H1InvalidStopGeometry,
					fmt.Sprintf("entry=%.6g stop_dist=%.6g produced non-positive stop_loss=%.6g", symIn.LastPrice, stopDist, stopLoss))
				continue
			}
			out.NextCooldowns[cdKey] = evalTime
		} else if atr1h > 0 {
			stopDist = P47H1StopATRMultiple * atr1h
			if direction == "long" {
				stopLoss = symIn.LastPrice - stopDist
			} else {
				stopLoss = symIn.LastPrice + stopDist
			}
		}

		out.Candidates = append(out.Candidates, P47H1Candidate{
			Symbol:          sym,
			Direction:       direction,
			EntryRefPrice:   symIn.LastPrice,
			ATR14_1h:        atr1h,
			StopDistance:    stopDist,
			StopLoss:        stopLoss,
			TriggerTime:     evalTime,
			SnapshotAt:      symIn.SnapshotAt.UTC(),
			QuoteVolume24h:  symIn.QuoteVolume,
			FundingRate:     symIn.FundingRate,
			TopLSPosition:   topLS,
			GlobalLSAccount: globalLS,
			LSDivergence:    lsDiff,
			LSTimestamp:     lsTs,
			NetFlow4hQuote:  nfSum,
			NetFlowBuckets:  nfBuckets,
		})
	}

	// Strict First-Come-First-Served (FCFS) ordering: trigger timestamp, then
	// snapshot capture timestamp, then symbol for deterministic tie-breaking.
	// Never sort by LS divergence magnitude, funding, or volume.
	sort.SliceStable(out.Candidates, func(i, j int) bool {
		a, b := out.Candidates[i], out.Candidates[j]
		if !a.TriggerTime.Equal(b.TriggerTime) {
			return a.TriggerTime.Before(b.TriggerTime)
		}
		if !a.SnapshotAt.Equal(b.SnapshotAt) {
			return a.SnapshotAt.Before(b.SnapshotAt)
		}
		return a.Symbol < b.Symbol
	})

	return out
}

// ============================================================================
// Runtime Wiring & Cooldown Persistence on StrategyEngine
// ============================================================================

// P47CooldownKV is the minimal key-value persistence surface (*store.Store
// satisfies it via GetSystemConfig / SetSystemConfig) so 12h per-(symbol, dir)
// H1 cooldowns survive backend restarts and strategy reloads.
type P47CooldownKV interface {
	GetSystemConfig(key string) (string, error)
	SetSystemConfig(key, value string) error
}

// P47H1RuntimeState holds per-trader H1 hourly evaluation and 12h cooldown state.
type P47H1RuntimeState struct {
	mu                   sync.Mutex
	nowFunc              func() time.Time
	enforceHourlyCadence bool
	onHourWindow         time.Duration
	lastEvaluatedHour    time.Time
	cooldowns            map[string]time.Time
	kv                   P47CooldownKV
	kvKey                string
	cycleSyncCheck       func(evalTime, evalHour, latestSnapAt time.Time) (ready bool, reason string)
}

// NewP47H1RuntimeState constructs runtime state for P47 H1 evaluation.
func NewP47H1RuntimeState() *P47H1RuntimeState {
	return &P47H1RuntimeState{
		nowFunc:              func() time.Time { return time.Now().UTC() },
		enforceHourlyCadence: true,
		onHourWindow:         P47H1OnHourWindow,
		cooldowns:            make(map[string]time.Time),
	}
}

func (e *StrategyEngine) ensureP47State() *P47H1RuntimeState {
	if e.p47State == nil {
		e.p47State = NewP47H1RuntimeState()
	}
	return e.p47State
}

// CarryOverP47State shares the active H1 cooldown & hourly cadence state across
// a live StrategyEngine reload so config refreshes never reset 12h cooldowns.
func (e *StrategyEngine) CarryOverP47State(prev *StrategyEngine) {
	if e == nil || prev == nil || prev.p47State == nil {
		return
	}
	e.p47State = prev.p47State
}

// SetBoardProvider overrides the engine's localdata provider (for offline tests).
func (e *StrategyEngine) SetBoardProvider(p *localdata.Provider) {
	if e != nil {
		e.board = p
	}
}

// ConfigureP47H1Runtime configures clock injection, hourly-window enforcement,
// and optional KV persistence for H1 cooldowns.
func (e *StrategyEngine) ConfigureP47H1Runtime(nowFunc func() time.Time, enforceHourly bool, kv P47CooldownKV, traderID string) {
	if e == nil {
		return
	}
	st := e.ensureP47State()
	st.mu.Lock()
	defer st.mu.Unlock()
	if nowFunc != nil {
		st.nowFunc = nowFunc
	}
	st.enforceHourlyCadence = enforceHourly
	if st.cycleSyncCheck == nil && enforceHourly {
		st.cycleSyncCheck = func(evalTime, evalHour, latestSnapAt time.Time) (bool, string) {
			return CheckPostRestartCycleSyncBarrier(evalTime, evalHour, latestSnapAt, localdata.IsGlobalTelemetryArmed())
		}
	}
	if kv != nil && strings.TrimSpace(traderID) != "" {
		st.kv = kv
		st.kvKey = "p47_h1_cooldowns:" + strings.TrimSpace(traderID)
		st.loadFromKVLocked()
	}
}

func (s *P47H1RuntimeState) loadFromKVLocked() {
	if s.kv == nil || s.kvKey == "" {
		return
	}
	raw, err := s.kv.GetSystemConfig(s.kvKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return
	}
	var persisted struct {
		LastEvaluatedHour int64            `json:"last_evaluated_hour"`
		Cooldowns         map[string]int64 `json:"cooldowns"`
	}
	if err := json.Unmarshal([]byte(raw), &persisted); err != nil {
		return
	}
	if persisted.LastEvaluatedHour > 0 {
		t := time.Unix(persisted.LastEvaluatedHour, 0).UTC()
		if t.After(s.lastEvaluatedHour) {
			s.lastEvaluatedHour = t
		}
	}
	for k, unixSec := range persisted.Cooldowns {
		t := time.Unix(unixSec, 0).UTC()
		if cur, exists := s.cooldowns[k]; !exists || t.After(cur) {
			s.cooldowns[k] = t
		}
	}
}

func (s *P47H1RuntimeState) saveToKVLocked(now time.Time) {
	if s.kv == nil || s.kvKey == "" {
		return
	}
	payload := struct {
		LastEvaluatedHour int64            `json:"last_evaluated_hour"`
		Cooldowns         map[string]int64 `json:"cooldowns"`
	}{
		Cooldowns: make(map[string]int64, len(s.cooldowns)),
	}
	if !s.lastEvaluatedHour.IsZero() {
		payload.LastEvaluatedHour = s.lastEvaluatedHour.Unix()
	}
	for k, t := range s.cooldowns {
		// Prune expired cooldowns older than 24h when persisting.
		if !now.IsZero() && now.Sub(t) > 2*P47H1CooldownDuration {
			delete(s.cooldowns, k)
			continue
		}
		payload.Cooldowns[k] = t.Unix()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	if err := s.kv.SetSystemConfig(s.kvKey, string(raw)); err != nil {
		logger.Warnf("⚠️ [P47-H1] failed to persist cooldown state: %v", err)
	}
}

// RecordP47H1Cooldown commits a 12h per-(symbol, direction) cooldown timestamp.
func (e *StrategyEngine) RecordP47H1Cooldown(symbol, direction string, triggerTime time.Time) {
	if e == nil {
		return
	}
	st := e.ensureP47State()
	st.mu.Lock()
	defer st.mu.Unlock()
	if triggerTime.IsZero() {
		triggerTime = st.nowFunc().UTC()
	} else {
		triggerTime = triggerTime.UTC()
	}
	st.cooldowns[P47CooldownKey(symbol, direction)] = triggerTime
	st.saveToKVLocked(triggerTime)
}

// P47H1CooldownSnapshot returns a copy of currently active cooldown timestamps.
func (e *StrategyEngine) P47H1CooldownSnapshot() map[string]time.Time {
	if e == nil || e.p47State == nil {
		return nil
	}
	e.p47State.mu.Lock()
	defer e.p47State.mu.Unlock()
	cp := make(map[string]time.Time, len(e.p47State.cooldowns))
	for k, v := range e.p47State.cooldowns {
		cp[k] = v
	}
	return cp
}

// logP47H1Suppressions logs actionable suppressions individually and emits a
// compact reason-code summary tally for the evaluation cycle.
func logP47H1Suppressions(evalTime time.Time, triggerCount int, suppressions []P47H1Suppression, counts map[string]int) {
	for _, sup := range suppressions {
		switch sup.Reason {
		case ReasonP47H1LowQuoteVolume, ReasonP47H1NoLSFundingSignal:
			// High-volume routine universe rejections are summarized in counts below.
		default:
			if sup.Symbol != "" {
				logger.Infof("🚫 [P47-H1] suppressed %s (dir=%s): reason=%s (%s)", sup.Symbol, sup.Direction, sup.Reason, sup.Detail)
			} else {
				logger.Infof("⏸️ [P47-H1] cycle suppressed at %s: reason=%s (%s)", evalTime.Format(time.RFC3339), sup.Reason, sup.Detail)
			}
		}
	}
	logger.Infof("📊 [P47-H1] eval=%s pre_atr_triggers=%d suppressions=%v",
		evalTime.Format(time.RFC3339), triggerCount, counts)
}

// selectP47H1Candidates performs the DB-backed pre-fetch H1 screening pass
// using existing localdata market_snapshots + Binance flow_stats_snapshots
// (zero external API calls). Completed-bar 1h ATR14 stop distances and final
// 12h cooldown commits run in finalizeP47H1Candidates right after the engine's
// standard market-data kline fetch.
func (e *StrategyEngine) selectP47H1Candidates() ([]CandidateCoin, error) {
	if e == nil || e.config == nil || !e.config.CoinSource.P47H1Enabled {
		return nil, nil
	}
	if e.board == nil {
		return []CandidateCoin{}, nil
	}

	st := e.ensureP47State()
	st.mu.Lock()
	evalTime := st.nowFunc().UTC()
	enforceHourly := st.enforceHourlyCadence
	onHourWin := st.onHourWindow
	lastHour := st.lastEvaluatedHour
	syncCheck := st.cycleSyncCheck
	cooldownCopy := make(map[string]time.Time, len(st.cooldowns))
	for k, v := range st.cooldowns {
		cooldownCopy[k] = v
	}
	st.mu.Unlock()

	excluded := make(map[string]bool, len(e.config.CoinSource.ExcludedCoins))
	for _, c := range e.config.CoinSource.ExcludedCoins {
		excluded[market.Normalize(c)] = true
	}

	// Fast hourly cadence check before touching the DB.
	if enforceHourly {
		if !IsOnUTCHourWindow(evalTime, onHourWin) {
			logger.Infof("⏸️ [P47-H1] cycle suppressed at %s: reason=%s (outside UTC top-of-hour window %s)",
				evalTime.Format(time.RFC3339), ReasonP47H1NotOnHour, onHourWin)
			return []CandidateCoin{}, nil
		}
		evalHour := evalTime.Truncate(time.Hour)
		if !lastHour.IsZero() && lastHour.UTC().Truncate(time.Hour).Equal(evalHour) {
			logger.Infof("⏸️ [P47-H1] cycle suppressed at %s: reason=%s (hour %s already evaluated)",
				evalTime.Format(time.RFC3339), ReasonP47H1HourAlreadyEvaluated, evalHour.Format(time.RFC3339))
			return []CandidateCoin{}, nil
		}
	}

	uData, err := e.board.LoadH1UniverseData(evalTime, P47H1MinQuoteVolumeUSD, P47H1MaxSnapshotStaleness)
	if err != nil {
		return nil, fmt.Errorf("p47 h1 universe load failed: %w", err)
	}
	if uData == nil || len(uData.Snapshots) == 0 {
		logger.Infof("ℹ️ [P47-H1] no local market snapshots available at %s", evalTime.Format(time.RFC3339))
		return []CandidateCoin{}, nil
	}

	var latestCapturedAt time.Time
	for i := range uData.Snapshots {
		if uData.Snapshots[i].CapturedAt.After(latestCapturedAt) {
			latestCapturedAt = uData.Snapshots[i].CapturedAt
		}
	}
	evalHourForSnap := evalTime.Truncate(time.Hour)
	if syncCheck == nil && enforceHourly {
		syncCheck = func(evalTime, evalHour, latestSnapAt time.Time) (bool, string) {
			return CheckPostRestartCycleSyncBarrier(evalTime, evalHour, latestSnapAt, localdata.IsGlobalTelemetryArmed())
		}
	}
	if syncCheck != nil {
		if ready, reason := syncCheck(evalTime, evalHourForSnap, latestCapturedAt); !ready {
			logger.Infof("⏳ [P47-H1] deferring hourly evaluation at %s (cycle-sync barrier): %s", evalTime.Format(time.RFC3339), reason)
			return []CandidateCoin{}, nil
		}
	}

	// Mark this UTC hour evaluated only once valid fresh universe snapshots exist,
	// so a 1-minute cold-start race never burns the entire hour.
	hasFreshUniverse := false
	symInputs := make([]P47H1SymbolInput, 0, len(uData.Snapshots))
	for i := range uData.Snapshots {
		s := &uData.Snapshots[i]
		age := evalHourForSnap.Sub(s.CapturedAt)
		if s.LastPrice > 0 && age >= 0 && age <= P47H1MaxSnapshotStaleness {
			hasFreshUniverse = true
		}
		normSym := localdata.NormalizeSymbol(s.Symbol)
		flowRows := uData.FlowBySymbol[normSym]
		buckets := make([]P47H1FlowBucket, len(flowRows))
		for j := range flowRows {
			r := &flowRows[j]
			buckets[j] = P47H1FlowBucket{
				Ts:              r.Ts,
				GlobalLSAccount: r.GlobalLSAccount,
				TopLSPosition:   r.TopLSPosition,
				NetFlowQuote:    r.NetFlowQuote,
			}
		}
		symInputs = append(symInputs, P47H1SymbolInput{
			Symbol:       s.Symbol,
			SnapshotAt:   s.CapturedAt,
			LastPrice:    s.LastPrice,
			QuoteVolume:  s.QuoteVolume,
			FundingRate:  s.FundingRate,
			FundingKnown: s.MarkPrice > 0,
			FlowBuckets:  buckets,
		})
	}

	res := EvaluateP47H1(P47H1EvalInput{
		EvalTime:             evalTime,
		EnforceHourlyCadence: enforceHourly,
		OnHourWindow:         onHourWin,
		LastEvaluatedHour:    lastHour,
		Symbols:              symInputs,
		ExcludedSymbols:      excluded,
		Cooldowns:            cooldownCopy,
		DeferATR:             true,
	})
	logP47H1Suppressions(evalTime, len(res.Candidates), res.Suppressions, res.ReasonCounts)

	if hasFreshUniverse && !res.CycleSuppressed && enforceHourly {
		st.mu.Lock()
		st.lastEvaluatedHour = evalTime.Truncate(time.Hour)
		st.saveToKVLocked(evalTime)
		st.mu.Unlock()
	}

	candidates := make([]CandidateCoin, 0, len(res.Candidates))
	for i := range res.Candidates {
		c := res.Candidates[i]
		candidates = append(candidates, CandidateCoin{
			Symbol:    c.Symbol,
			Sources:   []string{"p47_h1"},
			BoardSide: c.Direction,
			P47H1:     &c,
		})
	}
	return candidates, nil
}

// finalizeP47H1Candidates runs after fetchMarketDataWithStrategy when
// P47H1Enabled is true:
//  1. Resolves completed-bar ATR14(1h) and locked 2.0*ATR14(1h) stop distance
//     for any candidate whose ATR was deferred at selection time.
//  2. Enforces FCFS prompt cap (store.MaxCandidateCoins) without any score
//     ranking so token limits are respected.
//  3. Logs full trigger feature values; 12h per-(symbol, direction) cooldowns
//     are committed by AutoTrader only after exchange order acceptance.
func finalizeP47H1Candidates(ctx *Context, engine *StrategyEngine) {
	if ctx == nil || engine == nil || engine.GetConfig() == nil || !engine.GetConfig().CoinSource.P47H1Enabled {
		return
	}
	if len(ctx.CandidateCoins) == 0 {
		pruneFunnelMarketDataMap(ctx)
		return
	}

	kept := make([]CandidateCoin, 0, len(ctx.CandidateCoins))
	for _, coin := range ctx.CandidateCoins {
		data, hasData := ctx.MarketDataMap[coin.Symbol]
		if !hasData || data == nil {
			recordCandidateDrop(ctx, coin.Symbol, "no_market_data")
			continue
		}
		if coin.P47H1 == nil {
			kept = append(kept, coin)
			continue
		}
		meta := *coin.P47H1
		trigTime := meta.TriggerTime
		if trigTime.IsZero() {
			trigTime = time.Now().UTC()
			meta.TriggerTime = trigTime
		}

		if meta.ATR14_1h <= 0 || meta.StopDistance <= 0 {
			atr1h, ok := ComputeCompleted1hATR14FromMarketData(data, trigTime)
			if !ok || atr1h <= 0 {
				logger.Infof("🚫 [P47-H1] suppressed %s (dir=%s): reason=%s (completed 1h bars < 15 or ATR14 <= 0)",
					coin.Symbol, meta.Direction, ReasonP47H1ATRUnavailable)
				recordCandidateDrop(ctx, coin.Symbol, ReasonP47H1ATRUnavailable)
				continue
			}
			meta.ATR14_1h = atr1h
			meta.StopDistance = P47H1StopATRMultiple * atr1h
		}
		if meta.Direction == "long" {
			meta.StopLoss = meta.EntryRefPrice - meta.StopDistance
		} else {
			meta.StopLoss = meta.EntryRefPrice + meta.StopDistance
		}
		if meta.StopLoss <= 0 {
			logger.Infof("🚫 [P47-H1] suppressed %s (dir=%s): reason=%s (entry=%.6g stop_dist=%.6g -> SL=%.6g)",
				coin.Symbol, meta.Direction, ReasonP47H1InvalidStopGeometry, meta.EntryRefPrice, meta.StopDistance, meta.StopLoss)
			recordCandidateDrop(ctx, coin.Symbol, ReasonP47H1InvalidStopGeometry)
			continue
		}
		if ctx.Account.TotalEquity > 0 {
			minPositionSize := engine.GetConfig().RiskControl.MinPositionSize
			if minPositionSize <= 0 {
				minPositionSize = store.MinPositionSize
			}
			_, sizeUSD := engine.computeP47RecommendedSizing(coin.Symbol, meta.EntryRefPrice, meta.StopDistance, ctx.Account.TotalEquity)
			if sizeUSD < minPositionSize {
				logger.Infof("🚫 [P47-H1] suppressed %s (dir=%s): reason=risk_budget_below_min_size (size=%.2f < min=%.2f USDT)",
					coin.Symbol, meta.Direction, sizeUSD, minPositionSize)
				recordCandidateDrop(ctx, coin.Symbol, "risk_budget_below_min_size")
				continue
			}
		}

		if len(kept) >= store.MaxCandidateCoins {
			logger.Infof("🚫 [P47-H1] suppressed %s (dir=%s): reason=%s (FCFS cap %d reached)",
				coin.Symbol, meta.Direction, ReasonP47H1PromptCap, store.MaxCandidateCoins)
			recordCandidateDrop(ctx, coin.Symbol, ReasonP47H1PromptCap)
			continue
		}

		logger.Infof("✅ [P47-H1 TRIGGER] %s dir=%s ts=%s entry_ref=%.6g atr14_1h=%.6g stop_dist=%.6g (%.2f%%) sl=%.6g top_ls=%.4f global_ls=%.4f ls_diff=%+.4f funding=%.6f net_flow_4h=%+.2f (%d/48 buckets) qv24h=%.2fM",
			coin.Symbol, strings.ToUpper(meta.Direction), trigTime.UTC().Format(time.RFC3339),
			meta.EntryRefPrice, meta.ATR14_1h, meta.StopDistance,
			(meta.StopDistance/meta.EntryRefPrice)*100, meta.StopLoss,
			meta.TopLSPosition, meta.GlobalLSAccount, meta.LSDivergence,
			meta.FundingRate, meta.NetFlow4hQuote, meta.NetFlowBuckets,
			meta.QuoteVolume24h/1e6)

		coin.BoardSide = meta.Direction
		coin.P47H1 = &meta
		kept = append(kept, coin)
	}

	ctx.CandidateCoins = kept
	pruneFunnelMarketDataMap(ctx)
}
