package kernel

import (
	"fmt"
	"math"
	"nofx/market"
	"nofx/store"
	"sort"
	"strings"
	"time"
)

// ============================================================================
// Bucket `tp1_aligned_continuation` (Shadow Pre-Registration Frozen 2026-12-17)
// Source: TP1-ALIGNED-CONTINUATION-PREREG.md (SHA-256 9904608a09972b51...)
// Audit:  TP1-REVIEW-AUDIT.md §1 M1–M6 & §4.1–§4.6
//
// ⚠️ SHADOW-ONLY UNVALIDATED CANDIDATE:
//   - 100% Default-OFF behind dual lock (BUCKET_SHADOW_ENABLED=true AND
//     BUCKET_SHADOW_BUCKETS containing "tp1_aligned_continuation").
//   - Zero modifications to AutoTrader, AI500 live routing, p46_funnel, or trader/.
//   - Pure deterministic function over causal snapshots and strictly closed
//     4h / 1h / 15m klines (`OpenTime + BarDuration <= evalHour`).
// ============================================================================

const (
	// Universe & liquidity gates
	TP1MinQuoteVolumeUSD = 10_000_000.0
	TP1MinOIValueUSD     = 5_000_000.0
	TP1OILookback        = 4 * time.Hour

	// BTC 4h regime labels
	TP1BTCRegimeUp               = "up"
	TP1BTCRegimeRange            = "range"
	TP1BTCRegimeDown             = "down"
	TP1BTCRegimeDowntrendRebound = "downtrend_rebound"

	// Long-leg frozen thresholds (regime: up | range | downtrend_rebound)
	TP1LongChg24hMinPct          = 10.0   // chg_24h >= +10.0%
	TP1LongChg4hMinExclusive     = 0.0    // chg_4h > 0
	TP1LongChg1hMinPct           = -1.0   // chg_1h >= -1.0%
	TP1LongChg1hMaxPct           = 3.5    // chg_1h <= +3.5%
	TP1LongTakerBuyRatioMin      = 0.53   // taker_buy_ratio >= 0.53
	TP1LongOIDelta4hMin          = -0.01  // base contract OI 4h change >= -1.0%
	TP1LongFundingMaxExclusive   = 0.0005 // funding_rate < +0.0005
	TP1LongDist15mATRMin         = -0.80  // 15m dist_to_ema20 >= -0.80 ATR14(15m)
	TP1LongDist15mATRMax         = 1.35   // 15m dist_to_ema20 <= +1.35 ATR14(15m)
	TP1LongRSI1hMax              = 72.0   // 1h RSI14 <= 72
	TP1ReboundRelStrength24hMin  = 10.0   // alt chg_24h - BTC chg_24h >= +10.0 pct pts

	// Short-leg frozen thresholds (regime: down ONLY)
	TP1ShortChg24hMaxPct        = -5.0    // chg_24h <= -5.0%
	TP1ShortChg1hMaxExclusive   = 0.0     // chg_1h < 0
	TP1ShortChg4hMaxExclusive   = 0.0     // chg_4h < 0
	TP1ShortTakerBuyRatioMax    = 0.45    // taker_buy_ratio <= 0.45
	TP1ShortDist15mATRMin       = -1.35   // 15m dist_to_ema20 >= -1.35 ATR14(15m)
	TP1ShortDist15mATRMax       = 0.80    // 15m dist_to_ema20 <= +0.80 ATR14(15m)
	TP1ShortRSI1hMin            = 28.0    // 1h RSI14 >= 28
	TP1ShortFundingMinExclusive = -0.0005 // funding_rate > -0.0005
	TP1ShortBasisMinExclusive   = -0.0030 // (mark - last) / mark > -30 bps

	// Structural stop, unobstructed room, and fixed TP1 geometry
	TP1StopATR1hFloorMult      = 1.2   // StopDistance = max(structDist, 1.2 * ATR14(1h))
	TP1MinStopPct              = 0.015 // 1.5% minimum stop width
	TP1MaxStopPct              = 0.15  // 15.0% maximum stop width
	TP1MinRoomR                = 1.35  // RoomR >= 1.35
	TP1FixedTargetR            = 1.25  // TP1 = 1.25R fixed
	TP1FixedTimeExitHours      = 12.0  // TimeExitHours = 12
	TP1StructLookback1hBars    = 48    // 48 completed 1h bars for 1h 5-bar fractals
	TP1StructLookback4hBars    = 24    // 24 completed 4h bars for 4h 5-bar fractals
	TP1MinBTC4hBars            = 51    // >= 51 completed 4h bars for EMA50_4h & prev EMA20_4h
	TP1Min15mBars              = 20    // >= 20 completed 15m bars for EMA20(15m) & ATR14(15m)
	TP1UnboundedRoomRSentinel  = 999.0 // JSON-safe finite sentinel when no opposing HTF fractal exists
	TP1TargetCohortAbsChg24Pct = 5.0   // |chg_24h| >= 5.0% directional mover target cohort (Audit §4.3)

	// Bucket-specific diagnostic suppression reason codes
	ReasonTP1BTCRegimeUnavailable = "tp1_btc_regime_unavailable"
	ReasonTP1Kline1hUnavailable   = "tp1_1h_kline_unavailable"
	ReasonTP1TakerBuyUnavailable  = "tp1_taker_buy_unavailable"
	ReasonTP1Kline15mUnavailable  = "tp1_15m_kline_unavailable"
	ReasonTP1HTFStructUnavailable = "tp1_htf_structure_unavailable"
	ReasonTP1InsufficientRoomR    = "tp1_insufficient_room_r"
)

const tp1AlignedContinuationCanonicalSpec = "TP1:tp1_aligned_continuation:prereg_20261217:" +
	"qv>=10000000;oival>=5000000;stale<=10m;closed_klines_only;" +
	"btc4h:(down=ema20<ema50&&(ema20<ema20_prev||ret7d<0),rebound=down&&btc>ema20&&ret4h>0,up=ema20>=ema50&&btc>=ema20,range=other);" +
	"long:(regime_in[up,range,downtrend_rebound],chg24h>=+10.0,chg4h>0,chg1h_in[-1.0,+3.5],taker_buy_1h>=0.53,oi_base_4h>=-0.01,funding<+0.0005,dist15m_atr_in[-0.80,+1.35],rsi14_1h<=72,rebound:(alt24h-btc24h>=+10.0&&alt4h>btc4h));" +
	"short:(regime==down,chg24h<=-5.0,chg1h<0,chg4h<0,taker_buy_1h<=0.45,dist15m_atr_in[-1.35,+0.80],rsi14_1h>=28,funding>-0.0005,basis>-0.0030);" +
	"stop=max(struct_1h4h_fractal,1.2*atr14_1h);stop_pct_in[0.015,0.15];room_r>=1.35;tp1=1.25R;exit=12h;1m_sl_first;cooldown=12h_hour"

var tp1AlignedContinuationRuleHash = FrozenRuleHash(tp1AlignedContinuationCanonicalSpec)

// TP1AlignedContinuationEvaluator implements the frozen tp1_aligned_continuation
// pure BucketEvaluator with zero external I/O.
type TP1AlignedContinuationEvaluator struct{}

