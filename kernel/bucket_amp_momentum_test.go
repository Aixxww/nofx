package kernel

import (
	"encoding/json"
	"fmt"
	"math"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// buildAmpBTCFixture constructs a deterministic BTCUSDT RouteSymbolInput for any
// of the 4 frozen BTC 4h regimes ("up" | "range" | "down" | "downtrend_rebound")
// with smooth 1h transitions (realistic ~1.35% 1h ATR14 and calm 1h return by
// default) plus optional explicit btc_chg_1h override for acute 1h shock tests.
func buildAmpBTCFixture(evalHour time.Time, regime string, chg1hOverride ...float64) RouteSymbolInput {
	base := buildTP1BTCFixture(evalHour, regime)
	h := evalHour.UTC().Truncate(time.Hour)

	curClose := base.LastPrice
	var close4hAgo, close24hAgo, close168hAgo float64
	switch regime {
	case TP1BTCRegimeUp:
		close168hAgo = 47000.0
		close24hAgo = 50500.0
		close4hAgo = 51400.0
	case TP1BTCRegimeRange:
		close168hAgo = 47000.0
		close24hAgo = 49200.0
		close4hAgo = 49000.0
	case TP1BTCRegimeDown:
		close168hAgo = 50000.0
		close24hAgo = 45000.0
		close4hAgo = 44500.0
	case TP1BTCRegimeDowntrendRebound:
		close168hAgo = 49900.0
		close24hAgo = 46000.0
		close4hAgo = 46000.0
	}

	targetChg1h := 0.25
	if regime == TP1BTCRegimeDown {
		targetChg1h = -0.25
	}
	if len(chg1hOverride) > 0 {
		targetChg1h = chg1hOverride[0]
	}
	prev1hClose := curClose / (1.0 + targetChg1h/100.0)

	bars1h := make([]market.KlineBar, 0, 180)
	klines1h := make([]market.Kline, 0, 180)
	halfSpan := curClose * 0.0065 // ~1.30% bar range -> ATR14_1h_pct ~ 1.30% (1.80*ATR ~ 2.34%)
	for k := 180; k >= 1; k-- {
		ot := h.Add(-time.Duration(k) * time.Hour).UnixMilli()
		var c float64
		switch k {
		case 1:
			c = curClose
		case 2:
			c = prev1hClose
		case 3:
			c = close4hAgo + 0.66*(prev1hClose-close4hAgo)
		case 4:
			c = close4hAgo + 0.33*(prev1hClose-close4hAgo)
		case 5:
			c = close4hAgo
		case 25:
			c = close24hAgo
		case 169:
			c = close168hAgo
		default:
			if k > 25 {
				c = close168hAgo
			} else {
				frac := float64(25-k) / 20.0
				c = close24hAgo + frac*(close4hAgo-close24hAgo)
			}
		}
		hi := math.Max(c, prev1hClose)
		lo := math.Min(c, prev1hClose)
		if k != 1 {
			hi = c + halfSpan
			lo = c - halfSpan
		} else {
			hi = math.Max(c, prev1hClose) + 0.30*halfSpan
			lo = math.Min(c, prev1hClose) - 0.30*halfSpan
		}
		b := market.KlineBar{
			Time: ot, Open: c, High: hi, Low: lo, Close: c, Volume: 1500,
		}
		bars1h = append(bars1h, b)
		klines1h = append(klines1h, market.Kline{
			OpenTime:            ot,
			Open:                b.Open,
			High:                b.High,
			Low:                 b.Low,
			Close:               b.Close,
			Volume:              b.Volume,
			QuoteVolume:         150_000_000,
			TakerBuyQuoteVolume: 75_000_000,
		})
	}
	base.Bars1h = bars1h
	base.Klines1h = klines1h
	return base
}

type ampCandidateSpec struct {
	Symbol             string
	IsShort            bool
	Stage2             bool
	TriggerA           bool
	Completed1hCount   int // 0 => 180
	QuoteVolume24h     float64
	OIValueUSD         float64
	OIChg4h            float64
	OIChg1h            float64
	HasOIChg1hOverride bool
	FundingRate        float64
	HasFundingOverride bool
	MarkBasis          float64 // (mark - last) / mark
	RVOL1h             float64
	RVOL4h             float64
	TakerBuyRatio1h    float64
	GlobalLS           float64
	TopLSPos           float64
	FlowBuckets4h      int // 0 => 44
	NetFlowEach        float64
	HasFlowOverride    bool
	OppFractalDist     float64 // >0 plants an opposing 1h 5-bar fractal at entry +/- dist
	PlantPinbar3h      bool
	PlantStaircase5h   bool
	Dist15mOverride    *float64
}

func defaultAmpStage1TrigBLongSpec(symbol string) ampCandidateSpec {
	return ampCandidateSpec{
		Symbol:          symbol,
		IsShort:         false,
		Stage2:          false,
		TriggerA:        false,
		QuoteVolume24h:  30_000_000,
		OIValueUSD:      12_000_000, // QV/OI = 2.50 >= 1.50
		OIChg4h:         0.055,
		OIChg1h:         0.005,
		FundingRate:     0.0001,
		RVOL1h:          2.40,
		RVOL4h:          2.20,
		TakerBuyRatio1h: 0.56,
		GlobalLS:        1.05,
		TopLSPos:        1.15,
	}
}

func defaultAmpStage1TrigALongSpec(symbol string) ampCandidateSpec {
	s := defaultAmpStage1TrigBLongSpec(symbol)
	s.TriggerA = true
	s.TakerBuyRatio1h = 0.60
	return s
}

func defaultAmpStage2TrigBLongSpec(symbol string) ampCandidateSpec {
	s := defaultAmpStage1TrigBLongSpec(symbol)
	s.Stage2 = true
	s.OIChg4h = 0.060
	s.RVOL4h = 2.00
	s.FundingRate = 0.0001
	return s
}

func defaultAmpStage1TrigBShortSpec(symbol string) ampCandidateSpec {
	return ampCandidateSpec{
		Symbol:          symbol,
		IsShort:         true,
		Stage2:          false,
		TriggerA:        false,
		QuoteVolume24h:  30_000_000,
		OIValueUSD:      12_000_000,
		OIChg4h:         0.055,
		OIChg1h:         0.005,
		FundingRate:     -0.0001,
		RVOL1h:          2.40,
		RVOL4h:          2.20,
		TakerBuyRatio1h: 0.44,
		GlobalLS:        1.15,
		TopLSPos:        1.05,
	}
}

func defaultAmpStage1TrigAShortSpec(symbol string) ampCandidateSpec {
	s := defaultAmpStage1TrigBShortSpec(symbol)
	s.TriggerA = true
	s.TakerBuyRatio1h = 0.40
	return s
}

func defaultAmpStage2TrigBShortSpec(symbol string) ampCandidateSpec {
	s := defaultAmpStage1TrigBShortSpec(symbol)
	s.Stage2 = true
	s.OIChg4h = 0.060
	s.RVOL4h = 2.00
	s.FundingRate = -0.0001
	return s
}

func buildAmpCandidateFixture(evalHour time.Time, spec ampCandidateSpec) RouteSymbolInput {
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
	oiChg1h := 0.005
	if spec.HasOIChg1hOverride || spec.OIChg1h != 0 {
		oiChg1h = spec.OIChg1h
	}
	funding := spec.FundingRate
	if !spec.HasFundingOverride && funding == 0 {
		if !spec.IsShort {
			funding = 0.0001
		} else {
			funding = -0.0001
		}
	}
	rvol1h := spec.RVOL1h
	if rvol1h <= 0 {
		rvol1h = 2.40
	}
	rvol4h := spec.RVOL4h
	if rvol4h <= 0 {
		rvol4h = 2.20
	}
	tbr := spec.TakerBuyRatio1h
	if tbr <= 0 {
		if !spec.IsShort {
			tbr = 0.56
		} else {
			tbr = 0.44
		}
	}
	gls := spec.GlobalLS
	tls := spec.TopLSPos
	if gls <= 0 {
		gls = 1.05
	}
	if tls <= 0 {
		tls = 1.05
	}

	// Price trajectory setup:
	//   - Stage 1 Long:  base24=100.0 -> c4=104.0 -> entry=113.0 (chg24=+13.0%, chg4=+8.65%, amp24~15%)
	//   - Stage 2 Long:  early=90.0 -> base24=100.0 -> c4=116.0 -> entry=128.0 (chg24=+28.0%, chg4=+10.34%, amp24~32%, vol_exp~1.45)
	//   - Stage 1 Short: base24=100.0 -> c4=96.0 -> entry=88.0 (chg24=-12.0%, chg4=-8.33%, amp24~15.5%)
	//   - Stage 2 Short: early=112.0 -> base24=100.0 -> c4=84.0 -> entry=76.0 (chg24=-24.0%, chg4=-9.52%, amp24~34%, vol_exp~1.45)
	var entryPrice, c24, c4, c1 float64
	var earlyTR, recentTR float64
	if !spec.IsShort {
		if !spec.Stage2 {
			c24 = 100.0
			c4 = 104.0
			entryPrice = 113.0
			if spec.TriggerA {
				c1 = entryPrice / 1.042 // chg_1h = +4.20% in [+2.0%, +7.0%]
			} else {
				c1 = entryPrice / 1.010 // chg_1h = +1.00% in [-2.5%, +3.5%]
			}
			earlyTR = 3.0
			recentTR = 3.2
		} else {
			c24 = 100.0
			c4 = 118.0
			entryPrice = 124.0
			if spec.TriggerA {
				c1 = entryPrice / 1.042
			} else {
				c1 = entryPrice / 0.990 // -1.00% 1h cooling pullback into reclaim (keeps Wilder RSI14_1h <= 72)
			}
			earlyTR = 3.0
			recentTR = 4.8 // ATR14/ATR56 ~ 1.40 in (1.15, 2.60], |c-ema20|/ATR14 ~ 1.9 <= 3.20
		}
	} else {
		if !spec.Stage2 {
			c24 = 100.0
			c4 = 96.0
			entryPrice = 88.0
			if spec.TriggerA {
				c1 = entryPrice / (1.0 - 0.042) // chg_1h = -4.20% in [-7.0%, -2.0%]
			} else {
				c1 = entryPrice / (1.0 - 0.010) // chg_1h = -1.00% in [-3.5%, +2.5%]
			}
			earlyTR = 2.6
			recentTR = 2.8
		} else {
			c24 = 100.0
			c4 = 84.0
			entryPrice = 79.0
			if spec.TriggerA {
				c1 = entryPrice / (1.0 - 0.042)
			} else {
				c1 = entryPrice / 1.010 // +1.00% 1h cooling bounce into reclaim (keeps Wilder RSI14_1h >= 28)
			}
			earlyTR = 2.4
			recentTR = 3.9 // ATR14/ATR56 ~ 1.40 in (1.15, 2.60], |c-ema20|/ATR14 ~ 1.9 <= 3.20
		}
	}

	// MarkPrice from MarkBasis = (Mark - Last) / Mark -> Mark = Last / (1 - MarkBasis)
	markPrice := entryPrice / (1.0 - spec.MarkBasis)

	bars1h := make([]market.KlineBar, 0, total1h)
	klines1h := make([]market.Kline, 0, total1h)
	const baseQV1h = 1_000_000.0

	for idx := 0; idx < total1h; idx++ {
		hoursAgo := total1h - idx // total1h .. 1 (hoursAgo=1 is [h-1h, h))
		ot := h.Add(-time.Duration(hoursAgo) * time.Hour).UnixMilli()
		tr := earlyTR
		if hoursAgo <= 14 {
			tr = recentTR
		}

		var op, cl, hi, lo float64
		switch {
		case hoursAgo == 1:
			cl = entryPrice
			if !spec.IsShort {
				if spec.TriggerA {
					// High body efficiency (>= 0.55) & small upper wick (<= 0.25)
					op = c1
					body := cl - op
					hi = cl + 0.15*body
					lo = op - 0.15*body
				} else {
					op = c1
					hi = cl + 0.18*tr
					lo = cl - 0.82*tr
				}
			} else {
				if spec.TriggerA {
					op = c1
					body := op - cl
					lo = cl - 0.15*body
					hi = op + 0.15*body
				} else {
					op = c1
					lo = cl - 0.18*tr
					hi = cl + 0.82*tr
				}
			}
		case hoursAgo == 2:
			cl = c1
			if !spec.IsShort {
				op = c4 + 0.68*(c1-c4)
				hi = math.Max(op, cl) + 0.25*tr
				lo = math.Min(op, cl) - 0.45*tr
			} else {
				op = c4 + 0.68*(c1-c4)
				hi = math.Max(op, cl) + 0.45*tr
				lo = math.Min(op, cl) - 0.25*tr
			}
		case hoursAgo == 3:
			cl = c4 + 0.66*(c1-c4)
			op = c4 + 0.35*(c1-c4)
			hi = math.Max(op, cl) + 0.25*tr
			lo = math.Min(op, cl) - 0.35*tr
		case hoursAgo == 4:
			cl = c4 + 0.33*(c1-c4)
			op = c4
			hi = math.Max(op, cl) + 0.25*tr
			lo = math.Min(op, cl) - 0.35*tr
		case hoursAgo == 5:
			cl = c4
			// Keep hoursAgo==5 counter-directional by default so 5x1h staircase
			// only fires when explicitly planted via PlantStaircase5h.
			if !spec.IsShort {
				op = cl + 0.20*tr
			} else {
				op = cl - 0.20*tr
			}
			if spec.PlantStaircase5h {
				if !spec.IsShort {
					op = cl - 0.30*tr
				} else {
					op = cl + 0.30*tr
				}
			}
			hi = math.Max(op, cl) + 0.30*tr
			lo = math.Min(op, cl) - 0.30*tr
		case hoursAgo == 25:
			cl = c24
			op = c24
			hi = c24 + 0.5*tr
			lo = c24 - 0.5*tr
		default:
			if hoursAgo < 25 {
				// Smooth oscillation between c24 and c4 across [-24..-6] so RSI14 stays moderate (~63 long / ~37 short)
				// while prior-20h amplitude stays compact in Stage 1 (<= 16%) and trend-aligned in Stage 2.
				frac := float64(25-hoursAgo) / 20.0
				mid := c24 + frac*(c4-c24)
				osc := 0.28 * tr
				if spec.Stage2 {
					osc = 0.42 * tr
				}
				if idx%2 == 0 {
					cl = mid - osc
					op = mid + 0.5*osc
				} else {
					cl = mid + osc
					op = mid - 0.5*osc
				}
				hi = mid + 0.5*tr
				lo = mid - 0.5*tr
			} else {
				// Pre-24h bars [-180..-26]: below c24 for Stage 2 Long (so EMA20_1h > EMA50_1h),
				// above c24 for Stage 2 Short (so EMA20_1h < EMA50_1h).
				anchor := c24
				if spec.Stage2 {
					if !spec.IsShort {
						anchor = c24 - 8.0
					} else {
						anchor = c24 + 8.0
					}
				}
				if idx%2 == 0 {
					cl = anchor - 0.2*tr
				} else {
					cl = anchor + 0.2*tr
				}
				op = anchor
				hi = anchor + 0.5*tr
				lo = anchor - 0.5*tr
			}
		}

		if spec.PlantStaircase5h && hoursAgo >= 1 && hoursAgo <= 5 {
			if !spec.IsShort && cl <= op {
				op = cl - 0.35*tr
			} else if spec.IsShort && cl >= op {
				op = cl + 0.35*tr
			}
		}

		if spec.PlantPinbar3h && hoursAgo == 2 {
			if !spec.IsShort {
				hi = math.Max(op, cl) + 2.20*recentTR // >= 1.50*ATR14_1h and > entryPrice (unreclaimed)
				if hi <= entryPrice {
					hi = entryPrice + 2.20*recentTR
				}
			} else {
				lo = math.Min(op, cl) - 2.20*recentTR
				if lo >= entryPrice {
					lo = entryPrice - 2.20*recentTR
				}
			}
		}

		// Plant opposing 5-bar fractal at hoursAgo == 30 (well inside 48-bar 1h lookback,
		// outside 24h amplitude window) when testing finite RoomR boundaries.
		if spec.OppFractalDist > 0 && hoursAgo == 30 {
			if !spec.IsShort {
				hi = entryPrice + spec.OppFractalDist
			} else {
				lo = entryPrice - spec.OppFractalDist
			}
		}

		if hi < math.Max(op, cl) {
			hi = math.Max(op, cl) + 0.05*tr
		}
		if lo > math.Min(op, cl) {
			lo = math.Min(op, cl) - 0.05*tr
		}

		barQV := baseQV1h
		barTBR := 0.50
		if hoursAgo == 1 {
			barQV = rvol1h * baseQV1h
			barTBR = tbr
		} else if hoursAgo >= 2 && hoursAgo <= 4 {
			// Ensure mean(QV[-4..-1]) / baseQV1h == rvol4h
			otherQV := (4.0*rvol4h - rvol1h) / 3.0 * baseQV1h
			if otherQV < 0.2*baseQV1h {
				otherQV = 0.2 * baseQV1h
			}
			barQV = otherQV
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

	// Flat base EMA20_15m anchor across first 56 bars, then controlled final 4 bars.
	// Let base15 = entryPrice - targetDist15 * atr15 (approximately EMA20_15m[-1]).
	base15 := entryPrice - targetDist15*atr15
	for i := 0; i < total15m; i++ {
		minsAgo := (total15m - i) * 15
		ot := h.Add(-time.Duration(minsAgo) * time.Minute).UnixMilli()
		rem := total15m - 1 - i // 0 is last 15m bar [-1]

		op, cl, hi, lo, vol := base15, base15, base15+0.5*atr15, base15-0.5*atr15, 1000.0
		if spec.PlantStaircase5h {
			// Keep all trailing 20 15m bars far (> 1.0 ATR) away from running EMA20_15m!
			drift := float64(i) * 0.25 * atr15
			if !spec.IsShort {
				mid := base15 - 12.0*atr15 + drift
				op = mid - 0.1*atr15
				cl = mid + 0.2*atr15
				hi = mid + 0.5*atr15
				lo = mid - 0.5*atr15
				if rem < 20 {
					// Jump well above running EMA20_15m so Low > EMA20_15m + 0.50*ATR14_15m on all 20 bars
					mid += 3.5 * atr15
					op, cl, hi, lo = mid-0.1*atr15, mid+0.1*atr15, mid+0.4*atr15, mid-0.2*atr15
				}
			} else {
				mid := base15 + 12.0*atr15 - drift
				op = mid + 0.1*atr15
				cl = mid - 0.2*atr15
				hi = mid + 0.5*atr15
				lo = mid - 0.5*atr15
				if rem < 20 {
					mid -= 3.5 * atr15
					op, cl, hi, lo = mid+0.1*atr15, mid-0.1*atr15, mid+0.2*atr15, mid-0.4*atr15
				}
			}
		} else if !spec.TriggerA {
			// Trigger B 4-bar pullback into EMA20_15m followed by reclaim on [-1]
			switch rem {
			case 3, 2:
				if !spec.IsShort {
					op = base15 + 0.15*atr15
					cl = base15 - 0.05*atr15 // red pullback bar
					hi = base15 + 0.25*atr15
					lo = base15 - 0.20*atr15 // touches <= EMA20_15m + 0.35*ATR15m
					vol = 650.0
				} else {
					op = base15 - 0.15*atr15
					cl = base15 + 0.05*atr15 // green pullback bar
					hi = base15 + 0.20*atr15 // touches >= EMA20_15m - 0.35*ATR15m
					lo = base15 - 0.25*atr15
					vol = 650.0
				}
			case 1:
				if !spec.IsShort {
					op = base15 + 0.05*atr15
					cl = base15 - 0.05*atr15 // red pullback bar
					hi = base15 + 0.20*atr15 // Close[-1] = entryPrice > hi!
					lo = base15 - 0.25*atr15
					vol = 600.0
				} else {
					op = base15 - 0.05*atr15
					cl = base15 + 0.05*atr15 // green pullback bar
					hi = base15 + 0.25*atr15
					lo = base15 - 0.20*atr15 // Close[-1] = entryPrice < lo!
					vol = 600.0
				}
			case 0:
				cl = entryPrice
				if !spec.IsShort {
					op = base15 + 0.02*atr15
					if cl <= op {
						op = cl - 0.20*atr15
					}
					hi = math.Max(op, cl) + 0.15*atr15
					lo = math.Min(op, cl) - 0.15*atr15
					vol = 1500.0 // >= 1.20 * 600
				} else {
					op = base15 - 0.02*atr15
					if cl >= op {
						op = cl + 0.20*atr15
					}
					hi = math.Max(op, cl) + 0.15*atr15
					lo = math.Min(op, cl) - 0.15*atr15
					vol = 1500.0
				}
			}
		} else {
			// Trigger A continuation on 15m[-1]
			if rem == 0 {
				cl = entryPrice
				if !spec.IsShort {
					op = base15 + 0.10*atr15
					hi = math.Max(op, cl) + 0.15*atr15
					lo = math.Min(op, cl) - 0.15*atr15
				} else {
					op = base15 - 0.10*atr15
					hi = math.Max(op, cl) + 0.15*atr15
					lo = math.Min(op, cl) - 0.15*atr15
				}
			}
		}

		bars15m = append(bars15m, market.KlineBar{
			Time: ot, Open: op, High: hi, Low: lo, Close: cl, Volume: vol,
		})
	}

	oiNow := oiVal / entryPrice
	oi4h := oiNow / (1.0 + spec.OIChg4h)
	oi1h := oiNow / (1.0 + oiChg1h)

	flowCnt := spec.FlowBuckets4h
	if flowCnt <= 0 {
		flowCnt = 44
	}
	nfEach := spec.NetFlowEach
	if !spec.HasFlowOverride && nfEach == 0 {
		if !spec.IsShort {
			nfEach = 15_000.0
		} else {
			nfEach = -15_000.0
		}
	}
	flowBuckets := makeClosedRouteFlowBuckets(h, flowCnt, nfEach, gls, tls, nil)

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
				CapturedAt:       h.Add(-1 * time.Hour),
				LastPrice:        c1,
				MarkPrice:        c1,
				OpenInterestBase: &oi1h,
			},
			{
				CapturedAt:       h.Add(-4 * time.Hour),
				LastPrice:        c4,
				MarkPrice:        c4,
				OpenInterestBase: &oi4h,
			},
		},
		FlowBuckets: flowBuckets,
		Bars1h:      bars1h,
		Klines1h:    klines1h,
		Bars15m:     bars15m,
	}
}

