package kernel

import (
	"encoding/json"
	"fmt"
	"math"
	"nofx/logger"
	"nofx/market"
	"nofx/store"
	"strings"
	"time"
)

// ============================================================================
// Scheme C*: De-anchored Shadow Candidate Supplement & Freshness/Drift Gate
// ============================================================================

const (
	ShadowDropReasonStaleOrDrifted = "shadow_stale_or_drifted"

	ShadowMaxAgePosRetest    = 35 * time.Minute
	ShadowMaxAgeAmpStructure = 45 * time.Minute
	ShadowMaxAgeAmpTrigA     = 20 * time.Minute

	ShadowMaxFavDriftPosRetestR    = 0.35
	ShadowMaxFavDriftAmpStructureR = 0.45
	ShadowMaxAdverseDriftR         = 0.50
)

// ShadowSignalReader is the strictly read-only persistence interface injected
// into StrategyEngine for Scheme C* candidate supplementation.
// *store.BucketShadowStore satisfies this interface directly.
type ShadowSignalReader interface {
	ListFreshSignalsSince(buckets []string, minEvalHourUnix int64) ([]store.BucketShadowSignal, error)
}

// ShadowSupplementOrigin carries internal attribution and locked hourly
// reference geometry on a supplemented CandidateCoin. Tagged json:"-" on
// CandidateCoin and never rendered into the LLM prompt.
type ShadowSupplementOrigin struct {
	BucketID      string
	Direction     string
	EvalHourUnix  int64
	EntryRefPrice float64
	StopDistance  float64
	StopLoss      float64
	EntryMode     string // "continuation" | "pullback_reclaim" | ""
}

// ConfigureShadowSupplement injects a read-only shadow signal reader into the
// engine. Passing nil (or leaving CoinSource.ShadowSupplementEnabled false)
// produces zero behavior change relative to baseline.
func (e *StrategyEngine) ConfigureShadowSupplement(reader ShadowSignalReader) {
	if e == nil {
		return
	}
	e.shadowReader = reader
}

// SetShadowSupplementClock injects a deterministic UTC clock for unit tests.
// When nil, time.Now().UTC() is used.
func (e *StrategyEngine) SetShadowSupplementClock(nowFunc func() time.Time) {
	if e == nil {
		return
	}
	e.shadowNowFunc = nowFunc
}

func (e *StrategyEngine) shadowNowUTC() time.Time {
	if e != nil && e.shadowNowFunc != nil {
		return e.shadowNowFunc().UTC()
	}
	return time.Now().UTC()
}

// extractShadowEntryMode inspects a signal's serialized []RouteFeatureKV
// payload for the canonical ASM1 "entry_mode" key ("continuation" = Trigger A,
// "pullback_reclaim" = Trigger B). Returns "" when absent.
func extractShadowEntryMode(featuresJSON string) string {
	trimmed := strings.TrimSpace(featuresJSON)
	if trimmed == "" || trimmed == "[]" {
		return ""
	}
	var kvs []RouteFeatureKV
	if err := json.Unmarshal([]byte(trimmed), &kvs); err != nil {
		return ""
	}
	for _, kv := range kvs {
		if kv.Key != "entry_mode" {
			continue
		}
		disp := strings.ToLower(strings.TrimSpace(kv.Display))
		switch {
		case disp == "continuation" || int(math.Round(kv.Value)) == ASMEntryContinuation:
			return "continuation"
		case disp == "pullback_reclaim" || int(math.Round(kv.Value)) == ASMEntryPullbackReclaim:
			return "pullback_reclaim"
		}
	}
	return ""
}

func shadowHardMaxAge(bucketID, entryMode string) time.Duration {
	switch strings.ToLower(strings.TrimSpace(bucketID)) {
	case store.BucketIDAmpStructureMomentum:
		if entryMode == "continuation" {
			return ShadowMaxAgeAmpTrigA
		}
		return ShadowMaxAgeAmpStructure
	case store.BucketIDPosRetestMomentum:
		return ShadowMaxAgePosRetest
	default:
		return ShadowMaxAgePosRetest
	}
}

func shadowMaxFavorableDriftR(bucketID string) float64 {
	if strings.EqualFold(strings.TrimSpace(bucketID), store.BucketIDAmpStructureMomentum) {
		return ShadowMaxFavDriftAmpStructureR
	}
	return ShadowMaxFavDriftPosRetestR
}

