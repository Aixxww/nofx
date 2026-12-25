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

type prmCandidateSpec struct {
	Symbol             string
	IsShort            bool
	Completed1hCount   int // 0 => 180
	QuoteVolume24h     float64
	OIValueUSD         float64
	OIChg4h            float64
	HasOIChg4hOverride bool
	OIChg1h            float64
	HasOIChg1hOverride bool
	FundingRate        float64
	HasFundingOverride bool
	MarkBasis          float64 // (mark - last) / mark
	TakerBuyRatio1h    float64
	GlobalLS           float64
	TopLSPos           float64
	FlowBuckets4h      int // 0 => 44
	NetFlowEach        float64
	HasFlowOverride    bool
	OppFractal4hDist   float64 // >0 plants an opposing 5-bar fractal on 4h bar [-8] at entry +/- dist
	OppFractal1hDist   float64 // >0 plants an opposing 5-bar fractal ONLY on 1h (inside a 4h slot that does not form a 4h fractal)
	PlantPinbar3h      bool
	ReclaimPinbar3h    bool
	PriorBarReclaim15m bool // when true, 15m[-2] reclaims/rejects and 15m[-1] pauses counter-body while holding EMA20_15m
	Dist15mOverride    *float64
}

func defaultPRMLongSpec(symbol string) prmCandidateSpec {
	return prmCandidateSpec{
		Symbol:          symbol,
		IsShort:         false,
		QuoteVolume24h:  25_000_000,
		OIValueUSD:      10_000_000, // QV/OI = 2.50 >= 0.75
		OIChg4h:         0.020,
		OIChg1h:         0.005,
		FundingRate:     0.0001, // < +0.0003
		TakerBuyRatio1h: 0.52,   // >= 0.47
		GlobalLS:        1.00,
		TopLSPos:        1.55, // ls_div = +0.55 >= +0.35
	}
}

func defaultPRMShortSpec(symbol string) prmCandidateSpec {
	return prmCandidateSpec{
		Symbol:          symbol,
		IsShort:         true,
		QuoteVolume24h:  25_000_000,
		OIValueUSD:      10_000_000, // QV/OI = 2.50 >= 0.75
		OIChg4h:         0.020,
		OIChg1h:         0.005,
		FundingRate:     -0.0001, // > -0.0003
		TakerBuyRatio1h: 0.48,    // <= 0.53
		GlobalLS:        1.35,
		TopLSPos:        1.05, // ls_div = -0.30 <= -0.10
	}
}

func buildPRMCandidateFixture(evalHour time.Time, spec prmCandidateSpec) RouteSymbolInput {
	h := evalHour.UTC().Truncate(time.Hour)
	snapAt := h.Add(-20 * time.Second)

	total1h := spec.Completed1hCount
	if total1h <= 0 {
		total1h = 180
	}
	qv := spec.QuoteVolume24h
	if qv <= 0 {
		qv = 25_000_000
	}
	oiVal := spec.OIValueUSD
	if oiVal <= 0 {
		oiVal = 10_000_000
	}
	oiChg4h := 0.020
	if spec.HasOIChg4hOverride || spec.OIChg4h != 0 {
		oiChg4h = spec.OIChg4h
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
	tbr := spec.TakerBuyRatio1h
	if tbr <= 0 {
		if !spec.IsShort {
			tbr = 0.52
		} else {
			tbr = 0.48
		}
	}
	gls := spec.GlobalLS
	tls := spec.TopLSPos
	if gls <= 0 {
		gls = 1.00
	}
	if tls <= 0 {
		tls = 1.55
	}

	// Moderate trend trajectory passing G3, G4 (across all 4 BTC regimes), G6, and G7a:
	//   - Long:  c24=100.0 -> c4=106.2 -> c1=109.5 -> entry=110.0 (chg24=+10.0%, chg4=+3.58%, chg1=+0.46%)
	//   - Short: c24=100.0 -> c4=93.8  -> c1=90.5  -> entry=90.0  (chg24=-10.0%, chg4=-4.05%, chg1=-0.55%)
	var entryPrice, c24, c4, c1 float64
	var earlyTR, recentTR float64
	if !spec.IsShort {
		c24 = 100.0
		c4 = 106.2
		c1 = 109.5
		entryPrice = 110.0
		earlyTR = 2.0
		recentTR = 2.4 // vol_exp = ATR14/ATR56 ~ 1.14 in (0.80, 2.40]
	} else {
		c24 = 100.0
		c4 = 93.8
		c1 = 90.5
		entryPrice = 90.0
		earlyTR = 1.8
		recentTR = 2.16 // vol_exp = ATR14/ATR56 ~ 1.14 in (0.80, 2.40]
	}

	markPrice := entryPrice / (1.0 - spec.MarkBasis)

	bars1h := make([]market.KlineBar, 0, total1h)
	klines1h := make([]market.Kline, 0, total1h)
	const baseQV1h = 1_500_000.0

	// Target UTC-aligned 4h slot 8 slots ago (`wantLatest4hMs - 7*4h`) for planting a clean
	// 4h 5-bar opposing fractal well outside the 24h amplitude window (`>= 28h` ago).
	latest4hMs := h.Truncate(4 * time.Hour).Add(-4 * time.Hour).UnixMilli()
	fractal4hSlotMs := latest4hMs - 7*4*3600*1000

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
			op = c1
			cl = entryPrice
			if !spec.IsShort {
				hi = cl + 0.16*tr // true_opp_wick_1h = 0.16 <= 0.40
				lo = cl - 0.84*tr
			} else {
				lo = cl - 0.16*tr // true_opp_wick_1h = 0.16 <= 0.40
				hi = cl + 0.84*tr
			}
		case hoursAgo == 2:
			cl = c1
			op = c4 + 0.70*(c1-c4)
			hi = math.Max(op, cl) + 0.25*tr
			lo = math.Min(op, cl) - 0.35*tr
		case hoursAgo == 3:
			cl = c4 + 0.68*(c1-c4)
			op = c4 + 0.36*(c1-c4)
			hi = math.Max(op, cl) + 0.25*tr
			lo = math.Min(op, cl) - 0.35*tr
		case hoursAgo == 4:
			cl = c4 + 0.34*(c1-c4)
			op = c4
			hi = math.Max(op, cl) + 0.25*tr
			lo = math.Min(op, cl) - 0.35*tr
		case hoursAgo == 5:
			cl = c4
			op = c4
			hi = c4 + 0.35*tr
			lo = c4 - 0.35*tr
		case hoursAgo == 25:
			cl = c24
			op = c24
			hi = c24 + 0.50*tr
			lo = c24 - 0.50*tr
		default:
			if hoursAgo < 25 {
				frac := float64(25-hoursAgo) / 20.0
				mid := c24 + frac*(c4-c24)
				osc := 0.30 * tr
				if idx%2 == 0 {
					cl = mid - osc
					op = mid + 0.5*osc
				} else {
					cl = mid + osc
					op = mid - 0.5*osc
				}
				hi = mid + 0.50*tr
				lo = mid - 0.50*tr
			} else {
				anchor := c24 - 2.0
				if spec.IsShort {
					anchor = c24 + 2.0
				}
				if idx%2 == 0 {
					cl = anchor - 0.25*tr
				} else {
					cl = anchor + 0.25*tr
				}
				op = anchor
				hi = anchor + 0.50*tr
				lo = anchor - 0.50*tr
			}
		}

		if spec.PlantPinbar3h && hoursAgo == 3 {
			if !spec.IsShort {
				pinHi := math.Max(op, cl) + 2.0*recentTR
				if !spec.ReclaimPinbar3h && pinHi <= entryPrice {
					pinHi = entryPrice + 1.5*recentTR
				}
				if spec.ReclaimPinbar3h {
					// Keep wick >= 1.50*ATR14_1h on bar [-3], while Close[-1] (entryPrice) >= pinHi (reclaimed!)
					op = entryPrice - 2.2*recentTR
					cl = entryPrice - 2.1*recentTR
					pinHi = entryPrice
					lo = op - 0.1*recentTR
				}
				hi = pinHi
			} else {
				pinLo := math.Min(op, cl) - 2.0*recentTR
				if !spec.ReclaimPinbar3h && pinLo >= entryPrice {
					pinLo = entryPrice - 1.5*recentTR
				}
				if spec.ReclaimPinbar3h {
					op = entryPrice + 2.2*recentTR
					cl = entryPrice + 2.1*recentTR
					pinLo = entryPrice
					hi = op + 0.1*recentTR
				}
				lo = pinLo
			}
		}

		// Plant opposing 5-bar fractal on 4h bar `fractal4hSlotMs` (outside 24h window, inside 24x4h lookback)
		if spec.OppFractal4hDist > 0 && ot == fractal4hSlotMs+3600*1000 {
			if !spec.IsShort {
				hi = entryPrice + spec.OppFractal4hDist
			} else {
				lo = entryPrice - spec.OppFractal4hDist
			}
		}

		// Plant a 1h-ONLY opposing 5-bar fractal at hoursAgo == 3 (inside current/latest 4h slot so
		// it does NOT have 2 trailing closed 4h bars after it to confirm a 4h 5-bar fractal!).
		if spec.OppFractal1hDist > 0 && hoursAgo == 3 {
			if !spec.IsShort {
				hi = entryPrice + spec.OppFractal1hDist
			} else {
				lo = entryPrice - spec.OppFractal1hDist
			}
		}

		if hi < math.Max(op, cl) {
			hi = math.Max(op, cl) + 0.05*tr
		}
		if lo > math.Min(op, cl) {
			lo = math.Min(op, cl) - 0.05*tr
		}

		barTBR := 0.50
		if hoursAgo == 1 {
			barTBR = tbr
		}
		vol := baseQV1h / math.Max(cl, 1.0)
		bars1h = append(bars1h, market.KlineBar{
			Time: ot, Open: op, High: hi, Low: lo, Close: cl, Volume: vol,
		})
		klines1h = append(klines1h, market.Kline{
			OpenTime:            ot,
			Open:                op,
			High:                hi,
			Low:                 lo,
			Close:               cl,
			Volume:              vol,
			QuoteVolume:         baseQV1h,
			TakerBuyQuoteVolume: baseQV1h * barTBR,
		})
	}

	// Build 60 closed 15m bars ending at [h-15m, h).
	const total15m = 60
	bars15m := make([]market.KlineBar, 0, total15m)
	atr15 := 0.80
	if spec.IsShort {
		atr15 = 0.70
	}
	targetDist15 := 0.60
	if spec.IsShort {
		targetDist15 = -0.60
	}
	if spec.Dist15mOverride != nil {
		targetDist15 = *spec.Dist15mOverride
	}
	base15 := entryPrice - targetDist15*atr15

	for i := 0; i < total15m; i++ {
		minsAgo := (total15m - i) * 15
		ot := h.Add(-time.Duration(minsAgo) * time.Minute).UnixMilli()
		rem := total15m - 1 - i // 0 is 15m[-1], 1 is 15m[-2], ...

		op, cl, hi, lo := base15, base15, base15+0.5*atr15, base15-0.5*atr15
		switch rem {
		case 5, 4, 3, 2:
			if !spec.IsShort {
				op = base15 + 0.15*atr15
				cl = base15 - 0.05*atr15
				hi = base15 + 0.25*atr15
				lo = base15 - 0.20*atr15 // touches <= EMA20_15m + 0.60*ATR14_15m
			} else {
				op = base15 - 0.15*atr15
				cl = base15 + 0.05*atr15
				hi = base15 + 0.20*atr15 // touches >= EMA20_15m - 0.60*ATR14_15m
				lo = base15 - 0.25*atr15
			}
		case 1:
			if spec.PriorBarReclaim15m {
				// 15m[-2] confirms reclaim/rejection (> EMA20_15m[-2] & directional body)
				if !spec.IsShort {
					op = base15 - 0.05*atr15
					cl = entryPrice + 0.08*atr15
					hi = cl + 0.15*atr15
					lo = op - 0.15*atr15
				} else {
					op = base15 + 0.05*atr15
					cl = entryPrice - 0.08*atr15
					hi = op + 0.15*atr15
					lo = cl - 0.15*atr15
				}
			} else {
				if !spec.IsShort {
					op = base15 + 0.05*atr15
					cl = base15 - 0.05*atr15
					hi = base15 + 0.20*atr15
					lo = base15 - 0.25*atr15
				} else {
					op = base15 - 0.05*atr15
					cl = base15 + 0.05*atr15
					hi = base15 + 0.25*atr15
					lo = base15 - 0.20*atr15
				}
			}
		case 0:
			cl = entryPrice
			if spec.PriorBarReclaim15m {
				// 15m[-1] has a counter-directional pause body yet holds beyond EMA20_15m[-1]
				if !spec.IsShort {
					op = cl + 0.06*atr15 // red pause bar (Close < Open)
				} else {
					op = cl - 0.06*atr15 // green pause bar (Close > Open)
				}
			} else {
				if !spec.IsShort {
					op = base15 + 0.05*atr15
					if cl <= op {
						op = cl - 0.20*atr15
					}
				} else {
					op = base15 - 0.05*atr15
					if cl >= op {
						op = cl + 0.20*atr15
					}
				}
			}
			hi = math.Max(op, cl) + 0.15*atr15
			lo = math.Min(op, cl) - 0.15*atr15
		}

		bars15m = append(bars15m, market.KlineBar{
			Time: ot, Open: op, High: hi, Low: lo, Close: cl, Volume: 1000.0,
		})
	}

	oiNow := oiVal / entryPrice
	oi4h := oiNow / (1.0 + oiChg4h)
	for oiChg4h != 0 && (oiNow/oi4h-1.0) < oiChg4h {
		oi4h = math.Nextafter(oi4h, 0)
	}
	oi1h := oiNow / (1.0 + oiChg1h)
	for oiChg1h != 0 && (oiNow/oi1h-1.0) < oiChg1h {
		oi1h = math.Nextafter(oi1h, 0)
	}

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

func buildPRMExactTRFixture(evalHour time.Time, sym string, earlyTR, recentTR float64) RouteSymbolInput {
	fx := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec(sym))
	n := len(fx.Bars1h)
	for i := 0; i < n; i++ {
		hoursAgo := n - i
		sp := earlyTR
		if hoursAgo <= 14 {
			sp = recentTR
		}
		b := &fx.Bars1h[i]
		mid := 0.5 * (b.Open + b.Close)
		if hoursAgo == 1 {
			b.High = math.Max(b.Open, b.Close) + 0.15*sp
			b.Low = b.High - sp
			if b.Low > math.Min(b.Open, b.Close) {
				b.Low = math.Min(b.Open, b.Close) - 0.10*sp
			}
		} else {
			b.High = mid + 0.5*sp
			b.Low = mid - 0.5*sp
			if b.High < math.Max(b.Open, b.Close) {
				b.High = math.Max(b.Open, b.Close)
			}
			if b.Low > math.Min(b.Open, b.Close) {
				b.Low = math.Min(b.Open, b.Close)
			}
		}
		fx.Klines1h[i].High = b.High
		fx.Klines1h[i].Low = b.Low
	}
	fx.High24h = 112.0
	fx.Low24h = 100.0
	fx.Range24hKnown = true
	for i := n - 56; i < n; i++ {
		hoursAgo := n - i
		wantTR := earlyTR
		if hoursAgo <= 14 {
			wantTR = recentTR
		}
		prevC := fx.Bars1h[i-1].Close
		curMax := math.Max(prevC, math.Max(fx.Bars1h[i].Open, fx.Bars1h[i].Close))
		curMin := math.Min(prevC, math.Min(fx.Bars1h[i].Open, fx.Bars1h[i].Close))
		if curMax-curMin > wantTR*0.80 {
			fx.Bars1h[i].Open = prevC
		}
		topBody := math.Max(fx.Bars1h[i].Open, fx.Bars1h[i].Close)
		hi := math.Max(topBody, prevC) + 0.15*wantTR
		lo := hi - wantTR
		if lo > math.Min(prevC, math.Min(fx.Bars1h[i].Open, fx.Bars1h[i].Close)) {
			lo = math.Min(prevC, math.Min(fx.Bars1h[i].Open, fx.Bars1h[i].Close))
			hi = lo + wantTR
		}
		fx.Bars1h[i].High = hi
		fx.Bars1h[i].Low = lo
		fx.Klines1h[i].Open = fx.Bars1h[i].Open
		fx.Klines1h[i].High = hi
		fx.Klines1h[i].Low = lo
	}
	return fx
}