// NewTP1AlignedContinuationEvaluator constructs the pure TP1 continuation evaluator.
func NewTP1AlignedContinuationEvaluator() *TP1AlignedContinuationEvaluator {
	return &TP1AlignedContinuationEvaluator{}
}

func (e *TP1AlignedContinuationEvaluator) BucketID() string {
	return store.BucketIDTP1AlignedContinuation
}

func (e *TP1AlignedContinuationEvaluator) RuleHash() string {
	return tp1AlignedContinuationRuleHash
}

func (e *TP1AlignedContinuationEvaluator) IsUnvalidatedCandidate() bool {
	return true
}

type tp1BTCRegimeState struct {
	OK            bool
	Regime        string
	BTCPrice      float64
	EMA20_4h      float64
	PrevEMA20_4h  float64
	EMA50_4h      float64
	EMA2050GapPct float64
	Chg4hPct      float64
	Chg24hPct     float64
	Chg7dPct      float64
}

func encodeTP1BTCRegimeNumeric(regime string) float64 {
	switch regime {
	case TP1BTCRegimeUp:
		return 1.0
	case TP1BTCRegimeRange:
		return 0.0
	case TP1BTCRegimeDowntrendRebound:
		return -1.0
	case TP1BTCRegimeDown:
		return -2.0
	default:
		return 0.0
	}
}

// filterClosedKlineBars strips any unclosed forming or future kline bars
// (`b.Time + periodMs > evalHourMs`), validates finite positive OHLC, and returns
// ascending deduplicated bars.
func filterClosedKlineBars(bars []market.KlineBar, periodMs int64, evalHour time.Time) []market.KlineBar {
	if len(bars) == 0 || periodMs <= 0 || evalHour.IsZero() {
		return nil
	}
	cutoffMs := evalHour.UTC().Truncate(time.Hour).UnixMilli()
	out := make([]market.KlineBar, 0, len(bars))
	for _, b := range bars {
		if b.Time <= 0 || b.Time+periodMs > cutoffMs {
			continue
		}
		if b.Open <= 0 || b.High <= 0 || b.Low <= 0 || b.Close <= 0 || b.High < b.Low {
			continue
		}
		if math.IsNaN(b.Open) || math.IsNaN(b.High) || math.IsNaN(b.Low) || math.IsNaN(b.Close) ||
			math.IsInf(b.Open, 0) || math.IsInf(b.High, 0) || math.IsInf(b.Low, 0) || math.IsInf(b.Close, 0) {
			continue
		}
		out = append(out, b)
	}
	if len(out) == 0 {
		return nil
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time < out[j].Time })
	dedup := out[:1]
	for i := 1; i < len(out); i++ {
		if out[i].Time != dedup[len(dedup)-1].Time {
			dedup = append(dedup, out[i])
		} else {
			dedup[len(dedup)-1] = out[i]
		}
	}
	return dedup
}

// filterClosedRawKlines strips unclosed forming or future market.Kline entries
// (`k.OpenTime + periodMs > evalHourMs`), validates OHLC, and returns ascending
// deduplicated klines preserving QuoteVolume and TakerBuyQuoteVolume.
func filterClosedRawKlines(klines []market.Kline, periodMs int64, evalHour time.Time) []market.Kline {
	if len(klines) == 0 || periodMs <= 0 || evalHour.IsZero() {
		return nil
	}
	cutoffMs := evalHour.UTC().Truncate(time.Hour).UnixMilli()
	out := make([]market.Kline, 0, len(klines))
	for _, k := range klines {
		if k.OpenTime <= 0 || k.OpenTime+periodMs > cutoffMs {
			continue
		}
		if k.Open <= 0 || k.High <= 0 || k.Low <= 0 || k.Close <= 0 || k.High < k.Low {
			continue
		}
		if math.IsNaN(k.Open) || math.IsNaN(k.High) || math.IsNaN(k.Low) || math.IsNaN(k.Close) ||
			math.IsInf(k.Open, 0) || math.IsInf(k.High, 0) || math.IsInf(k.Low, 0) || math.IsInf(k.Close, 0) {
			continue
		}
		out = append(out, k)
	}
	if len(out) == 0 {
		return nil
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].OpenTime < out[j].OpenTime })
	dedup := out[:1]
	for i := 1; i < len(out); i++ {
		if out[i].OpenTime != dedup[len(dedup)-1].OpenTime {
			dedup = append(dedup, out[i])
		} else {
			dedup[len(dedup)-1] = out[i]
		}
	}
	return dedup
}

func resolveClosed1hBars(symIn RouteSymbolInput, evalHour time.Time) ([]market.KlineBar, []market.Kline) {
	const hourMs int64 = 3600 * 1000
	raw1h := filterClosedRawKlines(symIn.Klines1h, hourMs, evalHour)
	bars1h := filterClosedKlineBars(symIn.Bars1h, hourMs, evalHour)
	if len(bars1h) == 0 && len(raw1h) > 0 {
		bars1h = make([]market.KlineBar, len(raw1h))
		for i, k := range raw1h {
			bars1h[i] = market.KlineBar{
				Time:   k.OpenTime,
				Open:   k.Open,
				High:   k.High,
				Low:    k.Low,
				Close:  k.Close,
				Volume: k.Volume,
			}
		}
	}
	return bars1h, raw1h
}

// aggregateClosed4hFrom1h groups contiguous strictly closed 1h bars into
// UTC-aligned 4h bars (`[00:00,04:00)`, `[04:00,08:00)`, ...) requiring all 4
// constituent closed 1h bars per 4h slot and `slot + 4h <= evalHourMs`.
func aggregateClosed4hFrom1h(closed1h []market.KlineBar, evalHour time.Time) []market.KlineBar {
	const (
		hourMs     int64 = 3600 * 1000
		fourHourMs int64 = 4 * hourMs
	)
	if len(closed1h) < 4 || evalHour.IsZero() {
		return nil
	}
	cutoffMs := evalHour.UTC().Truncate(time.Hour).UnixMilli()
	bySlot := make(map[int64][]market.KlineBar, len(closed1h)/4+2)
	for _, b := range closed1h {
		if b.Time <= 0 || b.Time+hourMs > cutoffMs || b.Time%hourMs != 0 {
			continue
		}
		slot := (b.Time / fourHourMs) * fourHourMs
		if slot+fourHourMs > cutoffMs {
			continue
		}
		bySlot[slot] = append(bySlot[slot], b)
	}
	if len(bySlot) == 0 {
		return nil
	}
	slots := make([]int64, 0, len(bySlot))
	for s := range bySlot {
		if len(bySlot[s]) == 4 {
			slots = append(slots, s)
		}
	}
	if len(slots) == 0 {
		return nil
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })
	out := make([]market.KlineBar, 0, len(slots))
	for _, s := range slots {
		grp := bySlot[s]
		sort.Slice(grp, func(i, j int) bool { return grp[i].Time < grp[j].Time })
		if grp[0].Time != s || grp[1].Time != s+hourMs || grp[2].Time != s+2*hourMs || grp[3].Time != s+3*hourMs {
			continue
		}
		hi := grp[0].High
		lo := grp[0].Low
		vol := 0.0
		for _, g := range grp {
			if g.High > hi {
				hi = g.High
			}
			if g.Low < lo {
				lo = g.Low
			}
			vol += g.Volume
		}
		out = append(out, market.KlineBar{
			Time:   s,
			Open:   grp[0].Open,
			High:   hi,
			Low:    lo,
			Close:  grp[3].Close,
			Volume: vol,
		})
	}
	return out
}

