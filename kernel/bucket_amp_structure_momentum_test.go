package kernel

import (
	"math"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type asmCandidateSpec struct {
	Symbol               string
	IsShort              bool
	Stage2               bool
	TriggerA             bool
	Completed1hCount     int // 0 => 180
	QuoteVolume24h       float64
	OIValueUSD           float64
	OIChg6h              float64
	HasOIChg6hOverride   bool
	OIChg4h              float64
	HasOIChg4hOverride   bool
	OIChg1h              float64
	HasOIChg1hOverride   bool
	FundingRate          float64
	HasFundingOverride   bool
	MarkBasis            float64
	PreImpulseQVMult     float64 // 1h[-28..-9] QV multiplier (default 1.0)
	ImpulseLag1to3QVMult float64 // 1h[-4..-2] QV multiplier (default 2.0 for Stage2)
	Last1hQVMult         float64 // 1h[-1] QV multiplier (default 1.10 for Stage2 pullback contraction <= 2.0)
	TakerBuyRatio1h      float64
	GlobalLS             float64
	TopLSPos             float64
	FlowBuckets4h        int
	NetFlow4hEach        float64
	HasNetFlow4hOverride bool
	OverrideLast1hFlow   *float64 // optional distinct per-bucket 5m flow in [h-1h, h)
	Last1hFlowBuckets    int      // 0 => 12 when OverrideLast1hFlow != nil
	RedPullback1h        bool     // true => red 1h[-1] bar on long (or green on short) with controlled exterior wick
	TrueOppWick1hTarget  *float64 // exact exterior opposing wick ratio on 1h[-1]
	Opp1hFractalDist     float64  // >0 plants 1h 5-bar fractal at hoursAgo=30 (M4 must ignore!)
	Opp4hWaveFractalDist float64  // >0 plants 4h 5-bar fractal on win4h[21] inside active 12h window (M4 must exempt!)
	Opp4hMacroDist       float64  // >0 plants 4h 5-bar fractal on win4h[16] outside active 12h window (M4 checks >=1.50R!)
	Dist15mOverride      *float64
	Touch15mATRMult      *float64 // optional explicit pbLow/pbHigh offset from EMA20_15m[-1] in ATR14_15m units
	ReclaimMode          int      // 0 => c1 body reclaim, 2 => c2 held, 3 => c3 held, -1 => broken c3 (c2 below EMA20)
	Stage2Chg4Override   *float64 // optional explicit chg_4h % for Stage 2 cooling boundary tests
	Stage2Chg6PeakPct    *float64 // optional explicit peak 6h directional return %
	Stage2FlatEMA20Slope bool     // forces EMA20_1h[-1] <= EMA20_1h[-5] (long) / >= (short)
	Stage2RPos24Target   *float64 // optional explicit rpos_24h in (0, 1)
}

func defaultASMStage1TrigBLongSpec(symbol string) asmCandidateSpec {
	return asmCandidateSpec{
		Symbol:               symbol,
		IsShort:              false,
		Stage2:               false,
		QuoteVolume24h:       30_000_000,
		OIValueUSD:           12_000_000,
		OIChg6h:              0.04,
		OIChg4h:              0.03,
		OIChg1h:              0.005,
		FundingRate:          0.0001,
		PreImpulseQVMult:     1.0,
		ImpulseLag1to3QVMult: 2.20,
		Last1hQVMult:         1.80,
		TakerBuyRatio1h:      0.52,
		GlobalLS:             1.05,
		TopLSPos:             1.15,
	}
}

func defaultASMStage2TrigBLongSpec(symbol string) asmCandidateSpec {
	return asmCandidateSpec{
		Symbol:               symbol,
		IsShort:              false,
		Stage2:               true,
		QuoteVolume24h:       35_000_000,
		OIValueUSD:           14_000_000,
		OIChg6h:              0.025,
		OIChg4h:              -0.010, // negative 4h OI trim during pullback (killed v3; allowed by M1 when oi6h >= 0)
		HasOIChg4hOverride:   true,
		OIChg1h:              -0.005,
		HasOIChg1hOverride:   true,
		FundingRate:          0.0001,
		PreImpulseQVMult:     1.0,
		ImpulseLag1to3QVMult: 1.90, // RVOL_4h_pre >= 1.35
		Last1hQVMult:         0.85, // pullback volume contraction <= 1.90
		TakerBuyRatio1h:      0.49,
		GlobalLS:             1.05,
		TopLSPos:             1.10,
		RedPullback1h:        true, // red 1h pullback candle (1-CLV > 0.65 killed v3; exterior wick <= 0.40 passes M2)
	}
}

func defaultASMStage2TrigBShortSpec(symbol string) asmCandidateSpec {
	s := defaultASMStage2TrigBLongSpec(symbol)
	s.IsShort = true
	s.FundingRate = -0.0001
	s.TakerBuyRatio1h = 0.51
	s.GlobalLS = 1.15
	s.TopLSPos = 1.05
	return s
}

func buildASMCandidateFixture(evalHour time.Time, spec asmCandidateSpec) RouteSymbolInput {
	h := evalHour.UTC().Truncate(time.Hour)
	snapAt := h.Add(-20 * time.Second)

	total1h := spec.Completed1hCount
	if total1h <= 0 {
		total1h = 180
	}
	qv := spec.QuoteVolume24h
	if qv <= 0 {
		qv = 30_000_000
	}
	oiVal := spec.OIValueUSD
	if oiVal <= 0 {
		oiVal = 12_000_000
	}
	oiChg6h := spec.OIChg6h
	if !spec.HasOIChg6hOverride && oiChg6h == 0 {
		oiChg6h = 0.025
	}
	oiChg4h := spec.OIChg4h
	if !spec.HasOIChg4hOverride && oiChg4h == 0 {
		oiChg4h = 0.020
	}
	oiChg1h := spec.OIChg1h
	if !spec.HasOIChg1hOverride && oiChg1h == 0 {
		oiChg1h = 0.005
	}
	funding := spec.FundingRate
	if !spec.HasFundingOverride && funding == 0 {
		if !spec.IsShort {
			funding = 0.0001
		} else {
			funding = -0.0001
		}
	}
	preQVMult := spec.PreImpulseQVMult
	if preQVMult <= 0 {
		preQVMult = 1.0
	}
	impQVMult := spec.ImpulseLag1to3QVMult
	if impQVMult <= 0 {
		impQVMult = 2.0
	}
	lastQVMult := spec.Last1hQVMult
	if lastQVMult <= 0 {
		lastQVMult = 1.0
	}
	tbr := spec.TakerBuyRatio1h
	if tbr <= 0 {
		if !spec.IsShort {
			tbr = 0.50
		} else {
			tbr = 0.50
		}
	}
	gls := spec.GlobalLS
	if gls <= 0 {
		gls = 1.05
	}
	tls := spec.TopLSPos
	if tls <= 0 {
		tls = 1.05
	}

	var entryPrice, c24, c7, c4, c2Peak, c1 float64
	var earlyTR, recentTR float64

	if !spec.IsShort {
		if !spec.Stage2 {
			c24 = 100.0
			c7 = 103.0
			c4 = 105.0
			entryPrice = 113.0
			c2Peak = 112.0
			if spec.TriggerA {
				c1 = entryPrice / 1.042
			} else {
				c1 = entryPrice / 1.008
			}
			earlyTR = 3.0
			recentTR = 3.2
		} else {
			// Stage 2 Long in realistic 2h pullback:
			// c24=100 -> c7=113 -> c4=126.5 -> peak c2=128.0 -> c1=125.0 -> entry=124.0
			// chg_24h = +24.0%, chg_4h = (124/126.5 - 1) = -1.98% (negative cooling pullback!),
			// chg_6h(t-1) = (125/111 - 1) > +10%, amp_24h ~ 33%
			c24 = 100.0
			entryPrice = 124.0
			chg4Pct := -1.98
			if spec.Stage2Chg4Override != nil {
				chg4Pct = *spec.Stage2Chg4Override
			}
			c4 = entryPrice / (1.0 + chg4Pct/100.0)
			c2Peak = math.Max(entryPrice*1.025, c4*1.01)
			c1 = entryPrice / (1.0 - 0.008) // -0.80% cooling red 1h bar
			c7 = 112.0
			if spec.Stage2Chg6PeakPct != nil {
				// Control max_{k in 0..3} chg_6h(t-k) precisely: keep c[-4..-1] <= entryPrice and c[-10..-7] == c7
				c2Peak = entryPrice
				c1 = entryPrice
				c4 = entryPrice
				c7 = entryPrice / (1.0 + (*spec.Stage2Chg6PeakPct)/100.0)
			}
			earlyTR = 3.0
			recentTR = 4.6
		}
	} else {
		if !spec.Stage2 {
			c24 = 100.0
			c7 = 97.0
			c4 = 95.0
			entryPrice = 88.0
			c2Peak = 89.0
			if spec.TriggerA {
				c1 = entryPrice / (1.0 - 0.042)
			} else {
				c1 = entryPrice / (1.0 - 0.008)
			}
			earlyTR = 2.6
			recentTR = 2.8
		} else {
			c24 = 100.0
			entryPrice = 78.0
			chg4Pct := 2.05 // +2.05% bounce during short pullback!
			if spec.Stage2Chg4Override != nil {
				chg4Pct = *spec.Stage2Chg4Override
			}
			c4 = entryPrice / (1.0 + chg4Pct/100.0)
			c2Peak = math.Min(entryPrice*0.975, c4*0.99)
			c1 = entryPrice / (1.0 + 0.008) // +0.80% green bounce 1h bar
			c7 = 88.0
			if spec.Stage2Chg6PeakPct != nil {
				c2Peak = entryPrice
				c1 = entryPrice
				c4 = entryPrice / (1.0 + chg4Pct/100.0)
				c7 = entryPrice / (1.0 - (*spec.Stage2Chg6PeakPct)/100.0)
			}
			earlyTR = 2.4
			recentTR = 3.7
		}
	}

	markPrice := entryPrice / (1.0 - spec.MarkBasis)
	bars1h := make([]market.KlineBar, 0, total1h)
	klines1h := make([]market.Kline, 0, total1h)
	const baseQV1h = 1_000_000.0

	for idx := 0; idx < total1h; idx++ {
		hoursAgo := total1h - idx // total1h .. 1
		ot := h.Add(-time.Duration(hoursAgo) * time.Hour).UnixMilli()
		tr := earlyTR
		if hoursAgo <= 14 {
			tr = recentTR
		}

		var op, cl, hi, lo float64
		switch {
		case hoursAgo == 1:
			cl = entryPrice
			op = c1
			if !spec.IsShort {
				if spec.TriggerA {
					body := cl - op
					hi = cl + 0.15*body
					lo = op - 0.15*body
				} else if spec.RedPullback1h && op < cl {
					op = cl * 1.008
				}
				if !spec.TriggerA {
					topBody := math.Max(op, cl)
					botBody := math.Min(op, cl)
					wickRatio := 0.20
					if spec.TrueOppWick1hTarget != nil {
						wickRatio = *spec.TrueOppWick1hTarget
					}
					// Choose total range R = tr; upperWick = wickRatio * R, lower = R - body - upperWick
					body := topBody - botBody
					rng := math.Max(tr, body/math.Max(0.10, 1.0-wickRatio-0.05))
					upperWick := wickRatio * rng
					rem := rng - body - upperWick
					if rem < 0 {
						rem = 0
					}
					hi = topBody + upperWick
					lo = botBody - rem
				}
			} else {
				if spec.TriggerA {
					body := op - cl
					lo = cl - 0.15*body
					hi = op + 0.15*body
				} else if spec.RedPullback1h && op > cl {
					op = cl * 0.992
				}
				if !spec.TriggerA {
					topBody := math.Max(op, cl)
					botBody := math.Min(op, cl)
					wickRatio := 0.20
					if spec.TrueOppWick1hTarget != nil {
						wickRatio = *spec.TrueOppWick1hTarget
					}
					body := topBody - botBody
					rng := math.Max(tr, body/math.Max(0.10, 1.0-wickRatio-0.05))
					lowerWick := wickRatio * rng
					rem := rng - body - lowerWick
					if rem < 0 {
						rem = 0
					}
					lo = botBody - lowerWick
					hi = topBody + rem
				}
			}
		case hoursAgo == 2:
			cl = c1
			op = c2Peak
			hi = math.Max(op, cl) + 0.20*tr
			lo = math.Min(op, cl) - 0.20*tr
		case hoursAgo == 3:
			cl = c2Peak
			op = 0.5 * (c4 + c2Peak)
			hi = math.Max(op, cl) + 0.25*tr
			lo = math.Min(op, cl) - 0.25*tr
		case hoursAgo == 4:
			cl = 0.5 * (c4 + c2Peak)
			op = c4
			hi = math.Max(op, cl) + 0.20*tr
			lo = math.Min(op, cl) - 0.20*tr
		case hoursAgo == 5:
			cl = c4
			if !spec.IsShort {
				op = cl + 0.15*tr // counter-directional to avoid accidental 5x1h staircase
			} else {
				op = cl - 0.15*tr
			}
			hi = math.Max(op, cl) + 0.20*tr
			lo = math.Min(op, cl) - 0.20*tr
		case hoursAgo >= 6 && hoursAgo <= 10:
			if spec.Stage2Chg6PeakPct != nil {
				cl = c7
			} else {
				frac := float64(10-hoursAgo) / 5.0
				cl = c7 + frac*(c4-c7)
			}
			op = cl
			hi = cl + 0.35*tr
			lo = cl - 0.35*tr
		case hoursAgo == 25:
			cl = c24
			op = c24
			hi = c24 + 0.40*tr
			lo = c24 - 0.40*tr
		default:
			if hoursAgo < 25 {
				frac := float64(25-hoursAgo) / 15.0
				if frac > 1.0 {
					frac = 1.0
				}
				mid := c24 + frac*(c7-c24)
				osc := 0.22 * tr
				if idx%2 == 0 {
					cl = mid - osc
					op = mid + 0.5*osc
				} else {
					cl = mid + osc
					op = mid - 0.5*osc
				}
				hi = mid + 0.45*tr
				lo = mid - 0.45*tr
			} else {
				// Pre-24h bars: set high enough on Stage 2 Long if we want EMA50 > EMA20 (testing M1 EMA50 decoupling!)
				anchor := c24
				if spec.Stage2 {
					if !spec.IsShort {
						anchor = c24 + 28.0 // EMA50_1h stays ABOVE EMA20_1h (proving ASM1 no longer requires EMA20 > EMA50!)
					} else {
						anchor = c24 - 22.0 // EMA50_1h stays BELOW EMA20_1h
					}
				}
				cl = anchor
				op = anchor
				hi = anchor + 0.45*tr
				lo = anchor - 0.45*tr
			}
		}

		if spec.Stage2FlatEMA20Slope && hoursAgo >= 6 && hoursAgo <= 24 {
			if !spec.IsShort {
				cl = entryPrice + 12.0
				op = cl
				hi = cl + 0.3*tr
				lo = cl - 0.3*tr
			} else {
				cl = entryPrice - 12.0
				op = cl
				hi = cl + 0.3*tr
				lo = cl - 0.3*tr
			}
		}

		if spec.Opp1hFractalDist > 0 && hoursAgo == 30 {
			if !spec.IsShort {
				hi = entryPrice + spec.Opp1hFractalDist
			} else {
				lo = entryPrice - spec.Opp1hFractalDist
			}
		}

		barQV := baseQV1h
		barTBR := 0.50
		switch {
		case hoursAgo >= 9 && hoursAgo <= 28:
			barQV = preQVMult * baseQV1h
		case hoursAgo >= 2 && hoursAgo <= 4:
			barQV = impQVMult * baseQV1h
		case hoursAgo >= 5 && hoursAgo <= 7:
			barQV = impQVMult * baseQV1h
		case hoursAgo == 1:
			barQV = lastQVMult * baseQV1h
			barTBR = tbr
		}

		b := market.KlineBar{
			Time: ot, Open: op, High: hi, Low: lo, Close: cl, Volume: barQV / math.Max(cl, 1.0),
		}
		bars1h = append(bars1h, b)
		klines1h = append(klines1h, market.Kline{
			OpenTime:            ot,
			Open:                op,
			High:                hi,
			Low:                 lo,
			Close:               cl,
			Volume:              b.Volume,
			QuoteVolume:         barQV,
			TakerBuyQuoteVolume: barQV * barTBR,
		})
	}

	// Adjust 24h high/low at hoursAgo=18 & hoursAgo=3 if Stage2RPos24Target is set
	if spec.Stage2RPos24Target != nil {
		n := len(bars1h)
		rpos := *spec.Stage2RPos24Target
		if !spec.IsShort {
			// Fix lo24 = 95.0 -> hi24 = 95.0 + (entryPrice - 95.0) / rpos
			lo24 := 95.0
			hi24 := lo24 + (entryPrice-lo24)/rpos
			for j := n - 24; j < n; j++ {
				if bars1h[j].Low < lo24 {
					bars1h[j].Low = lo24 + 0.1
					klines1h[j].Low = bars1h[j].Low
				}
				if bars1h[j].High > hi24 {
					bars1h[j].High = hi24 - 0.1
					klines1h[j].High = bars1h[j].High
				}
			}
			bars1h[n-20].Low = lo24
			klines1h[n-20].Low = lo24
			bars1h[n-9].High = hi24
			klines1h[n-9].High = hi24
		} else {
			hi24 := 105.0
			lo24 := hi24 - (hi24-entryPrice)/rpos
			for j := n - 24; j < n; j++ {
				if bars1h[j].High > hi24 {
					bars1h[j].High = hi24 - 0.1
					klines1h[j].High = bars1h[j].High
				}
				if bars1h[j].Low < lo24 {
					bars1h[j].Low = lo24 + 0.1
					klines1h[j].Low = bars1h[j].Low
				}
			}
			bars1h[n-20].High = hi24
			klines1h[n-20].High = hi24
			bars1h[n-9].Low = lo24
			klines1h[n-9].Low = lo24
		}
	}

	// Build 30 closed 4h bars ending at latest closed 4h slot so M4 24x4h fractals can be planted cleanly.
	latest4hOpen := h.Truncate(4 * time.Hour).Add(-4 * time.Hour)
	const total4h = 30
	bars4h := make([]market.KlineBar, 0, total4h)
	for i := 0; i < total4h; i++ {
		barsBack := total4h - 1 - i // 0 is latest closed 4h bar (win4h[23])
		ot := latest4hOpen.Add(-time.Duration(barsBack) * 4 * time.Hour).UnixMilli()
		mid := entryPrice * 0.85
		if spec.IsShort {
			mid = entryPrice * 1.15
		}
		hi := mid + 2.0
		lo := mid - 2.0
		// win4h is bars4h[6..29] (length 24):
		//   barsBack == 2 -> win4h[21] (latest confirmable 5-bar pivot, inside active 12h window!)
		//   barsBack == 7 -> win4h[16] (outside active 12h window -> true macro 4h pivot!)
		if spec.Opp4hWaveFractalDist > 0 && barsBack == 2 {
			if !spec.IsShort {
				hi = entryPrice + spec.Opp4hWaveFractalDist
			} else {
				lo = entryPrice - spec.Opp4hWaveFractalDist
			}
		}
		if spec.Opp4hMacroDist > 0 && barsBack == 7 {
			if !spec.IsShort {
				hi = entryPrice + spec.Opp4hMacroDist
			} else {
				lo = entryPrice - spec.Opp4hMacroDist
			}
		}
		bars4h = append(bars4h, market.KlineBar{
			Time: ot, Open: mid, High: hi, Low: lo, Close: mid, Volume: 5000,
		})
	}

	// Build 60 closed 15m bars ending at [h-15m, h).
	const total15m = 60
	bars15m := make([]market.KlineBar, 0, total15m)
	atr15 := 1.0
	if spec.IsShort {
		atr15 = 0.8
	}
	targetDist15 := 0.55
	if spec.TriggerA {
		targetDist15 = 0.65
	}
	if spec.IsShort {
		targetDist15 = -targetDist15
	}
	if spec.Dist15mOverride != nil {
		targetDist15 = *spec.Dist15mOverride
	}

	base15 := entryPrice - targetDist15*atr15
	for i := 0; i < total15m; i++ {
		minsAgo := (total15m - i) * 15
		ot := h.Add(-time.Duration(minsAgo) * time.Minute).UnixMilli()
		rem := total15m - 1 - i // 0 is 15m[-1], 1 is 15m[-2], 2 is 15m[-3]

		op, cl, hi, lo, vol := base15, base15, base15+0.5*atr15, base15-0.5*atr15, 1000.0
		if !spec.TriggerA {
			if rem >= 1 && rem <= 5 {
				// Pullback bars in 15m[-6..-2]
				if !spec.IsShort {
					op = base15 + 0.25*atr15
					cl = base15 + 0.15*atr15
					hi = base15 + 0.35*atr15
					lo = base15 - 0.15*atr15
				} else {
					op = base15 - 0.25*atr15
					cl = base15 - 0.15*atr15
					hi = base15 + 0.15*atr15
					lo = base15 - 0.35*atr15
				}
			}
			// Reclaim mode control across c3 (rem=2), c2 (rem=1), c1 (rem=0):
			switch spec.ReclaimMode {
			case 2: // c2 directional body above EMA20, c1 red/counter body still holding above EMA20
				if rem == 1 {
					if !spec.IsShort {
						op = base15 + 0.05*atr15
						cl = base15 + 0.35*atr15
					} else {
						op = base15 - 0.05*atr15
						cl = base15 - 0.35*atr15
					}
					hi = math.Max(op, cl) + 0.1*atr15
					lo = math.Min(op, cl) - 0.1*atr15
				} else if rem == 0 {
					cl = entryPrice
					if !spec.IsShort {
						op = cl + 0.15*atr15 // red body on c1!
					} else {
						op = cl - 0.15*atr15 // green body on c1!
					}
					hi = math.Max(op, cl) + 0.1*atr15
					lo = math.Min(op, cl) - 0.1*atr15
				}
			case 3: // c3 directional body above EMA20, held on counter-body c2 and counter-body c1
				if rem == 2 {
					if !spec.IsShort {
						op = base15 + 0.05*atr15
						cl = base15 + 0.40*atr15
					} else {
						op = base15 - 0.05*atr15
						cl = base15 - 0.40*atr15
					}
					hi = math.Max(op, cl) + 0.1*atr15
					lo = math.Min(op, cl) - 0.1*atr15
				} else if rem == 1 {
					if !spec.IsShort {
						cl = base15 + 0.25*atr15 // > EMA20
						op = cl + 0.10*atr15     // red body
					} else {
						cl = base15 - 0.25*atr15 // < EMA20
						op = cl - 0.10*atr15     // green body
					}
					hi = math.Max(op, cl) + 0.1*atr15
					lo = math.Min(op, cl) - 0.1*atr15
				} else if rem == 0 {
					cl = entryPrice
					if !spec.IsShort {
						op = cl + 0.12*atr15 // red body
					} else {
						op = cl - 0.12*atr15 // green body
					}
					hi = math.Max(op, cl) + 0.1*atr15
					lo = math.Min(op, cl) - 0.1*atr15
				}
			case -1: // Broken c3 reclaim: c3 green above EMA20, c2 closes BELOW EMA20, c1 red above EMA20 -> MUST FAIL!
				if rem == 2 {
					if !spec.IsShort {
						op = base15 + 0.05*atr15
						cl = base15 + 0.40*atr15
					} else {
						op = base15 - 0.05*atr15
						cl = base15 - 0.40*atr15
					}
					hi = math.Max(op, cl) + 0.1*atr15
					lo = math.Min(op, cl) - 0.1*atr15
				} else if rem == 1 {
					if !spec.IsShort {
						cl = base15 - 0.25*atr15 // dipped BELOW EMA20!
						op = cl + 0.10*atr15
					} else {
						cl = base15 + 0.25*atr15 // spiked ABOVE EMA20!
						op = cl - 0.10*atr15
					}
					hi = math.Max(op, cl) + 0.1*atr15
					lo = math.Min(op, cl) - 0.1*atr15
				} else if rem == 0 {
					cl = entryPrice
					if !spec.IsShort {
						op = cl + 0.12*atr15 // red body on c1
					} else {
						op = cl - 0.12*atr15 // green body on c1
					}
					hi = math.Max(op, cl) + 0.1*atr15
					lo = math.Min(op, cl) - 0.1*atr15
				}
			default: // Mode 0: direct c1 directional body reclaim
				if rem == 0 {
					cl = entryPrice
					if !spec.IsShort {
						op = cl - 0.25*atr15
					} else {
						op = cl + 0.25*atr15
					}
					hi = math.Max(op, cl) + 0.1*atr15
					lo = math.Min(op, cl) - 0.1*atr15
				}
			}
		} else if rem == 0 {
			cl = entryPrice
			if !spec.IsShort {
				op = cl - 0.30*atr15
			} else {
				op = cl + 0.30*atr15
			}
			hi = math.Max(op, cl) + 0.1*atr15
			lo = math.Min(op, cl) - 0.1*atr15
		}

		bars15m = append(bars15m, market.KlineBar{
			Time: ot, Open: op, High: hi, Low: lo, Close: cl, Volume: vol,
		})
	}

	// If Dist15mOverride or Touch15mATRMult is requested, calibrate exact EMA20_15m[-1] & ATR14_15m!
	if spec.Dist15mOverride != nil {
		// Iteratively adjust bars15m[59].Close and entryPrice so exact (Close[-1]-EMA20[-1])/ATR14_15m == *Dist15mOverride
		for iter := 0; iter < 12; iter++ {
			emaSer, _ := computeEMASeriesFull(bars15m, 20)
			atrNow, _ := computeWilderATR14(bars15m)
			wantClose := emaSer[len(emaSer)-1] + (*spec.Dist15mOverride)*atrNow
			bars15m[len(bars15m)-1].Close = wantClose
			if spec.ReclaimMode == 0 {
				if !spec.IsShort {
					bars15m[len(bars15m)-1].Open = wantClose - 0.20*atrNow
				} else {
					bars15m[len(bars15m)-1].Open = wantClose + 0.20*atrNow
				}
			}
			if bars15m[len(bars15m)-1].High < math.Max(bars15m[len(bars15m)-1].Open, wantClose) {
				bars15m[len(bars15m)-1].High = math.Max(bars15m[len(bars15m)-1].Open, wantClose) + 0.05*atrNow
			}
			if bars15m[len(bars15m)-1].Low > math.Min(bars15m[len(bars15m)-1].Open, wantClose) {
				bars15m[len(bars15m)-1].Low = math.Min(bars15m[len(bars15m)-1].Open, wantClose) - 0.05*atrNow
			}
		}
	}
	if spec.Touch15mATRMult != nil {
		// Adjust lows/highs across 15m[-6..-1] so min(Low[-6..-1]) == EMA20_15m[-1] + (*Touch15mATRMult)*ATR14_15m
		for iter := 0; iter < 10; iter++ {
			emaSer, _ := computeEMASeriesFull(bars15m, 20)
			atrNow, _ := computeWilderATR14(bars15m)
			e1 := emaSer[len(emaSer)-1]
			if !spec.IsShort {
				wantMinLow := e1 + (*spec.Touch15mATRMult)*atrNow
				for j := len(bars15m) - 6; j < len(bars15m)-1; j++ {
					bars15m[j].Open = wantMinLow + 0.25*atrNow
					bars15m[j].Close = wantMinLow + 0.20*atrNow
					bars15m[j].High = wantMinLow + 0.40*atrNow
					bars15m[j].Low = wantMinLow + 0.10*atrNow
				}
				bars15m[len(bars15m)-3].Low = wantMinLow
				// Ensure c1 stays a valid green reclaim above wantMinLow and inside (0, 1.50] ATR15m
				last := len(bars15m) - 1
				bars15m[last].Close = e1 + 0.85*atrNow
				bars15m[last].Open = e1 + 0.70*atrNow
				bars15m[last].High = e1 + 0.95*atrNow
				bars15m[last].Low = e1 + 0.65*atrNow
			} else {
				wantMaxHigh := e1 - (*spec.Touch15mATRMult)*atrNow
				for j := len(bars15m) - 6; j < len(bars15m)-1; j++ {
					bars15m[j].Open = wantMaxHigh - 0.25*atrNow
					bars15m[j].Close = wantMaxHigh - 0.20*atrNow
					bars15m[j].Low = wantMaxHigh - 0.40*atrNow
					bars15m[j].High = wantMaxHigh - 0.10*atrNow
				}
				bars15m[len(bars15m)-3].High = wantMaxHigh
				last := len(bars15m) - 1
				bars15m[last].Close = e1 - 0.85*atrNow
				bars15m[last].Open = e1 - 0.70*atrNow
				bars15m[last].Low = e1 - 0.95*atrNow
				bars15m[last].High = e1 - 0.65*atrNow
			}
		}
		entryPrice = bars15m[len(bars15m)-1].Close
		markPrice = entryPrice / (1.0 - spec.MarkBasis)
	}

	oiNow := oiVal / entryPrice
	oi1h := oiNow / (1.0 + oiChg1h)
	oi4h := oiNow / (1.0 + oiChg4h)
	oi6h := oiNow / (1.0 + oiChg6h)

	flowCnt := spec.FlowBuckets4h
	if flowCnt <= 0 {
		flowCnt = 44
	}
	nf4Each := spec.NetFlow4hEach
	if !spec.HasNetFlow4hOverride && nf4Each == 0 {
		if !spec.IsShort {
			nf4Each = 15_000.0
		} else {
			nfEach := -15_000.0
			nf4Each = nfEach
		}
	}
	var flowBuckets []RouteFlowBucket
	if spec.OverrideLast1hFlow == nil {
		flowBuckets = makeClosedRouteFlowBuckets(h, flowCnt, nf4Each, gls, tls, nil)
	} else {
		cnt1h := spec.Last1hFlowBuckets
		if cnt1h <= 0 {
			cnt1h = 12
		}
		for i := 0; i < cnt1h; i++ {
			ts := h.Add(-time.Duration(i+1) * 5 * time.Minute).Unix()
			v := *spec.OverrideLast1hFlow
			fb := RouteFlowBucket{Ts: ts, NetFlowQuote: &v}
			if i == 0 {
				fb.GlobalLSAccount = rf64p(gls)
				fb.TopLSPosition = rf64p(tls)
			}
			flowBuckets = append(flowBuckets, fb)
		}
		// Fill remaining [h-4h, h-1h) buckets (36 buckets max) with nf4Each
		for i := 12; i < 46; i++ {
			ts := h.Add(-time.Duration(i+1) * 5 * time.Minute).Unix()
			v := nf4Each
			flowBuckets = append(flowBuckets, RouteFlowBucket{Ts: ts, NetFlowQuote: &v})
		}
	}

	return RouteSymbolInput{
		Symbol:               spec.Symbol,
		SnapshotAt:           snapAt,
		LastPrice:            entryPrice,
		MarkPrice:            markPrice,
		PriceChange24hPct:    (entryPrice/c24 - 1.0) * 100.0,
		QuoteVolume24h:       qv,
		FundingRate:          funding,
		FundingKnown:         true,
		OpenInterestBase:     &oiNow,
		OpenInterestValueUSD: &oiVal,
		HistorySnapshots: []RouteSnapshotPoint{
			{
				CapturedAt:       h.Add(-1 * time.Hour).Add(-30 * time.Second),
				LastPrice:        c1,
				MarkPrice:        c1,
				OpenInterestBase: &oi1h,
			},
			{
				CapturedAt:       h.Add(-4 * time.Hour).Add(-30 * time.Second),
				LastPrice:        c4,
				MarkPrice:        c4,
				OpenInterestBase: &oi4h,
			},
			{
				CapturedAt:       h.Add(-6 * time.Hour).Add(-30 * time.Second),
				LastPrice:        c7,
				MarkPrice:        c7,
				OpenInterestBase: &oi6h,
			},
		},
		FlowBuckets: flowBuckets,
		Bars1h:      bars1h,
		Klines1h:    klines1h,
		Bars4h:      bars4h,
		Bars15m:     bars15m,
	}
}

func TestAmpStructureMomentum_IdentityRuleHashAndStoreWiring(t *testing.T) {
	ev := NewAmpStructureMomentumEvaluator()
	if ev.BucketID() != store.BucketIDAmpStructureMomentum {
		t.Fatalf("BucketID = %q, want %q", ev.BucketID(), store.BucketIDAmpStructureMomentum)
	}
	const wantHash = "bfbb3fd86dfe"
	if ev.RuleHash() != wantHash {
		t.Fatalf("RuleHash = %q, want %q", ev.RuleHash(), wantHash)
	}
	if ASMStage2MinVolExp != 0.72 || ASMStage2MaxVolExp != 3.00 ||
		ASMTrigBMaxTrueOppWick1h != 0.45 || ASMTrigBStopATR1hFloorMult != 0.95 || ASMMinRoomR4h != 1.20 {
		t.Fatalf("unexpected calibrated ASM1 constants")
	}
	if !ev.IsUnvalidatedCandidate() {
		t.Fatalf("IsUnvalidatedCandidate must be true for shadow candidate ASM1")
	}
	if len(store.AllKnownRouteBucketIDs) != 8 || store.AllKnownRouteBucketIDs[7] != store.BucketIDAmpStructureMomentum {
		t.Fatalf("AllKnownRouteBucketIDs = %v, want 8th bucket %q", store.AllKnownRouteBucketIDs, store.BucketIDAmpStructureMomentum)
	}
	if store.DefaultBucketMakerEntry(store.BucketIDAmpStructureMomentum) {
		t.Fatalf("DefaultBucketMakerEntry(amp_structure_momentum) must be false (taker-canonical)")
	}
	if got := store.DefaultBucketExitMode(store.BucketIDAmpStructureMomentum); got != store.RouteExitModeAmpLadderTrailV1 {
		t.Fatalf("DefaultBucketExitMode = %q, want %q", got, store.RouteExitModeAmpLadderTrailV1)
	}
	if got := store.DefaultBucketTimeExitHours(store.BucketIDAmpStructureMomentum); got != 16.0 {
		t.Fatalf("DefaultBucketTimeExitHours = %.1f, want 16.0", got)
	}
	if looked, ok := LookupBucketEvaluator(store.BucketIDAmpStructureMomentum); !ok || looked.RuleHash() != wantHash {
		t.Fatalf("LookupBucketEvaluator(amp_structure_momentum) failed: ok=%v", ok)
	}
	// Verify zero regression on existing frozen hashes (v3 Freeze Covenant + PRM1)
	if ampEv, ok := LookupBucketEvaluator(store.BucketIDAmpMomentum); !ok || ampEv.RuleHash() != "756f8e8940a9" {
		t.Fatalf("amp_momentum RuleHash mutated! got %v", ampEv)
	}
	if prmEv, ok := LookupBucketEvaluator(store.BucketIDPosRetestMomentum); !ok || prmEv.RuleHash() != "6986ef9abd6c" {
		t.Fatalf("pos_retest_momentum RuleHash mutated! got %v", prmEv)
	}
}

func TestAmpStructureMomentum_M1_ImpulseMemoryAndPullbackRetentionBoundaries(t *testing.T) {
	evalHour := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	btcRange := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)
	ev := NewAmpStructureMomentumEvaluator()
	v3Ev := NewAmpMomentumEvaluator()

	// 1. Baseline Stage 2 Long & Short during pullback (negative chg_4h, negative oi_chg_4h,
	//    red 1h pullback bar, EMA20_1h < EMA50_1h): MUST fire ASM1 while v3 rejects!
	baseLong := buildASMCandidateFixture(evalHour, defaultASMStage2TrigBLongSpec("S2PBLONGUSDT"))
	baseShort := buildASMCandidateFixture(evalHour, defaultASMStage2TrigBShortSpec("S2PBSHORTUSDT"))

	v3Out := v3Ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: []RouteSymbolInput{btcRange, baseLong, baseShort}})
	if len(v3Out.Signals) != 0 {
		t.Fatalf("expected v3 to reject pullback-cooling Stage 2 fixtures, got %d signals", len(v3Out.Signals))
	}
	asmOut := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: []RouteSymbolInput{btcRange, baseLong, baseShort}})
	if !asmOut.Telemetry.ConservationOK || len(asmOut.Signals) != 2 {
		t.Fatalf("expected ASM1 to fire both Stage 2 pullback Long & Short, got %d (reasons=%v)", len(asmOut.Signals), asmOut.ReasonCounts)
	}

	// 2. Impulse RVOL_4h_pre(t-k) >= 1.35 boundary (pre-impulse 1h[-28..-9] = 1.0)
	//    For lag=1 (1h[-5..-2]), all 4 bars have QV = ImpulseLag1to3QVMult * baseQV!
	rvolPass := defaultASMStage2TrigBLongSpec("RVOLPASSUSDT")
	rvolPass.ImpulseLag1to3QVMult = 1.350
	rvolPass.Last1hQVMult = 1.10
	rvolFail := rvolPass
	rvolFail.Symbol = "RVOLFAILUSDT"
	rvolFail.ImpulseLag1to3QVMult = 1.349

	// 3. Impulse 6h directional return >= 6.0% boundary
	chg6PassVal := 6.001
	chg6FailVal := 5.999
	chg6Pass := defaultASMStage2TrigBLongSpec("CHG6PASSUSDT")
	chg6Pass.Stage2Chg6PeakPct = &chg6PassVal
	chg6Fail := defaultASMStage2TrigBLongSpec("CHG6FAILUSDT")
	chg6Fail.Stage2Chg6PeakPct = &chg6FailVal

	// 4. Wave 6h OI build >= 0.0%L / -1.5%S boundary
	oi6LongPass := defaultASMStage2TrigBLongSpec("OI6LPASSUSDT")
	oi6LongPass.OIChg6h = 0.000
	oi6LongPass.HasOIChg6hOverride = true
	oi6LongFail := oi6LongPass
	oi6LongFail.Symbol = "OI6LFAILUSDT"
	oi6LongFail.OIChg6h = -0.0001

	oi6ShortPass := defaultASMStage2TrigBShortSpec("OI6SPASSUSDT")
	oi6ShortPass.OIChg6h = -0.01499
	oi6ShortPass.HasOIChg6hOverride = true
	oi6ShortFail := oi6ShortPass
	oi6ShortFail.Symbol = "OI6SFAILUSDT"
	oi6ShortFail.OIChg6h = -0.01501

	// 5. Pullback chg_4h cooling boundary: -3.999%L pass vs -4.001%L fail; +3.999%S pass vs +4.001%S fail
	c4LPassV, c4LFailV := -3.999, -4.001
	c4LPass := defaultASMStage2TrigBLongSpec("C4LPASSUSDT")
	c4LPass.Stage2Chg4Override = &c4LPassV
	c4LFail := defaultASMStage2TrigBLongSpec("C4LFAILUSDT")
	c4LFail.Stage2Chg4Override = &c4LFailV

	c4SPassV, c4SFailV := 3.999, 4.001
	c4SPass := defaultASMStage2TrigBShortSpec("C4SPASSUSDT")
	c4SPass.Stage2Chg4Override = &c4SPassV
	c4SFail := defaultASMStage2TrigBShortSpec("C4SFAILUSDT")
	c4SFail.Stage2Chg4Override = &c4SFailV

	// 6. Pullback 1h volume contraction: QV_1h[-1] == maxPrior3QV1h (pass) vs > maxPrior3QV1h (fail)
	qvContrPass := defaultASMStage2TrigBLongSpec("QVPBPASSUSDT")
	qvContrPass.ImpulseLag1to3QVMult = 1.80
	qvContrPass.Last1hQVMult = 1.800
	qvContrFail := qvContrPass
	qvContrFail.Symbol = "QVPBFAILUSDT"
	qvContrFail.Last1hQVMult = 1.801

	// 7. EMA20_1h 4h slope failure & rpos_24h 0.600 pass vs 0.599 fail
	flatSlope := defaultASMStage2TrigBLongSpec("FLATEMAUSDT")
	flatSlope.Stage2FlatEMA20Slope = true

	rposPassV, rposFailV := 0.601, 0.599
	rposPass := defaultASMStage2TrigBLongSpec("RPOSPASSUSDT")
	rposPass.Stage2RPos24Target = &rposPassV
	rposFail := defaultASMStage2TrigBLongSpec("RPOSFAILUSDT")
	rposFail.Stage2RPos24Target = &rposFailV

	batch := []RouteSymbolInput{
		btcRange,
		buildASMCandidateFixture(evalHour, rvolPass),
		buildASMCandidateFixture(evalHour, rvolFail),
		buildASMCandidateFixture(evalHour, chg6Pass),
		buildASMCandidateFixture(evalHour, chg6Fail),
		buildASMCandidateFixture(evalHour, oi6LongPass),
		buildASMCandidateFixture(evalHour, oi6LongFail),
		buildASMCandidateFixture(evalHour, oi6ShortPass),
		buildASMCandidateFixture(evalHour, oi6ShortFail),
		buildASMCandidateFixture(evalHour, c4LPass),
		buildASMCandidateFixture(evalHour, c4LFail),
		buildASMCandidateFixture(evalHour, c4SPass),
		buildASMCandidateFixture(evalHour, c4SFail),
		buildASMCandidateFixture(evalHour, qvContrPass),
		buildASMCandidateFixture(evalHour, qvContrFail),
		buildASMCandidateFixture(evalHour, flatSlope),
		buildASMCandidateFixture(evalHour, rposPass),
		buildASMCandidateFixture(evalHour, rposFail),
	}
	res := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: batch})
	if !res.Telemetry.ConservationOK {
		t.Fatalf("conservation failed: %+v", res.Telemetry)
	}
	fired := make(map[string]bool)
	for _, s := range res.Signals {
		fired[s.Symbol] = true
	}
	for _, wantFire := range []string{
		"RVOLPASSUSDT", "CHG6PASSUSDT", "OI6LPASSUSDT", "OI6SPASSUSDT",
		"C4LPASSUSDT", "C4SPASSUSDT", "QVPBPASSUSDT", "RPOSPASSUSDT",
	} {
		if !fired[wantFire] {
			t.Fatalf("expected just-pass M1 fixture %s to fire, suppressions=%+v", wantFire, res.Suppressions)
		}
	}
	for _, wantBlock := range []string{
		"RVOLFAILUSDT", "CHG6FAILUSDT", "OI6LFAILUSDT", "OI6SFAILUSDT",
		"C4LFAILUSDT", "C4SFAILUSDT", "QVPBFAILUSDT", "FLATEMAUSDT", "RPOSFAILUSDT",
	} {
		if fired[wantBlock] {
			t.Fatalf("expected just-fail M1 fixture %s to be suppressed!", wantBlock)
		}
	}

	// 8. M1 Counter-Regime BTC RS on rs_24h (>= 10%) & rs_6h (>= 2.0%) during BTC down:
	btcDown := buildAmpBTCFixture(evalHour, TP1BTCRegimeDown)
	btcSt := evaluateASMBTCMacroState([]RouteSymbolInput{btcDown}, evalHour)
	if !btcSt.OK {
		t.Fatalf("btcSt not OK in down regime")
	}
	// Construct exact rs_6h = +2.001% (just-pass) vs +1.999% (just-fail) while rs_4h = -2.0% (< +3.5%)
	wantChg6Pass := btcSt.Chg6hPct + 2.001
	wantChg6Fail := btcSt.Chg6hPct + 1.999
	// Ensure Stage 2 6h impulse >= 6.0% holds at lag=2 while lag=0 chg_6h tests counter-regime rs_6h!
	makeRS6Sym := func(sym string, chg6Now float64) RouteSymbolInput {
		in := buildASMCandidateFixture(evalHour, defaultASMStage2TrigBLongSpec(sym))
		n := len(in.Bars1h)
		curC := in.Bars1h[n-1].Close
		c7Now := curC / (1.0 + chg6Now/100.0)
		in.Bars1h[n-7].Close = c7Now
		in.Klines1h[n-7].Close = c7Now
		if in.Bars1h[n-7].High < c7Now {
			in.Bars1h[n-7].High = c7Now + 1.0
			in.Klines1h[n-7].High = in.Bars1h[n-7].High
		}
		if in.Bars1h[n-7].Low > c7Now {
			in.Bars1h[n-7].Low = c7Now - 1.0
			in.Klines1h[n-7].Low = in.Bars1h[n-7].Low
		}
		return in
	}
	rsOut := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{btcDown, makeRS6Sym("RS6PASSUSDT", wantChg6Pass), makeRS6Sym("RS6FAILUSDT", wantChg6Fail)},
	})
	if len(rsOut.Signals) != 1 || rsOut.Signals[0].Symbol != "RS6PASSUSDT" || rsOut.ReasonCounts[ReasonASMBTCMacroVeto] != 1 {
		t.Fatalf("expected RS6PASSUSDT to fire and RS6FAILUSDT to hit asm_btc_macro_veto, got sigs=%+v reasons=%v",
			rsOut.Signals, rsOut.ReasonCounts)
	}
}