func TestPRM_FrozenRuleHashDefaultsAndFeaturesOrder(t *testing.T) {
	ev := NewPosRetestMomentumEvaluator()
	if ev.BucketID() != store.BucketIDPosRetestMomentum {
		t.Fatalf("BucketID = %q, want %q", ev.BucketID(), store.BucketIDPosRetestMomentum)
	}
	if ev.RuleHash() != "6986ef9abd6c" {
		t.Fatalf("FrozenRuleHash mismatch: got %q, want %q", ev.RuleHash(), "6986ef9abd6c")
	}
	if !ev.IsUnvalidatedCandidate() {
		t.Fatalf("pos_retest_momentum MUST report IsUnvalidatedCandidate() == true")
	}

	// Verify store registration & default execution profile (100% default-off, Taker canonical, p47_time_sl, 12.0h)
	var bcfg store.RouteBucketConfig
	if bcfg.EffectiveMode() != store.RouteModeOff || bcfg.IsLive() {
		t.Fatalf("zero RouteBucketConfig must default to off/non-live: %+v", bcfg)
	}
	if store.DefaultBucketMakerEntry(store.BucketIDPosRetestMomentum) {
		t.Fatalf("pos_retest_momentum DefaultBucketMakerEntry must be false (Taker canonical)")
	}
	if gotExit := store.DefaultBucketExitMode(store.BucketIDPosRetestMomentum); gotExit != store.RouteExitModeP47TimeSL {
		t.Fatalf("DefaultBucketExitMode = %q, want %q", gotExit, store.RouteExitModeP47TimeSL)
	}
	if gotHor := store.DefaultBucketTimeExitHours(store.BucketIDPosRetestMomentum); gotHor != 12.0 {
		t.Fatalf("DefaultBucketTimeExitHours = %.2f, want 12.0", gotHor)
	}
	if looked, ok := LookupBucketEvaluator(store.BucketIDPosRetestMomentum); !ok || looked.RuleHash() != "6986ef9abd6c" {
		t.Fatalf("LookupBucketEvaluator failed for pos_retest_momentum: ok=%v ev=%v", ok, looked)
	}

	evalHour := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	btc := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)
	eth := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("ETHUSDT"))
	longDirect := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("PRMLONG1USDT"))
	longPriorSpec := defaultPRMLongSpec("PRMLONG2USDT")
	longPriorSpec.PriorBarReclaim15m = true
	longPrior := buildPRMCandidateFixture(evalHour, longPriorSpec)
	shortDirect := buildPRMCandidateFixture(evalHour, defaultPRMShortSpec("PRMSHORT1USDT"))
	shortPriorSpec := defaultPRMShortSpec("PRMSHORT2USDT")
	shortPriorSpec.PriorBarReclaim15m = true
	shortPrior := buildPRMCandidateFixture(evalHour, shortPriorSpec)

	out := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour.Add(20 * time.Second),
		Symbols:  []RouteSymbolInput{btc, eth, longDirect, longPrior, shortDirect, shortPrior},
	})
	if !out.Telemetry.ConservationOK {
		t.Fatalf("conservation check failed: %+v (reasons=%v)", out.Telemetry, out.ReasonCounts)
	}
	if out.ReasonCounts[ReasonRouteExcludedCoin] != 2 {
		t.Fatalf("expected BTCUSDT & ETHUSDT excluded (2), got %v", out.ReasonCounts)
	}
	if len(out.Signals) != 4 {
		t.Fatalf("expected 4 ARMED_EXECUTABLE signals, got %d: %+v (reasons=%v)",
			len(out.Signals), out.Signals, out.ReasonCounts)
	}

	wantKeys := []string{
		"tier", "regime_route", "retest_score", "btc_regime",
		"ls_div", "vol_exp", "amp_24h_pct",
		"chg_1h", "chg_4h", "chg_24h",
		"rs_24h_vs_btc", "rs_4h_vs_btc",
		"oi_delta_4h", "oi_delta_1h", "taker_buy_ratio_1h",
		"rsi14_1h", "dist_ema20_15m_atr", "room_r", "stop_pct",
	}
	for _, sig := range out.Signals {
		if sig.ExitMode != store.RouteExitModeP47TimeSL || sig.TargetR != 1.25 || sig.TimeExitHours != 12.0 || sig.MakerEntry {
			t.Fatalf("unexpected signal execution profile on %s: %+v", sig.Symbol, sig)
		}
		if len(sig.Features) != len(wantKeys) {
			t.Fatalf("%s features len=%d, want %d", sig.Symbol, len(sig.Features), len(wantKeys))
		}
		for i, wk := range wantKeys {
			if sig.Features[i].Key != wk {
				t.Fatalf("%s feature[%d].Key = %q, want %q", sig.Symbol, i, sig.Features[i].Key, wk)
			}
		}
		if sig.Features[0].Display != "ARMED_EXECUTABLE" {
			t.Fatalf("%s tier display = %q, want ARMED_EXECUTABLE", sig.Symbol, sig.Features[0].Display)
		}
	}
}

