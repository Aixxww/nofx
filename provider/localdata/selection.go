package localdata

import (
	"log"
	"sort"
	"time"

	"nofx/store"
)

// ============================================================================
// Per-strategy AI500 selection (P30)
//
// The 5-minute snapshot service keeps computing the official board with
// the global DefaultScoreWeights at write time; that board stays the
// scorer baseline. Candidate selection for a strategy, however, happens
// at READ time: the latest stored round's raw components are re-ranked
// with the strategy's own parameters (custom weights, direction mode,
// pattern screens, tiered percentiles). With default parameters the
// read-time ranking reproduces the stored official board exactly — the
// replay gate in selection_replay_test.go pins that against production
// rounds.
//
// All parameters are optional; an unset parameter is today's behavior.
// ============================================================================

// Direction modes for SelectionParams.Direction.
const (
	DirectionBoth           = "both"
	DirectionLongOnly       = "long_only"
	DirectionLongShortSplit = "long_short_split"
)

// Pattern tags (P30 design §三). Thresholds are named constants below —
// v1 does not expose them to users. Percentiles are pooled by default,
// tier-internal when tiered percentiles are enabled.
const (
	PatternStrongBreakout    = "strong_breakout"
	PatternTrendContinuation = "trend_continuation"
	PatternOversoldBounce    = "oversold_bounce"
	PatternSqueezeSetup      = "squeeze_setup"
	PatternOverheated        = "overheated"
)

// Pattern thresholds (percentile space, 0-1). strong_breakout requires
// the OI percentile as a resonance check on purpose: alt 24h momentum is
// easily polluted by a single pump candle, OI must confirm.
const (
	breakoutMom24PctMin     = 0.80
	breakoutOIPctMin        = 0.70
	trendPctMin             = 0.60
	oversoldMom24PctMax     = 0.15
	oversoldVolPctMin       = 0.60
	squeezeVolPctMax        = 0.20
	squeezeOIPctMin         = 0.70
	overheatedMom24PctMin   = 0.90
	overheatedFundingPctMin = 0.90
)

// IncludePatterns lists the tags acting as include screens (a candidate
// must match at least one checked). Overheated is NOT an include screen:
// it is an exclusion, controlled by SelectionParams.ExcludeOverheated,
// and is only ever recorded as a data tag.
var IncludePatterns = []string{
	PatternStrongBreakout,
	PatternTrendContinuation,
	PatternOversoldBounce,
	PatternSqueezeSetup,
}

// IsKnownPattern reports whether tag is one of the five preset patterns.
func IsKnownPattern(tag string) bool {
	switch tag {
	case PatternStrongBreakout, PatternTrendContinuation, PatternOversoldBounce,
		PatternSqueezeSetup, PatternOverheated:
		return true
	}
	return false
}

// SelectionParams carries one strategy's ai500 advanced settings. The
// zero value is the global default behavior in every respect.
type SelectionParams struct {
	// Weights overrides DefaultScoreWeights when non-nil. The engine
	// renormalizes over available components, as with the defaults.
	Weights *ScoreWeights
	// Direction: "" or DirectionBoth (default), DirectionLongOnly,
	// DirectionLongShortSplit.
	Direction string
	// IncludePatterns: when non-empty, a candidate must match at least
	// one of these tags to be selected. Never auto-relaxed: if fewer
	// than the limit match, only the matches are returned.
	IncludePatterns []string
	// ExcludeOverheated drops candidates matching the overheated tag.
	ExcludeOverheated bool
	// Tiered computes percentiles within liquidity tiers (majors = top
	// MajorsTierSize by liquidity, alts = the rest) for BOTH scoring
	// and pattern checks. Default false = pooled percentiles.
	Tiered bool
}

// IsDefault reports whether the params reproduce today's behavior
// exactly (global weights, pooled percentiles, both directions, no
// pattern screens).
func (p SelectionParams) IsDefault() bool {
	return p.Weights == nil &&
		(p.Direction == "" || p.Direction == DirectionBoth) &&
		len(p.IncludePatterns) == 0 && !p.ExcludeOverheated && !p.Tiered
}

func (p SelectionParams) weights() ScoreWeights {
	if p.Weights != nil {
		return *p.Weights
	}
	return DefaultScoreWeights
}