func TestAmpMomentum_FrozenRuleHashAndStagesTriggersFeaturesOrder(t *testing.T) {
	ev := NewAmpMomentumEvaluator()
	if ev.BucketID() != store.BucketIDAmpMomentum {
		t.Fatalf("BucketID = %q, want %q", ev.BucketID(), store.BucketIDAmpMomentum)
	}
	if ev.RuleHash() != "756f8e8940a9" {
		t.Fatalf("FrozenRuleHash mismatch: got %q, want %q", ev.RuleHash(), "756f8e8940a9")
	}
	if !ev.IsUnvalidatedCandidate() {
		t.Fatalf("amp_momentum MUST report IsUnvalidatedCandidate() == true")
	}

	evalHour := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	btcRange := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)
	ethExcluded := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("ETHUSDT"))

	s1LongTrigB := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("S1LPBUSDT"))
	s1LongTrigA := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigALongSpec("S1LCONTUSDT"))
	s2LongTrigB := buildAmpCandidateFixture(evalHour, defaultAmpStage2TrigBLongSpec("S2LPBUSDT"))
	// Stage 2 Long attempting Trigger A breakout (chg_1h = +4.2% > +3.5%): MUST BE REJECTED!
	s2LongBanTrigASpec := defaultAmpStage2TrigBLongSpec("S2LBANCONTUSDT")
	s2LongBanTrigASpec.TriggerA = true
	s2LongBanTrigASpec.TakerBuyRatio1h = 0.60
	s2LongBanTrigA := buildAmpCandidateFixture(evalHour, s2LongBanTrigASpec)

	s1ShortTrigB := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBShortSpec("S1SPBUSDT"))
	s1ShortTrigA := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigAShortSpec("S1SCONTUSDT"))
	s2ShortTrigB := buildAmpCandidateFixture(evalHour, defaultAmpStage2TrigBShortSpec("S2SPBUSDT"))

	out := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour.Add(20 * time.Second),
		Symbols: []RouteSymbolInput{
			btcRange, ethExcluded,
			s1LongTrigB, s1LongTrigA, s2LongTrigB, s2LongBanTrigA,
			s1ShortTrigB, s1ShortTrigA, s2ShortTrigB,
		},
	})
	if !out.Telemetry.ConservationOK {
		t.Fatalf("conservation check failed: %+v (reasons=%v)", out.Telemetry, out.ReasonCounts)
	}
	if out.ReasonCounts[ReasonRouteExcludedCoin] != 2 {
		t.Fatalf("expected BTCUSDT and ETHUSDT excluded (count=2), got %v", out.ReasonCounts)
	}
	if len(out.Signals) != 6 {
		t.Fatalf("expected 6 signals (S1/S2 long/short + S1 cont, S2 cont banned), got %d: %+v (reasons=%v)",
			len(out.Signals), out.Signals, out.ReasonCounts)
	}

	bySym := make(map[string]RouteSignal, len(out.Signals))
	for _, sig := range out.Signals {
		bySym[sig.Symbol] = sig
		if sig.ExitMode != store.RouteExitModeAmpLadderTrailV1 || sig.TimeExitHours != 16.0 || sig.TargetR != 1.50 {
			t.Fatalf("unexpected execution profile on %s: exit=%q horizon=%.1f targetR=%.2f",
				sig.Symbol, sig.ExitMode, sig.TimeExitHours, sig.TargetR)
		}
		if sig.MakerEntry {
			t.Fatalf("amp_momentum canonical MakerEntry must default to false (Taker), got true on %s", sig.Symbol)
		}
	}
	if _, bannedFired := bySym["S2LBANCONTUSDT"]; bannedFired {
		t.Fatalf("Stage 2 ACCELERATION MUST NOT fire Trigger A (continuation)")
	}

	// Verify exact 16-key deterministic features_json order (MOMENTUM-PATTERN-DESIGN.md §10)
	wantKeys := []string{
		"stage", "entry_mode", "exp_score", "btc_regime",
		"amp_24h_pct", "chg_1h", "chg_4h", "chg_24h",
		"rs_4h_vs_btc", "rvol_1h", "rvol_4h", "oi_delta_4h",
		"taker_buy_ratio_1h", "dist_ema20_15m_atr", "room_r", "stop_pct",
	}
	for _, sig := range out.Signals {
		if len(sig.Features) != len(wantKeys) {
			t.Fatalf("%s features len=%d, want %d: %+v", sig.Symbol, len(sig.Features), len(wantKeys), sig.Features)
		}
		for i, k := range wantKeys {
			if sig.Features[i].Key != k {
				t.Fatalf("%s feature[%d].Key = %q, want %q", sig.Symbol, i, sig.Features[i].Key, k)
			}
		}
	}

	assertFeat := func(sym, key string, want float64) {
		t.Helper()
		v, ok := extractSignalFeatureValue(bySym[sym], key)
		if !ok || math.Abs(v-want) > 1e-6 {
			t.Fatalf("%s feature %s = %v (ok=%v), want %v", sym, key, v, ok, want)
		}
	}
	assertFeat("S1LPBUSDT", "stage", AmpStageIgnition)
	assertFeat("S1LPBUSDT", "entry_mode", AmpEntryPullbackReclaim)
	assertFeat("S1LCONTUSDT", "stage", AmpStageIgnition)
	assertFeat("S1LCONTUSDT", "entry_mode", AmpEntryContinuation)
	assertFeat("S2LPBUSDT", "stage", AmpStageAcceleration)
	assertFeat("S2LPBUSDT", "entry_mode", AmpEntryPullbackReclaim)
	assertFeat("S2SPBUSDT", "stage", AmpStageAcceleration)
	assertFeat("S2SPBUSDT", "entry_mode", AmpEntryPullbackReclaim)
}