func TestPRM_GatesG0ToG3ExactBoundariesAndReadiness(t *testing.T) {
	ev := NewPosRetestMomentumEvaluator()
	evalHour := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	evalTime := evalHour.Add(30 * time.Second)
	btc := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)

	evalOne := func(sym RouteSymbolInput) RouteEvalOutput {
		t.Helper()
		out := ev.Evaluate(RouteEvalInput{
			EvalTime: evalTime,
			Symbols:  []RouteSymbolInput{btc, sym},
		})
		if !out.Telemetry.ConservationOK {
			t.Fatalf("conservation mismatch on %s: %+v reasons=%v", sym.Symbol, out.Telemetry, out.ReasonCounts)
		}
		return out
	}

	// G0.2: Snapshot staleness <= 10m (600s) and CapturedAt <= evalHour
	snapExact10m := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("SNAP10MPASSUSDT"))
	snapExact10m.SnapshotAt = evalHour.Add(-10 * time.Minute)
	if out := evalOne(snapExact10m); len(out.Signals) != 1 {
		t.Fatalf("snapshot at exact evalHour-10m must pass, got reasons=%v", out.ReasonCounts)
	}
	snapStale10m1s := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("SNAP10MFAILUSDT"))
	snapStale10m1s.SnapshotAt = evalHour.Add(-10*time.Minute - time.Second)
	if out := evalOne(snapStale10m1s); len(out.Signals) != 0 || out.ReasonCounts[ReasonRouteSnapshotStale] != 1 {
		t.Fatalf("snapshot at evalHour-10m01s must fail route_snapshot_stale, got %v", out.ReasonCounts)
	}
	snapAfterEvalHour := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("SNAPINTRAHOURFAILUSDT"))
	snapAfterEvalHour.SnapshotAt = evalHour.Add(10 * time.Second) // > evalHour, <= evalTime
	if out := evalOne(snapAfterEvalHour); len(out.Signals) != 0 || out.ReasonCounts[ReasonRouteSnapshotStale] != 1 {
		t.Fatalf("$10M+ snapshot with CapturedAt > evalHour must fail closed route_snapshot_stale, got %v", out.ReasonCounts)
	}
	badMark := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("BADMARKUSDT"))
	badMark.MarkPrice = 0
	if out := evalOne(badMark); len(out.Signals) != 0 || out.ReasonCounts[ReasonRouteInvalidPrice] != 1 {
		t.Fatalf("MarkPrice=0 must fail route_invalid_price, got %v", out.ReasonCounts)
	}

	// G0.3, G0.4, G0.5: QV24h ($10M), OI_value ($5M), and turnover QV24h/OI_value (0.75)
	qvPass := defaultPRMLongSpec("QV10MPASSUSDT")
	qvPass.QuoteVolume24h = 10_000_000
	qvPass.OIValueUSD = 10_000_000 // turnover 1.00 >= 0.75
	if out := evalOne(buildPRMCandidateFixture(evalHour, qvPass)); len(out.Signals) != 1 {
		t.Fatalf("QV24h=10M exact must pass, got %v", out.ReasonCounts)
	}
	qvFail := qvPass
	qvFail.Symbol = "QV10MFAILUSDT"
	qvFail.QuoteVolume24h = 9_999_999
	if out := evalOne(buildPRMCandidateFixture(evalHour, qvFail)); len(out.Signals) != 0 || out.ReasonCounts[ReasonRouteLowQuoteVolume] != 1 {
		t.Fatalf("QV24h=9,999,999 must fail route_low_quote_volume, got %v", out.ReasonCounts)
	}

	oiPass := defaultPRMLongSpec("OI5MPASSUSDT")
	oiPass.QuoteVolume24h = 10_000_000
	oiPass.OIValueUSD = 5_000_000
	if out := evalOne(buildPRMCandidateFixture(evalHour, oiPass)); len(out.Signals) != 1 {
		t.Fatalf("OI_value=5M exact must pass, got %v", out.ReasonCounts)
	}
	oiFail := oiPass
	oiFail.Symbol = "OI5MFAILUSDT"
	oiFail.OIValueUSD = 4_999_999
	if out := evalOne(buildPRMCandidateFixture(evalHour, oiFail)); len(out.Signals) != 0 || out.ReasonCounts[ReasonRouteOIMissingOrLow] != 1 {
		t.Fatalf("OI_value=4,999,999 must fail route_oi_missing_or_low, got %v", out.ReasonCounts)
	}

	turnPass := defaultPRMLongSpec("TURN075PASSUSDT")
	turnPass.QuoteVolume24h = 15_000_000
	turnPass.OIValueUSD = 20_000_000 // 15M / 20M = 0.75 exact
	if out := evalOne(buildPRMCandidateFixture(evalHour, turnPass)); len(out.Signals) != 1 {
		t.Fatalf("turnover=0.75 exact must pass, got %v", out.ReasonCounts)
	}
	turnFail := turnPass
	turnFail.Symbol = "TURN075FAILUSDT"
	turnFail.QuoteVolume24h = 14_990_000 // 0.7495 < 0.75
	if out := evalOne(buildPRMCandidateFixture(evalHour, turnFail)); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMLowTurnover] != 1 {
		t.Fatalf("turnover=0.7495 must fail prm_low_turnover, got %v", out.ReasonCounts)
	}

	// G1: Missing OI degrades readiness (50%) while failing closed; 1h maturity (60L / 168S);
	//     4h bars (>=18); hist OI; LS staleness (<=2h); flow buckets (>=36/48); 1h TBR; BTC clock.
	missOI := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("MISSOIUSDT"))
	missOI.OpenInterestBase = nil
	missOI.OpenInterestValueUSD = nil
	missOI.HistorySnapshots = nil
	validLong := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("VALIDREADYUSDT"))
	outMiss := ev.Evaluate(RouteEvalInput{EvalTime: evalTime, Symbols: []RouteSymbolInput{btc, validLong, missOI}})
	if !outMiss.Telemetry.ConservationOK || len(outMiss.Signals) != 1 ||
		outMiss.Telemetry.EligibleN != 2 || outMiss.Telemetry.DataReadyN != 1 ||
		outMiss.Telemetry.TargetCohortEligibleN != 2 || outMiss.Telemetry.TargetCohortReadyN != 1 ||
		!outMiss.Telemetry.CoverageCompromised {
		t.Fatalf("missing OI must fail closed and degrade readiness to 50%%: %+v", outMiss.Telemetry)
	}

	// Long 60-bar 1h maturity boundary (supplying >=18 closed 4h bars to isolate 59 vs 60 1h boundary)
	ref180 := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("REF180"))
	ref4h := aggregateClosed4hFrom1h(ref180.Bars1h, evalHour)
	long60Spec := defaultPRMLongSpec("LONG60PASSUSDT")
	long60Spec.Completed1hCount = 60
	long60 := buildPRMCandidateFixture(evalHour, long60Spec)
	long60.Bars4h = ref4h
	if out := evalOne(long60); len(out.Signals) != 1 {
		t.Fatalf("Long with exact 60 closed 1h bars (+ >=18 4h bars) must pass, got %v", out.ReasonCounts)
	}
	long59Spec := defaultPRMLongSpec("LONG59FAILUSDT")
	long59Spec.Completed1hCount = 59
	long59 := buildPRMCandidateFixture(evalHour, long59Spec)
	long59.Bars4h = ref4h
	if out := evalOne(long59); len(out.Signals) != 0 || out.ReasonCounts[ReasonRouteInsufficientMaturity] != 1 {
		t.Fatalf("Long with 59 closed 1h bars must fail route_insufficient_1h_maturity, got %v", out.ReasonCounts)
	}

	// Closed 4h >= 18 boundary aggregated purely from closed 1h bars at 12:00 UTC (72x1h = 18x4h vs 71x1h = 17x4h)
	agg18Spec := defaultPRMLongSpec("AGG4H18PASSUSDT")
	agg18Spec.Completed1hCount = 72
	if out := evalOne(buildPRMCandidateFixture(evalHour, agg18Spec)); len(out.Signals) != 1 {
		t.Fatalf("72 closed 1h bars at 12:00 UTC (=18 closed 4h bars) must pass, got %v", out.ReasonCounts)
	}
	agg17Spec := defaultPRMLongSpec("AGG4H17FAILUSDT")
	agg17Spec.Completed1hCount = 71 // 3 partial + 68 = 17 complete 4h bars < 18
	if out := evalOne(buildPRMCandidateFixture(evalHour, agg17Spec)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonRouteInsufficientMaturity] != 1 {
		t.Fatalf("71 closed 1h bars at 12:00 UTC (=17 closed 4h bars) must fail route_insufficient_1h_maturity, got %v", out.ReasonCounts)
	}

	// Short 168-bar 1h maturity boundary
	short168Spec := defaultPRMShortSpec("SHORT168PASSUSDT")
	short168Spec.Completed1hCount = 168
	if out := evalOne(buildPRMCandidateFixture(evalHour, short168Spec)); len(out.Signals) != 1 {
		t.Fatalf("Short with exact 168 closed 1h bars must pass, got %v", out.ReasonCounts)
	}
	short167Spec := defaultPRMShortSpec("SHORT167FAILUSDT")
	short167Spec.Completed1hCount = 167
	if out := evalOne(buildPRMCandidateFixture(evalHour, short167Spec)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonRouteInsufficientMaturity] != 1 {
		t.Fatalf("Short with 167 closed 1h bars must fail route_insufficient_1h_maturity, got %v", out.ReasonCounts)
	}

	// Historical OI missing, LS > 2h stale, 4h flow buckets < 36, 1h TBR unavailable, BTC regime unavailable
	noHistOI := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("NOHISTOIUSDT"))
	noHistOI.HistorySnapshots = noHistOI.HistorySnapshots[:1] // drop t-4h OI
	if out := evalOne(noHistOI); len(out.Signals) != 0 || out.ReasonCounts[ReasonRouteContractOIMissing] != 1 {
		t.Fatalf("missing t-4h OI must fail route_contract_oi_missing, got %v", out.ReasonCounts)
	}

	ls2hPass := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("LS2HPASSUSDT"))
	ls2hPass.FlowBuckets[0].GlobalLSAccount = nil
	ls2hPass.FlowBuckets[0].TopLSPosition = nil
	ls2hPass.FlowBuckets = append(ls2hPass.FlowBuckets, RouteFlowBucket{
		Ts:              evalHour.Add(-2 * time.Hour).Unix(), // exact 7200s
		GlobalLSAccount: rf64p(1.00),
		TopLSPosition:   rf64p(1.55),
	})
	if out := evalOne(ls2hPass); len(out.Signals) != 1 {
		t.Fatalf("LS at exact evalHour-2h (7200s) must pass, got %v", out.ReasonCounts)
	}
	lsStale := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("LSSTALEFAILUSDT"))
	lsStale.FlowBuckets[0].GlobalLSAccount = nil
	lsStale.FlowBuckets[0].TopLSPosition = nil
	lsStale.FlowBuckets = append(lsStale.FlowBuckets, RouteFlowBucket{
		Ts:              evalHour.Add(-2*time.Hour - 5*time.Minute).Unix(), // 7500s > 7200s
		GlobalLSAccount: rf64p(1.00),
		TopLSPosition:   rf64p(1.55),
	})
	if out := evalOne(lsStale); len(out.Signals) != 0 || out.ReasonCounts[ReasonRouteLSMissingOrStale] != 1 {
		t.Fatalf("LS > 2h stale must fail route_ls_missing_or_stale, got %v", out.ReasonCounts)
	}

	flow36Spec := defaultPRMLongSpec("FLOW36PASSUSDT")
	flow36Spec.FlowBuckets4h = 36
	if out := evalOne(buildPRMCandidateFixture(evalHour, flow36Spec)); len(out.Signals) != 1 {
		t.Fatalf("36/48 4h flow buckets exact must pass, got %v", out.ReasonCounts)
	}
	flow35Spec := defaultPRMLongSpec("FLOW35FAILUSDT")
	flow35Spec.FlowBuckets4h = 35
	if out := evalOne(buildPRMCandidateFixture(evalHour, flow35Spec)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonRouteFlowBucketShortage] != 1 {
		t.Fatalf("35/48 4h flow buckets must fail route_flow_bucket_shortage, got %v", out.ReasonCounts)
	}

	noTBR := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("NOTBRUSDT"))
	noTBR.Klines1h[len(noTBR.Klines1h)-1].QuoteVolume = 0
	if out := evalOne(noTBR); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRM1hTBRUnavailable] != 1 {
		t.Fatalf("QuoteVolume=0 on latest 1h kline must fail prm_1h_tbr_unavailable, got %v", out.ReasonCounts)
	}

	outNoBTC := ev.Evaluate(RouteEvalInput{EvalTime: evalTime, Symbols: []RouteSymbolInput{validLong}})
	if len(outNoBTC.Signals) != 0 || outNoBTC.ReasonCounts[ReasonPRMBTCRegimeUnavailable] != 1 {
		t.Fatalf("missing BTCUSDT clock must fail prm_btc_regime_unavailable, got %v", outNoBTC.ReasonCounts)
	}

	// G2: Basis boundaries (|basis| <= 0.0040 both sides; Short basis > -0.0030)
	basis40Pass := defaultPRMLongSpec("BASIS40PASSUSDT")
	basis40Pass.MarkBasis = 0.003999
	if out := evalOne(buildPRMCandidateFixture(evalHour, basis40Pass)); len(out.Signals) != 1 {
		t.Fatalf("|basis|<=0.0040 must pass, got %v", out.ReasonCounts)
	}
	basis40Fail := defaultPRMLongSpec("BASIS40FAILUSDT")
	basis40Fail.MarkBasis = 0.00405
	if out := evalOne(buildPRMCandidateFixture(evalHour, basis40Fail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMBasisDislocation] != 1 {
		t.Fatalf("|basis|>0.0040 must fail prm_basis_dislocation, got %v", out.ReasonCounts)
	}
	shortBasisPass := defaultPRMShortSpec("SBASIS299PASSUSDT")
	shortBasisPass.MarkBasis = -0.00299
	if out := evalOne(buildPRMCandidateFixture(evalHour, shortBasisPass)); len(out.Signals) != 1 {
		t.Fatalf("short basis=-0.00299 (> -0.0030) must pass, got %v", out.ReasonCounts)
	}
	shortBasisExactFail := defaultPRMShortSpec("SBASIS300FAILUSDT")
	shortBasisExactFail.MarkBasis = -0.00301 // <= -0.0030 while |basis| <= 0.0040
	if out := evalOne(buildPRMCandidateFixture(evalHour, shortBasisExactFail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonRouteShortSqueezeHazard] != 1 {
		t.Fatalf("short basis <= -0.0030 must fail route_short_squeeze_hazard, got %v", out.ReasonCounts)
	}

	// G3: vol_exp in (0.80, 2.40] (0.80 exact fails, 2.40 exact passes, >2.40 fails);
	//     amp_24h_pct in [5.5, 32.0] (snapshot priority & fallback); chg_24h, c1h vs ema20, ema20 slope, chg_4h.
	//   - E = 4.0, R = 3.0 => ATR14 = 3.0, ATR56 = (42*4 + 14*3)/56 = 3.75 => 3.0/3.75 = 0.80 exact!
	//   - E = 1.0, R = 4.5 => ATR14 = 4.5, ATR56 = (42*1 + 14*4.5)/56 = 1.875 => 4.5/1.875 = 2.40 exact!
	makeExactTRFix := func(sym string, earlyTR, recentTR float64) RouteSymbolInput {
		return buildPRMExactTRFixture(evalHour, sym, earlyTR, recentTR)
	}

	ve080Fail := makeExactTRFix("VE080FAILUSDT", 4.0, 3.0) // exact 0.80 -> MUST FAIL (strict > 0.80)!
	a14, a56, _, _, _ := ComputeCompleted1hATRs(ve080Fail.Bars1h, evalHour)
	if math.Abs(a14/a56-0.80) > 1e-12 {
		t.Fatalf("fixture vol_exp = %.15f, expected exact 0.80", a14/a56)
	}
	if out := evalOne(ve080Fail); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMDormantOrOutOfBand] != 1 {
		t.Fatalf("vol_exp == 0.80 exact must fail prm_dormant_or_out_of_band, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	ve0801Pass := makeExactTRFix("VE0801PASSUSDT", 4.0, 3.01) // > 0.80 -> MUST PASS!
	if out := evalOne(ve0801Pass); len(out.Signals) != 1 {
		t.Fatalf("vol_exp > 0.80 must pass, got %v", out.ReasonCounts)
	}

	ve240Pass := makeExactTRFix("VE240PASSUSDT", 1.0, 4.5) // exact 2.40 -> MUST PASS!
	a14_24, a56_24, _, _, _ := ComputeCompleted1hATRs(ve240Pass.Bars1h, evalHour)
	if math.Abs(a14_24/a56_24-2.40) > 1e-12 {
		t.Fatalf("fixture vol_exp = %.15f, expected exact 2.40", a14_24/a56_24)
	}
	if out := evalOne(ve240Pass); len(out.Signals) != 1 {
		t.Fatalf("vol_exp == 2.40 exact must pass, got %v", out.ReasonCounts)
	}

	ve241Fail := makeExactTRFix("VE241FAILUSDT", 1.0, 4.55) // > 2.40 -> MUST FAIL!
	if out := evalOne(ve241Fail); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMDormantOrOutOfBand] != 1 {
		t.Fatalf("vol_exp > 2.40 must fail prm_dormant_or_out_of_band, got %v", out.ReasonCounts)
	}

	// amp_24h_pct snapshot priority [5.5%, 32.0%]
	for _, tc := range []struct {
		name string
		hi   float64
		lo   float64
		pass bool
	}{
		{"AMP55PASSUSDT", 105.5, 100.0, true},
		{"AMP549FAILUSDT", 105.49, 100.0, false},
		{"AMP320PASSUSDT", 132.0, 100.0, true},
		{"AMP3201FAILUSDT", 132.01, 100.0, false},
	} {
		fx := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec(tc.name))
		fx.High24h = tc.hi
		fx.Low24h = tc.lo
		fx.Range24hKnown = true
		out := evalOne(fx)
		if tc.pass && len(out.Signals) != 1 {
			t.Fatalf("%s expected pass, got %v", tc.name, out.ReasonCounts)
		}
		if !tc.pass && (len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMDormantOrOutOfBand] != 1) {
			t.Fatalf("%s expected prm_dormant_or_out_of_band, got signals=%+v reasons=%v", tc.name, out.Signals, out.ReasonCounts)
		}
	}

	// chg_24h [+3.5%, +22.0%] (Long) / [-22.0%, -3.5%] (Short) and chg_4h >= -2.0% / <= +2.0% boundaries
	setC24AndC4 := func(isShort bool, sym string, chg24Pct, chg4Pct float64) RouteSymbolInput {
		sp := defaultPRMLongSpec(sym)
		if isShort {
			sp = defaultPRMShortSpec(sym)
		}
		fx := buildPRMCandidateFixture(evalHour, sp)
		n := len(fx.Bars1h)
		if !isShort {
			fx.High24h, fx.Low24h, fx.Range24hKnown = 115.0, 100.0, true
		} else {
			fx.High24h, fx.Low24h, fx.Range24hKnown = 100.0, 88.0, true
		}
		c24Val := fx.LastPrice / (1.0 + chg24Pct/100.0)
		// Eliminate 1-ULP IEEE-754 division rounding when testing exact inclusive boundaries [±3.5, ±22.0]
		if !isShort {
			if chg24Pct == 3.5 && ((fx.LastPrice-c24Val)/c24Val)*100.0 < 3.5 {
				c24Val = math.Nextafter(c24Val, 0)
			}
			if chg24Pct == 22.0 && ((fx.LastPrice-c24Val)/c24Val)*100.0 > 22.0 {
				c24Val = math.Nextafter(c24Val, math.Inf(1))
			}
		} else {
			if chg24Pct == -3.5 && ((fx.LastPrice-c24Val)/c24Val)*100.0 > -3.5 {
				c24Val = math.Nextafter(c24Val, math.Inf(1))
			}
			if chg24Pct == -22.0 && ((fx.LastPrice-c24Val)/c24Val)*100.0 < -22.0 {
				c24Val = math.Nextafter(c24Val, 0)
			}
		}
		c4Val := fx.LastPrice / (1.0 + chg4Pct/100.0)
		if !isShort && ((fx.LastPrice-c4Val)/c4Val)*100.0 < chg4Pct {
			c4Val = math.Nextafter(c4Val, 0)
		}
		if isShort && ((fx.LastPrice-c4Val)/c4Val)*100.0 > chg4Pct {
			c4Val = math.Nextafter(c4Val, math.Inf(1))
		}
		fx.Bars1h[n-25].Close = c24Val
		fx.Bars1h[n-25].Open = c24Val
		fx.Bars1h[n-25].High = c24Val + 1.0
		fx.Bars1h[n-25].Low = c24Val - 1.0
		fx.Klines1h[n-25].Close = c24Val
		fx.Klines1h[n-25].Open = c24Val
		fx.Klines1h[n-25].High = c24Val + 1.0
		fx.Klines1h[n-25].Low = c24Val - 1.0

		fx.Bars1h[n-5].Close = c4Val
		fx.Bars1h[n-5].Open = c4Val
		fx.Bars1h[n-5].High = c4Val + 1.0
		fx.Bars1h[n-5].Low = c4Val - 1.0
		fx.Klines1h[n-5].Close = c4Val
		fx.Klines1h[n-5].Open = c4Val
		fx.Klines1h[n-5].High = c4Val + 1.0
		fx.Klines1h[n-5].Low = c4Val - 1.0
		return fx
	}
	if out := evalOne(setC24AndC4(false, "CHG24P35PASSUSDT", 3.5, 1.0)); len(out.Signals) != 1 {
		t.Fatalf("Long chg_24h=+3.5%% exact must pass in BTC range, got %v", out.ReasonCounts)
	}
	if out := evalOne(setC24AndC4(false, "CHG24P349FAILUSDT", 3.49, 1.0)); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMDormantOrOutOfBand] != 1 {
		t.Fatalf("Long chg_24h=+3.49%% must fail prm_dormant_or_out_of_band, got %v", out.ReasonCounts)
	}
	if out := evalOne(setC24AndC4(false, "CHG24P220PASSUSDT", 22.0, 1.0)); len(out.Signals) != 1 {
		t.Fatalf("Long chg_24h=+22.0%% exact must pass, got %v", out.ReasonCounts)
	}
	if out := evalOne(setC24AndC4(false, "CHG24P2201FAILUSDT", 22.01, 1.0)); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMDormantOrOutOfBand] != 1 {
		t.Fatalf("Long chg_24h=+22.01%% must fail prm_dormant_or_out_of_band, got %v", out.ReasonCounts)
	}
	if out := evalOne(setC24AndC4(false, "CHG4M20PASSUSDT", 10.0, -2.0)); len(out.Signals) != 1 {
		t.Fatalf("Long chg_4h=-2.0%% exact must pass, got %v", out.ReasonCounts)
	}
	if out := evalOne(setC24AndC4(false, "CHG4M201FAILUSDT", 10.0, -2.01)); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMDormantOrOutOfBand] != 1 {
		t.Fatalf("Long chg_4h=-2.01%% must fail prm_dormant_or_out_of_band, got %v", out.ReasonCounts)
	}
	if out := evalOne(setC24AndC4(true, "SCHG24M35PASSUSDT", -3.5, -1.0)); len(out.Signals) != 1 {
		t.Fatalf("Short chg_24h=-3.5%% exact must pass in BTC range, got %v", out.ReasonCounts)
	}
	if out := evalOne(setC24AndC4(true, "SCHG24M349FAILUSDT", -3.49, -1.0)); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMDormantOrOutOfBand] != 1 {
		t.Fatalf("Short chg_24h=-3.49%% must fail prm_dormant_or_out_of_band, got %v", out.ReasonCounts)
	}
	if out := evalOne(setC24AndC4(true, "SCHG24M220PASSUSDT", -22.0, -1.0)); len(out.Signals) != 1 {
		t.Fatalf("Short chg_24h=-22.0%% exact must pass, got %v", out.ReasonCounts)
	}
	if out := evalOne(setC24AndC4(true, "SCHG24M2201FAILUSDT", -22.01, -1.0)); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMDormantOrOutOfBand] != 1 {
		t.Fatalf("Short chg_24h=-22.01%% must fail prm_dormant_or_out_of_band, got %v", out.ReasonCounts)
	}
	if out := evalOne(setC24AndC4(true, "SCHG4P20PASSUSDT", -10.0, 2.0)); len(out.Signals) != 1 {
		t.Fatalf("Short chg_4h=+2.0%% exact must pass, got %v", out.ReasonCounts)
	}
	if out := evalOne(setC24AndC4(true, "SCHG4P201FAILUSDT", -10.0, 2.01)); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMDormantOrOutOfBand] != 1 {
		t.Fatalf("Short chg_4h=+2.01%% must fail prm_dormant_or_out_of_band, got %v", out.ReasonCounts)
	}

	// Close_1h[-1] < EMA20_1h[-1] or EMA20_1h[-1] <= EMA20_1h[-5] must fail G3!
	flatSlope := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("FLATEMA20FAILUSDT"))
	nFlat := len(flatSlope.Bars1h)
	for i := 0; i < nFlat; i++ {
		if i != nFlat-25 {
			flatSlope.Bars1h[i].Close = 110.0
			flatSlope.Bars1h[i].Open = 110.0
			flatSlope.Bars1h[i].High = 111.2
			flatSlope.Bars1h[i].Low = 108.8
			flatSlope.Klines1h[i].Close = 110.0
			flatSlope.Klines1h[i].Open = 110.0
			flatSlope.Klines1h[i].High = 111.2
			flatSlope.Klines1h[i].Low = 108.8
		}
	}
	flatSlope.High24h, flatSlope.Low24h, flatSlope.Range24hKnown = 112.0, 100.0, true
	// Make prior bars slightly higher so EMA20_1h[-1] <= EMA20_1h[-5] while Close_1h[-1]=110.0 >= EMA20_1h[-1]
	for i := nFlat - 24; i < nFlat-5; i++ {
		flatSlope.Bars1h[i].Close = 110.2
		flatSlope.Bars1h[i].High = 111.4
		flatSlope.Klines1h[i].Close = 110.2
		flatSlope.Klines1h[i].High = 111.4
	}
	if out := evalOne(flatSlope); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMDormantOrOutOfBand] != 1 {
		t.Fatalf("EMA20_1h[-1] <= EMA20_1h[-5] must fail prm_dormant_or_out_of_band, got %v", out.ReasonCounts)
	}
}

