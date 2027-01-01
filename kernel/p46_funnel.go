package kernel

import (
	"math"
	"nofx/logger"
	"nofx/market"
	"nofx/store"
	"sort"
	"strings"
)

// ============================================================================
// P46-2: Stage 2 Pre-LLM Structure, Room-to-Run & BTC Regime Funnel
//
// Runs after concurrent multi-timeframe Kline fetching when
// CoinSourceConfig.AI500FunnelEnabled is true. Pre-filters Stage 1
// survivors against deterministic structural rules, unobstructed HTF
// room (RoomATR), and BTC regime before building the LLM prompt, then
// ranks survivors by strike-zone readiness and truncates to
// AI500FunnelPromptLimit (default 6).
// ============================================================================

const (
	p46DefaultStage1Limit = 35
	p46DefaultPromptLimit = store.DefaultAI500FunnelPromptLimit
	// Default unobstructed HTF room floor in primary-TF ATR14 units, paired
	// with p46DefaultMinRoomR so tight compressed pullbacks are not required
	// to clear 2.5 ATR while setups still require >= 1.35R of unobstructed
	// structure before the nearest 1h/4h opposing pivot (clearing the +1.0R
	// protector trigger net of ~0.18R round-trip friction and pre-pivot
	// front-running).
	p46DefaultMinRoomATR = 1.25
	p46DefaultMinRoomR   = 1.35

	// Stage 2 pre-LLM strike-zone bounds: symmetric across sides and
	// reconciled with Stage 1's [-1.5%, +3.5%] 1h momentum corridor and
	// P43 H3's [-0.80, +1.80] ATR kernel bounds.
	p46LongDistMin  = -0.80
	p46LongDistMax  = 1.35
	p46LongRSI1hMax = 72.0

	p46ShortDistMin  = -1.35
	p46ShortDistMax  = 0.80
	p46ShortRSI1hMin = 28.0

	// BTC flash-dump / flash-pump hard safety threshold on 15m bars.
	p46BTCFlashDumpATR = 1.5

	// Consolidated BTC HTF caution tightening: when BTC is in dual 1h+4h
	// counter-regime, Stage 2 raises the effective room/score bar and
	// requires relative-strength HTF alignment instead of stacking a second
	// unconditional hard kill on top of the alt's own structure checks.
	p46BTCCautionRoomMult = 1.20
	p46BTCCautionMinScore = 55.0

	// Readiness score budget (100 points total, coherent with p46BTCCautionMinScore = 55):
	//   - HTF alignment quality:       0..28
	//   - Corridor position/proximity: 0..30 (trapezoid plateau on [0.60, 1.10] signed ATR)
	//   - Unobstructed HTF room:       0..30 (18 from roomR/3.0 + 12 from roomATR/5.0; 30 if unbounded)
	//   - Pre-impulse squeeze:         0..12
	p46MaxHTFScore     = 28.0
	p46MaxRoomScore    = 30.0
	p46MaxRoomRScore   = 18.0
	p46MaxRoomATRScore = 12.0
	p46MaxSqueezeScore = 12.0

	// Signed DistATR trapezoid anchors for Stage 2 corridor scoring (long: +DistATR,
	// short: -DistATR over [-0.80, +1.35]). Peaks across [0.60, 1.10] ATR rather
	// than inside the sub-0.60 ATR chop zone, with a non-zero floor so bucket
	// preference acts as a tie-breaker rather than a hidden hard gate.
	p46ProxPeakMinATR = 0.60
	p46ProxPeakMaxATR = 1.10
	p46ProxFloorScore = 12.0
	p46ProxPeakScore  = 30.0
	p46ProxCeilScore  = 20.0

	// Stage 2 minimal right-side 15m trigger thresholds (completed bars only):
	//   - Longs require close > open OR close within the upper 60% of bar range
	//     ((High - Close) <= 0.60 * (High - Low)), and NOT a bearish breakdown
	//     bar (Close < Open with range or body > 1.20 * ATR14).
	//   - Shorts mirror symmetrically.
	p46TriggerCloseRangeFrac = 0.60
	p46TriggerBreakdownATR   = 1.20

	// Pivot barrier search lookbacks in completed HTF bars (F-03). If the
	// available series for either HTF is shorter than its lookback, RoomATR
	// is unknown (roomOK=false) and Stage 2 fails closed.
	p46RoomLookback1hBars = 48
	p46RoomLookback4hBars = 24
)

type btcRegimeResult struct {
	Known        bool
	AllowLong    bool
	AllowShort   bool
	CautionLong  bool
	CautionShort bool
	Reason       string
}

