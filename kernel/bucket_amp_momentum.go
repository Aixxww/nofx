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
// Bucket `amp_momentum` v3 (Shadow Pre-Registration Frozen 2026-12-25 — Final Pre-Sample Freeze)
// Source: MOMENTUM-PREREG-V3.md (FrozenRuleHash 756f8e8940a9; supersedes v2 b32b015bf1a4 & v1 6840d614a145)
// Review: MOMENTUM-V3-REVIEW.md (§3.1 v3 constant diff)
// Design: MOMENTUM-PATTERN-DESIGN.md (v1.0)
//
// ⚠️ SHADOW-ONLY UNVALIDATED CANDIDATE:
//   - 100% Default-OFF behind dual lock (BUCKET_SHADOW_ENABLED=true AND
//     BUCKET_SHADOW_BUCKETS containing "amp_momentum").
//   - Zero modifications to AutoTrader, AI500 live routing, p46_funnel,
//     kernel/engine*.go, or trader/.
//   - Pure deterministic function over causal snapshots, closed 5m flow_stats,
//     and strictly closed 4h / 1h / 15m klines (`OpenTime + Period <= evalHour`).
// ============================================================================

const (
	// Universe, liquidity, turnover & hygiene gates (§1)
	AmpMinQuoteVolumeUSD        = 10_000_000.0
	AmpMinOIValueUSD            = 5_000_000.0
	AmpMinTurnoverRatio         = 0.75    // v2: 1.50 -> 0.75 [telemetry-derived + unverified-proposal]
	AmpMaxAbsBasis              = 0.0040  // |(MarkPrice - LastPrice)/MarkPrice| <= 40 bps both sides
	AmpShortMinBasisExclusive   = -0.0030 // (MarkPrice - LastPrice)/MarkPrice > -30 bps for short
	AmpOILookback1h             = 1 * time.Hour
	AmpOILookback4h             = 4 * time.Hour
	AmpFlowWindow1hSec          = 3600
	AmpFlowWindow4hSec          = 4 * 3600
	AmpMinFlowBuckets1h         = 10
	AmpMinFlowBuckets4h         = 36
	AmpPass1TopKPerDir          = 8 // Top 8 Pass-1 survivors per direction advance to 15m fetch
	AmpMinBTC4hBars             = 51
	AmpMin15mBars               = 20
	AmpStructLookback1hBars     = 48
	AmpStructLookback4hBars     = 24
	AmpTargetCohortAbsChg24Pct  = 10.0 // |chg_24h| >= 10.0% directional mover target cohort (§1)
	AmpOppositeCooldownDuration = 8 * time.Hour

	// BTC secondary macro guards (§2)
	AmpCounterRegimeRS24AbsMin = 10.0 // v2: 15.0 -> 10.0 [telemetry-derived + unverified-proposal]
	AmpCounterRegimeRS4AbsMin  = 3.5  // v2: 5.0 -> 3.5 [telemetry-derived + unverified-proposal]
	AmpBTC1hShockAbsPct        = 2.0  // |btc_chg_1h| >= 2.0% against direction
	AmpBTC1hShockATRMult       = 1.80 // |btc_chg_1h| >= 1.80 * btc_atr14_1h_pct against direction

	// Stage 3 Hard Disqualifiers / Exhaustion vetoes (§3.1 — evaluated first)
	AmpExhaustMaxAmp24Pct          = 55.0
	AmpExhaustMaxDist1hATR         = 3.20
	AmpExhaustMaxDist15mATR        = 1.80
	AmpExhaustLongMaxChg24Pct      = 42.0
	AmpExhaustLongMaxChg4Pct       = 22.0
	AmpExhaustLongMaxRSI1h         = 80.0
	AmpExhaustShortMinChg24Pct     = -35.0
	AmpExhaustShortMinChg4Pct      = -18.0
	AmpExhaustShortMinRSI1h        = 20.0
	AmpClimaxMinRVOL1h             = 5.0
	AmpClimaxMaxOIChg1h            = -0.020
	AmpClimaxMaxOppWick1h          = 0.45
	AmpStaircaseDirBars1h          = 5
	AmpStaircaseLookback15mBars    = 20
	AmpStaircaseTouchATR15mMult    = 0.50
	AmpPinbarLookback1hBars        = 3
	AmpPinbarWickATR1hMult         = 1.50
	AmpCrowdStage1AbsFunding       = 0.0005 // long >= +0.0005; short <= -0.0005
	AmpCrowdStage2AbsFunding       = 0.0003 // long >= +0.0003; short <= -0.0003
	AmpCrowdMaxOpposingLSDiff      = 0.75   // v3 long: global - top >= +0.75 (was 0.50; short 1.00 unchanged)
	AmpCrowdShortMaxOpposingLSDiff = 1.00   // v2 short: top - global >= +1.00 [telemetry-derived + repo-30d-evidence + unverified-proposal]

	// Stage 1 IGNITION (§3.2)
	AmpStage1MinAmp24Pct      = 12.0
	AmpStage1MaxAmp24Pct      = 36.0 // v2: 28.0 -> 36.0 [design-evidence-derived + unverified-proposal]
	AmpStage1MaxPrior20AmpPct = 20.0 // v2: 16.0 -> 20.0 [design-evidence-derived + unverified-proposal]
	AmpStage1MinVolExp        = 0.85
	AmpStage1MaxVolExp        = 1.60
	AmpStage1MinRVOL1h        = 1.60   // v3: 2.20 -> 1.60
	AmpStage1MinRVOL4h        = 1.30   // v3: 1.80 -> 1.30
	AmpStage1MinOIChg4h       = 0.000  // v3: 0.030 -> 0.000 long Stage 1 floor (also DeferATR pre-1h long screen)
	AmpShortMinOIChg4h        = -0.015 // v2 short Stage 1 & Stage 2 floor [unverified-proposal]
	AmpStage1LongMinChg24Pct  = 6.0
	AmpStage1LongMaxChg24Pct  = 20.0
	AmpStage1ShortMinChg24Pct = -18.0
	AmpStage1ShortMaxChg24Pct = -6.0
	AmpStage1MinDirChg4Pct    = 1.5  // v3: 3.0 -> 1.5 (v1: 4.0 -> v2: 3.0)
	AmpStage1MaxDirChg4Pct    = 18.0 // v2: 14.0 -> 18.0 [unverified-proposal]
	AmpStage1MinAbsRS4Pct     = 1.5  // v3: 3.0 -> 1.5
	AmpStage1MinRPos24        = 0.72

	// Stage 2 ACCELERATION (§3.3)
	AmpStage2MinVolExp            = 1.00 // v2: >1.15 -> >=1.00 (vol_exp in [1.00, 2.60]) [unverified-proposal]
	AmpStage2MaxVolExp            = 2.60
	AmpStage2MinRVOL4h            = 1.15  // v3: 1.60 -> 1.15
	AmpStage2MinOIChg4h           = 0.005 // v3: 0.040 -> 0.005 long Stage 2 floor (short uses AmpShortMinOIChg4h = -0.015)
	AmpStage2BandAMinAmp24Pct     = 18.0
	AmpStage2MaxAmp24Pct          = 55.0
	AmpStage2BandBMinAmp24Excl    = 28.0
	AmpStage2LongBandAMinChg24Ex  = 20.0
	AmpStage2LongBandBMinChg24    = 14.0
	AmpStage2LongMaxChg24         = 42.0
	AmpStage2ShortMinChg24        = -35.0
	AmpStage2ShortBandAMaxChg24Ex = -18.0
	AmpStage2ShortBandBMaxChg24   = -12.0
	AmpStage2LongMinChg4          = 1.0 // v2: 3.0 -> 1.0 [unverified-proposal]
	AmpStage2LongMaxChg4          = 22.0
	AmpStage2ShortMinChg4         = -18.0
	AmpStage2ShortMaxChg4         = -1.0 // v2: -3.0 -> -1.0 [unverified-proposal]
	AmpStage2MinAbsRS24Pct        = 12.0
	AmpStage2MinAbsRS4Pct         = 1.0 // v2: 2.5 -> 1.0 [unverified-proposal]
	AmpStage2MinRPos24            = 0.65

	// Trigger B: pullback_reclaim (§4.1 / §4.2 — Stage 1 or Stage 2, preferred)
	AmpTrigBLongMinChg1hPct     = -2.5
	AmpTrigBLongMaxChg1hPct     = 3.5
	AmpTrigBShortMinChg1hPct    = -3.5
	AmpTrigBShortMaxChg1hPct    = 2.5
	AmpTrigBMaxOppWick1h        = 0.35
	AmpTrigBLookback15mBars     = 6    // v2: 4x15m -> 6x15m (90m) [build-report-derived + unverified-proposal]
	AmpTrigBTouchATR15mMult     = 0.50 // v2: 0.35 -> 0.50 [build-report-derived + unverified-proposal]
	AmpTrigBMaxRetrace12hRatio  = 0.45
	AmpTrigBReclaimVolPrevMult  = 1.20
	AmpTrigBPullbackVolSMA20Max = 0.85
	AmpTrigBLongMinDist15mATR   = -0.30
	AmpTrigBLongMaxDist15mATR   = 1.20  // v2: 0.95 -> 1.20 [build-report-derived + unverified-proposal]
	AmpTrigBShortMinDist15mATR  = -1.20 // v2: -0.95 -> -1.20 [build-report-derived + unverified-proposal]
	AmpTrigBShortMaxDist15mATR  = 0.30
	AmpTrigBLongMaxRSI1h        = 75.0 // v2: 72.0 -> 75.0 [build-report-derived + unverified-proposal]
	AmpTrigBShortMinRSI1h       = 25.0 // v2: 28.0 -> 25.0 [build-report-derived + unverified-proposal]
	AmpTrigBMinOIChg1h          = -0.015 // v3: -0.010 -> -0.015
	AmpTrigBLongMinTakerBuy1h   = 0.47   // v3: 0.51 -> 0.47
	AmpTrigBShortMaxTakerBuy1h  = 0.53   // v3: 0.49 -> 0.53

	// Trigger A: continuation (§4.1 / §4.2 — Stage 1 IGNITION ONLY)
	AmpTrigAMinDirChg1hPct     = 2.0
	AmpTrigAMaxDirChg1hPct     = 7.0
	AmpTrigAMinBodyEff1h       = 0.55
	AmpTrigAMaxOppWick1h       = 0.25
	AmpTrigALongMinDist15mATR  = 0.10
	AmpTrigALongMaxDist15mATR  = 1.25
	AmpTrigAShortMinDist15mATR = -1.25
	AmpTrigAShortMaxDist15mATR = -0.10
	AmpTrigALongMaxRSI1h       = 74.0
	AmpTrigAShortMinRSI1h      = 26.0
	AmpTrigALongMinTakerBuy1h  = 0.55
	AmpTrigAShortMaxTakerBuy1h = 0.45

	// Stop geometry, ladder targets & RoomR (§5)
	AmpTrigBStopATR15mPadMult  = 0.25
	AmpTrigBStopATR1hFloorMult = 0.90
	AmpTrigAStopATR1hPadMult   = 0.15
	AmpTrigAStopATR1hFloorMult = 1.10
	AmpMinStopPct              = 0.020 // 2.0% minimum stop width
	AmpMaxStopPct              = 0.100 // 10.0% maximum stop width
	AmpMinRoomR                = 1.80  // RoomR >= 1.80 across 48x1h and 24x4h fractals
	AmpUnboundedRoomRSentinel  = 999.0
	AmpLadderTP1R              = 1.50
	AmpLadderTP2R              = 3.00
	AmpLadderTP1Weight         = 0.35
	AmpLadderTP2Weight         = 0.35
	AmpLadderRunnerWeight      = 0.30
	AmpLadderPostTP1StopR      = 0.15
	AmpLadderPostTP2FloorR     = 1.50
	AmpLadderChandelierMult    = 1.50
	AmpLadderTightenAtMFER     = 5.00
	AmpLadderChandelierTightR  = 1.10
	AmpLadderStagnationMinutes = 360  // 6.0h (idx == 359)
	AmpLadderStagnationMinR    = 0.50 // exit 100% at 6h close if TP1 unhit and excursion < +0.50R
	AmpFixedTimeExitHours      = 16.0

	// Stage & EntryMode feature encodings (§10)
	AmpStageIgnition          = 1
	AmpStageAcceleration      = 2
	AmpEntryContinuation      = 1
	AmpEntryPullbackReclaim   = 2

	// Bucket-specific diagnostic suppression reason codes
	ReasonAmpLowTurnover              = "amp_low_turnover"
	ReasonAmpBasisDislocation         = "amp_basis_dislocation"
	ReasonAmpBTCRegimeUnavailable     = "amp_btc_regime_unavailable"
	ReasonAmpBTCMacroVeto             = "amp_btc_macro_veto"
	ReasonAmpKline1hUnavailable       = "amp_1h_kline_unavailable"
	ReasonAmpTakerBuyOrVolUnavailable = "amp_1h_volume_or_taker_unavailable"
	ReasonAmpKline15mUnavailable      = "amp_15m_kline_unavailable"
	ReasonAmpHTFStructUnavailable     = "amp_htf_structure_unavailable"
	ReasonAmpExhaustionVeto           = "amp_exhaustion_veto"
	ReasonAmpPass1Top8Cap             = "amp_pass1_top8_cap"
	ReasonAmpInsufficientRoomR        = "amp_insufficient_room_r"
	ReasonAmpDormantChg24             = "amp_dormant_chg24"
	ReasonAmpStageNotMatched          = "amp_stage_not_matched"
	ReasonAmpTrig1hNotMatched         = "amp_trig1h_not_matched"
	ReasonAmpTrig15mNotMatched        = "amp_trig15m_not_matched"
)

