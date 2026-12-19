package localdata

import (
	"math"
	"sort"
)

// ============================================================================
// Local AI500 scoring
//
// The deleted upstream AI500 feed published a proprietary "AI score"
// (0-100) per coin. No public description of its formula exists, so the
// local replacement uses a transparent, deterministic composite of public
// market factors instead. Every factor is converted to a cross-sectional
// percentile (0-1) across the eligible universe, then combined with the
// weights below. Tune the board by editing ScoreWeights / ScoreConfig —
// there are no other knobs and no hidden state.
//
// Factors:
//   Liquidity   — log10 of 24h quote (USDT) volume. Deep books first.
//   Momentum24h — 24h price change %. Trend strength over the day window.
//   Momentum1h  — ~1h price change % from snapshot history (optional:
//                 absent on cold start, the remaining weights renormalize).
//   OIDelta1h   — open-interest change % over ~1h from snapshot history
//                 (optional for the same reason; only OI-sampled symbols
//                 — the top ScoreConfig.OICandidateLimit by volume — can
//                 have it).
//   Volatility  — 24h range % ((high-low)/last). Some movement is wanted;
//                 dead coins score low here.
// ============================================================================

// ScoreWeights are the relative importances of the scoring factors. They
// are renormalized per symbol over the factors actually available, so a
// missing optional factor never silently zeroes a coin.
type ScoreWeights struct {
	Liquidity   float64
	Momentum24h float64
	Momentum1h  float64
	OIDelta1h   float64
	Volatility  float64
}

// DefaultScoreWeights is the shipped weighting.
//
// Rebalanced 2026-12-06 on the basis of the live evaluation of the first
// 270 production snapshot rounds (AI500-LIVE-EVAL-20261206): the original
// weights were inverted against the evidence — liquidity (0.30) had a
// negative forward-return IC (−0.046 @+60m) and volatility (0.15) earned
// nothing (−0.002 @+60m, −0.050 @+240m), while 24h momentum (+0.038/+0.042)
// and OI delta (+0.017/+0.053) were the only components carrying
// information. Liquidity keeps its role as the $5M eligibility gate
// (ScoreConfig.MinQuoteVolume) but is demoted as a ranking factor. The
// evaluation's stated set (0.10/0.35/0.10/0.30/0.05) sums to 0.90; that is
// immaterial here because ScoreSnapshots renormalizes per symbol over the
// factors actually available — only the ratios matter. Note the new
// weights are an in-sample fit to a single 22.6h market regime; the user
// approved shipping them, with the multi-week per-source tracker
// comparison as the out-of-sample arbiter.
var DefaultScoreWeights = ScoreWeights{
	Liquidity:   0.10,
	Momentum24h: 0.35,
	Momentum1h:  0.10,
	OIDelta1h:   0.30,
	Volatility:  0.05,
}

// ScoreConfig controls eligibility and board size.
type ScoreConfig struct {
	Weights        ScoreWeights
	MinQuoteVolume float64 // 24h USDT volume floor for board eligibility
	PoolSize       int     // maximum board size (ranked by score)
}

// DefaultScoreConfig is the shipped configuration.
var DefaultScoreConfig = ScoreConfig{
	Weights:        DefaultScoreWeights,
	MinQuoteVolume: 5_000_000, // $5M 24h quote volume
	PoolSize:       50,
}

// ScoredCoin is one symbol's scoring result.
type ScoredCoin struct {
	Symbol string
	Score  float64 // 0-100
}

// symbolFeatures carries the raw factor inputs for one symbol. A nil
// pointer marks an unavailable optional factor.
type symbolFeatures struct {
	symbol      string
	liquidity   float64  // log10 quote volume
	momentum24h float64  // %
	momentum1h  *float64 // %
	oiDelta1h   *float64 // %
	volatility  float64  // %
	funding     float64  // last funding rate (decimal); always available
	oiValue     *float64 // open interest value in USDT (P39); nil when the symbol was not OI-sampled
}