func resolveClosed4hBars(symIn RouteSymbolInput, closed1h []market.KlineBar, evalHour time.Time) []market.KlineBar {
	const fourHourMs int64 = 4 * 3600 * 1000
	if filtered := filterClosedKlineBars(symIn.Bars4h, fourHourMs, evalHour); len(filtered) > 0 {
		return filtered
	}
	return aggregateClosed4hFrom1h(closed1h, evalHour)
}

// computeEMASeries computes SMA-initialized EMA matching market.calculateEMA
// (`market/data_indicators.go:6`), returning (prevEMA, curEMA, ok).
func computeEMATailPair(bars []market.KlineBar, period int) (prevEMA, curEMA float64, ok bool) {
	if period <= 0 || len(bars) < period {
		return 0, 0, false
	}
	sum := 0.0
	for i := 0; i < period; i++ {
		if bars[i].Close <= 0 || math.IsNaN(bars[i].Close) || math.IsInf(bars[i].Close, 0) {
			return 0, 0, false
		}
		sum += bars[i].Close
	}
	ema := sum / float64(period)
	prev := ema
	mult := 2.0 / float64(period+1)
	for i := period; i < len(bars); i++ {
		c := bars[i].Close
		if c <= 0 || math.IsNaN(c) || math.IsInf(c, 0) {
			return 0, 0, false
		}
		prev = ema
		ema = (c-ema)*mult + ema
	}
	if ema <= 0 || math.IsNaN(ema) || math.IsInf(ema, 0) {
		return 0, 0, false
	}
	return prev, ema, true
}

// computeWilderRSI14 computes 14-period Wilder RSI matching market.calculateRSI.
func computeWilderRSI14(bars []market.KlineBar) (float64, bool) {
	const period = 14
	if len(bars) <= period {
		return 0, false
	}
	gains := 0.0
	losses := 0.0
	for i := 1; i <= period; i++ {
		chg := bars[i].Close - bars[i-1].Close
		if chg > 0 {
			gains += chg
		} else {
			losses += -chg
		}
	}
	avgGain := gains / float64(period)
	avgLoss := losses / float64(period)
	for i := period + 1; i < len(bars); i++ {
		chg := bars[i].Close - bars[i-1].Close
		if chg > 0 {
			avgGain = (avgGain*float64(period-1) + chg) / float64(period)
			avgLoss = (avgLoss * float64(period-1)) / float64(period)
		} else {
			avgGain = (avgGain * float64(period-1)) / float64(period)
			avgLoss = (avgLoss*float64(period-1) + (-chg)) / float64(period)
		}
	}
	if math.IsNaN(avgGain) || math.IsNaN(avgLoss) || math.IsInf(avgGain, 0) || math.IsInf(avgLoss, 0) {
		return 0, false
	}
	if avgLoss == 0 {
		if avgGain == 0 {
			return 50.0, true
		}
		return 100.0, true
	}
	rs := avgGain / avgLoss
	rsi := 100.0 - (100.0 / (1.0 + rs))
	return rsi, !math.IsNaN(rsi) && !math.IsInf(rsi, 0)
}

// computeWilderATR14 computes 14-period Wilder ATR matching market.calculateATR.
func computeWilderATR14(bars []market.KlineBar) (float64, bool) {
	const period = 14
	if len(bars) <= period {
		return 0, false
	}
	trs := make([]float64, len(bars))
	for i := 1; i < len(bars); i++ {
		cur, prev := bars[i], bars[i-1]
		if cur.High <= 0 || cur.Low <= 0 || prev.Close <= 0 || cur.High < cur.Low {
			return 0, false
		}
		tr1 := cur.High - cur.Low
		tr2 := math.Abs(cur.High - prev.Close)
		tr3 := math.Abs(cur.Low - prev.Close)
		trs[i] = math.Max(tr1, math.Max(tr2, tr3))
	}
	sum := 0.0
	for i := 1; i <= period; i++ {
		sum += trs[i]
	}
	atr := sum / float64(period)
	for i := period + 1; i < len(bars); i++ {
		atr = (atr*float64(period-1) + trs[i]) / float64(period)
	}
	if atr <= 0 || math.IsNaN(atr) || math.IsInf(atr, 0) {
		return 0, false
	}
	return atr, true
}

// computeClosed1hReturnPct computes (Close(evalHour) / Close(evalHour - hoursBack) - 1) * 100
// strictly from timestamp-matched closed 1h bars (`[evalHour-1h, evalHour)` vs
// `[evalHour-(hoursBack+1)h, evalHour-hoursBack*1h)`).
func computeClosed1hReturnPct(byOpenMs map[int64]market.KlineBar, evalHourMs int64, hoursBack int) (float64, bool) {
	const hourMs int64 = 3600 * 1000
	curBar, okCur := byOpenMs[evalHourMs-hourMs]
	prevBar, okPrev := byOpenMs[evalHourMs-int64(hoursBack+1)*hourMs]
	if !okCur || !okPrev || curBar.Close <= 0 || prevBar.Close <= 0 {
		return 0, false
	}
	ret := ((curBar.Close - prevBar.Close) / prevBar.Close) * 100.0
	if math.IsNaN(ret) || math.IsInf(ret, 0) {
		return 0, false
	}
	return ret, true
}