// SelectedCoin is one read-time selection result: the symbol, its score
// under the strategy's parameters, every pattern tag it matched (data
// for the signal scorer), and which board side it came from.
type SelectedCoin struct {
	Symbol string
	Score  float64
	Tags   []string // matched pattern tags, in IncludePatterns order, overheated last
	Side   string   // "long" | "short"
}

// rankedCoin is the internal scored candidate before direction handling.
type rankedCoin struct {
	symbol     string
	score      float64
	tags       []string // all matched tags (include patterns + overheated)
	overheated bool
	mom24Raw   float64
}

// matchPatterns evaluates the five preset patterns for one feature
// against its percentile row. Optional factors that are unavailable
// simply cannot satisfy a pattern that needs them.
func matchPatterns(f symbolFeatures, pcts factorPcts, i int) (tags []string, overheated bool) {
	if pcts.mom24[i] >= breakoutMom24PctMin && f.oiDelta1h != nil && pcts.oi[i] >= breakoutOIPctMin {
		tags = append(tags, PatternStrongBreakout)
	}
	if f.momentum1h != nil && *f.momentum1h > 0 && f.momentum24h > 0 &&
		pcts.mom1h[i] >= trendPctMin && pcts.mom24[i] >= trendPctMin {
		tags = append(tags, PatternTrendContinuation)
	}
	if pcts.mom24[i] <= oversoldMom24PctMax && pcts.vol[i] >= oversoldVolPctMin {
		tags = append(tags, PatternOversoldBounce)
	}
	if pcts.vol[i] <= squeezeVolPctMax && f.oiDelta1h != nil && pcts.oi[i] >= squeezeOIPctMin {
		tags = append(tags, PatternSqueezeSetup)
	}
	if pcts.mom24[i] >= overheatedMom24PctMin && pcts.funding[i] >= overheatedFundingPctMin {
		tags = append(tags, PatternOverheated)
		overheated = true
	}
	return tags, overheated
}

// SelectFromSnapshots ranks one snapshot round under the given params
// and returns up to limit selected coins. It is the pure core of
// Provider.SelectAI500Coins and the unit the regression gate exercises.
func SelectFromSnapshots(current []SymbolSnapshot, priceDelta1hPct, oiDelta1hPct map[string]float64, params SelectionParams, limit int) []SelectedCoin {
	if limit <= 0 {
		return nil
	}
	features := extractFeatures(current, priceDelta1hPct, oiDelta1hPct, DefaultScoreConfig.MinQuoteVolume)
	if len(features) == 0 {
		return nil
	}
	pcts := computeFactorPcts(features, params.Tiered)
	w := params.weights()

	ranked := make([]rankedCoin, 0, len(features))
	for i, f := range features {
		score, ok := weightedScore(f, pcts, i, w)
		if !ok {
			continue
		}
		tags, overheated := matchPatterns(f, pcts, i)
		ranked = append(ranked, rankedCoin{
			symbol: f.symbol, score: score, tags: tags,
			overheated: overheated, mom24Raw: f.momentum24h,
		})
	}
	sort.Slice(ranked, func(a, b int) bool {
		if ranked[a].score != ranked[b].score {
			return ranked[a].score > ranked[b].score
		}
		return ranked[a].symbol < ranked[b].symbol
	})

	// Screens: overheated exclusion, then the include-pattern screen.
	// Both only remove candidates; a shortfall is returned as-is.
	if params.ExcludeOverheated {
		kept := ranked[:0]
		for _, c := range ranked {
			if !c.overheated {
				kept = append(kept, c)
			}
		}
		ranked = kept
	}
	if len(params.IncludePatterns) > 0 {
		want := make(map[string]bool, len(params.IncludePatterns))
		for _, tag := range params.IncludePatterns {
			want[tag] = true
		}
		kept := ranked[:0]
		for _, c := range ranked {
			for _, tag := range c.tags {
				if want[tag] {
					kept = append(kept, c)
					break
				}
			}
		}
		ranked = kept
	}

	toSelected := func(c rankedCoin, side string) SelectedCoin {
		return SelectedCoin{Symbol: c.symbol, Score: c.score, Tags: c.tags, Side: side}
	}

	switch params.Direction {
	case DirectionLongOnly:
		out := make([]SelectedCoin, 0, limit)
		for _, c := range ranked {
			if c.mom24Raw <= 0 {
				continue
			}
			out = append(out, toSelected(c, "long"))
			if len(out) >= limit {
				break
			}
		}
		return out
	case DirectionLongShortSplit:
		longN := (limit + 1) / 2 // odd remainder goes to the long board
		shortN := limit - longN
		if longN > len(ranked) {
			longN = len(ranked)
		}
		if shortN > len(ranked)-longN {
			shortN = len(ranked) - longN
		}
		out := make([]SelectedCoin, 0, longN+shortN)
		for _, c := range ranked[:longN] {
			out = append(out, toSelected(c, "long"))
		}
		for _, c := range ranked[len(ranked)-shortN:] {
			out = append(out, toSelected(c, "short"))
		}
		return out
	default: // both
		out := make([]SelectedCoin, 0, limit)
		for _, c := range ranked {
			out = append(out, toSelected(c, "long"))
			if len(out) >= limit {
				break
			}
		}
		return out
	}
}

