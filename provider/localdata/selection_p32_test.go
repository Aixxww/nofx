package localdata

import (
	"fmt"
	"math"
	"testing"
)

// P32 regression tests for the selection-core findings (#26/#27/#28/
// #79/#80) from the agy pre-merge review.

// #27: tied raw values share the average of the ranks they span, so
// lexicographic/symbol order can no longer decide percentile-based
// gates (e.g. the overheated funding threshold) for tied coins.
func TestP32PercentilesAverageRankTies(t *testing.T) {
	vals := []float64{10, 20, 20, 20, 30}
	features := make([]symbolFeatures, len(vals))
	for i, v := range vals {
		features[i] = symbolFeatures{symbol: fmt.Sprintf("C%d", i), momentum24h: v}
	}
	pcts := percentiles(features, func(f symbolFeatures) (float64, bool) {
		return f.momentum24h, true
	})
	want := []float64{0.2, 0.6, 0.6, 0.6, 1.0}
	for i := range want {
		if math.Abs(pcts[i]-want[i]) > 1e-9 {
			t.Fatalf("pct[%d] = %v, want %v (average-rank ties)", i, pcts[i], want[i])
		}
	}
}

// #26: when the alt tier would hold fewer than MinTierSize coins, the
// split falls back to a single pooled tier instead of emitting
// percentile artifacts from a handful of coins.
func TestP32TierSplitFallsBackBelowMinTierSize(t *testing.T) {
	mk := func(n int) []symbolFeatures {
		features := make([]symbolFeatures, n)
		for i := range features {
			features[i] = symbolFeatures{symbol: fmt.Sprintf("C%02d", i), liquidity: float64(i + 1)}
		}
		return features
	}
	// 34 coins: 30 majors + 4 alts (< MinTierSize) → one pooled tier.
	tiers := tierSplit(mk(34))
	if len(tiers) != 1 || len(tiers[0]) != 34 {
		t.Fatalf("tierSplit(34) = %d tiers (first %d), want 1 pooled tier of 34", len(tiers), len(tiers[0]))
	}
	// 45 coins: 30 majors + 15 alts (>= MinTierSize) → two tiers.
	tiers = tierSplit(mk(45))
	if len(tiers) != 2 {
		t.Fatalf("tierSplit(45) = %d tiers, want 2", len(tiers))
	}
}

// #79: 'overheated' is an exclusion-only pattern (P30 design). Listing
// it as the only include pattern must not silently filter the whole
// board away — the include screen is dropped and the selection matches
// the unscreened one.
func TestP32OverheatedIncludeIsNotAScreen(t *testing.T) {
	universe, pd, oi := fixtureA()
	got := SelectFromSnapshots(universe, pd, oi, SelectionParams{IncludePatterns: []string{"overheated"}}, 5)
	want := SelectFromSnapshots(universe, pd, oi, SelectionParams{}, 5)
	if len(got) == 0 {
		t.Fatal("overheated-only include produced an empty selection")
	}
	if !eqStrings(symbolsOf(got), symbolsOf(want)) {
		t.Fatalf("overheated include = %v, want unscreened %v", symbolsOf(got), symbolsOf(want))
	}
}

// #80: an all-zero weight set has no scorable candidates; the
// selection is empty (and logged upstream) rather than a fabricated
// ranking.
func TestP32AllZeroWeightsSelectNothing(t *testing.T) {
	universe, pd, oi := fixtureA()
	w := ScoreWeights{}
	got := SelectFromSnapshots(universe, pd, oi, SelectionParams{Weights: &w}, 5)
	if len(got) != 0 {
		t.Fatalf("all-zero weights selected %v, want empty", symbolsOf(got))
	}
}

// #28: in long_short_split, a board with no negative-momentum
// candidates returns a long-only shortfall — it never widens the
// short side to positive-momentum coins.
func TestP32SplitShortfallWhenNoNegativeMomentum(t *testing.T) {
	universe := []SymbolSnapshot{
		snap("AAAUSDT", 100, 25, 900_000_000, 110, 90),
		snap("BBBUSDT", 50, 18, 100_000_000, 52, 48),
		snap("CCCUSDT", 10, 12, 10_000_000, 10.2, 9.8),
		snap("DDDUSDT", 20, 8, 50_000_000, 21, 19),
		snap("EEEUSDT", 30, 3, 200_000_000, 31, 29),
	}
	got := SelectFromSnapshots(universe, nil, nil, SelectionParams{Direction: DirectionLongShortSplit}, 5)
	if len(got) != 3 {
		t.Fatalf("split with no short candidates = %v, want 3 longs (shortfall)", symbolsOf(got))
	}
	for _, c := range got {
		if c.Side != "long" {
			t.Fatalf("split emitted side %q for %s with all-positive momentum", c.Side, c.Symbol)
		}
	}
}