func TestPRM_GatesG4ToG7WatchTieringAndBoundaries(t *testing.T) {
	ev := NewPosRetestMomentumEvaluator()
	evalHour := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	// G4: All 4 BTC 4h regimes (up, range, downtrend_rebound, down) for Long & Short + BTC 1h Shock Breaker!
	for _, reg := range []string{TP1BTCRegimeUp, TP1BTCRegimeRange, TP1BTCRegimeDowntrendRebound, TP1BTCRegimeDown} {
		btcReg := buildAmpBTCFixture(evalHour, reg)
		st := evaluatePRMBTCMacroState([]RouteSymbolInput{btcReg}, evalHour)
		if !st.OK || st.Regime != reg {
			t.Fatalf("expected BTC regime %s, got %+v", reg, st)
		}

		// Both default Long (+10% 24h, +3.58% 4h) and default Short (-10% 24h, -4.05% 4h) pass across all 4 states!
		outBoth := ev.Evaluate(RouteEvalInput{
			EvalTime: evalHour,
			Symbols: []RouteSymbolInput{
				btcReg,
				buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("L_"+strings.ToUpper(reg)+"USDT")),
				buildPRMCandidateFixture(evalHour, defaultPRMShortSpec("S_"+strings.ToUpper(reg)+"USDT")),
			},
		})
		if !outBoth.Telemetry.ConservationOK || len(outBoth.Signals) != 2 {
			t.Fatalf("expected both Long and Short to fire in BTC regime %s, got signals=%+v reasons=%v",
				reg, outBoth.Signals, outBoth.ReasonCounts)
		}
	}

	// Exact G4 RS/RW boundaries across BTC up, downtrend_rebound, and down (building fresh slices per candidate!):
	btcUp := buildAmpBTCFixture(evalHour, TP1BTCRegimeUp)
	stUp := evaluatePRMBTCMacroState([]RouteSymbolInput{btcUp}, evalHour)
	btcReb := buildAmpBTCFixture(evalHour, TP1BTCRegimeDowntrendRebound)
	stReb := evaluatePRMBTCMacroState([]RouteSymbolInput{btcReb}, evalHour)
	btcDown := buildAmpBTCFixture(evalHour, TP1BTCRegimeDown)
	stDown := evaluatePRMBTCMacroState([]RouteSymbolInput{btcDown}, evalHour)

	makeFreshWithReturns := func(isShort bool, sym string, chg24Pct, chg4Pct float64) RouteSymbolInput {
		sp := defaultPRMLongSpec(sym)
		if isShort {
			sp = defaultPRMShortSpec(sym)
		}
		fx := buildPRMCandidateFixture(evalHour, sp)
		n := len(fx.Bars1h)
		if !isShort {
			fx.High24h, fx.Low24h, fx.Range24hKnown = fx.LastPrice*1.12, fx.LastPrice*0.98, true
		} else {
			fx.High24h, fx.Low24h, fx.Range24hKnown = fx.LastPrice*1.12, fx.LastPrice*0.98, true
		}
		c24 := fx.LastPrice / (1.0 + chg24Pct/100.0)
		c4 := fx.LastPrice / (1.0 + chg4Pct/100.0)
		fx.Bars1h[n-25].Close, fx.Bars1h[n-25].Open = c24, c24
		fx.Bars1h[n-25].High, fx.Bars1h[n-25].Low = c24+1, c24-1
		fx.Klines1h[n-25].Close, fx.Klines1h[n-25].Open = c24, c24
		fx.Klines1h[n-25].High, fx.Klines1h[n-25].Low = c24+1, c24-1
		fx.Bars1h[n-5].Close, fx.Bars1h[n-5].Open = c4, c4
		fx.Bars1h[n-5].High, fx.Bars1h[n-5].Low = c4+1, c4-1
		fx.Klines1h[n-5].Close, fx.Klines1h[n-5].Open = c4, c4
		fx.Klines1h[n-5].High, fx.Klines1h[n-5].Low = c4+1, c4-1
		return fx
	}

	baseL := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("BASELUSDT"))
	baseS := buildPRMCandidateFixture(evalHour, defaultPRMShortSpec("BASESUSDT"))

	// BTC up: Long requires rs24 >= +2.0; Short requires rs24 <= -8.0 && rs4 <= -2.0
	lUpPass := makeFreshWithReturns(false, "LUPRS2PASSUSDT", stUp.Chg24hPct+2.01, 2.0)
	lUpFail := makeFreshWithReturns(false, "LUPRS2FAILUSDT", stUp.Chg24hPct+1.99, 2.0)
	sUpPass := makeFreshWithReturns(true, "SUPRW8PASSUSDT", stUp.Chg24hPct-8.01, stUp.Chg4hPct-2.01)
	sUpFailRS24 := makeFreshWithReturns(true, "SUPRW8FAIL24USDT", stUp.Chg24hPct-7.99, stUp.Chg4hPct-2.50)
	sUpFailRS4 := makeFreshWithReturns(true, "SUPRW8FAIL4USDT", stUp.Chg24hPct-9.00, stUp.Chg4hPct-1.99)
	outG4Up := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{btcUp, lUpPass, lUpFail, sUpPass, sUpFailRS24, sUpFailRS4},
	})
	if !outG4Up.Telemetry.ConservationOK || len(outG4Up.Signals) != 2 ||
		outG4Up.ReasonCounts[ReasonPRMBTCMacroVeto] != 3 {
		t.Fatalf("G4 BTC up boundary mismatch: signals=%+v reasons=%v", outG4Up.Signals, outG4Up.ReasonCounts)
	}

	// BTC downtrend_rebound (btc_24h=+2.17%, btc_4h=+2.17%):
	//   - Long requires rs24 >= +5.0 && rs4 >= +1.0
	//   - Short requires rs24 <= -5.0 && rs4 <= -1.0 (use chg_24h=-6.0% <= -3.5% G3 floor so rs24=-8.17% <= -5.0%, testing rs4=-1.01 pass vs -0.99 fail!)
	lRebPass := makeFreshWithReturns(false, "LREBPASSUSDT", stReb.Chg24hPct+5.01, stReb.Chg4hPct+1.01)
	lRebFail24 := makeFreshWithReturns(false, "LREBFAIL24USDT", stReb.Chg24hPct+4.99, stReb.Chg4hPct+1.50)
	lRebFail4 := makeFreshWithReturns(false, "LREBFAIL4USDT", stReb.Chg24hPct+6.00, stReb.Chg4hPct+0.99)
	sRebPass := makeFreshWithReturns(true, "SREBPASSUSDT", -6.00, stReb.Chg4hPct-1.01)
	sRebFail4 := makeFreshWithReturns(true, "SREBFAIL4USDT", -6.00, stReb.Chg4hPct-0.99) // chg4 = +1.18% <= +2.0% G3 ceiling, rs4 = -0.99 > -1.0!
	outG4Reb := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{btcReb, lRebPass, lRebFail24, lRebFail4, sRebPass, sRebFail4},
	})
	if !outG4Reb.Telemetry.ConservationOK || len(outG4Reb.Signals) != 2 ||
		outG4Reb.ReasonCounts[ReasonPRMBTCMacroVeto] != 3 {
		t.Fatalf("G4 BTC downtrend_rebound boundary mismatch: signals=%+v reasons=%v", outG4Reb.Signals, outG4Reb.ReasonCounts)
	}

	// BTC down: Long requires rs24 >= +8.0 && rs4 >= +2.0; Short requires rs24 <= -2.0
	lDownPass := makeFreshWithReturns(false, "LDOWNPASSUSDT", stDown.Chg24hPct+8.01, stDown.Chg4hPct+2.01)
	lDownFail24 := makeFreshWithReturns(false, "LDOWNFAIL24USDT", stDown.Chg24hPct+7.99, stDown.Chg4hPct+2.50)
	sDownPass := makeFreshWithReturns(true, "SDOWNPASSUSDT", stDown.Chg24hPct-2.01, -2.0)
	sDownFail := makeFreshWithReturns(true, "SDOWNFAILUSDT", stDown.Chg24hPct-1.99, -2.0) // chg24 = -4.21% <= -3.5% (passes G3!), rs24 = -1.99 > -2.0 (fails G4!)
	outG4Down := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{btcDown, lDownPass, lDownFail24, sDownPass, sDownFail},
	})
	if !outG4Down.Telemetry.ConservationOK || len(outG4Down.Signals) != 2 ||
		outG4Down.ReasonCounts[ReasonPRMBTCMacroVeto] != 2 {
		t.Fatalf("G4 BTC down boundary mismatch: signals=%+v reasons=%v", outG4Down.Signals, outG4Down.ReasonCounts)
	}

	// BTC 1h Shock Breaker: -2.0% exact vetoes Long while keeping Short; +2.0% exact vetoes Short while keeping Long;
	// and -1.80 * btc_atr14_1h_pct vetoes Long even when |btc_chg_1h| < 2.0%!
	btcCrash20 := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange, -2.00)
	// Eliminate 1-ULP IEEE-754 division rounding (`curClose / 0.98` -> -1.9999999999999907%) so btc_chg_1h <= -2.00% exact:
	nBTC := len(btcCrash20.Bars1h)
	if ((btcCrash20.Bars1h[nBTC-1].Close-btcCrash20.Bars1h[nBTC-2].Close)/btcCrash20.Bars1h[nBTC-2].Close)*100.0 > -2.0 {
		btcCrash20.Bars1h[nBTC-2].Close = math.Nextafter(btcCrash20.Bars1h[nBTC-2].Close, math.Inf(1))
		btcCrash20.Klines1h[nBTC-2].Close = btcCrash20.Bars1h[nBTC-2].Close
	}
	outCrash := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{btcCrash20, baseL, baseS},
	})
	if len(outCrash.Signals) != 1 || outCrash.Signals[0].Direction != "short" ||
		outCrash.ReasonCounts[ReasonPRMBTCMacroVeto] != 1 {
		t.Fatalf("BTC -2.00%% 1h shock must veto Long and allow Short, got signals=%+v reasons=%v",
			outCrash.Signals, outCrash.ReasonCounts)
	}
	btcSpike20 := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange, +2.00)
	if ((btcSpike20.Bars1h[nBTC-1].Close-btcSpike20.Bars1h[nBTC-2].Close)/btcSpike20.Bars1h[nBTC-2].Close)*100.0 < 2.0 {
		btcSpike20.Bars1h[nBTC-2].Close = math.Nextafter(btcSpike20.Bars1h[nBTC-2].Close, 0)
		btcSpike20.Klines1h[nBTC-2].Close = btcSpike20.Bars1h[nBTC-2].Close
	}
	outSpike := ev.Evaluate(RouteEvalInput{
		EvalTime: evalHour,
		Symbols:  []RouteSymbolInput{btcSpike20, baseL, baseS},
	})
	if len(outSpike.Signals) != 1 || outSpike.Signals[0].Direction != "long" ||
		outSpike.ReasonCounts[ReasonPRMBTCMacroVeto] != 1 {
		t.Fatalf("BTC +2.00%% 1h shock must veto Short and allow Long, got signals=%+v reasons=%v",
			outSpike.Signals, outSpike.ReasonCounts)
	}
	btcCalm199 := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange, -1.95) // > -2.00% and > -1.80*1.30% (-2.34%)
	if out := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: []RouteSymbolInput{btcCalm199, baseL}}); len(out.Signals) != 1 {
		t.Fatalf("BTC -1.95%% 1h move (> -2.0%% and > -1.80*ATR) must allow Long, got %v", out.ReasonCounts)
	}
	// Shrink BTC 1h bar ranges so btc_atr14_1h_pct ~ 0.80% -> 1.80 * 0.80% = 1.44% < 1.60% < 2.00%!
	btcTightATRShock := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange, -1.60)
	for i := range btcTightATRShock.Bars1h {
		c := btcTightATRShock.Bars1h[i].Close
		btcTightATRShock.Bars1h[i].Open = c
		btcTightATRShock.Bars1h[i].High = c * 1.003
		btcTightATRShock.Bars1h[i].Low = c * 0.997
		btcTightATRShock.Klines1h[i].Open = c
		btcTightATRShock.Klines1h[i].High = c * 1.003
		btcTightATRShock.Klines1h[i].Low = c * 0.997
	}
	if out := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: []RouteSymbolInput{btcTightATRShock, baseL}}); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMBTCMacroVeto] != 1 {
		t.Fatalf("BTC -1.60%% 1h shock (<= -1.80 * btc_atr14_1h_pct) must veto Long, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	btcRange := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)
	evalRange := func(sym RouteSymbolInput) RouteEvalOutput {
		t.Helper()
		out := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: []RouteSymbolInput{btcRange, sym}})
		if !out.Telemetry.ConservationOK {
			t.Fatalf("conservation failed on %s: %+v", sym.Symbol, out.Telemetry)
		}
		return out
	}

	// G5: ls_div (+0.35 Long / -0.10 Short), oi_chg_4h (-0.015), funding_rate (< +0.0003 Long / > -0.0003 Short)
	lsLPass := defaultPRMLongSpec("LSL035PASSUSDT")
	lsLPass.GlobalLS, lsLPass.TopLSPos = 1.00, 1.35 // +0.35 exact
	if out := evalRange(buildPRMCandidateFixture(evalHour, lsLPass)); len(out.Signals) != 1 {
		t.Fatalf("Long ls_div=+0.35 exact must pass, got %v", out.ReasonCounts)
	}
	lsLFail := defaultPRMLongSpec("LSL0349FAILUSDT")
	lsLFail.GlobalLS, lsLFail.TopLSPos = 1.00, 1.349
	if out := evalRange(buildPRMCandidateFixture(evalHour, lsLFail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMPositioningNotAligned] != 1 {
		t.Fatalf("Long ls_div=+0.349 must fail prm_positioning_not_aligned, got %v", out.ReasonCounts)
	}

	lsSPass := defaultPRMShortSpec("LSS010PASSUSDT")
	lsSPass.GlobalLS, lsSPass.TopLSPos = 1.10, 1.00 // -0.10 exact
	if out := evalRange(buildPRMCandidateFixture(evalHour, lsSPass)); len(out.Signals) != 1 {
		t.Fatalf("Short ls_div=-0.10 exact must pass, got %v", out.ReasonCounts)
	}
	lsSFail := defaultPRMShortSpec("LSS0099FAILUSDT")
	lsSFail.GlobalLS, lsSFail.TopLSPos = 1.099, 1.00 // -0.099 > -0.10
	if out := evalRange(buildPRMCandidateFixture(evalHour, lsSFail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMPositioningNotAligned] != 1 {
		t.Fatalf("Short ls_div=-0.099 must fail prm_positioning_not_aligned, got %v", out.ReasonCounts)
	}

	oi4Pass := defaultPRMLongSpec("OI4M015PASSUSDT")
	oi4Pass.OIChg4h = -0.015
	oi4Pass.HasOIChg4hOverride = true
	if out := evalRange(buildPRMCandidateFixture(evalHour, oi4Pass)); len(out.Signals) != 1 {
		t.Fatalf("oi_chg_4h=-0.015 exact must pass, got %v", out.ReasonCounts)
	}
	oi4Fail := defaultPRMLongSpec("OI4M0151FAILUSDT")
	oi4Fail.OIChg4h = -0.0151
	oi4Fail.HasOIChg4hOverride = true
	if out := evalRange(buildPRMCandidateFixture(evalHour, oi4Fail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMPositioningNotAligned] != 1 {
		t.Fatalf("oi_chg_4h=-0.0151 must fail prm_positioning_not_aligned, got %v", out.ReasonCounts)
	}

	fundLPass := defaultPRMLongSpec("FUNDL299PASSUSDT")
	fundLPass.FundingRate = 0.000299
	fundLPass.HasFundingOverride = true
	if out := evalRange(buildPRMCandidateFixture(evalHour, fundLPass)); len(out.Signals) != 1 {
		t.Fatalf("Long funding=+0.000299 must pass, got %v", out.ReasonCounts)
	}
	fundLExactFail := defaultPRMLongSpec("FUNDLEQ300FAILUSDT")
	fundLExactFail.FundingRate = 0.0003 // strict < +0.0003!
	fundLExactFail.HasFundingOverride = true
	if out := evalRange(buildPRMCandidateFixture(evalHour, fundLExactFail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMPositioningNotAligned] != 1 {
		t.Fatalf("Long funding=+0.0003 exact must fail prm_positioning_not_aligned, got %v", out.ReasonCounts)
	}
	fundSExactFail := defaultPRMShortSpec("FUNDSEQM300FAILUSDT")
	fundSExactFail.FundingRate = -0.0003 // strict > -0.0003!
	fundSExactFail.HasFundingOverride = true
	if out := evalRange(buildPRMCandidateFixture(evalHour, fundSExactFail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMPositioningNotAligned] != 1 {
		t.Fatalf("Short funding=-0.0003 exact must fail prm_positioning_not_aligned, got %v", out.ReasonCounts)
	}

	// G6: |Close_1h[-1] - EMA20_1h[-1]| / ATR14_1h <= 2.40, RSI14_1h <= 73L / >= 27S, 3h pinbar unreclaimed vs reclaimed
	dist1hFail := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("DIST1H241FAILUSDT"))
	// Shrink trailing 14 1h bar TRs slightly while keeping vol_exp > 0.80 so |Close-EMA20|/ATR14 > 2.40!
	nD := len(dist1hFail.Bars1h)
	for i := 0; i < nD; i++ {
		mid := dist1hFail.Bars1h[i].Close
		dist1hFail.Bars1h[i].Open = mid
		dist1hFail.Bars1h[i].High = mid + 0.55
		dist1hFail.Bars1h[i].Low = mid - 0.55
		dist1hFail.Klines1h[i].Open = mid
		dist1hFail.Klines1h[i].High = mid + 0.55
		dist1hFail.Klines1h[i].Low = mid - 0.55
	}
	dist1hFail.High24h, dist1hFail.Low24h, dist1hFail.Range24hKnown = 112.0, 100.0, true
	if out := evalRange(dist1hFail); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMExhaustionVeto] != 1 {
		t.Fatalf("|Close-EMA20_1h|/ATR14_1h > 2.40 must fail prm_exhaustion_veto, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	rsiFail := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("RSI74FAILUSDT"))
	// Monotonic ramp across last 20 bars pushes Wilder RSI14_1h > 73.0 while keeping dist <= 2.40 ATR
	for k := 20; k >= 1; k-- {
		idx := len(rsiFail.Bars1h) - k
		p := 100.0 + float64(21-k)*0.50 // 100.5 .. 110.0
		rsiFail.Bars1h[idx].Open = p - 0.20
		rsiFail.Bars1h[idx].Close = p
		rsiFail.Bars1h[idx].High = p + 1.80
		rsiFail.Bars1h[idx].Low = p - 1.80
		rsiFail.Klines1h[idx].Open = p - 0.20
		rsiFail.Klines1h[idx].Close = p
		rsiFail.Klines1h[idx].High = p + 1.80
		rsiFail.Klines1h[idx].Low = p - 1.80
	}
	rsiFail.LastPrice = 110.0
	rsiFail.MarkPrice = 110.0
	if rsiVal, _ := computeWilderRSI14(rsiFail.Bars1h); rsiVal <= 73.0 {
		t.Fatalf("expected RSI > 73.0 in test fixture, got %.2f", rsiVal)
	}
	if out := evalRange(rsiFail); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMExhaustionVeto] != 1 {
		t.Fatalf("RSI14_1h > 73.0 must fail prm_exhaustion_veto, got %v", out.ReasonCounts)
	}

	pinFailSpec := defaultPRMLongSpec("PIN3HFAILUSDT")
	pinFailSpec.PlantPinbar3h = true
	if out := evalRange(buildPRMCandidateFixture(evalHour, pinFailSpec)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMExhaustionVeto] != 1 {
		t.Fatalf("unreclaimed 3h >=1.50*ATR pinbar must fail prm_exhaustion_veto, got %v", out.ReasonCounts)
	}
	pinReclaimedSpec := defaultPRMLongSpec("PIN3HRECLAIMEDPASSUSDT")
	pinReclaimedSpec.PlantPinbar3h = true
	pinReclaimedSpec.ReclaimPinbar3h = true
	if out := evalRange(buildPRMCandidateFixture(evalHour, pinReclaimedSpec)); len(out.Signals) != 1 {
		t.Fatalf("reclaimed 3h pinbar (Close_1h[-1] >= b.High) must pass, got %v", out.ReasonCounts)
	}

	// G7a (WATCH_CHASE_COOLDOWN -> prm_watch_1h_extended, emits NOTHING):
	//   - chg_1h = +3.0% exact passes; +3.05% fails prm_watch_1h_extended!
	//   - true_opp_wick_1h = 0.40 exact passes; 0.41 fails prm_watch_1h_extended!
	//   - red-body pullback 1h candle where (High - Close)/(High - Low) = 0.70 > 0.40,
	//     yet true body-exterior wick (High - max(Open,Close))/(High - Low) = 0.20 <= 0.40 MUST PASS (Design §3.1 #7)!
	chg1h30Pass := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("CHG1H30PASSUSDT"))
	n1 := len(chg1h30Pass.Bars1h)
	cPrev30 := chg1h30Pass.LastPrice / 1.030
	if ((chg1h30Pass.LastPrice-cPrev30)/cPrev30)*100.0 > 3.0 {
		cPrev30 = math.Nextafter(cPrev30, math.Inf(1))
	}
	chg1h30Pass.Bars1h[n1-2].Close = cPrev30
	chg1h30Pass.Klines1h[n1-2].Close = cPrev30
	if out := evalRange(chg1h30Pass); len(out.Signals) != 1 {
		t.Fatalf("chg_1h=+3.00%% exact must pass, got %v", out.ReasonCounts)
	}

	wick40ExactPass := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("WICK40PASSUSDT"))
	// Low=108.5, Open=109.5, Close=110.0, High=111.0 -> Range=2.5, true upper wick = 1.0/2.5 = 0.40 exact!
	wick40ExactPass.Bars1h[n1-1].Low = 108.5
	wick40ExactPass.Bars1h[n1-1].Open = 109.5
	wick40ExactPass.Bars1h[n1-1].Close = 110.0
	wick40ExactPass.Bars1h[n1-1].High = 111.0
	wick40ExactPass.Klines1h[n1-1].Low = 108.5
	wick40ExactPass.Klines1h[n1-1].Open = 109.5
	wick40ExactPass.Klines1h[n1-1].Close = 110.0
	wick40ExactPass.Klines1h[n1-1].High = 111.0
	if out := evalRange(wick40ExactPass); len(out.Signals) != 1 {
		t.Fatalf("true_opp_wick_1h=0.40 exact must pass, got %v", out.ReasonCounts)
	}
	chg1h305Fail := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("CHG1H305WATCHUSDT"))
	cPrev305 := chg1h305Fail.LastPrice / 1.0305
	chg1h305Fail.Bars1h[n1-2].Close = cPrev305
	chg1h305Fail.Klines1h[n1-2].Close = cPrev305
	if out := evalRange(chg1h305Fail); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMWatch1hExtended] != 1 {
		t.Fatalf("chg_1h=+3.05%% must land in WATCH_CHASE_COOLDOWN (prm_watch_1h_extended, 0 signals), got %v", out.ReasonCounts)
	}

	redPullback1h := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("REDPB1HTRUEWICKPASSUSDT"))
	// Open=111.2, Close=110.0 (chg_1h vs [-2]=111.2 -> -1.08%), High=111.6, Low=109.2 -> Range=2.4:
	// Naive (High-Close)/Range = 1.6/2.4 = 0.667 (>0.40!), TRUE (High-max(Open,Close))/Range = 0.4/2.4 = 0.167 <= 0.40!
	redPullback1h.Bars1h[n1-2].Close = 111.2
	redPullback1h.Klines1h[n1-2].Close = 111.2
	redPullback1h.Bars1h[n1-1].Open = 111.2
	redPullback1h.Bars1h[n1-1].Close = 110.0
	redPullback1h.Bars1h[n1-1].High = 111.6
	redPullback1h.Bars1h[n1-1].Low = 109.2
	redPullback1h.Klines1h[n1-1].Open = 111.2
	redPullback1h.Klines1h[n1-1].Close = 110.0
	redPullback1h.Klines1h[n1-1].High = 111.6
	redPullback1h.Klines1h[n1-1].Low = 109.2
	if out := evalRange(redPullback1h); len(out.Signals) != 1 {
		t.Fatalf("red pullback 1h candle with true_opp_wick=0.167 (naive 0.667) MUST PASS G7a, got %v", out.ReasonCounts)
	}

	wick41Fail := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("WICK41WATCHUSDT"))
	// Open=109.5, Close=110.0, Low=109.0, High=110.70 -> Range=1.70, true upper wick = 0.70/1.70 = 0.4118 > 0.40!
	wick41Fail.Bars1h[n1-1].Open = 109.5
	wick41Fail.Bars1h[n1-1].Close = 110.0
	wick41Fail.Bars1h[n1-1].Low = 109.0
	wick41Fail.Bars1h[n1-1].High = 110.70
	wick41Fail.Klines1h[n1-1].Open = 109.5
	wick41Fail.Klines1h[n1-1].Close = 110.0
	wick41Fail.Klines1h[n1-1].Low = 109.0
	wick41Fail.Klines1h[n1-1].High = 110.70
	if out := evalRange(wick41Fail); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMWatch1hExtended] != 1 {
		t.Fatalf("true_opp_wick_1h=0.4118 must land in prm_watch_1h_extended (0 signals), got %v", out.ReasonCounts)
	}

	// G7b (WATCH_FLOW_UNCONFIRMED -> prm_watch_flow_unconfirmed, emits NOTHING):
	//   - oi_chg_1h: -0.015 pass vs -0.0151 fail
	//   - taker_buy_ratio_1h: 0.47 pass vs 0.469 fail (Long); 0.53 pass vs 0.531 fail (Short)
	//   - net_flow_4h < 0 rescued by net_flow_1h > 0 with >= 10/12 buckets (pass) vs 9/12 buckets (route_flow_bucket_shortage) vs both <= 0 (prm_watch_flow_unconfirmed)!
	oi1Pass := defaultPRMLongSpec("OI1M015PASSUSDT")
	oi1Pass.OIChg1h = -0.015
	oi1Pass.HasOIChg1hOverride = true
	if out := evalRange(buildPRMCandidateFixture(evalHour, oi1Pass)); len(out.Signals) != 1 {
		t.Fatalf("oi_chg_1h=-0.015 exact must pass, got %v", out.ReasonCounts)
	}
	oi1Fail := defaultPRMLongSpec("OI1M0151WATCHUSDT")
	oi1Fail.OIChg1h = -0.0151
	oi1Fail.HasOIChg1hOverride = true
	if out := evalRange(buildPRMCandidateFixture(evalHour, oi1Fail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMWatchFlowUnconfirmed] != 1 {
		t.Fatalf("oi_chg_1h=-0.0151 must land in prm_watch_flow_unconfirmed, got %v", out.ReasonCounts)
	}

	tbrL47Pass := defaultPRMLongSpec("TBRL47PASSUSDT")
	tbrL47Pass.TakerBuyRatio1h = 0.47
	if out := evalRange(buildPRMCandidateFixture(evalHour, tbrL47Pass)); len(out.Signals) != 1 {
		t.Fatalf("Long TBR=0.47 exact must pass, got %v", out.ReasonCounts)
	}
	tbrL469Fail := defaultPRMLongSpec("TBRL469WATCHUSDT")
	tbrL469Fail.TakerBuyRatio1h = 0.469
	if out := evalRange(buildPRMCandidateFixture(evalHour, tbrL469Fail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMWatchFlowUnconfirmed] != 1 {
		t.Fatalf("Long TBR=0.469 must land in prm_watch_flow_unconfirmed, got %v", out.ReasonCounts)
	}

	tbrS53Pass := defaultPRMShortSpec("TBRS53PASSUSDT")
	tbrS53Pass.TakerBuyRatio1h = 0.53
	if out := evalRange(buildPRMCandidateFixture(evalHour, tbrS53Pass)); len(out.Signals) != 1 {
		t.Fatalf("Short TBR=0.53 exact must pass, got %v", out.ReasonCounts)
	}
	tbrS531Fail := defaultPRMShortSpec("TBRS531WATCHUSDT")
	tbrS531Fail.TakerBuyRatio1h = 0.531
	if out := evalRange(buildPRMCandidateFixture(evalHour, tbrS531Fail)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMWatchFlowUnconfirmed] != 1 {
		t.Fatalf("Short TBR=0.531 must land in prm_watch_flow_unconfirmed, got %v", out.ReasonCounts)
	}

	// 1h flow flip rescue: nf4h < 0 across 36+ buckets, but 10 positive buckets in [H-1h, H) -> PASS!
	make1hFlipFix := func(sym string, pos1hCount int, posVal float64) RouteSymbolInput {
		fx := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec(sym))
		var bkts []RouteFlowBucket
		// 30 negative buckets in [H-4h, H-1h): steps 13..42 -> 30 * (-10,000) = -300,000
		for step := 13; step <= 42; step++ {
			ts := evalHour.Add(-time.Duration(step) * 5 * time.Minute).Unix()
			v := -10_000.0
			bkts = append(bkts, RouteFlowBucket{Ts: ts, NetFlowQuote: &v})
		}
		// pos1hCount buckets in [H-1h, H): steps 1..pos1hCount (total 30 + pos1hCount >= 36 when pos1hCount >= 6)
		for step := 1; step <= pos1hCount; step++ {
			ts := evalHour.Add(-time.Duration(step) * 5 * time.Minute).Unix()
			v := posVal
			b := RouteFlowBucket{Ts: ts, NetFlowQuote: &v}
			if step == 1 {
				b.GlobalLSAccount = rf64p(1.00)
				b.TopLSPosition = rf64p(1.55)
			}
			bkts = append(bkts, b)
		}
		fx.FlowBuckets = bkts
		return fx
	}
	if out := evalRange(make1hFlipFix("NF1H10PASSUSDT", 10, +5_000.0)); len(out.Signals) != 1 {
		t.Fatalf("nf4h<0 rescued by nf1h>0 with 10/12 buckets must pass, got %v", out.ReasonCounts)
	}
	if out := evalRange(make1hFlipFix("NF1H9SHORTAGEUSDT", 9, +5_000.0)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonRouteFlowBucketShortage] != 1 {
		t.Fatalf("nf4h<0 with only 9/12 1h buckets must fail route_flow_bucket_shortage, got %v", out.ReasonCounts)
	}
	if out := evalRange(make1hFlipFix("NFBOTHNEGWATCHUSDT", 10, -5_000.0)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMWatchFlowUnconfirmed] != 1 {
		t.Fatalf("nf4h<0 and nf1h<0 must land in prm_watch_flow_unconfirmed, got %v", out.ReasonCounts)
	}
}