// appendShadowSupplementCandidates appends up to max_slots fresh whitelisted
// shadow signals whose symbols are neither already in candidates nor excluded,
// keeping total candidates <= store.MaxCandidateCoins (10).
func (e *StrategyEngine) appendShadowSupplementCandidates(candidates []CandidateCoin) []CandidateCoin {
	if e == nil || e.config == nil || e.shadowReader == nil {
		return candidates
	}
	cs := e.config.CoinSource
	if !cs.ShadowSupplementEnabled {
		return candidates
	}
	maxSlots := cs.EffectiveShadowSupplementMaxSlots()
	if maxSlots <= 0 {
		return candidates
	}
	// When AI500 funnel mode (Stage 1 -> Stage 2) is active, candidates holds
	// up to 12-24 coarse Stage 1 coins that applyAI500Stage2Funnel subsequently
	// trims to <= 2..4 (and caps overall at store.MaxCandidateCoins).
	if !cs.IsAI500FunnelMode() {
		if len(candidates) >= store.MaxCandidateCoins {
			return candidates
		}
		if rem := store.MaxCandidateCoins - len(candidates); rem < maxSlots {
			maxSlots = rem
		}
	}

	buckets := cs.EffectiveShadowSupplementBuckets()
	if len(buckets) == 0 {
		return candidates
	}
	allowedBuckets := make(map[string]bool, len(buckets))
	for _, b := range buckets {
		allowedBuckets[strings.ToLower(strings.TrimSpace(b))] = true
	}

	now := e.shadowNowUTC()
	minEvalHourUnix := now.Add(-ShadowMaxAgeAmpStructure).Unix()
	signals, err := e.shadowReader.ListFreshSignalsSince(buckets, minEvalHourUnix)
	if err != nil {
		logger.Warnf("⚠️ [ShadowSupplement] failed to query fresh shadow signals: %v", err)
		return candidates
	}
	if len(signals) == 0 {
		return candidates
	}

	existing := make(map[string]bool, len(candidates)+maxSlots)
	for _, c := range candidates {
		existing[market.Normalize(c.Symbol)] = true
	}
	excluded := make(map[string]bool, len(cs.ExcludedCoins))
	for _, raw := range cs.ExcludedCoins {
		excluded[market.Normalize(raw)] = true
	}

	out := candidates
	added := 0
	for _, sig := range signals {
		if added >= maxSlots || (!cs.IsAI500FunnelMode() && len(out) >= store.MaxCandidateCoins) {
			break
		}
		bucketID := strings.ToLower(strings.TrimSpace(sig.BucketID))
		if !allowedBuckets[bucketID] {
			continue
		}
		if sig.EvalHourUnix <= 0 {
			continue
		}
		entryMode := extractShadowEntryMode(sig.FeaturesJSON)
		age := now.Sub(time.Unix(sig.EvalHourUnix, 0).UTC())
		if age < 0 || age > shadowHardMaxAge(bucketID, entryMode) {
			continue
		}
		sym := market.Normalize(sig.Symbol)
		if sym == "" || existing[sym] || excluded[sym] {
			continue
		}

		out = append(out, CandidateCoin{
			Symbol:  sym,
			Sources: []string{"shadow_supplement"},
			ShadowOrigin: &ShadowSupplementOrigin{
				BucketID:      bucketID,
				Direction:     strings.ToLower(strings.TrimSpace(sig.Direction)),
				EvalHourUnix:  sig.EvalHourUnix,
				EntryRefPrice: sig.EntryRefPrice,
				StopDistance:  sig.StopDistance,
				StopLoss:      sig.StopLoss,
				EntryMode:     entryMode,
			},
		})
		existing[sym] = true
		added++
	}
	return out
}