func TestAmpStructureMomentum_M2_TrueExteriorWickAndDualHorizonFlowBoundaries(t *testing.T) {
	evalHour := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	btc := buildAmpBTCFixture(evalHour, TP1BTCRegimeUp)
	ev := NewAmpStructureMomentumEvaluator()

	// 1. Exterior true_opp_wick_1h <= 0.45 on a RED 1h pullback candle (where 1-CLV > 0.70!)
	wPass, wFail := 0.4499, 0.4501
	wickLongPass := defaultASMStage2TrigBLongSpec("WICKLPASSUSDT")
	wickLongPass.TrueOppWick1hTarget = &wPass
	wickLongFail := defaultASMStage2TrigBLongSpec("WICKLFAILUSDT")
	wickLongFail.TrueOppWick1hTarget = &wFail

	wickShortPass := defaultASMStage2TrigBShortSpec("WICKSPASSUSDT")
	wickShortPass.TrueOppWick1hTarget = &wPass
	wickShortFail := defaultASMStage2TrigBShortSpec("WICKSFAILUSDT")
	wickShortFail.TrueOppWick1hTarget = &wFail

	// 2. Dual-horizon flow: nf4h negative (-40k/bucket in [-4h,-1h)) rescued by nf1h positive (+50k/bucket in [-1h,0))
	pos1hFlow := 50_000.0
	neg1hFlow := -5_000.0
	flow1hRescuePass := defaultASMStage2TrigBLongSpec("FLOW1HPASSUSDT")
	flow1hRescuePass.NetFlow4hEach = -30_000.0
	flow1hRescuePass.HasNetFlow4hOverride = true
	flow1hRescuePass.OverrideLast1hFlow = &pos1hFlow // 10*50k - 34*30k = -520k (nf4h < 0!), nf1h = +500k > 0!
	flow1hRescuePass.Last1hFlowBuckets = 10          // exact 10/12 minimum!

	flow1hShortage := flow1hRescuePass
	flow1hShortage.Symbol = "FLOW1HSHORTAGEUSDT"
	flow1hShortage.Last1hFlowBuckets = 9 // 9/12 < 10 -> fail closed as route_flow_bucket_shortage!

	flowBothUnaligned := flow1hRescuePass
	flowBothUnaligned.Symbol = "FLOWBOTHFAILUSDT"
	flowBothUnaligned.OverrideLast1hFlow = &neg1hFlow
	flowBothUnaligned.Last1hFlowBuckets = 12

	// 3. TBR_1h 0.4701 pass vs 0.4699 fail (Long); oi_chg_1h -0.01499 pass vs -0.01501 fail
	tbrPass := defaultASMStage2TrigBLongSpec("TBRPASSUSDT")
	tbrPass.TakerBuyRatio1h = 0.4701
	tbrFail := defaultASMStage2TrigBLongSpec("TBRFAILUSDT")
	tbrFail.TakerBuyRatio1h = 0.4699

	oi1Pass := defaultASMStage2TrigBLongSpec("OI1PASSUSDT")
	oi1Pass.OIChg1h = -0.01499
	oi1Pass.HasOIChg1hOverride = true
	oi1Fail := defaultASMStage2TrigBLongSpec("OI1FAILUSDT")
	oi1Fail.OIChg1h = -0.01501
	oi1Fail.HasOIChg1hOverride = true

	// Use range BTC so Short leg isn't counter-trend vetoed in BTC up
	btcRange := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)
	_ = btc
	out := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols: []RouteSymbolInput{
			btcRange,
			buildASMCandidateFixture(evalHour, wickLongPass),
			buildASMCandidateFixture(evalHour, wickLongFail),
			buildASMCandidateFixture(evalHour, wickShortPass),
			buildASMCandidateFixture(evalHour, wickShortFail),
			buildASMCandidateFixture(evalHour, flow1hRescuePass),
			buildASMCandidateFixture(evalHour, flow1hShortage),
			buildASMCandidateFixture(evalHour, flowBothUnaligned),
			buildASMCandidateFixture(evalHour, tbrPass),
			buildASMCandidateFixture(evalHour, tbrFail),
			buildASMCandidateFixture(evalHour, oi1Pass),
			buildASMCandidateFixture(evalHour, oi1Fail),
		},
	})
	if !out.Telemetry.ConservationOK {
		t.Fatalf("conservation failed: %+v", out.Telemetry)
	}
	fired := make(map[string]bool)
	for _, s := range out.Signals {
		fired[s.Symbol] = true
	}
	for _, sym := range []string{"WICKLPASSUSDT", "WICKSPASSUSDT", "FLOW1HPASSUSDT", "TBRPASSUSDT", "OI1PASSUSDT"} {
		if !fired[sym] {
			t.Fatalf("expected M2 just-pass %s to fire, suppressions=%+v", sym, out.Suppressions)
		}
	}
	for _, sym := range []string{"WICKLFAILUSDT", "WICKSFAILUSDT", "FLOW1HSHORTAGEUSDT", "FLOWBOTHFAILUSDT", "TBRFAILUSDT", "OI1FAILUSDT"} {
		if fired[sym] {
			t.Fatalf("expected M2 just-fail %s to be suppressed", sym)
		}
	}
	if out.ReasonCounts[ReasonRouteFlowBucketShortage] != 1 {
		t.Fatalf("expected 1 route_flow_bucket_shortage for 9/12 1h buckets, got %v", out.ReasonCounts)
	}
}

