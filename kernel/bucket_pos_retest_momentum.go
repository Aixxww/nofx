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
// Bucket `pos_retest_momentum` (PRM1 — Shadow Pre-Registration Frozen 2026-12-25)
// Source: MOMENTUM-ROUTING-PREREG.md (FrozenRuleHash 6986ef9abd6c)
// Design: MOMENTUM-ROUTING-DESIGN.md (Gates G0–G11, RetestScore, prm_* telemetry)
//
// ⚠️ SHADOW-ONLY UNVALIDATED CANDIDATE:
//   - 100% Default-OFF behind dual lock (BUCKET_SHADOW_ENABLED=true AND
//     BUCKET_SHADOW_BUCKETS containing "pos_retest_momentum").
//   - Zero modifications to bucket_amp_momentum.go, existing six buckets'
//     evaluation/scoring logic, AutoTrader, AI500 live routing, p46_funnel,
//     kernel/engine*.go, or trader/.
//   - Pure deterministic function over causal snapshots (`CapturedAt <= evalHour`),
//     closed 5m flow_stats (`Ts + 300 <= evalHourUnix`), and strictly closed
//     4h / 1h / 15m klines (`OpenTime + Period <= evalHour`).
// ============================================================================

const (
	// G0–G2: Universe, liquidity, turnover, readiness & basis hygiene (§2.1)
	PRMMinQuoteVolumeUSD        = 10_000_000.0
	PRMMinOIValueUSD            = 5_000_000.0
	PRMMinTurnoverRatio         = 0.75    // QV24h / OI_value >= 0.75
	PRMMaxAbsBasis              = 0.0040  // |(MarkPrice - LastPrice) / MarkPrice| <= 40 bps both sides
	PRMShortMinBasisExclusive   = -0.0030 // (MarkPrice - LastPrice) / MarkPrice > -30 bps for short
	PRMOILookback1h             = 1 * time.Hour
	PRMOILookback4h             = 4 * time.Hour
	PRMFlowWindow1hSec          = 3600
	PRMFlowWindow4hSec          = 4 * 3600
	PRMMinFlowBuckets1h         = 10 // >= 10 / 12 closed 5m buckets in [evalHour-1h, evalHour)
	PRMMinFlowBuckets4h         = 36 // >= 36 / 48 closed 5m buckets in [evalHour-4h, evalHour)
	PRMPass1TopKPerDir          = 8  // Top 8 Pass-1 survivors per direction advance to 15m fetch
	PRMMinBTC4hBars             = 51
	PRMMinBTC1hBars             = 25
	PRMMinClosed4hBars          = 18 // >= 18 UTC-aligned closed 4h bars aggregated from closed 1h
	PRMStructLookback4hBars     = 24 // trailing up to 24 closed 4h bars for 5-bar macro fractals
	PRMMin15mBars               = 20 // >= 20 contiguous closed 15m bars
	PRMTargetCohortAbsChg24Pct  = 3.5
	PRMOppositeCooldownDuration = 8 * time.Hour

	// G3: Moderate trend & volatility band (§2.2 #1)
	PRMMinVolExpExclusive = 0.80 // 0.80 < vol_exp <= 2.40 (strictly > 0.80, orthogonal to p47_h5 <= 0.80)
	PRMMaxVolExp          = 2.40
	PRMMinAmp24Pct        = 5.5
	PRMMaxAmp24Pct        = 32.0
	PRMLongMinChg24Pct    = 3.5
	PRMLongMaxChg24Pct    = 22.0
	PRMShortMinChg24Pct   = -22.0
	PRMShortMaxChg24Pct   = -3.5
	PRMLongMinChg4Pct     = -2.0
	PRMShortMaxChg4Pct    = 2.0
	PRMEMA20SlopeLagBars  = 4 // EMA20_1h[-1] vs EMA20_1h[-5] (lag 4 hours)

	// G4: BTC 4h symmetric regime routing & 1h shock breaker (§2.2 #2)
	PRMBTC1hShockAbsPct  = 2.0  // |btc_chg_1h| >= 2.0% against direction
	PRMBTC1hShockATRMult = 1.80 // |btc_chg_1h| >= 1.80 * btc_atr14_1h_pct against direction
	PRMAlignedMinAbsRS24 = 2.0  // Long in up/range: rs24 >= +2.0; Short in down/range: rs24 <= -2.0
	PRMReboundMinAbsRS24 = 5.0  // downtrend_rebound: |rs24| >= 5.0 in direction
	PRMReboundMinAbsRS4  = 1.0  // downtrend_rebound: |rs4| >= 1.0 in direction
	PRMCounterMinAbsRS24 = 8.0  // Long in down / Short in up: |rs24| >= 8.0 in direction
	PRMCounterMinAbsRS4  = 2.0  // Long in down / Short in up: |rs4| >= 2.0 in direction

	// G5: Derivatives positioning divergence & OI retention fuel (§2.2 #3)
	PRMLongMinLSDiv           = 0.35    // top_ls_position - global_ls_account >= +0.35
	PRMShortMaxLSDiv          = -0.10   // top_ls_position - global_ls_account <= -0.10
	PRMMinOIChg4h             = -0.015  // oi_chg_4h >= -0.015 (orthogonal to b5_oi_flush <= -0.050)
	PRMLongMaxFundingExcl     = 0.0003  // funding_rate < +0.0003
	PRMShortMinFundingExcl    = -0.0003 // funding_rate > -0.0003
	PRMLSDivMarketMedianPivot = 0.30    // RetestScore pos_skew pivot: ls_div - 0.30 (long), -ls_div + 0.30 (short)

	// G6: Exhaustion, RSI & trailing 3h un-reclaimed pinbar veto (§2.2 #4)
	PRMExhaustMaxDist1hATR     = 2.40
	PRMExhaustLongMaxRSI1h     = 73.0
	PRMExhaustShortMinRSI1h    = 27.0
	PRMPinbarLookback1hBars    = 3
	PRMPinbarWickATR1hMult     = 1.50

	// G7a & G7b: Intra-bucket non-executing WATCH_* gates (§2.2 #5)
	PRMWatchMaxAbsChg1hPct   = 3.0    // -3.0% <= chg_1h <= +3.0%
	PRMWatchMaxTrueOppWick1h = 0.40   // true body-exterior opposing wick ratio <= 0.40
	PRMMinOIChg1h            = -0.015 // oi_chg_1h >= -0.015
	PRMLongMinTakerBuy1h     = 0.47   // taker_buy_ratio_1h >= 0.47
	PRMShortMaxTakerBuy1h    = 0.53   // taker_buy_ratio_1h <= 0.53

	// G9: Pass-2 15m EMA20 retest reclaim / failed-bounce rejection (§2.3 #1)
	PRMRetestLookback15mBars = 6    // 15m[-6..-1] (90 minutes)
	PRMRetestLookback1hBars  = 6    // 1h[-6..-1] vs Range_12h (1h[-12..-1])
	PRMRange12hBars          = 12   // 1h[-12..-1]
	PRMRetestTouchATR15mMult = 0.60 // EMA20_15m[-1] +/- 0.60 * ATR14_15m
	PRMMaxRetrace12hRatio    = 0.55 // <= 0.55 * Range_12h
	PRMMaxAbsDist15mATR      = 1.25 // Long in (0.00, +1.25], Short in [-1.25, 0.00)

	// G10 & G11: Hybrid stop geometry, 24x4h RoomR & TP1 = 1.25R exit (§2.3 #2)
	PRMStopATR15mPadMult     = 0.25  // |EntryRefPrice - pb_extreme| + 0.25 * ATR14_15m
	PRMStopATR1hFloorMult    = 1.20  // 1.20 * ATR14_1h floor
	PRMMinStopPct            = 0.015 // 1.5% minimum stop width
	PRMMaxStopPct            = 0.100 // 10.0% maximum stop width
	PRMMinRoomR              = 1.40  // RoomR >= 1.40 on 24x4h macro 5-bar fractals
	PRMUnboundedRoomRSentinel = 999.0
	PRMFixedTargetR          = 1.25  // TP1 = 1.25R (100% exit)
	PRMFixedTimeExitHours    = 12.0  // 12.0h horizon

	// Tier & regime-route explainability feature encodings
	PRMTierArmedExecutable   = 1.0
	PRMRouteArmedAligned     = 1.0
	PRMRouteArmedOverride    = 2.0

	// Bucket-specific first-failure telemetry reason codes (MOMENTUM-ROUTING-DESIGN.md §3.2)
	ReasonPRMLowTurnover          = "prm_low_turnover"
	ReasonPRM1hTBRUnavailable     = "prm_1h_tbr_unavailable"
	ReasonPRMBTCRegimeUnavailable = "prm_btc_regime_unavailable"
	ReasonPRMBasisDislocation     = "prm_basis_dislocation"
	ReasonPRMDormantOrOutOfBand   = "prm_dormant_or_out_of_band"
	ReasonPRMBTCMacroVeto         = "prm_btc_macro_veto"
	ReasonPRMPositioningNotAligned = "prm_positioning_not_aligned"
	ReasonPRMExhaustionVeto       = "prm_exhaustion_veto"
	ReasonPRMWatch1hExtended      = "prm_watch_1h_extended"
	ReasonPRMWatchFlowUnconfirmed = "prm_watch_flow_unconfirmed"
	ReasonPRMPass1Top8Cap         = "prm_pass1_top8_cap"
	ReasonPRMKline15mUnavailable  = "prm_15m_kline_unavailable"
	ReasonPRMWatchRetestPending   = "prm_watch_retest_pending"
	ReasonPRMInsufficientRoomR    = "prm_insufficient_room_r"
)

