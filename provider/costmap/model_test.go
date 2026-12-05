package costmap

import (
	"math"
	"testing"
	"time"

	"nofx/market"
)

// testCfg neutralises decay unless a test opts into it.
func testCfg() Config {
	cfg := DefaultConfig
	cfg.DecayHalfLifeDays = 100000
	return cfg
}

func candle(openTime time.Time, o, h, l, c, vol float64) market.Kline {
	return market.Kline{
		OpenTime:  openTime.UnixMilli(),
		Open:      o,
		High:      h,
		Low:       l,
		Close:     c,
		Volume:    vol,
		CloseTime: openTime.Add(time.Hour).UnixMilli() - 1,
	}
}

func sumSide(bins []Bin, pick func(Bin) float64) float64 {
	var s float64
	for _, b := range bins {
		s += pick(b)
	}
	return s
}

func TestBinningVolumeLandsInRangeBuckets(t *testing.T) {
	cfg := testCfg()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	mark := 100.0
	// One candle spanning 90–110 with base volume 1000.
	klines := []market.Kline{candle(now.Add(-time.Hour), 100, 110, 90, 105, 1000)}
	bins := BuildCostProfile(klines, mark, nil, now, cfg)
	if len(bins) != cfg.BinCount {
		t.Fatalf("bins = %d, want %d", len(bins), cfg.BinCount)
	}
	// Grid: [60,140], step 1.25. Volume must land only in buckets
	// overlapped by [90,110] → starts in [88.75, 110].
	total := sumSide(bins, func(b Bin) float64 { return b.LongCost + b.ShortCost })
	// quote volume = 1000 × typical((110+90+105)/3 ≈ 101.67) ≈ 101667 (decay ≈ 1).
	if math.Abs(total-101667) > 3000 {
		t.Fatalf("total distributed = %.0f, want ≈101667", total)
	}
	for _, b := range bins {
		if b.LongCost+b.ShortCost > 0 && (b.BucketStartPrice < 88.7 || b.BucketStartPrice > 110.1) {
			t.Fatalf("volume leaked outside candle range into bucket %.2f", b.BucketStartPrice)
		}
	}
	// Uniform spread: the bucket containing the centre (≈100) must hold
	// roughly step/span = 1.25/20 of the total.
	mid := bins[bucketIndexForTest(bins, 100)]
	if got := (mid.LongCost + mid.ShortCost) / total; math.Abs(got-1.25/20) > 0.02 {
		t.Fatalf("centre bucket share = %.3f, want ≈%.3f", got, 1.25/20)
	}
}

func bucketIndexForTest(bins []Bin, px float64) int {
	for i, b := range bins {
		if px >= b.BucketStartPrice && px < b.BucketEndPrice {
			return i
		}
	}
	return -1
}

func TestLongShortSplitFollowsCandleDirection(t *testing.T) {
	cfg := testCfg()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	bull := candle(now.Add(-time.Hour), 100, 101, 99.9, 101, 1000)  // strong up body
	bear := candle(now.Add(-time.Hour), 100, 100.1, 99, 99, 1000)   // strong down body
	bl := BuildCostProfile([]market.Kline{bull}, 100, nil, now, cfg)
	br := BuildCostProfile([]market.Kline{bear}, 100, nil, now, cfg)
	blL := sumSide(bl, func(b Bin) float64 { return b.LongCost })
	blS := sumSide(bl, func(b Bin) float64 { return b.ShortCost })
	brL := sumSide(br, func(b Bin) float64 { return b.LongCost })
	if blL/(blL+blS) < 0.8 {
		t.Fatalf("bullish candle long share = %.2f, want ≥0.8", blL/(blL+blS))
	}
	if brL/(blL+blS) > 0.2 {
		t.Fatalf("bearish candle long share = %.2f, want ≤0.2", brL/(blL+blS))
	}
}

func TestOIWeightingTiltsProfile(t *testing.T) {
	cfg := testCfg()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	hour := now.Add(-2 * time.Hour).Truncate(time.Hour)
	k := candle(hour, 100, 102, 98, 101, 1000)
	up := []OIHourPoint{{HourStart: hour, OIStart: 100, OIEnd: 140}}   // +40% → weight 1.4
	down := []OIHourPoint{{HourStart: hour, OIStart: 100, OIEnd: 60}} // −40% → weight 0.6
	bUp := BuildCostProfile([]market.Kline{k}, 100, up, now, cfg)
	bDown := BuildCostProfile([]market.Kline{k}, 100, down, now, cfg)
	tUp := sumSide(bUp, func(b Bin) float64 { return b.LongCost + b.ShortCost })
	tDown := sumSide(bDown, func(b Bin) float64 { return b.LongCost + b.ShortCost })
	if math.Abs(tUp/tDown-1.4/0.6) > 0.05 {
		t.Fatalf("ΔOI weight ratio = %.3f, want ≈%.3f", tUp/tDown, 1.4/0.6)
	}
}