// seriesBarsForChecks returns the un-truncated fetched kline series when
// available (populated by market.calculateTimeframeSeries), falling back to
// the prompt-sliced Klines for synthetic in-memory fixtures.
func seriesBarsForChecks(s *market.TimeframeSeriesData) []market.KlineBar {
	if s == nil {
		return nil
	}
	if len(s.FullKlines) > 0 {
		return s.FullKlines
	}
	return s.Klines
}

// completedBarsForChecks strips the final still-forming bar from a timeframe series.
func completedBarsForChecks(s *market.TimeframeSeriesData) []market.KlineBar {
	bars := seriesBarsForChecks(s)
	if len(bars) < 2 {
		return nil
	}
	return bars[:len(bars)-1]
}

// evaluateBTCRegime assesses whether BTC's higher-timeframe trend and
// short-term impulse allow altcoin longs / shorts (P46-2, F-08).
// Fails CLOSED when BTC market data or required 15m/1h/4h timeframe data
// is unavailable so an omitted timeframe never silently passes the gate.
func evaluateBTCRegime(btc *market.Data) btcRegimeResult {
	if btc == nil || btc.CurrentPrice <= 0 {
		return btcRegimeResult{Known: false, AllowLong: false, AllowShort: false, Reason: "unavailable"}
	}

	s15, ok15 := btc.TimeframeData["15m"]
	bars15 := seriesBarsForChecks(s15)
	if !ok15 || s15 == nil || s15.ATR14 <= 0 || len(bars15) < 3 {
		return btcRegimeResult{Known: false, AllowLong: false, AllowShort: false, Reason: "unavailable"}
	}

	s4, ok4 := btc.TimeframeData["4h"]
	s1, ok1 := btc.TimeframeData["1h"]
	if !ok4 || !ok1 || s4 == nil || s1 == nil {
		return btcRegimeResult{Known: false, AllowLong: false, AllowShort: false, Reason: "unavailable"}
	}
	b4, okA := tfBearishAlignment(btc.CurrentPrice, s4)
	b1, okB := tfBearishAlignment(btc.CurrentPrice, s1)
	u4, okC := tfAlignment(btc.CurrentPrice, s4)
	u1, okD := tfAlignment(btc.CurrentPrice, s1)
	if !okA || !okB || !okC || !okD {
		return btcRegimeResult{Known: false, AllowLong: false, AllowShort: false, Reason: "unavailable"}
	}

	res := btcRegimeResult{Known: true, AllowLong: true, AllowShort: true}

	// 1. 15m flash-dump / flash-pump hard safety guard (last completed bar and forming bar).
	lastDone := bars15[len(bars15)-2]
	forming := bars15[len(bars15)-1]
	dropDone := (lastDone.Open - lastDone.Close) / s15.ATR14
	dropForm := (forming.Open - forming.Close) / s15.ATR14
	if dropDone >= p46BTCFlashDumpATR || dropForm >= p46BTCFlashDumpATR {
		res.AllowLong = false
		res.Reason = "btc_15m_flash_dump"
		if u4 && u1 && btc.PriceChange1h >= 1.0 {
			res.CautionShort = true
		}
		return res
	}
	pumpDone := (lastDone.Close - lastDone.Open) / s15.ATR14
	pumpForm := (forming.Close - forming.Open) / s15.ATR14
	if pumpDone >= p46BTCFlashDumpATR || pumpForm >= p46BTCFlashDumpATR {
		res.AllowShort = false
		res.Reason = "btc_15m_flash_pump"
		if b4 && b1 {
			res.CautionLong = true
		}
		return res
	}

	// 2. Consolidated HTF headwind caution: 4h & 1h bearish alignment tightens
	// altcoin long requirements rather than stacking a second unconditional hard
	// kill; strong bullish alignment + 1h surge (>= +1.0%) tightens altcoin shorts.
	if b4 && b1 {
		res.CautionLong = true
		res.Reason = "btc_htf_bearish"
		return res
	}
	if u4 && u1 && btc.PriceChange1h >= 1.0 {
		res.CautionShort = true
		res.Reason = "btc_htf_bull_surge"
		return res
	}

	return res
}

// tfBearishAlignment reports whether price sits below EMA20 and EMA20
// sits below EMA50 on the given timeframe series.
func tfBearishAlignment(price float64, s *market.TimeframeSeriesData) (bool, bool) {
	if s == nil || price <= 0 {
		return false, false
	}
	n20, n50 := len(s.EMA20Values), len(s.EMA50Values)
	if n20 == 0 || n50 == 0 {
		return false, false
	}
	e20, e50 := s.EMA20Values[n20-1], s.EMA50Values[n50-1]
	if e20 <= 0 || e50 <= 0 {
		return false, false
	}
	return price < e20 && e20 < e50, true
}

type funnelHTFResult struct {
	OK           bool
	HardBlocked  bool
	HasAlignedTF bool
	Counter4h    bool
	Score        float64 // [0, p46MaxHTFScore]
}