func TestAmpMomentum_BTCMacroAllFourStatesCounterRegimeAnd1hShockBreaker(t *testing.T) {
	ev := NewAmpMomentumEvaluator()
	evalHour := time.Date(2026, 12, 22, 16, 0, 0, 0, time.UTC)

	// 1. Both legs remain ARMED across all 4 BTC regimes when counter-regime RS escalation passes!
	//    - In BTC "down" (btc_24h = -2.22%, btc_4h = -1.12%):
	//      S1LPBUSDT has chg_24h = +13.0% -> rs24 = +15.22% >= +10.0% AND rs4 = +8.65 - (-1.12) = +9.77% >= +3.5% -> FIRES!
	//      MIDLONGUSDT has chg_24h = +11.33% -> rs24 = +13.55% >= +10.0% (v2 unlocked [10%, 15%) decoupler!) -> FIRES!
	//      WEAKLONGUSDT has chg_24h = +6.60% -> rs24 = +8.82% < +10.0% -> VETOED by ReasonAmpBTCMacroVeto!
	btcDown := buildAmpBTCFixture(evalHour, TP1BTCRegimeDown)
	strongLongInDown := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("STRONGLONGUSDT"))
	midLongInDown := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("MIDLONGUSDT"))
	for i := range midLongInDown.Bars1h {
		if midLongInDown.Bars1h[i].Time == evalHour.Add(-25*time.Hour).UnixMilli() {
			midLongInDown.Bars1h[i].Close = 101.5
			midLongInDown.Klines1h[i].Close = 101.5
		}
	}
	weakLongInDown := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("WEAKLONGUSDT"))
	// Raise c24 on WEAKLONGUSDT from 100 -> 106.0 so chg_24h = +6.60% (>= +6.0%), rs24 = +8.82% < +10.0%
	for i := range weakLongInDown.Bars1h {
		if weakLongInDown.Bars1h[i].Time == evalHour.Add(-25*time.Hour).UnixMilli() {
			weakLongInDown.Bars1h[i].Close = 106.0
			weakLongInDown.Klines1h[i].Close = 106.0
		}
	}
	shortInDown := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBShortSpec("SHORTINDOWNUSDT"))

	outDown := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{btcDown, strongLongInDown, midLongInDown, weakLongInDown, shortInDown},
	})
	if !outDown.Telemetry.ConservationOK || len(outDown.Signals) != 3 {
		t.Fatalf("BTC down expected STRONGLONGUSDT + MIDLONGUSDT + SHORTINDOWNUSDT (3 signals), got %+v reasons=%v",
			outDown.Signals, outDown.ReasonCounts)
	}
	if outDown.ReasonCounts[ReasonAmpBTCMacroVeto] != 1 {
		t.Fatalf("expected WEAKLONGUSDT vetoed by ReasonAmpBTCMacroVeto in BTC down, got %v", outDown.ReasonCounts)
	}

	// 2. Downtrend rebound does NOT trigger the "down" counter-regime RS escalation on longs!
	btcRebound := buildAmpBTCFixture(evalHour, TP1BTCRegimeDowntrendRebound)
	outRebound := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{btcRebound, weakLongInDown},
	})
	if len(outRebound.Signals) != 1 || outRebound.Signals[0].Symbol != "WEAKLONGUSDT" {
		t.Fatalf("expected WEAKLONGUSDT to fire in BTC downtrend_rebound (non-down), got %+v reasons=%v",
			outRebound.Signals, outRebound.ReasonCounts)
	}

	// 3. In BTC "up" (btc_24h = +2.97%, btc_4h = +1.17%):
	//    - WEAKSHORTUSDT (c24 = 94.0, entry = 88.0 -> chg_24h = -6.38%, rs24 = -9.35% > -10.0%) MUST be vetoed!
	//    - MIDSHORTUSDT (chg_24h = -12.0% -> rs24 = -14.97% <= -10.0%, rs4 = -9.50% <= -3.5%) FIRES in v2!
	//    - STRONGSHORTUSDT (chg_24h = -21.0% -> rs24 = -23.97% <= -10.0%) FIRES!
	btcUp := buildAmpBTCFixture(evalHour, TP1BTCRegimeUp)
	weakShortInUp := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBShortSpec("WEAKSHORTUSDT"))
	for i := range weakShortInUp.Bars1h {
		if weakShortInUp.Bars1h[i].Time == evalHour.Add(-25*time.Hour).UnixMilli() {
			weakShortInUp.Bars1h[i].Close = 94.0
			weakShortInUp.Klines1h[i].Close = 94.0
		}
	}
	midShortInUp := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBShortSpec("MIDSHORTUSDT"))
	strongShortInUp := buildAmpCandidateFixture(evalHour, defaultAmpStage2TrigBShortSpec("STRONGSHORTUSDT"))
	outUp := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{btcUp, weakShortInUp, midShortInUp, strongShortInUp},
	})
	if len(outUp.Signals) != 2 || outUp.ReasonCounts[ReasonAmpBTCMacroVeto] != 1 {
		t.Fatalf("BTC up expected MIDSHORTUSDT + STRONGSHORTUSDT to pass v2 counter-regime RS escalation, got signals=%+v reasons=%v",
			outUp.Signals, outUp.ReasonCounts)
	}

	// 4. Acute BTC 1h Shock Breaker:
	//    - btc_chg_1h == -2.0% vetoes Long (while allowing Short!)
	//    - btc_chg_1h == +2.0% vetoes Short (while allowing Long!)
	btcCrash1h := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange, -2.05)
	outCrash := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols: []RouteSymbolInput{
			btcCrash1h,
			buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("LONGBLOCKEDUSDT")),
			buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBShortSpec("SHORTOKUSDT")),
		},
	})
	if len(outCrash.Signals) != 1 || outCrash.Signals[0].Symbol != "SHORTOKUSDT" ||
		outCrash.ReasonCounts[ReasonAmpBTCMacroVeto] != 1 {
		t.Fatalf("acute BTC -2.05%% 1h shock must veto long and keep short, got signals=%+v reasons=%v",
			outCrash.Signals, outCrash.ReasonCounts)
	}

	btcSpike1h := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange, +2.05)
	outSpike := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols: []RouteSymbolInput{
			btcSpike1h,
			buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("LONGOKUSDT")),
			buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBShortSpec("SHORTBLOCKEDUSDT")),
		},
	})
	if len(outSpike.Signals) != 1 || outSpike.Signals[0].Symbol != "LONGOKUSDT" ||
		outSpike.ReasonCounts[ReasonAmpBTCMacroVeto] != 1 {
		t.Fatalf("acute BTC +2.05%% 1h shock must veto short and keep long, got signals=%+v reasons=%v",
			outSpike.Signals, outSpike.ReasonCounts)
	}
}

func TestAmpMomentum_HardDisqualifiersHygieneStopRoomCooldownsAndTop8Budget(t *testing.T) {
	ev := NewAmpMomentumEvaluator()
	evalHour := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	btc := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)

	// 1. Low turnover (QV/OI = 10.5M / 15M = 0.70 < 0.75 v2 floor)
	lowTurnSpec := defaultAmpStage1TrigBLongSpec("LOWTURNUSDT")
	lowTurnSpec.QuoteVolume24h = 10_500_000
	lowTurnSpec.OIValueUSD = 15_000_000

	// 2. Basis dislocation (|basis| = 0.0045 > 0.0040)
	badBasisSpec := defaultAmpStage1TrigBLongSpec("BADBASISUSDT")
	badBasisSpec.MarkBasis = 0.0045

	// 3. Short backwardation (basis = -0.0032 <= -0.0030 while |basis| <= 0.0040)
	shortBackSpec := defaultAmpStage1TrigBShortSpec("SHORTBACKUSDT")
	shortBackSpec.MarkBasis = -0.0032

	// 4. Short maturity < 168 bars (167 bars)
	shortImmatureSpec := defaultAmpStage1TrigBShortSpec("SHORT167USDT")
	shortImmatureSpec.Completed1hCount = 167

	// 5. Climax capitulation: RVOL_1h = 5.2 >= 5.0 && oi_chg_1h = -0.025 <= -0.020
	climaxSpec := defaultAmpStage1TrigBLongSpec("CLIMAXUSDT")
	climaxSpec.RVOL1h = 5.2
	climaxSpec.OIChg1h = -0.025
	climaxSpec.HasOIChg1hOverride = true

	// 6. Trailing 3h un-reclaimed >= 1.50*ATR14_1h pinbar
	pinbarSpec := defaultAmpStage1TrigBLongSpec("PINBARUSDT")
	pinbarSpec.PlantPinbar3h = true

	// 7. 5x1h directional staircase with zero 15m touches within 0.50*ATR14_15m
	staircaseSpec := defaultAmpStage1TrigBLongSpec("STAIRCASEUSDT")
	staircaseSpec.PlantStaircase5h = true

	// 8. 15m overextension |dist_ema20_15m_atr| > 1.80
	overExt15 := 2.10
	overExtSpec := defaultAmpStage1TrigBLongSpec("OVEREXT15USDT")
	overExtSpec.Dist15mOverride = &overExt15

	// 9. Stage 2 tightened funding veto: +0.00035 >= +0.0003 (would pass Stage 1 < +0.0005, rejected in Stage 2!)
	stage2FundSpec := defaultAmpStage2TrigBLongSpec("STAGE2FUNDUSDT")
	stage2FundSpec.FundingRate = 0.00035
	stage2FundSpec.HasFundingOverride = true

	// 10. Retail-vs-whale L/S crowding veto: global_ls - top_ls = 1.90 - 1.10 = +0.80 >= +0.75 (v3 ceiling)
	lsCrowdSpec := defaultAmpStage1TrigBLongSpec("LSCROWDUSDT")
	lsCrowdSpec.GlobalLS = 1.90
	lsCrowdSpec.TopLSPos = 1.10

	// 11. Insufficient RoomR: opposing 5-bar fractal only 1.2R away (< 1.80R)
	lowRoomSpec := defaultAmpStage1TrigBLongSpec("LOWROOMUSDT")
	lowRoomSpec.OppFractalDist = 3.5 // stopDist ~ 2.88 -> RoomR ~ 1.21 < 1.80

	// 12. Valid survivor
	validSpec := defaultAmpStage1TrigBLongSpec("CLEANWINUSDT")

	out := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols: []RouteSymbolInput{
			btc,
			buildAmpCandidateFixture(evalHour, lowTurnSpec),
			buildAmpCandidateFixture(evalHour, badBasisSpec),
			buildAmpCandidateFixture(evalHour, shortBackSpec),
			buildAmpCandidateFixture(evalHour, shortImmatureSpec),
			buildAmpCandidateFixture(evalHour, climaxSpec),
			buildAmpCandidateFixture(evalHour, pinbarSpec),
			buildAmpCandidateFixture(evalHour, staircaseSpec),
			buildAmpCandidateFixture(evalHour, overExtSpec),
			buildAmpCandidateFixture(evalHour, stage2FundSpec),
			buildAmpCandidateFixture(evalHour, lsCrowdSpec),
			buildAmpCandidateFixture(evalHour, lowRoomSpec),
			buildAmpCandidateFixture(evalHour, validSpec),
		},
	})
	if !out.Telemetry.ConservationOK {
		t.Fatalf("conservation check failed: %+v", out.Telemetry)
	}
	if len(out.Signals) != 1 || out.Signals[0].Symbol != "CLEANWINUSDT" {
		t.Fatalf("expected only CLEANWINUSDT to fire, got %+v (reasons=%v)", out.Signals, out.ReasonCounts)
	}
	if out.ReasonCounts[ReasonAmpLowTurnover] != 1 ||
		out.ReasonCounts[ReasonAmpBasisDislocation] != 1 ||
		out.ReasonCounts[ReasonRouteShortSqueezeHazard] != 1 ||
		out.ReasonCounts[ReasonRouteInsufficientMaturity] != 1 ||
		out.ReasonCounts[ReasonAmpExhaustionVeto] != 6 ||
		out.ReasonCounts[ReasonAmpInsufficientRoomR] != 1 {
		t.Fatalf("unexpected rejection reason counts: %v", out.ReasonCounts)
	}

	// Verify 12h same-direction AND 8h opposite-direction whipsaw hour-anchored cooldowns:
	cds := map[string]time.Time{
		// Same-dir fired 11h ago -> blocked; at 12h -> allowed
		P47CooldownKey("SAMECD11HUSDT", "long"): evalHour.Add(-11*time.Hour + 40*time.Second),
		P47CooldownKey("SAMECD12HUSDT", "long"): evalHour.Add(-12*time.Hour + 50*time.Second),
		// Opp-dir (short) fired 7h ago -> blocks long (<8h); fired 8h ago -> allows long (>=8h)!
		P47CooldownKey("OPPCD7HUSDT", "short"): evalHour.Add(-7*time.Hour + 35*time.Second),
		P47CooldownKey("OPPCD8HUSDT", "short"): evalHour.Add(-8*time.Hour + 45*time.Second),
	}
	outCD := ev.Evaluate(RouteEvalInput{
		EvalTime:  evalHour.Add(10 * time.Second),
		Cooldowns: cds,
		Symbols: []RouteSymbolInput{
			btc,
			buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("SAMECD11HUSDT")),
			buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("SAMECD12HUSDT")),
			buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("OPPCD7HUSDT")),
			buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("OPPCD8HUSDT")),
		},
	})
	if !outCD.Telemetry.ConservationOK || len(outCD.Signals) != 2 ||
		outCD.Signals[0].Symbol != "OPPCD8HUSDT" || outCD.Signals[1].Symbol != "SAMECD12HUSDT" ||
		outCD.ReasonCounts[ReasonRouteCooldownActive] != 2 {
		t.Fatalf("cooldown boundary mismatch: signals=%+v reasons=%v", outCD.Signals, outCD.ReasonCounts)
	}

	// Verify Top-8 per-direction Pass-1 ExpScore ranking budget (10 valid longs -> exactly Top 8 by ExpScore emit, 2 capped!)
	tenSyms := []RouteSymbolInput{btc}
	for i := 0; i < 10; i++ {
		sp := defaultAmpStage1TrigBLongSpec(fmt.Sprintf("RANK%02dUSDT", i))
		// Increasing RVOL4h & OIChg4h with i so RANK09..RANK02 have top-8 ExpScores and RANK00, RANK01 are dropped!
		sp.RVOL4h = 1.85 + float64(i)*0.35
		sp.OIChg4h = 0.032 + float64(i)*0.008
		tenSyms = append(tenSyms, buildAmpCandidateFixture(evalHour, sp))
	}
	outTop8 := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  tenSyms,
	})
	if !outTop8.Telemetry.ConservationOK || len(outTop8.Signals) != 8 || outTop8.ReasonCounts[ReasonAmpPass1Top8Cap] != 2 {
		t.Fatalf("expected Top-8 cap (8 signals, 2 ReasonAmpPass1Top8Cap), got len=%d reasons=%v",
			len(outTop8.Signals), outTop8.ReasonCounts)
	}
	for _, s := range outTop8.Signals {
		if s.Symbol == "RANK00USDT" || s.Symbol == "RANK01USDT" {
			t.Fatalf("lowest ExpScore symbol %s must be excluded by Top-8 Pass-1 budget", s.Symbol)
		}
	}
	// Crucial telemetry invariant: capped rank-9/10 symbols MUST still count as DataReady (100% readiness, no false alert)!
	if outTop8.Telemetry.GlobalDataReadyPct != 100.0 || outTop8.Telemetry.CoverageCompromised {
		t.Fatalf("Top-8 budget cap must not degrade data readiness pct: %+v", outTop8.Telemetry)
	}
}