const ampMomentumCanonicalSpec = "AMP3:amp_momentum:prereg_v3_20261225:" +
	"clock=utc_hour_closed_only;excl=[BTCUSDT,ETHUSDT];qv>=10000000;oival>=5000000;qv_oi_ratio>=0.75;" +
	"stale<=10m_hist15m_flowoi25m_ls2h;maturity>=60L_168S;basis_abs<=0.0040;short_basis>-0.0030;pass1_top8_per_dir;" +
	"btc4h_secondary:(all4_armed,long_in_down:rs24>=+10.0&&rs4>=+3.5,short_in_up:rs24<=-10.0&&rs4<=-3.5,btc1h_shock_veto:|btc1h|>=2.0pct_or_1.8atr14);" +
	"exhaustion_veto:(amp24>55.0,chg24>+42.0L_<-35.0S,chg4>+22.0L_<-18.0S,|c-ema20_1h|/atr14_1h>3.20,|dist15m_atr|>1.80,rsi14_1h>80L_<20S,climax:(rvol1h>=5.0&&(oi1h<=-0.020||opp_wick1h>0.45)),staircase_5x1h_no_15m_0.5atr,pinbar3h_1.5atr_unreclaimed,fund>=+0.0005L_<=-0.0005S_acc:+0.0003L_-0.0003S,ls_crowd_opp>=0.75L_1.00S);" +
	"stage1_ignition:(chg24_in[+6.0,+20.0]L_[-18.0,-6.0]S,amp24_in[12.0,36.0],base:(amp_prior20<=20.0||vol_exp_in[0.85,1.60]),chg4_in[+1.5,+18.0]L_[-18.0,-1.5]S,|rs4|>=1.5,rvol1h>=1.60_or_rvol4h>=1.30,oi4h>=0.000L_-0.015S,rpos24>=0.72);" +
	"stage2_accel:(pullback_only,((chg24_in(+20.0,+42.0]L_[-35.0,-18.0)S&&amp24_in[18.0,55.0])||(amp24_in(28.0,55.0]&&chg24_in[+14.0,+42.0]L_[-35.0,-12.0]S)),ema20_50_1h_aligned,vol_exp_in[1.00,2.60],rvol4h>=1.15,oi4h>=+0.005L_-0.015S,|rs24|>=12.0,|rs4|>=1.0,chg4_dir>=1.0,rpos24>=0.65);" +
	"trigB_pb_reclaim:(preferred,chg1h_in[-2.5,+3.5]L_[-3.5,+2.5]S,opp_wick1h<=0.35,touch6x15m_ema20_0.50atr,retrace<=0.45_range12h,c1h_ema20_ok,reclaim15m:(c1_gt_ema20_open_prevhi_or_c2_gt_ema20_open_prev3hi_held_c1_gt_ema20_mirror),vol15m_reclaim>=1.20prev_or_pb6<=0.85sma20,dist15m_in[-0.30,+1.20]L_[-1.20,+0.30]S,rsi14_1h<=75L_>=25S,oi1h>=-0.015,tbr1h>=0.47L_<=0.53S,nf4h_aligned_36of48);" +
	"trigA_cont:(stage1_only,break_12h_hl,chg1h_in[+2.0,+7.0]L_[-7.0,-2.0]S,body_eff>=0.55,opp_wick1h<=0.25,dist15m_in[+0.10,+1.25]L_[-1.25,-0.10]S,rsi14_1h<=74L_>=26S,tbr1h>=0.55L_<=0.45S,nf1h_10of12_nf4h_36of48_aligned);" +
	"stop:(trigB=max(pb6x15m_ext+0.25atr15m,0.90*atr14_1h),trigA=max(2bar1h_ext+0.15atr14_1h,1.10*atr14_1h),stop_pct_in[0.020,0.100],room_r_1h4h>=1.80);" +
	"exit_amp_ladder_trail_v1:(1m_sl_first,tp1=0.35@1.50R_sl_to_+0.15R_next1m,tp2=0.35@3.00R_sl_to_max1.50R_chandelier1.50R_tight1.10R_at5R_next1m,stag6h_lt_0.50R_if_no_tp1,max_hold=16.0h,fee_taker=0.0015_stress=0.0025_maker=0.00095);" +
	"cooldown:(same_dir=12h_hour,opp_dir=8h_hour,post_stop=6h_2stops36h=24h);caps:(router_slots=1_prob_2_port,1_per_hr,4_per_day_total_3_per_leg)"

var ampMomentumRuleHash = FrozenRuleHash(ampMomentumCanonicalSpec)

// AmpMomentumEvaluator implements the frozen amp_momentum pure BucketEvaluator
// with zero external I/O.
type AmpMomentumEvaluator struct{}

// NewAmpMomentumEvaluator constructs the pure amp_momentum evaluator.
func NewAmpMomentumEvaluator() *AmpMomentumEvaluator {
	return &AmpMomentumEvaluator{}
}

func (e *AmpMomentumEvaluator) BucketID() string {
	return store.BucketIDAmpMomentum
}

func (e *AmpMomentumEvaluator) RuleHash() string {
	return ampMomentumRuleHash
}

func (e *AmpMomentumEvaluator) IsUnvalidatedCandidate() bool {
	return true
}

type ampBTCMacroState struct {
	tp1BTCRegimeState
	Chg1hPct    float64
	ATR14_1hPct float64
}