// htfTimeframeState classifies one higher timeframe ("1h" or "4h") for the
// candidate's side with exact long/short structural symmetry:
//   - Full alignment (price > EMA20 > EMA50 for long; price < EMA20 < EMA50 for short): aligned=true, unit=1.00
//   - Full counter-alignment (price < EMA20 < EMA50 for long; price > EMA20 > EMA50 for short): counter=true, unit=0.00
//   - Constructive pullback/bounce in intact EMA trend (EMA20 > EMA50 with price <= EMA20 for long; mirror for short): unit=0.65
//   - Early recovery / distribution rollover (price > EMA20 with EMA20 <= EMA50 for long; mirror for short): unit=0.45
func htfTimeframeState(price float64, s *market.TimeframeSeriesData, isShort bool) (aligned, counter bool, unit float64, ok bool) {
	if s == nil || price <= 0 {
		return false, false, 0, false
	}
	n20, n50 := len(s.EMA20Values), len(s.EMA50Values)
	if n20 == 0 || n50 == 0 {
		return false, false, 0, false
	}
	e20, e50 := s.EMA20Values[n20-1], s.EMA50Values[n50-1]
	if e20 <= 0 || e50 <= 0 {
		return false, false, 0, false
	}
	if !isShort {
		if price > e20 && e20 > e50 {
			return true, false, 1.00, true
		}
		if price < e20 && e20 < e50 {
			return false, true, 0.00, true
		}
		if e20 > e50 {
			return false, false, 0.65, true
		}
		if price > e20 {
			return false, false, 0.45, true
		}
		return false, false, 0.00, true
	}
	if price < e20 && e20 < e50 {
		return true, false, 1.00, true
	}
	if price > e20 && e20 > e50 {
		return false, true, 0.00, true
	}
	if e20 < e50 {
		return false, false, 0.65, true
	}
	if price < e20 {
		return false, false, 0.45, true
	}
	return false, false, 0.00, true
}

// evaluateFunnelHTF evaluates 1h and 4h alignment for Stage 2:
//   - Fails closed (OK=false) when 1h or 4h checks/EMAs are unavailable.
//   - Hard-blocks ONLY when BOTH 1h and 4h are in full counter-alignment
//     (both bearish against a long, or both bullish against a short).
//   - Grades partial vs full multi-timeframe alignment continuously into
//     [0, p46MaxHTFScore] for Stage 2 readiness ranking.
func evaluateFunnelHTF(data *market.Data, checks *primaryChecks, side string) funnelHTFResult {
	if data == nil || checks == nil || !checks.HTFOK || data.CurrentPrice <= 0 {
		return funnelHTFResult{OK: false}
	}
	s1, ok1 := data.TimeframeData["1h"]
	s4, ok4 := data.TimeframeData["4h"]
	if !ok1 || !ok4 || s1 == nil || s4 == nil {
		return funnelHTFResult{OK: false}
	}
	isShort := strings.EqualFold(side, "short")
	a1, c1, u1, valid1 := htfTimeframeState(data.CurrentPrice, s1, isShort)
	a4, c4, u4, valid4 := htfTimeframeState(data.CurrentPrice, s4, isShort)
	if !valid1 || !valid4 {
		return funnelHTFResult{OK: false}
	}
	return funnelHTFResult{
		OK:           true,
		HardBlocked:  c1 && c4,
		HasAlignedTF: a1 || a4,
		Counter4h:    c4,
		Score:        p46MaxHTFScore * (0.55*u4 + 0.45*u1),
	}
}

// nearestOpposingPivotHigh returns the distance (hi - price) to the NEAREST
// 5-bar swing pivot high at or above price across completed bars, using the
// same 5-bar fractal criterion as recentPivotHigh in p42_checks.go (F-03).
func nearestOpposingPivotHigh(bars []market.KlineBar, price float64) (float64, bool) {
	nearest := math.Inf(1)
	found := false
	for i := 2; i <= len(bars)-3; i++ {
		hi := bars[i].High
		if hi > bars[i-1].High && hi > bars[i-2].High && hi >= bars[i+1].High && hi >= bars[i+2].High {
			if hi >= price {
				if d := hi - price; d < nearest {
					nearest = d
					found = true
				}
			}
		}
	}
	return nearest, found
}

// nearestOpposingPivotLow mirrors nearestOpposingPivotHigh for shorts,
// returning the distance (price - lo) to the NEAREST 5-bar swing pivot low
// at or below price across completed bars (F-03).
func nearestOpposingPivotLow(bars []market.KlineBar, price float64) (float64, bool) {
	nearest := math.Inf(1)
	found := false
	for i := 2; i <= len(bars)-3; i++ {
		lo := bars[i].Low
		if lo > 0 && lo < bars[i-1].Low && lo < bars[i-2].Low && lo <= bars[i+1].Low && lo <= bars[i+2].Low {
			if lo <= price {
				if d := price - lo; d < nearest {
					nearest = d
					found = true
				}
			}
		}
	}
	return nearest, found
}