// applyShadowSupplementDriftGate enforces decision-time freshness, favorable
// drift ceiling (+0.35R pos_retest / +0.45R amp_structure), adverse move bound
// (-0.50R), and stop-cross invalidation on supplemented candidates ONLY.
// Missing/zero reference price or stop distance fails closed. Regular AI500
// candidates (ShadowOrigin == nil) are never touched.
func applyShadowSupplementDriftGate(ctx *Context, engine *StrategyEngine) {
	if ctx == nil || len(ctx.CandidateCoins) == 0 {
		return
	}
	hasSupplement := false
	for i := range ctx.CandidateCoins {
		if ctx.CandidateCoins[i].ShadowOrigin != nil {
			hasSupplement = true
			break
		}
	}
	if !hasSupplement {
		return
	}

	now := engine.shadowNowUTC()
	kept := make([]CandidateCoin, 0, len(ctx.CandidateCoins))
	var droppedSyms []string

	dropCoin := func(sym, detail string) {
		logger.Infof("🚫 [ShadowSupplement] dropping %s (%s): %s", sym, ShadowDropReasonStaleOrDrifted, detail)
		recordCandidateDrop(ctx, sym, ShadowDropReasonStaleOrDrifted)
		droppedSyms = append(droppedSyms, sym)
	}

	for _, coin := range ctx.CandidateCoins {
		if coin.ShadowOrigin == nil {
			kept = append(kept, coin)
			continue
		}
		orig := coin.ShadowOrigin
		dir := strings.ToLower(strings.TrimSpace(orig.Direction))

		// Fail-closed on missing or invalid reference geometry.
		if orig.EntryRefPrice <= 0 || math.IsNaN(orig.EntryRefPrice) || math.IsInf(orig.EntryRefPrice, 0) ||
			orig.StopDistance <= 0 || math.IsNaN(orig.StopDistance) || math.IsInf(orig.StopDistance, 0) ||
			(dir != "long" && dir != "short") || orig.EvalHourUnix <= 0 {
			dropCoin(coin.Symbol, fmt.Sprintf("missing/invalid geometry (ref=%.6g stop_dist=%.6g dir=%q eval_hour=%d)",
				orig.EntryRefPrice, orig.StopDistance, orig.Direction, orig.EvalHourUnix))
			continue
		}

		data := ctx.MarketDataMap[coin.Symbol]
		if data == nil {
			data = ctx.MarketDataMap[market.Normalize(coin.Symbol)]
		}
		if data == nil || data.CurrentPrice <= 0 || math.IsNaN(data.CurrentPrice) || math.IsInf(data.CurrentPrice, 0) {
			dropCoin(coin.Symbol, "missing or non-positive current market price")
			continue
		}

		age := now.Sub(time.Unix(orig.EvalHourUnix, 0).UTC())
		maxAge := shadowHardMaxAge(orig.BucketID, orig.EntryMode)
		if age < 0 || age > maxAge {
			dropCoin(coin.Symbol, fmt.Sprintf("age %s exceeds hard limit %s", age.Round(time.Second), maxAge))
			continue
		}

		price := data.CurrentPrice
		ref := orig.EntryRefPrice
		rDist := orig.StopDistance
		var driftR float64
		if dir == "long" {
			stopLevel := orig.StopLoss
			if stopLevel <= 0 {
				stopLevel = ref - rDist
			}
			if price <= stopLevel {
				dropCoin(coin.Symbol, fmt.Sprintf("long price %.6g crossed stop level %.6g", price, stopLevel))
				continue
			}
			driftR = (price - ref) / rDist
		} else {
			stopLevel := orig.StopLoss
			if stopLevel <= 0 {
				stopLevel = ref + rDist
			}
			if price >= stopLevel {
				dropCoin(coin.Symbol, fmt.Sprintf("short price %.6g crossed stop level %.6g", price, stopLevel))
				continue
			}
			driftR = (ref - price) / rDist
		}

		maxFavR := shadowMaxFavorableDriftR(orig.BucketID)
		if driftR > maxFavR {
			dropCoin(coin.Symbol, fmt.Sprintf("favorable drift %+.3fR exceeds +%.2fR ceiling", driftR, maxFavR))
			continue
		}
		if driftR < -ShadowMaxAdverseDriftR {
			dropCoin(coin.Symbol, fmt.Sprintf("adverse move %+.3fR beyond -%.2fR limit", driftR, ShadowMaxAdverseDriftR))
			continue
		}

		kept = append(kept, coin)
	}

	ctx.CandidateCoins = kept

	if len(droppedSyms) > 0 && len(ctx.MarketDataMap) > 0 {
		keepMap := make(map[string]bool, len(kept)*2+len(ctx.Positions)*2+1)
		for _, c := range kept {
			keepMap[c.Symbol] = true
			keepMap[market.Normalize(c.Symbol)] = true
		}
		for _, p := range ctx.Positions {
			keepMap[p.Symbol] = true
			keepMap[market.Normalize(p.Symbol)] = true
		}
		keepMap["BTCUSDT"] = true
		for _, sym := range droppedSyms {
			if !keepMap[sym] && !keepMap[market.Normalize(sym)] {
				delete(ctx.MarketDataMap, sym)
				delete(ctx.MarketDataMap, market.Normalize(sym))
			}
		}
	}
}