func evaluateAmpBTCMacroState(symbols []RouteSymbolInput, evalHour time.Time) ampBTCMacroState {
	base := evaluateTP1BTCRegime(symbols, evalHour)
	if !base.OK {
		return ampBTCMacroState{}
	}
	var btcIn *RouteSymbolInput
	for i := range symbols {
		if market.Normalize(strings.TrimSpace(symbols[i].Symbol)) == "BTCUSDT" {
			btcIn = &symbols[i]
			break
		}
	}
	if btcIn == nil {
		return ampBTCMacroState{}
	}

	const hourMs int64 = 3600 * 1000
	evalHour = evalHour.UTC().Truncate(time.Hour)
	evalHourMs := evalHour.UnixMilli()

	closed1h, _ := resolveClosed1hBars(*btcIn, evalHour)
	by1h := make(map[int64]market.KlineBar, len(closed1h))
	for _, b := range closed1h {
		by1h[b.Time] = b
	}
	last1h, hasLast1h := by1h[evalHourMs-hourMs]
	if !hasLast1h || last1h.Close <= 0 {
		return ampBTCMacroState{}
	}
	chg1h, ok1h := computeClosed1hReturnPct(by1h, evalHourMs, 1)
	if !ok1h {
		return ampBTCMacroState{}
	}
	atr14, _, _, okATR14, _ := ComputeCompleted1hATRs(closed1h, evalHour)
	if !okATR14 && btcIn.ATR14_1h > 0 && !math.IsNaN(btcIn.ATR14_1h) && !math.IsInf(btcIn.ATR14_1h, 0) {
		atr14 = btcIn.ATR14_1h
		okATR14 = true
	}
	if !okATR14 || atr14 <= 0 {
		return ampBTCMacroState{}
	}
	atrPct := (atr14 / last1h.Close) * 100.0
	if atrPct <= 0 || math.IsNaN(atrPct) || math.IsInf(atrPct, 0) {
		return ampBTCMacroState{}
	}
	return ampBTCMacroState{
		tp1BTCRegimeState: base,
		Chg1hPct:          chg1h,
		ATR14_1hPct:       atrPct,
	}
}

func ampClip(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// computeAmpExpScore implements §1 / Design §2.3 Directional Expansion Score:
//
//	ExpScore = 0.35*clip(s*chg_4h/ATR14_1h_pct, 0, 6) + 0.30*clip(RVOL_4h, 0, 6)
//	         + 0.20*clip(oi_chg_4h/0.02, 0, 6) + 0.15*clip(amp_24h_pct/10.0, 0, 6)
func computeAmpExpScore(isShort bool, chg4h, atr14Pct, rvol4h, oiChg4h, amp24hPct float64) float64 {
	s := 1.0
	if isShort {
		s = -1.0
	}
	var c1 float64
	if atr14Pct > 0 {
		c1 = ampClip((s*chg4h)/atr14Pct, 0.0, 6.0)
	}
	c2 := ampClip(rvol4h, 0.0, 6.0)
	c3 := ampClip(oiChg4h/0.02, 0.0, 6.0)
	c4 := ampClip(amp24hPct/10.0, 0.0, 6.0)
	return 0.35*c1 + 0.30*c2 + 0.20*c3 + 0.15*c4
}

// computeEMASeriesFull returns the SMA-initialized EMA series across all bars.
// For indices >= period-1, values match market.calculateEMA (`SMA(0..period-1)`
// at index period-1, then standard EMA recursion). Prefix indices < period-1
// hold running prefix SMA so callers with >= period bars always read valid values.
func computeEMASeriesFull(bars []market.KlineBar, period int) ([]float64, bool) {
	if period <= 0 || len(bars) < period {
		return nil, false
	}
	out := make([]float64, len(bars))
	sum := 0.0
	for i := 0; i < period; i++ {
		c := bars[i].Close
		if c <= 0 || math.IsNaN(c) || math.IsInf(c, 0) {
			return nil, false
		}
		sum += c
		out[i] = sum / float64(i+1)
	}
	ema := sum / float64(period)
	out[period-1] = ema
	mult := 2.0 / float64(period+1)
	for i := period; i < len(bars); i++ {
		c := bars[i].Close
		if c <= 0 || math.IsNaN(c) || math.IsInf(c, 0) {
			return nil, false
		}
		ema = (c-ema)*mult + ema
		if ema <= 0 || math.IsNaN(ema) || math.IsInf(ema, 0) {
			return nil, false
		}
		out[i] = ema
	}
	return out, true
}

// computeAmpOpposingRoom computes unobstructed distance to the nearest opposing
// 5-bar fractal across trailing 48 closed 1h bars and 24 closed 4h bars (§5).
func computeAmpOpposingRoom(
	closed1h, closed4h []market.KlineBar,
	evalHour time.Time,
	entryPrice float64,
	isShort bool,
) (roomDist float64, unbounded, htfBarsOK bool) {
	if entryPrice <= 0 || len(closed1h) < AmpStructLookback1hBars || len(closed4h) < AmpStructLookback4hBars {
		return 0, false, false
	}
	wantLatest4hMs := evalHour.UTC().Truncate(4 * time.Hour).Add(-4 * time.Hour).UnixMilli()
	if closed4h[len(closed4h)-1].Time != wantLatest4hMs {
		return 0, false, false
	}

	win1h := closed1h[len(closed1h)-AmpStructLookback1hBars:]
	win4h := closed4h[len(closed4h)-AmpStructLookback4hBars:]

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
		return math.Inf(1), true, true
	}
	return nearestOpp, false, true
}

func checkAmpCooldown(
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
		if !evalHour.Before(lastOppHour) && evalHour.Sub(lastOppHour) < AmpOppositeCooldownDuration {
			rem := AmpOppositeCooldownDuration - evalHour.Sub(lastOppHour)
			return true, fmt.Sprintf("opp_dir_whipsaw_last_trigger_hour=%s remaining=%s", lastOppHour.Format(time.RFC3339), rem)
		}
	}
	return false, ""
}

type ampPass1Survivor struct {
	symIn          RouteSymbolInput
	sym            string
	dir            string
	isShort        bool
	curSnap        RouteSnapshotPoint
	oiValUSD       float64
	inTargetCohort bool
	closed1h       []market.KlineBar

	stage           int
	expScore        float64
	atr14_1h        float64
	atr14Pct        float64
	ema20_1h        float64
	rsi14_1h        float64
	chg1h           float64
	chg4h           float64
	chg24h          float64
	rs4h            float64
	amp24hPct       float64
	rvol1h          float64
	rvol4h          float64
	oiChg1h         float64
	oiChg4h         float64
	takerBuyRatio1h float64
	nf1h            float64
	nf1hBuckets     int
	okFlow1h        bool
	nf4h            float64
	all5Dir1h       bool
	trigB1hOK       bool
	trigA1hPossible bool
}

