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
	p46DefaultPromptLimit = 6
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
)

type btcRegimeResult struct {
	Known      bool
	AllowLong  bool
	AllowShort bool
	Reason     string
}

// evaluateBTCRegime assesses whether BTC's higher-timeframe trend and
// short-term impulse allow altcoin longs / shorts (P46-2).
// Fails open (allows both) when BTC market data is unavailable so a
// missing BTC fetch cannot silently freeze the entire engine.
func evaluateBTCRegime(btc *market.Data) btcRegimeResult {
	if btc == nil || btc.CurrentPrice <= 0 {
		return btcRegimeResult{Known: false, AllowLong: true, AllowShort: true}
	}
	res := btcRegimeResult{Known: true, AllowLong: true, AllowShort: true}

	// 1. 15m flash-dump / flash-pump guard.
	if s15, ok := btc.TimeframeData["15m"]; ok && s15 != nil && s15.ATR14 > 0 && len(s15.Klines) >= 3 {
		// Inspect the last completed bar and the forming bar.
		lastDone := s15.Klines[len(s15.Klines)-2]
		forming := s15.Klines[len(s15.Klines)-1]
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
	}

	// 2. 4h & 1h bearish alignment freezes altcoin longs; strong bullish
	// alignment freezes altcoin shorts only when 1h is surging (>+1.0%).
	s4, ok4 := btc.TimeframeData["4h"]
	s1, ok1 := btc.TimeframeData["1h"]
	if ok4 && ok1 && s4 != nil && s1 != nil {
		b4, okA := tfBearishAlignment(btc.CurrentPrice, s4)
		b1, okB := tfBearishAlignment(btc.CurrentPrice, s1)
		if okA && okB && b4 && b1 {
			res.AllowLong = false
			res.Reason = "btc_htf_bearish"
			return res
		}
		u4, okC := tfAlignment(btc.CurrentPrice, s4)
		u1, okD := tfAlignment(btc.CurrentPrice, s1)
		if okC && okD && u4 && u1 && btc.PriceChange1h >= 1.0 {
			res.AllowShort = false
			res.Reason = "btc_htf_bull_surge"
			return res
		}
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

// computeRoomAndSqueeze computes two Stage 2 quality metrics:
//   - roomATR: distance from CurrentPrice to the nearest opposing 1h/4h
//     recent extreme (high for longs, low for shorts), in primary-TF ATR14
//     units. When price is already at/above the 1h lookback high (blue-sky
//     breakout), roomATR falls back to 4h high, or returns (4.0, true) when
//     above both.
//   - squeezeRatio: average range (High-Low) of the last 3 completed
//     primary-TF bars divided by primary-TF ATR14. Values in [0.55, 0.85]
//     indicate healthy pre-impulse compression.
func computeRoomAndSqueeze(data *market.Data, checks *primaryChecks, side string) (roomATR float64, squeezeRatio float64, ok bool) {
	if data == nil || checks == nil || !checks.OK || checks.ATR14 <= 0 || data.CurrentPrice <= 0 {
		return 0, 0, false
	}

	// Squeeze ratio from primary TF completed bars.
	if ps, hasP := data.TimeframeData[checks.Timeframe]; hasP && ps != nil && len(ps.Klines) >= 5 {
		completed := ps.Klines[:len(ps.Klines)-1]
		tail := completed[len(completed)-3:]
		sumRange := 0.0
		for _, b := range tail {
			sumRange += math.Max(0, b.High-b.Low)
		}
		squeezeRatio = (sumRange / float64(len(tail))) / checks.ATR14
	}

	isShort := strings.EqualFold(side, "short")
	price := data.CurrentPrice

	// Find nearest opposing HTF barrier from 1h (up to 48 bars) and 4h (up to 24 bars).
	nearestDist := math.Inf(1)
	foundBarrier := false
	checkTF := func(tf string, maxBars int) {
		s, exists := data.TimeframeData[tf]
		if !exists || s == nil || len(s.Klines) < 4 {
			return
		}
		bars := s.Klines[:len(s.Klines)-1]
		if len(bars) > maxBars {
			bars = bars[len(bars)-maxBars:]
		}
		if !isShort {
			hi := bars[0].High
			for _, b := range bars[1:] {
				if b.High > hi {
					hi = b.High
				}
			}
			// Ignore trivial micro-overlap within 0.15 ATR (already breaking out).
			if hi > price+0.15*checks.ATR14 {
				d := (hi - price) / checks.ATR14
				if d < nearestDist {
					nearestDist = d
					foundBarrier = true
				}
			}
		} else {
			lo := bars[0].Low
			for _, b := range bars[1:] {
				if b.Low < lo {
					lo = b.Low
				}
			}
			if lo > 0 && lo < price-0.15*checks.ATR14 {
				d := (price - lo) / checks.ATR14
				if d < nearestDist {
					nearestDist = d
					foundBarrier = true
				}
			}
		}
	}

	checkTF("1h", 48)
	checkTF("4h", 24)

	if !foundBarrier {
		// Unobstructed blue-sky breakout / breakdown past recent 1h/4h extremes.
		return 4.0, squeezeRatio, true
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

// applyP46Stage2Funnel runs the P46-2 Stage 2 pre-LLM structural filter,
// RoomATR gate, BTC regime gate, and strike-zone readiness ranking on
// ctx.CandidateCoins. No-op when AI500FunnelEnabled is false.
func applyP46Stage2Funnel(ctx *Context, engine *StrategyEngine) {
	if ctx == nil || engine == nil {
		return
	}
	cfg := engine.GetConfig()
	if !cfg.CoinSource.AI500FunnelEnabled || len(ctx.CandidateCoins) == 0 {
		return
	}

	_, promptLimit, minRoomATR := resolveP46FunnelLimits(cfg.CoinSource)
	primaryTF := resolvePrimaryTimeframe(cfg.Indicators.Klines)

	var regime btcRegimeResult
	if cfg.CoinSource.AI500FunnelBTCRegimeGate {
		regime = evaluateBTCRegime(ctx.MarketDataMap["BTCUSDT"])
		if regime.Known && (!regime.AllowLong || !regime.AllowShort) {
			logger.Infof("🚦 [P46-2] BTC regime gate active (%s): allow_long=%v, allow_short=%v",
				regime.Reason, regime.AllowLong, regime.AllowShort)
		}
	} else {
		regime = btcRegimeResult{AllowLong: true, AllowShort: true}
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
			// Short: require 1h bearish alignment (or price below 1h EMA20).
			s1 := data.TimeframeData["1h"]
			bear1h, ok1 := tfBearishAlignment(data.CurrentPrice, s1)
			if !ok1 || !bear1h {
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

		// 3. Room-to-Run gate: ensure unobstructed room to reach +1.0R+.
		roomATR, squeezeRatio, roomOK := computeRoomAndSqueeze(data, checks, side)
		if roomOK && roomATR < minRoomATR {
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
}
