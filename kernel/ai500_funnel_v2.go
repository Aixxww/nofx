package kernel

import (
	"fmt"
	"math"
	"nofx/logger"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"sort"
	"strings"
	"time"
)

// ============================================================================
// Revised AI500 Directional Regime Funnel — Stage 2 Deterministic Gates
//
// Authoritative specification: AI500-FUNNEL-OPUS-REVIEW-0101.md §5.3
// (compressing the 12-gate initial draft to 5 orthogonal hard gates per side
// plus BTC 15m flash safety valve and soft score bonuses; non-gated metrics
// like 4h alignment, ls_div, netflow, taker share are recorded for Stage 3).
//
// ALL THRESHOLDS BELOW ARE [UNVALIDATED] STARTING VALUES requiring historical
// replay calibration (W_cal) and out-of-sample shadow verification (W_OOS).
// ============================================================================

const (
	// Long Stage 2 gate thresholds [UNVALIDATED] (Opus §5.3).
	funnelS2LongDist1hPullbackMin = -0.35  // [UNVALIDATED] L1: EMA20_1h > EMA50_1h && Dist1hATR >= -0.35
	funnelS2LongVol15mMin         = 0.60   // [UNVALIDATED] L2: VolRatio15m >= 0.6
	funnelS2LongVol1hAggMin       = 0.80   // [UNVALIDATED] L2: VolRatio1h_agg >= 0.8
	funnelS2LongDistMin           = 0.20   // [UNVALIDATED] L3: primary strike zone [+0.2, +2.5] ATR
	funnelS2LongDistPullbackMin   = -0.40  // [UNVALIDATED] L3: pullback reclaim zone [-0.4, +0.2) ATR
	funnelS2LongDistMax           = 2.50   // [UNVALIDATED] L3: DistATR15m <= +2.5
	funnelS2LongRSI1hMax          = 80.0   // [UNVALIDATED] L3: RSI1h <= 80
	funnelS2LongOI1hMinPct        = -1.0   // [UNVALIDATED] L4: OI1h >= -1.0%
	funnelS2LongCrowdedFund8hMin  = 0.0002 // [UNVALIDATED] L4: +0.02% / 8h crowding condition
	funnelS2LongCrowdedMom24Min   = 15.0   // [UNVALIDATED] L4: mom24 >= +15% crowding condition
	funnelS2LongCrowdedCLVMin     = 0.95   // [UNVALIDATED] L4: CLV >= 0.95 crowding condition
	funnelS2LongBonusVolMin       = 1.50   // [UNVALIDATED] +0.10 bonus when VolRatio15m >= 1.5
	funnelS2LongBonusTBRMin       = 0.52   // [UNVALIDATED] +0.05 bonus when TakerBuyShare_1h >= 0.52

	// Short Stage 2 thresholds [UNVALIDATED] (Opus §5.3 + FUNNEL-BACKTEST-0101 §5.1/§7.2:
	// S1 remains the sole active short hard gate by default; S2/S3/S5 are demoted to
	// record-only by default; S4 climax veto is removed and recorded as a feature only).
	funnelS2ShortDistMin        = -1.20 // [UNVALIDATED] S2 (record-only by default): DistATR15m >= -1.2
	funnelS2ShortDistMax        = 0.80  // [UNVALIDATED] S2 (record-only by default): DistATR15m <= +0.8
	funnelS2ShortRSI1hMin       = 30.0  // [UNVALIDATED] S2 (record-only by default): RSI1h >= 30
	funnelS2ShortClimaxDistMax  = -0.80 // [UNVALIDATED] S4 feature (no veto): DistATR15m < -0.8 && VolRatio15m >= 2.0
	funnelS2ShortClimaxVolMin   = 2.00  // [UNVALIDATED] S4 feature (no veto): selling climax volume threshold
	funnelS2ShortTriggerHalfBar = 0.50  // [UNVALIDATED] S1: bearish 15m close or lower 50% of range

	// Shared Stage 2 geometry & safety thresholds [UNVALIDATED] (Opus §5.3).
	funnelS2StopPctMin       = 1.50 // [UNVALIDATED] L5/S5: structural stop >= 1.5%
	funnelS2StopPctMax       = 5.00 // [UNVALIDATED] L5/S5: structural stop <= 5.0%
	funnelS2MinRoom4hPct     = 2.50 // [UNVALIDATED] L5/S5: nearest 4h barrier distance >= 2.5% or unbounded
	funnelS2MinRoom4hRR      = 1.20 // S2-1 / G4: nearest 4h barrier distance >= 1.20 * structural stopPct (or unbounded)
	funnelS2BTCFlashATR      = 1.50 // [UNVALIDATED] BTC 15m flash dump/pump safety valve
	funnelS2BonusMajor       = 0.10 // [UNVALIDATED]
	funnelS2BonusMinor       = 0.05 // [UNVALIDATED]
	funnelS2PostStopCooldown = 3 * time.Hour

	// Stage 2 drop reason codes persisted in decision_records.candidate_meta.
	FunnelDropBTCUnavailable     = "funnel_s2_btc_unavailable"
	FunnelDropBTCFlashDump       = "funnel_s2_btc_flash_dump"
	FunnelDropBTCFlashPump       = "funnel_s2_btc_flash_pump"
	FunnelDropPostStopCooldown   = "funnel_s2_post_stop_cooldown"
	FunnelDropChecksUnavailable  = "funnel_s2_checks_unavailable"
	FunnelDropL1Structure        = "funnel_s2_l1_structure"
	FunnelDropL2Volume           = "funnel_s2_l2_volume"
	FunnelDropL3Extension        = "funnel_s2_l3_extension"
	FunnelDropL4OI               = "funnel_s2_l4_oi"
	FunnelDropL5Room             = "funnel_s2_l5_room"
	FunnelDropS1StructureTrigger = "funnel_s2_s1_structure_trigger"
	FunnelDropS2Extension        = "funnel_s2_s2_extension"
	FunnelDropS3OI               = "funnel_s2_s3_oi"
	FunnelDropS4Climax           = "funnel_s2_s4_climax"
	FunnelDropS5Room             = "funnel_s2_s5_room"
	FunnelDropG4RoomRR           = "funnel_s2_g4_room_rr"
	FunnelDropRankCutoff         = "funnel_s2_rank_cutoff"
	FunnelDropSideDisabled       = "funnel_s2_side_disabled"
)

// FunnelCandidateMeta carries Stage 0/1/2 attribution and gate masks for one
// candidate across selection, Stage 2 filtering, and decision-record logging.
type FunnelCandidateMeta struct {
	Regime          string
	RegimeDetail    string
	Archetype       string
	Stage1Score     float64
	Stage2Bonus     float64
	Stage2Score     float64
	GateSummary     string
	Stage2Pass      bool
	DropReason      string
	Mom24hPct       float64
	Mom4hPct        *float64
	Mom1hPct        *float64
	CLV24h          *float64
	Funding8hEquiv  float64
	TakerBuyShare1h *float64
	LSDivergence    *float64
	NetFlow1hUSD    *float64
	Aligned4h       bool
	ShortAligned4h  bool
	Room4hPct       float64
	Room4hUnbounded bool
	StopPct         float64
	SellingClimax   bool // S4 observational feature (DistATR15m < -0.80 && VolRatio15m >= 2.00); never vetoes
}