// build1mBars constructs `count` contiguous closed 1m klines starting at t0.
func build1mBars(t0 time.Time, count int, price float64) []market.Kline {
	t0Ms := t0.UTC().UnixMilli()
	const oneMinMs int64 = 60_000
	bars := make([]market.Kline, count)
	for i := 0; i < count; i++ {
		ot := t0Ms + int64(i)*oneMinMs
		bars[i] = market.Kline{
			OpenTime:  ot,
			CloseTime: ot + oneMinMs - 1,
			Open:      price,
			High:      price + 0.05,
			Low:       price - 0.05,
			Close:     price,
			Volume:    100,
		}
	}
	return bars
}

func TestGradeShadowSignal1m_AmpLadderTrailV1AllPathsFeesFundingAndZeroRegression(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC) // 00:00 UTC (crosses 08:00 & 16:00 funding boundaries!)
	gradedAt := t0.Add(16*time.Hour + 15*time.Minute)

	baseSig := store.BucketShadowSignal{
		BucketID:      store.BucketIDAmpMomentum,
		RuleHash:      "756f8e8940a9",
		Symbol:        "AMPUSDT",
		Direction:     "long",
		EvalHourUnix:  t0.Unix(),
		EntryRefPrice: 100.0,
		StopDistance:  4.0, // stopPct = 4.0% -> SL_0=96, TP1=106(+1.5R), TP2=112(+3.0R)
		StopLoss:      96.0,
		TakeProfit:    106.0,
		TargetR:       1.50,
		ExitMode:      store.RouteExitModeAmpLadderTrailV1,
		TimeExitHours: 16.0,
	}

	// Case 1: Same-bar touch of SL_0 (96.0) and TP1 (106.0) -> MUST resolve as stop_loss (-1.00R gross)!
	//         Post-stop-loss rallies (e.g. bar 500 High=130.0 = +7.5R) MUST NOT leak into TakerMFER!
	barsSameBar := build1mBars(t0, 975, 100.0)
	barsSameBar[10].Low = 95.8   // hits SL_0 = 96.0
	barsSameBar[10].High = 113.0 // also touches TP1 & TP2 on same bar!
	barsSameBar[500].High = 130.0
	g1, ok1 := GradeShadowSignal1m(baseSig, barsSameBar, 0.0015, 0.00095, 10, gradedAt)
	if !ok1 || g1.TakerExitReason != "stop_loss" || math.Abs(g1.TakerGrossR-(-1.0)) > 1e-9 {
		t.Fatalf("same-bar SL+TP1/TP2 must resolve as stop_loss -1.0R, got ok=%v grade=%+v", ok1, g1)
	}
	if g1.TakerMFER >= 5.0 {
		t.Fatalf("post-stop_loss rally at bar 500 must not leak into TakerMFER, got %.4f", g1.TakerMFER)
	}
	// Fee drag = 0.0015 / 0.04 = 0.0375R; stress fee drag = 0.0025 / 0.04 = 0.0625R
	if math.Abs(g1.TakerNetR-(-1.0375)) > 1e-9 || g1.TakerNetStressR == nil || math.Abs(*g1.TakerNetStressR-(-1.0625)) > 1e-9 {
		t.Fatalf("unexpected taker net / stress net R on stop_loss: net=%.6f stress=%v", g1.TakerNetR, g1.TakerNetStressR)
	}

	// Case 2: Same-bar TP1 hit does NOT retroactively trigger +0.15R BE stop on THAT bar,
	//         then next bar drops to +0.15R (100.60) -> tp1_be_stop!
	//         Gross R = 0.35*(+1.50) + 0.65*(+0.15) = 0.525 + 0.0975 = +0.6225R!
	barsTP1BE := build1mBars(t0, 975, 100.0)
	barsTP1BE[20].Low = 99.5   // above SL_0 (96.0), below +0.15R (100.60) -> MUST NOT stop out on bar 20!
	barsTP1BE[20].High = 106.5 // hits TP1 (+1.50R = 106.0)
	barsTP1BE[20].Close = 105.0
	barsTP1BE[21].Open = 105.0
	barsTP1BE[21].High = 105.2
	barsTP1BE[21].Low = 100.55 // touches ratcheted +0.15R stop (100.60) on idx+1!
	g2, ok2 := GradeShadowSignal1m(baseSig, barsTP1BE, 0.0015, 0.00095, 10, gradedAt)
	if !ok2 || g2.TakerExitReason != "tp1_be_stop" || math.Abs(g2.TakerGrossR-0.6225) > 1e-9 {
		t.Fatalf("expected tp1_be_stop with gross +0.6225R, got ok=%v reason=%q gross=%.6f", ok2, g2.TakerExitReason, g2.TakerGrossR)
	}

	// Case 3: 6.0h Stagnation Exit at idx == 359 when TP1 unhit and Close < +0.50R (< 102.0):
	barsStag := build1mBars(t0, 975, 100.0)
	barsStag[359].Close = 101.2 // +0.30R < +0.50R at end of 6.0h!
	barsStag[359].High = 101.5
	// Later at 10h price rallies to +4.0R (116.0) -> TakerMFER must still record +4.0R right-tail MFE,
	// while TakerGrossR remains locked at +0.30R stagnation_exit_6h!
	barsStag[600].High = 116.0
	g3, ok3 := GradeShadowSignal1m(baseSig, barsStag, 0.0015, 0.00095, 10, gradedAt)
	if !ok3 || g3.TakerExitReason != "stagnation_exit_6h" ||
		math.Abs(g3.TakerGrossR-0.30) > 1e-9 || math.Abs(g3.TakerMFER-4.0) > 1e-9 {
		t.Fatalf("expected stagnation_exit_6h gross=+0.30R mfe=+4.0R, got ok=%v grade=%+v", ok3, g3)
	}

	// Case 4: Full 3-Tranche Fat-Tail Chandelier Runner Tightening at >= +5.0R MFE + Tranche-Weighted Funding + 12h Sidecar!
	//   - TP1 (35% @ +1.50R = 106.0) hits at bar 120 (02:00 UTC -> before 08:00 funding settlement: 0 funding!)
	//   - TP2 (35% @ +3.00R = 112.0) hits at bar 540 (09:00 UTC -> crosses 08:00 funding settlement: 1 settlement!)
	//   - At bar 719 (12:00 UTC), price is at +4.50R (118.0) with runner still open (for 12h sidecar check:
	//     12h gross = 0.35*1.5 + 0.35*3.0 + 0.30*4.5 = 0.525 + 1.05 + 1.35 = +2.925R!)
	//   - At bar 800 (13:20 UTC), High reaches +5.50R (122.0 >= +5.0R) -> trail_mult tightens from 1.50R to 1.10R!
	//     Tightened Chandelier stop = 122.0 - 1.10*4.0 = 117.60 (+4.40R)!
	//   - At bar 810 (13:30 UTC), Low dips to 117.50 (<= 117.60, whereas 1.50R loose trail 116.0 would NOT have triggered!)
	//     -> Runner (30%) exits at 117.60 (+4.40R)!
	//     16h Taker Gross R = 0.35*1.50 + 0.35*3.00 + 0.30*4.40 = 0.525 + 1.050 + 1.320 = +2.895R!
	barsRunner := build1mBars(t0, 975, 100.0)
	// Ensure Maker fills cleanly at bar 1 (Low=99.95 <= 100.0, bar 0 Open=100.0 so no wouldCross)
	for i := 120; i < 975; i++ {
		p := 106.5
		if i >= 540 {
			p = 114.0
		}
		if i >= 700 && i <= 799 {
			p = 118.0 // +4.50R at 12h (idx 719)
		}
		if i >= 800 {
			p = 120.0
		}
		barsRunner[i].Open = p
		barsRunner[i].High = p + 0.2
		barsRunner[i].Low = p - 0.2
		barsRunner[i].Close = p
	}
	barsRunner[800].High = 122.0 // +5.50R MFE -> tightens Chandelier to 122.0 - 4.40 = 117.60 (+4.40R)
	barsRunner[810].Low = 117.50 // hits tightened 117.60 Chandelier stop!

	// Funding snapshot at 07:58 UTC (+0.0004 rate -> 0.0004 / 0.04 = +0.010R per settlement)
	fundSnaps := []store.MarketSnapshot{
		{CapturedAt: t0.Add(7*time.Hour + 58*time.Minute), Symbol: "AMPUSDT", FundingRate: 0.0004},
	}
	g4, ok4 := GradeShadowSignal1m(baseSig, barsRunner, 0.0015, 0.00095, 10, gradedAt, fundSnaps...)
	if !ok4 || g4.TakerExitReason != "tp2_chandelier_stop" {
		t.Fatalf("expected tp2_chandelier_stop, got ok=%v grade=%+v", ok4, g4)
	}
	if math.Abs(g4.TakerGrossR-2.895) > 1e-9 {
		t.Fatalf("TakerGrossR = %.6f, want 2.895", g4.TakerGrossR)
	}
	// Tranche-weighted funding: TP1 (0.35) exited at 02:00 (0 settlements); TP2 (0.35) & Runner (0.30)
	// exited after 08:00 (1 settlement = 0.010R) -> funding_r = (0.35 + 0.30) * 0.010 = 0.0065R!
	if math.Abs(g4.FundingR-0.0065) > 1e-9 {
		t.Fatalf("tranche-weighted FundingR = %.6f, want 0.0065", g4.FundingR)
	}
	wantNet := 2.895 - (0.0015 / 0.04) - 0.0065
	wantStress := 2.895 - (0.0025 / 0.04) - 0.0065
	if math.Abs(g4.TakerNetR-wantNet) > 1e-9 || g4.TakerNetStressR == nil || math.Abs(*g4.TakerNetStressR-wantStress) > 1e-9 {
		t.Fatalf("net/stress mismatch: got net=%.6f (want %.6f) stress=%.6f (want %.6f)",
			g4.TakerNetR, wantNet, *g4.TakerNetStressR, wantStress)
	}
	if g4.TakerGross12hR == nil || math.Abs(*g4.TakerGross12hR-2.925) > 1e-9 {
		t.Fatalf("12h sidecar gross R = %v, want 2.925", g4.TakerGross12hR)
	}
	if !g4.MakerSimFilled || g4.MakerGrossR == nil || math.Abs(*g4.MakerGrossR-2.895) > 1e-9 {
		t.Fatalf("expected Maker 10m fill under identical amp_ladder_trail_v1 (+2.895R gross), got filled=%v gross=%v",
			g4.MakerSimFilled, g4.MakerGrossR)
	}
	wantMakerNet := 2.895 - (0.00095 / 0.04) - 0.0065
	if g4.MakerNetR == nil || math.Abs(*g4.MakerNetR-wantMakerNet) > 1e-9 {
		t.Fatalf("MakerNetR = %v, want %.6f", g4.MakerNetR, wantMakerNet)
	}

	// Case 5: Mirror SHORT leg Chandelier trail verification
	shortSig := baseSig
	shortSig.Direction = "short"
	shortSig.StopLoss = 104.0
	shortSig.TakeProfit = 94.0
	barsShort := build1mBars(t0, 975, 100.0)
	for i := 60; i < 975; i++ {
		p := 93.0 // hits TP1 = 94.0 (+1.5R)
		if i >= 200 {
			p = 87.0 // hits TP2 = 88.0 (+3.0R)
		}
		if i >= 400 {
			p = 79.0 // reaches +5.25R -> tightens short Chandelier to Low + 1.10*4 = 83.2
		}
		barsShort[i].Open, barsShort[i].Close = p, p
		barsShort[i].High, barsShort[i].Low = p+0.2, p-0.2
	}
	barsShort[400].Low = 78.0  // +5.50R MFE -> active_stop = 78.0 + 4.40 = 82.40 (+4.40R)
	barsShort[405].High = 82.5 // hits tightened short Chandelier stop 82.40!
	gShort, okShort := GradeShadowSignal1m(shortSig, barsShort, 0.0015, 0.00095, 10, gradedAt)
	if !okShort || gShort.TakerExitReason != "tp2_chandelier_stop" || math.Abs(gShort.TakerGrossR-2.895) > 1e-9 {
		t.Fatalf("short Chandelier ladder mismatch: ok=%v grade=%+v", okShort, gShort)
	}

	// Case 6: ZERO REGRESSION on all 5 existing buckets!
	//   - Four TargetR==0 buckets (`p47_h1`, `p47_h5`, `b3_overhang_short`, `b5_oi_flush`):
	//     must NOT take partial TP1/TP2 or 6h stagnation, holding full 12h to close!
	//   - `tp1_aligned_continuation` (`TargetR==1.25`, `ExitMode=="p47_time_sl"`):
	//     must exit 100% at +1.25R (`tp1_hit`) with nil TakerNetStressR/TakerGross12hR!
	bars12h := build1mBars(t0, 735, 100.0)
	bars12h[50].High = 108.0  // +2.0R (> 1.25R and > 1.50R)
	bars12h[719].Close = 103.0 // +0.75R at 12h close
	bars12h[719].High = 103.2
	for _, oldBucket := range []string{
		store.BucketIDP47H1,
		store.BucketIDP47H5,
		store.BucketIDB3OverhangShort,
		store.BucketIDB5OIFlush,
	} {
		oldSig := store.BucketShadowSignal{
			BucketID:      oldBucket,
			Symbol:        "SOLUSDT",
			Direction:     "long",
			EvalHourUnix:  t0.Unix(),
			EntryRefPrice: 100.0,
			StopDistance:  4.0,
			StopLoss:      96.0,
			TargetR:       0,
			TimeExitHours: 12.0,
		}
		gOld, okOld := GradeShadowSignal1m(oldSig, bars12h, 0.0015, 0.00095, 10, t0.Add(12*time.Hour+15*time.Minute))
		if !okOld || gOld.TakerExitReason != "time_exit" || math.Abs(gOld.TakerGrossR-0.75) > 1e-9 ||
			gOld.TakerNetStressR != nil || gOld.TakerGross12hR != nil || gOld.TakerNet12hR != nil {
			t.Fatalf("regression on existing TargetR==0 bucket %s: %+v", oldBucket, gOld)
		}
	}

	tp1Sig := store.BucketShadowSignal{
		BucketID:      store.BucketIDTP1AlignedContinuation,
		Symbol:        "SOLUSDT",
		Direction:     "long",
		EvalHourUnix:  t0.Unix(),
		EntryRefPrice: 100.0,
		StopDistance:  4.0,
		StopLoss:      96.0,
		TakeProfit:    105.0,
		TargetR:       1.25,
		ExitMode:      store.RouteExitModeP47TimeSL,
		TimeExitHours: 12.0,
	}
	gTP1, okTP1 := GradeShadowSignal1m(tp1Sig, bars12h, 0.0015, 0.00095, 10, t0.Add(12*time.Hour+15*time.Minute))
	if !okTP1 || gTP1.TakerExitReason != "tp1_hit" || math.Abs(gTP1.TakerGrossR-1.25) > 1e-9 ||
		gTP1.TakerNetStressR != nil || gTP1.TakerGross12hR != nil || gTP1.TakerNet12hR != nil {
		t.Fatalf("regression on tp1_aligned_continuation: %+v", gTP1)
	}
}