func TestAmpStructureMomentum_M3_PhaseAligned15mReclaimAndDistBoundaries(t *testing.T) {
	evalHour := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	btcRange := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)
	ev := NewAmpStructureMomentumEvaluator()

	// 1. Value-zone touch EMA20_15m + 0.60*ATR14_15m boundary
	tPass, tFail := 0.599, 0.602
	touchPass := defaultASMStage2TrigBLongSpec("TOUCHPASSUSDT")
	touchPass.Touch15mATRMult = &tPass
	touchFail := defaultASMStage2TrigBLongSpec("TOUCHFAILUSDT")
	touchFail.Touch15mATRMult = &tFail

	// 2. Reclaim-and-hold modes: Mode 0 (c1), Mode 2 (c2 held), Mode 3 (c3 held), Mode -1 (c3 broken by c2)
	recC2 := defaultASMStage2TrigBLongSpec("RECC2PASSUSDT")
	recC2.ReclaimMode = 2
	recC3 := defaultASMStage2TrigBLongSpec("RECC3PASSUSDT")
	recC3.ReclaimMode = 3
	recBroken := defaultASMStage2TrigBLongSpec("RECC3BROKENUSDT")
	recBroken.ReclaimMode = -1

	// 3. dist_ema20_15m_atr boundaries:
	//    0.00 (fail), +1.499 (pass), +1.502 (fail -> trig15m), +2.15 in Stage 2 (trig15m, NOT exhaustion), +2.22 in Stage 2 (exhaustion!)
	dZero, dTopPass, dTopFail, dS2Mid, dS2Exh := -0.001, 1.498, 1.503, 2.15, 2.22
	distZeroFail := defaultASMStage2TrigBLongSpec("DISTZEROFAILUSDT")
	distZeroFail.Dist15mOverride = &dZero
	distTopPass := defaultASMStage2TrigBLongSpec("DISTTOPPASSUSDT")
	distTopPass.Dist15mOverride = &dTopPass
	distTopFail := defaultASMStage2TrigBLongSpec("DISTTOPFAILUSDT")
	distTopFail.Dist15mOverride = &dTopFail
	distS2Mid := defaultASMStage2TrigBLongSpec("DISTS2MIDUSDT")
	distS2Mid.Dist15mOverride = &dS2Mid
	distS2Exh := defaultASMStage2TrigBLongSpec("DISTS2EXHUSDT")
	distS2Exh.Dist15mOverride = &dS2Exh

	// Note: 11 long Pass-1 survivors exceed Top-8 per-direction cap unless split into <=8 batches!
	out1 := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols: []RouteSymbolInput{
			btcRange,
			buildASMCandidateFixture(evalHour, touchPass),
			buildASMCandidateFixture(evalHour, touchFail),
			buildASMCandidateFixture(evalHour, recC2),
			buildASMCandidateFixture(evalHour, recC3),
			buildASMCandidateFixture(evalHour, recBroken),
		},
	})
	out2 := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols: []RouteSymbolInput{
			btcRange,
			buildASMCandidateFixture(evalHour, distZeroFail),
			buildASMCandidateFixture(evalHour, distTopPass),
			buildASMCandidateFixture(evalHour, distTopFail),
			buildASMCandidateFixture(evalHour, distS2Mid),
			buildASMCandidateFixture(evalHour, distS2Exh),
		},
	})
	if !out1.Telemetry.ConservationOK || !out2.Telemetry.ConservationOK {
		t.Fatalf("conservation failed")
	}
	fired := make(map[string]bool)
	reasonBySym := make(map[string]string)
	for _, o := range []RouteEvalOutput{out1, out2} {
		for _, s := range o.Signals {
			fired[s.Symbol] = true
		}
		for _, sup := range o.Suppressions {
			reasonBySym[sup.Symbol] = sup.Reason
		}
	}
	for _, sym := range []string{"TOUCHPASSUSDT", "RECC2PASSUSDT", "RECC3PASSUSDT", "DISTTOPPASSUSDT"} {
		if !fired[sym] {
			t.Fatalf("expected M3 just-pass %s to fire (reason=%s)", sym, reasonBySym[sym])
		}
	}
	for _, sym := range []string{"TOUCHFAILUSDT", "RECC3BROKENUSDT", "DISTZEROFAILUSDT", "DISTTOPFAILUSDT", "DISTS2MIDUSDT"} {
		if fired[sym] || reasonBySym[sym] != ReasonASMTrig15mNotMatched {
			t.Fatalf("expected %s to fail with asm_trig15m_not_matched, fired=%v reason=%s", sym, fired[sym], reasonBySym[sym])
		}
	}
	if fired["DISTS2EXHUSDT"] || reasonBySym["DISTS2EXHUSDT"] != ReasonASMExhaustionVeto {
		t.Fatalf("expected Stage-2 dist=2.22 > 2.20 to hit asm_exhaustion_veto, got reason=%s", reasonBySym["DISTS2EXHUSDT"])
	}
}