func funnelMetaFromSelectedCoin(coin localdata.SelectedCoin) *FunnelCandidateMeta {
	arch := coin.Archetype
	if arch == "" && len(coin.Tags) > 0 {
		arch = coin.Tags[0]
	}
	if arch == "" {
		if strings.EqualFold(coin.Side, "short") {
			arch = localdata.PatternShortDowntrend
		} else {
			arch = localdata.PatternFunnelLong
		}
	}
	return &FunnelCandidateMeta{
		Regime:          coin.Regime,
		RegimeDetail:    coin.RegimeDetail,
		Archetype:       arch,
		Stage1Score:     coin.Score,
		Stage2Score:     coin.Score,
		Mom24hPct:       coin.Mom24hPct,
		Mom4hPct:        coin.Mom4hPct,
		Mom1hPct:        coin.Mom1hPct,
		CLV24h:          coin.CLV24h,
		Funding8hEquiv:  coin.Funding8hEquiv,
		TakerBuyShare1h: coin.TakerBuyShare1h,
		LSDivergence:    coin.LSDivergence,
		NetFlow1hUSD:    coin.NetFlow1hUSD,
	}
}

type btcFlashValveResult struct {
	Known      bool
	AllowLong  bool
	AllowShort bool
}

// evaluateBTC15mFlashValve checks ONLY the BTC 15m flash-dump / flash-pump
// safety valve (< 1.5 ATR14_15m on last completed or forming 15m bar),
// replacing BTC HTF directional gating which moved to Stage 0 alt breadth (Opus §2.3, §5.3).
func evaluateBTC15mFlashValve(btc *market.Data) btcFlashValveResult {
	if btc == nil || btc.CurrentPrice <= 0 {
		return btcFlashValveResult{Known: false, AllowLong: false, AllowShort: false}
	}
	s15, ok := btc.TimeframeData["15m"]
	bars15 := seriesBarsForChecks(s15)
	if !ok || s15 == nil || s15.ATR14 <= 0 || len(bars15) < 2 {
		return btcFlashValveResult{Known: false, AllowLong: false, AllowShort: false}
	}
	lastDone := bars15[len(bars15)-2]
	forming := bars15[len(bars15)-1]

	dropDone := (lastDone.Open - lastDone.Close) / s15.ATR14
	dropForm := (forming.Open - forming.Close) / s15.ATR14
	pumpDone := (lastDone.Close - lastDone.Open) / s15.ATR14
	pumpForm := (forming.Close - forming.Open) / s15.ATR14

	return btcFlashValveResult{
		Known:      true,
		AllowLong:  dropDone < funnelS2BTCFlashATR && dropForm < funnelS2BTCFlashATR,
		AllowShort: pumpDone < funnelS2BTCFlashATR && pumpForm < funnelS2BTCFlashATR,
	}
}

// volumeRatio1hAgg computes mean(last 4 completed 15m bars volume) divided by
// mean(up to 20 preceding completed 15m bars volume) per Opus §4.2 & §5.3 L2.
func volumeRatio1hAgg(completed15 []market.KlineBar) (float64, bool) {
	n := len(completed15)
	if n < 8 {
		return 0, false
	}
	recent := completed15[n-4 : n]
	priorStart := n - 24
	if priorStart < 0 {
		priorStart = 0
	}
	prior := completed15[priorStart : n-4]
	if len(prior) < 4 {
		return 0, false
	}
	var sumRecent, sumPrior float64
	for _, b := range recent {
		sumRecent += b.Volume
	}
	for _, b := range prior {
		sumPrior += b.Volume
	}
	meanRecent := sumRecent / float64(len(recent))
	meanPrior := sumPrior / float64(len(prior))
	if meanPrior <= 0 {
		return 0, false
	}
	return meanRecent / meanPrior, true
}

// isLong15mReclaimTrigger verifies a completed 15m green reclaim candle closing
// in the upper 60% of its bar range without oversize bearish wick/breakdown,
// required for the [-0.40, +0.20) ATR pullback sub-type in L3 (Opus §5.3).
func isLong15mReclaimTrigger(completed15 []market.KlineBar, atr15 float64) bool {
	if len(completed15) == 0 || atr15 <= 0 {
		return false
	}
	b := completed15[len(completed15)-1]
	if b.High <= 0 || b.Low <= 0 || b.High < b.Low {
		return false
	}
	if b.Close <= b.Open {
		return false
	}
	rng := b.High - b.Low
	if rng > 0 && (b.High-b.Close) > p46TriggerCloseRangeFrac*rng {
		return false
	}
	return true
}

// isShort15mRightSideTrigger verifies Opus §5.3 S1 right-side trigger:
// last completed 15m bar is bearish (Close < Open) OR closes in the lower half
// of its range, and is not an explosive bullish breakout bar (> 1.2 ATR).
func isShort15mRightSideTrigger(completed15 []market.KlineBar, atr15 float64) bool {
	if len(completed15) == 0 || atr15 <= 0 {
		return false
	}
	b := completed15[len(completed15)-1]
	if b.High <= 0 || b.Low <= 0 || b.High < b.Low {
		return false
	}
	rng := b.High - b.Low
	bearOrLowerHalf := b.Close < b.Open || (rng > 0 && (b.Close-b.Low) <= funnelS2ShortTriggerHalfBar*rng)
	bullBreakout := b.Close > b.Open && ((b.Close-b.Open) > p46TriggerBreakdownATR*atr15 || rng > p46TriggerBreakdownATR*atr15)
	return bearOrLowerHalf && !bullBreakout
}

// compute4hBarrierRoomPct computes percentage distance from CurrentPrice to the
// nearest opposing 4h 5-bar fractal pivot across the last 24 completed 4h bars
// (Opus §4.2 & §5.3 L5/S5). Returns (Inf, true, true) when >=24 completed 4h
// bars exist with no opposing barrier ahead of price.
func compute4hBarrierRoomPct(data *market.Data, side string) (roomPct float64, unbounded bool, ok bool) {
	if data == nil || data.CurrentPrice <= 0 {
		return 0, false, false
	}
	s4, has4 := data.TimeframeData["4h"]
	if !has4 || s4 == nil {
		return 0, false, false
	}
	bars4h := completedBarsForChecks(s4)
	if len(bars4h) < p46RoomLookback4hBars {
		return 0, false, false
	}
	bars4h = bars4h[len(bars4h)-p46RoomLookback4hBars:]

	var dist float64
	var found bool
	if strings.EqualFold(side, "short") {
		dist, found = nearestOpposingPivotLow(bars4h, data.CurrentPrice)
	} else {
		dist, found = nearestOpposingPivotHigh(bars4h, data.CurrentPrice)
	}
	if !found {
		return math.Inf(1), true, true
	}
	return (dist / data.CurrentPrice) * 100.0, false, true
}

