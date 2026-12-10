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
	p46DefaultMinRoomATR  = 2.5

	// Stage 2 pre-LLM strike-zone bounds (tighter than P43 Playbook-B
	// ceiling so the LLM only sees actionable pullback / retest setups).
	p46LongDistMin  = -0.60
	p46LongDistMax  = 1.00
	p46LongRSI1hMax = 72.0

	p46ShortDistMin  = -0.60
	p46ShortDistMax  = 0.60
	p46ShortRSI1hMin = 28.0

	// BTC flash-dump detection threshold on 15m bars.
	p46BTCFlashDumpATR = 1.5

	// Pivot barrier search lookbacks in completed HTF bars (F-03). If the
	// available series for either HTF is shorter than its lookback, RoomATR
	// is unknown (roomOK=false) and Stage 2 fails closed.
	p46RoomLookback1hBars = 48
	p46RoomLookback4hBars = 24
)

type btcRegimeResult struct {
	Known      bool
	AllowLong  bool
	AllowShort bool
	Reason     string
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

	// 1. 15m flash-dump / flash-pump guard (last completed bar and forming bar).
	lastDone := bars15[len(bars15)-2]
	forming := bars15[len(bars15)-1]
	dropDone := (lastDone.Open - lastDone.Close) / s15.ATR14
	dropForm := (forming.Open - forming.Close) / s15.ATR14
	if dropDone >= p46BTCFlashDumpATR || dropForm >= p46BTCFlashDumpATR {
		res.AllowLong = false
		res.Reason = "btc_15m_flash_dump"
		return res
	}
	pumpDone := (lastDone.Close - lastDone.Open) / s15.ATR14
	pumpForm := (forming.Close - forming.Open) / s15.ATR14
	if pumpDone >= p46BTCFlashDumpATR || pumpForm >= p46BTCFlashDumpATR {
		res.AllowShort = false
		res.Reason = "btc_15m_flash_pump"
		return res
	}

	// 2. 4h & 1h bearish alignment freezes altcoin longs; strong bullish
	// alignment freezes altcoin shorts only when 1h is surging (>+1.0%).
	if b4 && b1 {
		res.AllowLong = false
		res.Reason = "btc_htf_bearish"
		return res
	}
	if u4 && u1 && btc.PriceChange1h >= 1.0 {
		res.AllowShort = false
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

// shortHTFAligned reports whether 1h structure admits a Stage-2 short (F-05):
// either full 1h bearish alignment (price < EMA20 < EMA50) OR price below
// 1h EMA20 (admitting exhausted-rally distribution rollovers on a weak retest,
// where 1h EMA20 has not yet crossed below 1h EMA50).
func shortHTFAligned(price float64, s1 *market.TimeframeSeriesData) (bool, bool) {
	if s1 == nil || price <= 0 || len(s1.EMA20Values) == 0 {
		return false, false
	}
	e20 := s1.EMA20Values[len(s1.EMA20Values)-1]
	if e20 <= 0 {
		return false, false
	}
	if bear, ok := tfBearishAlignment(price, s1); ok && bear {
		return true, true
	}
	return price < e20, true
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

// computeRoomAndSqueeze computes two Stage 2 quality metrics (F-03):
//   - roomATR: distance from CurrentPrice to the NEAREST opposing 1h/4h
//     5-bar swing pivot (pivot high >= price for longs, pivot low <= price
//     for shorts), in primary-TF ATR14 units. Uses un-truncated FullKlines
//     when available and returns ok=false when either HTF series is missing,
//     shorter than its required lookback, or has no opposing swing pivot
//     (never fabricating a blue-sky fallback).
//   - squeezeRatio: average range (High-Low) of the last 3 completed
//     primary-TF bars divided by primary-TF ATR14. Values in [0.55, 0.85]
//     indicate healthy pre-impulse compression.
func computeRoomAndSqueeze(data *market.Data, checks *primaryChecks, side string) (roomATR float64, squeezeRatio float64, ok bool) {
	if data == nil || checks == nil || !checks.OK || checks.ATR14 <= 0 || data.CurrentPrice <= 0 {
		return 0, 0, false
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
		return 0, squeezeRatio, false
	}
	bars1h := completedBarsForChecks(s1)
	bars4h := completedBarsForChecks(s4)
	if len(bars1h) < p46RoomLookback1hBars || len(bars4h) < p46RoomLookback4hBars {
		return 0, squeezeRatio, false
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
		return 0, squeezeRatio, false
	}
	return nearestDist, squeezeRatio, true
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
		if !regime.AllowLong || !regime.AllowShort {
			logger.Infof("🚦 [P46-2] BTC regime gate active (%s, known=%v): allow_long=%v, allow_short=%v",
				regime.Reason, regime.Known, regime.AllowLong, regime.AllowShort)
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

		// 1. BTC Regime gate (applies to altcoins; BTC itself is exempt).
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

		// 2. Pre-LLM structural & extension gate.
		if side == "long" {
			if !checks.HTFOK || !checks.Aligned4h || !checks.Aligned1h {
				recordCandidateDrop(ctx, coin.Symbol, "p46_htf_misaligned")
				continue
			}
			if checks.DistATR < p46LongDistMin || checks.DistATR > p46LongDistMax {
				recordCandidateDrop(ctx, coin.Symbol, "p46_extension")
				continue
			}
			if checks.RSI1h > p46LongRSI1hMax {
				recordCandidateDrop(ctx, coin.Symbol, "p46_1h_overbought")
				continue
			}
			if checks.VolRatio >= p43ChaseVolMin && checks.VolRatio < p43ChaseVolMax && checks.DistATR > p43ChaseDistMin {
				recordCandidateDrop(ctx, coin.Symbol, "p46_chasing_vol")
				continue
			}
		} else {
			// Short (F-05): admit either full 1h bearish alignment OR price
			// below 1h EMA20 (exhausted-rally distribution breakdown retest).
			s1 := data.TimeframeData["1h"]
			shortOK, ok1 := shortHTFAligned(data.CurrentPrice, s1)
			if !ok1 || !shortOK {
				recordCandidateDrop(ctx, coin.Symbol, "p46_htf_misaligned")
				continue
			}
			if checks.DistATR < p46ShortDistMin || checks.DistATR > p46ShortDistMax {
				recordCandidateDrop(ctx, coin.Symbol, "p46_extension")
				continue
			}
			if checks.RSI1h > 0 && checks.RSI1h < p46ShortRSI1hMin {
				recordCandidateDrop(ctx, coin.Symbol, "p46_1h_oversold")
				continue
			}
		}

		// 3. Room-to-Run gate (F-03): fail closed on unknown room, and require
		// unobstructed room >= minRoomATR to reach +1.0R+.
		roomATR, squeezeRatio, roomOK := computeRoomAndSqueeze(data, checks, side)
		if !roomOK {
			recordCandidateDrop(ctx, coin.Symbol, "p46_room_unknown")
			continue
		}
		if roomATR < minRoomATR {
			recordCandidateDrop(ctx, coin.Symbol, "p46_low_room_atr")
			continue
		}

		// 4. Strike-zone readiness score:
		//    - Proximity to EMA20 (sweet spot around +0.15 ATR for longs, -0.15 ATR for shorts)
		//    - Unobstructed RoomATR (capped at 5.0 ATR)
		//    - Volatility contraction sweet spot (0.55..0.85)
		//    - Quiet pullback volume bonus (VolRatio < 1.0)
		targetDist := 0.15
		if side == "short" {
			targetDist = -0.15
		}
		proxScore := math.Max(0, 1.0-math.Abs(checks.DistATR-targetDist)/1.0) * 40.0
		roomScore := math.Min(roomATR, 5.0) / 5.0 * 35.0
		squeezeScore := 0.0
		if squeezeRatio >= 0.55 && squeezeRatio <= 0.85 {
			squeezeScore = 15.0
		} else if squeezeRatio > 0.40 && squeezeRatio < 1.05 {
			squeezeScore = 7.0
		}
		volBonus := 0.0
		if checks.VolRatio > 0 && checks.VolRatio < 1.0 {
			volBonus = 10.0
		}
		survivors = append(survivors, scoredCandidate{
			coin:  coin,
			score: proxScore + roomScore + squeezeScore + volBonus,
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
	if cfg == nil || !cfg.CoinSource.AI500FunnelEnabled || !cfg.Indicators.EnableQuantData {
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
