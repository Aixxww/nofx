package kernel

import (
	"math"
	"testing"
)

// P45 / P1-3: the risk-budget sizing denominator now includes the
// round-trip fee/slippage buffer (0.15% of notional), so a stop-out's
// ALL-IN loss (price leg + costs) fits the configured budget instead of
// just the price leg. Agy's audit of the reviewed book: post-fee
// stop-outs printed -1.10R..-1.27R against a -1.00R plan, and the
// USELESS open's all-in risk overshot its budget.

func TestP45FeeInclusiveSizingFitsAllInBudget(t *testing.T) {
	// Geometries at the harness scale (price 100, equity 1000, budget
	// 2.5% = 25 USDT): stops from 1% to 8% away, all oversized so the
	// trim binds. After validation, all-in risk must fit the budget.
	for _, stop := range []float64{99, 98, 97, 95, 92} {
		d := p42Open("open_long", 2900, stop, 130)
		gates := p42Gates()
		gates.maxRiskPerTradePct = 2.5
		if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err != nil {
			t.Fatalf("stop %v: err = %v, want admission", stop, err)
		}
		stopPct := (100 - stop) / 100
		allIn := d.PositionSizeUSD * (stopPct + riskFeeSlipBuffer)
		if allIn > 25.0001 {
			t.Fatalf("stop %v: all-in risk %.4f exceeds budget 25 (size %.2f)", stop, allIn, d.PositionSizeUSD)
		}
		priceLeg := d.PositionSizeUSD * stopPct
		if priceLeg > 25.0001 {
			t.Fatalf("stop %v: price-leg risk %.4f exceeds budget 25", stop, priceLeg)
		}
	}
}

func TestP45FeeBufferChangesTrimmedSize(t *testing.T) {
	// Structural pricing geometry from the P42.3 test (stop 97 inside
	// swing low 95, pushed outward to 95 under K-1, structural distance 5):
	// the pre-P45 size was exactly 500; with the buffer it must be
	// 25 / (0.05 + 0.0015).
	d := p42Open("open_long", 666, 97, 108)
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, p43PricingGates()); err != nil {
		t.Fatalf("pricing mode: err = %v, want admission", err)
	}
	want := 25 / (0.05 + riskFeeSlipBuffer)
	if math.Abs(d.PositionSizeUSD-want) > 0.01 {
		t.Fatalf("size = %.4f, want %.4f (fee-inclusive structural pricing)", d.PositionSizeUSD, want)
	}
}

func TestP45UseLessGeometryAllInRisk(t *testing.T) {
	// The reviewed USELESS open, rescaled to the harness: equity
	// 313.70, budget 2.5% = 7.84, stop distance 2.0% (entry 100,
	// stop 98), model size 127.5 (400 at price 0.087 ≈ same notional
	// share). All-in risk after the trim must equal the budget, not
	// overshoot it by the fee leg as the original did (~8.23).
	d := p42Open("open_long", 127.5, 98, 104)
	gates := p42Gates()
	gates.maxRiskPerTradePct = 2.5
	if err := validateDecision(&d, 313.70, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("err = %v, want admission", err)
	}
	budget := 313.70 * 0.025
	allIn := d.PositionSizeUSD * (0.02 + riskFeeSlipBuffer)
	if allIn > budget+0.01 {
		t.Fatalf("all-in risk %.4f exceeds budget %.4f (size %.2f)", allIn, budget, d.PositionSizeUSD)
	}
}