func TestAmpStructureMomentum_M4_Macro24x4hRoomRAndActiveWaveExemptionBoundaries(t *testing.T) {
	evalHour := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	btcRange := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)
	ev := NewAmpStructureMomentumEvaluator()

	// Measure exact StopDistance of defaultASMStage2TrigBLongSpec first
	probe := buildASMCandidateFixture(evalHour, defaultASMStage2TrigBLongSpec("PROBEUSDT"))
	probeOut := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: []RouteSymbolInput{btcRange, probe}})
	if len(probeOut.Signals) != 1 {
		t.Fatalf("expected PROBEUSDT to fire, reasons=%v", probeOut.ReasonCounts)
	}
	stopDist := probeOut.Signals[0].StopDistance

	// 1. 48x1h intra-wave fractal only +0.75R away (killed v3!) -> ignored by M4 (fires!)
	intra1h := defaultASMStage2TrigBLongSpec("INTRA1HPASSUSDT")
	intra1h.Opp1hFractalDist = 0.75 * stopDist

	// 2. 4h fractal inside active 12h impulse window (win4h[21], [00:00,04:00) at evalHour=12:00) only +0.80R away -> exempted by M4 (fires!)
	wave4h := defaultASMStage2TrigBLongSpec("WAVE4HEXEMPTUSDT")
	wave4h.Opp4hWaveFractalDist = 0.80 * stopDist

	// 3. Prior macro 4h fractal outside active 12h window (win4h[16]): 1.201*stopDist (just-pass) vs 1.199*stopDist (just-fail)
	macro4hPass := defaultASMStage2TrigBLongSpec("MACRO4HPASSUSDT")
	macro4hPass.Opp4hMacroDist = 1.201 * stopDist
	macro4hFail := defaultASMStage2TrigBLongSpec("MACRO4HFAILUSDT")
	macro4hFail.Opp4hMacroDist = 1.199 * stopDist

	out := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols: []RouteSymbolInput{
			btcRange,
			buildASMCandidateFixture(evalHour, intra1h),
			buildASMCandidateFixture(evalHour, wave4h),
			buildASMCandidateFixture(evalHour, macro4hPass),
			buildASMCandidateFixture(evalHour, macro4hFail),
		},
	})
	if !out.Telemetry.ConservationOK {
		t.Fatalf("conservation failed: %+v", out.Telemetry)
	}
	fired := make(map[string]RouteSignal)
	for _, s := range out.Signals {
		fired[s.Symbol] = s
	}
	for _, sym := range []string{"INTRA1HPASSUSDT", "WAVE4HEXEMPTUSDT", "MACRO4HPASSUSDT"} {
		if _, ok := fired[sym]; !ok {
			t.Fatalf("expected M4 %s to fire, suppressions=%+v", sym, out.Suppressions)
		}
	}
	if _, ok := fired["MACRO4HFAILUSDT"]; ok || out.ReasonCounts[ReasonASMInsufficientRoomR] != 1 {
		t.Fatalf("expected MACRO4HFAILUSDT to fail with asm_insufficient_room_r, reasons=%v", out.ReasonCounts)
	}
}