func TestPRM_GatesG8ToG11RetestScoreCooldownsTop8StopAnd24x4hRoomR(t *testing.T) {
	ev := NewPosRetestMomentumEvaluator()
	evalHour := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	btc := buildAmpBTCFixture(evalHour, TP1BTCRegimeRange)

	// 1. Direct mathematical verification of computePRMRetestScore (Long & Short):
	//    Long: lsDiv=+0.80 -> pos_skew=0.50 -> c1=1.0; chg24=+10.0, atrPct=2.0 -> denom=8.0 -> c2=1.25;
	//          nf4h=+100k, qv=10M -> ratio=0.01/0.005=2.0 -> c3=2.0; oi4h=+0.02 -> 1+1=2.0 -> c4=2.0
	//          RetestScore = 0.35*1.0 + 0.30*1.25 + 0.20*2.0 + 0.15*2.0 = 0.35 + 0.375 + 0.40 + 0.30 = 1.425!
	gotScoreL := computePRMRetestScore(false, 0.80, 10.0, 2.0, 100_000, 10_000_000, 0.02)
	if math.Abs(gotScoreL-1.425) > 1e-12 {
		t.Fatalf("Long RetestScore = %.12f, want 1.425", gotScoreL)
	}
	//    Short: lsDiv=-0.20 -> pos_skew = -(-0.20) + 0.30 = +0.50 -> c1=1.0; chg24=-10.0, atrPct=0.05 -> denom=max(0.2,0.4)=0.4 -> c2=clip(25,0,4)=4.0;
	//           nf4h=-500k, qv=10M -> ratio=0.05/0.005=10 -> c3=4.0; oi4h=-0.015 -> 1-0.75=0.25 -> c4=0.25
	//           RetestScore = 0.35*1.0 + 0.30*4.0 + 0.20*4.0 + 0.15*0.25 = 0.35 + 1.20 + 0.80 + 0.0375 = 2.3875!
	gotScoreS := computePRMRetestScore(true, -0.20, -10.0, 0.05, -500_000, 10_000_000, -0.015)
	if math.Abs(gotScoreS-2.3875) > 1e-12 {
		t.Fatalf("Short RetestScore = %.12f, want 2.3875", gotScoreS)
	}

	// 2. G8: 12h same-dir / 8h opp-dir hour-anchored cooldowns filtered BEFORE Top-8 budget!
	//    Create 2 high-score cooled longs (11h same-dir, 7h opp-dir) + 2 boundary-expired longs (12h same-dir, 8h opp-dir)
	//    + 8 more valid longs = 10 uncooled valid longs + 2 cooled longs:
	//    Cooled symbols MUST hit route_cooldown_active and NEVER consume any of the 8 Top-8 slots!
	cds := map[string]time.Time{
		P47CooldownKey("COOL11HSAMEUSDT", "long"): evalHour.Add(-11*time.Hour + 45*time.Second),
		P47CooldownKey("COOL7HOPPUSDT", "short"):  evalHour.Add(-7*time.Hour + 30*time.Second),
		P47CooldownKey("EXP12HSAMEUSDT", "long"):  evalHour.Add(-12*time.Hour + 50*time.Second),
		P47CooldownKey("EXP8HOPPUSDT", "short"):   evalHour.Add(-8*time.Hour + 40*time.Second),
	}
	var g8Syms []RouteSymbolInput
	g8Syms = append(g8Syms, btc)
	for _, coolSym := range []string{"COOL11HSAMEUSDT", "COOL7HOPPUSDT"} {
		sp := defaultPRMLongSpec(coolSym)
		sp.TopLSPos = 3.50 // huge score if not filtered before Top-8!
		g8Syms = append(g8Syms, buildPRMCandidateFixture(evalHour, sp))
	}
	for _, expSym := range []string{"EXP12HSAMEUSDT", "EXP8HOPPUSDT"} {
		sp := defaultPRMLongSpec(expSym)
		sp.TopLSPos = 2.80
		g8Syms = append(g8Syms, buildPRMCandidateFixture(evalHour, sp))
	}
	for i := 0; i < 8; i++ {
		sp := defaultPRMLongSpec(fmt.Sprintf("LRANK%02dUSDT", i))
		sp.TopLSPos = 1.40 + float64(i)*0.12 // LRANK00 & LRANK01 have lowest RetestScores!
		g8Syms = append(g8Syms, buildPRMCandidateFixture(evalHour, sp))
	}
	outG8 := ev.Evaluate(RouteEvalInput{
		EvalTime:  evalHour.Add(15 * time.Second),
		Cooldowns: cds,
		Symbols:   g8Syms,
	})
	if !outG8.Telemetry.ConservationOK || len(outG8.Signals) != 8 ||
		outG8.ReasonCounts[ReasonRouteCooldownActive] != 2 ||
		outG8.ReasonCounts[ReasonPRMPass1Top8Cap] != 2 {
		t.Fatalf("G8 cooldown + Top-8 cap mismatch: signals=%d reasons=%v", len(outG8.Signals), outG8.ReasonCounts)
	}
	for _, sig := range outG8.Signals {
		if sig.Symbol == "LRANK00USDT" || sig.Symbol == "LRANK01USDT" ||
			sig.Symbol == "COOL11HSAMEUSDT" || sig.Symbol == "COOL7HOPPUSDT" {
			t.Fatalf("unexpected symbol %s survived G8 cooldown + Top-8 ranking", sig.Symbol)
		}
	}
	if outG8.Telemetry.GlobalDataReadyPct != 100.0 || outG8.Telemetry.CoverageCompromised {
		t.Fatalf("G8 Top-8 cap must preserve 100%% readiness: %+v", outG8.Telemetry)
	}

	evalOne := func(sym RouteSymbolInput) RouteEvalOutput {
		t.Helper()
		out := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: []RouteSymbolInput{btc, sym}})
		if !out.Telemetry.ConservationOK {
			t.Fatalf("conservation failed on %s: %+v", sym.Symbol, out.Telemetry)
		}
		return out
	}

	// 3. G9: 15m bar count (< 20 -> prm_15m_kline_unavailable, == 20 -> pass),
	//    touch 0.60*ATR14_15m, retrace <= 0.55*Range_12h, reclaim/reject confirmation,
	//    and dist_15m_atr in (0.00, +1.25] Long / [-1.25, 0.00) Short!
	bars19 := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("BARS15M19FAILUSDT"))
	bars19.Bars15m = bars19.Bars15m[len(bars19.Bars15m)-19:]
	if out := evalOne(bars19); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMKline15mUnavailable] != 1 {
		t.Fatalf("19 closed 15m bars must fail prm_15m_kline_unavailable, got %v", out.ReasonCounts)
	}
	bars20 := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("BARS15M20PASSUSDT"))
	bars20.Bars15m = bars20.Bars15m[len(bars20.Bars15m)-20:]
	if out := evalOne(bars20); len(out.Signals) != 1 {
		t.Fatalf("20 contiguous closed 15m bars must pass, got %v", out.ReasonCounts)
	}

	// No touch of EMA20_15m + 0.60*ATR14_15m in 15m[-6..-1] -> prm_watch_retest_pending
	// Anchor 15m[-60..-7] at 108.60 so after 6 bars at ~109.95, EMA20_15m[-1] ~ 109.21 (ATR14_15m ~ 0.68 -> threshold ~ 109.62),
	// while 15m[-6..-1] stay at Low = 109.85 (> 109.62 AND < EntryRefPrice 110.0) and Close[-1] = 110.0 (dist ~ +1.16 <= 1.25)!
	noTouch := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("NOTOUCH15MWATCHUSDT"))
	m15 := len(noTouch.Bars15m)
	for j := 0; j < m15-6; j++ {
		t15 := noTouch.Bars15m[j].Time
		noTouch.Bars15m[j] = market.KlineBar{
			Time: t15, Open: 108.60, High: 108.95, Low: 108.25, Close: 108.60, Volume: 1000,
		}
	}
	for j := m15 - 6; j < m15; j++ {
		t15 := noTouch.Bars15m[j].Time
		noTouch.Bars15m[j] = market.KlineBar{
			Time: t15, Open: 109.90, High: 110.05, Low: 109.85, Close: 110.00, Volume: 1000,
		}
	}
	if out := evalOne(noTouch); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMWatchRetestPending] != 1 {
		t.Fatalf("6x15m never touching EMA20+0.60*ATR must land in prm_watch_retest_pending, got %v", out.ReasonCounts)
	}

	// Deep retrace > 0.55 * Range_12h -> prm_watch_retest_pending
	deepRetrace := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("DEEPRETRACEWATCHUSDT"))
	deepRetrace.Bars15m[m15-3].Low = 95.0 // hi6 - pb_low ~ 16 > 0.55 * Range_12h
	if out := evalOne(deepRetrace); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMWatchRetestPending] != 1 {
		t.Fatalf("retrace > 0.55*Range_12h must land in prm_watch_retest_pending, got %v", out.ReasonCounts)
	}

	// Unconfirmed 15m[-1] & 15m[-2]: both red candles even though Close_15m[-1] > EMA20_15m[-1] -> prm_watch_retest_pending
	bothRed15m := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("BOTHRED15MWATCHUSDT"))
	bothRed15m.Bars15m[m15-2].Open = bothRed15m.Bars15m[m15-2].Close + 0.20
	bothRed15m.Bars15m[m15-2].High = bothRed15m.Bars15m[m15-2].Open + 0.10
	bothRed15m.Bars15m[m15-1].Open = bothRed15m.Bars15m[m15-1].Close + 0.20
	bothRed15m.Bars15m[m15-1].High = bothRed15m.Bars15m[m15-1].Open + 0.10
	if out := evalOne(bothRed15m); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMWatchRetestPending] != 1 {
		t.Fatalf("two red 15m candles (neither c1 nor c2 directional body) must fail prm_watch_retest_pending, got %v", out.ReasonCounts)
	}

	// dist_15m_atr boundaries: Long 0.00 exact fails (strict > 0.00), +1.25 passes, > +1.25 fails!
	distZero := 0.0
	distZeroSpec := defaultPRMLongSpec("DIST15M0FAILUSDT")
	distZeroSpec.Dist15mOverride = &distZero
	distZeroFix := buildPRMCandidateFixture(evalHour, distZeroSpec)
	// Force Close_15m[-1] == EMA20_15m[-1]
	emaZ, _ := computeEMASeriesFull(distZeroFix.Bars15m, 20)
	// Adjusting Close_15m[-1] changes EMA20_15m[-1] slightly: EMA_new = (C - EMA_prev)*(2/21) + EMA_prev => C == EMA_new iff C == EMA_prev!
	distZeroFix.Bars15m[m15-1].Close = emaZ[m15-2]
	distZeroFix.Bars15m[m15-1].Open = emaZ[m15-2] - 0.10
	if out := evalOne(distZeroFix); len(out.Signals) != 0 || out.ReasonCounts[ReasonPRMWatchRetestPending] != 1 {
		t.Fatalf("dist_15m_atr == 0.00 exact must fail prm_watch_retest_pending, got %v", out.ReasonCounts)
	}

	distHigh := 1.45 // realizes dist15mATR > 1.25
	distHighSpec := defaultPRMLongSpec("DIST15M145FAILUSDT")
	distHighSpec.Dist15mOverride = &distHigh
	if out := evalOne(buildPRMCandidateFixture(evalHour, distHighSpec)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMWatchRetestPending] != 1 {
		t.Fatalf("dist_15m_atr > 1.25 must fail prm_watch_retest_pending, got %v", out.ReasonCounts)
	}

	// 4. G10: EntryRefPrice <= pb_low (Long) / >= pb_high (Short) -> route_invalid_stop_geometry;
	//    stop_pct < 0.015 or > 0.100 -> route_stop_width_exceeded!
	badEntry := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("BADENTRYGEOMUSDT"))
	pbLowExact := badEntry.Bars15m[m15-6].Low
	for _, b := range badEntry.Bars15m[m15-6:] {
		if b.Low < pbLowExact {
			pbLowExact = b.Low
		}
	}
	badEntry.LastPrice = pbLowExact // exact == pb_low MUST fail (requires strict > pb_low)
	badEntry.MarkPrice = badEntry.LastPrice
	if out := evalOne(badEntry); len(out.Signals) != 0 || out.ReasonCounts[ReasonRouteInvalidStopGeometry] != 1 {
		t.Fatalf("EntryRefPrice <= pb_low must fail route_invalid_stop_geometry, got signals=%+v reasons=%v", out.Signals, out.ReasonCounts)
	}
	badEntryShort := buildPRMCandidateFixture(evalHour, defaultPRMShortSpec("BADENTRYSHORTGEOMUSDT"))
	pbHighExact := badEntryShort.Bars15m[m15-6].High
	for _, b := range badEntryShort.Bars15m[m15-6:] {
		if b.High > pbHighExact {
			pbHighExact = b.High
		}
	}
	badEntryShort.LastPrice = pbHighExact // exact == pb_high MUST fail (requires strict < pb_high)
	badEntryShort.MarkPrice = badEntryShort.LastPrice
	if out := evalOne(badEntryShort); len(out.Signals) != 0 || out.ReasonCounts[ReasonRouteInvalidStopGeometry] != 1 {
		t.Fatalf("Short EntryRefPrice >= pb_high must fail route_invalid_stop_geometry, got signals=%+v reasons=%v", out.Signals, out.ReasonCounts)
	}

	// Narrow stop < 1.5%: set 1h ATR14 ~ 1.00 (1.20*1.00/110 = 1.09% < 1.50%) with consolidated closes
	// near 109.2..110.0 so G3/G6 (|Close-EMA20|/ATR <= 2.40, RSI <= 73) & G9 pass cleanly into G10!
	narrowStop := buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("NARROWSTOP011FAILUSDT"))
	nNS := len(narrowStop.Bars1h)
	for i := 0; i < nNS; i++ {
		hoursAgo := nNS - i
		var cl, op, hi, lo float64
		sp := 0.80
		if hoursAgo <= 14 {
			sp = 1.00
		}
		switch {
		case hoursAgo > 25:
			cl = 104.5
			if i%2 == 0 {
				cl = 104.3
			}
			op = cl
			hi, lo = cl+0.5*sp, cl-0.5*sp
		case hoursAgo == 25:
			cl, op = 105.0, 105.0 // chg_24h = +4.76% in [3.5%, 22.0%]
			hi, lo = 105.4, 104.6
		case hoursAgo == 10:
			cl, op = 109.0, 109.2
			hi, lo = 109.2, 108.2 // widens Range_12h to ~1.95 while TR = 1.00
		case hoursAgo == 5:
			cl, op = 109.6, 109.5 // chg_4h = +0.36% >= -2.0%
			hi, lo = 110.0, 109.0
		case hoursAgo == 4:
			cl, op = 109.5, 109.6
			hi, lo = 110.0, 109.0
		case hoursAgo == 3:
			cl, op = 109.7, 109.5
			hi, lo = 110.0, 109.0
		case hoursAgo == 2:
			cl, op = 109.8, 109.7
			hi, lo = 110.05, 109.05
		case hoursAgo == 1:
			op, cl = 109.8, 110.0
			hi, lo = 110.15, 109.15 // true_opp_wick_1h = 0.15 <= 0.40
		default:
			base := 108.8 + 0.6*float64(25-hoursAgo)/20.0
			if i%2 == 0 {
				cl, op = base-0.15, base+0.10
			} else {
				cl, op = base+0.15, base-0.10
			}
			hi, lo = base+0.5*sp, base-0.5*sp
		}
		narrowStop.Bars1h[i].Open, narrowStop.Bars1h[i].Close = op, cl
		narrowStop.Bars1h[i].High, narrowStop.Bars1h[i].Low = hi, lo
		narrowStop.Klines1h[i].Open, narrowStop.Klines1h[i].Close = op, cl
		narrowStop.Klines1h[i].High, narrowStop.Klines1h[i].Low = hi, lo
	}
	narrowStop.High24h, narrowStop.Low24h, narrowStop.Range24hKnown = 112.0, 100.0, true
	for j := range narrowStop.Bars15m {
		narrowStop.Bars15m[j].Open = 109.90
		narrowStop.Bars15m[j].Close = 109.90
		narrowStop.Bars15m[j].High = 110.00
		narrowStop.Bars15m[j].Low = 109.80
	}
	narrowStop.Bars15m[m15-1].Open = 109.88
	narrowStop.Bars15m[m15-1].Close = 110.00
	narrowStop.Bars15m[m15-1].High = 110.05
	narrowStop.Bars15m[m15-1].Low = 109.85
	if out := evalOne(narrowStop); len(out.Signals) != 0 || out.ReasonCounts[ReasonRouteStopWidthExceeded] != 1 {
		t.Fatalf("stop_pct < 1.5%% must fail route_stop_width_exceeded, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	// Wide stop > 10.0%: recent 1h TR = 10.0 -> 1.20 * 10.0 / 110.0 = 10.91% > 10.0% -> route_stop_width_exceeded!
	wideStop := buildPRMExactTRFixture(evalHour, "WIDESTOP109FAILUSDT", 8.0, 10.0)
	// Keep RSI & dist_1h_ema20_atr inside G6 while ATR14_1h = 10.0
	if out := evalOne(wideStop); len(out.Signals) != 0 || out.ReasonCounts[ReasonRouteStopWidthExceeded] != 1 {
		t.Fatalf("stop_pct > 10.0%% must fail route_stop_width_exceeded, got signals=%+v reasons=%v",
			out.Signals, out.ReasonCounts)
	}

	// 5. G11: 24x4h Macro 5-Bar Fractal RoomR >= 1.40 (VETO_NO_ROOM -> prm_insufficient_room_r):
	//    First read exact StopDistance from a clean signal (~2.88 on default Long):
	cleanRef := evalOne(buildPRMCandidateFixture(evalHour, defaultPRMLongSpec("REFSTOPUSDT")))
	if len(cleanRef.Signals) != 1 {
		t.Fatalf("expected REFSTOPUSDT to fire, got %v", cleanRef.ReasonCounts)
	}
	refSD := cleanRef.Signals[0].StopDistance

	// 5a. 4h opposing fractal at exact 1.40 * StopDistance -> PASSES!
	room140Spec := defaultPRMLongSpec("ROOM140PASSUSDT")
	room140Spec.OppFractal4hDist = 1.40*refSD + 1e-6
	outR140 := evalOne(buildPRMCandidateFixture(evalHour, room140Spec))
	if len(outR140.Signals) != 1 {
		t.Fatalf("24x4h RoomR == 1.40 must pass, got %v", outR140.ReasonCounts)
	}
	if rr, ok := extractSignalFeatureValue(outR140.Signals[0], "room_r"); !ok || math.Abs(rr-1.40) > 1e-3 {
		t.Fatalf("expected room_r ~ 1.40, got %v (ok=%v)", rr, ok)
	}

	// 5b. 4h opposing fractal at 1.39 * StopDistance (< 1.40) -> FAILS prm_insufficient_room_r (emits NOTHING)!
	room139Spec := defaultPRMLongSpec("ROOM139VETOUSDT")
	room139Spec.OppFractal4hDist = 1.39 * refSD
	if out := evalOne(buildPRMCandidateFixture(evalHour, room139Spec)); len(out.Signals) != 0 ||
		out.ReasonCounts[ReasonPRMInsufficientRoomR] != 1 {
		t.Fatalf("24x4h RoomR == 1.39 must fail prm_insufficient_room_r, got %v", out.ReasonCounts)
	}

	// 5c. Intra-pullback 1h fractal at 0.80R (hoursAgo == 3, unconfirmed on 4h!) MUST NOT self-veto when 24x4h is unobstructed!
	only1hPivotSpec := defaultPRMLongSpec("ONLY1HPIVOTPASSUSDT")
	only1hPivotSpec.OppFractal1hDist = 0.80 * refSD // < 1.40R on 1h, unbounded on 24x4h!
	out1hOnly := evalOne(buildPRMCandidateFixture(evalHour, only1hPivotSpec))
	if len(out1hOnly.Signals) != 1 {
		t.Fatalf("1h-only pullback high at 0.80R MUST NOT veto PRM1 when 24x4h has RoomR >= 1.40, got %v",
			out1hOnly.ReasonCounts)
	}
}

func TestPRM_GradeShadowSignal1mTP1StressFeesAndSixBucketZeroRegression(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	gradedAt := t0.Add(12*time.Hour + 15*time.Minute)

	prmSig := store.BucketShadowSignal{
		BucketID:      store.BucketIDPosRetestMomentum,
		RuleHash:      "6986ef9abd6c",
		Symbol:        "PRMTESTUSDT",
		Direction:     "long",
		EvalHourUnix:  t0.Unix(),
		EntryRefPrice: 100.0,
		StopDistance:  2.5, // stopPct = 2.5% -> SL = 97.5, TP1 = 100 + 1.25*2.5 = 103.125
		StopLoss:      97.5,
		TakeProfit:    103.125,
		TargetR:       1.25,
		ExitMode:      store.RouteExitModeP47TimeSL,
		TimeExitHours: 12.0,
	}

	// 1. Same-bar SL + TP1 ambiguity -> MUST resolve SL first (`stop_loss = -1.00R`)!
	barsSame := build1mBars(t0, 735, 100.0)
	barsSame[15].Low = 97.4   // touches SL = 97.5
	barsSame[15].High = 104.0 // also touches TP1 = 103.125 on same bar!
	gSame, okSame := GradeShadowSignal1m(prmSig, barsSame, 0.0015, 0.00095, 10, gradedAt)
	if !okSame || gSame.TakerExitReason != "stop_loss" || math.Abs(gSame.TakerGrossR-(-1.0)) > 1e-9 {
		t.Fatalf("same-bar SL+TP1 must resolve as stop_loss -1.00R, got ok=%v grade=%+v", okSame, gSame)
	}
	// stopPct = 0.025 -> taker fee = 0.0015/0.025 = 0.06R -> net = -1.06R; stress fee = 0.0025/0.025 = 0.10R -> stress = -1.10R!
	if math.Abs(gSame.TakerNetR-(-1.06)) > 1e-9 || gSame.TakerNetStressR == nil || math.Abs(*gSame.TakerNetStressR-(-1.10)) > 1e-9 {
		t.Fatalf("unexpected PRM1 stop_loss net/stress R: net=%.6f stress=%v", gSame.TakerNetR, gSame.TakerNetStressR)
	}

	// 2. 100% exit at TP1 = +1.25R (`tp1_hit`) across 08:00 UTC funding settlement + 10m Maker track @ 9.5 bps!
	barsTP1 := build1mBars(t0, 735, 100.0)
	barsTP1[500].High = 103.20 // hits TP1 = 103.125 at 08:20 UTC (after 08:00 funding boundary!)
	fundSnap := store.MarketSnapshot{
		CapturedAt:  t0.Add(7*time.Hour + 58*time.Minute),
		Symbol:      "PRMTESTUSDT",
		FundingRate: 0.00025, // +2.5 bps / 0.025 stopPct = +0.010R funding cost
	}
	gTP, okTP := GradeShadowSignal1m(prmSig, barsTP1, 0.0015, 0.00095, 10, gradedAt, fundSnap)
	if !okTP || gTP.TakerExitReason != "tp1_hit" || math.Abs(gTP.TakerGrossR-1.25) > 1e-9 {
		t.Fatalf("expected tp1_hit +1.25R gross, got ok=%v grade=%+v", okTP, gTP)
	}
	// Taker Net = 1.25 - 0.06 - 0.01 = +1.18R; Stress Net = 1.25 - 0.10 - 0.01 = +1.14R; Maker Net = 1.25 - (0.00095/0.025=0.038) - 0.01 = +1.202R!
	if math.Abs(gTP.FundingR-0.01) > 1e-9 ||
		math.Abs(gTP.TakerNetR-1.18) > 1e-9 ||
		gTP.TakerNetStressR == nil || math.Abs(*gTP.TakerNetStressR-1.14) > 1e-9 ||
		!gTP.MakerSimFilled || gTP.MakerNetR == nil || math.Abs(*gTP.MakerNetR-1.202) > 1e-9 {
		t.Fatalf("PRM1 TP1 fee/stress/maker/funding math mismatch: %+v", gTP)
	}

	// 3. 12.0h Time Exit when neither SL nor TP1 touched
	barsTime := build1mBars(t0, 735, 100.0)
	barsTime[719].Close = 101.25 // +0.50R at 12h close
	barsTime[719].High = 101.30
	gTime, okTime := GradeShadowSignal1m(prmSig, barsTime, 0.0015, 0.00095, 10, gradedAt)
	if !okTime || gTime.TakerExitReason != "time_exit" || math.Abs(gTime.TakerGrossR-0.50) > 1e-9 ||
		gTime.TakerNetStressR == nil || math.Abs(*gTime.TakerNetStressR-0.40) > 1e-9 {
		t.Fatalf("PRM1 12h time_exit mismatch: ok=%v grade=%+v", okTime, gTime)
	}

	// 4. ZERO REGRESSION PROOF on all 6 existing buckets (`p47_h1`, `p47_h5`, `b3_overhang_short`,
	//    `b5_oi_flush`, `tp1_aligned_continuation`, `amp_momentum`)!
	barsLegacy := build1mBars(t0, 975, 100.0)
	barsLegacy[50].High = 107.0  // > 1.25R & > 1.50R (StopDistance=4.0 -> 1.25R=105, 1.50R=106)
	barsLegacy[719].Close = 102.0 // +0.50R at 12h close
	barsLegacy[719].High = 102.1
	for _, bID := range []string{
		store.BucketIDP47H1,
		store.BucketIDP47H5,
		store.BucketIDB3OverhangShort,
		store.BucketIDB5OIFlush,
	} {
		gOld, okOld := GradeShadowSignal1m(store.BucketShadowSignal{
			BucketID:      bID,
			Symbol:        "SOLUSDT",
			Direction:     "long",
			EvalHourUnix:  t0.Unix(),
			EntryRefPrice: 100.0,
			StopDistance:  4.0,
			StopLoss:      96.0,
			TargetR:       0,
			TimeExitHours: 12.0,
		}, barsLegacy, 0.0015, 0.00095, 10, gradedAt)
		if !okOld || gOld.TakerExitReason != "time_exit" || math.Abs(gOld.TakerGrossR-0.50) > 1e-9 ||
			gOld.TakerNetStressR != nil || gOld.TakerGross12hR != nil || gOld.TakerNet12hR != nil {
			t.Fatalf("existing bucket %s regression: %+v", bID, gOld)
		}
	}
	gTP1Old, okTP1Old := GradeShadowSignal1m(store.BucketShadowSignal{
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
	}, barsLegacy, 0.0015, 0.00095, 10, gradedAt)
	if !okTP1Old || gTP1Old.TakerExitReason != "tp1_hit" || math.Abs(gTP1Old.TakerGrossR-1.25) > 1e-9 ||
		gTP1Old.TakerNetStressR != nil {
		t.Fatalf("tp1_aligned_continuation regression (TakerNetStressR must remain nil): %+v", gTP1Old)
	}
	gAmpOld, okAmpOld := GradeShadowSignal1m(store.BucketShadowSignal{
		BucketID:      store.BucketIDAmpMomentum,
		RuleHash:      "756f8e8940a9",
		Symbol:        "SOLUSDT",
		Direction:     "long",
		EvalHourUnix:  t0.Unix(),
		EntryRefPrice: 100.0,
		StopDistance:  4.0,
		StopLoss:      96.0,
		TakeProfit:    106.0,
		TargetR:       1.50,
		ExitMode:      store.RouteExitModeAmpLadderTrailV1,
		TimeExitHours: 16.0,
	}, barsLegacy, 0.0015, 0.00095, 10, t0.Add(16*time.Hour+15*time.Minute))
	if !okAmpOld || gAmpOld.TakerExitReason != "tp1_be_stop" || gAmpOld.TakerNetStressR == nil {
		t.Fatalf("amp_momentum ladder regression: %+v", gAmpOld)
	}
}

func TestRouter_PRMRetestScoreTieBreakCapsAndPostStopEscalation(t *testing.T) {
	evalHour := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	mkPRMSig := func(sym, dir string, retestScore float64) RouteSignal {
		s := makeTestSignal(store.BucketIDPosRetestMomentum, sym, dir, evalHour)
		s.ExitMode = store.RouteExitModeP47TimeSL
		s.TargetR = 1.25
		s.TimeExitHours = 12.0
		s.Features = []RouteFeatureKV{{Key: "retest_score", Value: retestScore}}
		return s
	}

	// 1. Max 1 open/hour across pos_retest_momentum, highest RetestScore wins; equal RetestScore tie-breaks by Symbol ASC!
	outHr := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled:       true,
		TraderID:                "trader-prm",
		EvalHour:                evalHour,
		MaxPositions:            2,
		MaxSameSideOpensPerHour: 1,
		BucketConfigs:           map[string]store.RouteBucketConfig{store.BucketIDPosRetestMomentum: {Mode: store.RouteModeLiveFull}},
		RawSignals: []RouteSignal{
			mkPRMSig("AAAUSDT", "long", 1.85),
			mkPRMSig("ZZZUSDT", "short", 2.75),
		},
	})
	if len(outHr.Selected) != 1 || outHr.Selected[0].Symbol != "ZZZUSDT" ||
		outHr.Counts[RouteDispositionCappedBucketHour] != 1 {
		t.Fatalf("expected ZZZUSDT (highest RetestScore) to win single hourly PRM slot, got %+v counts=%v",
			outHr.Selected, outHr.Counts)
	}

	outTie := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled:       true,
		TraderID:                "trader-prm",
		EvalHour:                evalHour,
		MaxPositions:            2,
		MaxSameSideOpensPerHour: 1,
		BucketConfigs:           map[string]store.RouteBucketConfig{store.BucketIDPosRetestMomentum: {Mode: store.RouteModeLiveFull}},
		RawSignals: []RouteSignal{
			mkPRMSig("ZZZUSDT", "short", 2.20),
			mkPRMSig("AAAUSDT", "short", 2.20),
		},
	})
	if len(outTie.Selected) != 1 || outTie.Selected[0].Symbol != "AAAUSDT" {
		t.Fatalf("expected equal RetestScore to tie-break by Symbol ASC (AAAUSDT), got %+v", outTie.Selected)
	}

	// 2. Daily caps: 3/day per leg and 4/day total across pos_retest_momentum + 1 probation slot cap
	dayStart := evalHour.Truncate(24 * time.Hour)
	probCfg := map[string]store.RouteBucketConfig{
		store.BucketIDPosRetestMomentum: {Mode: store.RouteModeLiveProbation},
	}
	outLeg := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled: true,
		TraderID:          "trader-prm",
		EvalHour:          evalHour,
		MaxPositions:      2,
		BucketConfigs:     probCfg,
		OpensToday: []RouteHourlyOpen{
			{Symbol: "P1USDT", Direction: "short", BucketID: store.BucketIDPosRetestMomentum, EvalHour: dayStart.Add(1 * time.Hour)},
			{Symbol: "P2USDT", Direction: "short", BucketID: store.BucketIDPosRetestMomentum, EvalHour: dayStart.Add(3 * time.Hour)},
			{Symbol: "P3USDT", Direction: "short", BucketID: store.BucketIDPosRetestMomentum, EvalHour: dayStart.Add(5 * time.Hour)},
		},
		RawSignals: []RouteSignal{
			mkPRMSig("P4SHORTUSDT", "short", 3.50), // 4th short -> blocked by 3/day leg cap!
			mkPRMSig("P4LONGUSDT", "long", 2.10),   // 1st long (4th family total) -> allowed!
		},
	})
	if len(outLeg.Selected) != 1 || outLeg.Selected[0].Symbol != "P4LONGUSDT" ||
		outLeg.Counts[RouteDispositionCappedBucketDay] != 1 {
		t.Fatalf("expected 4th short blocked at 3/day while 1st long allowed as 4th total, got %+v counts=%v",
			outLeg.Selected, outLeg.Counts)
	}

	outDay4 := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled: true,
		TraderID:          "trader-prm",
		EvalHour:          evalHour,
		MaxPositions:      2,
		BucketConfigs:     probCfg,
		OpensToday: []RouteHourlyOpen{
			{Symbol: "P1USDT", Direction: "short", BucketID: store.BucketIDPosRetestMomentum, EvalHour: dayStart.Add(1 * time.Hour)},
			{Symbol: "P2USDT", Direction: "short", BucketID: store.BucketIDPosRetestMomentum, EvalHour: dayStart.Add(3 * time.Hour)},
			{Symbol: "P3USDT", Direction: "long", BucketID: store.BucketIDPosRetestMomentum, EvalHour: dayStart.Add(5 * time.Hour)},
			{Symbol: "P4USDT", Direction: "long", BucketID: store.BucketIDPosRetestMomentum, EvalHour: dayStart.Add(7 * time.Hour)},
		},
		RawSignals: []RouteSignal{mkPRMSig("P5LONGUSDT", "long", 3.10)}, // 5th family total -> blocked at 4/day!
	})
	if len(outDay4.Selected) != 0 || outDay4.Counts[RouteDispositionCappedBucketDay] != 1 {
		t.Fatalf("expected 5th daily family open blocked at 4/day cap, got %+v", outDay4)
	}

	// 3. 6h post-stop cooldown & 24h double-stop (within 36h) escalation
	outStop6h := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled: true,
		TraderID:          "trader-prm",
		EvalHour:          evalHour,
		MaxPositions:      2,
		BucketConfigs:     probCfg,
		PostStopCooldowns: map[string]time.Time{P47CooldownKey("STOP5HUSDT", "long"): evalHour.Add(-5 * time.Hour)},
		RawSignals:        []RouteSignal{mkPRMSig("STOP5HUSDT", "long", 2.50)},
	})
	if len(outStop6h.Selected) != 0 || outStop6h.Counts[RouteDispositionBlockedPostStopCooldown] != 1 {
		t.Fatalf("expected 6h post-stop cooldown to block at +5h, got %+v", outStop6h)
	}
	outStop24h := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled: true,
		TraderID:          "trader-prm",
		EvalHour:          evalHour,
		MaxPositions:      2,
		BucketConfigs:     probCfg,
		RecentSymbolStops: map[string][]time.Time{
			"STOP2XUSDT": {evalHour.Add(-28 * time.Hour), evalHour.Add(-14 * time.Hour)},
		},
		RawSignals: []RouteSignal{mkPRMSig("STOP2XUSDT", "long", 2.50)},
	})
	if len(outStop24h.Selected) != 0 || outStop24h.Counts[RouteDispositionBlockedPostStopCooldown] != 1 {
		t.Fatalf("expected 24h escalated post-stop cooldown (2 stops in 36h) to block at +14h, got %+v", outStop24h)
	}
}