// evaluateTP1BTCRegime evaluates the frozen 4-state closed-4h BTC regime:
//   - down:              EMA20_4h < EMA50_4h && (EMA20_4h < prev_EMA20_4h || ret_7d < 0)
//   - downtrend_rebound: down && btcPrice > EMA20_4h && ret_4h > 0
//   - up:                EMA20_4h >= EMA50_4h && btcPrice >= EMA20_4h
//   - range:             otherwise
func evaluateTP1BTCRegime(symbols []RouteSymbolInput, evalHour time.Time) tp1BTCRegimeState {
	const (
		hourMs     int64 = 3600 * 1000
		fourHourMs int64 = 4 * hourMs
	)
	var btcIn *RouteSymbolInput
	for i := range symbols {
		if market.Normalize(strings.TrimSpace(symbols[i].Symbol)) == "BTCUSDT" {
			btcIn = &symbols[i]
			break
		}
	}
	if btcIn == nil || evalHour.IsZero() {
		return tp1BTCRegimeState{}
	}

	evalHour = evalHour.UTC().Truncate(time.Hour)
	evalHourMs := evalHour.UnixMilli()
	wantLatest4hMs := evalHour.Truncate(4 * time.Hour).Add(-4 * time.Hour).UnixMilli()

	closed1h, _ := resolveClosed1hBars(*btcIn, evalHour)
	closed4h := resolveClosed4hBars(*btcIn, closed1h, evalHour)
	if len(closed4h) < TP1MinBTC4hBars || closed4h[len(closed4h)-1].Time != wantLatest4hMs {
		return tp1BTCRegimeState{}
	}

	prevEMA20, ema20, ok20 := computeEMATailPair(closed4h, 20)
	_, ema50, ok50 := computeEMATailPair(closed4h, 50)
	if !ok20 || !ok50 || ema50 <= 0 {
		return tp1BTCRegimeState{}
	}

	by1h := make(map[int64]market.KlineBar, len(closed1h))
	for _, b := range closed1h {
		by1h[b.Time] = b
	}

	var btcPrice, chg4h, chg24h, chg7d float64
	var okPrice, ok4h, ok24h, ok7d bool

	if last1h, hasLast1h := by1h[evalHourMs-hourMs]; hasLast1h && last1h.Close > 0 {
		btcPrice = last1h.Close
		okPrice = true
		chg4h, ok4h = computeClosed1hReturnPct(by1h, evalHourMs, 4)
		chg24h, ok24h = computeClosed1hReturnPct(by1h, evalHourMs, 24)
		chg7d, ok7d = computeClosed1hReturnPct(by1h, evalHourMs, 168)
	}

	// Fallback to closed 4h closes ONLY when 1h history is shorter than 169 bars
	// (e.g. compact unit-test fixtures supplying 55x4h bars directly on BTCUSDT).
	if !okPrice {
		btcPrice = closed4h[len(closed4h)-1].Close
		okPrice = btcPrice > 0
	}
	if !ok4h && len(closed4h) >= 2 && closed4h[len(closed4h)-2].Close > 0 {
		prev := closed4h[len(closed4h)-2].Close
		chg4h = ((btcPrice - prev) / prev) * 100.0
		ok4h = true
	}
	if !ok24h && len(closed4h) >= 7 && closed4h[len(closed4h)-7].Close > 0 {
		prev := closed4h[len(closed4h)-7].Close
		chg24h = ((btcPrice - prev) / prev) * 100.0
		ok24h = true
	}
	if !ok7d && len(closed4h) >= 43 && closed4h[len(closed4h)-43].Close > 0 {
		prev := closed4h[len(closed4h)-43].Close
		chg7d = ((btcPrice - prev) / prev) * 100.0
		ok7d = true
	}
	if !okPrice || !ok4h || !ok24h || !ok7d {
		return tp1BTCRegimeState{}
	}

	isDownBase := ema20 < ema50 && (ema20 < prevEMA20 || chg7d < 0.0)
	var regime string
	switch {
	case isDownBase && btcPrice > ema20 && chg4h > 0.0:
		regime = TP1BTCRegimeDowntrendRebound
	case isDownBase:
		regime = TP1BTCRegimeDown
	case ema20 >= ema50 && btcPrice >= ema20:
		regime = TP1BTCRegimeUp
	default:
		regime = TP1BTCRegimeRange
	}

	return tp1BTCRegimeState{
		OK:            true,
		Regime:        regime,
		BTCPrice:      btcPrice,
		EMA20_4h:      ema20,
		PrevEMA20_4h:  prevEMA20,
		EMA50_4h:      ema50,
		EMA2050GapPct: (ema20 - ema50) / ema50 * 100.0,
		Chg4hPct:      chg4h,
		Chg24hPct:     chg24h,
		Chg7dPct:      chg7d,
	}
}

// mostRecentProtectiveFractal scans completed bars backwards for the most recent
// 5-bar swing fractal low strictly below entryPrice (long) or 5-bar swing fractal
// high strictly above entryPrice (short), returning (distance, confirmMs, found).
func mostRecentProtectiveFractal(bars []market.KlineBar, periodMs int64, entryPrice float64, isShort bool) (dist float64, confirmMs int64, found bool) {
	if len(bars) < 5 || entryPrice <= 0 {
		return 0, 0, false
	}
	if !isShort {
		for i := len(bars) - 3; i >= 2; i-- {
			lo := bars[i].Low
			if lo > 0 && lo < entryPrice &&
				lo < bars[i-1].Low && lo < bars[i-2].Low &&
				lo <= bars[i+1].Low && lo <= bars[i+2].Low {
				return entryPrice - lo, bars[i].Time + 3*periodMs, true
			}
		}
		return 0, 0, false
	}
	for i := len(bars) - 3; i >= 2; i-- {
		hi := bars[i].High
		if hi > entryPrice &&
			hi > bars[i-1].High && hi > bars[i-2].High &&
			hi >= bars[i+1].High && hi >= bars[i+2].High {
			return hi - entryPrice, bars[i].Time + 3*periodMs, true
		}
	}
	return 0, 0, false
}

// computeTP1StructureAndRoom computes:
//   - structDist: distance to most recent 1h/4h 5-bar protective fractal
//     (below price for long, above price for short);
//   - roomDist: distance to nearest opposing 1h/4h 5-bar fractal barrier
//     (>= price for long, <= price for short), or unbounded=true when both
//     48x1h and 24x4h completed windows contain no opposing barrier.
func computeTP1StructureAndRoom(
	closed1h, closed4h []market.KlineBar,
	evalHour time.Time,
	entryPrice float64,
	isShort bool,
) (structDist, roomDist float64, unbounded, structOK, htfBarsOK bool) {
	const (
		hourMs     int64 = 3600 * 1000
		fourHourMs int64 = 4 * hourMs
	)
	if entryPrice <= 0 || len(closed1h) < TP1StructLookback1hBars || len(closed4h) < TP1StructLookback4hBars {
		return 0, 0, false, false, false
	}
	wantLatest4hMs := evalHour.UTC().Truncate(4 * time.Hour).Add(-4 * time.Hour).UnixMilli()
	if closed4h[len(closed4h)-1].Time != wantLatest4hMs {
		return 0, 0, false, false, false
	}
	htfBarsOK = true

	win1h := closed1h[len(closed1h)-TP1StructLookback1hBars:]
	win4h := closed4h[len(closed4h)-TP1StructLookback4hBars:]

	d1, t1, ok1 := mostRecentProtectiveFractal(win1h, hourMs, entryPrice, isShort)
	d4, t4, ok4 := mostRecentProtectiveFractal(win4h, fourHourMs, entryPrice, isShort)
	switch {
	case ok1 && ok4:
		if t1 > t4 {
			structDist = d1
		} else if t4 > t1 {
			structDist = d4
		} else {
			structDist = math.Min(d1, d4)
		}
		structOK = structDist > 0
	case ok1:
		structDist = d1
		structOK = structDist > 0
	case ok4:
		structDist = d4
		structOK = structDist > 0
	default:
		return 0, 0, false, false, true
	}

	nearestOpp := math.Inf(1)
	foundOpp := false
	for _, series := range [][]market.KlineBar{win1h, win4h} {
		var d float64
		var f bool
		if !isShort {
			d, f = nearestOpposingPivotHigh(series, entryPrice)
		} else {
			d, f = nearestOpposingPivotLow(series, entryPrice)
		}
		if f && d < nearestOpp {
			nearestOpp = d
			foundOpp = true
		}
	}
	if !foundOpp {
		return structDist, math.Inf(1), true, structOK, true
	}
	return structDist, nearestOpp, false, structOK, true
}