func TestAmpStructureMomentum_CooldownsRouterCapsAndShadowServiceStressGrading(t *testing.T) {
	evalHour := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	btcUp := buildAmpBTCFixture(evalHour, TP1BTCRegimeUp)
	ev := NewAmpStructureMomentumEvaluator()

	// 1. Stage 1 Trigger A Long + 12h same-dir / 8h opp-dir cooldowns
	s1TrigA := defaultASMStage1TrigBLongSpec("TRIGALONGUSDT")
	s1TrigA.TriggerA = true
	s1TrigA.TakerBuyRatio1h = 0.58
	symIn := buildASMCandidateFixture(evalHour, s1TrigA)

	out0 := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: []RouteSymbolInput{btcUp, symIn}})
	if len(out0.Signals) != 1 {
		t.Fatalf("expected Stage 1 Trigger A to fire, reasons=%v suppressions=%+v", out0.ReasonCounts, out0.Suppressions)
	}

	// Same-dir +11h blocked, +12h unblocked
	cdSame11 := map[string]time.Time{P47CooldownKey("TRIGALONGUSDT", "long"): evalHour.Add(-11 * time.Hour)}
	if res := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: []RouteSymbolInput{btcUp, symIn}, Cooldowns: cdSame11}); len(res.Signals) != 0 || res.ReasonCounts[ReasonRouteCooldownActive] != 1 {
		t.Fatalf("expected 12h same-dir cooldown active at +11h")
	}
	cdSame12 := map[string]time.Time{P47CooldownKey("TRIGALONGUSDT", "long"): evalHour.Add(-12 * time.Hour)}
	if res := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: []RouteSymbolInput{btcUp, symIn}, Cooldowns: cdSame12}); len(res.Signals) != 1 {
		t.Fatalf("expected 12h same-dir cooldown expired at +12h")
	}

	// Opp-dir +7h blocked, +8h unblocked
	cdOpp7 := map[string]time.Time{P47CooldownKey("TRIGALONGUSDT", "short"): evalHour.Add(-7 * time.Hour)}
	if res := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: []RouteSymbolInput{btcUp, symIn}, Cooldowns: cdOpp7}); len(res.Signals) != 0 || res.ReasonCounts[ReasonRouteCooldownActive] != 1 {
		t.Fatalf("expected 8h opp-dir cooldown active at +7h")
	}
	cdOpp8 := map[string]time.Time{P47CooldownKey("TRIGALONGUSDT", "short"): evalHour.Add(-8 * time.Hour)}
	if res := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: []RouteSymbolInput{btcUp, symIn}, Cooldowns: cdOpp8}); len(res.Signals) != 1 {
		t.Fatalf("expected 8h opp-dir cooldown expired at +8h")
	}

	// 2. ArbitrateRoutes caps for amp_structure_momentum: 1/hr, 4/day total, 3/day per leg + Tier-2C exp_score tie-break
	mkASMSig := func(sym, dir string, expScore float64) RouteSignal {
		return RouteSignal{
			BucketID:      store.BucketIDAmpStructureMomentum,
			RuleHash:      ev.RuleHash(),
			EvalHour:      evalHour,
			Symbol:        sym,
			Direction:     dir,
			EntryRefPrice: 100,
			StopDistance:  4,
			StopLoss:      96,
			ExitMode:      store.RouteExitModeAmpLadderTrailV1,
			TimeExitHours: 16.0,
			Features:      []RouteFeatureKV{{Key: "exp_score", Value: expScore}},
		}
	}
	// Two competing ASM1 signals in same hour -> higher exp_score wins, 2nd is capped at 1/hr!
	arb1 := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled:       true,
		TraderID:                "t1",
		EvalHour:                evalHour,
		MaxPositions:            4,
		MaxSameSidePerBucket:    4,
		MaxSameSideOpensPerHour: -1, // disable portfolio same-side cap to isolate bucket 1/hr cap
		BucketConfigs:           map[string]store.RouteBucketConfig{store.BucketIDAmpStructureMomentum: {Mode: store.RouteModeLiveFull}},
		RawSignals:              []RouteSignal{mkASMSig("LOWEXPUSDT", "long", 2.10), mkASMSig("HIEXPUSDT", "long", 3.85)},
	})
	if len(arb1.Selected) != 1 || arb1.Selected[0].Symbol != "HIEXPUSDT" || arb1.Counts[RouteDispositionCappedBucketHour] != 1 {
		t.Fatalf("expected HIEXPUSDT selected via Tier-2C exp_score and LOWEXPUSDT capped_bucket_per_hour, got %+v", arb1)
	}

	// 3/leg/day cap on long while short still allowed up to 4/day total
	dayStart := evalHour.Truncate(24 * time.Hour)
	arbLeg := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled:       true,
		TraderID:                "t1",
		EvalHour:                evalHour,
		MaxPositions:            4,
		MaxSameSidePerBucket:    4,
		MaxSameSideOpensPerHour: -1,
		BucketConfigs:           map[string]store.RouteBucketConfig{store.BucketIDAmpStructureMomentum: {Mode: store.RouteModeLiveFull}},
		OpensToday: []RouteHourlyOpen{
			{Symbol: "A1USDT", Direction: "long", BucketID: store.BucketIDAmpStructureMomentum, EvalHour: dayStart.Add(1 * time.Hour)},
			{Symbol: "A2USDT", Direction: "long", BucketID: store.BucketIDAmpStructureMomentum, EvalHour: dayStart.Add(3 * time.Hour)},
			{Symbol: "A3USDT", Direction: "long", BucketID: store.BucketIDAmpStructureMomentum, EvalHour: dayStart.Add(5 * time.Hour)},
		},
		RawSignals: []RouteSignal{mkASMSig("A4LONGUSDT", "long", 4.0), mkASMSig("A4SHORTUSDT", "short", 3.0)},
	})
	if len(arbLeg.Selected) != 1 || arbLeg.Selected[0].Symbol != "A4SHORTUSDT" || arbLeg.Counts[RouteDispositionCappedBucketDay] != 1 {
		t.Fatalf("expected 4th long blocked by 3/leg cap and short allowed as 4th daily open, got %+v", arbLeg)
	}

	// 3. BucketShadowService end-to-end two-pass (1h -> 15m) + 16.0h amp_ladder_trail_v1 grading (incl. 25 bps stress track)
	dbPath := filepath.Join(t.TempDir(), "asm_shadow.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	mdStore := st.MarketData()

	btcUp.SnapshotAt = evalHour.Add(-20 * time.Second)
	cand := buildASMCandidateFixture(evalHour, defaultASMStage2TrigBLongSpec("ASMSERVICEUSDT"))
	var curSnaps, histSnaps []store.MarketSnapshot
	var flowCompRows, flowOffRows []store.FlowStatsSnapshot
	for _, src := range []RouteSymbolInput{btcUp, cand} {
		curSnaps = append(curSnaps, store.MarketSnapshot{
			Symbol:          src.Symbol,
			CapturedAt:      src.SnapshotAt,
			LastPrice:       src.LastPrice,
			MarkPrice:       src.MarkPrice,
			PriceChangePct:  src.PriceChange24hPct,
			QuoteVolume:     src.QuoteVolume24h,
			FundingRate:     src.FundingRate,
			OpenInterest:    src.OpenInterestBase,
			OpenInterestVal: src.OpenInterestValueUSD,
		})
		for _, hs := range src.HistorySnapshots {
			histSnaps = append(histSnaps, store.MarketSnapshot{
				Symbol:       src.Symbol,
				CapturedAt:   hs.CapturedAt,
				LastPrice:    hs.LastPrice,
				MarkPrice:    hs.MarkPrice,
				QuoteVolume:  src.QuoteVolume24h,
				FundingRate:  src.FundingRate,
				OpenInterest: hs.OpenInterestBase,
			})
		}
		for _, fb := range src.FlowBuckets {
			if fb.NetFlowQuote != nil {
				flowCompRows = append(flowCompRows, store.FlowStatsSnapshot{
					Exchange: "binance", Symbol: src.Symbol, Ts: fb.Ts, NetFlowQuote: fb.NetFlowQuote,
				})
			}
			if fb.GlobalLSAccount != nil && fb.TopLSPosition != nil {
				flowOffRows = append(flowOffRows, store.FlowStatsSnapshot{
					Exchange: "binance", Symbol: src.Symbol, Ts: fb.Ts,
					GlobalLSAccount: fb.GlobalLSAccount, TopLSPosition: fb.TopLSPosition,
				})
			}
		}
	}
	if err := mdStore.SaveSnapshots(histSnaps); err != nil {
		t.Fatalf("SaveSnapshots hist: %v", err)
	}
	if err := mdStore.SaveSnapshots(curSnaps); err != nil {
		t.Fatalf("SaveSnapshots cur: %v", err)
	}
	if err := mdStore.SaveFlowStats(flowCompRows, store.FlowStatsComputedColumns); err != nil {
		t.Fatalf("SaveFlowStats computed: %v", err)
	}
	if err := mdStore.SaveFlowStats(flowOffRows, store.FlowStatsCoreOfficialColumns); err != nil {
		t.Fatalf("SaveFlowStats official: %v", err)
	}

	prov := localdata.NewProvider(mdStore)
	klineMap := map[string]RouteSymbolInput{"BTCUSDT": btcUp, "ASMSERVICEUSDT": cand}

	// Default-off double lock check
	offSvc := NewBucketShadowService(st, prov, BucketShadowConfig{
		Enabled:        false,
		EnabledBuckets: ParseEnabledShadowBuckets(store.BucketIDAmpStructureMomentum),
	})
	if rep, err := offSvc.EvaluateHourOnce(evalHour.Add(20 * time.Second)); err != nil || len(rep.BucketTelemetry) != 0 {
		t.Fatalf("expected default-off BucketShadowService to stay inert, got rep=%+v err=%v", rep, err)
	}

	var fetched15m int32
	var seen1mLimit int32
	svc := NewBucketShadowService(st, prov, BucketShadowConfig{
		Enabled:        true,
		EnabledBuckets: ParseEnabledShadowBuckets(store.BucketIDAmpStructureMomentum),
		Fetch1hKlines: func(sym string, limit int) ([]market.Kline, error) {
			return klineMap[sym].Klines1h, nil
		},
		Fetch4hKlines: func(sym string, limit int) ([]market.Kline, error) {
			out := make([]market.Kline, 0, len(btcUp.Bars4h))
			for _, b := range btcUp.Bars4h {
				out = append(out, market.Kline{OpenTime: b.Time, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close, Volume: b.Volume})
			}
			return out, nil
		},
		Fetch15mKlines: func(sym string, limit int) ([]market.Kline, error) {
			atomic.AddInt32(&fetched15m, 1)
			src := klineMap[sym].Bars15m
			out := make([]market.Kline, 0, len(src))
			for _, b := range src {
				out = append(out, market.Kline{OpenTime: b.Time, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close, Volume: b.Volume})
			}
			return out, nil
		},
		Fetch1mKlines: func(sym string, startMs, endMs int64, limit int) ([]market.Kline, error) {
			atomic.StoreInt32(&seen1mLimit, int32(limit))
			// Build 975 closed 1m bars hitting TP1 (+1.50R), TP2 (+3.00R), and +4.00R runner!
			bars := make([]market.Kline, 0, 975)
			p0 := cand.LastPrice
			for m := 0; m < 975; m++ {
				ot := evalHour.Add(time.Duration(m) * time.Minute).UnixMilli()
				p := p0 + float64(m)*0.03
				bars = append(bars, market.Kline{
					OpenTime:  ot,
					Open:      p,
					High:      p + 0.25,
					Low:       p - 0.05,
					Close:     p + 0.10,
					Volume:    100,
					CloseTime: ot + 59_999,
				})
			}
			return bars, nil
		},
	})

	rep, err := svc.EvaluateHourOnce(evalHour.Add(25 * time.Second))
	if err != nil || rep.Deferred {
		t.Fatalf("EvaluateHourOnce failed: rep=%+v err=%v", rep, err)
	}
	tel := rep.BucketTelemetry[store.BucketIDAmpStructureMomentum]
	if !tel.ConservationOK || tel.TriggeredN != 1 || atomic.LoadInt32(&fetched15m) != 1 {
		t.Fatalf("expected 1 ASM1 signal and exactly 1 survivor 15m fetch, got tel=%+v fetched15m=%d", tel, fetched15m)
	}

	gradedN, err := svc.GradePendingOnce(evalHour.Add(16*time.Hour + 20*time.Minute))
	if err != nil || gradedN != 1 {
		t.Fatalf("GradePendingOnce: graded=%d err=%v", gradedN, err)
	}
	if gotLim := atomic.LoadInt32(&seen1mLimit); gotLim < 975 {
		t.Fatalf("expected >=975 1m bars requested for 16.0h horizon, got %d", gotLim)
	}
	rows, err := st.BucketShadow().ListSignalsByBucket(store.BucketIDAmpStructureMomentum, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListSignalsByBucket: len=%d err=%v", len(rows), err)
	}
	row := rows[0]
	if row.RuleHash != "bfbb3fd86dfe" || row.ExitMode != store.RouteExitModeAmpLadderTrailV1 || row.TimeExitHours != 16.0 {
		t.Fatalf("unexpected persisted ASM1 signal metadata: %+v", row)
	}
	if row.TakerNetR == nil || row.TakerNetStressR == nil || *row.TakerNetStressR >= *row.TakerNetR {
		t.Fatalf("expected 25bps TakerNetStressR < 15bps TakerNetR on graded ASM1 signal, got net=%v stress=%v",
			row.TakerNetR, row.TakerNetStressR)
	}
	if row.TakerGross12hR == nil || row.TakerNet12hR == nil {
		t.Fatalf("expected 12h sidecar metrics populated on graded ASM1 signal")
	}
}
