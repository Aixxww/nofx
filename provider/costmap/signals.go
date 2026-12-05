package costmap

import "math"

// DeriveSignals computes the five derived structure signals plus the key
// levels from a finished map. Pure function over bins — the same inputs
// always produce the same leans, which the unit tests pin down.
//
// Lean thresholds are deliberately coarse (ratios of 1.25× / 1.5× and a
// ±1% fair-value band): the inputs are model estimates, so the leans
// only claim a direction when the imbalance is large enough to survive
// estimation error.
func DeriveSignals(bins []Bin, mark float64) (Signals, KeyLevels) {
	var s Signals
	var kl KeyLevels
	if len(bins) == 0 || mark <= 0 {
		s.TrappedPressure.Lean = LeanNeutral
		s.DensestCost.Lean = LeanNeutral
		s.NearestTrapped.Lean = LeanNeutral
		s.LiquidationFuel.Lean = LeanNeutral
		s.SupportResistance.Lean = LeanNeutral
		return s, kl
	}

	// ── Densest cost + zone ──────────────────────────────────────────
	maxIdx := -1
	var maxCost float64
	for i, b := range bins {
		if c := b.LongCost + b.ShortCost; c > maxCost {
			maxCost, maxIdx = c, i
		}
	}
	if maxIdx >= 0 {
		d := bins[maxIdx]
		s.DensestCost.Price = d.Px
		s.DensestCost.DistancePct = round1((d.Px/mark - 1) * 100)
		// Dense zone: contiguous buckets around the peak whose cost is
		// at least half the peak bucket's cost.
		lo, hi := maxIdx, maxIdx
		for lo > 0 && bins[lo-1].LongCost+bins[lo-1].ShortCost >= 0.5*maxCost {
			lo--
		}
		for hi < len(bins)-1 && bins[hi+1].LongCost+bins[hi+1].ShortCost >= 0.5*maxCost {
			hi++
		}
		s.DensestCost.ZoneLow = bins[lo].BucketStartPrice
		s.DensestCost.ZoneHigh = bins[hi].BucketEndPrice
		switch {
		case math.Abs(s.DensestCost.DistancePct) <= 1.0:
			s.DensestCost.Lean = LeanNeutral // price ≈ the crowd's breakeven: fair value
		case s.DensestCost.DistancePct > 0:
			s.DensestCost.Lean = LeanBearish // heavy cost overhead acts as gravity/resistance
		default:
			s.DensestCost.Lean = LeanBullish
		}
		kl.DensestCostPrice = d.Px
		kl.DensestCostDistancePct = s.DensestCost.DistancePct
	}

	// ── Trapped pressure (aggregate unrealized PnL from the profile) ──
	var tp TrappedPressure
	for _, b := range bins {
		if b.Px <= 0 {
			continue
		}
		tp.LongPnL += b.LongCost * (mark/b.Px - 1)
		tp.ShortPnL += b.ShortCost * (b.Px/mark - 1)
		if b.Px > mark {
			tp.TrappedLong += b.LongCost
		}
		if b.Px < mark {
			tp.TrappedShort += b.ShortCost
		}
	}
	tp.NetPnL = tp.LongPnL + tp.ShortPnL
	switch {
	case tp.TrappedLong > 1.25*tp.TrappedShort && tp.TrappedLong > 0:
		tp.Lean = LeanBearish // overhead trapped longs = latent sell pressure
	case tp.TrappedShort > 1.25*tp.TrappedLong && tp.TrappedShort > 0:
		tp.Lean = LeanBullish // trapped shorts below = latent buyback support
	default:
		tp.Lean = LeanNeutral
	}
	s.TrappedPressure = tp

	// ── Trapped clusters (nearest above / below) ─────────────────────
	above, below := nearestClusters(bins, mark)
	s.NearestTrapped.Above = above
	s.NearestTrapped.Below = below
	s.NearestTrapped.Lean = nearestLean(above, below)

	sr := SupportResistance{Support: below, Resistance: above}
	switch {
	case above != nil && below == nil:
		sr.Lean = LeanBearish
	case below != nil && above == nil:
		sr.Lean = LeanBullish
	case above != nil && below != nil:
		switch {
		case above.Notional > 1.5*below.Notional:
			sr.Lean = LeanBearish // the wall above is much heavier than the cushion below
		case below.Notional > 1.5*above.Notional:
			sr.Lean = LeanBullish
		default:
			sr.Lean = LeanNeutral
		}
	default:
		sr.Lean = LeanNeutral
	}
	s.SupportResistance = sr

	// ── Liquidation fuel ─────────────────────────────────────────────
	var lf LiquidationFuel
	for _, b := range bins {
		if b.Px > mark {
			lf.FuelUp += b.ShortLiq
		}
		if b.Px < mark {
			lf.FuelDown += b.LongLiq
		}
	}
	switch {
	case lf.FuelDown == 0 && lf.FuelUp == 0:
		lf.Ratio = 0
		lf.Lean = LeanNeutral
	case lf.FuelDown == 0:
		lf.Ratio = 999 // capped sentinel: fuel exists only on the upside (keeps the payload JSON-finite)
		lf.Lean = LeanBullish
	default:
		lf.Ratio = lf.FuelUp / lf.FuelDown
		switch {
		case lf.Ratio > 1.25:
			lf.Lean = LeanBullish // more forced buying above than forced selling below
		case lf.Ratio < 0.8:
			lf.Lean = LeanBearish
		default:
			lf.Lean = LeanNeutral
		}
	}
	s.LiquidationFuel = lf

	// ── Key level: heaviest liquidation bucket ───────────────────────
	var maxLiq float64
	for _, b := range bins {
		if l := b.LongLiq + b.ShortLiq; l > maxLiq {
			maxLiq = l
			kl.MaxLiquidationPrice = b.Px
		}
	}
	if kl.MaxLiquidationPrice > 0 {
		kl.MaxLiquidationDistancePct = round1((kl.MaxLiquidationPrice/mark - 1) * 100)
	}

	return s, kl
}