func (e *AmpMomentumEvaluator) Evaluate(in RouteEvalInput) RouteEvalOutput {
	evalTime := in.EvalTime.UTC()
	evalHour := evalTime.Truncate(time.Hour)
	evalHourUnix := evalHour.Unix()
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

	btcState := evaluateAmpBTCMacroState(in.Symbols, evalHour)

	universeTotal := 0
	eligibleN := 0
	dataReadyN := 0
	targetEligibleN := 0
	targetReadyN := 0

	pass1ByDir := map[string][]ampPass1Survivor{
		"long":  nil,
		"short": nil,
	}

	for _, symIn := range in.Symbols {
		sym := market.Normalize(strings.TrimSpace(symIn.Symbol))
		if sym == "" {
			continue
		}
		universeTotal++

		// §1: Exclude BTCUSDT and ETHUSDT (BTCUSDT loaded solely as macro clock).
		if sym == "BTCUSDT" || sym == "ETHUSDT" {
			addSuppression(sym, "", ReasonRouteExcludedCoin, "excluded macro major (BTCUSDT/ETHUSDT)")
			continue
		}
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
		if curSnap.MarkPrice <= 0 || math.IsNaN(curSnap.MarkPrice) || math.IsInf(curSnap.MarkPrice, 0) {
			addSuppression(sym, "", ReasonRouteInvalidPrice, fmt.Sprintf("mark_price=%.6g", curSnap.MarkPrice))
			continue
		}

		if curSnap.QuoteVolume24h < AmpMinQuoteVolumeUSD {
			addSuppression(sym, "", ReasonRouteLowQuoteVolume,
				fmt.Sprintf("quote_vol=%.2f < %.2f", curSnap.QuoteVolume24h, AmpMinQuoteVolumeUSD))
			continue
		}

		// Separate known low OI / low turnover from missing OI (!hasOIVal) so missing
		// OI degrades coverage percentages while failing closed (§1).
		oiValUSD, hasOIVal := ExtractDualTableOIValueUSD(symIn, curSnap, evalHour, RouteMaxSnapshotStaleness)
		if hasOIVal && oiValUSD < AmpMinOIValueUSD {
			addSuppression(sym, "", ReasonRouteOIMissingOrLow,
				fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", oiValUSD, hasOIVal, AmpMinOIValueUSD))
			continue
		}
		if hasOIVal && (curSnap.QuoteVolume24h/oiValUSD) < AmpMinTurnoverRatio {
			addSuppression(sym, "", ReasonAmpLowTurnover,
				fmt.Sprintf("qv_oi_ratio=%.3f < %.2f", curSnap.QuoteVolume24h/oiValUSD, AmpMinTurnoverRatio))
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

		// Target cohort (§1): eligible symbols with |chg_24h| >= 10.0%
		cohortChg24 := curSnap.PriceChange24hPct
		if okChg24h {
			cohortChg24 = chg24h
		}
		inTargetCohort := math.Abs(cohortChg24) >= AmpTargetCohortAbsChg24Pct
		if inTargetCohort {
			targetEligibleN++
		}

		markReadyNow := func() {
			dataReadyN++
			if inTargetCohort {
				targetReadyN++
			}
		}

		// Staleness & completeness checks on OI, LS, Flow, and BTC macro (§1, §2)
		oiNow, _, okOINow := ExtractDualTableContractOIAsOf(symIn, evalTime, evalTime, evalHour, RouteMaxSnapshotStaleness)
		oi1h, _, okOI1h := ExtractDualTableContractOIAsOf(symIn, evalHour.Add(-AmpOILookback1h), evalTime, evalHour, RouteMaxHistSnapshotStaleness)
		oi4h, _, okOI4h := ExtractDualTableContractOIAsOf(symIn, evalHour.Add(-AmpOILookback4h), evalTime, evalHour, RouteMaxHistSnapshotStaleness)
		okOIDeltas := okOINow && okOI1h && okOI4h && oi1h > 0 && oi4h > 0

		globalLS, topLSPos, _, okLS := ExtractClosedLSAsOf(symIn.FlowBuckets, evalHourUnix, int64(RouteMaxLSStaleness.Seconds()))
		nf4h, nf4hBuckets := ExtractClosedNetFlowWindow(symIn.FlowBuckets, evalHourUnix, AmpFlowWindow4hSec)
		nf1h, nf1hBuckets := ExtractClosedNetFlowWindow(symIn.FlowBuckets, evalHourUnix, AmpFlowWindow1hSec)
		okFlow4h := nf4hBuckets >= AmpMinFlowBuckets4h
		okFlow1h := nf1hBuckets >= AmpMinFlowBuckets1h

		if !hasOIVal {
			addSuppression(sym, "", ReasonRouteOIMissingOrLow,
				fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", oiValUSD, hasOIVal, AmpMinOIValueUSD))
			continue
		}
		if !btcState.OK {
			addSuppression(sym, "", ReasonAmpBTCRegimeUnavailable, "BTCUSDT closed 4h/1h regime & ATR inputs unavailable")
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
				fmt.Sprintf("closed_flow_buckets_4h=%d < %d in [H-4h, H)", nf4hBuckets, AmpMinFlowBuckets4h))
			continue
		}

		oiChg1h := oiNow/oi1h - 1.0
		oiChg4h := oiNow/oi4h - 1.0
		basis := (curSnap.MarkPrice - curSnap.LastPrice) / curSnap.MarkPrice

		hasNo1hInput := len(symIn.Bars1h) == 0 && len(symIn.Klines1h) == 0
		if in.DeferATR && hasNo1hInput {
			// Overflow (>220 QV rank) DB pre-1h coarse screen: emit candidate so
			// BucketShadowService fetches 1h klines and re-runs DeferATR Pass-1
			// with exact 1h ExpScore ranking before 15m survivor selection.
			markReadyNow()
			if math.Abs(basis) > AmpMaxAbsBasis {
				addSuppression(sym, "", ReasonAmpBasisDislocation,
					fmt.Sprintf("abs_basis=%.6f > %.4f", math.Abs(basis), AmpMaxAbsBasis))
				continue
			}
			var candDir string
			if oiChg4h >= AmpStage1MinOIChg4h && nf4h > 0 &&
				curSnap.FundingRate < AmpCrowdStage1AbsFunding &&
				(globalLS-topLSPos) < AmpCrowdMaxOpposingLSDiff &&
				btcState.Chg1hPct > -AmpBTC1hShockAbsPct &&
				btcState.Chg1hPct > -AmpBTC1hShockATRMult*btcState.ATR14_1hPct {
				candDir = "long"
			} else if basis > AmpShortMinBasisExclusive &&
				oiChg4h >= AmpShortMinOIChg4h && nf4h < 0 &&
				curSnap.FundingRate > -AmpCrowdStage1AbsFunding &&
				(topLSPos-globalLS) < AmpCrowdShortMaxOpposingLSDiff &&
				btcState.Chg1hPct < AmpBTC1hShockAbsPct &&
				btcState.Chg1hPct < AmpBTC1hShockATRMult*btcState.ATR14_1hPct {
				candDir = "short"
			}
			if candDir == "" {
				addSuppression(sym, "", ReasonRouteRuleNotMatched, "DB pre-1h coarse screen not matched")
				continue
			}
			if cdBlocked, cdDetail := checkAmpCooldown(out.NextCooldowns, sym, candDir, evalHour); cdBlocked {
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
				TargetR:                AmpLadderTP1R,
				QuoteVolume24h:         curSnap.QuoteVolume24h,
				OpenInterestValueUSD:   &oiCopy,
				FundingRate:            curSnap.FundingRate,
				FundingKnown:           curSnap.FundingKnown,
				ExitMode:               store.RouteExitModeAmpLadderTrailV1,
				TimeExitHours:          AmpFixedTimeExitHours,
				MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()),
				VetoMode:               store.RouteVetoModePureVeto,
			})
			continue
		}

		// Verify contiguous trailing 25 closed 1h OHLC bars [evalHour-25h, evalHour)
		// plus EMA20_1h, EMA50_1h, RSI14_1h, ATR14_1h, ATR56_1h.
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
		_, ema20_1h, okEMA20_1h := computeEMATailPair(closed1h, 20)
		_, ema50_1h, okEMA50_1h := computeEMATailPair(closed1h, 50)
		rsi14_1h, okRSI1h := computeWilderRSI14(closed1h)

		if !contiguous25_1h || !okChg1h || !okChg4h || !okChg24h ||
			!okATR14_1h || !okATR56_1h || atr14_1h <= 0 || atr56_1h <= 0 ||
			!okEMA20_1h || !okEMA50_1h || !okRSI1h {
			addSuppression(sym, "", ReasonAmpKline1hUnavailable,
				"closed 1h kline window (25 contiguous bars) or EMA20/EMA50/RSI14/ATR14/ATR56 unavailable")
			continue
		}

		// Verify contiguous trailing 24 raw 1h klines for RVOL_1h, RVOL_4h & taker_buy_ratio_1h.
		nRaw1h := len(closedRaw1h)
		okRawVol := nRaw1h >= 24
		var rvol1h, rvol4h, takerBuyRatio1h float64
		if okRawVol {
			for k := 0; k < 24; k++ {
				wantTs := evalHourMs - int64(24-k)*hourMs
				rk := closedRaw1h[nRaw1h-24+k]
				if rk.OpenTime != wantTs || rk.QuoteVolume < 0 ||
					math.IsNaN(rk.QuoteVolume) || math.IsInf(rk.QuoteVolume, 0) {
					okRawVol = false
					break
				}
			}
		}
		if okRawVol {
			sumPrior20QV := 0.0
			for _, rk := range closedRaw1h[nRaw1h-24 : nRaw1h-4] {
				sumPrior20QV += rk.QuoteVolume
			}
			smaQV20h := sumPrior20QV / 20.0
			lastRaw := closedRaw1h[nRaw1h-1]
			if smaQV20h <= 0 || lastRaw.QuoteVolume <= 0 ||
				lastRaw.TakerBuyQuoteVolume < 0 ||
				math.IsNaN(lastRaw.TakerBuyQuoteVolume) || math.IsInf(lastRaw.TakerBuyQuoteVolume, 0) {
				okRawVol = false
			} else {
				sumLast4QV := 0.0
				for _, rk := range closedRaw1h[nRaw1h-4 : nRaw1h] {
					sumLast4QV += rk.QuoteVolume
				}
				rvol1h = lastRaw.QuoteVolume / smaQV20h
				rvol4h = (sumLast4QV / 4.0) / smaQV20h
				takerBuyRatio1h = lastRaw.TakerBuyQuoteVolume / lastRaw.QuoteVolume
				if math.IsNaN(rvol1h) || math.IsInf(rvol1h, 0) ||
					math.IsNaN(rvol4h) || math.IsInf(rvol4h, 0) ||
					math.IsNaN(takerBuyRatio1h) || math.IsInf(takerBuyRatio1h, 0) {
					okRawVol = false
				}
			}
		}
		if !okRawVol {
			addSuppression(sym, "", ReasonAmpTakerBuyOrVolUnavailable,
				"closed raw 1h QuoteVolume/TakerBuyQuoteVolume (24h window) unavailable")
			continue
		}

		if completed1hBars < RouteMinLongMaturity1hBars {
			addSuppression(sym, "", ReasonRouteInsufficientMaturity,
				fmt.Sprintf("completed_1h_bars=%d < %d", completed1hBars, RouteMinLongMaturity1hBars))
			continue
		}

		// Compute 24h & prior-20h realized amplitude metrics (§3)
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
		winPrior20 := closed1h[n1h-24 : n1h-4]
		hiPrior20, loPrior20 := winPrior20[0].High, winPrior20[0].Low
		for _, b := range winPrior20[1:] {
			if b.High > hiPrior20 {
				hiPrior20 = b.High
			}
			if b.Low < loPrior20 {
				loPrior20 = b.Low
			}
		}
		if lo24 <= 0 || hi24 <= lo24 || loPrior20 <= 0 {
			addSuppression(sym, "", ReasonAmpKline1hUnavailable, "degenerate 24h/prior20h high-low range")
			continue
		}
		amp24hPct := (hi24 - lo24) / lo24 * 100.0
		ampPrior20hPct := (hiPrior20 - loPrior20) / loPrior20 * 100.0
		volExp := atr14_1h / atr56_1h
		lastBar1h := closed1h[n1h-1]
		close1hLast := lastBar1h.Close
		barRange1h := lastBar1h.High - lastBar1h.Low

		// Basis dislocation hygiene (§1: |basis| <= 40 bps both sides)
		if math.Abs(basis) > AmpMaxAbsBasis {
			markReadyNow()
			addSuppression(sym, "", ReasonAmpBasisDislocation,
				fmt.Sprintf("abs_basis=%.6f > %.4f", math.Abs(basis), AmpMaxAbsBasis))
			continue
		}

		// Direction-independent §3.1 Hard Disqualifiers (Evaluated First)
		dist1hEMA20ATR := math.Abs(close1hLast-ema20_1h) / atr14_1h
		if amp24hPct > AmpExhaustMaxAmp24Pct || dist1hEMA20ATR > AmpExhaustMaxDist1hATR {
			markReadyNow()
			addSuppression(sym, "", ReasonAmpExhaustionVeto,
				fmt.Sprintf("amp24=%.2f%% dist1h_ema20_atr=%.2f", amp24hPct, dist1hEMA20ATR))
			continue
		}

		// Candidate leg selection (Long requires chg_24h >= +6%, Short <= -6%;
		// extreme >+42% / <-35% enter their leg to hit §3.1 exhaustion veto).
		var dir string
		isShort := false
		if chg24h >= AmpStage1LongMinChg24Pct {
			dir = "long"
		} else if chg24h <= AmpStage1ShortMaxChg24Pct {
			dir = "short"
			isShort = true
		} else {
			markReadyNow()
			addSuppression(sym, "", ReasonAmpDormantChg24,
				fmt.Sprintf("chg_24h=%+.2f%% inside (-6.0%%, +6.0%%) dormant band", chg24h))
			continue
		}

		// Short listing maturity (>= 168 1h bars) & short backwardation ban (> -30 bps) (§1)
		if isShort {
			if completed1hBars < RouteMinShortMaturity1hBars {
				markReadyNow()
				addSuppression(sym, "short", ReasonRouteInsufficientMaturity,
					fmt.Sprintf("completed_1h_bars=%d < %d (short maturity floor)", completed1hBars, RouteMinShortMaturity1hBars))
				continue
			}
			if basis <= AmpShortMinBasisExclusive {
				markReadyNow()
				addSuppression(sym, "short", ReasonRouteShortSqueezeHazard,
					fmt.Sprintf("mark_last_basis=%.6f <= %.6f", basis, AmpShortMinBasisExclusive))
				continue
			}
		}

		// §2 BTC Secondary Macro Guards (Counter-Regime RS Escalation & Acute 1h Shock Breaker)
		rs24h := chg24h - btcState.Chg24hPct
		rs4h := chg4h - btcState.Chg4hPct
		if !isShort {
			if btcState.Regime == TP1BTCRegimeDown &&
				(rs24h < AmpCounterRegimeRS24AbsMin || rs4h < AmpCounterRegimeRS4AbsMin) {
				markReadyNow()
				addSuppression(sym, "long", ReasonAmpBTCMacroVeto,
					fmt.Sprintf("long in BTC down failed RS escalation: rs24=%+.2f%% rs4=%+.2f%%", rs24h, rs4h))
				continue
			}
			if btcState.Chg1hPct <= -AmpBTC1hShockAbsPct ||
				btcState.Chg1hPct <= -AmpBTC1hShockATRMult*btcState.ATR14_1hPct {
				markReadyNow()
				addSuppression(sym, "long", ReasonAmpBTCMacroVeto,
					fmt.Sprintf("acute BTC 1h down-shock veto: btc_chg_1h=%+.2f%% btc_atr14_pct=%.2f%%",
						btcState.Chg1hPct, btcState.ATR14_1hPct))
				continue
			}
		} else {
			if btcState.Regime == TP1BTCRegimeUp &&
				(rs24h > -AmpCounterRegimeRS24AbsMin || rs4h > -AmpCounterRegimeRS4AbsMin) {
				markReadyNow()
				addSuppression(sym, "short", ReasonAmpBTCMacroVeto,
					fmt.Sprintf("short in BTC up failed RS escalation: rs24=%+.2f%% rs4=%+.2f%%", rs24h, rs4h))
				continue
			}
			if btcState.Chg1hPct >= AmpBTC1hShockAbsPct ||
				btcState.Chg1hPct >= AmpBTC1hShockATRMult*btcState.ATR14_1hPct {
				markReadyNow()
				addSuppression(sym, "short", ReasonAmpBTCMacroVeto,
					fmt.Sprintf("acute BTC 1h up-shock veto: btc_chg_1h=%+.2f%% btc_atr14_pct=%.2f%%",
						btcState.Chg1hPct, btcState.ATR14_1hPct))
				continue
			}
		}

		// §3.1 Directional Hard Disqualifiers (Evaluated First — Any Hit Rejects)
		var oppWick1h float64
		if barRange1h > 0 {
			if !isShort {
				oppWick1h = (lastBar1h.High - lastBar1h.Close) / barRange1h
			} else {
				oppWick1h = (lastBar1h.Close - lastBar1h.Low) / barRange1h
			}
		}
		if !isShort {
			if chg24h > AmpExhaustLongMaxChg24Pct || chg4h > AmpExhaustLongMaxChg4Pct || rsi14_1h > AmpExhaustLongMaxRSI1h {
				markReadyNow()
				addSuppression(sym, "long", ReasonAmpExhaustionVeto,
					fmt.Sprintf("long return/RSI exhaustion: chg24=%+.2f%% chg4=%+.2f%% rsi14=%.2f", chg24h, chg4h, rsi14_1h))
				continue
			}
		} else {
			if chg24h < AmpExhaustShortMinChg24Pct || chg4h < AmpExhaustShortMinChg4Pct || rsi14_1h < AmpExhaustShortMinRSI1h {
				markReadyNow()
				addSuppression(sym, "short", ReasonAmpExhaustionVeto,
					fmt.Sprintf("short return/RSI exhaustion: chg24=%+.2f%% chg4=%+.2f%% rsi14=%.2f", chg24h, chg4h, rsi14_1h))
				continue
			}
		}
		// Climax capitulation: RVOL_1h >= 5.0 && (oi_chg_1h <= -0.020 || opp_wick_1h > 0.45)
		if rvol1h >= AmpClimaxMinRVOL1h && (oiChg1h <= AmpClimaxMaxOIChg1h || oppWick1h > AmpClimaxMaxOppWick1h) {
			markReadyNow()
			addSuppression(sym, dir, ReasonAmpExhaustionVeto,
				fmt.Sprintf("climax capitulation: rvol1h=%.2f oi1h=%+.4f opp_wick1h=%.3f", rvol1h, oiChg1h, oppWick1h))
			continue
		}
		// Trailing 3h un-reclaimed pinbar: any b in 1h[-3..-1] has opposing wick >= 1.50*ATR14_1h
		// with Close_1h[-1] < b.High (long) or Close_1h[-1] > b.Low (short).
		pinbarVeto := false
		for _, b := range closed1h[n1h-AmpPinbarLookback1hBars : n1h] {
			if !isShort {
				upperWick := b.High - math.Max(b.Open, b.Close)
				if upperWick >= AmpPinbarWickATR1hMult*atr14_1h && close1hLast < b.High {
					pinbarVeto = true
					break
				}
			} else {
				lowerWick := math.Min(b.Open, b.Close) - b.Low
				if lowerWick >= AmpPinbarWickATR1hMult*atr14_1h && close1hLast > b.Low {
					pinbarVeto = true
					break
				}
			}
		}
		if pinbarVeto {
			markReadyNow()
			addSuppression(sym, dir, ReasonAmpExhaustionVeto, "trailing 3h un-reclaimed >=1.50*ATR14_1h opposing pinbar")
			continue
		}
		// Crowding veto (Stage-1/global bounds checked first; Stage-2 tightens to ±3 bps)
		if !isShort {
			if curSnap.FundingRate >= AmpCrowdStage1AbsFunding || (globalLS-topLSPos) >= AmpCrowdMaxOpposingLSDiff {
				markReadyNow()
				addSuppression(sym, "long", ReasonAmpExhaustionVeto,
					fmt.Sprintf("long crowding veto: funding=%.6f global_minus_top_ls=%+.3f", curSnap.FundingRate, globalLS-topLSPos))
				continue
			}
		} else {
			if curSnap.FundingRate <= -AmpCrowdStage1AbsFunding {
				markReadyNow()
				addSuppression(sym, "short", ReasonRouteShortSqueezeHazard,
					fmt.Sprintf("funding_rate=%.6f <= %.6f", curSnap.FundingRate, -AmpCrowdStage1AbsFunding))
				continue
			}
			if (topLSPos - globalLS) >= AmpCrowdShortMaxOpposingLSDiff {
				markReadyNow()
				addSuppression(sym, "short", ReasonAmpExhaustionVeto,
					fmt.Sprintf("short crowding veto: top_minus_global_ls=%+.3f", topLSPos-globalLS))
				continue
			}
		}

		// Precompute whether all 5 bars 1h[-5..-1] closed in direction (for Pass-2 staircase check).
		all5Dir1h := true
		for _, b := range closed1h[n1h-AmpStaircaseDirBars1h : n1h] {
			if (!isShort && !(b.Close > b.Open)) || (isShort && !(b.Close < b.Open)) {
				all5Dir1h = false
				break
			}
		}

		// §3.2 Stage 1 IGNITION vs §3.3 Stage 2 ACCELERATION
		var rpos24 float64
		if !isShort {
			rpos24 = (close1hLast - lo24) / (hi24 - lo24)
		} else {
			rpos24 = (hi24 - close1hLast) / (hi24 - lo24)
		}

		stage := 0
		minOI4hS1 := AmpStage1MinOIChg4h
		if isShort {
			minOI4hS1 = AmpShortMinOIChg4h
		}
		stage1Common := amp24hPct >= AmpStage1MinAmp24Pct && amp24hPct <= AmpStage1MaxAmp24Pct &&
			(ampPrior20hPct <= AmpStage1MaxPrior20AmpPct || (volExp >= AmpStage1MinVolExp && volExp <= AmpStage1MaxVolExp)) &&
			(rvol1h >= AmpStage1MinRVOL1h || rvol4h >= AmpStage1MinRVOL4h) &&
			oiChg4h >= minOI4hS1 &&
			rpos24 >= AmpStage1MinRPos24
		if stage1Common {
			if !isShort {
				if chg24h >= AmpStage1LongMinChg24Pct && chg24h <= AmpStage1LongMaxChg24Pct &&
					chg4h >= AmpStage1MinDirChg4Pct && chg4h <= AmpStage1MaxDirChg4Pct &&
					rs4h >= AmpStage1MinAbsRS4Pct {
					stage = AmpStageIgnition
				}
			} else {
				if chg24h >= AmpStage1ShortMinChg24Pct && chg24h <= AmpStage1ShortMaxChg24Pct &&
					chg4h >= -AmpStage1MaxDirChg4Pct && chg4h <= -AmpStage1MinDirChg4Pct &&
					rs4h <= -AmpStage1MinAbsRS4Pct {
					stage = AmpStageIgnition
				}
			}
		}

		if stage == 0 {
			minOI4hS2 := AmpStage2MinOIChg4h
			if isShort {
				minOI4hS2 = AmpShortMinOIChg4h
			}
			stage2Common := volExp >= AmpStage2MinVolExp && volExp <= AmpStage2MaxVolExp &&
				rvol4h >= AmpStage2MinRVOL4h &&
				oiChg4h >= minOI4hS2 &&
				rpos24 >= AmpStage2MinRPos24
			if stage2Common {
				if !isShort {
					bandA := chg24h > AmpStage2LongBandAMinChg24Ex && chg24h <= AmpStage2LongMaxChg24 &&
						amp24hPct >= AmpStage2BandAMinAmp24Pct && amp24hPct <= AmpStage2MaxAmp24Pct
					bandB := amp24hPct > AmpStage2BandBMinAmp24Excl && amp24hPct <= AmpStage2MaxAmp24Pct &&
						chg24h >= AmpStage2LongBandBMinChg24 && chg24h <= AmpStage2LongMaxChg24
					if (bandA || bandB) &&
						close1hLast > ema20_1h && ema20_1h > ema50_1h &&
						chg4h >= AmpStage2LongMinChg4 && chg4h <= AmpStage2LongMaxChg4 &&
						rs24h >= AmpStage2MinAbsRS24Pct &&
						rs4h >= AmpStage2MinAbsRS4Pct {
						if curSnap.FundingRate >= AmpCrowdStage2AbsFunding {
							markReadyNow()
							addSuppression(sym, "long", ReasonAmpExhaustionVeto,
								fmt.Sprintf("stage2 long funding_rate=%.6f >= %.6f", curSnap.FundingRate, AmpCrowdStage2AbsFunding))
							continue
						}
						stage = AmpStageAcceleration
					}
				} else {
					bandA := chg24h >= AmpStage2ShortMinChg24 && chg24h < AmpStage2ShortBandAMaxChg24Ex &&
						amp24hPct >= AmpStage2BandAMinAmp24Pct && amp24hPct <= AmpStage2MaxAmp24Pct
					bandB := amp24hPct > AmpStage2BandBMinAmp24Excl && amp24hPct <= AmpStage2MaxAmp24Pct &&
						chg24h >= AmpStage2ShortMinChg24 && chg24h <= AmpStage2ShortBandBMaxChg24
					if (bandA || bandB) &&
						close1hLast < ema20_1h && ema20_1h < ema50_1h &&
						chg4h >= AmpStage2ShortMinChg4 && chg4h <= AmpStage2ShortMaxChg4 &&
						rs24h <= -AmpStage2MinAbsRS24Pct &&
						rs4h <= -AmpStage2MinAbsRS4Pct {
						if curSnap.FundingRate <= -AmpCrowdStage2AbsFunding {
							markReadyNow()
							addSuppression(sym, "short", ReasonAmpExhaustionVeto,
								fmt.Sprintf("stage2 short funding_rate=%.6f <= %.6f", curSnap.FundingRate, -AmpCrowdStage2AbsFunding))
							continue
						}
						stage = AmpStageAcceleration
					}
				}
			}
		}

		if stage == 0 {
			markReadyNow()
			addSuppression(sym, dir, ReasonAmpStageNotMatched,
				fmt.Sprintf("neither Stage1 Ignition nor Stage2 Acceleration matched (chg24=%+.2f%% chg4=%+.2f%% amp24=%.2f%% rvol1h=%.2f rvol4h=%.2f oi4h=%+.4f)",
					chg24h, chg4h, amp24hPct, rvol1h, rvol4h, oiChg4h))
			continue
		}

		// Pass-1 1h + OI + Flow trigger preconditions (§4.1 / §4.2) so symbols failing
		// 1h trigger rules cannot consume Top-8 Pass-1 15m fetch slots.
		win12 := closed1h[n1h-12 : n1h]
		hi12, lo12 := win12[0].High, win12[0].Low
		for _, b := range win12[1:] {
			if b.High > hi12 {
				hi12 = b.High
			}
			if b.Low < lo12 {
				lo12 = b.Low
			}
		}
		range12hOK := hi12 > lo12

		trigB1hOK := false
		if barRange1h > 0 && range12hOK && oppWick1h <= AmpTrigBMaxOppWick1h && oiChg1h >= AmpTrigBMinOIChg1h {
			if !isShort {
				trigB1hOK = chg1h >= AmpTrigBLongMinChg1hPct && chg1h <= AmpTrigBLongMaxChg1hPct &&
					close1hLast >= ema20_1h &&
					rsi14_1h <= AmpTrigBLongMaxRSI1h &&
					takerBuyRatio1h >= AmpTrigBLongMinTakerBuy1h &&
					nf4h > 0
			} else {
				trigB1hOK = chg1h >= AmpTrigBShortMinChg1hPct && chg1h <= AmpTrigBShortMaxChg1hPct &&
					close1hLast <= ema20_1h &&
					rsi14_1h >= AmpTrigBShortMinRSI1h &&
					takerBuyRatio1h <= AmpTrigBShortMaxTakerBuy1h &&
					nf4h < 0
			}
		}

		trigA1hPossible := false
		if stage == AmpStageIgnition && barRange1h > 0 {
			prior12 := closed1h[n1h-13 : n1h-1] // 1h[-13..-2] (12 bars)
			hiPrior12, loPrior12 := prior12[0].High, prior12[0].Low
			for _, b := range prior12[1:] {
				if b.High > hiPrior12 {
					hiPrior12 = b.High
				}
				if b.Low < loPrior12 {
					loPrior12 = b.Low
				}
			}
			bodyEff1h := math.Abs(lastBar1h.Close-lastBar1h.Open) / barRange1h
			if bodyEff1h >= AmpTrigAMinBodyEff1h && oppWick1h <= AmpTrigAMaxOppWick1h {
				if !isShort {
					trigA1hPossible = close1hLast > hiPrior12 &&
						chg1h >= AmpTrigAMinDirChg1hPct && chg1h <= AmpTrigAMaxDirChg1hPct &&
						rsi14_1h <= AmpTrigALongMaxRSI1h &&
						takerBuyRatio1h >= AmpTrigALongMinTakerBuy1h &&
						nf4h > 0
				} else {
					trigA1hPossible = close1hLast < loPrior12 &&
						chg1h >= -AmpTrigAMaxDirChg1hPct && chg1h <= -AmpTrigAMinDirChg1hPct &&
						rsi14_1h >= AmpTrigAShortMinRSI1h &&
						takerBuyRatio1h <= AmpTrigAShortMaxTakerBuy1h &&
						nf4h < 0
				}
			}
		}

		if !trigB1hOK {
			if !trigA1hPossible {
				markReadyNow()
				addSuppression(sym, dir, ReasonAmpTrig1hNotMatched,
					fmt.Sprintf("1h/flow trigger gates not matched (stage=%d chg1h=%+.2f%% tbr1h=%.3f nf4h=%+.0f)",
						stage, chg1h, takerBuyRatio1h, nf4h))
				continue
			}
			// §1: >= 10/12 closed 5m buckets in [evalHour-1h, evalHour) required when
			// Trigger A evaluates net_flow_1h.
			if !okFlow1h {
				addSuppression(sym, dir, ReasonRouteFlowBucketShortage,
					fmt.Sprintf("closed_flow_buckets_1h=%d < %d for Trigger A net_flow_1h", nf1hBuckets, AmpMinFlowBuckets1h))
				continue
			}
			if (!isShort && nf1h <= 0) || (isShort && nf1h >= 0) {
				markReadyNow()
				addSuppression(sym, dir, ReasonAmpTrig1hNotMatched,
					fmt.Sprintf("Trigger A net_flow_1h=%+.2f unaligned for %s", nf1h, dir))
				continue
			}
		}

		// Hour-anchored 12h same-direction & 8h opposite-direction whipsaw cooldowns (§5)
		if cdBlocked, cdDetail := checkAmpCooldown(out.NextCooldowns, sym, dir, evalHour); cdBlocked {
			markReadyNow()
			addSuppression(sym, dir, ReasonRouteCooldownActive, cdDetail)
			continue
		}

		atr14Pct := (atr14_1h / close1hLast) * 100.0
		expScore := computeAmpExpScore(isShort, chg4h, atr14Pct, rvol4h, oiChg4h, amp24hPct)

		pass1ByDir[dir] = append(pass1ByDir[dir], ampPass1Survivor{
			symIn:           symIn,
			sym:             sym,
			dir:             dir,
			isShort:         isShort,
			curSnap:         curSnap,
			oiValUSD:        oiValUSD,
			inTargetCohort:  inTargetCohort,
			closed1h:        closed1h,
			stage:           stage,
			expScore:        expScore,
			atr14_1h:        atr14_1h,
			atr14Pct:        atr14Pct,
			ema20_1h:        ema20_1h,
			rsi14_1h:        rsi14_1h,
			chg1h:           chg1h,
			chg4h:           chg4h,
			chg24h:          chg24h,
			rs4h:            rs4h,
			amp24hPct:       amp24hPct,
			rvol1h:          rvol1h,
			rvol4h:          rvol4h,
			oiChg1h:         oiChg1h,
			oiChg4h:         oiChg4h,
			takerBuyRatio1h: takerBuyRatio1h,
			nf1h:            nf1h,
			nf1hBuckets:     nf1hBuckets,
			okFlow1h:        okFlow1h,
			nf4h:            nf4h,
			all5Dir1h:       all5Dir1h,
			trigB1hOK:       trigB1hOK,
			trigA1hPossible: trigA1hPossible,
		})
	}

	markSurvivorReady := func(c *ampPass1Survivor, ready bool) {
		if ready {
			dataReadyN++
			if c.inTargetCohort {
				targetReadyN++
			}
		}
	}

	// Pass-1 -> Pass-2 Top-8 per-direction ExpScore ranking & 15m/HTF evaluation (§1, §4, §5)
	for _, dir := range []string{"long", "short"} {
		survivors := pass1ByDir[dir]
		if len(survivors) == 0 {
			continue
		}
		sort.SliceStable(survivors, func(i, j int) bool {
			if survivors[i].expScore != survivors[j].expScore {
				return survivors[i].expScore > survivors[j].expScore
			}
			return survivors[i].sym < survivors[j].sym
		})

		for rank := range survivors {
			c := &survivors[rank]
			if rank >= AmpPass1TopKPerDir {
				markSurvivorReady(c, true)
				addSuppression(c.sym, c.dir, ReasonAmpPass1Top8Cap,
					fmt.Sprintf("pass1 %s rank=%d > top-%d 15m fetch budget (exp_score=%.4f)",
						c.dir, rank+1, AmpPass1TopKPerDir, c.expScore))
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
					TargetR:                AmpLadderTP1R,
					QuoteVolume24h:         c.curSnap.QuoteVolume24h,
					OpenInterestValueUSD:   &oiCopy,
					FundingRate:            c.curSnap.FundingRate,
					FundingKnown:           c.curSnap.FundingKnown,
					ExitMode:               store.RouteExitModeAmpLadderTrailV1,
					TimeExitHours:          AmpFixedTimeExitHours,
					MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()),
					VetoMode:               store.RouteVetoModePureVeto,
				})
				continue
			}

			// Pass-2: validate closed 15m bars (>= 20 contiguous trailing bars) & 1h/4h HTF bars
			closed15m := filterClosedKlineBars(c.symIn.Bars15m, fifteenMinMs, evalHour)
			m15 := len(closed15m)
			ok15m := m15 >= AmpMin15mBars
			if ok15m {
				for k := 0; k < AmpMin15mBars; k++ {
					wantTs := evalHourMs - int64(AmpMin15mBars-k)*fifteenMinMs
					if closed15m[m15-AmpMin15mBars+k].Time != wantTs {
						ok15m = false
						break
					}
				}
			}
			var ema20Series15m []float64
			var ema20_15m, atr14_15m, dist15mATR float64
			if ok15m {
				var okEMA15, okATR15 bool
				ema20Series15m, okEMA15 = computeEMASeriesFull(closed15m, 20)
				atr14_15m, okATR15 = computeWilderATR14(closed15m)
				if !okEMA15 || !okATR15 || atr14_15m <= 0 {
					ok15m = false
				} else {
					ema20_15m = ema20Series15m[m15-1]
					dist15mATR = (closed15m[m15-1].Close - ema20_15m) / atr14_15m
					if math.IsNaN(dist15mATR) || math.IsInf(dist15mATR, 0) {
						ok15m = false
					}
				}
			}

			closed4h := resolveClosed4hBars(c.symIn, c.closed1h, evalHour)
			roomDist, roomUnbounded, htfBarsOK := computeAmpOpposingRoom(
				c.closed1h, closed4h, evalHour, c.curSnap.LastPrice, c.isShort,
			)

			if !ok15m {
				markSurvivorReady(c, false)
				addSuppression(c.sym, c.dir, ReasonAmpKline15mUnavailable,
					"closed 15m kline window (>=20 contiguous bars) or EMA20/ATR14 unavailable")
				continue
			}
			if !htfBarsOK {
				markSurvivorReady(c, false)
				addSuppression(c.sym, c.dir, ReasonAmpHTFStructUnavailable,
					"insufficient closed 1h (>=48) or 4h (>=24) klines for fractal RoomR")
				continue
			}

			// §3.1 Pass-2 15m Hard Disqualifiers (Evaluated First)
			if math.Abs(dist15mATR) > AmpExhaustMaxDist15mATR {
				markSurvivorReady(c, true)
				addSuppression(c.sym, c.dir, ReasonAmpExhaustionVeto,
					fmt.Sprintf("15m overextension |dist_ema20_15m_atr|=%.3f > %.2f",
						math.Abs(dist15mATR), AmpExhaustMaxDist15mATR))
				continue
			}
			if c.all5Dir1h {
				anyTouched := false
				for j := m15 - AmpStaircaseLookback15mBars; j < m15; j++ {
					if !c.isShort {
						if closed15m[j].Low <= ema20Series15m[j]+AmpStaircaseTouchATR15mMult*atr14_15m {
							anyTouched = true
							break
						}
					} else {
						if closed15m[j].High >= ema20Series15m[j]-AmpStaircaseTouchATR15mMult*atr14_15m {
							anyTouched = true
							break
						}
					}
				}
				if !anyTouched {
					markSurvivorReady(c, true)
					addSuppression(c.sym, c.dir, ReasonAmpExhaustionVeto,
						"5x1h directional staircase with zero 15m[-20..-1] touches within 0.50*ATR14_15m of EMA20_15m")
					continue
				}
			}

			// §4 Entry Triggers: Evaluate Trigger B (pullback_reclaim) FIRST in Stage 1 & Stage 2;
			// evaluate Trigger A (continuation) ONLY in Stage 1 if Trigger B did not fire.
			n1h := len(c.closed1h)
			entryMode := 0
			var pbExtreme float64
			need21stBarMissing := false

			if c.trigB1hOK {
				// Trailing 6 closed 15m bars [evalHour-90m, evalHour) (§4.1 / §4.2 v2)
				win6_15m := closed15m[m15-AmpTrigBLookback15mBars : m15]
				pbLow, pbHigh := win6_15m[0].Low, win6_15m[0].High
				for _, b := range win6_15m[1:] {
					if b.Low < pbLow {
						pbLow = b.Low
					}
					if b.High > pbHigh {
						pbHigh = b.High
					}
				}

				win6_1h := c.closed1h[n1h-6 : n1h]
				hi6, lo6 := win6_1h[0].High, win6_1h[0].Low
				for _, b := range win6_1h[1:] {
					if b.High > hi6 {
						hi6 = b.High
					}
					if b.Low < lo6 {
						lo6 = b.Low
					}
				}
				win12_1h := c.closed1h[n1h-12 : n1h]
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

				last15 := closed15m[m15-1]
				prev15 := closed15m[m15-2]
				prev2_15 := closed15m[m15-3]
				ema20Prev15m := ema20Series15m[m15-2]

				structAndReclaimOK := false
				reclaimNow := false
				reclaimPrevHeld := false
				if !c.isShort {
					touchOK := pbLow <= ema20_15m+AmpTrigBTouchATR15mMult*atr14_15m
					retraceOK := (hi6 - pbLow) <= AmpTrigBMaxRetrace12hRatio*range12h
					reclaimNow = last15.Close > ema20_15m && last15.Close > last15.Open && last15.Close > prev15.High
					reclaimPrevHeld = prev15.Close > ema20Prev15m && prev15.Close > prev15.Open &&
						prev15.Close > prev2_15.High && last15.Close > ema20_15m
					reclaimOK := reclaimNow || reclaimPrevHeld
					distOK := dist15mATR >= AmpTrigBLongMinDist15mATR && dist15mATR <= AmpTrigBLongMaxDist15mATR
					structAndReclaimOK = touchOK && retraceOK && reclaimOK && distOK
				} else {
					touchOK := pbHigh >= ema20_15m-AmpTrigBTouchATR15mMult*atr14_15m
					retraceOK := (pbHigh - lo6) <= AmpTrigBMaxRetrace12hRatio*range12h
					reclaimNow = last15.Close < ema20_15m && last15.Close < last15.Open && last15.Close < prev15.Low
					reclaimPrevHeld = prev15.Close < ema20Prev15m && prev15.Close < prev15.Open &&
						prev15.Close < prev2_15.Low && last15.Close < ema20_15m
					reclaimOK := reclaimNow || reclaimPrevHeld
					distOK := dist15mATR >= AmpTrigBShortMinDist15mATR && dist15mATR <= AmpTrigBShortMaxDist15mATR
					structAndReclaimOK = touchOK && retraceOK && reclaimOK && distOK
				}

				if structAndReclaimOK {
					volSurgeNow := reclaimNow && last15.Volume > 0 && prev15.Volume > 0 &&
						last15.Volume >= AmpTrigBReclaimVolPrevMult*prev15.Volume
					volSurgePrev := reclaimPrevHeld && prev15.Volume > 0 && prev2_15.Volume > 0 &&
						prev15.Volume >= AmpTrigBReclaimVolPrevMult*prev2_15.Volume
					volOK := volSurgeNow || volSurgePrev
					if !volOK {
						if m15 < 21 || closed15m[m15-21].Time != evalHourMs-21*fifteenMinMs {
							need21stBarMissing = true
						} else {
							sumVol20 := 0.0
							vol20Valid := true
							for _, b := range closed15m[m15-21 : m15-1] {
								if b.Volume < 0 || math.IsNaN(b.Volume) || math.IsInf(b.Volume, 0) {
									vol20Valid = false
									break
								}
								sumVol20 += b.Volume
							}
							smaVol20 := sumVol20 / 20.0
							if vol20Valid && smaVol20 > 0 {
								counterSum := 0.0
								counterCnt := 0
								for _, b := range closed15m[m15-AmpTrigBLookback15mBars : m15-1] { // 15m[-6..-2]
									if (!c.isShort && b.Close < b.Open) || (c.isShort && b.Close > b.Open) {
										counterSum += b.Volume
										counterCnt++
									}
								}
								if counterCnt > 0 && (counterSum/float64(counterCnt)) <= AmpTrigBPullbackVolSMA20Max*smaVol20 {
									volOK = true
								}
							}
						}
					}
					if volOK {
						entryMode = AmpEntryPullbackReclaim
						if !c.isShort {
							pbExtreme = pbLow
						} else {
							pbExtreme = pbHigh
						}
					}
				}
			}

			if entryMode == 0 && c.stage == AmpStageIgnition && c.trigA1hPossible {
				distOK := false
				if !c.isShort {
					distOK = dist15mATR >= AmpTrigALongMinDist15mATR && dist15mATR <= AmpTrigALongMaxDist15mATR
				} else {
					distOK = dist15mATR >= AmpTrigAShortMinDist15mATR && dist15mATR <= AmpTrigAShortMaxDist15mATR
				}
				if distOK {
					if !c.okFlow1h {
						markSurvivorReady(c, false)
						addSuppression(c.sym, c.dir, ReasonRouteFlowBucketShortage,
							fmt.Sprintf("closed_flow_buckets_1h=%d < %d for Trigger A net_flow_1h", c.nf1hBuckets, AmpMinFlowBuckets1h))
						continue
					}
					flow1hAligned := (!c.isShort && c.nf1h > 0) || (c.isShort && c.nf1h < 0)
					if flow1hAligned {
						entryMode = AmpEntryContinuation
					}
				}
			}

			if entryMode == 0 && need21stBarMissing {
				markSurvivorReady(c, false)
				addSuppression(c.sym, c.dir, ReasonAmpKline15mUnavailable,
					"missing 21st closed 15m bar for Trigger B pullback volume baseline 15m[-21..-2]")
				continue
			}

			// All required Pass-1 and Pass-2 data domains are present and causal.
			markSurvivorReady(c, true)

			if entryMode == 0 {
				addSuppression(c.sym, c.dir, ReasonAmpTrig15mNotMatched,
					fmt.Sprintf("no entry trigger fired (stage=%d dist15m_atr=%+.3f)", c.stage, dist15mATR))
				continue
			}

			// §5 Stop Distance (1R), Stop-Width Corridor [2.0%, 10.0%], and RoomR >= 1.80
			entryRef := c.curSnap.LastPrice
			var stopDist float64
			if entryMode == AmpEntryPullbackReclaim {
				if (!c.isShort && entryRef <= pbExtreme) || (c.isShort && entryRef >= pbExtreme) {
					addSuppression(c.sym, c.dir, ReasonRouteInvalidStopGeometry,
						fmt.Sprintf("entry_ref=%.6g not beyond 15m pullback extreme=%.6g", entryRef, pbExtreme))
					continue
				}
				structDist := math.Abs(entryRef-pbExtreme) + AmpTrigBStopATR15mPadMult*atr14_15m
				stopDist = math.Max(structDist, AmpTrigBStopATR1hFloorMult*c.atr14_1h)
			} else {
				var impExt float64
				if !c.isShort {
					impExt = math.Min(c.closed1h[n1h-2].Low, c.closed1h[n1h-1].Low)
					if entryRef <= impExt {
						addSuppression(c.sym, c.dir, ReasonRouteInvalidStopGeometry,
							fmt.Sprintf("entry_ref=%.6g <= 2-bar 1h low=%.6g", entryRef, impExt))
						continue
					}
				} else {
					impExt = math.Max(c.closed1h[n1h-2].High, c.closed1h[n1h-1].High)
					if entryRef >= impExt {
						addSuppression(c.sym, c.dir, ReasonRouteInvalidStopGeometry,
							fmt.Sprintf("entry_ref=%.6g >= 2-bar 1h high=%.6g", entryRef, impExt))
						continue
					}
				}
				structDist := math.Abs(entryRef-impExt) + AmpTrigAStopATR1hPadMult*c.atr14_1h
				stopDist = math.Max(structDist, AmpTrigAStopATR1hFloorMult*c.atr14_1h)
			}

			stopPct := stopDist / entryRef
			if stopPct > AmpMaxStopPct {
				addSuppression(c.sym, c.dir, ReasonRouteStopWidthExceeded,
					fmt.Sprintf("stop_pct=%.2f%% > %.1f%% ceiling", stopPct*100, AmpMaxStopPct*100))
				continue
			}
			if stopPct < AmpMinStopPct {
				addSuppression(c.sym, c.dir, ReasonRouteInvalidStopGeometry,
					fmt.Sprintf("stop_pct=%.2f%% < %.1f%% floor", stopPct*100, AmpMinStopPct*100))
				continue
			}

			var stopLoss, takeProfit float64
			if !c.isShort {
				stopLoss = entryRef - stopDist
				takeProfit = entryRef + AmpLadderTP1R*stopDist
			} else {
				stopLoss = entryRef + stopDist
				takeProfit = entryRef - AmpLadderTP1R*stopDist
			}
			if stopLoss <= 0 || takeProfit <= 0 {
				addSuppression(c.sym, c.dir, ReasonRouteInvalidStopGeometry, "non-positive stop_loss or take_profit")
				continue
			}

			roomRVal := AmpUnboundedRoomRSentinel
			roomRDisplay := "unbounded"
			if !roomUnbounded {
				roomR := roomDist / stopDist
				if roomR < AmpMinRoomR {
					addSuppression(c.sym, c.dir, ReasonAmpInsufficientRoomR,
						fmt.Sprintf("room_r=%.3f < %.2f", roomR, AmpMinRoomR))
					continue
				}
				roomRVal = roomR
				roomRDisplay = fmt.Sprintf("%.3fR", roomR)
			}

			if !in.DeferATR {
				out.NextCooldowns[P47CooldownKey(c.sym, c.dir)] = evalTime
			}

			stageDisplay := "ignition"
			if c.stage == AmpStageAcceleration {
				stageDisplay = "acceleration"
			}
			entryDisplay := "continuation"
			if entryMode == AmpEntryPullbackReclaim {
				entryDisplay = "pullback_reclaim"
			}

			// 16-Key Fixed Deterministic features_json Order (MOMENTUM-PATTERN-DESIGN.md §10):
			//  [1] stage, [2] entry_mode, [3] exp_score, [4] btc_regime,
			//  [5] amp_24h_pct, [6] chg_1h, [7] chg_4h, [8] chg_24h,
			//  [9] rs_4h_vs_btc, [10] rvol_1h, [11] rvol_4h, [12] oi_delta_4h,
			// [13] taker_buy_ratio_1h, [14] dist_ema20_15m_atr, [15] room_r, [16] stop_pct
			features := []RouteFeatureKV{
				{Key: "stage", Value: float64(c.stage), Display: stageDisplay},
				{Key: "entry_mode", Value: float64(entryMode), Display: entryDisplay},
				{Key: "exp_score", Value: c.expScore, Display: fmt.Sprintf("%.4f", c.expScore)},
				{Key: "btc_regime", Value: encodeTP1BTCRegimeNumeric(btcState.Regime), Display: btcState.Regime},
				{Key: "amp_24h_pct", Value: c.amp24hPct, Display: fmt.Sprintf("%.2f%%", c.amp24hPct), Unit: "pct"},
				{Key: "chg_1h", Value: c.chg1h, Display: fmt.Sprintf("%+.2f%%", c.chg1h), Unit: "pct"},
				{Key: "chg_4h", Value: c.chg4h, Display: fmt.Sprintf("%+.2f%%", c.chg4h), Unit: "pct"},
				{Key: "chg_24h", Value: c.chg24h, Display: fmt.Sprintf("%+.2f%%", c.chg24h), Unit: "pct"},
				{Key: "rs_4h_vs_btc", Value: c.rs4h, Display: fmt.Sprintf("%+.2f%%", c.rs4h), Unit: "pct"},
				{Key: "rvol_1h", Value: c.rvol1h, Display: fmt.Sprintf("%.2fx", c.rvol1h), Unit: "x"},
				{Key: "rvol_4h", Value: c.rvol4h, Display: fmt.Sprintf("%.2fx", c.rvol4h), Unit: "x"},
				{Key: "oi_delta_4h", Value: c.oiChg4h, Display: fmt.Sprintf("%+.2f%%", c.oiChg4h*100), Unit: "ratio"},
				{Key: "taker_buy_ratio_1h", Value: c.takerBuyRatio1h, Display: fmt.Sprintf("%.4f", c.takerBuyRatio1h), Unit: "ratio"},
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
				TargetR:                AmpLadderTP1R,
				BTCRegime:              btcState.Regime,
				QuoteVolume24h:         c.curSnap.QuoteVolume24h,
				OpenInterestValueUSD:   &oiValCopy,
				FundingRate:            c.curSnap.FundingRate,
				FundingKnown:           c.curSnap.FundingKnown,
				ExitMode:               store.RouteExitModeAmpLadderTrailV1,
				TimeExitHours:          AmpFixedTimeExitHours,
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