// computeRoomAndSqueeze computes Stage 2 room-to-run and volatility squeeze metrics (F-03):
//   - roomATR: distance from CurrentPrice to the NEAREST opposing 1h/4h
//     5-bar swing pivot (pivot high >= price for longs, pivot low <= price
//     for shorts), in primary-TF ATR14 units. Uses un-truncated FullKlines
//     when available.
//   - unbounded: true when BOTH 1h (>=48 completed bars) and 4h (>=24
//     completed bars) lookbacks are present, valid, and contain NO opposing
//     5-bar swing pivot ahead of price (genuine blue-sky breakout for longs,
//     or unobstructed breakdown below all recent support pivots for shorts).
//     In that case ok=true, unbounded=true, and roomATR=+Inf.
//   - ok: false ONLY when required inputs or HTF kline series are missing or
//     shorter than p46RoomLookback1hBars / p46RoomLookback4hBars (Stage 2
//     fails closed as p46_room_unknown).
//   - squeezeRatio: average range (High-Low) of the last 3 completed
//     primary-TF bars divided by primary-TF ATR14. Values in [0.55, 0.85]
//     indicate healthy pre-impulse compression.
func computeRoomAndSqueeze(data *market.Data, checks *primaryChecks, side string) (roomATR float64, squeezeRatio float64, unbounded bool, ok bool) {
	if data == nil || checks == nil || !checks.OK || checks.ATR14 <= 0 || data.CurrentPrice <= 0 {
		return 0, 0, false, false
	}

	// Squeeze ratio from primary TF completed bars.
	if ps, hasP := data.TimeframeData[checks.Timeframe]; hasP && ps != nil {
		if completed := completedBarsForChecks(ps); len(completed) >= 4 {
			tail := completed[len(completed)-3:]
			sumRange := 0.0
			for _, b := range tail {
				sumRange += math.Max(0, b.High-b.Low)
			}
			squeezeRatio = (sumRange / float64(len(tail))) / checks.ATR14
		}
	}

	s1, has1 := data.TimeframeData["1h"]
	s4, has4 := data.TimeframeData["4h"]
	if !has1 || !has4 || s1 == nil || s4 == nil {
		return 0, squeezeRatio, false, false
	}
	bars1h := completedBarsForChecks(s1)
	bars4h := completedBarsForChecks(s4)
	if len(bars1h) < p46RoomLookback1hBars || len(bars4h) < p46RoomLookback4hBars {
		return 0, squeezeRatio, false, false
	}
	bars1h = bars1h[len(bars1h)-p46RoomLookback1hBars:]
	bars4h = bars4h[len(bars4h)-p46RoomLookback4hBars:]

	isShort := strings.EqualFold(side, "short")
	price := data.CurrentPrice

	nearestDist := math.Inf(1)
	foundBarrier := false
	checkBars := func(bars []market.KlineBar) {
		var dist float64
		var found bool
		if !isShort {
			dist, found = nearestOpposingPivotHigh(bars, price)
		} else {
			dist, found = nearestOpposingPivotLow(bars, price)
		}
		if found {
			dATR := dist / checks.ATR14
			if dATR < nearestDist {
				nearestDist = dATR
				foundBarrier = true
			}
		}
	}

	checkBars(bars1h)
	checkBars(bars4h)

	if !foundBarrier {
		return math.Inf(1), squeezeRatio, true, true
	}
	return nearestDist, squeezeRatio, false, true
}

// computeProximityScore evaluates signed primary-TF EMA20 distance
// (+DistATR for longs, -DistATR for shorts) inside [-0.80, +1.35] ATR using
// a trapezoid plateau on [0.60, 1.10] ATR (30 pts), a gentle ramp across
// [-0.80, 0.60) (12..30 pts, de-prioritizing the sub-0.60 ATR chop zone
// without hard-gating pullbacks), and a modest taper across (1.10, 1.35]
// (30..20 pts approaching the extension boundary).
func computeProximityScore(distATR float64, side string) float64 {
	signedDist := distATR
	if strings.EqualFold(side, "short") {
		signedDist = -distATR
	}
	if signedDist < p46LongDistMin || signedDist > p46LongDistMax {
		return 0
	}
	if signedDist < p46ProxPeakMinATR {
		span := p46ProxPeakMinATR - p46LongDistMin
		return p46ProxFloorScore + (p46ProxPeakScore-p46ProxFloorScore)*(signedDist-p46LongDistMin)/span
	}
	if signedDist <= p46ProxPeakMaxATR {
		return p46ProxPeakScore
	}
	span := p46LongDistMax - p46ProxPeakMaxATR
	return p46ProxPeakScore - (p46ProxPeakScore-p46ProxCeilScore)*(signedDist-p46ProxPeakMaxATR)/span
}