func TestDecayHalvesAtHalfLife(t *testing.T) {
	cfg := testCfg()
	cfg.DecayHalfLifeDays = 14
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	fresh := candle(now.Add(-time.Hour), 100, 102, 98, 101, 1000)
	old := candle(now.Add(-14*24*time.Hour), 100, 102, 98, 101, 1000)
	bF := BuildCostProfile([]market.Kline{fresh}, 100, nil, now, cfg)
	bO := BuildCostProfile([]market.Kline{old}, 100, nil, now, cfg)
	tF := sumSide(bF, func(b Bin) float64 { return b.LongCost + b.ShortCost })
	tO := sumSide(bO, func(b Bin) float64 { return b.LongCost + b.ShortCost })
	if math.Abs(tO/tF-0.5) > 0.03 {
		t.Fatalf("14d-old candle weight ratio = %.3f, want ≈0.5", tO/tF)
	}
}

func TestCalibrateScalesBothSidesToOI(t *testing.T) {
	bins := []Bin{
		{Px: 90, LongCost: 10, ShortCost: 30},
		{Px: 110, LongCost: 30, ShortCost: 10},
	}
	if ok := Calibrate(bins, 1000, 0); !ok {
		t.Fatal("expected OI calibration")
	}
	if got := sumSide(bins, func(b Bin) float64 { return b.LongCost }); math.Abs(got-1000) > 1e-9 {
		t.Fatalf("long total = %.2f, want 1000", got)
	}
	if got := sumSide(bins, func(b Bin) float64 { return b.ShortCost }); math.Abs(got-1000) > 1e-9 {
		t.Fatalf("short total = %.2f, want 1000", got)
	}
	// Shape preserved: the 30/10 ratio inside each side survives scaling.
	if math.Abs(bins[1].LongCost/bins[0].LongCost-3) > 1e-9 {
		t.Fatal("calibration distorted the profile shape")
	}
	// Fallback path reports not-calibrated.
	bins2 := []Bin{{Px: 90, LongCost: 10, ShortCost: 10}}
	if ok := Calibrate(bins2, 0, 500); ok {
		t.Fatal("fallback must report calibrated=false")
	}
	if got := sumSide(bins2, func(b Bin) float64 { return b.LongCost }); math.Abs(got-500) > 1e-9 {
		t.Fatalf("fallback long total = %.2f, want 500", got)
	}
}

func TestLiquidationEstimatorFormulaAndCalibration(t *testing.T) {
	cfg := testCfg()
	cfg.LeverageMix = []LeverageBucket{{Leverage: 10, Share: 1}}
	cfg.MaintenanceMarginRate = 0.005
	// Grid for mark 100: step 1.25, starts at 60.
	starts, step := binGrid(100, cfg)
	bins := make([]Bin, cfg.BinCount)
	for i := range bins {
		bins[i] = Bin{BucketStartPrice: starts[i], BucketEndPrice: starts[i] + step, Px: starts[i] + step/2}
	}
	// Entries exactly at 100.625 (a bucket centre near mark).
	ei := bucketIndexForTest(bins, 100.6)
	bins[ei].LongCost = 1000
	bins[ei].ShortCost = 2000
	EstimateLiquidations(bins, cfg)
	// Long liq = 100.625 × (1 − 0.1 + 0.005) = 91.07 → bucket [90.75? ...]
	wantLongPx := 100.625 * (1 - 0.1 + 0.005)
	li := bucketIndexForTest(bins, wantLongPx)
	if li < 0 || math.Abs(bins[li].LongLiq-1000) > 1e-9 {
		t.Fatalf("long liq at %.2f bucket = %.2f, want 1000", wantLongPx, bins[li].LongLiq)
	}
	// Short liq = 100.625 × (1 + 0.1 − 0.005) = 110.18.
	wantShortPx := 100.625 * (1 + 0.1 - 0.005)
	si := bucketIndexForTest(bins, wantShortPx)
	if si < 0 || math.Abs(bins[si].ShortLiq-2000) > 1e-9 {
		t.Fatalf("short liq at %.2f bucket = %.2f, want 2000", wantShortPx, bins[si].ShortLiq)
	}
	// Multi-bucket mix: totals are conserved when everything stays in range.
	cfg2 := testCfg() // default 4-bucket mix, MMR 0.005
	bins2 := make([]Bin, cfg2.BinCount)
	for i := range bins2 {
		bins2[i] = Bin{BucketStartPrice: starts[i], BucketEndPrice: starts[i] + step, Px: starts[i] + step/2}
	}
	bins2[ei].LongCost = 1000
	bins2[ei].ShortCost = 1000
	EstimateLiquidations(bins2, cfg2)
	totL := sumSide(bins2, func(b Bin) float64 { return b.LongLiq })
	totS := sumSide(bins2, func(b Bin) float64 { return b.ShortLiq })
	if math.Abs(totL-1000) > 1e-6 || math.Abs(totS-1000) > 1e-6 {
		t.Fatalf("liq totals = %.2f / %.2f, want 1000 / 1000 (mix shares sum to 1, all in range)", totL, totS)
	}
}

func TestRoundSig(t *testing.T) {
	cases := map[float64]float64{
		1234567: 1230000,
		0.00456: 0.00456,
		999.9:   1000,
		0:       0,
		-1234.5: -1230,
	}
	for in, want := range cases {
		if got := roundSig(in, 3); math.Abs(got-want) > 1e-9 {
			t.Fatalf("roundSig(%v) = %v, want %v", in, got, want)
		}
	}
}