// nearestClusters finds the nearest significant trapped cluster on each
// side of the mark. A bucket counts as a cluster when its trapped cost
// reaches at least 25% of the largest trapped bucket on that side —
// coarse on purpose, matching the estimate's precision.
func nearestClusters(bins []Bin, mark float64) (above, below *ClusterRef) {
	var maxAbove, maxBelow float64
	for _, b := range bins {
		if b.Px > mark && b.LongCost > maxAbove {
			maxAbove = b.LongCost
		}
		if b.Px < mark && b.ShortCost > maxBelow {
			maxBelow = b.ShortCost
		}
	}
	if maxAbove > 0 {
		threshold := 0.25 * maxAbove
		for _, b := range bins { // ascending price: first hit above mark is nearest
			if b.Px > mark && b.LongCost >= threshold {
				above = &ClusterRef{
					Price:       b.Px,
					Notional:    b.LongCost,
					DistancePct: round1((b.Px/mark - 1) * 100),
				}
				break
			}
		}
	}
	if maxBelow > 0 {
		threshold := 0.25 * maxBelow
		for i := len(bins) - 1; i >= 0; i-- { // descending: first hit below mark is nearest
			b := bins[i]
			if b.Px < mark && b.ShortCost >= threshold {
				below = &ClusterRef{
					Price:       b.Px,
					Notional:    b.ShortCost,
					DistancePct: round1((b.Px/mark - 1) * 100),
				}
				break
			}
		}
	}
	return above, below
}

// nearestLean: the nearer trapped cluster is expected to be visited
// first — nearby buyback support below leans bullish, nearby
// breakeven-sell resistance above leans bearish.
func nearestLean(above, below *ClusterRef) Lean {
	switch {
	case above != nil && below == nil:
		return LeanBearish
	case below != nil && above == nil:
		return LeanBullish
	case above == nil && below == nil:
		return LeanNeutral
	}
	dAbove := math.Abs(above.DistancePct)
	dBelow := math.Abs(below.DistancePct)
	switch {
	case dBelow < dAbove:
		return LeanBullish
	case dAbove < dBelow:
		return LeanBearish
	default:
		return LeanNeutral
	}
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}