// evaluateRightSideTrigger enforces a minimal completed-bar right-side trigger
// so Stage 2 does not pass coins in active 15m free-fall through the position box:
//   - Uses ONLY completed bars (completedBarsForChecks strips the forming bar).
//   - Prefers the "15m" series and its ATR14; falls back to checks.Timeframe
//     only when "15m" is not configured in TimeframeData.
//   - Longs: last completed candle closes green (Close > Open) OR in the upper
//     60% of its range ((High - Close) <= 0.60 * range), AND is not a bearish
//     breakdown candle (Close < Open with range > 1.20*ATR14 or downside body
//     (Open - Close) > 1.20*ATR14).
//   - Shorts: exact symmetric mirror (closes red OR in the lower 60% of range,
//     and is not a bullish breakout candle > 1.20*ATR14 to the upside).
func evaluateRightSideTrigger(data *market.Data, checks *primaryChecks, side string) bool {
	if data == nil || checks == nil {
		return false
	}
	ts, has15m := data.TimeframeData["15m"]
	var atr float64
	if has15m || checks.Timeframe == "15m" {
		if ts == nil || ts.ATR14 <= 0 {
			return false
		}
		atr = ts.ATR14
	} else {
		var ok bool
		ts, ok = data.TimeframeData[checks.Timeframe]
		if !ok || ts == nil || checks.ATR14 <= 0 {
			return false
		}
		atr = checks.ATR14
	}
	completed := completedBarsForChecks(ts)
	if len(completed) == 0 {
		return false
	}
	b := completed[len(completed)-1]
	if b.High <= 0 || b.Low <= 0 || b.High < b.Low {
		return false
	}
	barRange := b.High - b.Low
	isShort := strings.EqualFold(side, "short")
	if !isShort {
		closeOK := b.Close > b.Open || (barRange > 0 && (b.High-b.Close) <= p46TriggerCloseRangeFrac*barRange)
		isBreakdown := b.Close < b.Open && (barRange > p46TriggerBreakdownATR*atr || (b.Open-b.Close) > p46TriggerBreakdownATR*atr)
		return closeOK && !isBreakdown
	}
	closeOK := b.Close < b.Open || (barRange > 0 && (b.Close-b.Low) <= p46TriggerCloseRangeFrac*barRange)
	isBreakout := b.Close > b.Open && (barRange > p46TriggerBreakdownATR*atr || (b.Close-b.Open) > p46TriggerBreakdownATR*atr)
	return closeOK && !isBreakout
}

// computeStructuralStopATR derives the candidate's primary-timeframe structural
// stop distance (1.0R) in primary-TF ATR14 units:
//   - Longs: (CurrentPrice - SwingLow) / ATR14 when checks.SwingLow sits below
//     CurrentPrice; if the forming bar slightly undercut the latest 5-bar
//     fractal low, scans completed primary-TF bars for the most recent 5-bar
//     pivot low strictly below CurrentPrice (falling back to the lowest low of
//     the last 12 completed bars if strictly below CurrentPrice).
//   - Shorts: exact mirror using SwingHigh above CurrentPrice.
//
// Returns ok=false when price has broken past all recent 12-bar primary-TF
// opposing structure (no valid positive structural stop exists).
func computeStructuralStopATR(data *market.Data, checks *primaryChecks, side string) (float64, bool) {
	if data == nil || checks == nil || !checks.OK || checks.ATR14 <= 0 || data.CurrentPrice <= 0 {
		return 0, false
	}
	price := data.CurrentPrice
	isShort := strings.EqualFold(side, "short")
	if !isShort {
		if checks.SwingLow > 0 && checks.SwingLow < price {
			return (price - checks.SwingLow) / checks.ATR14, true
		}
		ps, ok := data.TimeframeData[checks.Timeframe]
		if !ok || ps == nil {
			return 0, false
		}
		completed := completedBarsForChecks(ps)
		if len(completed) < 5 {
			return 0, false
		}
		for i := len(completed) - 3; i >= 2; i-- {
			lo := completed[i].Low
			if lo > 0 && lo < price &&
				lo < completed[i-1].Low && lo < completed[i-2].Low &&
				lo <= completed[i+1].Low && lo <= completed[i+2].Low {
				return (price - lo) / checks.ATR14, true
			}
		}
		start := 0
		if len(completed) > 12 {
			start = len(completed) - 12
		}
		minLo := math.Inf(1)
		for _, b := range completed[start:] {
			if b.Low > 0 && b.Low < minLo {
				minLo = b.Low
			}
		}
		if !math.IsInf(minLo, 1) && minLo < price {
			return (price - minLo) / checks.ATR14, true
		}
		return 0, false
	}

	if checks.SwingHigh > price {
		return (checks.SwingHigh - price) / checks.ATR14, true
	}
	ps, ok := data.TimeframeData[checks.Timeframe]
	if !ok || ps == nil {
		return 0, false
	}
	completed := completedBarsForChecks(ps)
	if len(completed) < 5 {
		return 0, false
	}
	for i := len(completed) - 3; i >= 2; i-- {
		hi := completed[i].High
		if hi > price &&
			hi > completed[i-1].High && hi > completed[i-2].High &&
			hi >= completed[i+1].High && hi >= completed[i+2].High {
			return (hi - price) / checks.ATR14, true
		}
	}
	start := 0
	if len(completed) > 12 {
		start = len(completed) - 12
	}
	maxHi := 0.0
	for _, b := range completed[start:] {
		if b.High > maxHi {
			maxHi = b.High
		}
	}
	if maxHi > price {
		return (maxHi - price) / checks.ATR14, true
	}
	return 0, false
}