func TestRouter_AmpMomentumExpScoreTieBreakDailyHourlyCapsAnd24hDoubleStopEscalation(t *testing.T) {
	evalHour := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)
	cfgs := map[string]store.RouteBucketConfig{
		store.BucketIDAmpMomentum: {Mode: store.RouteModeLiveProbation},
	}

	mkAmpSig := func(sym, dir string, expScore float64) RouteSignal {
		s := makeTestSignal(store.BucketIDAmpMomentum, sym, dir, evalHour)
		s.ExitMode = store.RouteExitModeAmpLadderTrailV1
		s.TimeExitHours = 16.0
		s.Features = []RouteFeatureKV{{Key: "exp_score", Value: expScore}}
		return s
	}

	// 1. Competing long + short in same hour: max 1 open/hour across amp_momentum, highest ExpScore wins!
	out1 := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled:       true,
		TraderID:                "trader-sim",
		EvalHour:                evalHour,
		MaxPositions:            2,
		MaxSameSideOpensPerHour: 1,
		BucketConfigs:           map[string]store.RouteBucketConfig{store.BucketIDAmpMomentum: {Mode: store.RouteModeLiveFull}},
		RawSignals: []RouteSignal{
			mkAmpSig("AAAUSDT", "long", 2.10),
			mkAmpSig("ZZZUSDT", "short", 4.85), // higher ExpScore -> must win!
		},
	})
	if len(out1.Selected) != 1 || out1.Selected[0].Symbol != "ZZZUSDT" ||
		out1.Counts[RouteDispositionCappedBucketHour] != 1 {
		t.Fatalf("expected ZZZUSDT (highest ExpScore) to win single hourly amp_momentum slot, got selected=%+v counts=%v",
			out1.Selected, out1.Counts)
	}

	// 1b. Equal ExpScore tie-breaks deterministically by Symbol ASC (§1).
	outTie := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled:       true,
		TraderID:                "trader-sim",
		EvalHour:                evalHour,
		MaxPositions:            2,
		MaxSameSideOpensPerHour: 1,
		BucketConfigs:           map[string]store.RouteBucketConfig{store.BucketIDAmpMomentum: {Mode: store.RouteModeLiveFull}},
		RawSignals: []RouteSignal{
			mkAmpSig("ZZZUSDT", "long", 3.50),
			mkAmpSig("AAAUSDT", "long", 3.50),
		},
	})
	if len(outTie.Selected) != 1 || outTie.Selected[0].Symbol != "AAAUSDT" {
		t.Fatalf("expected equal ExpScore tie-break to select AAAUSDT (Symbol ASC), got %+v", outTie.Selected)
	}

	// 2. Per-leg daily cap (3 opens/UTC day per leg) and family daily cap (4 opens/UTC day total)
	dayStart := evalHour.Truncate(24 * time.Hour)
	outLegCap := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled: true,
		TraderID:          "trader-sim",
		EvalHour:          evalHour,
		MaxPositions:      2,
		BucketConfigs:     cfgs,
		OpensToday: []RouteHourlyOpen{
			{Symbol: "S1USDT", Direction: "long", BucketID: store.BucketIDAmpMomentum, EvalHour: dayStart.Add(1 * time.Hour)},
			{Symbol: "S2USDT", Direction: "long", BucketID: store.BucketIDAmpMomentum, EvalHour: dayStart.Add(3 * time.Hour)},
			{Symbol: "S3USDT", Direction: "long", BucketID: store.BucketIDAmpMomentum, EvalHour: dayStart.Add(5 * time.Hour)},
		},
		RawSignals: []RouteSignal{
			mkAmpSig("S4LONGUSDT", "long", 5.0),   // 4th long today -> capped by 3/day per-leg!
			mkAmpSig("S4SHORTUSDT", "short", 3.5), // 1st short today (4th family total) -> ALLOWED!
		},
	})
	if len(outLegCap.Selected) != 1 || outLegCap.Selected[0].Symbol != "S4SHORTUSDT" ||
		outLegCap.Counts[RouteDispositionCappedBucketDay] != 1 {
		t.Fatalf("expected 4th long capped at 3/day while 1st short allowed as 4th family open, got selected=%+v counts=%v",
			outLegCap.Selected, outLegCap.Counts)
	}

	// 3. 2 stops on same symbol within 36h -> escalates post-stop cooldown from 6h to 24h!
	out2Stops := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled: true,
		TraderID:          "trader-sim",
		EvalHour:          evalHour,
		MaxPositions:      2,
		BucketConfigs:     cfgs,
		RecentSymbolStops: map[string][]time.Time{
			"CHOPUSDT": {evalHour.Add(-30 * time.Hour), evalHour.Add(-15 * time.Hour)}, // 15h ago (>6h, <24h) with 2 stops in 36h!
		},
		RawSignals: []RouteSignal{mkAmpSig("CHOPUSDT", "long", 4.2)},
	})
	if len(out2Stops.Selected) != 0 || out2Stops.Counts[RouteDispositionBlockedPostStopCooldown] != 1 {
		t.Fatalf("expected 24h escalated post-stop cooldown to block CHOPUSDT at +15h, got %+v", out2Stops)
	}
}

func TestBucketShadowService_AmpMomentumDualLockInertnessTop8Fetch15mAnd16hSQLiteGrading(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "amp_shadow_e2e.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	md := st.MarketData()
	h0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	btcFix := buildAmpBTCFixture(h0, TP1BTCRegimeUp)
	btcFix.SnapshotAt = h0.Add(-20 * time.Second) // align snapshot batch timestamp with universe
	ethFix := buildAmpCandidateFixture(h0, defaultAmpStage1TrigBLongSpec("ETHUSDT"))

	// Seed BTCUSDT, ETHUSDT, 9 Pass-1 surviving longs (to prove Top-8 15m fetch cap!),
	// plus 1 Pass-1 rejected coin (dormant chg_24h = +1%).
	fixtures := map[string]RouteSymbolInput{
		"BTCUSDT": btcFix,
		"ETHUSDT": ethFix,
	}
	for i := 0; i < 9; i++ {
		sym := fmt.Sprintf("AMPL%02dUSDT", i)
		sp := defaultAmpStage1TrigBLongSpec(sym)
		sp.RVOL4h = 1.90 + float64(i)*0.30
		sp.OIChg4h = 0.035 + float64(i)*0.006
		fixtures[sym] = buildAmpCandidateFixture(h0, sp)
	}
	dormantFix := buildAmpCandidateFixture(h0, defaultAmpStage1TrigBLongSpec("DORMANTUSDT"))
	for i := range dormantFix.Bars1h {
		dormantFix.Bars1h[i].Close = 100.0
		dormantFix.Bars1h[i].Open = 100.0
		dormantFix.Bars1h[i].High = 101.0
		dormantFix.Bars1h[i].Low = 99.0
		dormantFix.Klines1h[i].Close = 100.0
		dormantFix.Klines1h[i].Open = 100.0
		dormantFix.Klines1h[i].High = 101.0
		dormantFix.Klines1h[i].Low = 99.0
	}
	dormantFix.LastPrice = 100.0
	dormantFix.MarkPrice = 100.0
	dormantFix.PriceChange24hPct = 0.0
	fixtures["DORMANTUSDT"] = dormantFix

	// Persist snapshots & flow_stats into real SQLite for LoadRouteUniverseData.
	var curSnaps, hist1hSnaps, hist4hSnaps []store.MarketSnapshot
	var flowCompRows, flowOffRows []store.FlowStatsSnapshot
	for sym, f := range fixtures {
		curSnaps = append(curSnaps, store.MarketSnapshot{
			CapturedAt:      f.SnapshotAt,
			Symbol:          sym,
			LastPrice:       f.LastPrice,
			MarkPrice:       f.MarkPrice,
			PriceChangePct:  f.PriceChange24hPct,
			QuoteVolume:     f.QuoteVolume24h,
			FundingRate:     f.FundingRate,
			OpenInterest:    f.OpenInterestBase,
			OpenInterestVal: f.OpenInterestValueUSD,
		})
		for _, hs := range f.HistorySnapshots {
			row := store.MarketSnapshot{
				CapturedAt:   hs.CapturedAt,
				Symbol:       sym,
				LastPrice:    hs.LastPrice,
				MarkPrice:    hs.MarkPrice,
				OpenInterest: hs.OpenInterestBase,
			}
			if hs.CapturedAt.Equal(h0.Add(-time.Hour)) {
				hist1hSnaps = append(hist1hSnaps, row)
			} else {
				hist4hSnaps = append(hist4hSnaps, row)
			}
		}
		for _, fb := range f.FlowBuckets {
			if fb.NetFlowQuote != nil {
				flowCompRows = append(flowCompRows, store.FlowStatsSnapshot{
					Exchange: "binance", Symbol: sym, Ts: fb.Ts, NetFlowQuote: fb.NetFlowQuote,
				})
			}
			if fb.GlobalLSAccount != nil && fb.TopLSPosition != nil {
				flowOffRows = append(flowOffRows, store.FlowStatsSnapshot{
					Exchange: "binance", Symbol: sym, Ts: fb.Ts,
					GlobalLSAccount: fb.GlobalLSAccount, TopLSPosition: fb.TopLSPosition,
				})
			}
		}
	}
	for _, batch := range [][]store.MarketSnapshot{hist4hSnaps, hist1hSnaps, curSnaps} {
		if len(batch) > 0 {
			if err := md.SaveSnapshots(batch); err != nil {
				t.Fatalf("SaveSnapshots: %v", err)
			}
		}
	}
	if err := md.SaveFlowStats(flowCompRows, store.FlowStatsComputedColumns); err != nil {
		t.Fatalf("SaveFlowStats computed: %v", err)
	}
	if err := md.SaveFlowStats(flowOffRows, store.FlowStatsCoreOfficialColumns); err != nil {
		t.Fatalf("SaveFlowStats official: %v", err)
	}

	board := localdata.NewProvider(md)

	var calls4h, calls15m int32
	var mu15m sync.Mutex
	fetched15mSyms := make(map[string]int)

	mkHooks := func(cfg BucketShadowConfig) BucketShadowConfig {
		cfg.Fetch1hKlines = func(symbol string, limit int) ([]market.Kline, error) {
			f, ok := fixtures[market.Normalize(symbol)]
			if !ok {
				return nil, nil
			}
			return f.Klines1h, nil
		}
		cfg.Fetch4hKlines = func(symbol string, limit int) ([]market.Kline, error) {
			atomic.AddInt32(&calls4h, 1)
			f := fixtures[market.Normalize(symbol)]
			out := make([]market.Kline, len(f.Bars4h))
			for i, b := range f.Bars4h {
				out[i] = market.Kline{OpenTime: b.Time, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close, Volume: b.Volume}
			}
			return out, nil
		}
		cfg.Fetch15mKlines = func(symbol string, limit int) ([]market.Kline, error) {
			atomic.AddInt32(&calls15m, 1)
			norm := market.Normalize(symbol)
			mu15m.Lock()
			fetched15mSyms[norm]++
			mu15m.Unlock()
			f := fixtures[norm]
			out := make([]market.Kline, len(f.Bars15m))
			for i, b := range f.Bars15m {
				out[i] = market.Kline{OpenTime: b.Time, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close, Volume: b.Volume}
			}
			return out, nil
		}
		return cfg
	}

	// Part 1: Dual-Lock Inertness Checks (4 configurations where amp_momentum MUST NOT run!)
	for idx, inertCfg := range []BucketShadowConfig{
		{}, // zero config
		{Enabled: false, EnabledBuckets: ParseEnabledShadowBuckets(store.BucketIDAmpMomentum)},
		{Enabled: true, EnabledBuckets: ParseEnabledShadowBuckets("")},
		{Enabled: true, EnabledBuckets: ParseEnabledShadowBuckets(store.BucketIDB3OverhangShort)},
	} {
		svcInert := NewBucketShadowService(st, board, mkHooks(inertCfg))
		rep, err := svcInert.EvaluateHourOnce(h0.Add(25 * time.Second))
		if err != nil {
			t.Fatalf("inert case %d error: %v", idx, err)
		}
		if _, ran := rep.BucketTelemetry[store.BucketIDAmpMomentum]; ran {
			t.Fatalf("inert case %d MUST NOT evaluate amp_momentum", idx)
		}
	}
	if atomic.LoadInt32(&calls4h) != 0 || atomic.LoadInt32(&calls15m) != 0 {
		t.Fatalf("expected 0 4h/15m calls while amp_momentum & tp1 disabled, got 4h=%d 15m=%d", calls4h, calls15m)
	}
	// Reset persisted lastEvaluatedHour from Lock Check #4 (b3_overhang_short) before enabling amp_momentum on h0.
	_ = st.SetSystemConfig(BucketShadowStateSystemConfigKey, "")

	// Part 2: Enable dual lock for amp_momentum -> verify Top-8 15m fetch cap, SQLite rows, JSONL, and 16h 1m grading (limit=985)!
	jsonlPath := filepath.Join(t.TempDir(), "amp_shadow.jsonl")
	var seen1mLimit int32
	activeCfg := mkHooks(BucketShadowConfig{
		Enabled:        true,
		EnabledBuckets: ParseEnabledShadowBuckets(store.BucketIDAmpMomentum),
		LogFilePath:    jsonlPath,
	})
	activeCfg.Fetch1mKlines = func(symbol string, startMs, endMs int64, limit int) ([]market.Kline, error) {
		atomic.StoreInt32(&seen1mLimit, int32(limit))
		f := fixtures[market.Normalize(symbol)]
		bars := build1mBars(h0, 975, f.LastPrice)
		// Hit TP1 (+1.5R) & TP2 (+3.0R), then time_exit runner at 16h (+3.5R)!
		sd := 3.0
		for i := 50; i < len(bars); i++ {
			p := f.LastPrice + 3.5*sd
			bars[i].Open, bars[i].Close = p, p
			bars[i].High, bars[i].Low = p+0.2, p-0.2
		}
		return bars, nil
	}

	svc := NewBucketShadowService(st, board, activeCfg)
	rep0, err := svc.EvaluateHourOnce(h0.Add(25 * time.Second))
	if err != nil {
		t.Fatalf("EvaluateHourOnce: %v", err)
	}
	tel0 := rep0.BucketTelemetry[store.BucketIDAmpMomentum]
	if !tel0.ConservationOK || rep0.SignalsSaved != 8 || tel0.TriggeredLongN != 8 {
		t.Fatalf("expected 8 saved Top-8 long signals with ConservationOK, got saved=%d tel=%+v", rep0.SignalsSaved, tel0)
	}
	if atomic.LoadInt32(&calls15m) != 8 {
		t.Fatalf("expected EXACTLY 8 15m fetches (Top-8 budget enforced!), got %d (syms=%v)", calls15m, fetched15mSyms)
	}
	for _, forbidden := range []string{"BTCUSDT", "ETHUSDT", "DORMANTUSDT", "AMPL00USDT"} {
		if fetched15mSyms[forbidden] > 0 {
			t.Fatalf("15m klines MUST NOT be fetched for excluded/dormant/rank-9 symbol %s", forbidden)
		}
	}

	// Verify 16h maturity gate: at h0 + 12h20m (< 16h12m), 0 signals mature; at h0 + 16h15m, all 8 grade with limit=985!
	graded12h, err := svc.GradePendingOnce(h0.Add(12*time.Hour + 20*time.Minute))
	if err != nil || graded12h != 0 {
		t.Fatalf("16h signals must NOT grade at +12h20m: graded=%d err=%v", graded12h, err)
	}
	graded16h, err := svc.GradePendingOnce(h0.Add(16*time.Hour + 15*time.Minute))
	if err != nil || graded16h != 8 {
		t.Fatalf("expected all 8 signals graded at +16h15m, got graded=%d err=%v", graded16h, err)
	}
	if gotLim := atomic.LoadInt32(&seen1mLimit); gotLim != 985 {
		t.Fatalf("expected dynamic 1m fetch limit 985 for 16h horizon, got %d", gotLim)
	}

	rows, err := st.BucketShadow().ListSignalsByBucket(store.BucketIDAmpMomentum, 20)
	if err != nil || len(rows) != 8 {
		t.Fatalf("ListSignalsByBucket: len=%d err=%v", len(rows), err)
	}
	for _, r := range rows {
		if r.Status != store.BucketShadowStatusGraded || r.RuleHash != "756f8e8940a9" ||
			r.ExitMode != store.RouteExitModeAmpLadderTrailV1 || r.TimeExitHours != 16.0 ||
			r.TakerExitReason != "tp2_runner_time_exit" || r.TakerGrossR == nil || *r.TakerGrossR <= 2.5 ||
			r.TakerNetStressR == nil || r.TakerGross12hR == nil || r.TakerNet12hR == nil {
			t.Fatalf("unexpected graded SQLite row: %+v", r)
		}
		var storedFeats []RouteFeatureKV
		if uErr := json.Unmarshal([]byte(r.FeaturesJSON), &storedFeats); uErr != nil || len(storedFeats) != 16 {
			t.Fatalf("unexpected stored features_json on %s: len=%d err=%v raw=%s", r.Symbol, len(storedFeats), uErr, r.FeaturesJSON)
		}
	}

	rawLog, err := os.ReadFile(jsonlPath)
	if err != nil || !strings.Contains(string(rawLog), `"bucket_hourly_telemetry"`) ||
		!strings.Contains(string(rawLog), `"bucket_shadow_signal"`) ||
		!strings.Contains(string(rawLog), `"bucket_shadow_graded"`) {
		t.Fatalf("expected JSONL log to contain telemetry, signal, and graded envelopes: err=%v", err)
	}
}