func fallback1hTakerBuyShareFrom15m(completed15 []market.KlineBar) *float64 {
	if len(completed15) < 4 {
		return nil
	}
	tail := completed15[len(completed15)-4:]
	var sumQV, sumTBQ float64
	for _, b := range tail {
		if b.QuoteVolume <= 0 || b.TakerBuyQuoteVolume < 0 || b.TakerBuyQuoteVolume > b.QuoteVolume {
			return nil
		}
		sumQV += b.QuoteVolume
		sumTBQ += b.TakerBuyQuoteVolume
	}
	if sumQV <= 0 {
		return nil
	}
	v := sumTBQ / sumQV
	return &v
}

func parseContextRecentStopCooldown(ctx *Context, symbol, side string) (bool, time.Time) {
	if ctx == nil || len(ctx.RecentOrders) == 0 {
		return false, time.Time{}
	}
	nowUTC := time.Now().UTC()
	if strings.TrimSpace(ctx.CurrentTime) != "" {
		if parsed, err := time.Parse("2006-01-02 15:04:05 UTC", strings.TrimSpace(ctx.CurrentTime)); err == nil {
			nowUTC = parsed.UTC()
		}
	}
	normSym := market.Normalize(symbol)
	wantSide := strings.ToLower(strings.TrimSpace(side))
	for _, ord := range ctx.RecentOrders {
		if ord.RealizedPnL >= 0 {
			continue
		}
		if market.Normalize(ord.Symbol) != normSym || !strings.EqualFold(strings.TrimSpace(ord.Side), wantSide) {
			continue
		}
		rawExit := strings.TrimSpace(ord.ExitTime)
		if rawExit == "" {
			continue
		}
		// ExitTime format in buildTradingContext: "01-02 15:04 UTC" (or RFC3339 in tests).
		var exitAt time.Time
		if t, err := time.Parse(time.RFC3339, rawExit); err == nil {
			exitAt = t.UTC()
		} else if t, err := time.Parse("2006-01-02 15:04:05 UTC", rawExit); err == nil {
			exitAt = t.UTC()
		} else if t, err := time.Parse("01-02 15:04 UTC", rawExit); err == nil {
			exitAt = time.Date(nowUTC.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
			if exitAt.After(nowUTC.Add(24 * time.Hour)) {
				exitAt = exitAt.AddDate(-1, 0, 0)
			}
		}
		if !exitAt.IsZero() && !nowUTC.Before(exitAt) && nowUTC.Sub(exitAt) < funnelS2PostStopCooldown {
			return true, exitAt
		}
	}
	return false, time.Time{}
}

// ResolveFunnelStage2PromptCaps resolves per-side and total prompt candidate
// caps according to regime, funnel_long_enabled, funnel_short_enabled,
// funnel_regime_gate, funnel_pool_depth, and funnel_send_quota via
// localdata.ResolveFunnelSendQuotas:
//   - funnel_send_quota == 0 (auto, default total 2 preserved):
//     UP (regime_gate=true): 1L / 1S; DOWN (regime_gate=true): 1L / 1S; CHOP: 1L / 1S
//     (2L / 0S or 0L / 2S when the counter-trend side is disabled).
//   - funnel_send_quota == 1 (trend-only, no probe):
//     UP: 1L / 0S; DOWN: 0L / 1S; CHOP: 1L / 1S.
//   - funnel_send_quota == N (2..8):
//     UP: (N-1)L + 1S; DOWN: 1L + (N-1)S; CHOP: ceil(N/2)L + ceil(N/2)S, capped by Stage 1 pool depth.
//
// When mergeByScoreOnly is true (mixed mode with regime_gate=false), survivors
// from both sides compete in a single score-sorted pool up to totalCap.
func ResolveFunnelStage2PromptCaps(cs store.CoinSourceConfig, regime string) (longCap, shortCap, totalCap int, mergeByScoreOnly bool) {
	longOn := cs.EffectiveFunnelLongEnabled()
	shortOn := cs.EffectiveFunnelShortEnabled()
	regimeGate := cs.EffectiveFunnelRegimeGate()
	poolDepth := cs.EffectiveFunnelPoolDepth()
	sendQuota := cs.EffectiveFunnelSendQuota()

	longCap, shortCap, totalCap, mergeByScoreOnly = localdata.ResolveFunnelSendQuotas(
		regime, longOn, shortOn, regimeGate, poolDepth, sendQuota,
	)
	if totalCap == 0 {
		return 0, 0, 0, false
	}
	if sendQuota > 0 {
		if totalCap > store.MaxCandidateCoins {
			totalCap = store.MaxCandidateCoins
		}
		return longCap, shortCap, totalCap, mergeByScoreOnly
	}

	customCap := cs.AI500FunnelPromptLimit
	if customCap > store.MaxCandidateCoins {
		customCap = store.MaxCandidateCoins
	}
	if regimeGate {
		clamped := totalCap
		if customCap > 0 && customCap < clamped {
			clamped = customCap
		} else if customCap <= 0 && cs.AI500Limit > 0 && cs.AI500Limit < clamped {
			clamped = cs.AI500Limit
		}
		if clamped < totalCap {
			if regime == localdata.FunnelRegimeUP || regime == localdata.FunnelRegimeDOWN {
				return localdata.ResolveFunnelSendQuotas(regime, longOn, shortOn, true, poolDepth, clamped)
			}
			totalCap = clamped
		}
		return longCap, shortCap, totalCap, false
	}

	longPool, shortPool := localdata.ResolveFunnelStage1Quotas(regime, longOn, shortOn, false, poolDepth)
	if customCap > 0 {
		totalCap = min(customCap, longPool+shortPool)
	} else if cs.AI500Limit > 0 && cs.AI500Limit < totalCap {
		totalCap = cs.AI500Limit
	}
	if mergeByScoreOnly {
		return min(totalCap, longPool), min(totalCap, shortPool), totalCap, true
	}
	if longOn {
		c := min(totalCap, longPool)
		return c, 0, c, false
	}
	c := min(totalCap, shortPool)
	return 0, c, c, false
}

// applyAI500Stage2Funnel executes the revised AI500 Stage 2 5-gates-per-side
// filter, soft score bonuses, and regime/mixed-mode prompt cap on
// ctx.CandidateCoins when selection_mode == "funnel".
func applyAI500Stage2Funnel(ctx *Context, engine *StrategyEngine) {
	if ctx == nil || engine == nil || engine.GetConfig() == nil {
		return
	}
	cfg := engine.GetConfig()
	cs := cfg.CoinSource
	if !cs.IsAI500FunnelMode() {
		return
	}
	if ctx.FunnelReport == nil {
		ctx.FunnelReport = engine.GetLastFunnelReport()
	}
	if ctx.FunnelStage2Meta == nil {
		ctx.FunnelStage2Meta = make(map[string]FunnelCandidateMeta, len(ctx.CandidateCoins))
	}
	if cfg.RiskControl.MinCodeConfidence > 0 {
		ctx.FunnelExemptMinCodeConf = cfg.RiskControl.MinCodeConfidence
	}

	regime := localdata.FunnelRegimeCHOP
	regimeDetail := "CHOP(unreported)"
	if ctx.FunnelReport != nil && ctx.FunnelReport.Stage0.Regime != "" {
		regime = ctx.FunnelReport.Stage0.Regime
		regimeDetail = ctx.FunnelReport.Stage0.Summary()
	}

	if len(ctx.CandidateCoins) == 0 {
		pruneFunnelMarketDataMap(ctx)
		return
	}

	gatesCfg := cs.FunnelStage2Gates
	btcValveOn := gatesCfg.EffectiveBTCFlashValve()
	btcValve := evaluateBTC15mFlashValve(ctx.MarketDataMap["BTCUSDT"])

	oiFloorUSD := ai500SelectionParams(cs).EffectiveMinOIValueUSD()
	openPosSyms := make(map[string]bool, len(ctx.Positions))
	for _, pos := range ctx.Positions {
		openPosSyms[market.Normalize(pos.Symbol)] = true
	}

	primaryTF := resolvePrimaryTimeframe(cfg.Indicators.Klines)
	longEnabled := cs.EffectiveFunnelLongEnabled()
	shortEnabled := cs.EffectiveFunnelShortEnabled()

	type scoredSurvivor struct {
		coin  CandidateCoin
		score float64
		side  string
		orig  int
	}
	survivors := make([]scoredSurvivor, 0, len(ctx.CandidateCoins))
	passthroughNonAI500 := make([]CandidateCoin, 0, 2)
	initialCount := 0

	for idx, coin := range ctx.CandidateCoins {
		// Non-AI500 candidates (e.g., Scheme C* shadow_supplement or mixed static/oi_top
		// coins that do not carry the "ai500" source tag) pass through untouched without
		// mutating their BoardSide/PatternTags or consuming AI500 Stage 2 gates.
		if coin.ShadowOrigin != nil || (len(coin.Sources) > 0 && !containsTag(coin.Sources, "ai500")) {
			passthroughNonAI500 = append(passthroughNonAI500, coin)
			continue
		}
		initialCount++
		normSym := market.Normalize(coin.Symbol)
		side := strings.ToLower(strings.TrimSpace(coin.BoardSide))
		if side != "short" {
			side = "long"
		}

		var meta FunnelCandidateMeta
		if coin.FunnelOrigin != nil {
			meta = *coin.FunnelOrigin
		} else {
			arch := localdata.PatternFunnelLong
			if side == "short" {
				arch = localdata.PatternShortDowntrend
				for _, t := range coin.PatternTags {
					if t == localdata.PatternShortDistribution {
						arch = localdata.PatternShortDistribution
						break
					}
				}
			}
			meta = FunnelCandidateMeta{
				Regime:       regime,
				RegimeDetail: regimeDetail,
				Archetype:    arch,
			}
		}
		if meta.Regime == "" {
			meta.Regime = regime
			meta.RegimeDetail = regimeDetail
		}

		if (side == "long" && !longEnabled) || (side == "short" && !shortEnabled) {
			meta.DropReason = FunnelDropSideDisabled
			ctx.FunnelStage2Meta[coin.Symbol] = meta
			recordCandidateDrop(ctx, coin.Symbol, FunnelDropSideDisabled)
			continue
		}

		if cooling, stopAt := parseContextRecentStopCooldown(ctx, normSym, side); cooling {
			if engine.board != nil {
				engine.board.RecordFunnelStopCooldown(normSym, side, stopAt)
			}
			meta.DropReason = FunnelDropPostStopCooldown
			ctx.FunnelStage2Meta[coin.Symbol] = meta
			recordCandidateDrop(ctx, coin.Symbol, FunnelDropPostStopCooldown)
			continue
		}

		data, hasData := ctx.MarketDataMap[coin.Symbol]
		if !hasData || data == nil || data.CurrentPrice <= 0 {
			dropReason := "no_market_data"
			if existing := ctx.CandidateDrops[coin.Symbol]; existing != "" {
				dropReason = existing
			}
			meta.DropReason = dropReason
			ctx.FunnelStage2Meta[coin.Symbol] = meta
			recordCandidateDrop(ctx, coin.Symbol, dropReason)
			continue
		}

		// Opus §5.2: OIVal >= $8M (or configured ai500_min_oi_value_usd) backstop
		// for #81+ symbols that were nil-OI exempted in Stage 1.
		if skipLowOpenInterest(coin.Symbol, data, openPosSyms[normSym], oiFloorUSD) {
			meta.DropReason = "oi_below_threshold"
			ctx.FunnelStage2Meta[coin.Symbol] = meta
			recordCandidateDrop(ctx, coin.Symbol, "oi_below_threshold")
			continue
		}

		// Resolve 15m (or primary TF fallback) checks, 1h structure/RSI, and 4h barrier room.
		tf15 := "15m"
		s15, has15 := data.TimeframeData["15m"]
		if !has15 || s15 == nil {
			tf15 = primaryTF
			s15 = data.TimeframeData[tf15]
		}
		checks15 := computePrimaryChecks(data, tf15)
		if (checks15 == nil || !checks15.OK) && s15 != nil && len(s15.FullKlines) > len(s15.Klines) && len(s15.FullKlines) >= 6 {
			dataFull := *data
			tfMapCopy := make(map[string]*market.TimeframeSeriesData, len(data.TimeframeData))
			for k, v := range data.TimeframeData {
				tfMapCopy[k] = v
			}
			s15Copy := *s15
			s15Copy.Klines = s15.FullKlines
			tfMapCopy[tf15] = &s15Copy
			dataFull.TimeframeData = tfMapCopy
			checks15 = computePrimaryChecks(&dataFull, tf15)
		}
		if checks15 == nil || !checks15.OK || s15 == nil || s15.ATR14 <= 0 {
			meta.DropReason = FunnelDropChecksUnavailable
			ctx.FunnelStage2Meta[coin.Symbol] = meta
			recordCandidateDrop(ctx, coin.Symbol, FunnelDropChecksUnavailable)
			continue
		}
		completed15 := completedBarsForChecks(s15)
		vol15, volBars15 := volumeRatio(completed15)
		okVol15 := volBars15 > 0
		vol1hAgg, okVolAgg := volumeRatio1hAgg(completed15)

		s1, has1h := data.TimeframeData["1h"]
		ok1h := false
		var aligned1h, shortAligned1h bool
		var ema20_1h, ema50_1h, dist1hATR, rsi1h float64
		var completed1h []market.KlineBar
		if has1h && s1 != nil && len(s1.EMA20Values) > 0 && len(s1.EMA50Values) > 0 && s1.ATR14 > 0 {
			ema20_1h = s1.EMA20Values[len(s1.EMA20Values)-1]
			ema50_1h = s1.EMA50Values[len(s1.EMA50Values)-1]
			if ema20_1h > 0 && ema50_1h > 0 {
				ok1h = true
				aligned1h = data.CurrentPrice > ema20_1h && ema20_1h > ema50_1h
				shortAligned1h = data.CurrentPrice < ema20_1h && ema20_1h < ema50_1h
				dist1hATR = (data.CurrentPrice - ema20_1h) / s1.ATR14
			}
			if len(s1.RSI14Values) > 0 {
				rsi1h = s1.RSI14Values[len(s1.RSI14Values)-1]
			}
			completed1h = completedBarsForChecks(s1)
		}
		okRSI1h := rsi1h > 0

		// 4h alignment is recorded-only (Opus §4.2 & §5.3).
		if s4, has4h := data.TimeframeData["4h"]; has4h && s4 != nil {
			a4, _ := tfAlignment(data.CurrentPrice, s4)
			sa4, _ := tfShortAlignment(data.CurrentPrice, s4)
			meta.Aligned4h = a4
			meta.ShortAligned4h = sa4
		}

		stopATR, stopOK := computeStructuralStopATR(data, checks15, side)
		stopPct := 0.0
		if stopOK && stopATR > 0 {
			stopPct = (stopATR * checks15.ATR14 / data.CurrentPrice) * 100.0
			meta.StopPct = stopPct
		}
		room4hPct, roomUnbounded, roomOK := compute4hBarrierRoomPct(data, side)
		if roomOK {
			meta.Room4hPct = room4hPct
			meta.Room4hUnbounded = roomUnbounded
		}

		var oi1h, oi4h *float64
		if data.OpenInterest != nil {
			oi1h = data.OpenInterest.ChangePct1h
			oi4h = data.OpenInterest.ChangePct4h
		}
		funding8h := meta.Funding8hEquiv
		if data.FundingRateKnown && !math.IsNaN(data.FundingRate) && !math.IsInf(data.FundingRate, 0) {
			iv := localdata.FundingIntervalHours(normSym)
			if iv <= 0 {
				iv = localdata.DefaultFundingIntervalHours
			}
			funding8h = data.FundingRate * (8.0 / float64(iv))
			meta.Funding8hEquiv = funding8h
		}
		tbr1h := meta.TakerBuyShare1h
		if tbr1h == nil {
			tbr1h = fallback1hTakerBuyShareFrom15m(completed15)
			meta.TakerBuyShare1h = tbr1h
		}

		isBTC := normSym == "BTCUSDT"
		var gateTokens []string
		firstFailReason := ""
		recordGate := func(label string, passed, enforced bool, failReason string) {
			status := "pass"
			if !passed {
				if enforced {
					status = "fail"
					if firstFailReason == "" {
						firstFailReason = failReason
					}
				} else {
					status = "bypass"
				}
			}
			gateTokens = append(gateTokens, label+":"+status)
		}

		// BTC 15m flash safety valve.
		if !isBTC {
			if !btcValve.Known {
				recordGate("BTC", false, btcValveOn, FunnelDropBTCUnavailable)
			} else if side == "long" {
				recordGate("BTC", btcValve.AllowLong, btcValveOn, FunnelDropBTCFlashDump)
			} else {
				recordGate("BTC", btcValve.AllowShort, btcValveOn, FunnelDropBTCFlashPump)
			}
		}

		bonus := 0.0
		if side == "long" {
			// L1 Structure: Aligned1h OR (EMA20_1h > EMA50_1h && Dist1hATR >= -0.35).
			passL1 := ok1h && (aligned1h || (ema20_1h > ema50_1h && dist1hATR >= funnelS2LongDist1hPullbackMin))
			recordGate("L1", passL1, gatesCfg.EffectiveL1Structure(), FunnelDropL1Structure)

			// L2 Participation: VolRatio15m >= 0.6 && VolRatio1h_agg >= 0.8.
			passL2 := okVol15 && vol15 >= funnelS2LongVol15mMin && okVolAgg && vol1hAgg >= funnelS2LongVol1hAggMin
			recordGate("L2", passL2, gatesCfg.EffectiveL2Volume(), FunnelDropL2Volume)

			// L3 Extension: DistATR15m in [+0.2, +2.5] (or [-0.4, +0.2) with 15m reclaim) && RSI1h <= 80.
			inMainBand := checks15.DistATR >= funnelS2LongDistMin && checks15.DistATR <= funnelS2LongDistMax
			inPullbackBand := checks15.DistATR >= funnelS2LongDistPullbackMin && checks15.DistATR < funnelS2LongDistMin &&
				isLong15mReclaimTrigger(completed15, checks15.ATR14)
			passL3 := okRSI1h && rsi1h <= funnelS2LongRSI1hMax && (inMainBand || inPullbackBand)
			recordGate("L3", passL3, gatesCfg.EffectiveL3Extension(), FunnelDropL3Extension)

			// L4 OI: OI1h >= -1.0% AND veto crowded dual-positive OI.
			bleed := oi1h != nil && *oi1h < funnelS2LongOI1hMinPct
			crowdedContext := funding8h >= funnelS2LongCrowdedFund8hMin ||
				meta.Mom24hPct >= funnelS2LongCrowdedMom24Min ||
				(meta.CLV24h != nil && *meta.CLV24h >= funnelS2LongCrowdedCLVMin)
			crowdedDualPos := oi1h != nil && oi4h != nil && *oi1h > 0 && *oi4h > 0 && crowdedContext
			passL4 := !bleed && !crowdedDualPos
			recordGate("L4", passL4, gatesCfg.EffectiveL4OI(), FunnelDropL4OI)

			// L5 Room / Geometry: structural stop in [1.5%, 5.0%] AND nearest 4h resistance >= 2.5% (or unbounded).
			stopValid := stopOK && stopPct >= funnelS2StopPctMin && stopPct <= funnelS2StopPctMax
			roomValid := roomOK && (roomUnbounded || room4hPct >= funnelS2MinRoom4hPct)
			passL5 := stopValid && roomValid
			recordGate("L5", passL5, gatesCfg.EffectiveL5Room(), FunnelDropL5Room)

			// Soft bonuses (Opus §5.3).
			if okVol15 && vol15 >= funnelS2LongBonusVolMin {
				bonus += funnelS2BonusMajor
			}
			if tbr1h != nil && *tbr1h >= funnelS2LongBonusTBRMin {
				bonus += funnelS2BonusMinor
			}
			if inPullbackBand && !containsTag(coin.PatternTags, "pullback_reclaim") {
				coin.PatternTags = append(append([]string(nil), coin.PatternTags...), "pullback_reclaim")
			}
		} else {
			// S1 Structure + Right-Side 15m Trigger.
			structOK := false
			if meta.Archetype == localdata.PatternShortDistribution {
				structOK = ok1h && len(completed15) > 0 && len(completed1h) > 0 &&
					completed15[len(completed15)-1].Close < checks15.EMA20 &&
					completed1h[len(completed1h)-1].Close < ema20_1h
			} else {
				structOK = ok1h && shortAligned1h
			}
			trigOK := isShort15mRightSideTrigger(completed15, checks15.ATR14)
			passS1 := structOK && trigOK
			recordGate("S1", passS1, gatesCfg.EffectiveS1StructureTrigger(), FunnelDropS1StructureTrigger)

			// S2 Extension (record-only by default; FUNNEL-BACKTEST-0101 §5.1 Δp_res = -6.5pp):
			// DistATR15m in [-1.2, +0.8] && RSI1h >= 30.
			passS2 := okRSI1h && rsi1h >= funnelS2ShortRSI1hMin &&
				checks15.DistATR >= funnelS2ShortDistMin && checks15.DistATR <= funnelS2ShortDistMax
			recordGate("S2", passS2, gatesCfg.EffectiveS2Extension(), FunnelDropS2Extension)

			// S3 OI (record-only by default; FUNNEL-BACKTEST-0101 §5.1 Δp_res = -1.6pp):
			// diagnostic check on OI1h < 0 && OI4h < 0 (dual-positive OI still receives +0.10 bonus below).
			dualNegOI := oi1h != nil && oi4h != nil && *oi1h < 0 && *oi4h < 0
			passS3 := !dualNegOI
			recordGate("S3", passS3, gatesCfg.EffectiveS3OI(), FunnelDropS3OI)

			// S4 Selling Climax observational feature (veto REMOVED per FUNNEL-BACKTEST-0101 §0.4/§5.1/§7.2:
			// rejected episodes had p_res = 63.9%, Δp_res = -19.4pp; kept strictly as a recorded feature).
			climax := okVol15 && checks15.DistATR < funnelS2ShortClimaxDistMax && vol15 >= funnelS2ShortClimaxVolMin
			meta.SellingClimax = climax
			if climax {
				gateTokens = append(gateTokens, "S4:climax")
			} else {
				gateTokens = append(gateTokens, "S4:none")
			}

			// S5 Room / Geometry (record-only by default; FUNNEL-BACKTEST-0101 §5.1 Δp_res = +0.2pp):
			// diagnostic check on structural stop in [1.5%, 5.0%] AND nearest 4h support >= 2.5% (or unbounded).
			stopValid := stopOK && stopPct >= funnelS2StopPctMin && stopPct <= funnelS2StopPctMax
			roomValid := roomOK && (roomUnbounded || room4hPct >= funnelS2MinRoom4hPct)
			passS5 := stopValid && roomValid
			recordGate("S5", passS5, gatesCfg.EffectiveS5Room(), FunnelDropS5Room)

			// Soft bonuses (Opus §5.3).
			if oi1h != nil && oi4h != nil && *oi1h > 0 && *oi4h > 0 {
				bonus += funnelS2BonusMajor
			}
			if funding8h >= 0 {
				bonus += funnelS2BonusMinor
			}
		}

		// G4 4h Room R:R pre-filter (S2-1): require valid positive structural stop and
		// 4h barrier room >= 1.20R (or unbounded) for both sides before quota truncation.
		passG4 := stopOK && stopPct > 0 && roomOK && (roomUnbounded || room4hPct >= funnelS2MinRoom4hRR*stopPct)
		recordGate("G4", passG4, gatesCfg.EffectiveG4RoomRR(), FunnelDropG4RoomRR)

		meta.GateSummary = strings.Join(gateTokens, ",")
		meta.Stage2Bonus = bonus
		meta.Stage2Score = meta.Stage1Score + bonus

		if firstFailReason != "" {
			meta.Stage2Pass = false
			meta.DropReason = firstFailReason
			ctx.FunnelStage2Meta[coin.Symbol] = meta
			recordCandidateDrop(ctx, coin.Symbol, firstFailReason)
			continue
		}

		meta.Stage2Pass = true
		cpMeta := meta
		coin.FunnelOrigin = &cpMeta
		coin.BoardSide = side
		if len(coin.PatternTags) == 0 && meta.Archetype != "" {
			coin.PatternTags = []string{meta.Archetype}
		}
		ctx.FunnelStage2Meta[coin.Symbol] = meta
		survivors = append(survivors, scoredSurvivor{
			coin:  coin,
			score: meta.Stage2Score,
			side:  side,
			orig:  idx,
		})
	}

	// Sort survivors by Q-1 tier (S_count >= 2 first), then Stage2Score = Stage1Score + bonus descending (deterministic tie-break).
	sort.Slice(survivors, func(i, j int) bool {
		siTier := funnelFactorSCountQ1(survivors[i].coin, survivors[i].side, ctx.MarketDataMap[survivors[i].coin.Symbol]) >= 2
		sjTier := funnelFactorSCountQ1(survivors[j].coin, survivors[j].side, ctx.MarketDataMap[survivors[j].coin.Symbol]) >= 2
		if siTier != sjTier {
			return siTier
		}
		if survivors[i].score != survivors[j].score {
			return survivors[i].score > survivors[j].score
		}
		if survivors[i].coin.Symbol != survivors[j].coin.Symbol {
			return survivors[i].coin.Symbol < survivors[j].coin.Symbol
		}
		return survivors[i].orig < survivors[j].orig
	})

	longCap, shortCap, totalCap, mergeByScoreOnly := ResolveFunnelStage2PromptCaps(cs, regime)
	kept := make([]CandidateCoin, 0, min(len(survivors), max(1, totalCap)))
	longKept, shortKept := 0, 0
	for _, s := range survivors {
		admit := false
		if len(kept) < totalCap {
			if mergeByScoreOnly {
				admit = true
			} else if s.side == "long" && longKept < longCap {
				admit = true
				longKept++
			} else if s.side == "short" && shortKept < shortCap {
				admit = true
				shortKept++
			}
		}
		if admit {
			kept = append(kept, s.coin)
		} else {
			meta := ctx.FunnelStage2Meta[s.coin.Symbol]
			meta.DropReason = FunnelDropRankCutoff
			ctx.FunnelStage2Meta[s.coin.Symbol] = meta
			recordCandidateDrop(ctx, s.coin.Symbol, FunnelDropRankCutoff)
		}
	}

	keptLabels := make([]string, 0, len(kept))
	for _, k := range kept {
		m := ctx.FunnelStage2Meta[k.Symbol]
		keptLabels = append(keptLabels, fmt.Sprintf("%s(%s:%.2f)", k.Symbol, k.BoardSide, m.Stage2Score))
	}
	rejectLabels := make([]string, 0, initialCount-len(kept))
	for sym, m := range ctx.FunnelStage2Meta {
		if m.DropReason != "" {
			rejectLabels = append(rejectLabels, fmt.Sprintf("%s[%s|%s]", sym, m.DropReason, m.GateSummary))
		}
	}
	sort.Strings(rejectLabels)
	p45Note := ""
	if ctx.FunnelExemptMinCodeConf > 0 {
		p45Note = fmt.Sprintf(" code_conf=unscored(min_code_confidence=%d_inactive)", ctx.FunnelExemptMinCodeConf)
	}
	logger.Infof("🎯 [AI500-Funnel S2] regime=%s s1=%d -> s2_pass=%d -> prompt=%d %v rejects=%v%s",
		regimeDetail, initialCount, len(survivors), len(kept), keptLabels, rejectLabels, p45Note)

	for _, extra := range passthroughNonAI500 {
		if len(kept) >= store.MaxCandidateCoins {
			recordCandidateDrop(ctx, extra.Symbol, FunnelDropRankCutoff)
			continue
		}
		kept = append(kept, extra)
	}

	ctx.CandidateCoins = kept
	pruneFunnelMarketDataMap(ctx)
}

func containsTag(tags []string, target string) bool {
	for _, t := range tags {
		if t == target {
			return true
		}
	}
	return false
}

// FormatFunnelCycleLogLine builds a single-line human + machine readable summary
// of Stage 0 regime, Stage 1 live/shadow picks, and Stage 2 survivors for
// decision_records.execution_log.
func FormatFunnelCycleLogLine(ctx *Context) string {
	if ctx == nil || (ctx.FunnelReport == nil && len(ctx.FunnelStage2Meta) == 0) {
		return ""
	}
	regimeSummary := "CHOP"
	s1Live, s1ShadowL, s1ShadowS := 0, 0, 0
	if rep := ctx.FunnelReport; rep != nil {
		regimeSummary = rep.Stage0.Summary()
		s1Live = len(rep.LiveCoins)
		s1ShadowL = len(rep.ShadowLongPool)
		s1ShadowS = len(rep.ShadowShortPool)
	}
	promptList := make([]string, 0, len(ctx.CandidateCoins))
	for _, c := range ctx.CandidateCoins {
		if m, ok := ctx.FunnelStage2Meta[c.Symbol]; ok {
			promptList = append(promptList, fmt.Sprintf("%s:%s:%.2f", c.Symbol, c.BoardSide, m.Stage2Score))
		} else {
			promptList = append(promptList, fmt.Sprintf("%s:%s", c.Symbol, c.BoardSide))
		}
	}
	p45Note := ""
	if ctx.FunnelExemptMinCodeConf > 0 {
		p45Note = fmt.Sprintf(" code_conf=unscored(min_code_confidence=%d_inactive)", ctx.FunnelExemptMinCodeConf)
	}
	return fmt.Sprintf("[AI500-Funnel] regime=%s s1_live=%d shadow=(L:%d,S:%d) prompt=%d %v%s",
		regimeSummary, s1Live, s1ShadowL, s1ShadowS, len(promptList), promptList, p45Note)
}

const (
	funnelPostLLMG4MinRR = 1.20

	FunnelTimingClear = "CLEAR"
	FunnelTimingWaitA = "WAIT_A"
	FunnelTimingWaitB = "WAIT_B"
)

// evaluateFunnelEntryTiming computes the deterministic Entry Timing status
// (CLEAR | WAIT_A | WAIT_B) strictly from completed bars (excluding the final
// still-forming * bar on both 15m and 5m series) per new-entry-standards.txt:
//   - WAIT_A: last completed 15m bar closed beyond the active G3 swing point
//     (below swing_low for longs; above swing_high for shorts).
//   - WAIT_B: last two completed 5m bars both closed against the trade AND the
//     latest completed 5m bar made a new low (long) or new high (short) versus
//     the completed 5m bar before it.
func evaluateFunnelEntryTiming(data *market.Data, checks *primaryChecks, side string) (status string, detail string) {
	if data == nil {
		return FunnelTimingClear, ""
	}
	isShort := strings.EqualFold(strings.TrimSpace(side), "short")

	// (a) Completed 15m close beyond active swing point (forming * bar excluded).
	s15 := data.TimeframeData["15m"]
	if s15 == nil && checks != nil && checks.Timeframe != "" {
		s15 = data.TimeframeData[checks.Timeframe]
	}
	if completed15 := completedBarsForChecks(s15); len(completed15) >= 2 {
		n := len(completed15)
		last15 := completed15[n-1]
		prior15 := completed15[:n-1]
		priorClose := prior15[len(prior15)-1].Close
		if !isShort {
			refPrice := priorClose
			if last15.Open > refPrice {
				refPrice = last15.Open
			}
			var swingLo float64
			if len(prior15) >= 5 {
				if lo, ok := unbreachedSwingLow(prior15, refPrice); ok {
					swingLo = lo
				} else {
					start := 0
					if len(prior15) > 12 {
						start = len(prior15) - 12
					}
					for _, b := range prior15[start:] {
						if b.Low > 0 && (swingLo == 0 || b.Low < swingLo) {
							swingLo = b.Low
						}
					}
				}
			} else {
				for _, b := range prior15 {
					if b.Low > 0 && (swingLo == 0 || b.Low < swingLo) {
						swingLo = b.Low
					}
				}
			}
			if swingLo > 0 && last15.Close < swingLo {
				return FunnelTimingWaitA, fmt.Sprintf("last completed 15m close %s < swing_low %s",
					formatCompactPrice(last15.Close), formatCompactPrice(swingLo))
			}
		} else {
			refPrice := priorClose
			if last15.Open > 0 && (refPrice <= 0 || last15.Open < refPrice) {
				refPrice = last15.Open
			}
			var swingHi float64
			if len(prior15) >= 5 {
				if hi, ok := unbreachedSwingHigh(prior15, refPrice); ok {
					swingHi = hi
				} else {
					start := 0
					if len(prior15) > 12 {
						start = len(prior15) - 12
					}
					for _, b := range prior15[start:] {
						if b.High > swingHi {
							swingHi = b.High
						}
					}
				}
			} else {
				for _, b := range prior15 {
					if b.High > swingHi {
						swingHi = b.High
					}
				}
			}
			if swingHi > 0 && last15.Close > swingHi {
				return FunnelTimingWaitA, fmt.Sprintf("last completed 15m close %s > swing_high %s",
					formatCompactPrice(last15.Close), formatCompactPrice(swingHi))
			}
		}
	}

	// (b) Last two completed 5m bars consecutive adverse + new extreme (forming * bar excluded).
	if s5, has5 := data.TimeframeData["5m"]; has5 && s5 != nil {
		if completed5 := completedBarsForChecks(s5); len(completed5) >= 2 {
			prev5 := completed5[len(completed5)-2]
			last5 := completed5[len(completed5)-1]
			if !isShort {
				if prev5.Close < prev5.Open && last5.Close < last5.Open && last5.Low < prev5.Low {
					return FunnelTimingWaitB, fmt.Sprintf("last 2 completed 5m bars closed down (%s->%s, %s->%s) with new low %s < %s",
						formatCompactPrice(prev5.Open), formatCompactPrice(prev5.Close),
						formatCompactPrice(last5.Open), formatCompactPrice(last5.Close),
						formatCompactPrice(last5.Low), formatCompactPrice(prev5.Low))
				}
			} else {
				if prev5.Close > prev5.Open && last5.Close > last5.Open && last5.High > prev5.High {
					return FunnelTimingWaitB, fmt.Sprintf("last 2 completed 5m bars closed up (%s->%s, %s->%s) with new high %s > %s",
						formatCompactPrice(prev5.Open), formatCompactPrice(prev5.Close),
						formatCompactPrice(last5.Open), formatCompactPrice(last5.Close),
						formatCompactPrice(last5.High), formatCompactPrice(prev5.High))
				}
			}
		}
	}

	return FunnelTimingClear, ""
}

// shadowFormingReboundATR is record-only telemetry (2027-01-03 AAVE review):
// adverse excursion inside the still-forming 5m bar, in 15m ATR14 units.
// Short: (forming close - forming low) / ATR; long mirrored. It never vetoes;
// it exists so a future forming-bar timing gate can be judged on >=50
// recorded triggers instead of one anecdote. ok=false when inputs missing.
func shadowFormingReboundATR(data *market.Data, side string) (float64, bool) {
	if data == nil {
		return 0, false
	}
	s5 := data.TimeframeData["5m"]
	s15 := data.TimeframeData["15m"]
	if s5 == nil || s15 == nil || s15.ATR14 <= 0 {
		return 0, false
	}
	bars := seriesBarsForChecks(s5)
	if len(bars) < 2 {
		return 0, false
	}
	forming := bars[len(bars)-1]
	if forming.Close <= 0 || forming.High <= 0 || forming.Low <= 0 {
		return 0, false
	}
	if strings.EqualFold(strings.TrimSpace(side), "short") {
		return (forming.Close - forming.Low) / s15.ATR14, true
	}
	return (forming.High - forming.Close) / s15.ATR14, true
}

// shadowExtensionFlag is record-only telemetry: 1 when entry would chase an
// extended move (short: dist15 < -2.5 ATR and 1h RSI < 30; long mirrored
// dist15 > +2.5 and RSI > 70). Backtest 2027-01-03 showed hard-blocking
// this subset loses money, so it records only, never vetoes.
func shadowExtensionFlag(checks *primaryChecks, side string) (int, bool) {
	if checks == nil || !checks.OK || checks.RSI1h <= 0 {
		return 0, false
	}
	if strings.EqualFold(strings.TrimSpace(side), "short") {
		if checks.DistATR < -2.5 && checks.RSI1h < 30 {
			return 1, true
		}
		return 0, true
	}
	if checks.DistATR > 2.5 && checks.RSI1h > 70 {
		return 1, true
	}
	return 0, true
}

// validateFunnelV2PostLLMGates enforces post-LLM board-side consistency,
// Opus §5.2 funding safety, real 4h structural barrier G4 R:R >= 1.20 (using
// the LLM-submitted StopLoss so inflated TakeProfit cannot bypass G4), and
// completed-bar Entry Timing (a) and (b) when selection_mode == "funnel".
func validateFunnelV2PostLLMGates(d *Decision, gates decisionGateParams) error {
	if d == nil || (d.Action != "open_long" && d.Action != "open_short") {
		return nil
	}
	if gates.candidateMetaOf != nil {
		if meta, ok := gates.candidateMetaOf(d.Symbol); ok {
			if d.Action == "open_long" && strings.EqualFold(meta.BoardSide, "short") {
				return fmt.Errorf("%s is a short-funnel candidate, rejecting open_long (AI500 funnel board gate)", d.Symbol)
			}
			if d.Action == "open_short" && strings.EqualFold(meta.BoardSide, "long") {
				return fmt.Errorf("%s is a long-funnel candidate, rejecting open_short (AI500 funnel board gate)", d.Symbol)
			}
		}
	}
	if gates.p43HardGates || gates.symmetricShortGates {
		if err := validateSymmetricFundingGate(d, nil, gates); err != nil {
			return err
		}
	}

	var data *market.Data
	if gates.marketDataOf != nil {
		data = gates.marketDataOf(d.Symbol)
	}
	entryPrice := 0.0
	if data != nil && data.CurrentPrice > 0 {
		entryPrice = data.CurrentPrice
	} else if gates.priceOf != nil {
		if p, ok := gates.priceOf(d.Symbol); ok && p > 0 {
			entryPrice = p
		}
	}
	if data == nil || entryPrice <= 0 {
		return fmt.Errorf("cannot verify AI500 funnel post-LLM gates for %s: market data unavailable, rejecting %s (fail-closed)", d.Symbol, d.Action)
	}

	side := "long"
	var actualStopDist float64
	if d.Action == "open_short" {
		side = "short"
		actualStopDist = d.StopLoss - entryPrice
	} else {
		actualStopDist = entryPrice - d.StopLoss
	}
	if actualStopDist <= 0 || math.IsNaN(actualStopDist) || math.IsInf(actualStopDist, 0) {
		return fmt.Errorf("for %s on %s, stop loss %.4f is not on the protective side of current price %.4f, rejecting open (AI500 funnel G4 gate)",
			d.Action, d.Symbol, d.StopLoss, entryPrice)
	}

	// G4 hard check: real 4h opposing barrier distance / submitted stop distance >= 1.20 (unbounded passes).
	room4hPct, roomUnbounded, roomOK := compute4hBarrierRoomPct(data, side)
	if !roomOK {
		return fmt.Errorf("cannot verify AI500 funnel G4 4h barrier room for %s: 4h series unavailable or < %d completed bars, rejecting %s (fail-closed)",
			d.Symbol, p46RoomLookback4hBars, d.Action)
	}
	if !roomUnbounded {
		barrierDist := (room4hPct / 100.0) * data.CurrentPrice
		realRR := barrierDist / actualStopDist
		if realRR+1e-9 < funnelPostLLMG4MinRR {
			return fmt.Errorf("%s real 4h structural R:R %.2f (4h barrier dist %.4f [%.2f%%] / submitted stop dist %.4f [%.2f%%]) < %.2f minimum, rejecting %s despite submitted take_profit %.4f (AI500 funnel G4 gate)",
				d.Symbol, realRR, barrierDist, room4hPct, actualStopDist, (actualStopDist/entryPrice)*100.0, funnelPostLLMG4MinRR, d.Action, d.TakeProfit)
		}
	}

	// G3 / Entry Timing (a) & (b) hard checks on completed bars.
	var checks *primaryChecks
	if gates.checksOf != nil {
		checks = gates.checksOf(d.Symbol)
	}
	if checks == nil {
		checks = computePrimaryChecks(data, "15m")
	}
	if checks != nil && checks.OK {
		if d.Action == "open_long" && checks.SwingLow <= 0 {
			return fmt.Errorf("%s has no valid un-breached %s swing_low in last 12 completed bars (swing_low=invalid), rejecting open_long (AI500 funnel G3 gate)",
				d.Symbol, checks.Timeframe)
		}
		if d.Action == "open_short" && checks.SwingHigh <= 0 {
			return fmt.Errorf("%s has no valid un-breached %s swing_high in last 12 completed bars (swing_high=invalid), rejecting open_short (AI500 funnel G3 gate)",
				d.Symbol, checks.Timeframe)
		}
		// Also reject if last completed 15m bar closed beyond the active G3 swing point.
		if s15 := data.TimeframeData["15m"]; s15 != nil {
			if c15 := completedBarsForChecks(s15); len(c15) > 0 {
				lastClose15 := c15[len(c15)-1].Close
				if d.Action == "open_long" && checks.SwingLow > 0 && lastClose15 < checks.SwingLow {
					return fmt.Errorf("%s violates Entry Timing (a) (last completed 15m close %s < G3 swing_low %s), wait one cycle — rejecting open_long (AI500 funnel timing gate)",
						d.Symbol, formatCompactPrice(lastClose15), formatCompactPrice(checks.SwingLow))
				}
				if d.Action == "open_short" && checks.SwingHigh > 0 && lastClose15 > checks.SwingHigh {
					return fmt.Errorf("%s violates Entry Timing (a) (last completed 15m close %s > G3 swing_high %s), wait one cycle — rejecting open_short (AI500 funnel timing gate)",
						d.Symbol, formatCompactPrice(lastClose15), formatCompactPrice(checks.SwingHigh))
				}
			}
		}
	}

	timingStatus, timingDetail := evaluateFunnelEntryTiming(data, checks, side)
	switch timingStatus {
	case FunnelTimingWaitA:
		return fmt.Errorf("%s violates Entry Timing (a) (%s), wait one cycle — rejecting %s (AI500 funnel timing gate)",
			d.Symbol, timingDetail, d.Action)
	case FunnelTimingWaitB:
		return fmt.Errorf("%s violates Entry Timing (b) (%s), wait one cycle — rejecting %s (AI500 funnel timing gate)",
			d.Symbol, timingDetail, d.Action)
	}

	return nil
}