func (e *TP1AlignedContinuationEvaluator) Evaluate(in RouteEvalInput) RouteEvalOutput {
	evalTime := in.EvalTime.UTC()
	evalHour := evalTime.Truncate(time.Hour)
	evalHourMs := evalHour.UnixMilli()
	const (
		hourMs       int64 = 3600 * 1000
		fifteenMinMs int64 = 15 * 60 * 1000
	)

	out := RouteEvalOutput{
		BucketID:      e.BucketID(),
		RuleHash:      e.RuleHash(),
		EvalTime:      evalTime,
		EvaluatedHour: evalHour,
		ReasonCounts:  make(map[string]int),
		NextCooldowns: make(map[string]time.Time, len(in.Cooldowns)),
	}
	for k, v := range in.Cooldowns {
		out.NextCooldowns[k] = v
	}

	addSuppression := func(sym, dir, reason, detail string) {
		out.Suppressions = append(out.Suppressions, RouteSuppression{
			BucketID:  e.BucketID(),
			Symbol:    sym,
			Direction: dir,
			Reason:    reason,
			Detail:    detail,
		})
		out.ReasonCounts[reason]++
	}

	if in.EnforceHourlyCadence {
		win := in.OnHourWindow
		if win <= 0 {
			win = RouteOnHourWindow
		}
		if !IsOnUTCHourWindow(evalTime, win) {
			out.CycleSuppressed = true
			out.CycleReason = ReasonRouteNotOnHour
			addSuppression("", "", ReasonRouteNotOnHour,
				fmt.Sprintf("eval_time=%s outside UTC top-of-hour window (%s)", evalTime.Format(time.RFC3339), win))
			out.Telemetry = BucketCoverageTelemetry{
				BucketID:       e.BucketID(),
				RuleHash:       e.RuleHash(),
				EvalHour:       evalHour,
				ConservationOK: true,
				ReasonCounts:   out.ReasonCounts,
			}
			return out
		}
		if !in.LastEvaluatedHour.IsZero() && in.LastEvaluatedHour.UTC().Truncate(time.Hour).Equal(evalHour) {
			out.CycleSuppressed = true
			out.CycleReason = ReasonRouteHourAlreadyEvaluated
			addSuppression("", "", ReasonRouteHourAlreadyEvaluated,
				fmt.Sprintf("hour=%s already evaluated", evalHour.Format(time.RFC3339)))
			out.Telemetry = BucketCoverageTelemetry{
				BucketID:       e.BucketID(),
				RuleHash:       e.RuleHash(),
				EvalHour:       evalHour,
				ConservationOK: true,
				ReasonCounts:   out.ReasonCounts,
			}
			return out
		}
	}

	btcState := evaluateTP1BTCRegime(in.Symbols, evalHour)

	universeTotal := 0
	eligibleN := 0
	dataReadyN := 0
	targetEligibleN := 0
	targetReadyN := 0

	for _, symIn := range in.Symbols {
		sym := market.Normalize(strings.TrimSpace(symIn.Symbol))
		if sym == "" {
			continue
		}
		universeTotal++

		if len(in.ExcludedSymbols) > 0 && in.ExcludedSymbols[sym] {
			addSuppression(sym, "", ReasonRouteExcludedCoin, "excluded by strategy config")
			continue
		}

		curSnap, hasSnap := ResolveSnapshotAsOf(symIn, evalTime, evalTime, RouteMaxSnapshotStaleness)
		if !hasSnap {
			if symIn.LastPrice <= 0 || math.IsNaN(symIn.LastPrice) || math.IsInf(symIn.LastPrice, 0) {
				addSuppression(sym, "", ReasonRouteInvalidPrice, fmt.Sprintf("last_price=%.6g", symIn.LastPrice))
			} else {
				addSuppression(sym, "", ReasonRouteSnapshotStale, "no causal snapshot within 10m")
			}
			continue
		}

		if curSnap.QuoteVolume24h < TP1MinQuoteVolumeUSD {
			addSuppression(sym, "", ReasonRouteLowQuoteVolume,
				fmt.Sprintf("quote_vol=%.2f < %.2f", curSnap.QuoteVolume24h, TP1MinQuoteVolumeUSD))
			continue
		}

		// Separate known size ineligibility (OI < $5M) from missing OI (!hasOIVal)
		// so missing OI degrades coverage percentages while failing closed (§4.3 #1).
		oiValUSD, hasOIVal := ExtractDualTableOIValueUSD(symIn, curSnap, evalHour, RouteMaxSnapshotStaleness)
		if hasOIVal && oiValUSD < TP1MinOIValueUSD {
			addSuppression(sym, "", ReasonRouteOIMissingOrLow,
				fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", oiValUSD, hasOIVal, TP1MinOIValueUSD))
			continue
		}

		if !curSnap.FundingKnown || math.IsNaN(curSnap.FundingRate) || math.IsInf(curSnap.FundingRate, 0) {
			addSuppression(sym, "", ReasonRouteFundingUnavailable, "funding_rate unavailable")
			continue
		}

		eligibleN++

		// Resolve closed 1h klines & metrics
		closed1h, closedRaw1h := resolveClosed1hBars(symIn, evalHour)
		by1h := make(map[int64]market.KlineBar, len(closed1h))
		for _, b := range closed1h {
			by1h[b.Time] = b
		}
		_, hasLatest1h := by1h[evalHourMs-hourMs]
		chg1h, okChg1h := computeClosed1hReturnPct(by1h, evalHourMs, 1)
		chg4h, okChg4h := computeClosed1hReturnPct(by1h, evalHourMs, 4)
		chg24h, okChg24h := computeClosed1hReturnPct(by1h, evalHourMs, 24)
		rsi14_1h, okRSI1h := computeWilderRSI14(closed1h)
		atr14_1h, _, _, okATR1h, _ := ResolveSymbol1hMetrics(symIn, evalHour)

		var takerBuyRatio float64
		okTakerBuy := false
		if len(closedRaw1h) > 0 {
			lastRaw := closedRaw1h[len(closedRaw1h)-1]
			if lastRaw.OpenTime == evalHourMs-hourMs && lastRaw.QuoteVolume > 0 &&
				!math.IsNaN(lastRaw.TakerBuyQuoteVolume) && !math.IsNaN(lastRaw.QuoteVolume) &&
				!math.IsInf(lastRaw.TakerBuyQuoteVolume, 0) && !math.IsInf(lastRaw.QuoteVolume, 0) &&
				lastRaw.TakerBuyQuoteVolume >= 0 {
				takerBuyRatio = lastRaw.TakerBuyQuoteVolume / lastRaw.QuoteVolume
				okTakerBuy = true
			}
		}

		oiNow, _, okOINow := ExtractDualTableContractOIAsOf(symIn, evalTime, evalTime, evalHour, RouteMaxSnapshotStaleness)
		oi4h, _, okOI4h := ExtractDualTableContractOIAsOf(symIn, evalHour.Add(-TP1OILookback), evalTime, evalHour, RouteMaxHistSnapshotStaleness)
		okOIDelta := okOINow && okOI4h && oi4h > 0
		var oiDelta4h float64
		if okOIDelta {
			oiDelta4h = (oiNow - oi4h) / oi4h
		}

		closed15m := filterClosedKlineBars(symIn.Bars15m, fifteenMinMs, evalHour)
		var dist15mATR float64
		ok15m := false
		if len(closed15m) >= TP1Min15mBars && closed15m[len(closed15m)-1].Time == evalHourMs-fifteenMinMs {
			_, ema20_15m, okEMA15 := computeEMATailPair(closed15m, 20)
			atr14_15m, okATR15 := computeWilderATR14(closed15m)
			lastClose15 := closed15m[len(closed15m)-1].Close
			if okEMA15 && okATR15 && atr14_15m > 0 && lastClose15 > 0 {
				dist15mATR = (lastClose15 - ema20_15m) / atr14_15m
				ok15m = !math.IsNaN(dist15mATR) && !math.IsInf(dist15mATR, 0)
			}
		}

		// Target cohort: |chg_24h| >= 5.0% directional movers (falls back to
		// snapshot PriceChange24hPct only when closed 1h bars are absent).
		cohortChg24 := curSnap.PriceChange24hPct
		if okChg24h {
			cohortChg24 = chg24h
		}
		inTargetCohort := math.Abs(cohortChg24) >= TP1TargetCohortAbsChg24Pct
		if inTargetCohort {
			targetEligibleN++
		}

		hasNo1hInput := len(symIn.Bars1h) == 0 && len(symIn.Klines1h) == 0
		base1hReady := hasLatest1h && okChg1h && okChg4h && okChg24h && okRSI1h && okATR1h && atr14_1h > 0 && okTakerBuy
		regimeInputsReady := btcState.OK && hasOIVal
		if btcState.OK && btcState.Regime != TP1BTCRegimeDown {
			regimeInputsReady = regimeInputsReady && okOIDelta
		} else if btcState.OK && btcState.Regime == TP1BTCRegimeDown {
			regimeInputsReady = regimeInputsReady && curSnap.MarkPrice > 0 && !math.IsNaN(curSnap.MarkPrice) && !math.IsInf(curSnap.MarkPrice, 0)
		}

		// Track whether symbol reaches Pass-2 15m/HTF stage; if it does when !DeferATR,
		// 15m & HTF structure bars must also be ready to count as DataReady.
		markDataReady := func(extraReady bool) {
			if regimeInputsReady && (base1hReady || (in.DeferATR && hasNo1hInput)) && extraReady {
				dataReadyN++
				if inTargetCohort {
					targetReadyN++
				}
			}
		}

		if !hasOIVal {
			addSuppression(sym, "", ReasonRouteOIMissingOrLow,
				fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", oiValUSD, hasOIVal, TP1MinOIValueUSD))
			continue
		}

		if !btcState.OK {
			addSuppression(sym, "", ReasonTP1BTCRegimeUnavailable, "BTCUSDT closed 4h/1h regime inputs unavailable")
			continue
		}

		// DeferATR Pass-1 fallback ONLY when 1h klines were not yet fetched for an
		// overflow (>220 rank) symbol: screen on DB snapshot fields so Pass-1 triggers
		// an immediate 1h fetch before 15m survivor selection.
		if in.DeferATR && hasNo1hInput {
			var candDir string
			if btcState.Regime == TP1BTCRegimeDown {
				basisOK := curSnap.MarkPrice > 0 && ((curSnap.MarkPrice-curSnap.LastPrice)/curSnap.MarkPrice) > TP1ShortBasisMinExclusive
				if curSnap.PriceChange24hPct <= TP1ShortChg24hMaxPct &&
					curSnap.FundingRate > TP1ShortFundingMinExclusive && basisOK {
					candDir = "short"
				}
			} else {
				if curSnap.PriceChange24hPct >= TP1LongChg24hMinPct &&
					curSnap.FundingRate < TP1LongFundingMaxExclusive &&
					(!okOIDelta || oiDelta4h >= TP1LongOIDelta4hMin) {
					if btcState.Regime != TP1BTCRegimeDowntrendRebound ||
						(curSnap.PriceChange24hPct-btcState.Chg24hPct) >= TP1ReboundRelStrength24hMin {
						candDir = "long"
					}
				}
			}
			markDataReady(true)
			if candDir == "" {
				addSuppression(sym, "", ReasonRouteRuleNotMatched, "DB pre-1h coarse screen not matched")
				continue
			}
			cdKey := P47CooldownKey(sym, candDir)
			if lastTrig, hasCD := out.NextCooldowns[cdKey]; hasCD && !lastTrig.IsZero() {
				lastTrigHour := lastTrig.UTC().Truncate(time.Hour)
				if !evalHour.Before(lastTrigHour) && evalHour.Sub(lastTrigHour) < RouteCooldownDuration {
					rem := RouteCooldownDuration - evalHour.Sub(lastTrigHour)
					addSuppression(sym, candDir, ReasonRouteCooldownActive,
						fmt.Sprintf("last_trigger_hour=%s remaining=%s", lastTrigHour.Format(time.RFC3339), rem))
					continue
				}
			}
			oiCopy := oiValUSD
			out.Signals = append(out.Signals, RouteSignal{
				BucketID:               e.BucketID(),
				RuleHash:               e.RuleHash(),
				IsUnvalidatedCandidate: true,
				TriggerTime:            evalTime,
				EvalHour:               evalHour,
				SnapshotAt:             curSnap.CapturedAt.UTC(),
				Symbol:                 sym,
				Direction:              candDir,
				EntryRefPrice:          curSnap.LastPrice,
				MarkPrice:              curSnap.MarkPrice,
				BTCRegime:              btcState.Regime,
				TargetR:                TP1FixedTargetR,
				QuoteVolume24h:         curSnap.QuoteVolume24h,
				OpenInterestValueUSD:   &oiCopy,
				FundingRate:            curSnap.FundingRate,
				FundingKnown:           curSnap.FundingKnown,
				ExitMode:               store.RouteExitModeP47TimeSL,
				TimeExitHours:          TP1FixedTimeExitHours,
				MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()),
				VetoMode:               store.RouteVetoModePureVeto,
			})
			continue
		}

		if !hasLatest1h || !okChg1h || !okChg4h || !okChg24h || !okRSI1h || !okATR1h || atr14_1h <= 0 {
			addSuppression(sym, "", ReasonTP1Kline1hUnavailable, "closed 1h kline returns/RSI14/ATR14 unavailable")
			continue
		}
		if !okTakerBuy {
			addSuppression(sym, "", ReasonTP1TakerBuyUnavailable, "closed 1h TakerBuyQuoteVolume/QuoteVolume unavailable")
			continue
		}

		var direction string
		if btcState.Regime == TP1BTCRegimeDown {
			// SHORT LEG ONLY (BTC down; long leg strictly inactive)
			if curSnap.FundingRate <= TP1ShortFundingMinExclusive {
				markDataReady(true)
				addSuppression(sym, "short", ReasonRouteShortSqueezeHazard,
					fmt.Sprintf("funding_rate=%.6f <= %.6f", curSnap.FundingRate, TP1ShortFundingMinExclusive))
				continue
			}
			if curSnap.MarkPrice <= 0 || math.IsNaN(curSnap.MarkPrice) || math.IsInf(curSnap.MarkPrice, 0) {
				addSuppression(sym, "short", ReasonRouteInvalidPrice, "mark_price unavailable for short basis check")
				continue
			}
			basis := (curSnap.MarkPrice - curSnap.LastPrice) / curSnap.MarkPrice
			if basis <= TP1ShortBasisMinExclusive {
				markDataReady(true)
				addSuppression(sym, "short", ReasonRouteShortSqueezeHazard,
					fmt.Sprintf("mark_last_basis=%.6f <= %.6f", basis, TP1ShortBasisMinExclusive))
				continue
			}
			if chg24h > TP1ShortChg24hMaxPct || chg1h >= TP1ShortChg1hMaxExclusive || chg4h >= TP1ShortChg4hMaxExclusive {
				markDataReady(true)
				addSuppression(sym, "short", ReasonRouteRuleNotMatched,
					fmt.Sprintf("short momentum mismatch: chg24h=%+.2f%% chg4h=%+.2f%% chg1h=%+.2f%%", chg24h, chg4h, chg1h))
				continue
			}
			if takerBuyRatio > TP1ShortTakerBuyRatioMax {
				markDataReady(true)
				addSuppression(sym, "short", ReasonRouteRuleNotMatched,
					fmt.Sprintf("short taker_buy_ratio=%.4f > %.2f", takerBuyRatio, TP1ShortTakerBuyRatioMax))
				continue
			}
			if rsi14_1h < TP1ShortRSI1hMin {
				markDataReady(true)
				addSuppression(sym, "short", ReasonRouteRuleNotMatched,
					fmt.Sprintf("short rsi14_1h=%.2f < %.1f", rsi14_1h, TP1ShortRSI1hMin))
				continue
			}
			direction = "short"
		} else {
			// LONG LEG ONLY (BTC up | range | downtrend_rebound; short leg strictly inactive)
			if curSnap.FundingRate >= TP1LongFundingMaxExclusive {
				markDataReady(true)
				addSuppression(sym, "long", ReasonRouteRuleNotMatched,
					fmt.Sprintf("long funding_rate=%.6f >= %.6f", curSnap.FundingRate, TP1LongFundingMaxExclusive))
				continue
			}
			if !okOIDelta {
				addSuppression(sym, "long", ReasonRouteContractOIMissing, "missing current or t-4h base contract OI")
				continue
			}
			if oiDelta4h < TP1LongOIDelta4hMin {
				markDataReady(true)
				addSuppression(sym, "long", ReasonRouteRuleNotMatched,
					fmt.Sprintf("long oi_delta_4h=%+.4f < %.4f", oiDelta4h, TP1LongOIDelta4hMin))
				continue
			}
			if chg24h < TP1LongChg24hMinPct || chg4h <= TP1LongChg4hMinExclusive ||
				chg1h < TP1LongChg1hMinPct || chg1h > TP1LongChg1hMaxPct {
				markDataReady(true)
				addSuppression(sym, "long", ReasonRouteRuleNotMatched,
					fmt.Sprintf("long momentum mismatch: chg24h=%+.2f%% chg4h=%+.2f%% chg1h=%+.2f%%", chg24h, chg4h, chg1h))
				continue
			}
			if btcState.Regime == TP1BTCRegimeDowntrendRebound {
				rel24 := chg24h - btcState.Chg24hPct
				if rel24 < TP1ReboundRelStrength24hMin || chg4h <= btcState.Chg4hPct {
					markDataReady(true)
					addSuppression(sym, "long", ReasonRouteRuleNotMatched,
						fmt.Sprintf("rebound relative-strength mismatch: alt24-btc24=%+.2f%% alt4h=%+.2f%% btc4h=%+.2f%%",
							rel24, chg4h, btcState.Chg4hPct))
					continue
				}
			}
			if takerBuyRatio < TP1LongTakerBuyRatioMin {
				markDataReady(true)
				addSuppression(sym, "long", ReasonRouteRuleNotMatched,
					fmt.Sprintf("long taker_buy_ratio=%.4f < %.2f", takerBuyRatio, TP1LongTakerBuyRatioMin))
				continue
			}
			if rsi14_1h > TP1LongRSI1hMax {
				markDataReady(true)
				addSuppression(sym, "long", ReasonRouteRuleNotMatched,
					fmt.Sprintf("long rsi14_1h=%.2f > %.1f", rsi14_1h, TP1LongRSI1hMax))
				continue
			}
			direction = "long"
		}

		// Hour-anchored 12h cooldown check (eliminating sub-minute execution jitter)
		cdKey := P47CooldownKey(sym, direction)
		if lastTrig, hasCD := out.NextCooldowns[cdKey]; hasCD && !lastTrig.IsZero() {
			lastTrigHour := lastTrig.UTC().Truncate(time.Hour)
			if !evalHour.Before(lastTrigHour) && evalHour.Sub(lastTrigHour) < RouteCooldownDuration {
				markDataReady(true)
				rem := RouteCooldownDuration - evalHour.Sub(lastTrigHour)
				addSuppression(sym, direction, ReasonRouteCooldownActive,
					fmt.Sprintf("last_trigger_hour=%s remaining=%s", lastTrigHour.Format(time.RFC3339), rem))
				continue
			}
		}

		// Pass-1 coarse screen (`DeferATR=true`) stops here when 15m bars have not
		// yet been fetched for this survivor, emitting the Pass-1 candidate so
		// BucketShadowService fetches closed 15m klines ONLY for surviving symbols.
		if in.DeferATR && len(symIn.Bars15m) == 0 {
			markDataReady(true)
			oiCopy := oiValUSD
			out.Signals = append(out.Signals, RouteSignal{
				BucketID:               e.BucketID(),
				RuleHash:               e.RuleHash(),
				IsUnvalidatedCandidate: true,
				TriggerTime:            evalTime,
				EvalHour:               evalHour,
				SnapshotAt:             curSnap.CapturedAt.UTC(),
				Symbol:                 sym,
				Direction:              direction,
				EntryRefPrice:          curSnap.LastPrice,
				MarkPrice:              curSnap.MarkPrice,
				ATR14_1h:               atr14_1h,
				BTCRegime:              btcState.Regime,
				TargetR:                TP1FixedTargetR,
				QuoteVolume24h:         curSnap.QuoteVolume24h,
				OpenInterestValueUSD:   &oiCopy,
				FundingRate:            curSnap.FundingRate,
				FundingKnown:           curSnap.FundingKnown,
				ExitMode:               store.RouteExitModeP47TimeSL,
				TimeExitHours:          TP1FixedTimeExitHours,
				MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()),
				VetoMode:               store.RouteVetoModePureVeto,
			})
			continue
		}

		// Pass-2 (or DeferATR with pre-supplied Bars15m): verify closed 15m corridor
		// and 1h/4h fractal stop + RoomR >= 1.35 + TP1 = 1.25R geometry.
		closed4h := resolveClosed4hBars(symIn, closed1h, evalHour)
		isShort := direction == "short"
		structDist, roomDist, roomUnbounded, structOK, htfBarsOK := computeTP1StructureAndRoom(
			closed1h, closed4h, evalHour, curSnap.LastPrice, isShort,
		)

		if !ok15m {
			markDataReady(false)
			addSuppression(sym, direction, ReasonTP1Kline15mUnavailable,
				"closed 15m kline EMA20/ATR14 unavailable for pass-1 survivor")
			continue
		}
		if !htfBarsOK {
			markDataReady(false)
			addSuppression(sym, direction, ReasonTP1HTFStructUnavailable,
				"insufficient closed 1h (>=48) or 4h (>=24) klines for fractal geometry")
			continue
		}

		// All required 1h, 15m, and 4h data domains are present and causal for this survivor!
		markDataReady(true)

		if !isShort {
			if dist15mATR < TP1LongDist15mATRMin || dist15mATR > TP1LongDist15mATRMax {
				addSuppression(sym, direction, ReasonRouteRuleNotMatched,
					fmt.Sprintf("long dist_ema20_15m_atr=%+.3f outside [%.2f, +%.2f]",
						dist15mATR, TP1LongDist15mATRMin, TP1LongDist15mATRMax))
				continue
			}
		} else {
			if dist15mATR < TP1ShortDist15mATRMin || dist15mATR > TP1ShortDist15mATRMax {
				addSuppression(sym, direction, ReasonRouteRuleNotMatched,
					fmt.Sprintf("short dist_ema20_15m_atr=%+.3f outside [%.2f, +%.2f]",
						dist15mATR, TP1ShortDist15mATRMin, TP1ShortDist15mATRMax))
				continue
			}
		}

		if !structOK || structDist <= 0 {
			addSuppression(sym, direction, ReasonRouteInvalidStopGeometry,
				"no valid protective 1h/4h 5-bar fractal pivot beyond entry price")
			continue
		}

		stopDist := math.Max(structDist, TP1StopATR1hFloorMult*atr14_1h)
		stopPct := stopDist / curSnap.LastPrice
		if stopPct > TP1MaxStopPct {
			addSuppression(sym, direction, ReasonRouteStopWidthExceeded,
				fmt.Sprintf("stop_pct=%.2f%% > %.1f%% ceiling", stopPct*100, TP1MaxStopPct*100))
			continue
		}
		if stopPct < TP1MinStopPct {
			addSuppression(sym, direction, ReasonRouteInvalidStopGeometry,
				fmt.Sprintf("stop_pct=%.2f%% < %.1f%% floor", stopPct*100, TP1MinStopPct*100))
			continue
		}

		var stopLoss, takeProfit float64
		if !isShort {
			stopLoss = curSnap.LastPrice - stopDist
			takeProfit = curSnap.LastPrice + TP1FixedTargetR*stopDist
		} else {
			stopLoss = curSnap.LastPrice + stopDist
			takeProfit = curSnap.LastPrice - TP1FixedTargetR*stopDist
		}
		if stopLoss <= 0 || takeProfit <= 0 {
			addSuppression(sym, direction, ReasonRouteInvalidStopGeometry, "non-positive stop_loss or take_profit")
			continue
		}

		roomRVal := TP1UnboundedRoomRSentinel
		roomRDisplay := "unbounded"
		if !roomUnbounded {
			roomR := roomDist / stopDist
			if roomR < TP1MinRoomR {
				addSuppression(sym, direction, ReasonTP1InsufficientRoomR,
					fmt.Sprintf("room_r=%.3f < %.2f", roomR, TP1MinRoomR))
				continue
			}
			roomRVal = roomR
			roomRDisplay = fmt.Sprintf("%.3fR", roomR)
		}

		if !in.DeferATR {
			out.NextCooldowns[cdKey] = evalTime
		}

		oiDisplay := "unavailable"
		if okOIDelta {
			oiDisplay = fmt.Sprintf("%+.2f%%", oiDelta4h*100)
		}

		// Fixed deterministic feature order mandated by prereg & audit §4.3:
		//   1. btc_regime
		//   2. btc_ema20_50_gap_pct
		//   3. chg_1h
		//   4. chg_4h
		//   5. chg_24h
		//   6. taker_buy_ratio
		//   7. oi_delta_4h
		//   8. dist_ema20_15m_atr
		//   9. rsi14_1h
		//  10. room_r
		//  11. stop_pct
		features := []RouteFeatureKV{
			{Key: "btc_regime", Value: encodeTP1BTCRegimeNumeric(btcState.Regime), Display: btcState.Regime},
			{Key: "btc_ema20_50_gap_pct", Value: btcState.EMA2050GapPct, Display: fmt.Sprintf("%+.2f%%", btcState.EMA2050GapPct), Unit: "pct"},
			{Key: "chg_1h", Value: chg1h, Display: fmt.Sprintf("%+.2f%%", chg1h), Unit: "pct"},
			{Key: "chg_4h", Value: chg4h, Display: fmt.Sprintf("%+.2f%%", chg4h), Unit: "pct"},
			{Key: "chg_24h", Value: chg24h, Display: fmt.Sprintf("%+.2f%%", chg24h), Unit: "pct"},
			{Key: "taker_buy_ratio", Value: takerBuyRatio, Display: fmt.Sprintf("%.4f", takerBuyRatio), Unit: "ratio"},
			{Key: "oi_delta_4h", Value: oiDelta4h, Display: oiDisplay, Unit: "ratio"},
			{Key: "dist_ema20_15m_atr", Value: dist15mATR, Display: fmt.Sprintf("%+.3f", dist15mATR), Unit: "ATR14_15m"},
			{Key: "rsi14_1h", Value: rsi14_1h, Display: fmt.Sprintf("%.2f", rsi14_1h)},
			{Key: "room_r", Value: roomRVal, Display: roomRDisplay, Unit: "R"},
			{Key: "stop_pct", Value: stopPct, Display: fmt.Sprintf("%.2f%%", stopPct*100), Unit: "ratio"},
		}

		oiValCopy := oiValUSD
		out.Signals = append(out.Signals, RouteSignal{
			BucketID:               e.BucketID(),
			RuleHash:               e.RuleHash(),
			IsUnvalidatedCandidate: true,
			TriggerTime:            evalTime,
			EvalHour:               evalHour,
			SnapshotAt:             curSnap.CapturedAt.UTC(),
			Symbol:                 sym,
			Direction:              direction,
			EntryRefPrice:          curSnap.LastPrice,
			MarkPrice:              curSnap.MarkPrice,
			ATR14_1h:               atr14_1h,
			StopDistance:           stopDist,
			StopLoss:               stopLoss,
			TakeProfit:             takeProfit,
			TargetR:                TP1FixedTargetR,
			BTCRegime:              btcState.Regime,
			QuoteVolume24h:         curSnap.QuoteVolume24h,
			OpenInterestValueUSD:   &oiValCopy,
			FundingRate:            curSnap.FundingRate,
			FundingKnown:           curSnap.FundingKnown,
			ExitMode:               store.RouteExitModeP47TimeSL,
			TimeExitHours:          TP1FixedTimeExitHours,
			MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()),
			VetoMode:               store.RouteVetoModePureVeto,
			Features:               features,
		})
	}

	sort.SliceStable(out.Signals, func(i, j int) bool {
		if !out.Signals[i].EvalHour.Equal(out.Signals[j].EvalHour) {
			return out.Signals[i].EvalHour.Before(out.Signals[j].EvalHour)
		}
		if out.Signals[i].Symbol != out.Signals[j].Symbol {
			return out.Signals[i].Symbol < out.Signals[j].Symbol
		}
		return out.Signals[i].Direction < out.Signals[j].Direction
	})

	out.Telemetry = FinalizeBucketCoverageTelemetry(
		e.BucketID(), e.RuleHash(), evalHour,
		universeTotal, eligibleN, dataReadyN,
		targetEligibleN, targetReadyN,
		out.Signals, out.ReasonCounts,
	)
	return out
}
