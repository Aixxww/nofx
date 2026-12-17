package kernel

import (
	"context"
	"encoding/json"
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

// buildTP1BTCFixture constructs a deterministic BTCUSDT RouteSymbolInput whose
// closed 4h EMA20/EMA50 and closed 1h 4h/24h/7d returns realize the requested
// frozen BTC regime ("up" | "range" | "down" | "downtrend_rebound").
func buildTP1BTCFixture(evalHour time.Time, regime string) RouteSymbolInput {
	h := evalHour.UTC().Truncate(time.Hour)
	snapAt := h.Add(-30 * time.Second)
	const (
		hourMs     int64 = 3600 * 1000
		fourHourMs int64 = 4 * hourMs
	)
	latest4hOpen := h.Truncate(4 * time.Hour).Add(-4 * time.Hour)

	// Build 60 strictly closed 4h bars ending at latest4hOpen + 4h <= h.
	bars4h := make([]market.KlineBar, 0, 60)
	for i := 59; i >= 0; i-- {
		ot := latest4hOpen.Add(-time.Duration(i) * 4 * time.Hour).UnixMilli()
		var c float64
		switch regime {
		case TP1BTCRegimeUp:
			// Steady uptrend 40000 -> 51800: EMA20_4h > EMA50_4h and Close >= EMA20_4h
			c = 40000.0 + float64(59-i)*200.0
		case TP1BTCRegimeRange:
			// Uptrend 40000 -> 50000 so EMA20_4h > EMA50_4h, with a mild dip at tail
			// below EMA20_4h (Close < EMA20_4h while EMA20_4h >= EMA50_4h) -> "range"
			c = 40000.0 + float64(59-i)*180.0
			if i == 0 {
				c -= 1800.0
			}
		case TP1BTCRegimeDown, TP1BTCRegimeDowntrendRebound:
			// Steady downtrend 56000 -> 44200: EMA20_4h < EMA50_4h and EMA20_4h falling
			c = 56000.0 - float64(59-i)*200.0
		}
		bars4h = append(bars4h, market.KlineBar{
			Time: ot, Open: c, High: c + 150, Low: c - 150, Close: c, Volume: 5000,
		})
	}

	// Build 175 strictly closed 1h bars ending at [h-1h, h) to control exact
	// BTC现价 (last closed 1h Close), 4h return, 24h return, and 7d (168h) return.
	bars1h := make([]market.KlineBar, 0, 175)
	var curClose, close4hAgo, close24hAgo, close168hAgo float64
	switch regime {
	case TP1BTCRegimeUp:
		close168hAgo = 47000.0
		close24hAgo = 50500.0
		close4hAgo = 51400.0
		curClose = 52000.0 // > EMA20_4h
	case TP1BTCRegimeRange:
		close168hAgo = 47000.0
		close24hAgo = 49200.0
		close4hAgo = 49000.0
		curClose = 48500.0 // < EMA20_4h (~49100), while EMA20_4h > EMA50_4h (~46400)
	case TP1BTCRegimeDown:
		close168hAgo = 50000.0
		close24hAgo = 45000.0
		close4hAgo = 44500.0
		curClose = 44000.0 // < EMA20_4h (~46100), 7d = -12%, 4h = -1.12%
	case TP1BTCRegimeDowntrendRebound:
		// EMA20_4h (~46100) < EMA50_4h (~49100) and 7d < 0 (-5.8%),
		// while curClose (47000) > EMA20_4h AND 4h return (+2.17%) > 0!
		close168hAgo = 49900.0 // 7d = (47000/49900 - 1) = -5.81% < 0
		close24hAgo = 46000.0  // BTC chg_24h = +2.1739%
		close4hAgo = 46000.0   // BTC chg_4h  = +2.1739% > 0
		curClose = 47000.0
	}

	for k := 175; k >= 1; k-- {
		ot := h.Add(-time.Duration(k) * time.Hour).UnixMilli()
		c := curClose
		switch k {
		case 1:
			c = curClose
		case 5:
			c = close4hAgo
		case 25:
			c = close24hAgo
		case 169:
			c = close168hAgo
		default:
			if k > 25 {
				c = close168hAgo
			} else if k > 5 {
				c = close24hAgo
			} else {
				c = close4hAgo
			}
		}
		bars1h = append(bars1h, market.KlineBar{
			Time: ot, Open: c, High: c + 80, Low: c - 80, Close: c, Volume: 1200,
		})
	}

	oiVal := 5_000_000_000.0
	oiBase := oiVal / curClose
	klines1h := make([]market.Kline, len(bars1h))
	for i, b := range bars1h {
		klines1h[i] = market.Kline{
			OpenTime:            b.Time,
			Open:                b.Open,
			High:                b.High,
			Low:                 b.Low,
			Close:               b.Close,
			Volume:              b.Volume,
			QuoteVolume:         100_000_000,
			TakerBuyQuoteVolume: 50_000_000, // 0.50 neutral so BTCUSDT is 100% data-ready without firing alt rules
		}
	}
	return RouteSymbolInput{
		Symbol:               "BTCUSDT",
		SnapshotAt:           snapAt,
		LastPrice:            curClose,
		MarkPrice:            curClose,
		PriceChange24hPct:    (curClose/close24hAgo - 1.0) * 100.0,
		QuoteVolume24h:       12_000_000_000,
		FundingRate:          0.0001,
		FundingKnown:         true,
		OpenInterestBase:     &oiBase,
		OpenInterestValueUSD: &oiVal,
		HistorySnapshots: []RouteSnapshotPoint{
			{
				CapturedAt:       h.Add(-4 * time.Hour),
				LastPrice:        close4hAgo,
				MarkPrice:        close4hAgo,
				OpenInterestBase: &oiBase,
			},
		},
		Bars4h:   bars4h,
		Bars1h:   bars1h,
		Klines1h: klines1h,
	}
}

type tp1CandidateSpec struct {
	Symbol        string
	IsShort       bool
	EntryPrice    float64
	MarkPrice     float64
	Chg24hPct     float64
	Chg4hPct      float64
	Chg1hPct      float64
	TakerBuyRatio float64
	OIDelta4h     float64
	FundingRate   float64
	Dist15mATR    float64
	TargetRSI1h   float64 // <=0 uses clean natural RSI from path (~58 long / ~42 short)
	FractalLow    float64 // protective 1h 5-bar fractal low (< EntryPrice) for long
	OppFractalHi  float64 // opposing 1h 5-bar fractal high (>= EntryPrice) for long (0 = unbounded)
	FractalHigh   float64 // protective 1h 5-bar fractal high (> EntryPrice) for short
	OppFractalLo  float64 // opposing 1h 5-bar fractal low (<= EntryPrice) for short (0 = unbounded)
	TR1h          float64 // 1h bar range -> controls ATR14(1h)
}

func buildTP1CandidateFixture(evalHour time.Time, spec tp1CandidateSpec) RouteSymbolInput {
	h := evalHour.UTC().Truncate(time.Hour)
	snapAt := h.Add(-20 * time.Second)
	p := spec.EntryPrice
	if p <= 0 {
		p = 100.0
	}
	mark := spec.MarkPrice
	if mark <= 0 {
		mark = p
	}
	tr1h := spec.TR1h
	if tr1h <= 0 {
		tr1h = 2.0 // 2% of 100 -> 1.2 * ATR14 = 2.4 (2.4%)
	}

	c24 := p / (1.0 + spec.Chg24hPct/100.0)
	c4 := p / (1.0 + spec.Chg4hPct/100.0)
	c1 := p / (1.0 + spec.Chg1hPct/100.0)

	// Build 120 completed 1h bars (>= 96 so 24 closed 4h bars aggregate cleanly)
	// using a flat High/Low envelope (zero accidental 5-bar fractals on non-planted
	// bars and exact Wilder ATR14(1h) == tr1h) plus balanced two-way Close
	// oscillation inside the envelope so Wilder RSI14(1h) sits at ~52 (long) / ~48 (short).
	const total1h = 120
	var flatHi, flatLo float64
	if !spec.IsShort {
		flatHi = p + 0.30*tr1h
		flatLo = flatHi - tr1h
	} else {
		flatHi = math.Max(p, c1) + 0.05*tr1h
		flatLo = flatHi - tr1h
	}

	klines1h := make([]market.Kline, 0, total1h)
	bars1h := make([]market.KlineBar, 0, total1h)
	for idx := 0; idx < total1h; idx++ {
		hoursAgo := total1h - idx // 120 .. 1 (idx=119 -> hoursAgo=1 -> [h-1h, h))
		ot := h.Add(-time.Duration(hoursAgo) * time.Hour).UnixMilli()

		var base float64
		switch {
		case hoursAgo == 1:
			base = p
		case hoursAgo == 2:
			base = c1
		case hoursAgo == 5:
			base = c4
		case hoursAgo == 25:
			base = c24
		default:
			if !spec.IsShort {
				if idx%2 == 0 {
					base = p - 0.15*tr1h
				} else {
					base = p - 0.02*tr1h
				}
			} else {
				if idx%2 == 0 {
					base = p + 0.02*tr1h
				} else {
					base = p + 0.15*tr1h
				}
			}
		}

		// Optional extreme RSI override for RSI14 boundary tests (>72 or <28)
		if spec.TargetRSI1h > 80 && hoursAgo <= 18 && hoursAgo >= 3 && hoursAgo != 5 {
			base = p * (0.82 + 0.17*float64(19-hoursAgo)/18.0)
		} else if spec.TargetRSI1h > 0 && spec.TargetRSI1h < 20 && hoursAgo <= 18 && hoursAgo >= 3 && hoursAgo != 5 {
			base = p * (1.22 - 0.21*float64(19-hoursAgo)/18.0)
		}

		hi := flatHi
		lo := flatLo

		// Plant deterministic 5-bar protective fractal at hoursAgo == 3 (most recent completed 5-bar pivot, t1 == h)
		if !spec.IsShort && spec.FractalLow > 0 && hoursAgo == 3 {
			lo = spec.FractalLow
		}
		if spec.IsShort && spec.FractalHigh > 0 && hoursAgo == 3 {
			hi = spec.FractalHigh
			if hi-tr1h > flatLo {
				lo = hi - tr1h // preserves exact TR == tr1h without forming an opposing pivot low
			}
		}
		// Plant deterministic 5-bar opposing fractal barrier at hoursAgo == 20 (inside last 48x1h)
		if !spec.IsShort && spec.OppFractalHi > 0 && hoursAgo == 20 {
			hi = spec.OppFractalHi
		}
		if spec.IsShort && spec.OppFractalLo > 0 && hoursAgo == 20 {
			lo = spec.OppFractalLo
		}

		if base > hi {
			hi = base
		}
		if base < lo {
			lo = base
		}

		qv := 1_500_000.0
		tbq := qv * spec.TakerBuyRatio
		klines1h = append(klines1h, market.Kline{
			OpenTime:            ot,
			Open:                base,
			High:                hi,
			Low:                 lo,
			Close:               base,
			Volume:              qv / base,
			QuoteVolume:         qv,
			TakerBuyQuoteVolume: tbq,
		})
		bars1h = append(bars1h, market.KlineBar{
			Time: ot, Open: base, High: hi, Low: lo, Close: base, Volume: qv / base,
		})
	}

	// Build 30 strictly closed 15m bars ending at [h-15m, h):
	// First 29 bars have Close = 100.0 (or base15) and constant range = atr15,
	// final closed bar [h-15m, h) is solved algebraically so:
	//   (lastClose - EMA20(closes)) / ATR14(15m) == spec.Dist15mATR!
	// Let prior EMA20 before final bar = base15, mult = 2/21.
	// On final bar with Close = C: EMA20_new = base15 + (2/21)*(C - base15),
	// so C - EMA20_new = (19/21)*(C - base15). To achieve (C - EMA20_new)/atr15 = d,
	// set C - base15 = d * atr15 * (21.0 / 19.0) with High - Low = atr15 (if |C-base15| <= atr15,
	// or adjust prior bar range so Wilder ATR14 is exact).
	atr15 := p * 0.01 // 1% 15m ATR
	// Solving C - EMA20_new = (19/21)*(C - base15) and C = p => base15 = p - d*atr15*(21/19)
	delta15 := spec.Dist15mATR * atr15 * (21.0 / 19.0)
	base15 := p - delta15
	bars15m := make([]market.KlineBar, 0, 30)
	for m := 30; m >= 2; m-- {
		ot := h.Add(-time.Duration(m) * 15 * time.Minute).UnixMilli()
		bars15m = append(bars15m, market.KlineBar{
			Time:   ot,
			Open:   base15,
			High:   base15 + atr15/2.0,
			Low:    base15 - atr15/2.0,
			Close:  base15,
			Volume: 500,
		})
	}
	// Final closed 15m bar [h-15m, h): ensure TR == atr15 when |delta15| <= atr15,
	// or account for Wilder ATR14 update when |delta15| > atr15.
	last15Open := h.Add(-15 * time.Minute).UnixMilli()
	// When |delta15| > atr15, TR_last = max(hi-lo, |hi-base15|, |lo-base15|) >= |p - base15| = |delta15|,
	// so atr14_final = (13*atr15 + TR_last)/14. Solve directly for delta15 so (19/21)*delta15 / atr14_final == Dist15mATR!
	if math.Abs(delta15) > atr15 {
		// Let s = sign(Dist15mATR), |d| = |Dist15mATR|. With TR_last = |delta15|:
		// (19/21)*|delta15| = |d| * (13*atr15 + |delta15|) / 14
		// |delta15| * (19/21 - |d|/14) = |d| * 13 * atr15 / 14
		absD := math.Abs(spec.Dist15mATR)
		denom := (19.0 / 21.0) - (absD / 14.0)
		absDelta := (absD * 13.0 * atr15 / 14.0) / denom
		if spec.Dist15mATR < 0 {
			delta15 = -absDelta
		} else {
			delta15 = absDelta
		}
		base15 = p - delta15
		for i := range bars15m {
			bars15m[i].Open = base15
			bars15m[i].High = base15 + atr15/2.0
			bars15m[i].Low = base15 - atr15/2.0
			bars15m[i].Close = base15
		}
	}
	hi15 := math.Max(p, base15)
	lo15 := math.Min(p, base15)
	if hi15-lo15 < atr15 {
		pad := (atr15 - (hi15 - lo15)) / 2.0
		hi15 += pad
		lo15 -= pad
	}
	bars15m = append(bars15m, market.KlineBar{
		Time:   last15Open,
		Open:   base15,
		High:   hi15,
		Low:    lo15,
		Close:  p,
		Volume: 600,
	})

	oi4hBase := 200_000.0
	oiNowBase := oi4hBase * (1.0 + spec.OIDelta4h)
	oiValUSD := 15_000_000.0
	return RouteSymbolInput{
		Symbol:               spec.Symbol,
		SnapshotAt:           snapAt,
		LastPrice:            p,
		MarkPrice:            mark,
		PriceChange24hPct:    spec.Chg24hPct,
		QuoteVolume24h:       25_000_000,
		FundingRate:          spec.FundingRate,
		FundingKnown:         true,
		OpenInterestBase:     &oiNowBase,
		OpenInterestValueUSD: &oiValUSD,
		HistorySnapshots: []RouteSnapshotPoint{
			{
				CapturedAt:       h.Add(-4 * time.Hour),
				LastPrice:        c4,
				MarkPrice:        c4,
				OpenInterestBase: &oi4hBase,
			},
		},
		Bars1h:   bars1h,
		Klines1h: klines1h,
		Bars15m:  bars15m,
	}
}

func defaultValidLongSpec(sym string) tp1CandidateSpec {
	return tp1CandidateSpec{
		Symbol:        sym,
		IsShort:       false,
		EntryPrice:    100.0,
		MarkPrice:     100.0,
		Chg24hPct:     14.0,   // >= +10.0%
		Chg4hPct:      3.2,    // > 0 (and > BTC rebound +2.17%)
		Chg1hPct:      1.2,    // in [-1.0%, +3.5%]
		TakerBuyRatio: 0.56,   // >= 0.53
		OIDelta4h:     0.02,   // >= -1.0%
		FundingRate:   0.0001, // < +0.0005
		Dist15mATR:    0.40,   // in [-0.80, +1.35]
		FractalLow:    96.0,   // structDist = 4.0 (4.0% in [1.5%, 15%])
		OppFractalHi:  106.0,  // roomDist = 6.0 -> RoomR = 6.0/4.0 = 1.50 >= 1.35
		TR1h:          2.0,
	}
}

func defaultValidShortSpec(sym string) tp1CandidateSpec {
	return tp1CandidateSpec{
		Symbol:        sym,
		IsShort:       true,
		EntryPrice:    100.0,
		MarkPrice:     100.0,
		Chg24hPct:     -8.0,    // <= -5.0%
		Chg4hPct:      -2.5,    // < 0
		Chg1hPct:      -0.8,    // < 0
		TakerBuyRatio: 0.41,    // <= 0.45
		OIDelta4h:     -0.03,   // recorded in features_json
		FundingRate:   -0.0001, // > -0.0005
		Dist15mATR:    -0.30,   // in [-1.35, +0.80]
		FractalHigh:   104.0,   // structDist = 4.0 (4.0% in [1.5%, 15%])
		OppFractalLo:  94.0,    // roomDist = 6.0 -> RoomR = 6.0/4.0 = 1.50 >= 1.35
		TR1h:          2.0,
	}
}

func TestTP1AlignedContinuation_BTCRegimeAllFourStatesAndLegGating(t *testing.T) {
	evalHour := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	evalTime := evalHour.Add(20 * time.Second)
	ev := NewTP1AlignedContinuationEvaluator()

	// 1. BTC "up" -> Long fires, Short does NOT fire.
	btcUp := buildTP1BTCFixture(evalHour, TP1BTCRegimeUp)
	longCand := buildTP1CandidateFixture(evalHour, defaultValidLongSpec("SOLUSDT"))
	shortCand := buildTP1CandidateFixture(evalHour, defaultValidShortSpec("XRPUSDT"))
	outUp := ev.Evaluate(RouteEvalInput{
		EvalTime: evalTime,
		Symbols:  []RouteSymbolInput{btcUp, longCand, shortCand},
	})
	if !outUp.Telemetry.ConservationOK || len(outUp.Signals) != 1 {
		t.Fatalf("BTC up expected 1 signal (SOL long) and ConservationOK, got signals=%+v tel=%+v", outUp.Signals, outUp.Telemetry)
	}
	if outUp.Signals[0].Symbol != "SOLUSDT" || outUp.Signals[0].Direction != "long" || outUp.Signals[0].BTCRegime != TP1BTCRegimeUp {
		t.Fatalf("unexpected signal in BTC up: %+v", outUp.Signals[0])
	}

	// 2. BTC "range" -> Long fires, Short does NOT fire.
	btcRange := buildTP1BTCFixture(evalHour, TP1BTCRegimeRange)
	outRange := ev.Evaluate(RouteEvalInput{
		EvalTime: evalTime,
		Symbols:  []RouteSymbolInput{btcRange, longCand, shortCand},
	})
	if !outRange.Telemetry.ConservationOK || len(outRange.Signals) != 1 || outRange.Signals[0].BTCRegime != TP1BTCRegimeRange {
		t.Fatalf("BTC range expected 1 long signal with regime=range, got signals=%+v tel=%+v", outRange.Signals, outRange.Telemetry)
	}

	// 3. BTC "downtrend_rebound" -> Short does NOT fire; Long fires ONLY when
	//    alt_24h - btc_24h >= +10.0 AND alt_4h > btc_4h!
	btcRebound := buildTP1BTCFixture(evalHour, TP1BTCRegimeDowntrendRebound) // BTC 24h ≈ +2.17%, 4h ≈ +2.17%
	weakRelSpec := defaultValidLongSpec("WEAKRELUSDT")
	weakRelSpec.Chg24hPct = 11.5 // 11.5 - 2.17 = +9.33 < +10.0 -> must reject!
	weak4hSpec := defaultValidLongSpec("WEAK4HUSDT")
	weak4hSpec.Chg24hPct = 14.0
	weak4hSpec.Chg4hPct = 1.8 // 1.8 <= BTC 4h (+2.17%) -> must reject!

	outRebound := ev.Evaluate(RouteEvalInput{
		EvalTime: evalTime,
		Symbols: []RouteSymbolInput{
			btcRebound,
			longCand, // 14.0 - 2.17 = +11.83 >= 10.0, 3.2 > 2.17 -> FIRES!
			buildTP1CandidateFixture(evalHour, weakRelSpec),
			buildTP1CandidateFixture(evalHour, weak4hSpec),
			shortCand, // short blocked in downtrend_rebound!
		},
	})
	if !outRebound.Telemetry.ConservationOK || len(outRebound.Signals) != 1 ||
		outRebound.Signals[0].Symbol != "SOLUSDT" || outRebound.Signals[0].BTCRegime != TP1BTCRegimeDowntrendRebound {
		t.Fatalf("BTC downtrend_rebound relative-strength gate mismatch: signals=%+v reasons=%v tel=%+v",
			outRebound.Signals, outRebound.ReasonCounts, outRebound.Telemetry)
	}

	// 4. BTC "down" -> Short fires, Long does NOT fire!
	btcDown := buildTP1BTCFixture(evalHour, TP1BTCRegimeDown)
	outDown := ev.Evaluate(RouteEvalInput{
		EvalTime: evalTime,
		Symbols:  []RouteSymbolInput{btcDown, longCand, shortCand},
	})
	if !outDown.Telemetry.ConservationOK || len(outDown.Signals) != 1 ||
		outDown.Signals[0].Symbol != "XRPUSDT" || outDown.Signals[0].Direction != "short" ||
		outDown.Signals[0].BTCRegime != TP1BTCRegimeDown {
		t.Fatalf("BTC down expected 1 short signal (XRPUSDT), got signals=%+v reasons=%v tel=%+v",
			outDown.Signals, outDown.ReasonCounts, outDown.Telemetry)
	}
}

func TestTP1AlignedContinuation_FrozenThresholdsGeometryAndFeaturesOrder(t *testing.T) {
	evalHour := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	evalTime := evalHour.Add(15 * time.Second)
	ev := NewTP1AlignedContinuationEvaluator()

	// --- Part A: Long threshold & geometry boundaries in BTC up ---
	btcUp := buildTP1BTCFixture(evalHour, TP1BTCRegimeUp)

	okLong := defaultValidLongSpec("OKLONGUSDT")
	low24 := defaultValidLongSpec("LOW24USDT")
	low24.Chg24hPct = 9.95 // < 10.0%
	flat4h := defaultValidLongSpec("FLAT4HUSDT")
	flat4h.Chg4hPct = 0.0 // requires > 0
	hot1h := defaultValidLongSpec("HOT1HUSDT")
	hot1h.Chg1hPct = 3.55 // > +3.5%
	dip1h := defaultValidLongSpec("DIP1HUSDT")
	dip1h.Chg1hPct = -1.05 // < -1.0%
	lowTaker := defaultValidLongSpec("LOWTAKERUSDT")
	lowTaker.TakerBuyRatio = 0.529 // < 0.53
	oiCollapse := defaultValidLongSpec("OICOLLAPSEUSDT")
	oiCollapse.OIDelta4h = -0.0105 // < -1.0%
	highFund := defaultValidLongSpec("HIGHFUNDUSDT")
	highFund.FundingRate = 0.0005 // requires < +0.0005
	ext15m := defaultValidLongSpec("EXT15MUSDT")
	ext15m.Dist15mATR = 1.36 // > +1.35 ATR
	deep15m := defaultValidLongSpec("DEEP15MUSDT")
	deep15m.Dist15mATR = -0.81 // < -0.80 ATR
	highRSI := defaultValidLongSpec("HIGHRSIUSDT")
	highRSI.TargetRSI1h = 88.0 // > 72
	lowRoom := defaultValidLongSpec("LOWROOMUSDT")
	lowRoom.OppFractalHi = 105.0 // roomDist = 5.0 / stopDist 4.0 = 1.25R < 1.35R
	tightStop := defaultValidLongSpec("TIGHTSTOPUSDT")
	tightStop.Chg4hPct = 0.5    // c4 = 99.50 > 99.2
	tightStop.Chg1hPct = 0.3    // c1 = 99.70 > 99.2
	tightStop.FractalLow = 99.2 // structDist = 0.8 (0.8%)
	tightStop.TR1h = 0.5        // 1.2 * ATR14 ≈ 0.6 -> stopPct = 0.8% < 1.5% floor!
	wideStop := defaultValidLongSpec("WIDESTOPUSDT")
	wideStop.FractalLow = 83.0 // structDist = 17.0 -> stopPct = 17.0% > 15% ceiling!
	unboundedLong := defaultValidLongSpec("BLUESKYUSDT")
	unboundedLong.OppFractalHi = 0 // blue-sky breakout (no opposing pivot) -> must pass & marshal cleanly!

	outLong := ev.Evaluate(RouteEvalInput{
		EvalTime: evalTime,
		Symbols: []RouteSymbolInput{
			btcUp,
			buildTP1CandidateFixture(evalHour, okLong),
			buildTP1CandidateFixture(evalHour, low24),
			buildTP1CandidateFixture(evalHour, flat4h),
			buildTP1CandidateFixture(evalHour, hot1h),
			buildTP1CandidateFixture(evalHour, dip1h),
			buildTP1CandidateFixture(evalHour, lowTaker),
			buildTP1CandidateFixture(evalHour, oiCollapse),
			buildTP1CandidateFixture(evalHour, highFund),
			buildTP1CandidateFixture(evalHour, ext15m),
			buildTP1CandidateFixture(evalHour, deep15m),
			buildTP1CandidateFixture(evalHour, highRSI),
			buildTP1CandidateFixture(evalHour, lowRoom),
			buildTP1CandidateFixture(evalHour, tightStop),
			buildTP1CandidateFixture(evalHour, wideStop),
			buildTP1CandidateFixture(evalHour, unboundedLong),
		},
	})
	if !outLong.Telemetry.ConservationOK {
		t.Fatalf("long boundary conservation failed: %+v", outLong.Telemetry)
	}
	if len(outLong.Signals) != 2 {
		t.Fatalf("expected exactly 2 long signals (BLUESKYUSDT + OKLONGUSDT), got %d: %+v (reasons=%v)",
			len(outLong.Signals), outLong.Signals, outLong.ReasonCounts)
	}

	// Verify exact geometry & fixed 11-key features_json order on OKLONGUSDT.
	var okSig RouteSignal
	for _, s := range outLong.Signals {
		if s.Symbol == "OKLONGUSDT" {
			okSig = s
		}
		// Ensure features JSON marshals cleanly (even for unbounded RoomR).
		if raw, err := json.Marshal(s.Features); err != nil || len(raw) == 0 {
			t.Fatalf("json.Marshal(Features) failed for %s: err=%v raw=%s", s.Symbol, err, string(raw))
		}
	}
	// structDist = 100 - 96 = 4.0; 1.2 * ATR14(1h) = 2.4 -> StopDistance = 4.0, SL = 96.0, TP1 = 100 + 1.25*4 = 105.0
	if math.Abs(okSig.StopDistance-4.0) > 1e-6 ||
		math.Abs(okSig.StopLoss-96.0) > 1e-6 ||
		math.Abs(okSig.TakeProfit-105.0) > 1e-6 ||
		math.Abs(okSig.TargetR-1.25) > 1e-9 ||
		math.Abs(okSig.TimeExitHours-12.0) > 1e-9 {
		t.Fatalf("unexpected TP1=1.25R geometry on OKLONGUSDT: %+v", okSig)
	}

	wantFeatureKeys := []string{
		"btc_regime",
		"btc_ema20_50_gap_pct",
		"chg_1h",
		"chg_4h",
		"chg_24h",
		"taker_buy_ratio",
		"oi_delta_4h",
		"dist_ema20_15m_atr",
		"rsi14_1h",
		"room_r",
		"stop_pct",
	}
	if len(okSig.Features) != len(wantFeatureKeys) {
		t.Fatalf("features length = %d, want %d: %+v", len(okSig.Features), len(wantFeatureKeys), okSig.Features)
	}
	for i, wantKey := range wantFeatureKeys {
		if okSig.Features[i].Key != wantKey {
			t.Fatalf("features[%d].Key = %q, want %q (all=%+v)", i, okSig.Features[i].Key, wantKey, okSig.Features)
		}
	}

	// --- Part B: Short threshold & geometry boundaries in BTC down ---
	btcDown := buildTP1BTCFixture(evalHour, TP1BTCRegimeDown)
	okShort := defaultValidShortSpec("OKSHORTUSDT")
	// Verify ATR floor > structDist: FractalHigh = 101.0 (structDist=1.0), TR1h = 2.0 (1.2*ATR=2.4) -> StopDistance = 2.4!
	atrFloorShort := defaultValidShortSpec("ATRFLOORSHORTUSDT")
	atrFloorShort.Chg4hPct = -0.5 // c4 = 100.50 < 101.0
	atrFloorShort.Chg1hPct = -0.4 // c1 = 100.40 < 101.0
	atrFloorShort.FractalHigh = 101.0
	atrFloorShort.OppFractalLo = 95.0 // roomDist = 5.0 / 2.4 = 2.083R >= 1.35R

	shallow24 := defaultValidShortSpec("SHALLOW24USDT")
	shallow24.Chg24hPct = -4.95 // > -5.0%
	pos1h := defaultValidShortSpec("POS1HUSDT")
	pos1h.Chg1hPct = 0.0 // requires < 0
	highTakerS := defaultValidShortSpec("HIGHTAKERSUSDT")
	highTakerS.TakerBuyRatio = 0.451 // > 0.45
	panic15m := defaultValidShortSpec("PANIC15MUSDT")
	panic15m.Dist15mATR = -1.36 // < -1.35 ATR (waterfall chase ban!)
	lowRSIS := defaultValidShortSpec("LOWRSISUSDT")
	lowRSIS.TargetRSI1h = 12.0 // < 28
	negFundS := defaultValidShortSpec("NEGFUNDSUSDT")
	negFundS.FundingRate = -0.0005 // requires > -0.0005
	backwardS := defaultValidShortSpec("BACKWARDSUSDT")
	backwardS.MarkPrice = 99.65 // (99.65 - 100)/99.65 = -0.00351 <= -0.0030 (-30 bps)

	outShort := ev.Evaluate(RouteEvalInput{
		EvalTime: evalTime,
		Symbols: []RouteSymbolInput{
			btcDown,
			buildTP1CandidateFixture(evalHour, okShort),
			buildTP1CandidateFixture(evalHour, atrFloorShort),
			buildTP1CandidateFixture(evalHour, shallow24),
			buildTP1CandidateFixture(evalHour, pos1h),
			buildTP1CandidateFixture(evalHour, highTakerS),
			buildTP1CandidateFixture(evalHour, panic15m),
			buildTP1CandidateFixture(evalHour, lowRSIS),
			buildTP1CandidateFixture(evalHour, negFundS),
			buildTP1CandidateFixture(evalHour, backwardS),
		},
	})
	if !outShort.Telemetry.ConservationOK || len(outShort.Signals) != 2 {
		t.Fatalf("expected 2 short signals (ATRFLOORSHORTUSDT + OKSHORTUSDT), got signals=%+v reasons=%v tel=%+v",
			outShort.Signals, outShort.ReasonCounts, outShort.Telemetry)
	}
	// ATRFLOORSHORTUSDT: StopDistance = max(1.0, 1.2 * ATR14(1h)) = 1.2 * ATR14(1h) (~2.40) -> SL = 100 + stopDist, TP1 = 100 - 1.25*stopDist
	wantATRStop := TP1StopATR1hFloorMult * outShort.Signals[0].ATR14_1h
	if math.Abs(outShort.Signals[0].StopDistance-wantATRStop) > 1e-9 ||
		math.Abs(outShort.Signals[0].StopDistance-2.4) > 1e-3 ||
		math.Abs(outShort.Signals[0].StopLoss-(100.0+wantATRStop)) > 1e-9 ||
		math.Abs(outShort.Signals[0].TakeProfit-(100.0-1.25*wantATRStop)) > 1e-9 {
		t.Fatalf("expected 1.2*ATR14(1h) stop floor on ATRFLOORSHORTUSDT, got %+v", outShort.Signals[0])
	}
}

func TestTP1AlignedContinuation_CausalityPoisonUnclosedBarsStripped(t *testing.T) {
	evalHour := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	evalTime := evalHour.Add(30 * time.Second)
	ev := NewTP1AlignedContinuationEvaluator()

	buildClean := func() []RouteSymbolInput {
		noFireSpec := defaultValidLongSpec("NOFIREUSDT")
		noFireSpec.TakerBuyRatio = 0.40 // fails taker_buy >= 0.53 on closed 1h bar
		return []RouteSymbolInput{
			buildTP1BTCFixture(evalHour, TP1BTCRegimeUp),
			buildTP1CandidateFixture(evalHour, defaultValidLongSpec("CLEANWINUSDT")),
			buildTP1CandidateFixture(evalHour, noFireSpec),
		}
	}

	clean := buildClean()
	poison := buildClean()
	for i := range poison {
		// Inject unclosed forming bars at OpenTime == evalHour across Bars4h, Bars1h, Klines1h, and Bars15m!
		poison[i].Bars4h = append(poison[i].Bars4h, market.KlineBar{
			Time: evalHour.UnixMilli(), Open: 52000, High: 1e9, Low: 1.0, Close: 1.0, Volume: 1e12,
		})
		poison[i].Bars1h = append(poison[i].Bars1h, market.KlineBar{
			Time: evalHour.UnixMilli(), Open: 100, High: 1e9, Low: 0.001, Close: 1.0, Volume: 1e12,
		})
		poison[i].Klines1h = append(poison[i].Klines1h, market.Kline{
			OpenTime: evalHour.UnixMilli(), Open: 100, High: 1e9, Low: 0.001, Close: 500,
			Volume: 1e9, QuoteVolume: 1e12, TakerBuyQuoteVolume: 0.99 * 1e12, // would flip NOFIREUSDT if leaked!
		})
		poison[i].Bars15m = append(poison[i].Bars15m, market.KlineBar{
			Time: evalHour.UnixMilli(), Open: 100, High: 1e9, Low: 0.001, Close: 999999, Volume: 1e12,
		})
		// Future snapshot after evalTime
		poison[i].HistorySnapshots = append(poison[i].HistorySnapshots, RouteSnapshotPoint{
			CapturedAt: evalTime.Add(2 * time.Minute), LastPrice: 999999, QuoteVolume24h: 1e15,
			FundingRate: 0.09, FundingKnown: true,
		})
	}

	cleanOut := ev.Evaluate(RouteEvalInput{EvalTime: evalTime, Symbols: clean})
	poisonOut := ev.Evaluate(RouteEvalInput{EvalTime: evalTime, Symbols: poison})

	if !cleanOut.Telemetry.ConservationOK || !poisonOut.Telemetry.ConservationOK {
		t.Fatalf("conservation failed: clean=%+v poison=%+v", cleanOut.Telemetry, poisonOut.Telemetry)
	}
	if len(cleanOut.Signals) != 1 || cleanOut.Signals[0].Symbol != "CLEANWINUSDT" {
		t.Fatalf("expected CLEANWINUSDT to fire on clean universe, got %+v", cleanOut.Signals)
	}

	cleanSigJSON, _ := json.Marshal(cleanOut.Signals)
	poisonSigJSON, _ := json.Marshal(poisonOut.Signals)
	if string(cleanSigJSON) != string(poisonSigJSON) {
		t.Fatalf("ZERO-LOOKAHEAD VIOLATION — unclosed OpenTime==evalHour bar altered TP1 signals!\nclean:  %s\npoison: %s",
			string(cleanSigJSON), string(poisonSigJSON))
	}

	cleanTelJSON, _ := json.Marshal(cleanOut.Telemetry)
	poisonTelJSON, _ := json.Marshal(poisonOut.Telemetry)
	if string(cleanTelJSON) != string(poisonTelJSON) {
		t.Fatalf("ZERO-LOOKAHEAD VIOLATION — unclosed bar altered TP1 telemetry!\nclean:  %s\npoison: %s",
			string(cleanTelJSON), string(poisonTelJSON))
	}
}

func TestTP1AlignedContinuation_SubMinuteHourAnchoredCooldownBoundary(t *testing.T) {
	ev := NewTP1AlignedContinuationEvaluator()

	// T0 = 10:00:28Z -> triggers!
	h0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	t0 := h0.Add(28 * time.Second)
	out0 := ev.Evaluate(RouteEvalInput{
		EvalTime: t0,
		Symbols: []RouteSymbolInput{
			buildTP1BTCFixture(h0, TP1BTCRegimeUp),
			buildTP1CandidateFixture(h0, defaultValidLongSpec("SOLUSDT")),
		},
	})
	if len(out0.Signals) != 1 || !out0.Telemetry.ConservationOK {
		t.Fatalf("T0=10:00:28Z expected trigger, got signals=%+v tel=%+v", out0.Signals, out0.Telemetry)
	}

	// T_cool = 21:00:45Z (+11h whole hour) -> MUST still be in cooldown (route_cooldown_active) & ConservationOK!
	h21 := time.Date(2026, 12, 17, 21, 0, 0, 0, time.UTC)
	t21 := h21.Add(45 * time.Second)
	out21 := ev.Evaluate(RouteEvalInput{
		EvalTime:  t21,
		Cooldowns: out0.NextCooldowns,
		Symbols: []RouteSymbolInput{
			buildTP1BTCFixture(h21, TP1BTCRegimeUp),
			buildTP1CandidateFixture(h21, defaultValidLongSpec("SOLUSDT")),
		},
	})
	if len(out21.Signals) != 0 || out21.ReasonCounts[ReasonRouteCooldownActive] != 1 || !out21.Telemetry.ConservationOK {
		t.Fatalf("21:00:45Z expected route_cooldown_active=1 & ConservationOK=true, got signals=%+v reasons=%v tel=%+v",
			out21.Signals, out21.ReasonCounts, out21.Telemetry)
	}

	// T1 = 22:00:16Z (elapsed 43188s < 43200s, +12h whole hour) -> cooldown MUST be released and trigger cleanly!
	h22 := time.Date(2026, 12, 17, 22, 0, 0, 0, time.UTC)
	t22 := h22.Add(16 * time.Second)
	out22 := ev.Evaluate(RouteEvalInput{
		EvalTime:  t22,
		Cooldowns: out0.NextCooldowns,
		Symbols: []RouteSymbolInput{
			buildTP1BTCFixture(h22, TP1BTCRegimeUp),
			buildTP1CandidateFixture(h22, defaultValidLongSpec("SOLUSDT")),
		},
	})
	if len(out22.Signals) != 1 || out22.Signals[0].Symbol != "SOLUSDT" || !out22.Telemetry.ConservationOK {
		t.Fatalf("T1=22:00:16Z (+12h whole hour, 43188s) expected cooldown released & trigger, got signals=%+v reasons=%v tel=%+v",
			out22.Signals, out22.ReasonCounts, out22.Telemetry)
	}
}

func TestTP1AlignedContinuation_BTCRegimeOrBranchesAndExactInclusiveBoundaries(t *testing.T) {
	evalHour := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
	evalTime := evalHour.Add(20 * time.Second)
	ev := NewTP1AlignedContinuationEvaluator()

	// 1. Verify exact OR-clauses of BTC `down` (`EMA20_4h < EMA50_4h && (EMA20_4h < prev_EMA20_4h || ret_7d < 0)`):
	// Build a 4h series where EMA20_4h < EMA50_4h, EXCEPT the final closed 4h bar ticks UP above EMA20_4h
	// so EMA20_4h > prev_EMA20_4h (rising EMA20 while still below EMA50).
	makeRisingEMA20BelowEMA50BTC := func(ret7dNeg bool, curPriceAboveEMA20 bool, ret4hPos bool) RouteSymbolInput {
		btc := buildTP1BTCFixture(evalHour, TP1BTCRegimeDown)
		// Lift last closed 4h close from 44200 to 47500 (> prior EMA20 ~46100, while EMA50 ~49000 -> EMA20 rises & stays < EMA50)
		last4hIdx := len(btc.Bars4h) - 1
		btc.Bars4h[last4hIdx].Close = 47500.0
		btc.Bars4h[last4hIdx].High = 47600.0

		curClose := 45500.0 // below EMA20_4h (~46300)
		if curPriceAboveEMA20 {
			curClose = 47000.0 // above EMA20_4h (~46300)
		}
		close4h := curClose + 300.0 // ret_4h < 0
		if ret4hPos {
			close4h = curClose - 400.0 // ret_4h > 0
		}
		close168h := curClose - 1500.0 // ret_7d > 0
		if ret7dNeg {
			close168h = curClose + 2500.0 // ret_7d < 0
		}
		for i := range btc.Bars1h {
			hoursAgo := len(btc.Bars1h) - i
			switch {
			case hoursAgo == 1:
				btc.Bars1h[i].Close = curClose
			case hoursAgo == 5:
				btc.Bars1h[i].Close = close4h
			case hoursAgo >= 169:
				btc.Bars1h[i].Close = close168h
			}
			if btc.Bars1h[i].Close > btc.Bars1h[i].High {
				btc.Bars1h[i].High = btc.Bars1h[i].Close + 50
			}
			if btc.Bars1h[i].Close < btc.Bars1h[i].Low {
				btc.Bars1h[i].Low = btc.Bars1h[i].Close - 50
			}
		}
		btc.LastPrice = curClose
		btc.MarkPrice = curClose
		return btc
	}

	// (a) EMA20 < EMA50, EMA20 > prev_EMA20, ret_7d < 0 -> MUST still classify as "down"!
	stDownBy7d := evaluateTP1BTCRegime([]RouteSymbolInput{makeRisingEMA20BelowEMA50BTC(true, false, false)}, evalHour)
	if !stDownBy7d.OK || stDownBy7d.EMA20_4h >= stDownBy7d.EMA50_4h || stDownBy7d.EMA20_4h <= stDownBy7d.PrevEMA20_4h || stDownBy7d.Regime != TP1BTCRegimeDown {
		t.Fatalf("expected down via ret_7d<0 despite rising EMA20<EMA50, got %+v", stDownBy7d)
	}
	// (b) EMA20 < EMA50, EMA20 > prev_EMA20, ret_7d >= 0 -> NEITHER OR-clause holds -> MUST classify as "range"!
	stRange := evaluateTP1BTCRegime([]RouteSymbolInput{makeRisingEMA20BelowEMA50BTC(false, false, false)}, evalHour)
	if !stRange.OK || stRange.Regime != TP1BTCRegimeRange {
		t.Fatalf("expected range when EMA20<EMA50, EMA20>=prev_EMA20, and ret_7d>=0, got %+v", stRange)
	}
	// (c) Down base + BTC > EMA20_4h, but ret_4h <= 0 -> MUST stay "down" (NOT downtrend_rebound)!
	stNoRebound := evaluateTP1BTCRegime([]RouteSymbolInput{makeRisingEMA20BelowEMA50BTC(true, true, false)}, evalHour)
	if !stNoRebound.OK || stNoRebound.Regime != TP1BTCRegimeDown {
		t.Fatalf("expected down (not rebound) when BTC>EMA20_4h but ret_4h<=0, got %+v", stNoRebound)
	}

	// (d) EMA20 < EMA50, EMA20 < prev_EMA20, ret_7d >= 0 -> MUST classify as "down" via slope clause!
	btcSlopeOnly := buildTP1BTCFixture(evalHour, TP1BTCRegimeDown)
	for i := range btcSlopeOnly.Bars1h {
		hoursAgo := len(btcSlopeOnly.Bars1h) - i
		if hoursAgo >= 169 {
			btcSlopeOnly.Bars1h[i].Close = 40000.0 // curClose=44000 -> ret_7d = +10% >= 0
			btcSlopeOnly.Bars1h[i].Low = 39900.0
		}
	}
	stDownBySlope := evaluateTP1BTCRegime([]RouteSymbolInput{btcSlopeOnly}, evalHour)
	if !stDownBySlope.OK || stDownBySlope.Chg7dPct < 0 || stDownBySlope.Regime != TP1BTCRegimeDown {
		t.Fatalf("expected down via EMA20<prev_EMA20 despite ret_7d>=0, got %+v", stDownBySlope)
	}

	// 2. Exact inclusive boundaries that MUST PASS (and remaining short exclusive/range rejections):
	exactLong1 := defaultValidLongSpec("EXACTLONG1USDT")
	exactLong1.EntryPrice = 49500.0 // dyadic-exact: c24=45000 (+10.0% exact), c1=50000 (-1.0% exact), stopPct=0.015 exact, roomR=1.35 exact!
	exactLong1.MarkPrice = 49500.0
	exactLong1.Chg24hPct = 10.0
	exactLong1.Chg4hPct = 1.0          // c4 = 49009.90 > 48757.5
	exactLong1.Chg1hPct = -1.0         // c1 = 50000.0 -> (49500-50000)/50000*100 == -1.0 exact!
	exactLong1.TakerBuyRatio = 0.53    // exact 0.53 inclusive floor
	exactLong1.OIDelta4h = -0.01       // (198000-200000)/200000 == -0.01 exact!
	exactLong1.FractalLow = 48757.5    // stopDist = 49500.0 - 48757.5 = 742.5 -> stopPct = 742.5/49500.0 == 0.015 (1.5% exact floor!)
	exactLong1.TR1h = 100.0            // 1.2 * ATR14 (~456.6) <= 742.5
	exactLong1.OppFractalHi = 50502.375 // roomDist = 1002.375 / 742.5 == 1.35R exact floor!

	exactLong2 := defaultValidLongSpec("EXACTLONG2USDT")
	exactLong2.Chg1hPct = 3.5
	exactLong2.FractalLow = 85.0    // stopDist = 15.0 -> stopPct = 15.0% exact ceiling!
	exactLong2.OppFractalHi = 120.25 // roomDist = 20.25 / 15.0 = 1.35R exact!

	outExactL := ev.Evaluate(RouteEvalInput{
		EvalTime: evalTime,
		Symbols: []RouteSymbolInput{
			buildTP1BTCFixture(evalHour, TP1BTCRegimeUp),
			buildTP1CandidateFixture(evalHour, exactLong1),
			buildTP1CandidateFixture(evalHour, exactLong2),
		},
	})
	if len(outExactL.Signals) != 2 || !outExactL.Telemetry.ConservationOK {
		t.Fatalf("expected both exact-boundary longs to fire, got signals=%+v reasons=%v", outExactL.Signals, outExactL.ReasonCounts)
	}

	exactShort := defaultValidShortSpec("EXACTSHORTUSDT")
	exactShort.Chg24hPct = -5.0
	exactShort.TakerBuyRatio = 0.45
	exactShort.FractalHigh = 104.0
	exactShort.OppFractalLo = 94.60 // roomDist = 5.40 / 4.0 = 1.35R exact!

	flat4hShort := defaultValidShortSpec("FLAT4HSHORTUSDT")
	flat4hShort.Chg4hPct = 0.0 // requires strictly < 0
	overbounce15mShort := defaultValidShortSpec("OVERBOUNCE15MSHORTUSDT")
	overbounce15mShort.Dist15mATR = 0.81 // > +0.80 ATR ceiling

	outExactS := ev.Evaluate(RouteEvalInput{
		EvalTime: evalTime,
		Symbols: []RouteSymbolInput{
			buildTP1BTCFixture(evalHour, TP1BTCRegimeDown),
			buildTP1CandidateFixture(evalHour, exactShort),
			buildTP1CandidateFixture(evalHour, flat4hShort),
			buildTP1CandidateFixture(evalHour, overbounce15mShort),
		},
	})
	if len(outExactS.Signals) != 1 || outExactS.Signals[0].Symbol != "EXACTSHORTUSDT" || !outExactS.Telemetry.ConservationOK {
		t.Fatalf("expected only EXACTSHORTUSDT to fire on short exact/rejection boundaries, got signals=%+v reasons=%v",
			outExactS.Signals, outExactS.ReasonCounts)
	}
}

func TestGradeShadowSignal1m_TP1SameBarSLFirstAndExactPathFeesFunding(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC) // 04:00 UTC -> crosses 08:00 & 16:00 settlements
	gradedAt := t0.Add(12*time.Hour + 15*time.Minute)

	// -------------------------------------------------------------------------
	// 1. Same-bar SL + TP1 dual touch MUST grade as stop_loss (-1.00R gross)
	//    on BOTH Long and Short, and on BOTH Taker and Maker tracks!
	// -------------------------------------------------------------------------
	t.Run("long_same_bar_sl_and_tp1_is_stop_loss", func(t *testing.T) {
		sig := store.BucketShadowSignal{
			BucketID:      store.BucketIDTP1AlignedContinuation,
			Symbol:        "DUALLONGUSDT",
			Direction:     "long",
			EvalHourUnix:  t0.Unix(),
			EntryRefPrice: 100.0,
			StopDistance:  4.0,   // SL = 96.0, TP1 = 105.0 (1.25R)
			StopLoss:      96.0,
			TakeProfit:    105.0,
			TargetR:       1.25,
			TimeExitHours: 12.0,
		}
		bars := make([]market.Kline, 0, 720)
		for m := 0; m < 720; m++ {
			ot := t0.UnixMilli() + int64(m)*60_000
			b := market.Kline{OpenTime: ot, Open: 100.0, High: 100.5, Low: 99.8, Close: 100.1}
			if m == 12 {
				// Single 1m bar pierces BOTH SL (95.50 <= 96.0) and TP1 (105.80 >= 105.0)!
				b.Low = 95.50
				b.High = 105.80
			}
			bars = append(bars, b)
		}
		g, ok := GradeShadowSignal1m(sig, bars, DefaultShadowTakerRoundTripFee, DefaultShadowMakerRoundTripFee, 10, gradedAt)
		if !ok {
			t.Fatalf("expected long same-bar dual touch to grade cleanly")
		}
		wantTakerNet := -1.0 - (0.0015 / 0.04)
		wantMakerNet := -1.0 - (0.00095 / 0.04)
		if g.TakerExitReason != "stop_loss" || math.Abs(g.TakerExitPrice-96.0) > 1e-9 ||
			math.Abs(g.TakerGrossR-(-1.0)) > 1e-9 || math.Abs(g.TakerNetR-wantTakerNet) > 1e-9 {
			t.Fatalf("long same-bar Taker MUST be stop_loss (-1.0R), got %+v", g)
		}
		if !g.MakerSimFilled || g.MakerExitReason != "stop_loss" || math.Abs(g.MakerExitPrice-96.0) > 1e-9 ||
			g.MakerGrossR == nil || math.Abs(*g.MakerGrossR-(-1.0)) > 1e-9 ||
			g.MakerNetR == nil || math.Abs(*g.MakerNetR-wantMakerNet) > 1e-9 {
			t.Fatalf("long same-bar Maker MUST be stop_loss (-1.0R), got %+v", g)
		}
	})

	t.Run("short_same_bar_sl_and_tp1_is_stop_loss", func(t *testing.T) {
		sig := store.BucketShadowSignal{
			BucketID:      store.BucketIDTP1AlignedContinuation,
			Symbol:        "DUALSHORTUSDT",
			Direction:     "short",
			EvalHourUnix:  t0.Unix(),
			EntryRefPrice: 100.0,
			StopDistance:  4.0,   // SL = 104.0, TP1 = 95.0 (1.25R)
			StopLoss:      104.0,
			TakeProfit:    95.0,
			TargetR:       1.25,
			TimeExitHours: 12.0,
		}
		bars := make([]market.Kline, 0, 720)
		for m := 0; m < 720; m++ {
			ot := t0.UnixMilli() + int64(m)*60_000
			b := market.Kline{OpenTime: ot, Open: 100.0, High: 100.2, Low: 99.5, Close: 99.9}
			if m == 18 {
				// Single 1m bar pierces BOTH SL (104.40 >= 104.0) and TP1 (94.60 <= 95.0)!
				b.High = 104.40
				b.Low = 94.60
			}
			bars = append(bars, b)
		}
		g, ok := GradeShadowSignal1m(sig, bars, DefaultShadowTakerRoundTripFee, DefaultShadowMakerRoundTripFee, 10, gradedAt)
		if !ok {
			t.Fatalf("expected short same-bar dual touch to grade cleanly")
		}
		if g.TakerExitReason != "stop_loss" || math.Abs(g.TakerExitPrice-104.0) > 1e-9 || math.Abs(g.TakerGrossR-(-1.0)) > 1e-9 {
			t.Fatalf("short same-bar Taker MUST be stop_loss (-1.0R), got %+v", g)
		}
		if !g.MakerSimFilled || g.MakerExitReason != "stop_loss" || math.Abs(g.MakerExitPrice-104.0) > 1e-9 ||
			g.MakerGrossR == nil || math.Abs(*g.MakerGrossR-(-1.0)) > 1e-9 {
			t.Fatalf("short same-bar Maker MUST be stop_loss (-1.0R), got %+v", g)
		}
	})

	// -------------------------------------------------------------------------
	// 2. TP1 = +1.25R hit first, followed by post-TP1 rally (+3.0R MFE) and
	//    subsequent crash below SL across a second funding settlement:
	//    MUST lock exit at TP1 (+1.25R gross), charge 15bps Taker / 9.5bps Maker,
	//    charge ONLY pre-exit funding (08:00 UTC), and ignore post-exit 16:00 funding & SL!
	// -------------------------------------------------------------------------
	t.Run("long_tp1_hit_before_sl_reversal_with_15bps_95bps_and_funding", func(t *testing.T) {
		sig := store.BucketShadowSignal{
			BucketID:      store.BucketIDTP1AlignedContinuation,
			Symbol:        "TP1THENSLUSDT",
			Direction:     "long",
			EvalHourUnix:  t0.Unix(),
			EntryRefPrice: 100.0, // Maker limit @ 100.0 -> Maker SL=96.0, Maker TP1=105.0, makerStopPct=0.04
			StopDistance:  4.0,
			StopLoss:      96.0,
			TakeProfit:    105.0,
			TargetR:       1.25,
			TimeExitHours: 12.0,
		}
		bars := make([]market.Kline, 0, 725)
		for m := 0; m < 725; m++ {
			ot := t0.UnixMilli() + int64(m)*60_000
			b := market.Kline{OpenTime: ot, Open: 100.5, High: 101.0, Low: 100.2, Close: 100.6}
			switch {
			case m == 0:
				// Taker anchors to Open=100.40 -> Taker SL=96.40, Taker TP1=105.40, takerStopPct = 4.0/100.40
				b.Open, b.High, b.Low, b.Close = 100.40, 100.80, 100.10, 100.50
			case m == 3:
				// Maker fills at t0+3m (04:03) when Low touches 99.95 <= 100.0
				b.Low = 99.95
			case m == 300:
				// 09:00 UTC (after 08:00 funding!): hits BOTH Maker TP1 (105.00) and Taker TP1 (105.40) without hitting SL
				b.Low = 102.0
				b.High = 105.60
				b.Close = 105.45
			case m == 360:
				// 10:00 UTC: continues rallying to 112.40 -> +3.00R right-tail MFE from Taker entry 100.40!
				b.High = 112.40
				b.Close = 111.0
			case m >= 500:
				// 12:20..16:04 UTC: violent reversal below 96.00 SL! Must NOT overwrite tp1_hit!
				b.Open, b.High, b.Low, b.Close = 92.0, 93.0, 89.0, 90.0
			}
			bars = append(bars, b)
		}
		fundingSnaps := []store.MarketSnapshot{
			{CapturedAt: t0.Add(4 * time.Hour), Symbol: "TP1THENSLUSDT", FundingRate: 0.0004},  // 08:00 UTC (in hold window!)
			{CapturedAt: t0.Add(12 * time.Hour), Symbol: "TP1THENSLUSDT", FundingRate: 0.0009}, // 16:00 UTC (AFTER 09:01 TP1 exit -> must NOT be charged!)
		}

		g, ok := GradeShadowSignal1m(sig, bars, DefaultShadowTakerRoundTripFee, DefaultShadowMakerRoundTripFee, 10, gradedAt, fundingSnaps...)
		if !ok {
			t.Fatalf("expected TP1-before-SL path to grade cleanly")
		}
		takerStopPct := 4.0 / 100.40
		wantTakerFundingR := 0.0004 / takerStopPct
		wantTakerNetR := 1.25 - (0.0015 / takerStopPct) - wantTakerFundingR

		makerStopPct := 4.0 / 100.0
		wantMakerFundingR := 0.0004 / makerStopPct
		wantMakerNetR := 1.25 - (0.00095 / makerStopPct) - wantMakerFundingR

		if g.TakerExitReason != "tp1_hit" ||
			math.Abs(g.TakerExitPrice-105.40) > 1e-9 ||
			g.TakerExitTimeUnix != t0.Add(301*time.Minute).Unix() ||
			math.Abs(g.TakerGrossR-1.25) > 1e-9 ||
			math.Abs(g.FundingR-wantTakerFundingR) > 1e-9 ||
			math.Abs(g.TakerNetR-wantTakerNetR) > 1e-9 ||
			math.Abs(g.TakerMFER-3.0) > 1e-9 {
			t.Fatalf("Taker TP1 hit / fee / funding / MFE mismatch: got %+v (wantNet=%.6f wantFund=%.6f)",
				g, wantTakerNetR, wantTakerFundingR)
		}
		if !g.MakerSimFilled || g.MakerExitReason != "tp1_hit" ||
			math.Abs(g.MakerExitPrice-105.00) > 1e-9 ||
			g.MakerGrossR == nil || math.Abs(*g.MakerGrossR-1.25) > 1e-9 ||
			g.MakerNetR == nil || math.Abs(*g.MakerNetR-wantMakerNetR) > 1e-9 {
			t.Fatalf("Maker TP1 hit / 9.5bps / funding mismatch: got %+v (wantMakerNet=%.6f)", g, wantMakerNetR)
		}
	})

	// -------------------------------------------------------------------------
	// 3. SHORT TP1 hit on contiguous <648-bar prefix vs gapped prefix, plus
	//    12h time_exit when neither SL nor TP1 is reached.
	// -------------------------------------------------------------------------
	t.Run("short_contiguous_prefix_tp1_and_12h_time_exit", func(t *testing.T) {
		shortSig := store.BucketShadowSignal{
			BucketID:      store.BucketIDTP1AlignedContinuation,
			Symbol:        "SHORTTP1USDT",
			Direction:     "short",
			EvalHourUnix:  t0.Unix(),
			EntryRefPrice: 50.0,
			StopDistance:  2.0, // SL = 52.0, TP1 = 47.5 (1.25R)
			StopLoss:      52.0,
			TakeProfit:    47.5,
			TargetR:       1.25,
			TimeExitHours: 12.0,
		}
		var prefixBars []market.Kline
		for m := 0; m < 25; m++ {
			ot := t0.UnixMilli() + int64(m)*60_000
			b := market.Kline{OpenTime: ot, Open: 50.0, High: 50.2, Low: 49.6, Close: 49.8}
			if m == 0 {
				b.Open = 50.10 // > 50.0 -> SELL GTX wouldCross; Taker entry=50.10, SL=52.10, TP1=47.60
			}
			if m == 8 {
				b.Low = 47.50 // <= 47.60 Taker TP1!
			}
			if m == 15 {
				b.High = 53.50 // post-TP1 squeeze above SL -> must be ignored!
			}
			prefixBars = append(prefixBars, b)
		}
		gShort, okShort := GradeShadowSignal1m(shortSig, prefixBars, DefaultShadowTakerRoundTripFee, DefaultShadowMakerRoundTripFee, 10, gradedAt)
		if !okShort || gShort.TakerExitReason != "tp1_hit" || math.Abs(gShort.TakerGrossR-1.25) > 1e-9 ||
			math.Abs(gShort.TakerExitPrice-47.60) > 1e-9 || gShort.MakerSimStatus != store.MakerSimStatusWouldCross {
			t.Fatalf("expected contiguous prefix SHORT tp1_hit, got ok=%v grade=%+v", okShort, gShort)
		}

		// Delete minute 3 before minute-8 TP1 touch -> non-contiguous <648 prefix MUST return ok=false!
		gapped := append([]market.Kline{}, prefixBars[:3]...)
		gapped = append(gapped, prefixBars[4:]...)
		if _, okGap := GradeShadowSignal1m(shortSig, gapped, DefaultShadowTakerRoundTripFee, DefaultShadowMakerRoundTripFee, 10, gradedAt); okGap {
			t.Fatalf("expected gapped <648-bar prefix before tp1_hit to return ok=false")
		}

		// Full 720-bar path staying strictly between TP1 (47.5) and SL (52.0), ending at Close=49.0 (+0.50R time_exit):
		var timeExitBars []market.Kline
		for m := 0; m < 720; m++ {
			ot := t0.UnixMilli() + int64(m)*60_000
			timeExitBars = append(timeExitBars, market.Kline{
				OpenTime: ot, Open: 50.0, High: 50.5, Low: 48.2, Close: 49.0,
			})
		}
		gTime, okTime := GradeShadowSignal1m(shortSig, timeExitBars, DefaultShadowTakerRoundTripFee, DefaultShadowMakerRoundTripFee, 10, gradedAt)
		if !okTime || gTime.TakerExitReason != "time_exit" || math.Abs(gTime.TakerGrossR-0.50) > 1e-9 ||
			!gTime.MakerSimFilled || gTime.MakerExitReason != "time_exit" || math.Abs(*gTime.MakerGrossR-0.50) > 1e-9 {
			t.Fatalf("expected 12h time_exit (+0.50R) when neither SL nor TP1 touched, got ok=%v grade=%+v", okTime, gTime)
		}
	})
}

