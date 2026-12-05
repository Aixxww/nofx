package costmap

import (
	"math"
	"sort"
	"time"

	"nofx/market"
)

// OIHourPoint is one hour of open-interest history (from the P6 localdata
// snapshot series), used to weight profile candles by whether positions
// were net opening (ΔOI > 0) or net closing (ΔOI < 0) in that hour.
type OIHourPoint struct {
	HourStart time.Time
	OIStart   float64 // open interest (USD notional) at hour start
	OIEnd     float64 // open interest (USD notional) at hour end
}

// binGrid builds the bucket edges for a map centred on mark.
func binGrid(mark float64, cfg Config) (starts []float64, step float64) {
	lo := mark * (1 - cfg.RangePct/100)
	hi := mark * (1 + cfg.RangePct/100)
	step = (hi - lo) / float64(cfg.BinCount)
	starts = make([]float64, cfg.BinCount)
	for i := range starts {
		starts[i] = lo + float64(i)*step
	}
	return starts, step
}

// longShare splits one candle's volume between long-initiated and
// short-initiated standing cost using the candle-direction heuristic:
// the body ratio (close−open)/(high−low) tilts the split away from 50/50,
// clamped so a single candle never assigns more than 85% to one side.
func longShare(k market.Kline) float64 {
	rng := k.High - k.Low
	if rng <= 0 {
		if k.Close > k.Open {
			return 0.65
		}
		if k.Close < k.Open {
			return 0.35
		}
		return 0.5
	}
	frac := 0.5 + 0.5*(k.Close-k.Open)/rng
	if frac > 0.85 {
		frac = 0.85
	}
	if frac < 0.15 {
		frac = 0.15
	}
	return frac
}

// oiWeights maps candle open-times (hour buckets) to ΔOI weights.
// Hours with net position opening count more (their volume is more
// likely to still stand); net-closing hours count less. The multiplier
// is 1 + ΔOI% clamped to [0.6, 1.4]; hours without snapshot coverage
// are absent from the map and default to 1.
func oiWeights(points []OIHourPoint) map[int64]float64 {
	out := make(map[int64]float64, len(points))
	for _, p := range points {
		if p.OIStart <= 0 {
			continue
		}
		d := (p.OIEnd - p.OIStart) / p.OIStart
		w := 1 + d
		if w > 1.4 {
			w = 1.4
		}
		if w < 0.6 {
			w = 0.6
		}
		out[p.HourStart.Unix()] = w
	}
	return out
}

// BuildCostProfile distributes candle quote volume over the price grid
// (volume-at-price), splits it long/short, and returns UNCALIBRATED bins
// (relative shape). Call Calibrate to scale the totals, then
// EstimateLiquidations to fill the liquidation series.
//
// Per candle:
//   - quote volume = QuoteVolume when the source provides it, else
//     Volume × typical price (H+L+C)/3;
//   - the volume is spread uniformly across the buckets its [Low, High]
//     range overlaps (standard VAP approximation);
//   - weight = ΔOI weight for the candle's hour × exponential decay
//     with the configured half-life, so recent positioning dominates.
func BuildCostProfile(klines []market.Kline, mark float64, oi []OIHourPoint, now time.Time, cfg Config) []Bin {
	if mark <= 0 || len(klines) == 0 {
		return nil
	}
	starts, step := binGrid(mark, cfg)
	bins := make([]Bin, cfg.BinCount)
	for i := range bins {
		bins[i] = Bin{
			BucketStartPrice: starts[i],
			BucketEndPrice:   starts[i] + step,
			Px:               starts[i] + step/2,
		}
	}
	weights := oiWeights(oi)

	for _, k := range klines {
		if k.High <= 0 || k.Low <= 0 || k.Volume <= 0 {
			continue
		}
		qv := k.QuoteVolume
		if qv <= 0 {
			typical := (k.High + k.Low + k.Close) / 3
			qv = k.Volume * typical
		}
		if qv <= 0 {
			continue
		}
		openTime := time.UnixMilli(k.OpenTime).UTC()
		w := 1.0
		if ow, ok := weights[openTime.Truncate(time.Hour).Unix()]; ok {
			w *= ow
		}
		if cfg.DecayHalfLifeDays > 0 {
			ageDays := now.Sub(openTime).Hours() / 24
			if ageDays > 0 {
				w *= math.Pow(0.5, ageDays/cfg.DecayHalfLifeDays)
			}
		}
		qv *= w

		ls := longShare(k)
		// Distribute uniformly over overlapped buckets.
		lo, hi := k.Low, k.High
		if hi <= lo { // single-price candle: everything into its bucket
			if idx := bucketIndex(starts, step, k.Close); idx >= 0 {
				bins[idx].LongCost += qv * ls
				bins[idx].ShortCost += qv * (1 - ls)
			}
			continue
		}
		span := hi - lo
		first := bucketIndex(starts, step, lo)
		last := bucketIndex(starts, step, math.Nextafter(hi, lo))
		if first < 0 && last < 0 {
			continue
		}
		if first < 0 {
			first = 0
		}
		if last < 0 || last >= cfg.BinCount {
			last = cfg.BinCount - 1
		}
		for i := first; i <= last; i++ {
			overlap := math.Min(hi, bins[i].BucketEndPrice) - math.Max(lo, bins[i].BucketStartPrice)
			if overlap <= 0 {
				continue
			}
			share := qv * (overlap / span)
			bins[i].LongCost += share * ls
			bins[i].ShortCost += share * (1 - ls)
		}
	}
	return bins
}