// resolveP46FunnelLimits returns the effective Stage 1 coarse limit,
// Stage 2 prompt limit, and minimum RoomATR for a strategy config.
func resolveP46FunnelLimits(cs store.CoinSourceConfig) (stage1Limit, promptLimit int, minRoomATR float64) {
	stage1Limit = cs.AI500FunnelStage1Limit
	if stage1Limit <= 0 {
		stage1Limit = p46DefaultStage1Limit
	}
	promptLimit = cs.AI500FunnelPromptLimit
	if promptLimit <= 0 {
		promptLimit = p46DefaultPromptLimit
	}
	if promptLimit > store.MaxCandidateCoins {
		promptLimit = store.MaxCandidateCoins
	}
	minRoomATR = cs.AI500FunnelMinRoomATR
	if minRoomATR <= 0 {
		minRoomATR = p46DefaultMinRoomATR
	}
	return stage1Limit, promptLimit, minRoomATR
}

// pruneFunnelMarketDataMap removes Stage-2-dropped candidates from
// ctx.MarketDataMap while retaining surviving candidates, open positions, and
// BTCUSDT (which BuildUserPrompt uses for the top BTC market line, F-08).
func pruneFunnelMarketDataMap(ctx *Context) {
	if ctx == nil || len(ctx.MarketDataMap) == 0 {
		return
	}
	keep := make(map[string]bool, len(ctx.CandidateCoins)*2+len(ctx.Positions)*2+1)
	for _, c := range ctx.CandidateCoins {
		keep[c.Symbol] = true
		keep[market.Normalize(c.Symbol)] = true
	}
	for _, p := range ctx.Positions {
		keep[p.Symbol] = true
		keep[market.Normalize(p.Symbol)] = true
	}
	keep["BTCUSDT"] = true
	for sym := range ctx.MarketDataMap {
		if !keep[sym] && !keep[market.Normalize(sym)] {
			delete(ctx.MarketDataMap, sym)
		}
	}
}