func TestOldFourBuckets_TargetRZero_GradeShadowSignal1mZeroRegression(t *testing.T) {
	// 1. Verify all 4 legacy evaluators emit TargetR == 0 and TakeProfit == 0.
	evalHour := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	snapAt := evalHour.Add(-30 * time.Second)
	universe := []RouteSymbolInput{
		{
			Symbol: "B1SYM", SnapshotAt: snapAt, LastPrice: 100.0, MarkPrice: 100.0,
			High24h: 110.0, Low24h: 90.0, Range24hKnown: true, QuoteVolume24h: 30_000_000,
			FundingRate: -0.0001, FundingKnown: true, OpenInterestBase: rf64p(100_000), OpenInterestValueUSD: rf64p(10_000_000),
			FlowBuckets: makeClosedRouteFlowBuckets(evalHour, 44, 5_000, 0.90, 1.30, nil),
			Bars1h:      makeCustomCompleted1hBars(evalHour, 170, 100.0, 2.0, 2.0),
		},
		{
			Symbol: "B2SYM", SnapshotAt: snapAt, LastPrice: 100.0, MarkPrice: 100.0,
			High24h: 103.0, Low24h: 97.0, Range24hKnown: true, QuoteVolume24h: 25_000_000,
			FundingRate: 0.0001, FundingKnown: true, OpenInterestBase: rf64p(105_000), OpenInterestValueUSD: rf64p(10_500_000),
			HistorySnapshots: []RouteSnapshotPoint{{CapturedAt: evalHour.Add(-6 * time.Hour), LastPrice: 99.5, OpenInterestBase: rf64p(100_000)}},
			FlowBuckets:      makeClosedRouteFlowBuckets(evalHour, 44, 4_000, 1.00, 1.15, nil),
			Bars1h:           makeCustomCompleted1hBars(evalHour, 170, 100.0, 2.0, 1.2),
		},
		{
			Symbol: "B3SYM", SnapshotAt: snapAt, LastPrice: 50.0, MarkPrice: 50.02,
			High24h: 53.0, Low24h: 48.0, Range24hKnown: true, PriceChange24hPct: -3.5, QuoteVolume24h: 20_000_000,
			FundingRate: 0.0001, FundingKnown: true, OpenInterestBase: rf64p(206_000), OpenInterestValueUSD: rf64p(10_300_000),
			HistorySnapshots: []RouteSnapshotPoint{{CapturedAt: evalHour.Add(-4 * time.Hour), LastPrice: 51.0, OpenInterestBase: rf64p(200_000)}},
			FlowBuckets:      makeClosedRouteFlowBuckets(evalHour, 44, -4_000, 2.50, 1.90, nil),
			Bars1h:           makeCustomCompleted1hBars(evalHour, 170, 50.0, 1.0, 1.0),
		},
		{
			Symbol: "B5SYM", SnapshotAt: snapAt, LastPrice: 100.0, MarkPrice: 100.0,
			High24h: 112.0, Low24h: 98.0, Range24hKnown: true, QuoteVolume24h: 30_000_000,
			FundingRate: 0.00005, FundingKnown: true, OpenInterestBase: rf64p(92_000), OpenInterestValueUSD: rf64p(9_200_000),
			HistorySnapshots: []RouteSnapshotPoint{{CapturedAt: evalHour.Add(-4 * time.Hour), LastPrice: 106.0, OpenInterestBase: rf64p(100_000)}},
			FlowBuckets:      makeClosedRouteFlowBuckets(evalHour, 44, 5_000, 1.10, 1.10, nil),
			Bars1h:           makeCustomCompleted1hBars(evalHour, 170, 100.0, 2.0, 2.0),
		},
	}
	legacyEvaluators := []BucketEvaluator{
		NewB1H1Evaluator(),
		NewB2H5Evaluator(),
		NewB3OverhangShortEvaluator(),
		NewB5OIFlushEvaluator(),
	}
	for _, ev := range legacyEvaluators {
		out := ev.Evaluate(RouteEvalInput{EvalTime: evalHour, Symbols: universe})
		if len(out.Signals) == 0 {
			t.Fatalf("expected legacy evaluator %s to emit >= 1 signal", ev.BucketID())
		}
		for _, s := range out.Signals {
			if s.TargetR != 0 || s.TakeProfit != 0 {
				t.Fatalf("legacy bucket %s must emit TargetR=0 & TakeProfit=0, got %+v", ev.BucketID(), s)
			}
		}
	}

	// 2. Verify GradeShadowSignal1m with TargetR == 0 NEVER triggers tp1_hit even when
	//    1m bars surge well past +1.25R (to +2.50R), preserving exact time_exit / stop_loss math!
	t0 := time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)
	gradedAt := t0.Add(12*time.Hour + 15*time.Minute)
	fundingSnaps := []store.MarketSnapshot{
		{CapturedAt: t0.Add(4 * time.Hour), Symbol: "LEGACYUSDT", FundingRate: 0.0002},
		{CapturedAt: t0.Add(12 * time.Hour), Symbol: "LEGACYUSDT", FundingRate: 0.0002},
	}

	for _, bID := range []string{
		store.BucketIDP47H1,
		store.BucketIDP47H5,
		store.BucketIDB3OverhangShort,
		store.BucketIDB5OIFlush,
	} {
		// LONG TargetR=0 surging to +2.50R (110.0) at m=40 then finishing 12h at +0.60R (102.40):
		longSig := store.BucketShadowSignal{
			BucketID:      bID,
			Symbol:        "LEGACYUSDT",
			Direction:     "long",
			EvalHourUnix:  t0.Unix(),
			EntryRefPrice: 100.0,
			StopDistance:  4.0,
			StopLoss:      96.0,
			TargetR:       0, // MUST NOT exit at +1.25R (105.0)!
			TakeProfit:    0,
			TimeExitHours: 12.0,
		}
		longBars := make([]market.Kline, 0, 725)
		for m := 0; m < 725; m++ {
			ot := t0.UnixMilli() + int64(m)*60_000
			b := market.Kline{OpenTime: ot, Open: 100.0, High: 103.0, Low: 99.5, Close: 102.40}
			if m == 40 {
				b.High = 110.0 // +2.50R > +1.25R!
			}
			longBars = append(longBars, b)
		}
		gL, okL := GradeShadowSignal1m(longSig, longBars, DefaultShadowTakerRoundTripFee, DefaultShadowMakerRoundTripFee, 10, gradedAt, fundingSnaps...)
		if !okL {
			t.Fatalf("[%s] legacy TargetR=0 long failed to grade", bID)
		}
		wantFundR := (0.0002 + 0.0002) / 0.04 // +0.01R across 08:00 & 16:00
		wantTakerNet := 0.60 - (0.0015 / 0.04) - wantFundR
		wantMakerNet := 0.60 - (0.00095 / 0.04) - wantFundR
		if gL.TakerExitReason != "time_exit" ||
			math.Abs(gL.TakerExitPrice-102.40) > 1e-12 ||
			math.Abs(gL.TakerGrossR-0.60) > 1e-12 ||
			math.Abs(gL.TakerNetR-wantTakerNet) > 1e-12 ||
			math.Abs(gL.TakerMFER-2.50) > 1e-12 ||
			gL.MakerExitReason != "time_exit" ||
			gL.MakerNetR == nil || math.Abs(*gL.MakerNetR-wantMakerNet) > 1e-12 {
			t.Fatalf("[%s] legacy TargetR=0 long regression! got %+v", bID, gL)
		}

		// SHORT TargetR=0 plunging to +2.00R (92.0) at m=30 then reversing to SL (104.0) at m=120:
		// MUST grade as stop_loss (-1.00R), NEVER prematurely locking +1.25R!
		shortSig := store.BucketShadowSignal{
			BucketID:      bID,
			Symbol:        "LEGACYUSDT",
			Direction:     "short",
			EvalHourUnix:  t0.Unix(),
			EntryRefPrice: 100.0,
			StopDistance:  4.0,
			StopLoss:      104.0,
			TargetR:       0,
			TakeProfit:    0,
			TimeExitHours: 12.0,
		}
		shortBars := make([]market.Kline, 0, 725)
		for m := 0; m < 725; m++ {
			ot := t0.UnixMilli() + int64(m)*60_000
			b := market.Kline{OpenTime: ot, Open: 100.0, High: 100.5, Low: 99.0, Close: 99.5}
			if m == 30 {
				b.Low = 92.0 // +2.00R favorable excursion (> +1.25R), ignored because TargetR=0!
			}
			if m == 120 {
				b.High = 104.50 // hits SL at 06:00 UTC (before 08:00 funding!)
			}
			shortBars = append(shortBars, b)
		}
		gS, okS := GradeShadowSignal1m(shortSig, shortBars, DefaultShadowTakerRoundTripFee, DefaultShadowMakerRoundTripFee, 10, gradedAt, fundingSnaps...)
		if !okS || gS.TakerExitReason != "stop_loss" || math.Abs(gS.TakerGrossR-(-1.0)) > 1e-12 ||
			gS.MakerExitReason != "stop_loss" || math.Abs(*gS.MakerGrossR-(-1.0)) > 1e-12 {
			t.Fatalf("[%s] legacy TargetR=0 short regression! got ok=%v grade=%+v", bID, okS, gS)
		}
	}
}