// bucketIndex returns the bucket containing price p, or −1 outside.
func bucketIndex(starts []float64, step, p float64) int {
	if len(starts) == 0 || step <= 0 {
		return -1
	}
	i := sort.Search(len(starts), func(i int) bool { return starts[i] > p }) - 1
	if i < 0 || i >= len(starts) {
		return -1
	}
	if p < starts[i] || p >= starts[i]+step {
		return -1
	}
	return i
}

// Calibrate scales the profile so each side's total equals the given
// open-interest notional (open interest counts one side of the market:
// total long ≈ total short ≈ OI). When oiNotional is 0 or invalid the
// totals fall back to fallbackNotional (the caller passes the symbol's
// average daily quote volume — a churn-scale proxy) and the return
// value reports that the totals are NOT OI-calibrated.
func Calibrate(bins []Bin, oiNotional, fallbackNotional float64) (calibrated bool) {
	var sumL, sumS float64
	for _, b := range bins {
		sumL += b.LongCost
		sumS += b.ShortCost
	}
	target := oiNotional
	calibrated = true
	if target <= 0 {
		target = fallbackNotional
		calibrated = false
	}
	if target <= 0 {
		return false
	}
	scale := func(sum float64) float64 {
		if sum <= 0 {
			return 0
		}
		return target / sum
	}
	sl, ss := scale(sumL), scale(sumS)
	for i := range bins {
		bins[i].LongCost *= sl
		bins[i].ShortCost *= ss
	}
	return calibrated
}

// EstimateLiquidations fills LongLiq/ShortLiq from the (calibrated)
// cost distribution: every cost bucket is treated as entries at the
// bucket centre, split across the assumed leverage mix, and mapped
// through the isolated liquidation-price formula
//
//	long:  liq = entry × (1 − 1/L + MMR)
//	short: liq = entry × (1 + 1/L − MMR)
//
// The notional lands in the bucket containing the liquidation price;
// entries whose liquidation price falls outside the mapped range are
// dropped (documented truncation at the range edge).
func EstimateLiquidations(bins []Bin, cfg Config) {
	if len(bins) == 0 {
		return
	}
	starts := make([]float64, len(bins))
	for i, b := range bins {
		starts[i] = b.BucketStartPrice
	}
	step := bins[0].BucketEndPrice - bins[0].BucketStartPrice
	mmr := cfg.MaintenanceMarginRate
	for _, b := range bins {
		entry := b.Px
		if entry <= 0 {
			continue
		}
		for _, lb := range cfg.LeverageMix {
			if lb.Leverage <= 0 || lb.Share <= 0 {
				continue
			}
			if b.LongCost > 0 {
				liq := entry * (1 - 1/lb.Leverage + mmr)
				if idx := bucketIndex(starts, step, liq); idx >= 0 {
					bins[idx].LongLiq += b.LongCost * lb.Share
				}
			}
			if b.ShortCost > 0 {
				liq := entry * (1 + 1/lb.Leverage - mmr)
				if idx := bucketIndex(starts, step, liq); idx >= 0 {
					bins[idx].ShortLiq += b.ShortCost * lb.Share
				}
			}
		}
	}
}

// roundSig rounds v to the given number of significant figures. Applied
// to payload notionals so the estimate never displays fake precision.
func roundSig(v float64, sig int) float64 {
	if v == 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	d := math.Ceil(math.Log10(math.Abs(v)))
	pow := float64(sig) - d
	f := math.Pow(10, pow)
	return math.Round(v*f) / f
}

// RoundPayload applies significant-figure rounding to every notional in
// the payload (3 sig figs). Prices and percentages are grid/exact values
// and are left alone.
func RoundPayload(p *Payload) {
	for i := range p.Bins {
		p.Bins[i].LongCost = roundSig(p.Bins[i].LongCost, 3)
		p.Bins[i].ShortCost = roundSig(p.Bins[i].ShortCost, 3)
		p.Bins[i].LongLiq = roundSig(p.Bins[i].LongLiq, 3)
		p.Bins[i].ShortLiq = roundSig(p.Bins[i].ShortLiq, 3)
	}
	tp := &p.Signals.TrappedPressure
	tp.LongPnL = roundSig(tp.LongPnL, 3)
	tp.ShortPnL = roundSig(tp.ShortPnL, 3)
	tp.NetPnL = roundSig(tp.NetPnL, 3)
	tp.TrappedLong = roundSig(tp.TrappedLong, 3)
	tp.TrappedShort = roundSig(tp.TrappedShort, 3)
	lf := &p.Signals.LiquidationFuel
	lf.FuelUp = roundSig(lf.FuelUp, 3)
	lf.FuelDown = roundSig(lf.FuelDown, 3)
	for _, c := range []*ClusterRef{p.Signals.NearestTrapped.Above, p.Signals.NearestTrapped.Below} {
		if c != nil {
			c.Notional = roundSig(c.Notional, 3)
		}
	}
}