func TestAmpMomentum_TriggerBPrecedenceOverTriggerAAndMissingOICoverageDegradation(t *testing.T) {
	ev := NewAmpMomentumEvaluator()
	evalHour := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	btc := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)

	// 1. Overlap candidate satisfying BOTH Trigger B and Trigger A simultaneously in Stage 1:
	//    Start from Trigger B fixture (4x15m dip to EMA20_15m + reclaim, dist15m ~ +0.55 in [+0.10, +0.95]),
	//    and adjust 1h[-2] & 1h[-1] so chg_1h = +2.50% (in [-2.5,+3.5] AND [+2.0,+7.0]),
	//    Close_1h[-1] > max(High_1h[-13..-2]), body_eff >= 0.55, opp_wick <= 0.25, tbr = 0.60 >= 0.55!
	overlap := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("BOTHABUSDT"))
	n1h := len(overlap.Bars1h)
	entryP := overlap.LastPrice
	prevClose := entryP / 1.025 // chg_1h = +2.50%
	// Ensure 1h[-13..-2] highs sit strictly below entryP
	for j := n1h - 13; j <= n1h-2; j++ {
		if overlap.Bars1h[j].High >= entryP-0.5 {
			overlap.Bars1h[j].High = entryP - 0.5
			overlap.Klines1h[j].High = entryP - 0.5
		}
		if overlap.Bars1h[j].Close > overlap.Bars1h[j].High {
			overlap.Bars1h[j].Close = overlap.Bars1h[j].High - 0.1
			overlap.Klines1h[j].Close = overlap.Bars1h[j].Close
		}
		if overlap.Bars1h[j].Open > overlap.Bars1h[j].High {
			overlap.Bars1h[j].Open = overlap.Bars1h[j].High - 0.1
			overlap.Klines1h[j].Open = overlap.Bars1h[j].Open
		}
	}
	overlap.Bars1h[n1h-2].Close = prevClose
	overlap.Klines1h[n1h-2].Close = prevClose
	body := entryP - prevClose
	overlap.Bars1h[n1h-1].Open = prevClose
	overlap.Bars1h[n1h-1].Close = entryP
	overlap.Bars1h[n1h-1].High = entryP + 0.15*body // opp_wick <= 0.25, body_eff >= 0.55
	overlap.Bars1h[n1h-1].Low = prevClose - 0.15*body
	overlap.Klines1h[n1h-1].Open = overlap.Bars1h[n1h-1].Open
	overlap.Klines1h[n1h-1].Close = overlap.Bars1h[n1h-1].Close
	overlap.Klines1h[n1h-1].High = overlap.Bars1h[n1h-1].High
	overlap.Klines1h[n1h-1].Low = overlap.Bars1h[n1h-1].Low
	overlap.Klines1h[n1h-1].TakerBuyQuoteVolume = 0.60 * overlap.Klines1h[n1h-1].QuoteVolume

	// 2. Missing OI on a $30M target-cohort mover (|chg_24h| = +13% >= 10%) -> fails closed & degrades readiness!
	missOI := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("MISSOIUSDT"))
	missOI.OpenInterestBase = nil
	missOI.OpenInterestValueUSD = nil
	missOI.HistorySnapshots = nil

	out := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{btc, overlap, missOI},
	})
	if !out.Telemetry.ConservationOK || len(out.Signals) != 1 || out.Signals[0].Symbol != "BOTHABUSDT" {
		t.Fatalf("expected only BOTHABUSDT to fire (MISSOIUSDT fail-closed), got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}
	entryMode, okMode := extractSignalFeatureValue(out.Signals[0], "entry_mode")
	if !okMode || entryMode != AmpEntryPullbackReclaim {
		t.Fatalf("Trigger B (pullback_reclaim=2) MUST take precedence over Trigger A when both match, got %v", entryMode)
	}
	if out.Telemetry.EligibleN != 2 || out.Telemetry.DataReadyN != 1 ||
		out.Telemetry.TargetCohortEligibleN != 2 || out.Telemetry.TargetCohortReadyN != 1 ||
		math.Abs(out.Telemetry.GlobalDataReadyPct-50.0) > 1e-6 || !out.Telemetry.CoverageCompromised {
		t.Fatalf("missing OI must degrade global and target-cohort readiness to 50%% (compromised=true): %+v", out.Telemetry)
	}
}

func TestAmpMomentumV2_AllSection6DiffsAndGranularTelemetrySubCodes(t *testing.T) {
	ev := NewAmpMomentumEvaluator()
	evalHour := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	btcRange := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)
	const fifteenMinMs int64 = 15 * 60 * 1000
	const hourMs int64 = 3600 * 1000

	// 1. Turnover 0.80 (>= 0.75 v2, was < 1.50 v1) -> FIRES
	turn080Spec := defaultAmpStage1TrigBLongSpec("TURN080USDT")
	turn080Spec.QuoteVolume24h = 20_000_000
	turn080Spec.OIValueUSD = 25_000_000 // 0.80x
	turn080 := buildAmpCandidateFixture(evalHour, turn080Spec)

	// 2. Dead Zone A unlocked: Stage 1 with amp_24h ~ 32.5% in (28%, 36%] and amp_prior20h ~ 19.1% in (16%, 20%]
	dzA := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("DZAS1USDT"))
	n1h := len(dzA.Bars1h)
	dzA.Bars1h[n1h-15].Low = 89.0
	dzA.Klines1h[n1h-15].Low = 89.0
	dzA.Bars1h[n1h-6].High = 106.0
	dzA.Klines1h[n1h-6].High = 106.0
	dzA.Bars1h[n1h-1].High = 118.0
	dzA.Bars1h[n1h-1].Low = 101.0
	dzA.Klines1h[n1h-1].High = 118.0
	dzA.Klines1h[n1h-1].Low = 101.0

	// 3. Dead Zone B unlocked: Stage 1 fast 4h base breakout with chg_4h = +16.49% in (14%, 18%] (c4 = 97.0 -> 113.0)
	dzB := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("DZBS1USDT"))
	dzB.Bars1h[n1h-5].Close = 97.0
	dzB.Bars1h[n1h-5].Low = 96.0
	dzB.Klines1h[n1h-5].Close = 97.0
	dzB.Klines1h[n1h-5].Low = 96.0

	// 4. Dead Zone C unlocked: Short with mildly negative 4h OI (-1.2% >= -1.5%) AND high whale-vs-retail L/S (top - global = +0.82 in [0.50, 1.00))
	dzCSpec := defaultAmpStage1TrigBShortSpec("DZCSHORTUSDT")
	dzCSpec.OIChg4h = -0.012
	dzCSpec.GlobalLS = 1.00
	dzCSpec.TopLSPos = 1.82 // top - global = +0.82 (< 1.00 v2, >= 0.50 v1)
	dzCShort := buildAmpCandidateFixture(evalHour, dzCSpec)

	// 4b. Short L/S crowding boundary >= 1.00 MUST still trigger ReasonAmpExhaustionVeto!
	shortCrowdVetoSpec := defaultAmpStage1TrigBShortSpec("SHORTCROWD100USDT")
	shortCrowdVetoSpec.OIChg4h = -0.010
	shortCrowdVetoSpec.GlobalLS = 1.00
	shortCrowdVetoSpec.TopLSPos = 2.02 // top - global = +1.02 >= 1.00
	shortCrowdVeto := buildAmpCandidateFixture(evalHour, shortCrowdVetoSpec)

	// 5. Stage 2 vol_exp >= 1.00 (<= 1.15) AND Stage 2 cooling 4h return (+1.14% in [1.0%, 3.0%)) & rs_4h (+2.16% in [1.0%, 2.5%))
	s2Cool := buildAmpCandidateFixture(evalHour, defaultAmpStage2TrigBLongSpec("S2COOL4HVOLEXPUSDT"))
	for i := 0; i < n1h-1; i++ {
		mid := 0.5 * (s2Cool.Bars1h[i].Open + s2Cool.Bars1h[i].Close)
		s2Cool.Bars1h[i].High = math.Max(s2Cool.Bars1h[i].Open, s2Cool.Bars1h[i].Close) + 1.8
		s2Cool.Bars1h[i].Low = math.Min(s2Cool.Bars1h[i].Open, s2Cool.Bars1h[i].Close) - 1.8
		if s2Cool.Bars1h[i].High-s2Cool.Bars1h[i].Low < 3.6 {
			s2Cool.Bars1h[i].High = mid + 1.8
			s2Cool.Bars1h[i].Low = mid - 1.8
		}
		s2Cool.Klines1h[i].High = s2Cool.Bars1h[i].High
		s2Cool.Klines1h[i].Low = s2Cool.Bars1h[i].Low
	}
	s2Cool.Bars1h[n1h-5].Close = 122.6
	s2Cool.Bars1h[n1h-5].Open = 122.2
	s2Cool.Bars1h[n1h-5].High = 124.4
	s2Cool.Bars1h[n1h-5].Low = 120.8
	s2Cool.Klines1h[n1h-5].Close = 122.6
	s2Cool.Klines1h[n1h-5].Open = 122.2
	s2Cool.Klines1h[n1h-5].High = 124.4
	s2Cool.Klines1h[n1h-5].Low = 120.8

	// 6. Dead Zone D unlocked: Trigger B with 6x15m touch at 15m[-5] (+0.42 ATR15m, outside 4x15m & >0.35 ATR),
	//    prior-bar reclaim on 15m[-2] (> High[-3], Vol[-2] >= 1.20*Vol[-3]), quiet pause hold on 15m[-1] (> EMA20_15m,
	//    Close[-1] < Open[-1] and <= High[-2]), dist15m ~ +1.05 in (0.95, 1.20], and RSI14_1h = 74.44 in (72.0, 75.0]!
	dist130 := 1.30
	dzDSpec := defaultAmpStage1TrigBLongSpec("DZDTRIGBUSDT")
	dzDSpec.Dist15mOverride = &dist130
	dzD := buildAmpCandidateFixture(evalHour, dzDSpec)
	// Boost steady upward closes with two controlled dips so Wilder RSI14_1h lands in (72.0, 75.0]
	for k := 24; k >= 2; k-- {
		var p float64
		if k >= 5 {
			p = 100.0 + float64(25-k)*0.25 // k=5 -> c4 = 105.0 (chg_4h = +7.62%)
			if k == 9 {
				p -= 1.05
			}
		} else {
			// k=4: 107.2, k=3: 106.0 (dip), k=2: 111.5 -> k=1: 113.0 (chg_1h = +1.35% in [-2.5%, +3.5%])
			switch k {
			case 4:
				p = 107.2
			case 3:
				p = 103.50
			case 2:
				p = 111.5
			}
		}
		idx := n1h - k
		op := p - 0.20
		if k == 3 {
			op = 105.50 // red pullback 1h bar
		}
		dzD.Bars1h[idx].Open = op
		dzD.Bars1h[idx].Close = p
		dzD.Bars1h[idx].High = math.Max(op, p) + 1.40
		dzD.Bars1h[idx].Low = math.Min(op, p) - 1.40
		dzD.Klines1h[idx].Open = dzD.Bars1h[idx].Open
		dzD.Klines1h[idx].Close = dzD.Bars1h[idx].Close
		dzD.Klines1h[idx].High = dzD.Bars1h[idx].High
		dzD.Klines1h[idx].Low = dzD.Bars1h[idx].Low
	}
	rsiCheck, okRSI := computeWilderRSI14(dzD.Bars1h)
	if !okRSI || rsiCheck <= 72.0 || rsiCheck > 75.0 {
		t.Fatalf("fixture RSI14_1h setup expected in (72.0, 75.0], got %.2f (ok=%v)", rsiCheck, okRSI)
	}
	// Reshape trailing 6 15m bars:
	//   - 15m[-6], 15m[-5]: dip touching EMA20_15m + 0.44*ATR15m (between 0.35 and 0.50!), while [-4..-1] stay > EMA20 + 0.55*ATR!
	//   - 15m[-3]: setup bar above EMA20 + 0.55*ATR (High = base15 + 0.85)
	//   - 15m[-2]: green reclaim bar Close > High[-3], Vol[-2] = 1600 >= 1.20 * Vol[-3] (1000)
	//   - 15m[-1]: red/pause digestion bar holding Close = 113.0 > EMA20_15m (dist ~ +1.08), Close < Open, Close < High[-2], Vol[-1] = 900 (< 1.20*1600)
	m15 := len(dzD.Bars15m)
	emaSeries15, _ := computeEMASeriesFull(dzD.Bars15m, 20)
	baseEMA := emaSeries15[m15-5]
	// [-5] (index m15-5): Low = baseEMA + 0.42 (touches <= EMA20 + 0.50*ATR, > EMA20 + 0.35*ATR!)
	dzD.Bars15m[m15-5] = market.KlineBar{
		Time: evalHour.UnixMilli() - 5*fifteenMinMs,
		Open: baseEMA + 0.70, High: baseEMA + 0.80, Low: baseEMA + 0.42, Close: baseEMA + 0.60, Volume: 950,
	}
	// [-4] (index m15-4): Low = baseEMA + 0.62 (does NOT touch <= EMA20 + 0.50*ATR!)
	dzD.Bars15m[m15-4] = market.KlineBar{
		Time: evalHour.UnixMilli() - 4*fifteenMinMs,
		Open: baseEMA + 0.65, High: baseEMA + 0.82, Low: baseEMA + 0.62, Close: baseEMA + 0.72, Volume: 950,
	}
	// [-3] (index m15-3): High = baseEMA + 0.85, Low = baseEMA + 0.65
	dzD.Bars15m[m15-3] = market.KlineBar{
		Time: evalHour.UnixMilli() - 3*fifteenMinMs,
		Open: baseEMA + 0.72, High: baseEMA + 0.85, Low: baseEMA + 0.65, Close: baseEMA + 0.75, Volume: 1000,
	}
	// [-2] (index m15-2): Reclaim candle! Close = 113.15 > High[-3], High = 113.35, Vol = 1600 >= 1.20 * 1000
	dzD.Bars15m[m15-2] = market.KlineBar{
		Time: evalHour.UnixMilli() - 2*fifteenMinMs,
		Open: baseEMA + 0.76, High: 113.35, Low: baseEMA + 0.70, Close: 113.15, Volume: 1600,
	}
	// [-1] (index m15-1): Pause bar holding above EMA20_15m! Open = 113.12, Close = 113.00 (< Open, < High[-2]!), Low = baseEMA + 0.80, Vol = 900
	dzD.Bars15m[m15-1] = market.KlineBar{
		Time: evalHour.UnixMilli() - 1*fifteenMinMs,
		Open: 113.12, High: 113.20, Low: baseEMA + 0.80, Close: 113.00, Volume: 900,
	}

	// 7. Granular sub-stage telemetry reason codes (1 symbol for each of the 4 new sub-codes!):
	//   7a. amp_dormant_chg24: |chg_24h| = +1.80% in (-6%, +6%)
	dormant := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("SUBDORMANTUSDT"))
	for i := range dormant.Bars1h {
		if dormant.Bars1h[i].Time == evalHour.UnixMilli()-25*hourMs {
			dormant.Bars1h[i].Close = 111.0
			dormant.Klines1h[i].Close = 111.0
		}
	}
	//   7b. amp_stage_not_matched: chg_24h = +13% (long), but RVOL_1h = 0.9 & RVOL_4h = 0.9 (fails Stage 1 & Stage 2)
	noStageSpec := defaultAmpStage1TrigBLongSpec("SUBNOSTAGEUSDT")
	noStageSpec.RVOL1h = 0.90
	noStageSpec.RVOL4h = 0.90
	noStage := buildAmpCandidateFixture(evalHour, noStageSpec)

	//   7c. amp_trig1h_not_matched: passes Stage 1 long, but taker_buy_ratio_1h = 0.40 (< 0.51 Trig B and < 0.55 Trig A)
	noTrig1hSpec := defaultAmpStage1TrigBLongSpec("SUBNOTRIG1HUSDT")
	noTrig1hSpec.TakerBuyRatio1h = 0.40
	noTrig1h := buildAmpCandidateFixture(evalHour, noTrig1hSpec)

	//   7d. amp_trig15m_not_matched: passes Stage 1 + 1h Trig B preconditions, but dist_ema20_15m_atr = +1.45 (> +1.20 Trig B max, <= 1.80 exhaustion)
	dist145 := 1.45
	noTrig15mSpec := defaultAmpStage1TrigBLongSpec("SUBNOTRIG15MUSDT")
	noTrig15mSpec.Dist15mOverride = &dist145
	noTrig15m := buildAmpCandidateFixture(evalHour, noTrig15mSpec)

	out := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols: []RouteSymbolInput{
			btcRange,
			turn080, dzA, dzB, dzCShort, shortCrowdVeto, s2Cool, dzD,
			dormant, noStage, noTrig1h, noTrig15m,
		},
	})
	if !out.Telemetry.ConservationOK {
		t.Fatalf("conservation check failed: %+v reasons=%v", out.Telemetry, out.ReasonCounts)
	}
	if out.ReasonCounts[ReasonRouteRuleNotMatched] != 0 {
		t.Fatalf("expected 0 opaque route_rule_not_matched in full evaluation, got %v", out.ReasonCounts)
	}
	if out.ReasonCounts[ReasonAmpDormantChg24] != 1 ||
		out.ReasonCounts[ReasonAmpStageNotMatched] != 1 ||
		out.ReasonCounts[ReasonAmpTrig1hNotMatched] != 1 ||
		out.ReasonCounts[ReasonAmpTrig15mNotMatched] != 1 ||
		out.ReasonCounts[ReasonAmpExhaustionVeto] != 1 {
		t.Fatalf("expected exact granular telemetry sub-code counts (1 each), got %v", out.ReasonCounts)
	}

	wantFired := []string{"TURN080USDT", "DZAS1USDT", "DZBS1USDT", "DZCSHORTUSDT", "S2COOL4HVOLEXPUSDT", "DZDTRIGBUSDT"}
	if len(out.Signals) != len(wantFired) {
		t.Fatalf("expected %d v2 unlocked signals (%v), got %d: %+v (reasons=%v)",
			len(wantFired), wantFired, len(out.Signals), out.Signals, out.ReasonCounts)
	}
	firedSet := make(map[string]RouteSignal, len(out.Signals))
	for _, s := range out.Signals {
		firedSet[s.Symbol] = s
	}
	for _, sym := range wantFired {
		if _, ok := firedSet[sym]; !ok {
			t.Fatalf("expected %s to fire under v2 constants, missing from signals=%+v reasons=%v", sym, out.Signals, out.ReasonCounts)
		}
	}
	// Verify DZDTRIGBUSDT dist_ema20_15m_atr sits strictly in the new (0.95, 1.20] corridor,
	// and S2COOL4HVOLEXPUSDT chg_4h & rs_4h_vs_btc sit strictly inside [1.0, 3.0) and [1.0, 2.5)!
	if d15, ok := extractSignalFeatureValue(firedSet["DZDTRIGBUSDT"], "dist_ema20_15m_atr"); !ok || d15 <= 0.95 || d15 > 1.20 {
		t.Fatalf("expected DZDTRIGBUSDT dist_ema20_15m_atr in (0.95, 1.20], got %v (ok=%v)", d15, ok)
	}
	if c4, ok := extractSignalFeatureValue(firedSet["S2COOL4HVOLEXPUSDT"], "chg_4h"); !ok || c4 < 1.0 || c4 >= 3.0 {
		t.Fatalf("expected S2COOL4HVOLEXPUSDT chg_4h in [1.0, 3.0), got %v (ok=%v)", c4, ok)
	}
	if rs4, ok := extractSignalFeatureValue(firedSet["S2COOL4HVOLEXPUSDT"], "rs_4h_vs_btc"); !ok || rs4 < 1.0 || rs4 >= 2.5 {
		t.Fatalf("expected S2COOL4HVOLEXPUSDT rs_4h_vs_btc in [1.0, 2.5), got %v (ok=%v)", rs4, ok)
	}

	// Verify DeferATR pre-1h overflow (>220 QV rank) coarse screen also admits v2 short (oi_chg_4h = -0.012, top-global = +0.82)!
	dzCPre1h := dzCShort
	dzCPre1h.Bars1h = nil
	dzCPre1h.Klines1h = nil
	dzCPre1h.Bars15m = nil
	outDefer := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		DeferATR: true,
		Symbols:  []RouteSymbolInput{btcRange, dzCPre1h},
	})
	if !outDefer.Telemetry.ConservationOK || len(outDefer.Signals) != 1 ||
		outDefer.Signals[0].Symbol != "DZCSHORTUSDT" || outDefer.Signals[0].Direction != "short" {
		t.Fatalf("DeferATR pre-1h overflow screen must admit v2 short (oi4h=-1.2%%, ls=+0.82), got signals=%+v reasons=%v",
			outDefer.Signals, outDefer.ReasonCounts)
	}
}

