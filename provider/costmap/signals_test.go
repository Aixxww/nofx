package costmap

import (
	"math"
	"testing"
)

// binsScaffold builds an empty 64-bucket grid for mark=100 and lets the
// test paint cost/liq values by bucket centre price proximity.
func binsScaffold(mark float64) []Bin {
	cfg := DefaultConfig
	starts, step := binGrid(mark, cfg)
	bins := make([]Bin, cfg.BinCount)
	for i := range bins {
		bins[i] = Bin{BucketStartPrice: starts[i], BucketEndPrice: starts[i] + step, Px: starts[i] + step/2}
	}
	return bins
}

func setBin(bins []Bin, nearPx float64, lc, sc, ll, sl float64) {
	best, bd := -1, math.Inf(1)
	for i, b := range bins {
		if d := math.Abs(b.Px - nearPx); d < bd {
			bd, best = d, i
		}
	}
	bins[best].LongCost += lc
	bins[best].ShortCost += sc
	bins[best].LongLiq += ll
	bins[best].ShortLiq += sl
}

func TestTrappedLongHeavyAboveLeansBearish(t *testing.T) {
	bins := binsScaffold(100)
	// Heavy trapped longs above (entries at 115–130, underwater at 100),
	// only a small trapped-short cushion below.
	setBin(bins, 115, 900, 0, 0, 0)
	setBin(bins, 125, 900, 0, 0, 0)
	setBin(bins, 95, 0, 200, 0, 0)
	s, _ := DeriveSignals(bins, 100)
	if s.TrappedPressure.Lean != LeanBearish {
		t.Fatalf("trapped pressure lean = %s, want bearish (trappedLong %.0f vs trappedShort %.0f)",
			s.TrappedPressure.Lean, s.TrappedPressure.TrappedLong, s.TrappedPressure.TrappedShort)
	}
	if s.TrappedPressure.LongPnL >= 0 {
		t.Fatalf("long PnL = %.0f, want negative (underwater)", s.TrappedPressure.LongPnL)
	}
	if s.NearestTrapped.Above == nil {
		t.Fatal("expected a trapped cluster above")
	}
	if s.SupportResistance.Resistance == nil || s.SupportResistance.Lean != LeanBearish {
		t.Fatalf("support/resistance lean = %s, want bearish with resistance set", s.SupportResistance.Lean)
	}
}

func TestShortFuelHeavyAboveLeansBullish(t *testing.T) {
	bins := binsScaffold(100)
	// Big short-liquidation stack above (rally fuel), little below.
	setBin(bins, 112, 0, 0, 0, 900)
	setBin(bins, 120, 0, 0, 0, 600)
	setBin(bins, 90, 0, 0, 150, 0)
	s, kl := DeriveSignals(bins, 100)
	if s.LiquidationFuel.Lean != LeanBullish {
		t.Fatalf("fuel lean = %s (ratio %.2f), want bullish", s.LiquidationFuel.Lean, s.LiquidationFuel.Ratio)
	}
	if math.Abs(s.LiquidationFuel.Ratio-10) > 0.01 {
		t.Fatalf("fuel ratio = %.2f, want 10", s.LiquidationFuel.Ratio)
	}
	// Heaviest liquidation bucket is the 112 one.
	if math.Abs(kl.MaxLiquidationPrice-112.5) > 1.3 {
		t.Fatalf("max liq price = %.2f, want ≈112", kl.MaxLiquidationPrice)
	}
}

func TestDensestCostAtMarkIsNeutralFairValue(t *testing.T) {
	bins := binsScaffold(100)
	setBin(bins, 100, 500, 500, 0, 0) // peak straddling the mark
	setBin(bins, 101, 300, 300, 0, 0) // ≥50% of peak → inside the zone
	setBin(bins, 130, 100, 0, 0, 0)
	s, kl := DeriveSignals(bins, 100)
	if math.Abs(s.DensestCost.DistancePct) > 1.0 {
		t.Fatalf("densest distance = %.1f%%, want within ±1%%", s.DensestCost.DistancePct)
	}
	if s.DensestCost.Lean != LeanNeutral {
		t.Fatalf("densest lean = %s, want neutral at fair value", s.DensestCost.Lean)
	}
	if s.DensestCost.ZoneHigh <= s.DensestCost.ZoneLow {
		t.Fatal("dense zone must be a range")
	}
	if kl.DensestCostPrice != s.DensestCost.Price {
		t.Fatal("key level must restate the densest cost price")
	}
}

func TestNearestBelowSupportLeansBullish(t *testing.T) {
	bins := binsScaffold(100)
	// Support cluster very close below (−1.25%), resistance far above.
	setBin(bins, 98.7, 0, 800, 0, 0)
	setBin(bins, 130, 800, 0, 0, 0)
	s, _ := DeriveSignals(bins, 100)
	if s.NearestTrapped.Lean != LeanBullish {
		t.Fatalf("nearest lean = %s, want bullish (support nearer)", s.NearestTrapped.Lean)
	}
	if s.NearestTrapped.Below == nil || math.Abs(s.NearestTrapped.Below.DistancePct) > 2 {
		t.Fatalf("below cluster = %+v, want ≈−1.3%%", s.NearestTrapped.Below)
	}
}

func TestBalancedMapLeansNeutral(t *testing.T) {
	bins := binsScaffold(100)
	setBin(bins, 110, 500, 0, 100, 0)
	setBin(bins, 90, 0, 500, 0, 100)
	setBin(bins, 112, 0, 0, 0, 300)
	setBin(bins, 88, 0, 0, 300, 0)
	s, _ := DeriveSignals(bins, 100)
	if s.TrappedPressure.Lean != LeanNeutral {
		t.Fatalf("trapped lean = %s, want neutral", s.TrappedPressure.Lean)
	}
	if s.LiquidationFuel.Lean != LeanNeutral {
		t.Fatalf("fuel lean = %s (ratio %.2f), want neutral", s.LiquidationFuel.Lean, s.LiquidationFuel.Ratio)
	}
	if s.SupportResistance.Lean != LeanNeutral {
		t.Fatalf("S/R lean = %s, want neutral", s.SupportResistance.Lean)
	}
}

func TestEmptyBinsNeutral(t *testing.T) {
	s, kl := DeriveSignals(nil, 100)
	if s.TrappedPressure.Lean != LeanNeutral || kl.DensestCostPrice != 0 {
		t.Fatal("empty map must be all-neutral with no key levels")
	}
}
