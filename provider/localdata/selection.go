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
	// PatternTopGainer (P31): the round's top-3 coins by raw 24h price
	// change, gain strictly positive. Unlike the percentile patterns it
	// is a pool-wide rank, unaffected by the tiered-percentile toggle.
	PatternTopGainer = "top_gainer"
)

// topGainerCount is how many of the round's biggest 24h gainers carry
// the top_gainer tag (P31).
const topGainerCount = 3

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
// and is only ever recorded as a data tag. TopGainer is both: it can be
// an include screen AND an exclusion (SelectionParams.ExcludeTopGainer);
// when both are set the exclusion wins, because exclusions run first.
var IncludePatterns = []string{
	PatternStrongBreakout,
	PatternTrendContinuation,
	PatternOversoldBounce,
	PatternSqueezeSetup,
	PatternTopGainer,
}

// IsKnownPattern reports whether tag is one of the preset patterns.
func IsKnownPattern(tag string) bool {
	switch tag {
	case PatternStrongBreakout, PatternTrendContinuation, PatternOversoldBounce,
		PatternSqueezeSetup, PatternOverheated, PatternTopGainer:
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
	// ExcludeTopGainer drops candidates carrying the top_gainer tag
	// (P31). Exclusions run before the include screen, so when
	// top_gainer is ALSO checked as an include pattern the exclusion
	// wins and no top-gainer can be selected.
	ExcludeTopGainer bool
	// Tiered computes percentiles within liquidity tiers (majors = top
	// MajorsTierSize by liquidity, alts = the rest) for BOTH scoring
	// and pattern checks. Default false = pooled percentiles.
	Tiered bool
	// MinOIValueUSD is the open-interest value floor (P39): a candidate
	// whose sampled OI value (OI x mark price, USDT) is below the floor
	// is screened out BEFORE the limit is taken, so board slots refill
	// from passing coins. Zero = DefaultMinOIValueUSD; a negative value
	// disables the screen. A candidate with no OI sample is never
	// screened out (missing data must not empty the list — the same
	// exemption the kernel fetch gate has always applied).
	MinOIValueUSD float64
	// FunnelMode (P46-2): enables the Stage 1 coarse funnel (absolute
	// momentum corridor, CLV range location, raised $10M/$8M floors,
	// and CoinFlow CVD divergence filter). Default false = exact
	// pre-P46 behavior.
	FunnelMode bool

	// FunnelV2Mode enables the revised AI500 Stage 0 (breadth regime) +
	// Stage 1 (directional long/short corridors, ReachScore ranking,
	// hysteresis & cooldowns) per AI500-FUNNEL-OPUS-REVIEW-0101 §5.
	// Default false = legacy behavior. All thresholds [UNVALIDATED].
	FunnelV2Mode       bool
	FunnelLongEnabled  bool
	FunnelShortEnabled bool
	FunnelRegimeGate   bool
	FunnelPoolDepth    int      // per-side Stage 1 depth; 0 = auto by regime (12 trend, 6 CHOP/probe)
	FunnelSendQuota    int      // Stage 2 send-to-LLM quota; 0 = auto (UP 1L+1S, DOWN 1L+1S, CHOP 1L+1S), 1 = trend-only (UP 1L, DOWN 1S, CHOP 1L+1S), 2..8 = UP (N-1)L+1S, DOWN 1L+(N-1)S, CHOP ceil(N/2)L+ceil(N/2)S capped by pool
	ExcludedSymbols    []string // pre-excluded symbols so Stage 1 slots fill with tradable coins
}

// DefaultMinOIValueUSD is the OI value floor applied when a strategy
// does not configure one (P39). It replaces the kernel's former
// hard-coded $15M: measured 2026-12-07, $15M sat at roughly the 65th
// percentile of the board-eligible universe (median $8.8M) and removed
// 77% of live candidate instances, while the account's largest
// position notional is ~$900 — the floor's anti-manipulation /
// executability purpose is served at a small multiple of order size.
// $5M matches the board's own quote-volume eligibility scale.
const DefaultMinOIValueUSD = 5_000_000

// ResolveMinOIValueUSD maps a configured floor to the effective one:
// 0 selects the default, a negative value disables the gate (returns
// 0), a positive value is used as-is. Shared by the selection screen
// and the kernel fetch-stage backstop so both layers agree.
func ResolveMinOIValueUSD(v float64) float64 {
	if v == 0 {
		return DefaultMinOIValueUSD
	}
	if v < 0 {
		return 0
	}
	return v
}

// EffectiveMinOIValueUSD returns the effective OI floor in USDT for p,
// raising the unset (0) default from $5M to $8M (FunnelDefaultMinOIValueUSD)
// when FunnelMode is enabled while honoring explicit positive overrides and
// negative disablement (P46 F-09). Shared by Stage 1 and the kernel fetch
// backstop so symbols without pre-sampled snapshot OI (OpenInterestVal == nil,
// rank #81+ by quote volume) are exempted in Stage 1 and checked against the
// identical floor once live OI is fetched.
func (p SelectionParams) EffectiveMinOIValueUSD() float64 {
	if p.MinOIValueUSD < 0 {
		return 0
	}
	if p.MinOIValueUSD > 0 {
		return p.MinOIValueUSD
	}
	if p.FunnelMode || p.FunnelV2Mode {
		return FunnelDefaultMinOIValueUSD
	}
	return DefaultMinOIValueUSD
}

// IsDefault reports whether the params reproduce today's behavior
// exactly (global weights, pooled percentiles, both directions, no
// pattern screens).
func (p SelectionParams) IsDefault() bool {
	return p.Weights == nil &&
		(p.Direction == "" || p.Direction == DirectionBoth) &&
		len(p.IncludePatterns) == 0 && !p.ExcludeOverheated && !p.ExcludeTopGainer && !p.Tiered &&
		p.MinOIValueUSD == 0 && !p.FunnelMode && !p.FunnelV2Mode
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

	// Revised AI500 funnel (Stage 0+1) facts passed downstream to Stage 2
	// gates and decision-log metadata. Populated only when FunnelV2Mode=true.
	Archetype       string
	Regime          string
	RegimeDetail    string
	Mom24hPct       float64
	Mom4hPct        *float64
	Mom1hPct        *float64
	Amp24Pct        float64
	CLV24h          *float64
	Funding8hEquiv  float64
	TakerBuyShare1h *float64
	VolAccel1h      *float64
	LSDivergence    *float64
	NetFlow1hUSD    *float64
}

// rankedCoin is the internal scored candidate before direction handling.
type rankedCoin struct {
	symbol     string
	score      float64
	tags       []string // all matched tags (include patterns + top_gainer + overheated)
	overheated bool
	topGainer  bool
	mom24Raw   float64
	oiValue    *float64 // sampled OI value in USDT (P39); nil when not sampled
}

// topGainerSymbols returns the symbols carrying the top_gainer tag for
// one round: the top topGainerCount coins by raw 24h price change
// (descending, symbol order breaks ties), restricted to strictly
// positive gains — in a round where everything fell there are no top
// gainers. The rank is pool-wide; the tiered toggle does not affect it.
func topGainerSymbols(features []symbolFeatures) map[string]bool {
	idx := make([]int, len(features))
	for i := range features {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool {
		fa, fb := features[idx[a]], features[idx[b]]
		if fa.momentum24h != fb.momentum24h {
			return fa.momentum24h > fb.momentum24h
		}
		return fa.symbol < fb.symbol
	})
	out := make(map[string]bool, topGainerCount)
	for _, i := range idx {
		if len(out) >= topGainerCount {
			break
		}
		if features[i].momentum24h <= 0 {
			break
		}
		out[features[i].symbol] = true
	}
	return out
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
	return selectFromSnapshotsWithFlow(current, priceDelta1hPct, oiDelta1hPct, nil, params, limit)
}

func selectFromSnapshotsWithFlow(current []SymbolSnapshot, priceDelta1hPct, oiDelta1hPct map[string]float64, flowHints map[string]*flowHint, params SelectionParams, limit int) []SelectedCoin {
	if limit <= 0 {
		return nil
	}
	// P46 F-04: compute features, cross-sectional percentiles, top_gainer,
	// overheated, and pattern tags on the FULL eligible universe BEFORE
	// applying the Stage-1 funnel filter so production pattern/exclusion
	// flags behave identically to non-funnel mode.
	features := extractFeatures(current, priceDelta1hPct, oiDelta1hPct, DefaultScoreConfig.MinQuoteVolume)
	if len(features) == 0 {
		return nil
	}
	pcts := computeFactorPcts(features, params.Tiered)
	w := params.weights()
	gainers := topGainerSymbols(features)

	var funnelSide map[string]string
	if params.FunnelMode {
		_, funnelSide = filterSnapshotsForFunnel(current, priceDelta1hPct, oiDelta1hPct, flowHints, params)
		if len(funnelSide) == 0 {
			return nil
		}
	}

	ranked := make([]rankedCoin, 0, len(features))
	for i, f := range features {
		var (
			score float64
			ok    bool
		)
		if funnelSide != nil {
			side := funnelSide[f.symbol]
			if side == "" {
				continue
			}
			if side == "short" {
				score, ok = funnelShortScore(f, pcts, i, w)
			} else {
				score, ok = weightedScore(f, pcts, i, w)
			}
		} else {
			score, ok = weightedScore(f, pcts, i, w)
		}
		if !ok {
			continue
		}
		tags, overheated := matchPatterns(f, pcts, i)
		topGainer := gainers[f.symbol]
		if topGainer {
			// Tag order: include patterns first, top_gainer next,
			// overheated stays last.
			if overheated {
				tags = append(tags[:len(tags)-1], PatternTopGainer, PatternOverheated)
			} else {
				tags = append(tags, PatternTopGainer)
			}
		}
		ranked = append(ranked, rankedCoin{
			symbol: f.symbol, score: score, tags: tags,
			overheated: overheated, topGainer: topGainer, mom24Raw: f.momentum24h,
			oiValue: f.oiValue,
		})
	}
	if len(ranked) == 0 {
		// P32/#80: an empty ranking here means no coin had a
		// positive-weight available factor (e.g. all weights zero, or
		// an OI-only config on a cold start with no OI samples). That
		// used to surface as a silently empty selection.
		log.Printf("ai500 selection: no scoreable candidates — no positive-weight factor was available for any of %d symbols (weights %+v)", len(features), w)
	}
	sort.Slice(ranked, func(a, b int) bool {
		if ranked[a].score != ranked[b].score {
			return ranked[a].score > ranked[b].score
		}
		return ranked[a].symbol < ranked[b].symbol
	})

	// P39 / F-09: the OI value floor runs as a screen at selection time
	// (before the limit), using EffectiveMinOIValueUSD ($8M default under
	// FunnelMode, $5M default otherwise). Unsampled OI (nil) is exempt,
	// mirroring the kernel fetch-stage backstop.
	if floor := params.EffectiveMinOIValueUSD(); floor > 0 {
		kept := ranked[:0]
		dropped := 0
		for _, c := range ranked {
			if c.oiValue != nil && *c.oiValue < floor {
				dropped++
				continue
			}
			kept = append(kept, c)
		}
		if dropped > 0 {
			log.Printf("ai500 selection: OI value floor $%.0f removed %d of %d candidates", floor, dropped, len(ranked))
		}
		ranked = kept
	}

	// Screens: exclusions (overheated, top_gainer), then the
	// include-pattern screen. Exclusions run first, so a tag checked as
	// both include and exclude (only possible for top_gainer) is won by
	// the exclusion. Both only remove candidates; a shortfall is
	// returned as-is.
	if params.ExcludeOverheated || params.ExcludeTopGainer {
		kept := ranked[:0]
		for _, c := range ranked {
			if params.ExcludeOverheated && c.overheated {
				continue
			}
			if params.ExcludeTopGainer && c.topGainer {
				continue
			}
			kept = append(kept, c)
		}
		ranked = kept
	}
	if len(params.IncludePatterns) > 0 {
		want := make(map[string]bool, len(params.IncludePatterns))
		for _, tag := range params.IncludePatterns {
			// P32/#79: 'overheated' is an exclude-only risk flag by
			// design (P30); the config layer already strips it from
			// includes, and the core now does the same so a hand-built
			// params value cannot select FOR overheating.
			if tag == PatternOverheated {
				log.Printf("ai500 selection: 'overheated' is exclude-only and was dropped from include patterns")
				continue
			}
			want[tag] = true
		}
		// If every include was dropped (e.g. only 'overheated'), the
		// screen is empty and does not filter at all.
		if len(want) > 0 {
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
		out := make([]SelectedCoin, 0, limit)
		used := make(map[string]bool, len(ranked))
		// P32/#28: both boards respect the momentum sign, exactly
		// like DirectionLongOnly does for longs. The old code took
		// the top-ranked coins as longs regardless of sign and the
		// lowest composite scores as shorts — typically illiquid,
		// low-volatility coins, possibly with POSITIVE momentum,
		// i.e. it could short confirmed breakouts. A board that
		// cannot fill from sign-consistent candidates returns a
		// shortfall (never silently widened, per the P30 rule).
		for _, c := range ranked {
			if len(out) >= longN {
				break
			}
			if funnelSide != nil {
				if funnelSide[c.symbol] != "long" {
					continue
				}
			} else if c.mom24Raw <= 0 {
				continue
			}
			out = append(out, toSelected(c, "long"))
			used[c.symbol] = true
		}
		shorts := 0
		if funnelSide != nil {
			// P46 F-05: funnel shorts carry direction-aware funnelShortScore
			// sorted best-first, so walk forward to select highest-quality
			// distribution / downtrend shorts first.
			for _, c := range ranked {
				if shorts >= shortN {
					break
				}
				if used[c.symbol] || funnelSide[c.symbol] != "short" {
					continue
				}
				out = append(out, toSelected(c, "short"))
				shorts++
			}
		} else {
			for i := len(ranked) - 1; i >= 0 && shorts < shortN; i-- {
				c := ranked[i]
				if used[c.symbol] || c.mom24Raw >= 0 {
					continue
				}
				out = append(out, toSelected(c, "short"))
				shorts++
			}
		}
		return out
	default: // both
		out := make([]SelectedCoin, 0, limit)
		for _, c := range ranked {
			side := "long"
			if funnelSide != nil && funnelSide[c.symbol] != "" {
				side = funnelSide[c.symbol]
			} else if c.mom24Raw < 0 {
				side = "short"
			}
			out = append(out, toSelected(c, side))
			if len(out) >= limit {
				break
			}
		}
		return out
	}
}

// deriveRoundDeltas re-derives the ~1h price and OI change percentages
// for a stored round from the stored batch nearest to (round - 1h). It
// enforces [30m, 90m] around 1h so neither cold-start batches nor >90m
// outage gaps are mislabeled as a 1h move.
func deriveRoundDeltas(round, prev []store.MarketSnapshot) (pricePct, oiPct map[string]float64) {
	if len(prev) == 0 {
		return nil, nil
	}
	roundAt, prevAt := batchTime(round), batchTime(prev)
	age := roundAt.Sub(prevAt)
	if prevAt.Equal(roundAt) || age < 30*time.Minute || age > 90*time.Minute {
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

const maxAI500SnapshotAge = 15 * time.Minute

// SelectAI500Coins performs one strategy's ai500 candidate selection
// against the latest stored snapshot round, recomputing the ranking
// from the round's raw components with the strategy's parameters.
// An empty result is a normal condition (no snapshot yet, stale >15m
// snapshot, or pattern screens matched nothing), not an error.
func (p *Provider) SelectAI500Coins(params SelectionParams, limit int) ([]SelectedCoin, error) {
	if p.repo == nil {
		return []SelectedCoin{}, nil
	}
	if params.FunnelV2Mode {
		rep, err := p.SelectAI500Funnel(params)
		if err != nil {
			return nil, err
		}
		if rep == nil || len(rep.LiveCoins) == 0 {
			return []SelectedCoin{}, nil
		}
		return rep.LiveCoins, nil
	}
	latest, err := p.repo.LatestSnapshots()
	if err != nil {
		return nil, err
	}
	if len(latest) == 0 {
		return []SelectedCoin{}, nil
	}
	roundAt := batchTime(latest)
	if age := p.nowUTC().Sub(roundAt); age > maxAI500SnapshotAge {
		log.Printf("ai500 selection: latest snapshot %s is stale (%s > %s); returning empty board",
			roundAt.UTC().Format(time.RFC3339), age.Round(time.Second), maxAI500SnapshotAge)
		return []SelectedCoin{}, nil
	}
	var priceDelta, oiDelta map[string]float64
	if prev, err := p.repo.SnapshotsNear(roundAt.Add(-time.Hour)); err == nil {
		priceDelta, oiDelta = deriveRoundDeltas(latest, prev)
	}
	universe := snapshotsToUniverse(latest)
	var flowHints map[string]*flowHint
	if params.FunnelMode {
		// Pre-filter symbols cheaply by quote volume before reading flow rows.
		syms := make([]string, 0, len(universe))
		for _, s := range universe {
			if s.LastPrice > 0 && s.QuoteVolume >= FunnelMinQuoteVolume {
				syms = append(syms, s.Symbol)
			}
		}
		flowHints = p.loadFunnelFlowHints(syms, roundAt)
	}
	selected := selectFromSnapshotsWithFlow(universe, priceDelta, oiDelta, flowHints, params, limit)
	if selected == nil {
		selected = []SelectedCoin{}
	}
	if len(selected) < limit {
		// P32/#80: ANY shortfall is logged, not only screen-caused
		// ones — an empty or short selection must never be silent.
		if len(params.IncludePatterns) > 0 || params.ExcludeOverheated || params.ExcludeTopGainer {
			log.Printf("ai500 selection: pattern screens left %d of %d requested candidates (no auto-relax)", len(selected), limit)
		} else {
			log.Printf("ai500 selection: only %d of %d requested candidates available", len(selected), limit)
		}
	}
	return selected, nil
}