// ScoreSnapshots ranks the eligible universe of one snapshot batch.
//
//   - current: the latest snapshot batch.
//   - priceDelta1hPct: per-symbol ~1h price change % derived from snapshot
//     history (may be nil/partial).
//   - oiDelta1hPct: per-symbol ~1h OI change % derived from snapshot
//     history (may be nil/partial).
//
// The result is sorted by score descending (ties broken by symbol for
// determinism) and truncated to cfg.PoolSize.
// extractFeatures converts one snapshot batch into scoring features,
// applying the eligibility gate (positive price, quote volume at or above
// minQuoteVolume). Shared by the write-time board computation and the
// read-time per-strategy selection (P30) so both see identical inputs.
func extractFeatures(current []SymbolSnapshot, priceDelta1hPct, oiDelta1hPct map[string]float64, minQuoteVolume float64) []symbolFeatures {
	features := make([]symbolFeatures, 0, len(current))
	for _, s := range current {
		if s.LastPrice <= 0 || s.QuoteVolume < minQuoteVolume {
			continue
		}
		f := symbolFeatures{
			symbol:      s.Symbol,
			liquidity:   math.Log10(math.Max(s.QuoteVolume, 1)),
			momentum24h: s.PriceChangePct,
			volatility:  (s.HighPrice - s.LowPrice) / s.LastPrice * 100,
			funding:     s.FundingRate,
			oiValue:     s.OpenInterestVal,
		}
		if v, ok := priceDelta1hPct[s.Symbol]; ok {
			vv := v
			f.momentum1h = &vv
		}
		if v, ok := oiDelta1hPct[s.Symbol]; ok {
			vv := v
			f.oiDelta1h = &vv
		}
		features = append(features, f)
	}
	return features
}

// factorPcts holds the per-feature percentile arrays (index-aligned with
// the features slice they were computed from).
type factorPcts struct {
	liq, mom24, vol, mom1h, oi, funding []float64
}

// computeFactorPcts computes every factor's percentiles. Pooled mode
// (tiered=false) ranks each factor across the whole eligible universe —
// the historical behavior. Tiered mode ranks within liquidity tiers
// (see tierSplit), for both scoring and pattern checks (P30).
func computeFactorPcts(features []symbolFeatures, tiered bool) factorPcts {
	get := func(sel func(symbolFeatures) (float64, bool)) []float64 {
		if !tiered {
			return percentiles(features, sel)
		}
		out := make([]float64, len(features))
		for _, tier := range tierSplit(features) {
			for idx, pct := range percentilesOver(features, tier, sel) {
				out[idx] = pct
			}
		}
		return out
	}
	return factorPcts{
		liq:   get(func(f symbolFeatures) (float64, bool) { return f.liquidity, true }),
		mom24: get(func(f symbolFeatures) (float64, bool) { return f.momentum24h, true }),
		vol:   get(func(f symbolFeatures) (float64, bool) { return f.volatility, true }),
		mom1h: get(func(f symbolFeatures) (float64, bool) {
			if f.momentum1h == nil {
				return 0, false
			}
			return *f.momentum1h, true
		}),
		oi: get(func(f symbolFeatures) (float64, bool) {
			if f.oiDelta1h == nil {
				return 0, false
			}
			return *f.oiDelta1h, true
		}),
		funding: get(func(f symbolFeatures) (float64, bool) { return f.funding, true }),
	}
}

// MajorsTierSize is the number of most-liquid symbols forming the majors
// tier when tiered percentiles are enabled (P30). The tier is deliberately
// coarse: 30 samples make one percentile step ≈ 3.3 points.
const MajorsTierSize = 30

// MinTierSize is the smallest tier that gets its own percentiles
// (P32/#26). Below it, a tier's percentiles degenerate — a 1-coin alt
// tier scores 1.0 on every factor and ranks first — so undersized
// tiers fall back to the pooled cross-section.
const MinTierSize = 10

// tierSplit partitions feature indices into liquidity tiers: the majors
// tier holds the MajorsTierSize most liquid symbols, the alt tier the
// rest. Ordering inside the split is by liquidity descending with symbol
// as the tiebreak, so the split is deterministic. With fewer symbols
// than the tier size, a single tier is returned.
func tierSplit(features []symbolFeatures) [][]int {
	idxs := make([]int, len(features))
	for i := range features {
		idxs[i] = i
	}
	sort.Slice(idxs, func(a, b int) bool {
		fa, fb := features[idxs[a]], features[idxs[b]]
		if fa.liquidity != fb.liquidity {
			return fa.liquidity > fb.liquidity
		}
		return fa.symbol < fb.symbol
	})
	if len(idxs) <= MajorsTierSize {
		return [][]int{idxs}
	}
	if len(idxs)-MajorsTierSize < MinTierSize {
		// P32/#26: the alt tier is too small for meaningful
		// percentiles — pool everything instead of letting the
		// least-liquid handful of coins mint percentile-1.0 scores.
		return [][]int{idxs}
	}
	return [][]int{idxs[:MajorsTierSize], idxs[MajorsTierSize:]}
}

