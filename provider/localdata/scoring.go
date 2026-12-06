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
func ScoreSnapshots(current []SymbolSnapshot, priceDelta1hPct, oiDelta1hPct map[string]float64, cfg ScoreConfig) []ScoredCoin {
	features := make([]symbolFeatures, 0, len(current))
	for _, s := range current {
		if s.LastPrice <= 0 || s.QuoteVolume < cfg.MinQuoteVolume {
			continue
		}
		f := symbolFeatures{
			symbol:      s.Symbol,
			liquidity:   math.Log10(math.Max(s.QuoteVolume, 1)),
			momentum24h: s.PriceChangePct,
			volatility:  (s.HighPrice - s.LowPrice) / s.LastPrice * 100,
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
	if len(features) == 0 {
		return nil
	}

	liqPct := percentiles(features, func(f symbolFeatures) (float64, bool) { return f.liquidity, true })
	momPct := percentiles(features, func(f symbolFeatures) (float64, bool) { return f.momentum24h, true })
	volPct := percentiles(features, func(f symbolFeatures) (float64, bool) { return f.volatility, true })
	mom1Pct := percentiles(features, func(f symbolFeatures) (float64, bool) {
		if f.momentum1h == nil {
			return 0, false
		}
		return *f.momentum1h, true
	})
	oiPct := percentiles(features, func(f symbolFeatures) (float64, bool) {
		if f.oiDelta1h == nil {
			return 0, false
		}
		return *f.oiDelta1h, true
	})

	w := cfg.Weights
	scored := make([]ScoredCoin, 0, len(features))
	for i, f := range features {
		sum, wsum := 0.0, 0.0
		add := func(weight, pct float64, available bool) {
			if !available || weight <= 0 {
				return
			}
			sum += weight * pct
			wsum += weight
		}
		add(w.Liquidity, liqPct[i], true)
		add(w.Momentum24h, momPct[i], true)
		add(w.Volatility, volPct[i], true)
		add(w.Momentum1h, mom1Pct[i], f.momentum1h != nil)
		add(w.OIDelta1h, oiPct[i], f.oiDelta1h != nil)
		if wsum == 0 {
			continue
		}
		scored = append(scored, ScoredCoin{Symbol: f.symbol, Score: 100 * sum / wsum})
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
	for rank, e := range entries {
		out[e.idx] = float64(rank+1) / n
	}
	return out
}