// deriveRoundDeltas re-derives the ~1h price and OI change percentages
// for a stored round from the stored batch nearest to (round - 1h). It
// mirrors Service.deriveHourDeltas, except the cold-start guard is
// round-relative (prev batch younger than 30 minutes against the ROUND,
// not the wall clock) so historical rounds replay identically.
func deriveRoundDeltas(round, prev []store.MarketSnapshot) (pricePct, oiPct map[string]float64) {
	if len(prev) == 0 {
		return nil, nil
	}
	roundAt, prevAt := batchTime(round), batchTime(prev)
	if prevAt.Equal(roundAt) || roundAt.Sub(prevAt) < 30*time.Minute {
		return nil, nil
	}
	prevIdx := snapshotIndex(prev)
	pricePct = make(map[string]float64)
	oiPct = make(map[string]float64)
	for i := range round {
		cur := &round[i]
		old, ok := prevIdx[cur.Symbol]
		if !ok {
			continue
		}
		if old.LastPrice > 0 {
			pricePct[cur.Symbol] = (cur.LastPrice/old.LastPrice - 1) * 100
		}
		if cur.OpenInterest != nil && old.OpenInterest != nil && *old.OpenInterest > 0 {
			oiPct[cur.Symbol] = (*cur.OpenInterest - *old.OpenInterest) / *old.OpenInterest * 100
		}
	}
	return pricePct, oiPct
}

// snapshotsToUniverse converts stored rows back into the fetcher's
// in-memory snapshot shape for scoring.
func snapshotsToUniverse(rows []store.MarketSnapshot) []SymbolSnapshot {
	out := make([]SymbolSnapshot, len(rows))
	for i, r := range rows {
		out[i] = SymbolSnapshot{
			Symbol:          r.Symbol,
			LastPrice:       r.LastPrice,
			PriceChangePct:  r.PriceChangePct,
			QuoteVolume:     r.QuoteVolume,
			Volume:          r.Volume,
			HighPrice:       r.HighPrice,
			LowPrice:        r.LowPrice,
			MarkPrice:       r.MarkPrice,
			FundingRate:     r.FundingRate,
			OpenInterest:    r.OpenInterest,
			OpenInterestVal: r.OpenInterestVal,
			CapturedAt:      r.CapturedAt,
		}
	}
	return out
}

// SelectAI500Coins performs one strategy's ai500 candidate selection
// against the latest stored snapshot round, recomputing the ranking
// from the round's raw components with the strategy's parameters.
// An empty result is a normal condition (no snapshot yet, or pattern
// screens matched nothing), not an error.
func (p *Provider) SelectAI500Coins(params SelectionParams, limit int) ([]SelectedCoin, error) {
	if p.repo == nil {
		return []SelectedCoin{}, nil
	}
	latest, err := p.repo.LatestSnapshots()
	if err != nil {
		return nil, err
	}
	if len(latest) == 0 {
		return []SelectedCoin{}, nil
	}
	roundAt := batchTime(latest)
	var priceDelta, oiDelta map[string]float64
	if prev, err := p.repo.SnapshotsNear(roundAt.Add(-time.Hour)); err == nil {
		priceDelta, oiDelta = deriveRoundDeltas(latest, prev)
	}
	selected := SelectFromSnapshots(snapshotsToUniverse(latest), priceDelta, oiDelta, params, limit)
	if selected == nil {
		selected = []SelectedCoin{}
	}
	if (len(params.IncludePatterns) > 0 || params.ExcludeOverheated) && len(selected) < limit {
		log.Printf("ai500 selection: pattern screens left %d of %d requested candidates (no auto-relax)", len(selected), limit)
	}
	return selected, nil
}