const prmCanonicalSpec = "PRM1:pos_retest_momentum:prereg_draft_20261225:" +
	"clock=utc_hour_closed_only;excl=[BTCUSDT,ETHUSDT];qv>=10000000;oival>=5000000;qv_oi_ratio>=0.75;" +
	"stale<=10m_hist15m_flowoi25m_ls2h;maturity>=60L_168S;basis_abs<=0.0040;short_basis>-0.0030;pass1_top8_per_dir;" +
	"trend_band:(vol_exp_in(0.80,2.40],amp24_in[5.5,32.0],long:(chg24_in[+3.5,+22.0],c1h>=ema20_1h,ema20_1h>ema20_1h_lag4,chg4>=-2.0),short:(chg24_in[-22.0,-3.5],c1h<=ema20_1h,ema20_1h<ema20_1h_lag4,chg4<=+2.0));" +
	"btc4h_routing:(btc1h_shock_veto:|btc1h|>=2.0pct_or_1.8atr14,long:(up_range:rs24>=+2.0,rebound:rs24>=+5.0&&rs4>=+1.0,down:rs24>=+8.0&&rs4>=+2.0),short:(down_range:rs24<=-2.0,rebound:rs24<=-5.0&&rs4<=-1.0,up:rs24<=-8.0&&rs4<=-2.0));" +
	"pos_fuel:(long:(top_ls-glob_ls>=+0.35,oi4h>=-0.015,fund<+0.0003),short:(top_ls-glob_ls<=-0.10,oi4h>=-0.015,fund>-0.0003));" +
	"exhaust_veto:(|c1h-ema20_1h|/atr14_1h<=2.40,rsi14_1h<=73L_>=27S,no_pinbar3h_1.5atr_unreclaimed);" +
	"pass1_watch_gates:(chg1h_in[-3.0,+3.0],true_opp_wick1h<=0.40,oi1h>=-0.015,(nf4h_aligned_36of48||nf1h_aligned_10of12),tbr1h>=0.47L_<=0.53S);" +
	"pass2_retest15m:(bars15m>=20,touch6x15m_ema20_0.60atr15m,retrace<=0.55_range12h,reclaim_or_reject:(c1_vs_ema20&&(c1_body_dir||(c2_vs_ema20&&c2_body_dir))),|dist15m_atr|<=1.25);" +
	"stop:(max(|entry-pb6x15m_ext|+0.25atr15m,1.20*atr14_1h),stop_pct_in[0.015,0.100],room_r_24x4h>=1.40);" +
	"exit:(mode=p47_time_sl,tp1=1.25R_100pct,max_hold=12.0h,1m_sl_first,fee_taker=0.0015_stress=0.0025_maker=0.00095);" +
	"cooldown:(same_dir=12h_hour,opp_dir=8h_hour,post_stop=6h_2stops36h=24h);caps:(router_slots=1_prob_2_port,1_per_hr,4_per_day_total_3_per_leg)"

var posRetestMomentumRuleHash = FrozenRuleHash(prmCanonicalSpec)

// PosRetestMomentumEvaluator implements the frozen pos_retest_momentum (PRM1)
// pure BucketEvaluator with zero external I/O.
type PosRetestMomentumEvaluator struct{}

// NewPosRetestMomentumEvaluator constructs the pure pos_retest_momentum evaluator.
func NewPosRetestMomentumEvaluator() *PosRetestMomentumEvaluator {
	return &PosRetestMomentumEvaluator{}
}

func (e *PosRetestMomentumEvaluator) BucketID() string {
	return store.BucketIDPosRetestMomentum
}

func (e *PosRetestMomentumEvaluator) RuleHash() string {
	return posRetestMomentumRuleHash
}

func (e *PosRetestMomentumEvaluator) IsUnvalidatedCandidate() bool {
	return true
}