func TestBucketShadowService_PRMDualLockFunnelSmokeConservationTop8AndSQLiteGrading(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "prm_shadow_e2e.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	md := st.MarketData()
	h0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	btcFix := buildAmpBTCFixture(h0, TP1BTCRegimeRange)
	btcFix.SnapshotAt = h0.Add(-20 * time.Second)
	ethFix := buildPRMCandidateFixture(h0, defaultPRMLongSpec("ETHUSDT"))

	// Funnel smoke universe exercising G0..G11 + 9 Pass-1 Longs (testing Top-8 15m fetch budget) + 1 Short!
	fixtures := map[string]RouteSymbolInput{
		"BTCUSDT": btcFix,
		"ETHUSDT": ethFix,
	}

	// G0 low volume (avoid underscores in test symbol keys because market.Normalize strips '_')
	lowVol := buildPRMCandidateFixture(h0, defaultPRMLongSpec("FLOWVOLUSDT"))
	lowVol.QuoteVolume24h = 4_000_000
	fixtures["FLOWVOLUSDT"] = lowVol

	// G0 low turnover
	lowTurnSpec := defaultPRMLongSpec("FLOWTURNUSDT")
	lowTurnSpec.QuoteVolume24h = 12_000_000
	lowTurnSpec.OIValueUSD = 20_000_000 // 0.60 < 0.75
	fixtures["FLOWTURNUSDT"] = buildPRMCandidateFixture(h0, lowTurnSpec)

	// G2 basis dislocation
	badBasisSpec := defaultPRMLongSpec("FBADBASISUSDT")
	badBasisSpec.MarkBasis = 0.0048
	fixtures["FBADBASISUSDT"] = buildPRMCandidateFixture(h0, badBasisSpec)

	// G3 dormant / out of band
	dormant := buildPRMCandidateFixture(h0, defaultPRMLongSpec("FDORMANTUSDT"))
	for i := range dormant.Bars1h {
		dormant.Bars1h[i].Open, dormant.Bars1h[i].Close = 100.0, 100.0
		dormant.Bars1h[i].High, dormant.Bars1h[i].Low = 101.0, 99.0
		dormant.Klines1h[i].Open, dormant.Klines1h[i].Close = 100.0, 100.0
		dormant.Klines1h[i].High, dormant.Klines1h[i].Low = 101.0, 99.0
	}
	dormant.LastPrice, dormant.MarkPrice, dormant.PriceChange24hPct = 100.0, 100.0, 0.0
	fixtures["FDORMANTUSDT"] = dormant

	// G5 positioning not aligned
	unalignedSpec := defaultPRMLongSpec("FPOSUNALIGNEDUSDT")
	unalignedSpec.TopLSPos = 1.10 // ls_div = +0.10 < +0.35
	fixtures["FPOSUNALIGNEDUSDT"] = buildPRMCandidateFixture(h0, unalignedSpec)

	// G6 exhaustion pinbar veto
	pinSpec := defaultPRMLongSpec("FPINEXHAUSTUSDT")
	pinSpec.PlantPinbar3h = true
	fixtures["FPINEXHAUSTUSDT"] = buildPRMCandidateFixture(h0, pinSpec)

	// G7a WATCH_CHASE_COOLDOWN (emits nothing)
	watch1h := buildPRMCandidateFixture(h0, defaultPRMLongSpec("FWATCH1HEXTUSDT"))
	n1 := len(watch1h.Bars1h)
	watch1h.Bars1h[n1-2].Close = watch1h.LastPrice / 1.040 // +4.0% > +3.0%
	watch1h.Klines1h[n1-2].Close = watch1h.Bars1h[n1-2].Close
	fixtures["FWATCH1HEXTUSDT"] = watch1h

	// G7b WATCH_FLOW_UNCONFIRMED (emits nothing)
	watchFlowSpec := defaultPRMLongSpec("FWATCHFLOWUSDT")
	watchFlowSpec.TakerBuyRatio1h = 0.42 // < 0.47
	fixtures["FWATCHFLOWUSDT"] = buildPRMCandidateFixture(h0, watchFlowSpec)

	// 9 Pass-1 Long survivors (PRML00..PRML08):
	//   - PRML00 has lowest RetestScore -> capped at G8 (prm_pass1_top8_cap, NO 15m fetch!)
	//   - PRML01 enters Pass-2 but fails G9 15m retest (WATCH_RETEST_PENDING -> prm_watch_retest_pending, emits nothing!)
	//   - PRML02 enters Pass-2, passes G9/G10, fails G11 24x4h RoomR (VETO_NO_ROOM -> prm_insufficient_room_r, emits nothing!)
	//   - PRML03..PRML08 (6 Longs) pass G0..G11 -> ARMED_EXECUTABLE!
	for i := 0; i < 9; i++ {
		sym := fmt.Sprintf("PRML%02dUSDT", i)
		sp := defaultPRMLongSpec(sym)
		sp.TopLSPos = 1.40 + float64(i)*0.15
		if i == 1 {
			dHigh := 1.50 // dist_15m_atr > +1.25 -> fails G9 prm_watch_retest_pending
			sp.Dist15mOverride = &dHigh
		}
		if i == 2 {
			sp.OppFractal4hDist = 2.0 // < 1.40 * 2.88 (~4.03) -> fails G11 prm_insufficient_room_r
		}
		fixtures[sym] = buildPRMCandidateFixture(h0, sp)
	}

	// 1 clean Short survivor -> ARMED_EXECUTABLE!
	fixtures["PRMS01USDT"] = buildPRMCandidateFixture(h0, defaultPRMShortSpec("PRMS01USDT"))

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

	// Part 1: Dual-Lock Inertness Checks (4 configurations where pos_retest_momentum MUST NOT run!)
	for idx, inertCfg := range []BucketShadowConfig{
		{},
		{Enabled: false, EnabledBuckets: ParseEnabledShadowBuckets(store.BucketIDPosRetestMomentum)},
		{Enabled: true, EnabledBuckets: ParseEnabledShadowBuckets("")},
		{Enabled: true, EnabledBuckets: ParseEnabledShadowBuckets(store.BucketIDB3OverhangShort)},
	} {
		svcInert := NewBucketShadowService(st, board, mkHooks(inertCfg))
		rep, err := svcInert.EvaluateHourOnce(h0.Add(25 * time.Second))
		if err != nil {
			t.Fatalf("inert case %d error: %v", idx, err)
		}
		if _, ran := rep.BucketTelemetry[store.BucketIDPosRetestMomentum]; ran {
			t.Fatalf("inert case %d MUST NOT evaluate pos_retest_momentum", idx)
		}
	}
	if atomic.LoadInt32(&calls4h) != 0 || atomic.LoadInt32(&calls15m) != 0 {
		t.Fatalf("expected 0 4h/15m calls while pos_retest_momentum/amp/tp1 disabled, got 4h=%d 15m=%d", calls4h, calls15m)
	}
	_ = st.SetSystemConfig(BucketShadowStateSystemConfigKey, "")

	// Part 2: Enable dual lock for pos_retest_momentum -> verify funnel conservation, Top-8+1 15m fetch cap, SQLite, JSONL & 12h grading!
	jsonlPath := filepath.Join(t.TempDir(), "prm_shadow.jsonl")
	var seen1mLimit int32
	activeCfg := mkHooks(BucketShadowConfig{
		Enabled:        true,
		EnabledBuckets: ParseEnabledShadowBuckets(store.BucketIDPosRetestMomentum),
		LogFilePath:    jsonlPath,
	})
	activeCfg.Fetch1mKlines = func(symbol string, startMs, endMs int64, limit int) ([]market.Kline, error) {
		atomic.StoreInt32(&seen1mLimit, int32(limit))
		norm := market.Normalize(symbol)
		f := fixtures[norm]
		bars := build1mBars(h0, 735, f.LastPrice)
		// Reach TP1 (+1.25R) at bar 180!
		if norm == "PRMS01USDT" {
			for i := 180; i < len(bars); i++ {
				p := f.LastPrice - 5.0
				bars[i].Open, bars[i].Close = p, p
				bars[i].High, bars[i].Low = p+0.1, p-0.1
			}
		} else {
			for i := 180; i < len(bars); i++ {
				p := f.LastPrice + 5.0
				bars[i].Open, bars[i].Close = p, p
				bars[i].High, bars[i].Low = p+0.1, p-0.1
			}
		}
		return bars, nil
	}

	svc := NewBucketShadowService(st, board, activeCfg)
	rep0, err := svc.EvaluateHourOnce(h0.Add(25 * time.Second))
	if err != nil {
		t.Fatalf("EvaluateHourOnce: %v", err)
	}
	tel0 := rep0.BucketTelemetry[store.BucketIDPosRetestMomentum]
	// Total symbols in SQLite universe with QV >= 10M loaded by LoadRouteUniverseData:
	// Note LoadRouteUniverseData loads ALL snapshots at latest batch (20 symbols total: BTC, ETH, 8 funnel rejects, 9 longs, 1 short)!
	if !tel0.ConservationOK || tel0.UniverseTotal != len(fixtures) {
		t.Fatalf("funnel smoke conservation mismatch: universe=%d (want %d) tel=%+v",
			tel0.UniverseTotal, len(fixtures), tel0)
	}
	// Expected saved ARMED_EXECUTABLE signals: 6 Longs (PRML03..PRML08) + 1 Short (PRMS01) = 7!
	if rep0.SignalsSaved != 7 || tel0.TriggeredLongN != 6 || tel0.TriggeredShortN != 1 {
		t.Fatalf("expected 7 ARMED_EXECUTABLE signals (6L + 1S), got saved=%d tel=%+v reasons=%v",
			rep0.SignalsSaved, tel0, tel0.ReasonCounts)
	}
	// Verify every non-executing tier / funnel reason bucket landed with exact count 1 (and excluded=2):
	wantReasonCounts := map[string]int{
		ReasonRouteExcludedCoin:        2, // BTCUSDT, ETHUSDT
		ReasonRouteLowQuoteVolume:      1, // F_LOWVOLUSDT
		ReasonPRMLowTurnover:           1, // F_LOWTURNUSDT
		ReasonPRMBasisDislocation:      1, // F_BADBASISUSDT
		ReasonPRMDormantOrOutOfBand:    1, // F_DORMANTUSDT
		ReasonPRMPositioningNotAligned: 1, // F_POSUNALIGNEDUSDT
		ReasonPRMExhaustionVeto:        1, // F_PINEXHAUSTUSDT
		ReasonPRMWatch1hExtended:       1, // F_WATCH1HEXTUSDT (WATCH_CHASE_COOLDOWN)
		ReasonPRMWatchFlowUnconfirmed:  1, // F_WATCHFLOWUSDT (WATCH_FLOW_UNCONFIRMED)
		ReasonPRMPass1Top8Cap:          1, // PRML00USDT (9th long capped)
		ReasonPRMWatchRetestPending:    1, // PRML01USDT (WATCH_RETEST_PENDING)
		ReasonPRMInsufficientRoomR:     1, // PRML02USDT (VETO_NO_ROOM)
	}
	for code, wantCnt := range wantReasonCounts {
		if tel0.ReasonCounts[code] != wantCnt {
			t.Fatalf("funnel reason %s count=%d, want %d (all=%v)", code, tel0.ReasonCounts[code], wantCnt, tel0.ReasonCounts)
		}
	}

	// Verify 15m fetch budget: Top-8 Longs (PRML01..PRML08) + 1 Short (PRMS01) = 9 fetches; PRML00 & non-survivors = 0!
	if atomic.LoadInt32(&calls15m) != 9 {
		t.Fatalf("expected exact 9 15m fetches (8 Long + 1 Short), got %d (syms=%v)", calls15m, fetched15mSyms)
	}
	for _, forbidden := range []string{"BTCUSDT", "ETHUSDT", "PRML00USDT", "FWATCH1HEXTUSDT", "FWATCHFLOWUSDT"} {
		if fetched15mSyms[forbidden] > 0 {
			t.Fatalf("15m klines MUST NOT be fetched for %s", forbidden)
		}
	}

	// Verify 12h maturity gate: at +12h05m (< 12h12m), 0 signals grade; at +12h15m, all 7 grade with limit=745!
	gradedEarly, err := svc.GradePendingOnce(h0.Add(12*time.Hour + 5*time.Minute))
	if err != nil || gradedEarly != 0 {
		t.Fatalf("12h signals must NOT grade before +12h12m: graded=%d err=%v", gradedEarly, err)
	}
	graded12h, err := svc.GradePendingOnce(h0.Add(12*time.Hour + 15*time.Minute))
	if err != nil || graded12h != 7 {
		t.Fatalf("expected all 7 signals graded at +12h15m, got graded=%d err=%v", graded12h, err)
	}
	if gotLim := atomic.LoadInt32(&seen1mLimit); gotLim != DefaultShadow1mKlineLimit {
		t.Fatalf("expected 1m fetch limit %d for 12h horizon, got %d", DefaultShadow1mKlineLimit, gotLim)
	}

	rows, err := st.BucketShadow().ListSignalsByBucket(store.BucketIDPosRetestMomentum, 20)
	if err != nil || len(rows) != 7 {
		t.Fatalf("ListSignalsByBucket: len=%d err=%v", len(rows), err)
	}
	for _, r := range rows {
		if r.Status != store.BucketShadowStatusGraded || r.RuleHash != "6986ef9abd6c" ||
			r.ExitMode != store.RouteExitModeP47TimeSL || r.TimeExitHours != 12.0 ||
			r.MakerEntryConfigured ||
			r.TakerExitReason != "tp1_hit" || r.TakerGrossR == nil || math.Abs(*r.TakerGrossR-1.25) > 1e-9 ||
			r.TakerNetR == nil || r.TakerNetStressR == nil || *r.TakerNetStressR >= *r.TakerNetR {
			t.Fatalf("unexpected graded PRM1 SQLite row: %+v", r)
		}
		var storedFeats []RouteFeatureKV
		if uErr := json.Unmarshal([]byte(r.FeaturesJSON), &storedFeats); uErr != nil || len(storedFeats) != 19 {
			t.Fatalf("unexpected stored features_json on %s: len=%d err=%v", r.Symbol, len(storedFeats), uErr)
		}
	}

	rawLog, err := os.ReadFile(jsonlPath)
	if err != nil || !strings.Contains(string(rawLog), `"bucket_hourly_telemetry"`) ||
		!strings.Contains(string(rawLog), `"bucket_shadow_signal"`) ||
		!strings.Contains(string(rawLog), `"bucket_shadow_graded"`) {
		t.Fatalf("expected JSONL log envelopes for telemetry, signal, and graded: err=%v", err)
	}
}