func TestBucketShadowService_TP1DualLockInertnessSurvivor15mCooldownAndEndToEndSQLite(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "tp1_shadow_e2e.db")
	jsonlPath := filepath.Join(tmpDir, "tp1_shadow_e2e.jsonl")

	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()
	md := st.MarketData()

	h0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	t0 := h0.Add(28 * time.Second) // T0 = 10:00:28Z

	// Seed causal snapshots in SQLite (full-market discovery via LoadRouteUniverseData, no AI500 Top-50):
	seedHour := func(h time.Time) {
		oiBTC, oiValBTC := 100_000.0, 5_200_000_000.0
		oiPrevAlt, oiNowAlt, oiValAlt := 200_000.0, 204_000.0, 20_400_000.0
		if err := md.SaveSnapshots([]store.MarketSnapshot{
			{CapturedAt: h.Add(-4 * time.Hour), Symbol: "BTCUSDT", LastPrice: 51400.0, QuoteVolume: 12_000_000_000, OpenInterest: &oiBTC},
			{CapturedAt: h.Add(-4 * time.Hour), Symbol: "TP1WINUSDT", LastPrice: 96.899, QuoteVolume: 30_000_000, OpenInterest: &oiPrevAlt},
			{CapturedAt: h.Add(-4 * time.Hour), Symbol: "FAIL15MUSDT", LastPrice: 96.899, QuoteVolume: 28_000_000, OpenInterest: &oiPrevAlt},
			{CapturedAt: h.Add(-4 * time.Hour), Symbol: "FAIL1HUSDT", LastPrice: 96.899, QuoteVolume: 25_000_000, OpenInterest: &oiPrevAlt},
			{
				CapturedAt: h.Add(-20 * time.Second), Symbol: "BTCUSDT", LastPrice: 52000.0, MarkPrice: 52000.0,
				PriceChangePct: 2.97, QuoteVolume: 12_000_000_000, FundingRate: 0.0001,
				OpenInterest: &oiBTC, OpenInterestVal: &oiValBTC,
			},
			{
				CapturedAt: h.Add(-20 * time.Second), Symbol: "TP1WINUSDT", LastPrice: 100.0, MarkPrice: 100.0,
				PriceChangePct: 14.0, QuoteVolume: 30_000_000, FundingRate: 0.0001,
				OpenInterest: &oiNowAlt, OpenInterestVal: &oiValAlt,
			},
			{
				CapturedAt: h.Add(-20 * time.Second), Symbol: "FAIL15MUSDT", LastPrice: 100.0, MarkPrice: 100.0,
				PriceChangePct: 14.0, QuoteVolume: 28_000_000, FundingRate: 0.0001,
				OpenInterest: &oiNowAlt, OpenInterestVal: &oiValAlt,
			},
			{
				CapturedAt: h.Add(-20 * time.Second), Symbol: "FAIL1HUSDT", LastPrice: 100.0, MarkPrice: 100.0,
				PriceChangePct: 14.0, QuoteVolume: 25_000_000, FundingRate: 0.0001,
				OpenInterest: &oiNowAlt, OpenInterestVal: &oiValAlt,
			},
		}); err != nil {
			t.Fatalf("seed snapshots at %s: %v", h, err)
		}
	}
	seedHour(h0)

	// -------------------------------------------------------------------------
	// Part 1: Dual-lock default-off inertness proof (zero calls, zero DB writes,
	//         zero HTTP fetches, zero JSONL writes unless BOTH locks are active!)
	// -------------------------------------------------------------------------
	var inertCalls atomic.Int32
	countHook1h := func(string, int) ([]market.Kline, error) { inertCalls.Add(1); return nil, nil }
	countHook4h := func(string, int) ([]market.Kline, error) { inertCalls.Add(1); return nil, nil }
	countHook15m := func(string, int) ([]market.Kline, error) { inertCalls.Add(1); return nil, nil }
	countHook1m := func(string, int64, int64, int) ([]market.Kline, error) { inertCalls.Add(1); return nil, nil }

	inertConfigs := []struct {
		name string
		cfg  BucketShadowConfig
	}{
		{name: "zero_value_config", cfg: BucketShadowConfig{}},
		{
			name: "enabled_false_with_tp1_listed",
			cfg: BucketShadowConfig{
				Enabled:        false,
				EnabledBuckets: ParseEnabledShadowBuckets(store.BucketIDTP1AlignedContinuation),
				LogFilePath:    jsonlPath,
				Fetch1hKlines:  countHook1h, Fetch4hKlines: countHook4h, Fetch15mKlines: countHook15m, Fetch1mKlines: countHook1m,
			},
		},
		{
			name: "enabled_true_with_empty_buckets",
			cfg: BucketShadowConfig{
				Enabled:        true,
				EnabledBuckets: ParseEnabledShadowBuckets(""),
				LogFilePath:    jsonlPath,
				Fetch1hKlines:  countHook1h, Fetch4hKlines: countHook4h, Fetch15mKlines: countHook15m, Fetch1mKlines: countHook1m,
			},
		},
	}
	for _, ic := range inertConfigs {
		svcOff := NewBucketShadowService(st, localdata.NewProvider(md), ic.cfg)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		svcOff.Run(ctx) // must return immediately with 0 warm-up / 0 fetches
		repOff, err := svcOff.EvaluateHourOnce(t0)
		if err != nil || !repOff.Inert || repOff.SignalsSaved != 0 {
			t.Fatalf("[%s] expected Inert=true & SignalsSaved=0, got rep=%+v err=%v", ic.name, repOff, err)
		}
		if nGraded, gErr := svcOff.GradePendingOnce(t0.Add(13 * time.Hour)); gErr != nil || nGraded != 0 {
			t.Fatalf("[%s] expected 0 graded, got n=%d err=%v", ic.name, nGraded, gErr)
		}
	}
	if inertCalls.Load() != 0 {
		t.Fatalf("expected 0 kline fetch calls when dual lock is off, got %d", inertCalls.Load())
	}
	if _, statErr := os.Stat(jsonlPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected zero JSONL file creation when dual lock is off, statErr=%v", statErr)
	}

	// Lock check 4: BUCKET_SHADOW_ENABLED=true, BUCKET_SHADOW_BUCKETS="b3_overhang_short" (excludes tp1_aligned_continuation)
	// -> TP1 evaluator MUST NOT run, zero 4h/15m kline calls, zero TP1 telemetry or signal rows!
	var calls4hExcluded, calls15mExcluded atomic.Int32
	svcOtherOnly := NewBucketShadowService(st, localdata.NewProvider(md), BucketShadowConfig{
		Enabled:        true,
		EnabledBuckets: ParseEnabledShadowBuckets(store.BucketIDB3OverhangShort),
		NowFunc:        func() time.Time { return t0 },
		Fetch1hKlines: func(sym string, limit int) ([]market.Kline, error) {
			btcFix := buildTP1BTCFixture(h0, TP1BTCRegimeUp)
			out := make([]market.Kline, len(btcFix.Bars1h))
			for i, b := range btcFix.Bars1h {
				out[i] = market.Kline{OpenTime: b.Time, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close, Volume: b.Volume, QuoteVolume: 1e6}
			}
			return out, nil
		},
		Fetch4hKlines:  func(string, int) ([]market.Kline, error) { calls4hExcluded.Add(1); return nil, nil },
		Fetch15mKlines: func(string, int) ([]market.Kline, error) { calls15mExcluded.Add(1); return nil, nil },
	})
	repOther, err := svcOtherOnly.EvaluateHourOnce(t0)
	if err != nil {
		t.Fatalf("b3-only shadow eval failed: %v", err)
	}
	if _, ranTP1 := repOther.BucketTelemetry[store.BucketIDTP1AlignedContinuation]; ranTP1 {
		t.Fatalf("tp1_aligned_continuation MUST NOT run when omitted from BUCKET_SHADOW_BUCKETS")
	}
	if calls4hExcluded.Load() != 0 || calls15mExcluded.Load() != 0 {
		t.Fatalf("expected 0 4h/15m fetches when TP1 bucket is disabled, got 4h=%d 15m=%d",
			calls4hExcluded.Load(), calls15mExcluded.Load())
	}
	tp1RowsBefore, _ := st.BucketShadow().ListSignalsByBucket(store.BucketIDTP1AlignedContinuation, 10)
	if len(tp1RowsBefore) != 0 {
		t.Fatalf("expected 0 TP1 DB rows when TP1 bucket is disabled, got %d", len(tp1RowsBefore))
	}
	// Reset system_configs state from b3-only check before running TP1 end-to-end at h0.
	_ = st.SetSystemConfig(BucketShadowStateSystemConfigKey, "")

	// -------------------------------------------------------------------------
	// Part 2: Both locks enabled (`tp1_aligned_continuation`):
	//   - Pass-1 coarse screen -> Fetch15mKlines called ONLY for Pass-1 survivors
	//     (`TP1WINUSDT` & `FAIL15MUSDT`), NEVER for `BTCUSDT` or `FAIL1HUSDT`!
	//   - Sub-minute whole-hour 12h cooldown persisted across service restart
	//     (`10:00:28Z` fires -> `21:00:45Z` suppressed -> `22:00:16Z` fires)!
	//   - End-to-end 1m `tp1_hit` grading into SQLite & JSONL!
	// -------------------------------------------------------------------------
	var (
		mu15m       sync.Mutex
		fetched15m  = make(map[string]int)
		fetched4h   = make(map[string]int)
		curEvalHour = h0
		curNow      = t0
	)

	makeHooks := func() BucketShadowConfig {
		return BucketShadowConfig{
			Enabled:        true,
			EnabledBuckets: ParseEnabledShadowBuckets(store.BucketIDTP1AlignedContinuation),
			LogFilePath:    jsonlPath,
			NowFunc:        func() time.Time { return curNow },
			Fetch4hKlines: func(symbol string, limit int) ([]market.Kline, error) {
				mu15m.Lock()
				fetched4h[symbol]++
				h := curEvalHour
				mu15m.Unlock()
				btc := buildTP1BTCFixture(h, TP1BTCRegimeUp)
				kl := make([]market.Kline, 0, len(btc.Bars4h)+1)
				for _, b := range btc.Bars4h {
					kl = append(kl, market.Kline{OpenTime: b.Time, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close, Volume: b.Volume})
				}
				// Append unclosed forming 4h bar at h to verify live service strips it
				kl = append(kl, market.Kline{OpenTime: h.Truncate(4 * time.Hour).UnixMilli(), Open: 52000, High: 1e8, Low: 1, Close: 1, Volume: 1})
				return kl, nil
			},
			Fetch1hKlines: func(symbol string, limit int) ([]market.Kline, error) {
				mu15m.Lock()
				h := curEvalHour
				mu15m.Unlock()
				if symbol == "BTCUSDT" {
					btc := buildTP1BTCFixture(h, TP1BTCRegimeUp)
					kl := make([]market.Kline, 0, len(btc.Bars1h)+1)
					for _, b := range btc.Bars1h {
						kl = append(kl, market.Kline{
							OpenTime: b.Time, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close,
							Volume: b.Volume, QuoteVolume: 1e8, TakerBuyQuoteVolume: 5.5e7,
						})
					}
					kl = append(kl, market.Kline{OpenTime: h.UnixMilli(), Open: 52000, High: 1e8, Low: 1, Close: 1, Volume: 1, QuoteVolume: 1e8})
					return kl, nil
				}
				spec := defaultValidLongSpec(symbol)
				if symbol == "FAIL1HUSDT" {
					spec.TakerBuyRatio = 0.42 // fails Pass-1 closed-1h taker_buy_ratio >= 0.53!
				}
				cand := buildTP1CandidateFixture(h, spec)
				kl := append([]market.Kline{}, cand.Klines1h...)
				// Append unclosed forming 1h bar at h
				kl = append(kl, market.Kline{
					OpenTime: h.UnixMilli(), Open: 100, High: 99999, Low: 0.1, Close: 0.1,
					Volume: 1e6, QuoteVolume: 1e9, TakerBuyQuoteVolume: 0.99e9,
				})
				return kl, nil
			},
			Fetch15mKlines: func(symbol string, limit int) ([]market.Kline, error) {
				mu15m.Lock()
				fetched15m[symbol]++
				h := curEvalHour
				mu15m.Unlock()
				spec := defaultValidLongSpec(symbol)
				if symbol == "FAIL15MUSDT" {
					spec.Dist15mATR = 2.10 // > +1.35 ATR -> rejected in Pass 2!
				}
				cand := buildTP1CandidateFixture(h, spec)
				kl := make([]market.Kline, 0, len(cand.Bars15m)+1)
				for _, b := range cand.Bars15m {
					kl = append(kl, market.Kline{OpenTime: b.Time, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close, Volume: b.Volume})
				}
				kl = append(kl, market.Kline{OpenTime: h.UnixMilli(), Open: 100, High: 99999, Low: 0.1, Close: 99999, Volume: 1})
				return kl, nil
			},
			Fetch1mKlines: func(symbol string, startMs, endMs int64, limit int) ([]market.Kline, error) {
				// TP1WINUSDT LONG @ 100.0, StopDistance=4.0, SL=96.0, TP1=105.0 (1.25R):
				// Minute 0 Open=100.0 (Maker fills @ 100.0); Minute 25 hits High=105.30 (>= 105.0 TP1)!
				bars := make([]market.Kline, 0, 725)
				for m := 0; m < 725; m++ {
					ot := startMs + int64(m)*60_000
					b := market.Kline{OpenTime: ot, Open: 100.0, High: 101.0, Low: 99.8, Close: 100.5}
					if m == 25 {
						b.High = 105.30
						b.Close = 105.10
					}
					bars = append(bars, b)
				}
				return bars, nil
			},
		}
	}

	svc1 := NewBucketShadowService(st, localdata.NewProvider(md), makeHooks())
	rep0, err := svc1.EvaluateHourOnce(t0)
	if err != nil || rep0.Deferred || rep0.SignalsSaved != 1 {
		t.Fatalf("T0=10:00:28Z expected 1 saved TP1 signal (TP1WINUSDT), got rep=%+v err=%v", rep0, err)
	}
	tel0 := rep0.BucketTelemetry[store.BucketIDTP1AlignedContinuation]
	if !tel0.ConservationOK {
		t.Fatalf("T0 telemetry conservation failed: %+v", tel0)
	}

	// Verify 15m klines were fetched ONLY for Pass-1 survivors (TP1WINUSDT & FAIL15MUSDT),
	// NEVER for BTCUSDT or FAIL1HUSDT!
	mu15m.Lock()
	if fetched4h["BTCUSDT"] != 1 || len(fetched4h) != 1 {
		t.Fatalf("expected Fetch4hKlines called exclusively for BTCUSDT once, got %v", fetched4h)
	}
	if fetched15m["TP1WINUSDT"] != 1 || fetched15m["FAIL15MUSDT"] != 1 ||
		fetched15m["FAIL1HUSDT"] != 0 || fetched15m["BTCUSDT"] != 0 || len(fetched15m) != 2 {
		t.Fatalf("expected Fetch15mKlines called ONLY for Pass-1 survivors [TP1WINUSDT, FAIL15MUSDT], got %v", fetched15m)
	}
	mu15m.Unlock()

	// Simulate process restart (svc2 loads persisted cooldown state from system_configs)
	// and evaluate at 21:00:45Z (+11h whole hour) -> MUST be suppressed by cooldown!
	h21 := time.Date(2026, 12, 17, 21, 0, 0, 0, time.UTC)
	t21 := h21.Add(45 * time.Second)
	seedHour(h21)
	mu15m.Lock()
	curEvalHour = h21
	curNow = t21
	mu15m.Unlock()

	svc2 := NewBucketShadowService(st, localdata.NewProvider(md), makeHooks())
	rep21, err := svc2.EvaluateHourOnce(t21)
	if err != nil || rep21.Deferred || rep21.SignalsSaved != 0 {
		t.Fatalf("21:00:45Z expected TP1WINUSDT suppressed by 12h whole-hour cooldown (0 saved), got rep=%+v err=%v", rep21, err)
	}
	tel21 := rep21.BucketTelemetry[store.BucketIDTP1AlignedContinuation]
	if !tel21.ConservationOK || tel21.ReasonCounts[ReasonRouteCooldownActive] != 1 {
		t.Fatalf("21:00:45Z expected route_cooldown_active=1 & ConservationOK=true, got %+v", tel21)
	}
	// Cooled-down TP1WINUSDT must NOT even trigger a second 15m fetch at 21:00!
	mu15m.Lock()
	if fetched15m["TP1WINUSDT"] != 1 {
		t.Fatalf("expected cooled-down TP1WINUSDT not to fetch 15m klines at 21:00, got count=%d", fetched15m["TP1WINUSDT"])
	}
	mu15m.Unlock()

	// Evaluate at T1 = 22:00:16Z (+12h whole hour, 43188s < 43200s wall-clock elapsed) ->
	// whole-hour cooldown MUST expire and save a new signal at eval_hour_unix = 22:00Z!
	h22 := time.Date(2026, 12, 17, 22, 0, 0, 0, time.UTC)
	t22 := h22.Add(16 * time.Second)
	seedHour(h22)
	mu15m.Lock()
	curEvalHour = h22
	curNow = t22
	mu15m.Unlock()

	rep22, err := svc2.EvaluateHourOnce(t22)
	if err != nil || rep22.Deferred || rep22.SignalsSaved != 1 ||
		!rep22.BucketTelemetry[store.BucketIDTP1AlignedContinuation].ConservationOK {
		t.Fatalf("T1=22:00:16Z (+12h whole hour, 43188s) expected cooldown released & 1 signal saved, got rep=%+v err=%v", rep22, err)
	}

	// Grade T0 (10:00Z) matured signal at 22:12:30Z (>= 10:00Z + 12h12m) and verify SQLite + JSONL!
	gradeNow := h0.Add(12*time.Hour + 12*time.Minute + 30*time.Second)
	mu15m.Lock()
	curNow = gradeNow
	mu15m.Unlock()
	gradedN, err := svc2.GradePendingOnce(gradeNow)
	if err != nil || gradedN != 1 {
		t.Fatalf("expected T0 TP1WINUSDT signal graded at 22:12:30Z, got n=%d err=%v", gradedN, err)
	}

	storedRows, err := st.BucketShadow().ListSignalsByBucket(store.BucketIDTP1AlignedContinuation, 10)
	if err != nil || len(storedRows) != 2 {
		t.Fatalf("expected 2 stored TP1 rows (10:00Z graded + 22:00Z pending), got %d err=%v", len(storedRows), err)
	}
	// Newest-first: storedRows[0] is 22:00Z pending, storedRows[1] is 10:00Z graded
	row10 := storedRows[1]
	if row10.Status != store.BucketShadowStatusGraded ||
		row10.TakerExitReason != "tp1_hit" ||
		math.Abs(row10.TakeProfit-105.0) > 1e-6 ||
		math.Abs(row10.TargetR-1.25) > 1e-9 ||
		row10.BTCRegime != TP1BTCRegimeUp ||
		row10.TakerGrossR == nil || math.Abs(*row10.TakerGrossR-1.25) > 1e-9 ||
		row10.TakerNetR == nil || math.Abs(*row10.TakerNetR-(1.25-0.0015/0.04)) > 1e-9 ||
		!row10.MakerSimFilled || row10.MakerExitReason != "tp1_hit" ||
		row10.MakerNetR == nil || math.Abs(*row10.MakerNetR-(1.25-0.00095/0.04)) > 1e-9 {
		t.Fatalf("10:00Z SQLite graded TP1 row mismatch: %+v", row10)
	}

	var parsedFeatures []RouteFeatureKV
	if err := json.Unmarshal([]byte(row10.FeaturesJSON), &parsedFeatures); err != nil || len(parsedFeatures) != 11 {
		t.Fatalf("expected 11 ordered features in features_json, err=%v raw=%s", err, row10.FeaturesJSON)
	}
	if parsedFeatures[0].Key != "btc_regime" || parsedFeatures[5].Key != "taker_buy_ratio" || parsedFeatures[10].Key != "stop_pct" {
		t.Fatalf("unexpected features_json key ordering: %+v", parsedFeatures)
	}

	trailCov, err := st.BucketShadow().TrailingCoverageSummary(store.BucketIDTP1AlignedContinuation, h0.Unix())
	if err != nil || trailCov.HoursEvaluated6h != 3 || trailCov.ParadoxHours6h != 0 {
		t.Fatalf("expected 3 persisted bucket_hourly_telemetry rows with 0 paradox hours, got %+v err=%v", trailCov, err)
	}

	jsonlRaw, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatalf("read shadow JSONL: %v", err)
	}
	jsonlStr := string(jsonlRaw)
	for _, wantEnvelope := range []string{
		`"type":"bucket_hourly_telemetry"`,
		`"type":"bucket_shadow_signal"`,
		`"type":"bucket_shadow_graded"`,
		`"tp1_hit"`,
	} {
		if !strings.Contains(jsonlStr, wantEnvelope) {
			t.Fatalf("expected JSONL log to contain %s, got:\n%s", wantEnvelope, jsonlStr)
		}
	}
}