// applyP46Stage2Funnel runs the P46-2 Stage 2 pre-LLM structural filter,
// RoomATR gate, BTC regime gate, and strike-zone readiness ranking on
// ctx.CandidateCoins. No-op when AI500FunnelEnabled is false.
func applyP46Stage2Funnel(ctx *Context, engine *StrategyEngine) {
	if ctx == nil || engine == nil {
		return
	}
	cfg := engine.GetConfig()
	if !cfg.CoinSource.AI500FunnelEnabled {
		return
	}
	if len(ctx.CandidateCoins) == 0 {
		pruneFunnelMarketDataMap(ctx)
		return
	}

	_, promptLimit, minRoomATR := resolveP46FunnelLimits(cfg.CoinSource)
	primaryTF := resolvePrimaryTimeframe(cfg.Indicators.Klines)

	var regime btcRegimeResult
	if cfg.CoinSource.AI500FunnelBTCRegimeGate {
		regime = evaluateBTCRegime(ctx.MarketDataMap["BTCUSDT"])
		if !regime.AllowLong || !regime.AllowShort || regime.CautionLong || regime.CautionShort {
			logger.Infof("🚦 [P46-2] BTC regime gate active (%s, known=%v): allow_long=%v (caution=%v), allow_short=%v (caution=%v)",
				regime.Reason, regime.Known, regime.AllowLong, regime.CautionLong, regime.AllowShort, regime.CautionShort)
		}
	} else {
		regime = btcRegimeResult{Known: true, AllowLong: true, AllowShort: true}
	}

	type scoredCandidate struct {
		coin  CandidateCoin
		score float64
		orig  int
	}
	survivors := make([]scoredCandidate, 0, len(ctx.CandidateCoins))

	for idx, coin := range ctx.CandidateCoins {
		data, hasData := ctx.MarketDataMap[coin.Symbol]
		if !hasData || data == nil {
			continue
		}
		side := strings.ToLower(strings.TrimSpace(coin.BoardSide))
		if side == "" {
			side = "long"
		}

		// 1. BTC Regime hard safety gate (15m flash dump / flash pump / unavailable;
		// applies to altcoins, BTC itself is exempt). HTF bearish / bull-surge
		// headwinds are consolidated into post-structure caution tightening below.
		isBTC := market.Normalize(coin.Symbol) == "BTCUSDT"
		if !isBTC {
			if side == "long" && !regime.AllowLong {
				recordCandidateDrop(ctx, coin.Symbol, "p46_btc_regime_"+regime.Reason)
				continue
			}
			if side == "short" && !regime.AllowShort {
				recordCandidateDrop(ctx, coin.Symbol, "p46_btc_regime_"+regime.Reason)
				continue
			}
		}

		checks := computePrimaryChecks(data, primaryTF)
		if checks == nil || !checks.OK {
			recordCandidateDrop(ctx, coin.Symbol, "p46_checks_unavailable")
			continue
		}

		// 2. Pre-LLM HTF structure & symmetric extension gate:
		//    - Hard drop ONLY when BOTH 1h and 4h are counter-aligned against
		//      the trade (or HTF series unavailable). Partial alignment is
		//      scored continuously in step 4.
		htf := evaluateFunnelHTF(data, checks, side)
		if !htf.OK || htf.HardBlocked {
			recordCandidateDrop(ctx, coin.Symbol, "p46_htf_misaligned")
			continue
		}

		if side == "long" {
			if checks.DistATR < p46LongDistMin || checks.DistATR > p46LongDistMax {
				recordCandidateDrop(ctx, coin.Symbol, "p46_extension")
				continue
			}
			if checks.RSI1h > p46LongRSI1hMax {
				recordCandidateDrop(ctx, coin.Symbol, "p46_1h_overbought")
				continue
			}
		} else {
			if checks.DistATR < p46ShortDistMin || checks.DistATR > p46ShortDistMax {
				recordCandidateDrop(ctx, coin.Symbol, "p46_extension")
				continue
			}
			if checks.RSI1h > 0 && checks.RSI1h < p46ShortRSI1hMin {
				recordCandidateDrop(ctx, coin.Symbol, "p46_1h_oversold")
				continue
			}
		}

		// 3. Room-to-Run gate (F-03 + Round 2 blue-sky & 1.35R floor):
		//    - Fail closed (p46_room_unknown) ONLY when HTF series are missing or
		//      shorter than the 48x1h / 24x4h lookback.
		//    - Require a valid positive primary-TF structural stop (stopATR > 0).
		//    - When an opposing HTF pivot exists (!roomUnbounded), require
		//      roomATR >= minRoomATR AND roomR >= p46DefaultMinRoomR (1.35R).
		//      Genuinely unobstructed setups (roomUnbounded=true) pass the room gate.
		roomATR, squeezeRatio, roomUnbounded, roomOK := computeRoomAndSqueeze(data, checks, side)
		if !roomOK {
			recordCandidateDrop(ctx, coin.Symbol, "p46_room_unknown")
			continue
		}
		stopATR, stopOK := computeStructuralStopATR(data, checks, side)
		if !stopOK || stopATR <= 0 {
			recordCandidateDrop(ctx, coin.Symbol, "p46_low_room_atr")
			continue
		}
		roomR := math.Inf(1)
		if !roomUnbounded {
			roomR = roomATR / stopATR
			if roomATR < minRoomATR || roomR < p46DefaultMinRoomR {
				recordCandidateDrop(ctx, coin.Symbol, "p46_low_room_atr")
				continue
			}
		}

		// 3b. Minimal completed-bar right-side 15m trigger gate: reject coins in
		// active 15m decline / breakdown through the position box (longs) or
		// active 15m squeeze / rally (shorts).
		if !evaluateRightSideTrigger(data, checks, side) {
			recordCandidateDrop(ctx, coin.Symbol, "p46_no_trigger")
			continue
		}

		// 4. Strike-zone readiness score (100-point budget, coherent with BTC caution 55):
		//    - HTF alignment quality (0..28: dual alignment > constructive pullback/recovery > partial counter-TF)
		//    - Corridor position trapezoid (0..30: plateau 30 on [0.60, 1.10] signed ATR, 12..30 ramp below 0.60, 30..20 taper to 1.35)
		//    - Unobstructed Room (0..30: 18 pts from roomR capped at 3.0R + 12 pts from roomATR capped at 5.0 ATR; full 30 when unbounded)
		//    - Volatility contraction sweet spot (0..12: [0.55, 0.85] = 12, (0.40, 1.05) = 6)
		proxScore := computeProximityScore(checks.DistATR, side)
		roomScore := p46MaxRoomScore
		if !roomUnbounded {
			roomScore = (math.Min(roomR, 3.0)/3.0)*p46MaxRoomRScore + (math.Min(roomATR, 5.0)/5.0)*p46MaxRoomATRScore
		}
		squeezeScore := 0.0
		if squeezeRatio >= 0.55 && squeezeRatio <= 0.85 {
			squeezeScore = p46MaxSqueezeScore
		} else if squeezeRatio > 0.40 && squeezeRatio < 1.05 {
			squeezeScore = p46MaxSqueezeScore * 0.5
		}
		totalScore := htf.Score + proxScore + roomScore + squeezeScore

		// 5. Consolidated BTC HTF caution tightening: when BTC is in dual 1h+4h
		// counter-regime, admit only genuine relative-strength setups (at least
		// one aligned HTF, non-counter 4h, +20% room headroom unless unbounded,
		// and readiness score >= 55).
		if !isBTC {
			if side == "long" && regime.CautionLong {
				if !htf.HasAlignedTF || htf.Counter4h ||
					(!roomUnbounded && (roomATR < minRoomATR*p46BTCCautionRoomMult || roomR < p46DefaultMinRoomR*p46BTCCautionRoomMult)) ||
					totalScore < p46BTCCautionMinScore {
					recordCandidateDrop(ctx, coin.Symbol, "p46_btc_regime_btc_htf_bearish")
					continue
				}
			}
			if side == "short" && regime.CautionShort {
				if !htf.HasAlignedTF || htf.Counter4h ||
					(!roomUnbounded && (roomATR < minRoomATR*p46BTCCautionRoomMult || roomR < p46DefaultMinRoomR*p46BTCCautionRoomMult)) ||
					totalScore < p46BTCCautionMinScore {
					recordCandidateDrop(ctx, coin.Symbol, "p46_btc_regime_btc_htf_bull_surge")
					continue
				}
			}
		}

		survivors = append(survivors, scoredCandidate{
			coin:  coin,
			score: totalScore,
			orig:  idx,
		})
	}

	sort.Slice(survivors, func(i, j int) bool {
		if survivors[i].score != survivors[j].score {
			return survivors[i].score > survivors[j].score
		}
		return survivors[i].orig < survivors[j].orig
	})

	kept := make([]CandidateCoin, 0, min(len(survivors), promptLimit))
	for i, s := range survivors {
		if i < promptLimit {
			kept = append(kept, s.coin)
		} else {
			recordCandidateDrop(ctx, s.coin.Symbol, "p46_rank_cutoff")
		}
	}

	logger.Infof("🎯 [P46-2] Stage 2 funnel: %d stage-1 candidates -> %d qualified -> %d sent to LLM",
		len(ctx.CandidateCoins), len(survivors), len(kept))
	ctx.CandidateCoins = kept
	pruneFunnelMarketDataMap(ctx)
}