func TestAmpMomentumV3_PinnedConstantsAndBoundaryBehaviorAllFiveGroups(t *testing.T) {
	ev := NewAmpMomentumEvaluator()
	if ev.RuleHash() != "756f8e8940a9" {
		t.Fatalf("v3 FrozenRuleHash mismatch: got %q, want %q", ev.RuleHash(), "756f8e8940a9")
	}

	// 0. Pin all 11 changed Go constants across the 5 v3 entry-gate groups + unchanged short companions.
	pinned := []struct {
		name string
		got  float64
		want float64
	}{
		{"AmpStage1MinRVOL1h", AmpStage1MinRVOL1h, 1.60},
		{"AmpStage1MinRVOL4h", AmpStage1MinRVOL4h, 1.30},
		{"AmpStage2MinRVOL4h", AmpStage2MinRVOL4h, 1.15},
		{"AmpStage1MinOIChg4h", AmpStage1MinOIChg4h, 0.000},
		{"AmpStage2MinOIChg4h", AmpStage2MinOIChg4h, 0.005},
		{"AmpShortMinOIChg4h", AmpShortMinOIChg4h, -0.015},
		{"AmpStage1MinDirChg4Pct", AmpStage1MinDirChg4Pct, 1.5},
		{"AmpStage1MinAbsRS4Pct", AmpStage1MinAbsRS4Pct, 1.5},
		{"AmpTrigBLongMinTakerBuy1h", AmpTrigBLongMinTakerBuy1h, 0.47},
		{"AmpTrigBShortMaxTakerBuy1h", AmpTrigBShortMaxTakerBuy1h, 0.53},
		{"AmpTrigBMinOIChg1h", AmpTrigBMinOIChg1h, -0.015},
		{"AmpCrowdMaxOpposingLSDiff", AmpCrowdMaxOpposingLSDiff, 0.75},
		{"AmpCrowdShortMaxOpposingLSDiff", AmpCrowdShortMaxOpposingLSDiff, 1.00},
	}
	for _, p := range pinned {
		if p.got != p.want {
			t.Fatalf("pinned constant %s = %v, want %v", p.name, p.got, p.want)
		}
	}

	evalHour := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	btcRange := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)
	btcUp := buildAmpBTCFixture(evalHour, TP1BTCRegimeUp)
	btcUpState := evaluateAmpBTCMacroState([]RouteSymbolInput{btcUp}, evalHour)
	if !btcUpState.OK {
		t.Fatalf("expected valid btcUpState")
	}

	evalSingle := func(btc RouteSymbolInput, sym RouteSymbolInput) RouteEvalOutput {
		t.Helper()
		out := ev.Evaluate(RouteEvalInput{
			EvalTime: evalHour.Add(15 * time.Second),
			Symbols:  []RouteSymbolInput{btc, sym},
		})
		if !out.Telemetry.ConservationOK {
			t.Fatalf("conservation check failed on %s: %+v reasons=%v", sym.Symbol, out.Telemetry, out.ReasonCounts)
		}
		return out
	}

	// Group 1: Stage 1 & Stage 2 RVOL floors (S1: RVOL_1h >= 1.60 OR RVOL_4h >= 1.30; S2: RVOL_4h >= 1.15)
	g1S1Rvol1hPass := defaultAmpStage1TrigBLongSpec("G1S1RV1PASSUSDT")
	g1S1Rvol1hPass.RVOL1h = 1.60
	g1S1Rvol1hPass.RVOL4h = 1.20 // < 1.30 -> passes S1 solely via RVOL_1h == 1.60
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g1S1Rvol1hPass)); len(out.Signals) != 1 {
		t.Fatalf("Group 1 S1 RVOL_1h=1.60 (RVOL_4h=1.20) must pass, got reasons=%v", out.ReasonCounts)
	}

	g1S1Rvol4hPass := defaultAmpStage1TrigBLongSpec("G1S1RV4PASSUSDT")
	g1S1Rvol4hPass.RVOL1h = 1.20 // < 1.60 -> passes S1 solely via RVOL_4h >= 1.30
	g1S1Rvol4hPass.RVOL4h = 1.301
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g1S1Rvol4hPass)); len(out.Signals) != 1 {
		t.Fatalf("Group 1 S1 RVOL_4h=1.301 (RVOL_1h=1.20) must pass, got reasons=%v", out.ReasonCounts)
	}

	g1S1RvolFail := defaultAmpStage1TrigBLongSpec("G1S1RVFAILUSDT")
	g1S1RvolFail.RVOL1h = 1.59 // < 1.60
	g1S1RvolFail.RVOL4h = 1.29 // < 1.30
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g1S1RvolFail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonAmpStageNotMatched] != 1 {
		t.Fatalf("Group 1 S1 RVOL_1h=1.59 & RVOL_4h=1.29 must fail amp_stage_not_matched, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	g1S2Rvol4hPass := defaultAmpStage2TrigBLongSpec("G1S2RV4PASSUSDT")
	g1S2Rvol4hPass.RVOL1h = 1.10
	g1S2Rvol4hPass.RVOL4h = 1.151
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g1S2Rvol4hPass)); len(out.Signals) != 1 {
		t.Fatalf("Group 1 S2 RVOL_4h=1.151 must pass, got reasons=%v", out.ReasonCounts)
	}

	g1S2Rvol4hFail := defaultAmpStage2TrigBLongSpec("G1S2RV4FAILUSDT")
	g1S2Rvol4hFail.RVOL1h = 1.10
	g1S2Rvol4hFail.RVOL4h = 1.14 // < 1.15
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g1S2Rvol4hFail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonAmpStageNotMatched] != 1 {
		t.Fatalf("Group 1 S2 RVOL_4h=1.14 must fail amp_stage_not_matched, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	// Group 2: Long oi_chg_4h floors (S1 >= 0.000, S2 >= +0.005) + DeferATR overflow pre-1h long screen auto-alignment
	g2S1OIPass := defaultAmpStage1TrigBLongSpec("G2S1OIPASSUSDT")
	g2S1OIPass.OIChg4h = 0.000 // exact 0.0% floor
	g2S1OIPassFix := buildAmpCandidateFixture(evalHour, g2S1OIPass)
	if out := evalSingle(btcRange, g2S1OIPassFix); len(out.Signals) != 1 {
		t.Fatalf("Group 2 S1 Long oi_chg_4h=0.000 must pass, got reasons=%v", out.ReasonCounts)
	}

	g2S1OIFail := defaultAmpStage1TrigBLongSpec("G2S1OIFAILUSDT")
	g2S1OIFail.OIChg4h = -0.0005 // < 0.000
	g2S1OIFailFix := buildAmpCandidateFixture(evalHour, g2S1OIFail)
	if out := evalSingle(btcRange, g2S1OIFailFix); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonAmpStageNotMatched] != 1 {
		t.Fatalf("Group 2 S1 Long oi_chg_4h=-0.0005 must fail amp_stage_not_matched, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	g2S2OIPass := defaultAmpStage2TrigBLongSpec("G2S2OIPASSUSDT")
	g2S2OIPass.OIChg4h = 0.0051 // >= +0.005
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g2S2OIPass)); len(out.Signals) != 1 {
		t.Fatalf("Group 2 S2 Long oi_chg_4h=+0.0051 must pass, got reasons=%v", out.ReasonCounts)
	}

	g2S2OIFail := defaultAmpStage2TrigBLongSpec("G2S2OIFAILUSDT")
	g2S2OIFail.OIChg4h = 0.0049 // < +0.005 (and chg_24h=+24% is outside S1 <=20%)
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g2S2OIFail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonAmpStageNotMatched] != 1 {
		t.Fatalf("Group 2 S2 Long oi_chg_4h=+0.0049 must fail amp_stage_not_matched, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	// Confirm DeferATR && hasNo1hInput pre-1h long screen (line ~690) auto-aligns with oi_chg_4h >= 0.000 & glob-top < 0.75
	deferPass := g2S1OIPassFix
	deferPass.Symbol = "DEFERLONGPASSUSDT"
	deferPass.FlowBuckets = makeClosedRouteFlowBuckets(evalHour, 44, 15_000.0, 1.74, 1.00, nil) // glob-top = +0.74 < 0.75
	deferPass.Bars1h, deferPass.Klines1h, deferPass.Bars15m = nil, nil, nil

	deferFailOI := g2S1OIFailFix
	deferFailOI.Symbol = "DEFERLONGOIFAILUSDT"
	deferFailOI.Bars1h, deferFailOI.Klines1h, deferFailOI.Bars15m = nil, nil, nil

	deferFailLS := deferPass
	deferFailLS.Symbol = "DEFERLONGLSFAILUSDT"
	deferFailLS.FlowBuckets = makeClosedRouteFlowBuckets(evalHour, 44, 15_000.0, 1.75, 1.00, nil) // glob-top = +0.75 >= 0.75

	outDeferLong := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		DeferATR: true,
		Symbols:  []RouteSymbolInput{btcRange, deferPass, deferFailOI, deferFailLS},
	})
	if !outDeferLong.Telemetry.ConservationOK || len(outDeferLong.Signals) != 1 ||
		outDeferLong.Signals[0].Symbol != "DEFERLONGPASSUSDT" || outDeferLong.Signals[0].Direction != "long" ||
		outDeferLong.ReasonCounts[ReasonRouteRuleNotMatched] != 2 {
		t.Fatalf("DeferATR pre-1h long screen auto-alignment mismatch: signals=%+v reasons=%v",
			outDeferLong.Signals, outDeferLong.ReasonCounts)
	}

	// Group 3: Stage 1 4h directional return (1.5%) & |rs_4h| (1.5%) floors
	setChg4Pct := func(fix *RouteSymbolInput, chg4Pct float64) {
		n := len(fix.Bars1h)
		c4 := fix.LastPrice / (1.0 + chg4Pct/100.0)
		fix.Bars1h[n-5].Close = c4
		fix.Klines1h[n-5].Close = c4
		if fix.Bars1h[n-5].High < math.Max(fix.Bars1h[n-5].Open, c4) {
			fix.Bars1h[n-5].High = math.Max(fix.Bars1h[n-5].Open, c4) + 0.2
			fix.Klines1h[n-5].High = fix.Bars1h[n-5].High
		}
		if fix.Bars1h[n-5].Low > math.Min(fix.Bars1h[n-5].Open, c4) {
			fix.Bars1h[n-5].Low = math.Min(fix.Bars1h[n-5].Open, c4) - 0.2
			fix.Klines1h[n-5].Low = fix.Bars1h[n-5].Low
		}
	}

	g3Chg4Pass := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("G3CHG4PASSUSDT"))
	setChg4Pct(&g3Chg4Pass, 1.52) // >= +1.50% (in BTC range where btc_chg_4h < 0, rs_4h > +1.9%)
	if out := evalSingle(btcRange, g3Chg4Pass); len(out.Signals) != 1 {
		t.Fatalf("Group 3 S1 chg_4h=+1.52%% must pass, got reasons=%v", out.ReasonCounts)
	}

	g3Chg4Fail := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("G3CHG4FAILUSDT"))
	setChg4Pct(&g3Chg4Fail, 1.48) // < +1.50%
	if out := evalSingle(btcRange, g3Chg4Fail); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonAmpStageNotMatched] != 1 {
		t.Fatalf("Group 3 S1 chg_4h=+1.48%% must fail amp_stage_not_matched, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	g3RS4Pass := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("G3RS4PASSUSDT"))
	setChg4Pct(&g3RS4Pass, btcUpState.Chg4hPct+1.52) // chg_4h > +2.6%, rs_4h = +1.52% >= +1.50%
	if out := evalSingle(btcUp, g3RS4Pass); len(out.Signals) != 1 {
		t.Fatalf("Group 3 S1 rs_4h=+1.52%% must pass, got reasons=%v", out.ReasonCounts)
	}

	g3RS4Fail := buildAmpCandidateFixture(evalHour, defaultAmpStage1TrigBLongSpec("G3RS4FAILUSDT"))
	setChg4Pct(&g3RS4Fail, btcUpState.Chg4hPct+1.48) // chg_4h > +2.6% (passes chg_4h), rs_4h = +1.48% < +1.50%
	if out := evalSingle(btcUp, g3RS4Fail); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonAmpStageNotMatched] != 1 {
		t.Fatalf("Group 3 S1 rs_4h=+1.48%% must fail amp_stage_not_matched, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	// Group 4: Trigger B 1h TakerBuyRatio (Long >= 0.47, Short <= 0.53) & oi_chg_1h >= -0.015
	// (Note: default Trigger B fixtures have |chg_1h| = 1.00% < 2.00%, so Trigger A cannot fire.)
	g4LongTBRPass := defaultAmpStage1TrigBLongSpec("G4LTBRPASSUSDT")
	g4LongTBRPass.TakerBuyRatio1h = 0.47
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g4LongTBRPass)); len(out.Signals) != 1 {
		t.Fatalf("Group 4 Long Trigger B TBR=0.47 must pass, got reasons=%v", out.ReasonCounts)
	}

	g4LongTBRFail := defaultAmpStage1TrigBLongSpec("G4LTBRFAILUSDT")
	g4LongTBRFail.TakerBuyRatio1h = 0.469 // < 0.47
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g4LongTBRFail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonAmpTrig1hNotMatched] != 1 {
		t.Fatalf("Group 4 Long Trigger B TBR=0.469 must fail amp_trig1h_not_matched, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	g4ShortTBRPass := defaultAmpStage1TrigBShortSpec("G4STBRPASSUSDT")
	g4ShortTBRPass.TakerBuyRatio1h = 0.53
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g4ShortTBRPass)); len(out.Signals) != 1 {
		t.Fatalf("Group 4 Short Trigger B TBR=0.53 must pass, got reasons=%v", out.ReasonCounts)
	}

	g4ShortTBRFail := defaultAmpStage1TrigBShortSpec("G4STBRFAILUSDT")
	g4ShortTBRFail.TakerBuyRatio1h = 0.531 // > 0.53
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g4ShortTBRFail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonAmpTrig1hNotMatched] != 1 {
		t.Fatalf("Group 4 Short Trigger B TBR=0.531 must fail amp_trig1h_not_matched, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	g4OI1hPass := defaultAmpStage1TrigBLongSpec("G4OI1HPASSUSDT")
	g4OI1hPass.OIChg1h = -0.0149 // >= -0.015
	g4OI1hPass.HasOIChg1hOverride = true
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g4OI1hPass)); len(out.Signals) != 1 {
		t.Fatalf("Group 4 Trigger B oi_chg_1h=-0.0149 must pass, got reasons=%v", out.ReasonCounts)
	}

	g4OI1hFail := defaultAmpStage1TrigBLongSpec("G4OI1HFAILUSDT")
	g4OI1hFail.OIChg1h = -0.0151 // < -0.015
	g4OI1hFail.HasOIChg1hOverride = true
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g4OI1hFail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonAmpTrig1hNotMatched] != 1 {
		t.Fatalf("Group 4 Trigger B oi_chg_1h=-0.0151 must fail amp_trig1h_not_matched, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	// Group 5: Long L/S crowding ceiling (global - top < 0.75 passes; >= 0.75 triggers ReasonAmpExhaustionVeto)
	g5LSPass := defaultAmpStage1TrigBLongSpec("G5LSPASSUSDT")
	g5LSPass.GlobalLS = 1.74
	g5LSPass.TopLSPos = 1.00 // +0.74 < 0.75
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g5LSPass)); len(out.Signals) != 1 {
		t.Fatalf("Group 5 Long global-top=+0.74 (<0.75) must pass, got reasons=%v", out.ReasonCounts)
	}

	g5LSFail := defaultAmpStage1TrigBLongSpec("G5LSFAILUSDT")
	g5LSFail.GlobalLS = 1.75
	g5LSFail.TopLSPos = 1.00 // +0.75 >= 0.75
	if out := evalSingle(btcRange, buildAmpCandidateFixture(evalHour, g5LSFail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonAmpExhaustionVeto] != 1 {
		t.Fatalf("Group 5 Long global-top=+0.75 (>=0.75) must trigger amp_exhaustion_veto, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}
}