// weightedScore combines one feature's percentiles under the given
// weights. Missing 1h momentum renormalizes around cold-start gaps; when
// f.oiDelta1h is nil (e.g. unsampled #81+ coins), neutral median 0.50 is
// imputed at weight w.OIDelta1h so missing OI never inflates scores.
func weightedScore(f symbolFeatures, pcts factorPcts, i int, w ScoreWeights) (score float64, ok bool) {
	sum, wsum := 0.0, 0.0
	add := func(weight, pct float64, available bool) {
		if !available || weight <= 0 {
			return
		}
		sum += weight * pct
		wsum += weight
	}
	add(w.Liquidity, pcts.liq[i], true)
	add(w.Momentum24h, pcts.mom24[i], true)
	add(w.Volatility, pcts.vol[i], true)
	add(w.Momentum1h, pcts.mom1h[i], f.momentum1h != nil)
	oiPct := pcts.oi[i]
	if f.oiDelta1h == nil {
		oiPct = 0.50
	}
	add(w.OIDelta1h, oiPct, true)
	if wsum == 0 {
		return 0, false
	}
	return 100 * sum / wsum, true
}

func ScoreSnapshots(current []SymbolSnapshot, priceDelta1hPct, oiDelta1hPct map[string]float64, cfg ScoreConfig) []ScoredCoin {
	features := extractFeatures(current, priceDelta1hPct, oiDelta1hPct, cfg.MinQuoteVolume)
	if len(features) == 0 {
		return nil
	}

	pcts := computeFactorPcts(features, false)

	w := cfg.Weights
	scored := make([]ScoredCoin, 0, len(features))
	for i, f := range features {
		score, ok := weightedScore(f, pcts, i, w)
		if !ok {
			continue
		}
		scored = append(scored, ScoredCoin{Symbol: f.symbol, Score: score})
	}

	sort.Slice(scored, func(i, j int) bool {
		if scored[i].Score != scored[j].Score {
			return scored[i].Score > scored[j].Score
		}
		return scored[i].Symbol < scored[j].Symbol
	})
	if cfg.PoolSize > 0 && len(scored) > cfg.PoolSize {
		scored = scored[:cfg.PoolSize]
	}
	return scored
}

// percentiles maps each feature to its cross-sectional percentile in (0, 1]:
// the largest value scores 1.0. Ordering is fully deterministic — values
// sort ascending with symbol as the tiebreak. Unavailable features get 0
// and are excluded by the caller via the availability flag.
//
// P32/#27: tied values share the AVERAGE of the ranks they span.
// The old code assigned strictly increasing ranks inside a tie block
// (broken by symbol name), so identical funding rates received
// different percentiles and the 0.90 overheated funding gate depended
// on spelling.
func percentiles(features []symbolFeatures, get func(symbolFeatures) (float64, bool)) []float64 {
	type entry struct {
		idx   int
		value float64
	}
	entries := make([]entry, 0, len(features))
	for i, f := range features {
		if v, ok := get(f); ok {
			entries = append(entries, entry{idx: i, value: v})
		}
	}
	sort.Slice(entries, func(a, b int) bool {
		if entries[a].value != entries[b].value {
			return entries[a].value < entries[b].value
		}
		return features[entries[a].idx].symbol < features[entries[b].idx].symbol
	})
	out := make([]float64, len(features))
	n := float64(len(entries))
	for i := 0; i < len(entries); {
		j := i
		for j+1 < len(entries) && entries[j+1].value == entries[i].value {
			j++
		}
		avgRank := float64(i+1+j+1) / 2 // average of 1-based ranks i+1..j+1
		for k := i; k <= j; k++ {
			out[entries[k].idx] = avgRank / n
		}
		i = j + 1
	}
	return out
}

// percentilesOver is percentiles() restricted to an index subset (one
// liquidity tier): ranks are computed among the subset's available
// entries only, with the same (value, symbol) ordering. Returns a map
// from feature index to percentile; unavailable features are absent.
func percentilesOver(features []symbolFeatures, idxs []int, get func(symbolFeatures) (float64, bool)) map[int]float64 {
	type entry struct {
		idx   int
		value float64
	}
	entries := make([]entry, 0, len(idxs))
	for _, i := range idxs {
		if v, ok := get(features[i]); ok {
			entries = append(entries, entry{idx: i, value: v})
		}
	}
	sort.Slice(entries, func(a, b int) bool {
		if entries[a].value != entries[b].value {
			return entries[a].value < entries[b].value
		}
		return features[entries[a].idx].symbol < features[entries[b].idx].symbol
	})
	out := make(map[int]float64, len(entries))
	n := float64(len(entries))
	// Average-rank ties, same as percentiles() (P32/#27).
	for i := 0; i < len(entries); {
		j := i
		for j+1 < len(entries) && entries[j+1].value == entries[i].value {
			j++
		}
		avgRank := float64(i+1+j+1) / 2
		for k := i; k <= j; k++ {
			out[entries[k].idx] = avgRank / n
		}
		i = j + 1
	}
	return out
}