// populateFunnelQuantData fetches QuantData ONLY for the post-Stage-2 surviving
// candidates (and open positions not yet present in ctx.QuantDataMap) when
// AI500FunnelEnabled and EnableQuantData are both active (P46 F-09), avoiding
// ~29 redundant QuantData lookups per cycle on Stage-2-rejected coins.
func populateFunnelQuantData(ctx *Context, engine *StrategyEngine) {
	if ctx == nil || engine == nil {
		return
	}
	cfg := engine.GetConfig()
	if cfg == nil || (!cfg.CoinSource.AI500FunnelEnabled && !cfg.CoinSource.IsAI500FunnelMode()) || !cfg.Indicators.EnableQuantData {
		return
	}
	var missing []string
	seen := make(map[string]bool)
	collect := func(sym string) {
		if sym == "" || seen[sym] {
			return
		}
		if ctx.QuantDataMap != nil {
			if _, ok := ctx.QuantDataMap[sym]; ok {
				return
			}
		}
		seen[sym] = true
		missing = append(missing, sym)
	}
	for _, coin := range ctx.CandidateCoins {
		collect(coin.Symbol)
	}
	for _, pos := range ctx.Positions {
		collect(pos.Symbol)
	}
	if len(missing) == 0 {
		return
	}
	fetched := engine.FetchQuantDataBatch(missing)
	if len(fetched) == 0 {
		return
	}
	if ctx.QuantDataMap == nil {
		ctx.QuantDataMap = fetched
		return
	}
	for k, v := range fetched {
		ctx.QuantDataMap[k] = v
	}
}