func prmClip(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// evaluatePRMBTCMacroState evaluates BTCUSDT closed 4h (>= 51 bars) and closed 1h
// (>= 25 bars) macro regime, 24h/4h/1h returns, and 1h ATR14% (Design §2 Row 8).
func evaluatePRMBTCMacroState(symbols []RouteSymbolInput, evalHour time.Time) ampBTCMacroState {
	st := evaluateAmpBTCMacroState(symbols, evalHour)
	if !st.OK {
		return ampBTCMacroState{}
	}
	for i := range symbols {
		if market.Normalize(strings.TrimSpace(symbols[i].Symbol)) == "BTCUSDT" {
			closed1h, _ := resolveClosed1hBars(symbols[i], evalHour)
			if len(closed1h) < PRMMinBTC1hBars {
				return ampBTCMacroState{}
			}
			return st
		}
	}
	return ampBTCMacroState{}
}

// computePRMRetestScore implements Design §3.1 G8 deterministic RetestScore:
//
//	RetestScore = 0.35*clip(pos_skew/0.50, 0, 4)
//	            + 0.30*clip(s*chg_24h/max(4*ATR14_1h_pct, 0.4), 0, 4)
//	            + 0.20*clip((|nf_4h|/QV_24h)/0.005, 0, 4)
//	            + 0.15*clip(1 + oi_chg_4h/0.02, 0, 4)
//
// where pos_skew = ls_div - 0.30 (long) and pos_skew = -ls_div + 0.30 (short).
func computePRMRetestScore(isShort bool, lsDiv, chg24h, atr14Pct, nf4h, qv24h, oiChg4h float64) float64 {
	s := 1.0
	posSkew := lsDiv - PRMLSDivMarketMedianPivot
	if isShort {
		s = -1.0
		posSkew = -lsDiv + PRMLSDivMarketMedianPivot
	}
	c1 := prmClip(posSkew/0.50, 0.0, 4.0)
	denom2 := math.Max(4.0*atr14Pct, 0.4)
	c2 := prmClip((s*chg24h)/denom2, 0.0, 4.0)
	var c3 float64
	if qv24h > 0 {
		c3 = prmClip((math.Abs(nf4h)/qv24h)/0.005, 0.0, 4.0)
	}
	c4 := prmClip(1.0+(oiChg4h/0.02), 0.0, 4.0)
	return 0.35*c1 + 0.30*c2 + 0.20*c3 + 0.15*c4
}

// computePRM4hOpposingRoom computes unobstructed distance to the nearest opposing
// 5-bar fractal across ONLY the trailing up-to-24 closed 4h bars (Prereg §2.3 #2,
// Design §3.1 #10 — avoiding 48x1h pullback-high false self-veto).
func computePRM4hOpposingRoom(
	closed4h []market.KlineBar,
	evalHour time.Time,
	entryPrice float64,
	isShort bool,
) (roomDist float64, unbounded, htfBarsOK bool) {
	if entryPrice <= 0 || len(closed4h) < PRMMinClosed4hBars {
		return 0, false, false
	}
	wantLatest4hMs := evalHour.UTC().Truncate(4 * time.Hour).Add(-4 * time.Hour).UnixMilli()
	if closed4h[len(closed4h)-1].Time != wantLatest4hMs {
		return 0, false, false
	}
	win4h := closed4h
	if len(win4h) > PRMStructLookback4hBars {
		win4h = win4h[len(win4h)-PRMStructLookback4hBars:]
	}
	var d float64
	var found bool
	if !isShort {
		d, found = nearestOpposingPivotHigh(win4h, entryPrice)
	} else {
		d, found = nearestOpposingPivotLow(win4h, entryPrice)
	}
	if !found {
		return math.Inf(1), true, true
	}
	return d, false, true
}

func checkPRMCooldown(
	cooldowns map[string]time.Time,
	sym, dir string,
	evalHour time.Time,
) (blocked bool, detail string) {
	sameKey := P47CooldownKey(sym, dir)
	if lastSame, ok := cooldowns[sameKey]; ok && !lastSame.IsZero() {
		lastSameHour := lastSame.UTC().Truncate(time.Hour)
		if !evalHour.Before(lastSameHour) && evalHour.Sub(lastSameHour) < RouteCooldownDuration {
			rem := RouteCooldownDuration - evalHour.Sub(lastSameHour)
			return true, fmt.Sprintf("same_dir_last_trigger_hour=%s remaining=%s", lastSameHour.Format(time.RFC3339), rem)
		}
	}
	oppDir := "short"
	if dir == "short" {
		oppDir = "long"
	}
	oppKey := P47CooldownKey(sym, oppDir)
	if lastOpp, ok := cooldowns[oppKey]; ok && !lastOpp.IsZero() {
		lastOppHour := lastOpp.UTC().Truncate(time.Hour)
		if !evalHour.Before(lastOppHour) && evalHour.Sub(lastOppHour) < PRMOppositeCooldownDuration {
			rem := PRMOppositeCooldownDuration - evalHour.Sub(lastOppHour)
			return true, fmt.Sprintf("opp_dir_whipsaw_last_trigger_hour=%s remaining=%s", lastOppHour.Format(time.RFC3339), rem)
		}
	}
	return false, ""
}

type prmPass1Survivor struct {
	symIn          RouteSymbolInput
	sym            string
	dir            string
	isShort        bool
	curSnap        RouteSnapshotPoint
	oiValUSD       float64
	inTargetCohort bool
	closed1h       []market.KlineBar
	closed4h       []market.KlineBar

	retestScore      float64
	regimeRouteVal   float64
	regimeRouteLabel string
	lsDiv            float64
	volExp           float64
	amp24hPct        float64
	atr14_1h         float64
	atr14Pct         float64
	ema20_1h         float64
	rsi14_1h         float64
	chg1h            float64
	chg4h            float64
	chg24h           float64
	rs24h            float64
	rs4h             float64
	oiChg1h          float64
	oiChg4h          float64
	takerBuyRatio1h  float64
}

func (e *PosRetestMomentumEvaluator) Evaluate(in RouteEvalInput) RouteEvalOutput {
	evalTime := in.EvalTime.UTC()
	evalHour := evalTime.Truncate(time.Hour)
	evalHourUnix := evalHour.Unix()
	evalHourMs := evalHour.UnixMilli()
	const (
		hourMs       int64 = 3600 * 1000
		fifteenMinMs int64 = 15 * 60 * 1000
	)
	wantLatest4hMs := evalHour.Truncate(4 * time.Hour).Add(-4 * time.Hour).UnixMilli()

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

	btcState := evaluatePRMBTCMacroState(in.Symbols, evalHour)

	universeTotal := 0
	eligibleN := 0
	dataReadyN := 0
	targetEligibleN := 0
	targetReadyN := 0

	pass1ByDir := map[string][]prmPass1Survivor{
		"long":  nil,
		"short": nil,
	}

	for _, symIn := range in.Symbols {
		sym := market.Normalize(strings.TrimSpace(symIn.Symbol))
		if sym == "" {
			continue
		}
		universeTotal++

		// G0.1: Exclude BTCUSDT and ETHUSDT (BTCUSDT loaded solely as macro clock).
		if sym == "BTCUSDT" || sym == "ETHUSDT" {
			addSuppression(sym, "", ReasonRouteExcludedCoin, "excluded macro major (BTCUSDT/ETHUSDT)")
			continue
		}
		if len(in.ExcludedSymbols) > 0 && in.ExcludedSymbols[sym] {
			addSuppression(sym, "", ReasonRouteExcludedCoin, "excluded by strategy config")
			continue
		}

		// G0.2: Strictly causal snapshot `CapturedAt <= evalHour` with staleness <= 10m (600s).
		curSnap, hasSnap := ResolveSnapshotAsOf(symIn, evalHour, evalTime, RouteMaxSnapshotStaleness)
		if !hasSnap {
			// LoadRouteUniverseData skips SnapshotsHistoryBatch for <$10M symbols; attribute
			// low-volume symbols accurately without ever admitting >=$10M post-evalHour snapshots.
			if snapAtEval, okEval := ResolveSnapshotAsOf(symIn, evalTime, evalTime, RouteMaxSnapshotStaleness); okEval &&
				snapAtEval.QuoteVolume24h >= 0 && snapAtEval.QuoteVolume24h < PRMMinQuoteVolumeUSD {
				addSuppression(sym, "", ReasonRouteLowQuoteVolume,
					fmt.Sprintf("quote_vol=%.2f < %.2f", snapAtEval.QuoteVolume24h, PRMMinQuoteVolumeUSD))
				continue
			}
			if symIn.LastPrice <= 0 || math.IsNaN(symIn.LastPrice) || math.IsInf(symIn.LastPrice, 0) {
				addSuppression(sym, "", ReasonRouteInvalidPrice, fmt.Sprintf("last_price=%.6g", symIn.LastPrice))
			} else {
				addSuppression(sym, "", ReasonRouteSnapshotStale, "no causal snapshot at or before evalHour within 10m")
			}
			continue
		}
		if curSnap.MarkPrice <= 0 || math.IsNaN(curSnap.MarkPrice) || math.IsInf(curSnap.MarkPrice, 0) {
			addSuppression(sym, "", ReasonRouteInvalidPrice, fmt.Sprintf("mark_price=%.6g", curSnap.MarkPrice))
			continue
		}

		// G0.3: 24h QuoteVolume >= $10,000,000.
		if curSnap.QuoteVolume24h < PRMMinQuoteVolumeUSD || math.IsNaN(curSnap.QuoteVolume24h) || math.IsInf(curSnap.QuoteVolume24h, 0) {
			addSuppression(sym, "", ReasonRouteLowQuoteVolume,
				fmt.Sprintf("quote_vol=%.2f < %.2f", curSnap.QuoteVolume24h, PRMMinQuoteVolumeUSD))
			continue
		}

		// G0.4 & G0.5: Separate known low OI / low turnover from missing OI (!hasOIVal)
		// so missing OI degrades coverage percentages while failing closed (§2.1 #2).
		oiValUSD, hasOIVal := ExtractDualTableOIValueUSD(symIn, curSnap, evalHour, RouteMaxSnapshotStaleness)
		if hasOIVal && oiValUSD < PRMMinOIValueUSD {
			addSuppression(sym, "", ReasonRouteOIMissingOrLow,
				fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", oiValUSD, hasOIVal, PRMMinOIValueUSD))
			continue
		}
		if hasOIVal && (curSnap.QuoteVolume24h/oiValUSD) < PRMMinTurnoverRatio {
			addSuppression(sym, "", ReasonPRMLowTurnover,
				fmt.Sprintf("qv_oi_ratio=%.3f < %.2f", curSnap.QuoteVolume24h/oiValUSD, PRMMinTurnoverRatio))
			continue
		}

		if !curSnap.FundingKnown || math.IsNaN(curSnap.FundingRate) || math.IsInf(curSnap.FundingRate, 0) {
			addSuppression(sym, "", ReasonRouteFundingUnavailable, "funding_rate unavailable")
			continue
		}

		closed1h, closedRaw1h := resolveClosed1hBars(symIn, evalHour)
		atr14_1h, atr56_1h, completed1hBars, okATR14_1h, okATR56_1h := ComputeCompleted1hATRs(closed1h, evalHour)
		if !okATR14_1h && symIn.ATR14_1h > 0 && !math.IsNaN(symIn.ATR14_1h) && !math.IsInf(symIn.ATR14_1h, 0) {
			atr14_1h = symIn.ATR14_1h
			okATR14_1h = true
		}
		if !okATR56_1h && symIn.ATR56_1h > 0 && !math.IsNaN(symIn.ATR56_1h) && !math.IsInf(symIn.ATR56_1h, 0) {
			atr56_1h = symIn.ATR56_1h
			okATR56_1h = true
		}
		if symIn.Completed1hBars > completed1hBars {
			completed1hBars = symIn.Completed1hBars
		}

		// Newly listed contracts (< 60 completed 1h bars when 1h history up to evalHour-1h
		// was fetched cleanly) are excluded by listing maturity before eligibleN.
		if !in.DeferATR && len(closed1h) > 0 && closed1h[len(closed1h)-1].Time == evalHourMs-hourMs &&
			completed1hBars < RouteMinLongMaturity1hBars {
			addSuppression(sym, "", ReasonRouteInsufficientMaturity,
				fmt.Sprintf("completed_1h_bars=%d < %d", completed1hBars, RouteMinLongMaturity1hBars))
			continue
		}

		eligibleN++

		by1h := make(map[int64]market.KlineBar, len(closed1h))
		for _, b := range closed1h {
			by1h[b.Time] = b
		}
		chg1h, okChg1h := computeClosed1hReturnPct(by1h, evalHourMs, 1)
		chg4h, okChg4h := computeClosed1hReturnPct(by1h, evalHourMs, 4)
		chg24h, okChg24h := computeClosed1hReturnPct(by1h, evalHourMs, 24)

		// Target cohort (Design §3.2): eligible symbols with |chg_24h| >= 3.5%.
		cohortChg24 := curSnap.PriceChange24hPct
		if okChg24h {
			cohortChg24 = chg24h
		}
		inTargetCohort := math.Abs(cohortChg24) >= PRMTargetCohortAbsChg24Pct
		if inTargetCohort {
			targetEligibleN++
		}

		markReadyNow := func() {
			dataReadyN++
			if inTargetCohort {
				targetReadyN++
			}
		}

		// G1: Causal DB & BTC macro readiness checks (§2.1 #2)
		oiNow, _, okOINow := ExtractDualTableContractOIAsOf(symIn, evalHour, evalTime, evalHour, RouteMaxSnapshotStaleness)
		oi1h, _, okOI1h := ExtractDualTableContractOIAsOf(symIn, evalHour.Add(-PRMOILookback1h), evalTime, evalHour, RouteMaxHistSnapshotStaleness)
		oi4h, _, okOI4h := ExtractDualTableContractOIAsOf(symIn, evalHour.Add(-PRMOILookback4h), evalTime, evalHour, RouteMaxHistSnapshotStaleness)
		okOIDeltas := okOINow && okOI1h && okOI4h && oiNow > 0 && oi1h > 0 && oi4h > 0

		globalLS, topLSPos, _, okLS := ExtractClosedLSAsOf(symIn.FlowBuckets, evalHourUnix, int64(RouteMaxLSStaleness.Seconds()))
		nf4h, nf4hBuckets := ExtractClosedNetFlowWindow(symIn.FlowBuckets, evalHourUnix, PRMFlowWindow4hSec)
		nf1h, nf1hBuckets := ExtractClosedNetFlowWindow(symIn.FlowBuckets, evalHourUnix, PRMFlowWindow1hSec)
		okFlow4h := nf4hBuckets >= PRMMinFlowBuckets4h
		okFlow1h := nf1hBuckets >= PRMMinFlowBuckets1h

		if !hasOIVal {
			addSuppression(sym, "", ReasonRouteOIMissingOrLow,
				fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", oiValUSD, hasOIVal, PRMMinOIValueUSD))
			continue
		}
		if !btcState.OK {
			addSuppression(sym, "", ReasonPRMBTCRegimeUnavailable, "BTCUSDT closed 4h/1h regime & ATR inputs unavailable")
			continue
		}
		if !okOIDeltas {
			addSuppression(sym, "", ReasonRouteContractOIMissing, "missing current, t-1h, or t-4h base contract OI")
			continue
		}
		if !okLS {
			addSuppression(sym, "", ReasonRouteLSMissingOrStale, "missing or stale (>2h) official global_ls_account/top_ls_position")
			continue
		}
		if !okFlow4h {
			addSuppression(sym, "", ReasonRouteFlowBucketShortage,
				fmt.Sprintf("closed_flow_buckets_4h=%d < %d in [H-4h, H)", nf4hBuckets, PRMMinFlowBuckets4h))
			continue
		}

		oiChg1h := oiNow/oi1h - 1.0
		oiChg4h := oiNow/oi4h - 1.0
		lsDiv := topLSPos - globalLS
		basis := (curSnap.MarkPrice - curSnap.LastPrice) / curSnap.MarkPrice

		hasNo1hInput := len(symIn.Bars1h) == 0 && len(symIn.Klines1h) == 0
		if in.DeferATR && hasNo1hInput {
			// Overflow (>220 QV rank) DB pre-1h coarse screen: emit candidate so
			// BucketShadowService fetches 1h klines and re-runs DeferATR Pass-1
			// with exact 1h RetestScore ranking before Top-8 15m survivor selection.
			markReadyNow()
			if math.Abs(basis) > PRMMaxAbsBasis {
				addSuppression(sym, "", ReasonPRMBasisDislocation,
					fmt.Sprintf("abs_basis=%.6f > %.4f", math.Abs(basis), PRMMaxAbsBasis))
				continue
			}
			var candDir string
			longFlowOK := nf4h > 0 || (okFlow1h && nf1h > 0)
			shortFlowOK := nf4h < 0 || (okFlow1h && nf1h < 0)
			if lsDiv >= PRMLongMinLSDiv && oiChg4h >= PRMMinOIChg4h && oiChg1h >= PRMMinOIChg1h &&
				curSnap.FundingRate < PRMLongMaxFundingExcl && longFlowOK &&
				btcState.Chg1hPct > -PRMBTC1hShockAbsPct &&
				btcState.Chg1hPct > -PRMBTC1hShockATRMult*btcState.ATR14_1hPct {
				candDir = "long"
			} else if lsDiv <= PRMShortMaxLSDiv && oiChg4h >= PRMMinOIChg4h && oiChg1h >= PRMMinOIChg1h &&
				curSnap.FundingRate > PRMShortMinFundingExcl && shortFlowOK &&
				btcState.Chg1hPct < PRMBTC1hShockAbsPct &&
				btcState.Chg1hPct < PRMBTC1hShockATRMult*btcState.ATR14_1hPct {
				if basis <= PRMShortMinBasisExclusive {
					addSuppression(sym, "short", ReasonRouteShortSqueezeHazard,
						fmt.Sprintf("mark_last_basis=%.6f <= %.6f", basis, PRMShortMinBasisExclusive))
					continue
				}
				candDir = "short"
			}
			if candDir == "" {
				addSuppression(sym, "", ReasonPRMPositioningNotAligned, "DB pre-1h positioning/flow screen not matched")
				continue
			}
			if cdBlocked, cdDetail := checkPRMCooldown(out.NextCooldowns, sym, candDir, evalHour); cdBlocked {
				addSuppression(sym, candDir, ReasonRouteCooldownActive, cdDetail)
				continue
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
				TargetR:                PRMFixedTargetR,
				QuoteVolume24h:         curSnap.QuoteVolume24h,
				OpenInterestValueUSD:   &oiCopy,
				FundingRate:            curSnap.FundingRate,
				FundingKnown:           curSnap.FundingKnown,
				ExitMode:               store.RouteExitModeP47TimeSL,
				TimeExitHours:          PRMFixedTimeExitHours,
				MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()),
				VetoMode:               store.RouteVetoModePureVeto,
			})
			continue
		}

		// G1 (continued): closed 1h maturity (>= 60), contiguous 25x1h window, EMA20_1h ([-1] & [-5]),
		// RSI14_1h, ATR14_1h, ATR56_1h, >= 18 closed UTC-aligned 4h bars, and raw 1h TBR.
		if len(closed1h) > 0 && completed1hBars < RouteMinLongMaturity1hBars {
			addSuppression(sym, "", ReasonRouteInsufficientMaturity,
				fmt.Sprintf("completed_1h_bars=%d < %d", completed1hBars, RouteMinLongMaturity1hBars))
			continue
		}

		n1h := len(closed1h)
		contiguous25_1h := n1h >= 25
		if contiguous25_1h {
			for k := 0; k < 25; k++ {
				wantTs := evalHourMs - int64(25-k)*hourMs
				if closed1h[n1h-25+k].Time != wantTs {
					contiguous25_1h = false
					break
				}
			}
		}
		ema20Series1h, okEMA20_1h := computeEMASeriesFull(closed1h, 20)
		rsi14_1h, okRSI1h := computeWilderRSI14(closed1h)

		if completed1hBars < RouteMinLongMaturity1hBars || !contiguous25_1h ||
			!okChg1h || !okChg4h || !okChg24h ||
			!okATR14_1h || !okATR56_1h || atr14_1h <= 0 || atr56_1h <= 0 ||
			!okEMA20_1h || len(ema20Series1h) < 5 || !okRSI1h {
			addSuppression(sym, "", ReasonRouteATRUnavailable,
				"closed 1h kline window (>=60 bars, 25 contiguous) or ATR14/ATR56/EMA20/RSI14 unavailable")
			continue
		}

		closed4h := aggregateClosed4hFrom1h(closed1h, evalHour)
		if len(closed4h) < PRMMinClosed4hBars {
			if f4 := filterClosedKlineBars(symIn.Bars4h, 4*hourMs, evalHour); len(f4) > len(closed4h) {
				closed4h = f4
			}
		}
		if len(closed4h) == 0 || closed4h[len(closed4h)-1].Time != wantLatest4hMs {
			addSuppression(sym, "", ReasonRouteATRUnavailable,
				"closed UTC-aligned 4h bars unavailable or misaligned with latest closed 4h slot")
			continue
		}
		if len(closed4h) < PRMMinClosed4hBars {
			markReadyNow()
			addSuppression(sym, "", ReasonRouteInsufficientMaturity,
				fmt.Sprintf("closed_4h_bars=%d < %d", len(closed4h), PRMMinClosed4hBars))
			continue
		}

		var takerBuyRatio1h float64
		okTakerBuy := false
		if len(closedRaw1h) > 0 {
			lastRaw := closedRaw1h[len(closedRaw1h)-1]
			if lastRaw.OpenTime == evalHourMs-hourMs && lastRaw.QuoteVolume > 0 &&
				!math.IsNaN(lastRaw.QuoteVolume) && !math.IsInf(lastRaw.QuoteVolume, 0) &&
				!math.IsNaN(lastRaw.TakerBuyQuoteVolume) && !math.IsInf(lastRaw.TakerBuyQuoteVolume, 0) &&
				lastRaw.TakerBuyQuoteVolume >= 0 {
				takerBuyRatio1h = lastRaw.TakerBuyQuoteVolume / lastRaw.QuoteVolume
				okTakerBuy = !math.IsNaN(takerBuyRatio1h) && !math.IsInf(takerBuyRatio1h, 0)
			}
		}
		if !okTakerBuy {
			addSuppression(sym, "", ReasonPRM1hTBRUnavailable,
				"latest closed 1h QuoteVolume/TakerBuyQuoteVolume unavailable")
			continue
		}

		// Compute 24h amplitude %: prefer current snapshot official (High24h - Low24h)/Low24h * 100,
		// falling back to trailing 24 closed 1h bars when snapshot range is absent/invalid (§2.2 #1).
		var amp24hPct float64
		snapRangeOK := (curSnap.Range24hKnown || (curSnap.High24h > 0 && curSnap.Low24h > 0)) &&
			curSnap.Low24h > 0 && curSnap.High24h >= curSnap.Low24h &&
			!math.IsNaN(curSnap.High24h) && !math.IsNaN(curSnap.Low24h) &&
			!math.IsInf(curSnap.High24h, 0) && !math.IsInf(curSnap.Low24h, 0)
		if snapRangeOK {
			amp24hPct = (curSnap.High24h - curSnap.Low24h) / curSnap.Low24h * 100.0
		} else {
			win24 := closed1h[n1h-24 : n1h]
			hi24, lo24 := win24[0].High, win24[0].Low
			for _, b := range win24[1:] {
				if b.High > hi24 {
					hi24 = b.High
				}
				if b.Low < lo24 {
					lo24 = b.Low
				}
			}
			if lo24 <= 0 || hi24 < lo24 {
				addSuppression(sym, "", ReasonRouteATRUnavailable, "degenerate 24h high-low range")
				continue
			}
			amp24hPct = (hi24 - lo24) / lo24 * 100.0
		}

		// G2 (both sides): |basis| <= 0.0040 (40 bps) (§2.1 #2)
		if math.Abs(basis) > PRMMaxAbsBasis {
			markReadyNow()
			addSuppression(sym, "", ReasonPRMBasisDislocation,
				fmt.Sprintf("abs_basis=%.6f > %.4f", math.Abs(basis), PRMMaxAbsBasis))
			continue
		}

		// G3: Moderate trend & volatility band (§2.2 #1)
		volExp := atr14_1h / atr56_1h
		ema20_1h := ema20Series1h[n1h-1]
		ema20_1hLag4 := ema20Series1h[n1h-1-PRMEMA20SlopeLagBars] // EMA20_1h[-5]
		lastBar1h := closed1h[n1h-1]
		close1hLast := lastBar1h.Close

		bandCommonOK := volExp > PRMMinVolExpExclusive && volExp <= PRMMaxVolExp &&
			amp24hPct >= PRMMinAmp24Pct && amp24hPct <= PRMMaxAmp24Pct

		var dir string
		isShort := false
		if bandCommonOK {
			if chg24h >= PRMLongMinChg24Pct && chg24h <= PRMLongMaxChg24Pct &&
				close1hLast >= ema20_1h &&
				ema20_1h > ema20_1hLag4 &&
				chg4h >= PRMLongMinChg4Pct {
				dir = "long"
			} else if chg24h >= PRMShortMinChg24Pct && chg24h <= PRMShortMaxChg24Pct &&
				close1hLast <= ema20_1h &&
				ema20_1h < ema20_1hLag4 &&
				chg4h <= PRMShortMaxChg4Pct {
				dir = "short"
				isShort = true
			}
		}
		if dir == "" {
			markReadyNow()
			addSuppression(sym, "", ReasonPRMDormantOrOutOfBand,
				fmt.Sprintf("G3 trend/vol band not matched (vol_exp=%.3f amp24=%.2f%% chg24=%+.2f%% chg4=%+.2f%% c1h=%.6g ema20=%.6g ema20_lag4=%.6g)",
					volExp, amp24hPct, chg24h, chg4h, close1hLast, ema20_1h, ema20_1hLag4))
			continue
		}

		// Short-leg listing maturity (>= 168 1h bars) & backwardation ban (basis > -0.0030) (§2.1 #2)
		if isShort {
			if completed1hBars < RouteMinShortMaturity1hBars {
				markReadyNow()
				addSuppression(sym, "short", ReasonRouteInsufficientMaturity,
					fmt.Sprintf("completed_1h_bars=%d < %d (short maturity floor)", completed1hBars, RouteMinShortMaturity1hBars))
				continue
			}
			if basis <= PRMShortMinBasisExclusive {
				markReadyNow()
				addSuppression(sym, "short", ReasonRouteShortSqueezeHazard,
					fmt.Sprintf("mark_last_basis=%.6f <= %.6f", basis, PRMShortMinBasisExclusive))
				continue
			}
		}

		// G4: BTC 4h symmetric regime routing & acute BTC 1h shock breaker (§2.2 #2)
		rs24h := chg24h - btcState.Chg24hPct
		rs4h := chg4h - btcState.Chg4hPct
		btcMacroOK := false
		regimeRouteVal := PRMRouteArmedAligned
		regimeRouteLabel := "ARMED_ALIGNED"
		if !isShort {
			shockVeto := btcState.Chg1hPct <= -PRMBTC1hShockAbsPct ||
				btcState.Chg1hPct <= -PRMBTC1hShockATRMult*btcState.ATR14_1hPct
			if !shockVeto {
				switch btcState.Regime {
				case TP1BTCRegimeUp, TP1BTCRegimeRange:
					btcMacroOK = rs24h >= PRMAlignedMinAbsRS24
				case TP1BTCRegimeDowntrendRebound:
					btcMacroOK = rs24h >= PRMReboundMinAbsRS24 && rs4h >= PRMReboundMinAbsRS4
					regimeRouteVal = PRMRouteArmedOverride
					regimeRouteLabel = "ARMED_RS_OVERRIDE"
				case TP1BTCRegimeDown:
					btcMacroOK = rs24h >= PRMCounterMinAbsRS24 && rs4h >= PRMCounterMinAbsRS4
					regimeRouteVal = PRMRouteArmedOverride
					regimeRouteLabel = "ARMED_RS_OVERRIDE"
				}
			}
		} else {
			shockVeto := btcState.Chg1hPct >= PRMBTC1hShockAbsPct ||
				btcState.Chg1hPct >= PRMBTC1hShockATRMult*btcState.ATR14_1hPct
			if !shockVeto {
				switch btcState.Regime {
				case TP1BTCRegimeDown, TP1BTCRegimeRange:
					btcMacroOK = rs24h <= -PRMAlignedMinAbsRS24
				case TP1BTCRegimeDowntrendRebound:
					btcMacroOK = rs24h <= -PRMReboundMinAbsRS24 && rs4h <= -PRMReboundMinAbsRS4
					regimeRouteVal = PRMRouteArmedOverride
					regimeRouteLabel = "ARMED_RW_OVERRIDE"
				case TP1BTCRegimeUp:
					btcMacroOK = rs24h <= -PRMCounterMinAbsRS24 && rs4h <= -PRMCounterMinAbsRS4
					regimeRouteVal = PRMRouteArmedOverride
					regimeRouteLabel = "ARMED_RW_OVERRIDE"
				}
			}
		}
		if !btcMacroOK {
			markReadyNow()
			addSuppression(sym, dir, ReasonPRMBTCMacroVeto,
				fmt.Sprintf("BTC 4h regime=%s btc1h=%+.2f%% (atr=%.2f%%) rs24=%+.2f%% rs4=%+.2f%% vetoed %s",
					btcState.Regime, btcState.Chg1hPct, btcState.ATR14_1hPct, rs24h, rs4h, dir))
			continue
		}

		// G5: Derivatives positioning divergence & OI retention fuel (§2.2 #3)
		posFuelOK := false
		if !isShort {
			posFuelOK = lsDiv >= PRMLongMinLSDiv &&
				oiChg4h >= PRMMinOIChg4h &&
				curSnap.FundingRate < PRMLongMaxFundingExcl
		} else {
			posFuelOK = lsDiv <= PRMShortMaxLSDiv &&
				oiChg4h >= PRMMinOIChg4h &&
				curSnap.FundingRate > PRMShortMinFundingExcl
		}
		if !posFuelOK {
			markReadyNow()
			addSuppression(sym, dir, ReasonPRMPositioningNotAligned,
				fmt.Sprintf("G5 positioning fuel unaligned for %s: ls_div=%+.4f oi4h=%+.4f funding=%.6f",
					dir, lsDiv, oiChg4h, curSnap.FundingRate))
			continue
		}

		// G6: Exhaustion, RSI & trailing 3h un-reclaimed opposing pinbar veto (§2.2 #4)
		dist1hEMA20ATR := math.Abs(close1hLast-ema20_1h) / atr14_1h
		rsiExhausted := (!isShort && rsi14_1h > PRMExhaustLongMaxRSI1h) ||
			(isShort && rsi14_1h < PRMExhaustShortMinRSI1h)
		pinbarVeto := false
		for _, b := range closed1h[n1h-PRMPinbarLookback1hBars : n1h] {
			if !isShort {
				upperWick := b.High - math.Max(b.Open, b.Close)
				if upperWick >= PRMPinbarWickATR1hMult*atr14_1h && close1hLast < b.High {
					pinbarVeto = true
					break
				}
			} else {
				lowerWick := math.Min(b.Open, b.Close) - b.Low
				if lowerWick >= PRMPinbarWickATR1hMult*atr14_1h && close1hLast > b.Low {
					pinbarVeto = true
					break
				}
			}
		}
		if dist1hEMA20ATR > PRMExhaustMaxDist1hATR || rsiExhausted || pinbarVeto {
			markReadyNow()
			addSuppression(sym, dir, ReasonPRMExhaustionVeto,
				fmt.Sprintf("G6 exhaustion veto: dist1h_atr=%.3f rsi14_1h=%.2f pinbar3h=%v",
					dist1hEMA20ATR, rsi14_1h, pinbarVeto))
			continue
		}

		// G7a: Intra-bucket WATCH_CHASE_COOLDOWN (`prm_watch_1h_extended` — non-executing) (§2.2 #5)
		barRange1h := lastBar1h.High - lastBar1h.Low
		trueOppWick1h := 0.0
		if barRange1h > 0 {
			if !isShort {
				trueOppWick1h = (lastBar1h.High - math.Max(lastBar1h.Open, lastBar1h.Close)) / barRange1h
			} else {
				trueOppWick1h = (math.Min(lastBar1h.Open, lastBar1h.Close) - lastBar1h.Low) / barRange1h
			}
		}
		if chg1h < -PRMWatchMaxAbsChg1hPct || chg1h > PRMWatchMaxAbsChg1hPct || trueOppWick1h > PRMWatchMaxTrueOppWick1h {
			markReadyNow()
			addSuppression(sym, dir, ReasonPRMWatch1hExtended,
				fmt.Sprintf("WATCH_CHASE_COOLDOWN: chg1h=%+.2f%% true_opp_wick1h=%.3f", chg1h, trueOppWick1h))
			continue
		}

		// G7b: Intra-bucket WATCH_FLOW_UNCONFIRMED (`prm_watch_flow_unconfirmed` — non-executing) (§2.2 #5)
		tbrOK := (!isShort && takerBuyRatio1h >= PRMLongMinTakerBuy1h) ||
			(isShort && takerBuyRatio1h <= PRMShortMaxTakerBuy1h)
		nf4hAligned := (!isShort && nf4h > 0) || (isShort && nf4h < 0)
		nf1hAligned := (!isShort && nf1h > 0) || (isShort && nf1h < 0)

		if oiChg1h < PRMMinOIChg1h || !tbrOK {
			markReadyNow()
			addSuppression(sym, dir, ReasonPRMWatchFlowUnconfirmed,
				fmt.Sprintf("WATCH_FLOW_UNCONFIRMED: oi1h=%+.4f tbr1h=%.4f", oiChg1h, takerBuyRatio1h))
			continue
		}
		if !nf4hAligned {
			if !okFlow1h {
				addSuppression(sym, dir, ReasonRouteFlowBucketShortage,
					fmt.Sprintf("closed_flow_buckets_1h=%d < %d for G7b 1h net_flow flip", nf1hBuckets, PRMMinFlowBuckets1h))
				continue
			}
			if !nf1hAligned {
				markReadyNow()
				addSuppression(sym, dir, ReasonPRMWatchFlowUnconfirmed,
					fmt.Sprintf("WATCH_FLOW_UNCONFIRMED: nf4h=%+.2f nf1h=%+.2f unaligned for %s", nf4h, nf1h, dir))
				continue
			}
		}

		// G8: Hour-anchored 12h same-dir / 8h opposite-dir cooldowns filtered BEFORE Top-8 budget (§2.1 #3)
		if cdBlocked, cdDetail := checkPRMCooldown(out.NextCooldowns, sym, dir, evalHour); cdBlocked {
			markReadyNow()
			addSuppression(sym, dir, ReasonRouteCooldownActive, cdDetail)
			continue
		}

		atr14Pct := (atr14_1h / close1hLast) * 100.0
		retestScore := computePRMRetestScore(isShort, lsDiv, chg24h, atr14Pct, nf4h, curSnap.QuoteVolume24h, oiChg4h)

		pass1ByDir[dir] = append(pass1ByDir[dir], prmPass1Survivor{
			symIn:            symIn,
			sym:              sym,
			dir:              dir,
			isShort:          isShort,
			curSnap:          curSnap,
			oiValUSD:         oiValUSD,
			inTargetCohort:   inTargetCohort,
			closed1h:         closed1h,
			closed4h:         closed4h,
			retestScore:      retestScore,
			regimeRouteVal:   regimeRouteVal,
			regimeRouteLabel: regimeRouteLabel,
			lsDiv:            lsDiv,
			volExp:           volExp,
			amp24hPct:        amp24hPct,
			atr14_1h:         atr14_1h,
			atr14Pct:         atr14Pct,
			ema20_1h:         ema20_1h,
			rsi14_1h:         rsi14_1h,
			chg1h:            chg1h,
			chg4h:            chg4h,
			chg24h:           chg24h,
			rs24h:            rs24h,
			rs4h:             rs4h,
			oiChg1h:          oiChg1h,
			oiChg4h:          oiChg4h,
			takerBuyRatio1h:  takerBuyRatio1h,
		})
	}

	markSurvivorReady := func(c *prmPass1Survivor, ready bool) {
		if ready {
			dataReadyN++
			if c.inTargetCohort {
				targetReadyN++
			}
		}
	}

	// Pass-1 -> Pass-2 Top-8 per-direction RetestScore ranking & 15m / 24x4h evaluation (§2.1 #3, §2.3)
	for _, dir := range []string{"long", "short"} {
		survivors := pass1ByDir[dir]
		if len(survivors) == 0 {
			continue
		}
		sort.SliceStable(survivors, func(i, j int) bool {
			if survivors[i].retestScore != survivors[j].retestScore {
				return survivors[i].retestScore > survivors[j].retestScore
			}
			return survivors[i].sym < survivors[j].sym
		})

		for rank := range survivors {
			c := &survivors[rank]
			if rank >= PRMPass1TopKPerDir {
				markSurvivorReady(c, true)
				addSuppression(c.sym, c.dir, ReasonPRMPass1Top8Cap,
					fmt.Sprintf("pass1 %s rank=%d > top-%d 15m fetch budget (retest_score=%.4f)",
						c.dir, rank+1, PRMPass1TopKPerDir, c.retestScore))
				continue
			}

			// DeferATR Pass-1 candidate emission when 15m bars are not yet fetched
			if in.DeferATR && len(c.symIn.Bars15m) == 0 {
				markSurvivorReady(c, true)
				oiCopy := c.oiValUSD
				out.Signals = append(out.Signals, RouteSignal{
					BucketID:               e.BucketID(),
					RuleHash:               e.RuleHash(),
					IsUnvalidatedCandidate: true,
					TriggerTime:            evalTime,
					EvalHour:               evalHour,
					SnapshotAt:             c.curSnap.CapturedAt.UTC(),
					Symbol:                 c.sym,
					Direction:              c.dir,
					EntryRefPrice:          c.curSnap.LastPrice,
					MarkPrice:              c.curSnap.MarkPrice,
					ATR14_1h:               c.atr14_1h,
					BTCRegime:              btcState.Regime,
					TargetR:                PRMFixedTargetR,
					QuoteVolume24h:         c.curSnap.QuoteVolume24h,
					OpenInterestValueUSD:   &oiCopy,
					FundingRate:            c.curSnap.FundingRate,
					FundingKnown:           c.curSnap.FundingKnown,
					ExitMode:               store.RouteExitModeP47TimeSL,
					TimeExitHours:          PRMFixedTimeExitHours,
					MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()),
					VetoMode:               store.RouteVetoModePureVeto,
				})
				continue
			}

			// Pass-2: validate closed 15m bars (>= 20 contiguous trailing bars)
			closed15m := filterClosedKlineBars(c.symIn.Bars15m, fifteenMinMs, evalHour)
			m15 := len(closed15m)
			ok15m := m15 >= PRMMin15mBars
			if ok15m {
				for k := 0; k < PRMMin15mBars; k++ {
					wantTs := evalHourMs - int64(PRMMin15mBars-k)*fifteenMinMs
					if closed15m[m15-PRMMin15mBars+k].Time != wantTs {
						ok15m = false
						break
					}
				}
			}
			var ema20Series15m []float64
			var ema20_15m, ema20Prev15m, atr14_15m, dist15mATR float64
			if ok15m {
				var okEMA15, okATR15 bool
				ema20Series15m, okEMA15 = computeEMASeriesFull(closed15m, 20)
				atr14_15m, okATR15 = computeWilderATR14(closed15m)
				if !okEMA15 || !okATR15 || atr14_15m <= 0 {
					ok15m = false
				} else {
					ema20_15m = ema20Series15m[m15-1]
					ema20Prev15m = ema20Series15m[m15-2]
					dist15mATR = (closed15m[m15-1].Close - ema20_15m) / atr14_15m
					if math.IsNaN(dist15mATR) || math.IsInf(dist15mATR, 0) {
						ok15m = false
					}
				}
			}

			if !ok15m {
				markSurvivorReady(c, false)
				addSuppression(c.sym, c.dir, ReasonPRMKline15mUnavailable,
					"closed 15m kline window (>=20 contiguous bars) or EMA20/ATR14 unavailable")
				continue
			}

			roomDist, roomUnbounded, htfBarsOK := computePRM4hOpposingRoom(
				c.closed4h, evalHour, c.curSnap.LastPrice, c.isShort,
			)
			if !htfBarsOK {
				markSurvivorReady(c, false)
				addSuppression(c.sym, c.dir, ReasonRouteATRUnavailable,
					"insufficient or misaligned closed 4h bars (>=18) for macro fractal RoomR")
				continue
			}

			// All Pass-1 and Pass-2 causal data domains are ready!
			markSurvivorReady(c, true)

			// G9: Pass-2 15m EMA20 retest reclaim (Long) / failed-bounce rejection (Short) (§2.3 #1)
			n1h := len(c.closed1h)
			win12_1h := c.closed1h[n1h-PRMRange12hBars : n1h]
			hi12, lo12 := win12_1h[0].High, win12_1h[0].Low
			for _, b := range win12_1h[1:] {
				if b.High > hi12 {
					hi12 = b.High
				}
				if b.Low < lo12 {
					lo12 = b.Low
				}
			}
			range12h := hi12 - lo12

			win6_1h := c.closed1h[n1h-PRMRetestLookback1hBars : n1h]
			hi6, lo6 := win6_1h[0].High, win6_1h[0].Low
			for _, b := range win6_1h[1:] {
				if b.High > hi6 {
					hi6 = b.High
				}
				if b.Low < lo6 {
					lo6 = b.Low
				}
			}

			win6_15m := closed15m[m15-PRMRetestLookback15mBars : m15]
			pbLow, pbHigh := win6_15m[0].Low, win6_15m[0].High
			for _, b := range win6_15m[1:] {
				if b.Low < pbLow {
					pbLow = b.Low
				}
				if b.High > pbHigh {
					pbHigh = b.High
				}
			}

			c1 := closed15m[m15-1] // 15m[-1]
			c2 := closed15m[m15-2] // 15m[-2]
			retestConfirmed := false
			var pbExtreme float64
			if range12h > 0 {
				if !c.isShort {
					touchOK := pbLow <= ema20_15m+PRMRetestTouchATR15mMult*atr14_15m
					retraceOK := (hi6 - pbLow) <= PRMMaxRetrace12hRatio*range12h
					reclaimOK := c1.Close > ema20_15m &&
						(c1.Close > c1.Open || (c2.Close > ema20Prev15m && c2.Close > c2.Open))
					distOK := dist15mATR > 0.0 && dist15mATR <= PRMMaxAbsDist15mATR
					retestConfirmed = touchOK && retraceOK && reclaimOK && distOK
					pbExtreme = pbLow
				} else {
					touchOK := pbHigh >= ema20_15m-PRMRetestTouchATR15mMult*atr14_15m
					retraceOK := (pbHigh - lo6) <= PRMMaxRetrace12hRatio*range12h
					rejectOK := c1.Close < ema20_15m &&
						(c1.Close < c1.Open || (c2.Close < ema20Prev15m && c2.Close < c2.Open))
					distOK := dist15mATR >= -PRMMaxAbsDist15mATR && dist15mATR < 0.0
					retestConfirmed = touchOK && retraceOK && rejectOK && distOK
					pbExtreme = pbHigh
				}
			}
			if !retestConfirmed {
				addSuppression(c.sym, c.dir, ReasonPRMWatchRetestPending,
					fmt.Sprintf("WATCH_RETEST_PENDING: pb_low=%.6g pb_high=%.6g ema20_15m=%.6g dist15m_atr=%+.3f",
						pbLow, pbHigh, ema20_15m, dist15mATR))
				continue
			}

			// G10: Hybrid structural + ATR stop & stop-width corridor [1.5%, 10.0%] (§2.3 #2)
			entryRef := c.curSnap.LastPrice
			if (!c.isShort && entryRef <= pbExtreme) || (c.isShort && entryRef >= pbExtreme) {
				addSuppression(c.sym, c.dir, ReasonRouteInvalidStopGeometry,
					fmt.Sprintf("entry_ref=%.6g not beyond 15m retest extreme=%.6g", entryRef, pbExtreme))
				continue
			}
			structDist := math.Abs(entryRef-pbExtreme) + PRMStopATR15mPadMult*atr14_15m
			stopDist := math.Max(structDist, PRMStopATR1hFloorMult*c.atr14_1h)
			stopPct := stopDist / entryRef
			if stopPct < PRMMinStopPct || stopPct > PRMMaxStopPct {
				addSuppression(c.sym, c.dir, ReasonRouteStopWidthExceeded,
					fmt.Sprintf("stop_pct=%.2f%% outside [%.1f%%, %.1f%%] corridor",
						stopPct*100, PRMMinStopPct*100, PRMMaxStopPct*100))
				continue
			}

			var stopLoss, takeProfit float64
			if !c.isShort {
				stopLoss = entryRef - stopDist
				takeProfit = entryRef + PRMFixedTargetR*stopDist
			} else {
				stopLoss = entryRef + stopDist
				takeProfit = entryRef - PRMFixedTargetR*stopDist
			}
			if stopLoss <= 0 || takeProfit <= 0 {
				addSuppression(c.sym, c.dir, ReasonRouteInvalidStopGeometry, "non-positive stop_loss or take_profit")
				continue
			}

			// G11: Macro 24x4h 5-bar fractal unobstructed space RoomR >= 1.40 (§2.3 #2)
			roomRVal := PRMUnboundedRoomRSentinel
			roomRDisplay := "unbounded"
			if !roomUnbounded {
				roomR := roomDist / stopDist
				if roomR < PRMMinRoomR {
					addSuppression(c.sym, c.dir, ReasonPRMInsufficientRoomR,
						fmt.Sprintf("VETO_NO_ROOM: room_r=%.3f < %.2f (24x4h macro fractal)", roomR, PRMMinRoomR))
					continue
				}
				roomRVal = roomR
				roomRDisplay = fmt.Sprintf("%.3fR", roomR)
			}

			if !in.DeferATR {
				out.NextCooldowns[P47CooldownKey(c.sym, c.dir)] = evalTime
			}

			// 19-Key Fixed Deterministic features_json Order for ARMED_EXECUTABLE signals:
			features := []RouteFeatureKV{
				{Key: "tier", Value: PRMTierArmedExecutable, Display: "ARMED_EXECUTABLE"},
				{Key: "regime_route", Value: c.regimeRouteVal, Display: c.regimeRouteLabel},
				{Key: "retest_score", Value: c.retestScore, Display: fmt.Sprintf("%.4f", c.retestScore)},
				{Key: "btc_regime", Value: encodeTP1BTCRegimeNumeric(btcState.Regime), Display: btcState.Regime},
				{Key: "ls_div", Value: c.lsDiv, Display: fmt.Sprintf("%+.4f", c.lsDiv)},
				{Key: "vol_exp", Value: c.volExp, Display: fmt.Sprintf("%.4f", c.volExp), Unit: "ratio"},
				{Key: "amp_24h_pct", Value: c.amp24hPct, Display: fmt.Sprintf("%.2f%%", c.amp24hPct), Unit: "pct"},
				{Key: "chg_1h", Value: c.chg1h, Display: fmt.Sprintf("%+.2f%%", c.chg1h), Unit: "pct"},
				{Key: "chg_4h", Value: c.chg4h, Display: fmt.Sprintf("%+.2f%%", c.chg4h), Unit: "pct"},
				{Key: "chg_24h", Value: c.chg24h, Display: fmt.Sprintf("%+.2f%%", c.chg24h), Unit: "pct"},
				{Key: "rs_24h_vs_btc", Value: c.rs24h, Display: fmt.Sprintf("%+.2f%%", c.rs24h), Unit: "pct"},
				{Key: "rs_4h_vs_btc", Value: c.rs4h, Display: fmt.Sprintf("%+.2f%%", c.rs4h), Unit: "pct"},
				{Key: "oi_delta_4h", Value: c.oiChg4h, Display: fmt.Sprintf("%+.2f%%", c.oiChg4h*100), Unit: "ratio"},
				{Key: "oi_delta_1h", Value: c.oiChg1h, Display: fmt.Sprintf("%+.2f%%", c.oiChg1h*100), Unit: "ratio"},
				{Key: "taker_buy_ratio_1h", Value: c.takerBuyRatio1h, Display: fmt.Sprintf("%.4f", c.takerBuyRatio1h), Unit: "ratio"},
				{Key: "rsi14_1h", Value: c.rsi14_1h, Display: fmt.Sprintf("%.2f", c.rsi14_1h)},
				{Key: "dist_ema20_15m_atr", Value: dist15mATR, Display: fmt.Sprintf("%+.3f", dist15mATR), Unit: "ATR14_15m"},
				{Key: "room_r", Value: roomRVal, Display: roomRDisplay, Unit: "R"},
				{Key: "stop_pct", Value: stopPct, Display: fmt.Sprintf("%.2f%%", stopPct*100), Unit: "ratio"},
			}

			oiValCopy := c.oiValUSD
			out.Signals = append(out.Signals, RouteSignal{
				BucketID:               e.BucketID(),
				RuleHash:               e.RuleHash(),
				IsUnvalidatedCandidate: true,
				TriggerTime:            evalTime,
				EvalHour:               evalHour,
				SnapshotAt:             c.curSnap.CapturedAt.UTC(),
				Symbol:                 c.sym,
				Direction:              c.dir,
				EntryRefPrice:          entryRef,
				MarkPrice:              c.curSnap.MarkPrice,
				ATR14_1h:               c.atr14_1h,
				StopDistance:           stopDist,
				StopLoss:               stopLoss,
				TakeProfit:             takeProfit,
				TargetR:                PRMFixedTargetR,
				BTCRegime:              btcState.Regime,
				QuoteVolume24h:         c.curSnap.QuoteVolume24h,
				OpenInterestValueUSD:   &oiValCopy,
				FundingRate:            c.curSnap.FundingRate,
				FundingKnown:           c.curSnap.FundingKnown,
				ExitMode:               store.RouteExitModeP47TimeSL,
				TimeExitHours:          PRMFixedTimeExitHours,
				MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()),
				VetoMode:               store.RouteVetoModePureVeto,
				Features:               features,
			})
		}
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
