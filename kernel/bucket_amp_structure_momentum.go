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
// Bucket `amp_structure_momentum` (ASM1 — Draft Pre-Registration 2026-12-28)
// Source: AMP-STRUCTURE-PREREG-V1.md (RuleHash bfbb3fd86dfe; Option C new hypothesis)
// Design: AMP-V3-REDIAGNOSIS-1227.md §6.3 (M1–M4 mechanism fixes) & §7.2
// Inherited Identity: MOMENTUM-PREREG-V3.md (amplitude envelope, stop_pct [2%, 10%],
//                     amp_ladder_trail_v1 exit ladder, 12h/8h cooldowns, router caps)
//
// ⚠️ SHADOW-ONLY UNVALIDATED CANDIDATE:
//   - 100% Default-OFF behind dual lock (BUCKET_SHADOW_ENABLED=true AND
//     BUCKET_SHADOW_BUCKETS containing "amp_structure_momentum").
//   - Zero modifications to bucket_amp_momentum.go (756f8e8940a9), existing 7
//     shadow buckets' logic, AutoTrader, AI500 live routing, p46_funnel,
//     kernel/engine*.go, or trader/.
//   - Pure deterministic function over strictly causal snapshots (`CapturedAt <= evalHour`),
//     closed 5m flow_stats (`Ts + 300 <= evalHourUnix`), and strictly closed
//     4h / 1h / 15m klines (`OpenTime + Period <= evalHour`).
// ============================================================================

const (
	// §1: Universe, liquidity, turnover, readiness & basis hygiene
	ASMMinQuoteVolumeUSD        = 10_000_000.0
	ASMMinOIValueUSD            = 5_000_000.0
	ASMMinTurnoverRatio         = 0.75    // QV24h / OI_value >= 0.75
	ASMMaxAbsBasis              = 0.0040  // |(MarkPrice - LastPrice)/MarkPrice| <= 40 bps both sides
	ASMShortMinBasisExclusive   = -0.0030 // (MarkPrice - LastPrice)/MarkPrice > -30 bps for short
	ASMOILookback1h             = 1 * time.Hour
	ASMOILookback4h             = 4 * time.Hour
	ASMOILookback6h             = 6 * time.Hour
	ASMFlowWindow1hSec          = 3600
	ASMFlowWindow4hSec          = 4 * 3600
	ASMMinFlowBuckets1h         = 10 // >= 10 / 12 closed 5m buckets in [evalHour-1h, evalHour)
	ASMMinFlowBuckets4h         = 36 // >= 36 / 48 closed 5m buckets in [evalHour-4h, evalHour)
	ASMPass1TopKPerDir          = 8  // Top 8 Pass-1 survivors per direction advance to 15m fetch
	ASMMinBTC4hBars             = 51
	ASMMinBTC1hBars             = 25
	ASMMinContig1hBars          = 28 // covers 1h[-28..-9] pre-impulse 20h baseline & 6h lag k=0..3
	ASMMin15mBars               = 20
	ASMStructLookback4hBars     = 24   // M4: 24 closed 4h macro bars only (drops 48x1h intra-wave pivots)
	ASMActiveWaveExemptHours    = 12   // M4: exempt 4h pivot overlapping [evalHour-12h, evalHour)
	ASMTargetCohortAbsChg24Pct  = 10.0 // |chg_24h| >= 10.0% directional mover target cohort
	ASMOppositeCooldownDuration = 8 * time.Hour

	// §2: BTC secondary macro guards (M1 counter-regime RS anchored on rs_24h & rs_6h)
	ASMCounterRegimeRS24AbsMin = 10.0 // |rs_24h| >= 10.0% in direction
	ASMCounterRegimeRS6AbsMin  = 2.0  // M1: |rs_6h| >= 2.0% in direction (replaces rs_4h >= 3.5%)
	ASMBTC1hShockAbsPct        = 2.0  // |btc_chg_1h| >= 2.0% against direction
	ASMBTC1hShockATRMult       = 1.80 // |btc_chg_1h| >= 1.80 * btc_atr14_1h_pct against direction

	// §3.1: Hard Disqualifiers / Stage 3 EXHAUSTION (evaluated first)
	ASMExhaustMaxAmp24Pct          = 55.0
	ASMExhaustMaxDist1hATR         = 3.20
	ASMExhaustStage1MaxDist15mATR  = 1.80
	ASMExhaustStage2MaxDist15mATR  = 2.20 // M3: Stage-2 hard 15m exhaustion ceiling (bounded by dist1h <= 3.20)
	ASMExhaustLongMaxChg24Pct      = 42.0
	ASMExhaustLongMaxChg4Pct       = 22.0
	ASMExhaustLongMaxRSI1h         = 80.0
	ASMExhaustShortMinChg24Pct     = -35.0
	ASMExhaustShortMinChg4Pct      = -18.0
	ASMExhaustShortMinRSI1h        = 20.0
	ASMClimaxMinRVOL1h             = 5.0
	ASMClimaxMaxOIChg1h            = -0.020
	ASMClimaxMaxTrueOppWick1h      = 0.45
	ASMStaircaseDirBars1h          = 5
	ASMStaircaseLookback15mBars    = 20
	ASMStaircaseTouchATR15mMult    = 0.50
	ASMPinbarLookback1hBars        = 3
	ASMPinbarWickATR1hMult         = 1.50
	ASMCrowdStage1AbsFunding       = 0.0005 // long >= +0.0005; short <= -0.0005
	ASMCrowdStage2AbsFunding       = 0.0003 // long >= +0.0003; short <= -0.0003
	ASMCrowdMaxOpposingLSDiff      = 0.75   // long: global - top >= +0.75
	ASMCrowdShortMaxOpposingLSDiff = 1.00   // short: top - global >= +1.00

	// §3.2: Stage 1 IGNITION (inherited unchanged from MOMENTUM-PREREG-V3.md)
	ASMStage1MinAmp24Pct      = 12.0
	ASMStage1MaxAmp24Pct      = 36.0
	ASMStage1MaxPrior20AmpPct = 20.0
	ASMStage1MinVolExp        = 0.85
	ASMStage1MaxVolExp        = 1.60
	ASMStage1MinRVOL1h        = 1.60
	ASMStage1MinRVOL4h        = 1.30
	ASMStage1MinOIChg4h       = 0.000
	ASMShortMinOIChg          = -0.015 // short OI floor for Stage 1 (4h) & Stage 2 (6h)
	ASMStage1LongMinChg24Pct  = 6.0
	ASMStage1LongMaxChg24Pct  = 20.0
	ASMStage1ShortMinChg24Pct = -18.0
	ASMStage1ShortMaxChg24Pct = -6.0
	ASMStage1MinDirChg4Pct    = 1.5
	ASMStage1MaxDirChg4Pct    = 18.0
	ASMStage1MinAbsRS4Pct     = 1.5
	ASMStage1MinRPos24        = 0.72

	// §3.3: Stage 2 ACCELERATION — M1 Two-Phase Impulse-Memory (t-3h..t) vs Pullback-Retention (t)
	ASMStage2MinVolExp            = 0.72
	ASMStage2MaxVolExp            = 3.00
	ASMStage2BandAMinAmp24Pct     = 18.0
	ASMStage2MaxAmp24Pct          = 55.0
	ASMStage2BandBMinAmp24Excl    = 28.0
	ASMStage2LongBandAMinChg24Ex  = 20.0
	ASMStage2LongBandBMinChg24    = 14.0
	ASMStage2LongMaxChg24         = 42.0
	ASMStage2ShortMinChg24        = -35.0
	ASMStage2ShortBandAMaxChg24Ex = -18.0
	ASMStage2ShortBandBMaxChg24   = -12.0
	ASMStage2MinAbsRS24Pct        = 12.0
	ASMStage2ImpulseMaxLagHours   = 3     // k in {0, 1, 2, 3} hours prior
	ASMStage2MinImpulseRVOL4hPre  = 1.35  // M1: max_{k in 0..3} RVOL_4h_pre(t-k) >= 1.35 vs 1h[-28..-9]
	ASMStage2MinImpulseDirChg6Pct = 6.0   // M1: max_{k in 0..3} (s * chg_6h(t-k)) >= 6.0%
	ASMStage2LongMinOIChg6h       = 0.000 // M1: wave 6h OI build >= 0.0%L (short uses ASMShortMinOIChg = -0.015)
	ASMStage2EMA20SlopeLagBars    = 4     // M1: EMA20_1h[-1] vs EMA20_1h[-5] (4h slope)
	ASMStage2LongMinChg4          = -4.0  // M1: allow 4h pullback cooling down to -4.0%L
	ASMStage2LongMaxChg4          = 22.0
	ASMStage2ShortMinChg4         = -18.0
	ASMStage2ShortMaxChg4         = 4.0  // M1: allow 4h pullback cooling up to +4.0%S
	ASMStage2MinRPos24            = 0.60 // M1: rpos_24h >= 0.60

	// §4: Trigger B — pullback_reclaim (M2 Pass-1 exterior wick & dual flow + M3 Pass-2 15m reclaim)
	ASMTrigBLongMinChg1hPct    = -2.5
	ASMTrigBLongMaxChg1hPct    = 3.5
	ASMTrigBShortMinChg1hPct   = -3.5
	ASMTrigBShortMaxChg1hPct   = 2.5
	ASMTrigBMaxTrueOppWick1h   = 0.45 // M2: true body-exterior opposing wick ratio <= 0.45
	ASMTrigBLongMaxRSI1h       = 75.0
	ASMTrigBShortMinRSI1h      = 25.0
	ASMTrigBMinOIChg1h         = -0.015
	ASMTrigBLongMinTakerBuy1h  = 0.47
	ASMTrigBShortMaxTakerBuy1h = 0.53
	ASMTrigBLookback15mBars    = 6    // 15m[-6..-1] (90m)
	ASMTrigBTouchATR15mMult    = 0.60 // M3: EMA20_15m +/- 0.60 * ATR14_15m
	ASMTrigBMaxRetrace12hRatio = 0.50 // M3: retrace <= 0.50 * Range_12h
	ASMTrigBMaxAbsDist15mATR   = 1.50 // M3: Long in (0.00, +1.50], Short in [-1.50, 0.00)

	// §4: Trigger A — continuation (Stage 1 IGNITION ONLY — unchanged from MOMENTUM-PREREG-V3.md)
	ASMTrigAMinDirChg1hPct     = 2.0
	ASMTrigAMaxDirChg1hPct     = 7.0
	ASMTrigAMinBodyEff1h       = 0.55
	ASMTrigAMaxTrueOppWick1h   = 0.25
	ASMTrigALongMinDist15mATR  = 0.10
	ASMTrigALongMaxDist15mATR  = 1.25
	ASMTrigAShortMinDist15mATR = -1.25
	ASMTrigAShortMaxDist15mATR = -0.10
	ASMTrigALongMaxRSI1h       = 74.0
	ASMTrigAShortMinRSI1h      = 26.0
	ASMTrigALongMinTakerBuy1h  = 0.55
	ASMTrigAShortMaxTakerBuy1h = 0.45

	// §5: Stop geometry, M4 24x4h RoomR >= 1.20 & amp_ladder_trail_v1 targets
	ASMTrigBStopATR15mPadMult  = 0.25
	ASMTrigBStopATR1hFloorMult = 0.95
	ASMTrigAStopATR1hPadMult   = 0.15
	ASMTrigAStopATR1hFloorMult = 1.10
	ASMMinStopPct              = 0.020 // 2.0% minimum stop width
	ASMMaxStopPct              = 0.100 // 10.0% maximum stop width
	ASMMinRoomR4h              = 1.20  // M4: RoomR_4h >= 1.20 on 24x4h macro fractals (exempting active 12h wave)
	ASMUnboundedRoomRSentinel  = 999.0
	ASMLadderTP1R              = 1.50
	ASMFixedTimeExitHours      = 16.0

	// Stage & EntryMode feature encodings
	ASMStageIgnition        = 1
	ASMStageAcceleration    = 2
	ASMEntryContinuation    = 1
	ASMEntryPullbackReclaim = 2

	// Bucket-specific first-failure diagnostic suppression reason codes
	ReasonASMLowTurnover              = "asm_low_turnover"
	ReasonASMBasisDislocation         = "asm_basis_dislocation"
	ReasonASMBTCRegimeUnavailable     = "asm_btc_regime_unavailable"
	ReasonASMBTCMacroVeto             = "asm_btc_macro_veto"
	ReasonASMKline1hUnavailable       = "asm_1h_kline_unavailable"
	ReasonASMTakerBuyOrVolUnavailable = "asm_1h_volume_or_taker_unavailable"
	ReasonASMKline15mUnavailable      = "asm_15m_kline_unavailable"
	ReasonASMHTFStructUnavailable     = "asm_htf_structure_unavailable"
	ReasonASMExhaustionVeto           = "asm_exhaustion_veto"
	ReasonASMPass1Top8Cap             = "asm_pass1_top8_cap"
	ReasonASMInsufficientRoomR        = "asm_insufficient_room_r"
	ReasonASMDormantChg24             = "asm_dormant_chg24"
	ReasonASMStageNotMatched          = "asm_stage_not_matched"
	ReasonASMTrig1hNotMatched         = "asm_trig1h_not_matched"
	ReasonASMTrig15mNotMatched        = "asm_trig15m_not_matched"
)

const asmCanonicalSpec = "ASM1:amp_structure_momentum:prereg_v1_20261228:" +
	"clock=utc_hour_closed_only;excl=[BTCUSDT,ETHUSDT];qv>=10000000;oival>=5000000;qv_oi_ratio>=0.75;" +
	"stale<=10m_hist15m_flowoi25m_ls2h;maturity>=60L_168S_contig28x1h_24x4h;basis_abs<=0.0040;short_basis>-0.0030;pass1_top8_per_dir;" +
	"btc4h_secondary:(all4_armed,long_in_down:rs24>=+10.0&&rs6>=+2.0,short_in_up:rs24<=-10.0&&rs6<=-2.0,btc1h_shock_veto:|btc1h|>=2.0pct_or_1.8atr14);" +
	"exhaustion_veto:(amp24>55.0,chg24>+42.0L_<-35.0S,chg4>+22.0L_<-18.0S,|c-ema20_1h|/atr14_1h>3.20,|dist15m_atr|>1.80S1_2.20S2,rsi14_1h>80L_<20S,climax:(rvol1h>=5.0&&(oi1h<=-0.020||true_opp_wick1h>0.45)),staircase_5x1h_no_15m_0.5atr,pinbar3h_1.5atr_unreclaimed,fund>=+0.0005L_<=-0.0005S_acc:+0.0003L_-0.0003S,ls_crowd_opp>=0.75L_1.00S);" +
	"stage1_ignition:(chg24_in[+6.0,+20.0]L_[-18.0,-6.0]S,amp24_in[12.0,36.0],base:(amp_prior20<=20.0||vol_exp_in[0.85,1.60]),chg4_in[+1.5,+18.0]L_[-18.0,-1.5]S,|rs4|>=1.5,rvol1h>=1.60_or_rvol4h>=1.30,oi4h>=0.000L_-0.015S,rpos24>=0.72);" +
	"stage2_accel_m1:(pullback_only,((chg24_in(+20.0,+42.0]L_[-35.0,-18.0)S&&amp24_in[18.0,55.0])||(amp24_in(28.0,55.0]&&chg24_in[+14.0,+42.0]L_[-35.0,-12.0]S)),vol_exp_in[0.72,3.00],|rs24|>=12.0,impulse_k0..3:(max_rvol4h_pre20[-28..-9]>=1.35,max_dir_chg6>=6.0,oi6h>=0.000L_-0.015S),pullback_t:(c1h_vs_ema20_1h_aligned,ema20_1h_vs_lag4_aligned,chg4_in[-4.0,+22.0]L_[-18.0,+4.0]S,rpos24>=0.60,qv1h_t<=max_qv1h_k1..3));" +
	"trigB_pb_reclaim_m2m3:(preferred,chg1h_in[-2.5,+3.5]L_[-3.5,+2.5]S,true_opp_wick1h<=0.45,c1h_ema20_ok,rsi14_1h<=75L_>=25S,oi1h>=-0.015,tbr1h>=0.47L_<=0.53S,(nf4h_aligned_36of48||nf1h_aligned_10of12),touch6x15m_ema20_0.60atr,retrace<=0.50_range12h,reclaim15m:(c1_vs_ema20&&(c1_body_dir||(c2_vs_ema20&&c2_body_dir)||(c3_vs_ema20&&c3_body_dir&&c2_vs_ema20))),|dist15m_atr|_in(0.00,1.50]dir);" +
	"trigA_cont:(stage1_only,break_12h_hl,chg1h_in[+2.0,+7.0]L_[-7.0,-2.0]S,body_eff>=0.55,true_opp_wick1h<=0.25,dist15m_in[+0.10,+1.25]L_[-1.25,-0.10]S,rsi14_1h<=74L_>=26S,tbr1h>=0.55L_<=0.45S,nf1h_10of12_nf4h_36of48_aligned);" +
	"stop_m4:(trigB=max(pb6x15m_ext+0.25atr15m,0.95*atr14_1h),trigA=max(2bar1h_ext+0.15atr14_1h,1.10*atr14_1h),stop_pct_in[0.020,0.100],room_r_24x4h_exempt12h>=1.20);" +
	"exit_amp_ladder_trail_v1:(1m_sl_first,tp1=0.35@1.50R_sl_to_+0.15R_next1m,tp2=0.35@3.00R_sl_to_max1.50R_chandelier1.50R_tight1.10R_at5R_next1m,stag6h_lt_0.50R_if_no_tp1,max_hold=16.0h,fee_taker=0.0015_stress=0.0025_maker=0.00095);" +
	"cooldown:(same_dir=12h_hour,opp_dir=8h_hour,post_stop=6h_2stops36h=24h);caps:(router_slots=1_prob_2_port,1_per_hr,4_per_day_total_3_per_leg)"

var ampStructureMomentumRuleHash = FrozenRuleHash(asmCanonicalSpec)

// AmpStructureMomentumEvaluator implements the pure amp_structure_momentum (ASM1)
// BucketEvaluator with zero external I/O.
type AmpStructureMomentumEvaluator struct{}

// NewAmpStructureMomentumEvaluator constructs the pure amp_structure_momentum evaluator.
func NewAmpStructureMomentumEvaluator() *AmpStructureMomentumEvaluator {
	return &AmpStructureMomentumEvaluator{}
}

func (e *AmpStructureMomentumEvaluator) BucketID() string {
	return store.BucketIDAmpStructureMomentum
}

func (e *AmpStructureMomentumEvaluator) RuleHash() string {
	return ampStructureMomentumRuleHash
}

func (e *AmpStructureMomentumEvaluator) IsUnvalidatedCandidate() bool {
	return true
}

type asmBTCMacroState struct {
	ampBTCMacroState
	Chg6hPct float64
}

func evaluateASMBTCMacroState(symbols []RouteSymbolInput, evalHour time.Time) asmBTCMacroState {
	st := evaluateAmpBTCMacroState(symbols, evalHour)
	if !st.OK {
		return asmBTCMacroState{}
	}
	evalHour = evalHour.UTC().Truncate(time.Hour)
	evalHourMs := evalHour.UnixMilli()
	for i := range symbols {
		if market.Normalize(strings.TrimSpace(symbols[i].Symbol)) == "BTCUSDT" {
			closed1h, _ := resolveClosed1hBars(symbols[i], evalHour)
			if len(closed1h) < ASMMinBTC1hBars {
				return asmBTCMacroState{}
			}
			by1h := make(map[int64]market.KlineBar, len(closed1h))
			for _, b := range closed1h {
				by1h[b.Time] = b
			}
			chg6h, ok6h := computeClosed1hReturnPct(by1h, evalHourMs, 6)
			if !ok6h {
				return asmBTCMacroState{}
			}
			return asmBTCMacroState{
				ampBTCMacroState: st,
				Chg6hPct:         chg6h,
			}
		}
	}
	return asmBTCMacroState{}
}

// computeASM4hOpposingRoom implements M4 (§5): unobstructed distance to the
// nearest opposing 5-bar swing pivot exclusively across trailing 24 closed 4h
// macro bars, exempting any 4h pivot overlapping the active 12h impulse window
// (`bar.Time + 4h > evalHour - 12h`).
func computeASM4hOpposingRoom(
	closed4h []market.KlineBar,
	evalHour time.Time,
	entryPrice float64,
	isShort bool,
) (roomDist float64, unbounded, htfBarsOK bool) {
	if entryPrice <= 0 || len(closed4h) < ASMStructLookback4hBars {
		return 0, false, false
	}
	const (
		hourMs     int64 = 3600 * 1000
		fourHourMs int64 = 4 * hourMs
	)
	evalHour = evalHour.UTC().Truncate(time.Hour)
	evalHourMs := evalHour.UnixMilli()
	wantLatest4hMs := evalHour.Truncate(4 * time.Hour).Add(-4 * time.Hour).UnixMilli()
	if closed4h[len(closed4h)-1].Time != wantLatest4hMs {
		return 0, false, false
	}

	win4h := closed4h[len(closed4h)-ASMStructLookback4hBars:]
	activeWaveStartMs := evalHourMs - int64(ASMActiveWaveExemptHours)*hourMs

	nearest := math.Inf(1)
	found := false
	for i := 2; i <= len(win4h)-3; i++ {
		if win4h[i].Time+fourHourMs > activeWaveStartMs {
			continue
		}
		if !isShort {
			hi := win4h[i].High
			if hi > win4h[i-1].High && hi > win4h[i-2].High && hi >= win4h[i+1].High && hi >= win4h[i+2].High {
				if hi >= entryPrice {
					if d := hi - entryPrice; d < nearest {
						nearest = d
						found = true
					}
				}
			}
		} else {
			lo := win4h[i].Low
			if lo > 0 && lo < win4h[i-1].Low && lo < win4h[i-2].Low && lo <= win4h[i+1].Low && lo <= win4h[i+2].Low {
				if lo <= entryPrice {
					if d := entryPrice - lo; d < nearest {
						nearest = d
						found = true
					}
				}
			}
		}
	}
	if !found {
		return math.Inf(1), true, true
	}
	return nearest, false, true
}

func checkASMCooldown(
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
		if !evalHour.Before(lastOppHour) && evalHour.Sub(lastOppHour) < ASMOppositeCooldownDuration {
			rem := ASMOppositeCooldownDuration - evalHour.Sub(lastOppHour)
			return true, fmt.Sprintf("opp_dir_whipsaw_last_trigger_hour=%s remaining=%s", lastOppHour.Format(time.RFC3339), rem)
		}
	}
	return false, ""
}

type asmPass1Survivor struct {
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
	chg6h           float64
	maxDirChg6h     float64
	chg24h          float64
	rs4h            float64
	rs6h            float64
	rs24h           float64
	amp24hPct       float64
	rvol1h          float64
	rvol4h          float64
	maxRVOL4hPre    float64
	oiChg1h         float64
	oiChg4h         float64
	oiChg6h         float64
	trueOppWick1h   float64
	takerBuyRatio1h float64
	nf1h            float64
	nf1hBuckets     int
	okFlow1h        bool
	nf4h            float64
	all5Dir1h       bool
	trigB1hOK       bool
	trigA1hPossible bool
}

func (e *AmpStructureMomentumEvaluator) Evaluate(in RouteEvalInput) RouteEvalOutput {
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

	btcState := evaluateASMBTCMacroState(in.Symbols, evalHour)

	universeTotal := 0
	eligibleN := 0
	dataReadyN := 0
	targetEligibleN := 0
	targetReadyN := 0

	pass1ByDir := map[string][]asmPass1Survivor{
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

		// Strictly causal snapshot `CapturedAt <= evalHour` with staleness <= 10m (600s).
		curSnap, hasSnap := ResolveSnapshotAsOf(symIn, evalHour, evalTime, RouteMaxSnapshotStaleness)
		if !hasSnap {
			if snapAtEval, okEval := ResolveSnapshotAsOf(symIn, evalTime, evalTime, RouteMaxSnapshotStaleness); okEval &&
				snapAtEval.QuoteVolume24h >= 0 && snapAtEval.QuoteVolume24h < ASMMinQuoteVolumeUSD {
				addSuppression(sym, "", ReasonRouteLowQuoteVolume,
					fmt.Sprintf("quote_vol=%.2f < %.2f", snapAtEval.QuoteVolume24h, ASMMinQuoteVolumeUSD))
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

		if curSnap.QuoteVolume24h < ASMMinQuoteVolumeUSD || math.IsNaN(curSnap.QuoteVolume24h) || math.IsInf(curSnap.QuoteVolume24h, 0) {
			addSuppression(sym, "", ReasonRouteLowQuoteVolume,
				fmt.Sprintf("quote_vol=%.2f < %.2f", curSnap.QuoteVolume24h, ASMMinQuoteVolumeUSD))
			continue
		}

		// Separate known low OI / low turnover from missing OI (!hasOIVal) so missing
		// OI degrades coverage percentages while failing closed (§1).
		oiValUSD, hasOIVal := ExtractDualTableOIValueUSD(symIn, curSnap, evalHour, RouteMaxSnapshotStaleness)
		if hasOIVal && oiValUSD < ASMMinOIValueUSD {
			addSuppression(sym, "", ReasonRouteOIMissingOrLow,
				fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", oiValUSD, hasOIVal, ASMMinOIValueUSD))
			continue
		}
		if hasOIVal && (curSnap.QuoteVolume24h/oiValUSD) < ASMMinTurnoverRatio {
			addSuppression(sym, "", ReasonASMLowTurnover,
				fmt.Sprintf("qv_oi_ratio=%.3f < %.2f", curSnap.QuoteVolume24h/oiValUSD, ASMMinTurnoverRatio))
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
		chg6h, okChg6h := computeClosed1hReturnPct(by1h, evalHourMs, 6)
		chg24h, okChg24h := computeClosed1hReturnPct(by1h, evalHourMs, 24)

		// Target cohort (§1): eligible symbols with |chg_24h| >= 10.0%
		cohortChg24 := curSnap.PriceChange24hPct
		if okChg24h {
			cohortChg24 = chg24h
		}
		inTargetCohort := math.Abs(cohortChg24) >= ASMTargetCohortAbsChg24Pct
		if inTargetCohort {
			targetEligibleN++
		}

		markReadyNow := func() {
			dataReadyN++
			if inTargetCohort {
				targetReadyN++
			}
		}

		// Staleness & completeness checks on OI (t, t-1h, t-4h, t-6h), LS, Flow, and BTC macro (§1, §2)
		oiNow, _, okOINow := ExtractDualTableContractOIAsOf(symIn, evalHour, evalTime, evalHour, RouteMaxSnapshotStaleness)
		oi1h, _, okOI1h := ExtractDualTableContractOIAsOf(symIn, evalHour.Add(-ASMOILookback1h), evalTime, evalHour, RouteMaxHistSnapshotStaleness)
		oi4h, _, okOI4h := ExtractDualTableContractOIAsOf(symIn, evalHour.Add(-ASMOILookback4h), evalTime, evalHour, RouteMaxHistSnapshotStaleness)
		oi6h, _, okOI6h := ExtractDualTableContractOIAsOf(symIn, evalHour.Add(-ASMOILookback6h), evalTime, evalHour, RouteMaxHistSnapshotStaleness)
		okOIDeltas := okOINow && okOI1h && okOI4h && okOI6h && oiNow > 0 && oi1h > 0 && oi4h > 0 && oi6h > 0

		globalLS, topLSPos, _, okLS := ExtractClosedLSAsOf(symIn.FlowBuckets, evalHourUnix, int64(RouteMaxLSStaleness.Seconds()))
		nf4h, nf4hBuckets := ExtractClosedNetFlowWindow(symIn.FlowBuckets, evalHourUnix, ASMFlowWindow4hSec)
		nf1h, nf1hBuckets := ExtractClosedNetFlowWindow(symIn.FlowBuckets, evalHourUnix, ASMFlowWindow1hSec)
		okFlow4h := nf4hBuckets >= ASMMinFlowBuckets4h
		okFlow1h := nf1hBuckets >= ASMMinFlowBuckets1h

		if !hasOIVal {
			addSuppression(sym, "", ReasonRouteOIMissingOrLow,
				fmt.Sprintf("oi_value_usd=%.2f (known=%v) < %.2f", oiValUSD, hasOIVal, ASMMinOIValueUSD))
			continue
		}
		if !btcState.OK {
			addSuppression(sym, "", ReasonASMBTCRegimeUnavailable, "BTCUSDT closed 4h/1h regime, 6h return & ATR inputs unavailable")
			continue
		}
		if !okOIDeltas {
			addSuppression(sym, "", ReasonRouteContractOIMissing, "missing current, t-1h, t-4h, or t-6h base contract OI")
			continue
		}
		if !okLS {
			addSuppression(sym, "", ReasonRouteLSMissingOrStale, "missing or stale (>2h) official global_ls_account/top_ls_position")
			continue
		}
		if !okFlow4h {
			addSuppression(sym, "", ReasonRouteFlowBucketShortage,
				fmt.Sprintf("closed_flow_buckets_4h=%d < %d in [H-4h, H)", nf4hBuckets, ASMMinFlowBuckets4h))
			continue
		}

		oiChg1h := oiNow/oi1h - 1.0
		oiChg4h := oiNow/oi4h - 1.0
		oiChg6h := oiNow/oi6h - 1.0
		basis := (curSnap.MarkPrice - curSnap.LastPrice) / curSnap.MarkPrice

		hasNo1hInput := len(symIn.Bars1h) == 0 && len(symIn.Klines1h) == 0
		if in.DeferATR && hasNo1hInput {
			// Overflow (>220 QV rank) DB pre-1h coarse screen (superset of Pass-1):
			// emit candidate so BucketShadowService fetches 1h klines and re-runs
			// DeferATR Pass-1 with exact 1h ExpScore ranking before 15m selection.
			markReadyNow()
			if math.Abs(basis) > ASMMaxAbsBasis {
				addSuppression(sym, "", ReasonASMBasisDislocation,
					fmt.Sprintf("abs_basis=%.6f > %.4f", math.Abs(basis), ASMMaxAbsBasis))
				continue
			}
			longFlowOK := nf4h > 0 || (okFlow1h && nf1h > 0)
			shortFlowOK := nf4h < 0 || (okFlow1h && nf1h < 0)
			var candDir string
			if (oiChg4h >= ASMStage1MinOIChg4h || oiChg6h >= ASMStage2LongMinOIChg6h) &&
				longFlowOK &&
				curSnap.FundingRate < ASMCrowdStage1AbsFunding &&
				(globalLS-topLSPos) < ASMCrowdMaxOpposingLSDiff &&
				btcState.Chg1hPct > -ASMBTC1hShockAbsPct &&
				btcState.Chg1hPct > -ASMBTC1hShockATRMult*btcState.ATR14_1hPct {
				candDir = "long"
			} else if basis > ASMShortMinBasisExclusive &&
				(oiChg4h >= ASMShortMinOIChg || oiChg6h >= ASMShortMinOIChg) &&
				shortFlowOK &&
				curSnap.FundingRate > -ASMCrowdStage1AbsFunding &&
				(topLSPos-globalLS) < ASMCrowdShortMaxOpposingLSDiff &&
				btcState.Chg1hPct < ASMBTC1hShockAbsPct &&
				btcState.Chg1hPct < ASMBTC1hShockATRMult*btcState.ATR14_1hPct {
				candDir = "short"
			}
			if candDir == "" {
				addSuppression(sym, "", ReasonRouteRuleNotMatched, "DB pre-1h coarse screen not matched")
				continue
			}
			if cdBlocked, cdDetail := checkASMCooldown(out.NextCooldowns, sym, candDir, evalHour); cdBlocked {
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
				TargetR:                ASMLadderTP1R,
				QuoteVolume24h:         curSnap.QuoteVolume24h,
				OpenInterestValueUSD:   &oiCopy,
				FundingRate:            curSnap.FundingRate,
				FundingKnown:           curSnap.FundingKnown,
				ExitMode:               store.RouteExitModeAmpLadderTrailV1,
				TimeExitHours:          ASMFixedTimeExitHours,
				MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()),
				VetoMode:               store.RouteVetoModePureVeto,
			})
			continue
		}

		// Verify contiguous trailing 28 closed 1h OHLC bars [evalHour-28h, evalHour)
		// plus EMA20_1h ([-1] and [-5]), RSI14_1h, ATR14_1h, ATR56_1h.
		n1h := len(closed1h)
		contiguous28_1h := n1h >= ASMMinContig1hBars
		if contiguous28_1h {
			for k := 0; k < ASMMinContig1hBars; k++ {
				wantTs := evalHourMs - int64(ASMMinContig1hBars-k)*hourMs
				if closed1h[n1h-ASMMinContig1hBars+k].Time != wantTs {
					contiguous28_1h = false
					break
				}
			}
		}
		ema20Series1h, okEMA20_1h := computeEMASeriesFull(closed1h, 20)
		rsi14_1h, okRSI1h := computeWilderRSI14(closed1h)

		if !contiguous28_1h || !okChg1h || !okChg4h || !okChg6h || !okChg24h ||
			!okATR14_1h || !okATR56_1h || atr14_1h <= 0 || atr56_1h <= 0 ||
			!okEMA20_1h || len(ema20Series1h) <= ASMStage2EMA20SlopeLagBars || !okRSI1h {
			addSuppression(sym, "", ReasonASMKline1hUnavailable,
				"closed 1h kline window (28 contiguous bars) or EMA20/RSI14/ATR14/ATR56 unavailable")
			continue
		}

		// Verify contiguous trailing 28 raw 1h klines for SMA_QV_20h (1h[-24..-5]),
		// pre-impulse SMA_QV_pre20h (1h[-28..-9]), RVOL_4h_pre(t-k), pullback QV contraction, and TBR_1h.
		nRaw1h := len(closedRaw1h)
		okRawVol := nRaw1h >= ASMMinContig1hBars
		var rvol1h, rvol4h, maxRVOL4hPre, maxPrior3QV1h, lastQV1h, takerBuyRatio1h float64
		if okRawVol {
			for k := 0; k < ASMMinContig1hBars; k++ {
				wantTs := evalHourMs - int64(ASMMinContig1hBars-k)*hourMs
				rk := closedRaw1h[nRaw1h-ASMMinContig1hBars+k]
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

			sumPreImpulse20QV := 0.0
			for _, rk := range closedRaw1h[nRaw1h-28 : nRaw1h-8] {
				sumPreImpulse20QV += rk.QuoteVolume
			}
			smaQVPre20h := sumPreImpulse20QV / 20.0

			lastRaw := closedRaw1h[nRaw1h-1]
			if smaQV20h <= 0 || smaQVPre20h <= 0 || lastRaw.QuoteVolume <= 0 ||
				lastRaw.TakerBuyQuoteVolume < 0 ||
				math.IsNaN(lastRaw.TakerBuyQuoteVolume) || math.IsInf(lastRaw.TakerBuyQuoteVolume, 0) {
				okRawVol = false
			} else {
				lastQV1h = lastRaw.QuoteVolume
				sumLast4QV := 0.0
				for _, rk := range closedRaw1h[nRaw1h-4 : nRaw1h] {
					sumLast4QV += rk.QuoteVolume
				}
				rvol1h = lastRaw.QuoteVolume / smaQV20h
				rvol4h = (sumLast4QV / 4.0) / smaQV20h
				takerBuyRatio1h = lastRaw.TakerBuyQuoteVolume / lastRaw.QuoteVolume

				maxRVOL4hPre = 0.0
				for lag := 0; lag <= ASMStage2ImpulseMaxLagHours; lag++ {
					s4 := 0.0
					for _, rk := range closedRaw1h[nRaw1h-4-lag : nRaw1h-lag] {
						s4 += rk.QuoteVolume
					}
					rvLag := (s4 / 4.0) / smaQVPre20h
					if rvLag > maxRVOL4hPre {
						maxRVOL4hPre = rvLag
					}
				}

				maxPrior3QV1h = closedRaw1h[nRaw1h-2].QuoteVolume
				for lag := 2; lag <= ASMStage2ImpulseMaxLagHours; lag++ {
					if qvLag := closedRaw1h[nRaw1h-1-lag].QuoteVolume; qvLag > maxPrior3QV1h {
						maxPrior3QV1h = qvLag
					}
				}

				if math.IsNaN(rvol1h) || math.IsInf(rvol1h, 0) ||
					math.IsNaN(rvol4h) || math.IsInf(rvol4h, 0) ||
					math.IsNaN(maxRVOL4hPre) || math.IsInf(maxRVOL4hPre, 0) ||
					math.IsNaN(takerBuyRatio1h) || math.IsInf(takerBuyRatio1h, 0) {
					okRawVol = false
				}
			}
		}
		if !okRawVol {
			addSuppression(sym, "", ReasonASMTakerBuyOrVolUnavailable,
				"closed raw 1h QuoteVolume/TakerBuyQuoteVolume (28h window) unavailable")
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
			addSuppression(sym, "", ReasonASMKline1hUnavailable, "degenerate 24h/prior20h high-low range")
			continue
		}
		amp24hPct := (hi24 - lo24) / lo24 * 100.0
		ampPrior20hPct := (hiPrior20 - loPrior20) / loPrior20 * 100.0
		volExp := atr14_1h / atr56_1h
		ema20_1h := ema20Series1h[n1h-1]
		ema20_1hLag4 := ema20Series1h[n1h-1-ASMStage2EMA20SlopeLagBars]
		lastBar1h := closed1h[n1h-1]
		close1hLast := lastBar1h.Close
		barRange1h := lastBar1h.High - lastBar1h.Low

		// Basis dislocation hygiene (§1: |basis| <= 40 bps both sides)
		if math.Abs(basis) > ASMMaxAbsBasis {
			markReadyNow()
			addSuppression(sym, "", ReasonASMBasisDislocation,
				fmt.Sprintf("abs_basis=%.6f > %.4f", math.Abs(basis), ASMMaxAbsBasis))
			continue
		}

		// Direction-independent §3.1 Hard Disqualifiers (Evaluated First)
		dist1hEMA20ATR := math.Abs(close1hLast-ema20_1h) / atr14_1h
		if amp24hPct > ASMExhaustMaxAmp24Pct || dist1hEMA20ATR > ASMExhaustMaxDist1hATR {
			markReadyNow()
			addSuppression(sym, "", ReasonASMExhaustionVeto,
				fmt.Sprintf("amp24=%.2f%% dist1h_ema20_atr=%.2f", amp24hPct, dist1hEMA20ATR))
			continue
		}

		// Candidate leg selection (Long requires chg_24h >= +6%, Short <= -6%)
		var dir string
		isShort := false
		if chg24h >= ASMStage1LongMinChg24Pct {
			dir = "long"
		} else if chg24h <= ASMStage1ShortMaxChg24Pct {
			dir = "short"
			isShort = true
		} else {
			markReadyNow()
			addSuppression(sym, "", ReasonASMDormantChg24,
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
			if basis <= ASMShortMinBasisExclusive {
				markReadyNow()
				addSuppression(sym, "short", ReasonRouteShortSqueezeHazard,
					fmt.Sprintf("mark_last_basis=%.6f <= %.6f", basis, ASMShortMinBasisExclusive))
				continue
			}
		}

		// §2 BTC Secondary Macro Guards (M1 Counter-Regime RS on rs_24h & rs_6h + Acute 1h Shock Breaker)
		rs24h := chg24h - btcState.Chg24hPct
		rs6h := chg6h - btcState.Chg6hPct
		rs4h := chg4h - btcState.Chg4hPct
		if !isShort {
			if btcState.Regime == TP1BTCRegimeDown &&
				(rs24h < ASMCounterRegimeRS24AbsMin || rs6h < ASMCounterRegimeRS6AbsMin) {
				markReadyNow()
				addSuppression(sym, "long", ReasonASMBTCMacroVeto,
					fmt.Sprintf("long in BTC down failed M1 RS escalation: rs24=%+.2f%% rs6=%+.2f%%", rs24h, rs6h))
				continue
			}
			if btcState.Chg1hPct <= -ASMBTC1hShockAbsPct ||
				btcState.Chg1hPct <= -ASMBTC1hShockATRMult*btcState.ATR14_1hPct {
				markReadyNow()
				addSuppression(sym, "long", ReasonASMBTCMacroVeto,
					fmt.Sprintf("acute BTC 1h down-shock veto: btc_chg_1h=%+.2f%% btc_atr14_pct=%.2f%%",
						btcState.Chg1hPct, btcState.ATR14_1hPct))
				continue
			}
		} else {
			if btcState.Regime == TP1BTCRegimeUp &&
				(rs24h > -ASMCounterRegimeRS24AbsMin || rs6h > -ASMCounterRegimeRS6AbsMin) {
				markReadyNow()
				addSuppression(sym, "short", ReasonASMBTCMacroVeto,
					fmt.Sprintf("short in BTC up failed M1 RS escalation: rs24=%+.2f%% rs6=%+.2f%%", rs24h, rs6h))
				continue
			}
			if btcState.Chg1hPct >= ASMBTC1hShockAbsPct ||
				btcState.Chg1hPct >= ASMBTC1hShockATRMult*btcState.ATR14_1hPct {
				markReadyNow()
				addSuppression(sym, "short", ReasonASMBTCMacroVeto,
					fmt.Sprintf("acute BTC 1h up-shock veto: btc_chg_1h=%+.2f%% btc_atr14_pct=%.2f%%",
						btcState.Chg1hPct, btcState.ATR14_1hPct))
				continue
			}
		}

		// M2 true body-exterior opposing wick ratio on 1h[-1]
		var trueOppWick1h float64
		if barRange1h > 0 {
			if !isShort {
				trueOppWick1h = (lastBar1h.High - math.Max(lastBar1h.Open, lastBar1h.Close)) / barRange1h
			} else {
				trueOppWick1h = (math.Min(lastBar1h.Open, lastBar1h.Close) - lastBar1h.Low) / barRange1h
			}
		}

		// §3.1 Directional Hard Disqualifiers (Evaluated First — Any Hit Rejects)
		if !isShort {
			if chg24h > ASMExhaustLongMaxChg24Pct || chg4h > ASMExhaustLongMaxChg4Pct || rsi14_1h > ASMExhaustLongMaxRSI1h {
				markReadyNow()
				addSuppression(sym, "long", ReasonASMExhaustionVeto,
					fmt.Sprintf("long return/RSI exhaustion: chg24=%+.2f%% chg4=%+.2f%% rsi14=%.2f", chg24h, chg4h, rsi14_1h))
				continue
			}
		} else {
			if chg24h < ASMExhaustShortMinChg24Pct || chg4h < ASMExhaustShortMinChg4Pct || rsi14_1h < ASMExhaustShortMinRSI1h {
				markReadyNow()
				addSuppression(sym, "short", ReasonASMExhaustionVeto,
					fmt.Sprintf("short return/RSI exhaustion: chg24=%+.2f%% chg4=%+.2f%% rsi14=%.2f", chg24h, chg4h, rsi14_1h))
				continue
			}
		}
		// Climax capitulation: RVOL_1h >= 5.0 && (oi_chg_1h <= -0.020 || true_opp_wick_1h > 0.45)
		if rvol1h >= ASMClimaxMinRVOL1h && (oiChg1h <= ASMClimaxMaxOIChg1h || trueOppWick1h > ASMClimaxMaxTrueOppWick1h) {
			markReadyNow()
			addSuppression(sym, dir, ReasonASMExhaustionVeto,
				fmt.Sprintf("climax capitulation: rvol1h=%.2f oi1h=%+.4f true_opp_wick1h=%.3f", rvol1h, oiChg1h, trueOppWick1h))
			continue
		}
		// Trailing 3h un-reclaimed pinbar: any b in 1h[-3..-1] has body-exterior opposing wick >= 1.50*ATR14_1h
		// with Close_1h[-1] < b.High (long) or Close_1h[-1] > b.Low (short).
		pinbarVeto := false
		for _, b := range closed1h[n1h-ASMPinbarLookback1hBars : n1h] {
			if !isShort {
				upperWick := b.High - math.Max(b.Open, b.Close)
				if upperWick >= ASMPinbarWickATR1hMult*atr14_1h && close1hLast < b.High {
					pinbarVeto = true
					break
				}
			} else {
				lowerWick := math.Min(b.Open, b.Close) - b.Low
				if lowerWick >= ASMPinbarWickATR1hMult*atr14_1h && close1hLast > b.Low {
					pinbarVeto = true
					break
				}
			}
		}
		if pinbarVeto {
			markReadyNow()
			addSuppression(sym, dir, ReasonASMExhaustionVeto, "trailing 3h un-reclaimed >=1.50*ATR14_1h opposing pinbar")
			continue
		}
		// Crowding veto (Stage-1/global bounds checked first; Stage-2 tightens to +/-3 bps)
		if !isShort {
			if curSnap.FundingRate >= ASMCrowdStage1AbsFunding || (globalLS-topLSPos) >= ASMCrowdMaxOpposingLSDiff {
				markReadyNow()
				addSuppression(sym, "long", ReasonASMExhaustionVeto,
					fmt.Sprintf("long crowding veto: funding=%.6f global_minus_top_ls=%+.3f", curSnap.FundingRate, globalLS-topLSPos))
				continue
			}
		} else {
			if curSnap.FundingRate <= -ASMCrowdStage1AbsFunding {
				markReadyNow()
				addSuppression(sym, "short", ReasonRouteShortSqueezeHazard,
					fmt.Sprintf("funding_rate=%.6f <= %.6f", curSnap.FundingRate, -ASMCrowdStage1AbsFunding))
				continue
			}
			if (topLSPos - globalLS) >= ASMCrowdShortMaxOpposingLSDiff {
				markReadyNow()
				addSuppression(sym, "short", ReasonASMExhaustionVeto,
					fmt.Sprintf("short crowding veto: top_minus_global_ls=%+.3f", topLSPos-globalLS))
				continue
			}
		}

		// Precompute whether all 5 bars 1h[-5..-1] closed in direction (for Pass-2 staircase check).
		all5Dir1h := true
		for _, b := range closed1h[n1h-ASMStaircaseDirBars1h : n1h] {
			if (!isShort && !(b.Close > b.Open)) || (isShort && !(b.Close < b.Open)) {
				all5Dir1h = false
				break
			}
		}

		// Compute M1 max directional 6h impulse across lag k in {0, 1, 2, 3}:
		// chg_6h(t-k) = (Close_1h[-1-k] / Close_1h[-7-k] - 1) * 100
		sSign := 1.0
		if isShort {
			sSign = -1.0
		}
		maxDirChg6h := math.Inf(-1)
		for lag := 0; lag <= ASMStage2ImpulseMaxLagHours; lag++ {
			cEnd := closed1h[n1h-1-lag].Close
			cStart := closed1h[n1h-7-lag].Close
			if cEnd > 0 && cStart > 0 {
				dirRet6 := sSign * ((cEnd/cStart - 1.0) * 100.0)
				if dirRet6 > maxDirChg6h {
					maxDirChg6h = dirRet6
				}
			}
		}

		// §3.2 Stage 1 IGNITION vs §3.3 Stage 2 ACCELERATION (M1)
		var rpos24 float64
		if !isShort {
			rpos24 = (close1hLast - lo24) / (hi24 - lo24)
		} else {
			rpos24 = (hi24 - close1hLast) / (hi24 - lo24)
		}

		stage := 0
		minOI4hS1 := ASMStage1MinOIChg4h
		if isShort {
			minOI4hS1 = ASMShortMinOIChg
		}
		stage1Common := amp24hPct >= ASMStage1MinAmp24Pct && amp24hPct <= ASMStage1MaxAmp24Pct &&
			(ampPrior20hPct <= ASMStage1MaxPrior20AmpPct || (volExp >= ASMStage1MinVolExp && volExp <= ASMStage1MaxVolExp)) &&
			(rvol1h >= ASMStage1MinRVOL1h || rvol4h >= ASMStage1MinRVOL4h) &&
			oiChg4h >= minOI4hS1 &&
			rpos24 >= ASMStage1MinRPos24
		if stage1Common {
			if !isShort {
				if chg24h >= ASMStage1LongMinChg24Pct && chg24h <= ASMStage1LongMaxChg24Pct &&
					chg4h >= ASMStage1MinDirChg4Pct && chg4h <= ASMStage1MaxDirChg4Pct &&
					rs4h >= ASMStage1MinAbsRS4Pct {
					stage = ASMStageIgnition
				}
			} else {
				if chg24h >= ASMStage1ShortMinChg24Pct && chg24h <= ASMStage1ShortMaxChg24Pct &&
					chg4h >= -ASMStage1MaxDirChg4Pct && chg4h <= -ASMStage1MinDirChg4Pct &&
					rs4h <= -ASMStage1MinAbsRS4Pct {
					stage = ASMStageIgnition
				}
			}
		}

		if stage == 0 {
			// M1 Two-Phase Impulse-Memory (k in 0..3) vs Pullback-Retention (t)
			minOI6hS2 := ASMStage2LongMinOIChg6h
			if isShort {
				minOI6hS2 = ASMShortMinOIChg
			}
			impulseOK := maxRVOL4hPre >= ASMStage2MinImpulseRVOL4hPre &&
				maxDirChg6h >= ASMStage2MinImpulseDirChg6Pct &&
				oiChg6h >= minOI6hS2
			pullbackVolOK := lastQV1h <= maxPrior3QV1h
			stage2Common := volExp >= ASMStage2MinVolExp && volExp <= ASMStage2MaxVolExp &&
				impulseOK &&
				pullbackVolOK &&
				rpos24 >= ASMStage2MinRPos24
			if stage2Common {
				if !isShort {
					bandA := chg24h > ASMStage2LongBandAMinChg24Ex && chg24h <= ASMStage2LongMaxChg24 &&
						amp24hPct >= ASMStage2BandAMinAmp24Pct && amp24hPct <= ASMStage2MaxAmp24Pct
					bandB := amp24hPct > ASMStage2BandBMinAmp24Excl && amp24hPct <= ASMStage2MaxAmp24Pct &&
						chg24h >= ASMStage2LongBandBMinChg24 && chg24h <= ASMStage2LongMaxChg24
					if (bandA || bandB) &&
						close1hLast >= ema20_1h && ema20_1h > ema20_1hLag4 &&
						chg4h >= ASMStage2LongMinChg4 && chg4h <= ASMStage2LongMaxChg4 &&
						rs24h >= ASMStage2MinAbsRS24Pct {
						if curSnap.FundingRate >= ASMCrowdStage2AbsFunding {
							markReadyNow()
							addSuppression(sym, "long", ReasonASMExhaustionVeto,
								fmt.Sprintf("stage2 long funding_rate=%.6f >= %.6f", curSnap.FundingRate, ASMCrowdStage2AbsFunding))
							continue
						}
						stage = ASMStageAcceleration
					}
				} else {
					bandA := chg24h >= ASMStage2ShortMinChg24 && chg24h < ASMStage2ShortBandAMaxChg24Ex &&
						amp24hPct >= ASMStage2BandAMinAmp24Pct && amp24hPct <= ASMStage2MaxAmp24Pct
					bandB := amp24hPct > ASMStage2BandBMinAmp24Excl && amp24hPct <= ASMStage2MaxAmp24Pct &&
						chg24h >= ASMStage2ShortMinChg24 && chg24h <= ASMStage2ShortBandBMaxChg24
					if (bandA || bandB) &&
						close1hLast <= ema20_1h && ema20_1h < ema20_1hLag4 &&
						chg4h >= ASMStage2ShortMinChg4 && chg4h <= ASMStage2ShortMaxChg4 &&
						rs24h <= -ASMStage2MinAbsRS24Pct {
						if curSnap.FundingRate <= -ASMCrowdStage2AbsFunding {
							markReadyNow()
							addSuppression(sym, "short", ReasonASMExhaustionVeto,
								fmt.Sprintf("stage2 short funding_rate=%.6f <= %.6f", curSnap.FundingRate, -ASMCrowdStage2AbsFunding))
							continue
						}
						stage = ASMStageAcceleration
					}
				}
			}
		}

		if stage == 0 {
			markReadyNow()
			addSuppression(sym, dir, ReasonASMStageNotMatched,
				fmt.Sprintf("neither Stage1 Ignition nor Stage2 Acceleration matched (chg24=%+.2f%% chg4=%+.2f%% maxDirChg6=%+.2f%% amp24=%.2f%% rvol1h=%.2f rvol4h=%.2f maxRvol4hPre=%.2f oi4h=%+.4f oi6h=%+.4f)",
					chg24h, chg4h, maxDirChg6h, amp24hPct, rvol1h, rvol4h, maxRVOL4hPre, oiChg4h, oiChg6h))
			continue
		}

		// §4.1 / §4.2 Pass-1 1h + OI + M2 Dual-Horizon Flow trigger preconditions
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

		nf4hAligned := (!isShort && nf4h > 0) || (isShort && nf4h < 0)
		nf1hAligned := (!isShort && nf1h > 0) || (isShort && nf1h < 0)

		trigB1hCoreOK := false
		if barRange1h > 0 && range12hOK && trueOppWick1h <= ASMTrigBMaxTrueOppWick1h && oiChg1h >= ASMTrigBMinOIChg1h {
			if !isShort {
				trigB1hCoreOK = chg1h >= ASMTrigBLongMinChg1hPct && chg1h <= ASMTrigBLongMaxChg1hPct &&
					close1hLast >= ema20_1h &&
					rsi14_1h <= ASMTrigBLongMaxRSI1h &&
					takerBuyRatio1h >= ASMTrigBLongMinTakerBuy1h
			} else {
				trigB1hCoreOK = chg1h >= ASMTrigBShortMinChg1hPct && chg1h <= ASMTrigBShortMaxChg1hPct &&
					close1hLast <= ema20_1h &&
					rsi14_1h >= ASMTrigBShortMinRSI1h &&
					takerBuyRatio1h <= ASMTrigBShortMaxTakerBuy1h
			}
		}

		trigB1hOK := false
		needFlow1hForTrigB := false
		if trigB1hCoreOK {
			if nf4hAligned || (okFlow1h && nf1hAligned) {
				trigB1hOK = true
			} else if !nf4hAligned && !okFlow1h {
				needFlow1hForTrigB = true
			}
		}

		trigA1hPossible := false
		if stage == ASMStageIgnition && barRange1h > 0 {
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
			if bodyEff1h >= ASMTrigAMinBodyEff1h && trueOppWick1h <= ASMTrigAMaxTrueOppWick1h {
				if !isShort {
					trigA1hPossible = close1hLast > hiPrior12 &&
						chg1h >= ASMTrigAMinDirChg1hPct && chg1h <= ASMTrigAMaxDirChg1hPct &&
						rsi14_1h <= ASMTrigALongMaxRSI1h &&
						takerBuyRatio1h >= ASMTrigALongMinTakerBuy1h &&
						nf4h > 0
				} else {
					trigA1hPossible = close1hLast < loPrior12 &&
						chg1h >= -ASMTrigAMaxDirChg1hPct && chg1h <= -ASMTrigAMinDirChg1hPct &&
						rsi14_1h >= ASMTrigAShortMinRSI1h &&
						takerBuyRatio1h <= ASMTrigAShortMaxTakerBuy1h &&
						nf4h < 0
				}
			}
		}

		if !trigB1hOK {
			if !trigA1hPossible {
				if needFlow1hForTrigB {
					addSuppression(sym, dir, ReasonRouteFlowBucketShortage,
						fmt.Sprintf("closed_flow_buckets_1h=%d < %d for Trigger B M2 1h flow fallback", nf1hBuckets, ASMMinFlowBuckets1h))
					continue
				}
				markReadyNow()
				addSuppression(sym, dir, ReasonASMTrig1hNotMatched,
					fmt.Sprintf("1h/flow trigger gates not matched (stage=%d chg1h=%+.2f%% true_opp_wick1h=%.3f tbr1h=%.3f nf4h=%+.0f nf1h=%+.0f)",
						stage, chg1h, trueOppWick1h, takerBuyRatio1h, nf4h, nf1h))
				continue
			}
			// >= 10/12 closed 5m buckets in [evalHour-1h, evalHour) required when Trigger A evaluates net_flow_1h.
			if !okFlow1h {
				addSuppression(sym, dir, ReasonRouteFlowBucketShortage,
					fmt.Sprintf("closed_flow_buckets_1h=%d < %d for Trigger A net_flow_1h", nf1hBuckets, ASMMinFlowBuckets1h))
				continue
			}
			if !nf1hAligned {
				markReadyNow()
				addSuppression(sym, dir, ReasonASMTrig1hNotMatched,
					fmt.Sprintf("Trigger A net_flow_1h=%+.2f unaligned for %s", nf1h, dir))
				continue
			}
		}

		// Hour-anchored 12h same-direction & 8h opposite-direction whipsaw cooldowns (§5)
		if cdBlocked, cdDetail := checkASMCooldown(out.NextCooldowns, sym, dir, evalHour); cdBlocked {
			markReadyNow()
			addSuppression(sym, dir, ReasonRouteCooldownActive, cdDetail)
			continue
		}

		atr14Pct := (atr14_1h / close1hLast) * 100.0
		expScore := computeAmpExpScore(isShort, chg4h, atr14Pct, rvol4h, oiChg4h, amp24hPct)

		pass1ByDir[dir] = append(pass1ByDir[dir], asmPass1Survivor{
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
			chg6h:           chg6h,
			maxDirChg6h:     maxDirChg6h,
			chg24h:          chg24h,
			rs4h:            rs4h,
			rs6h:            rs6h,
			rs24h:           rs24h,
			amp24hPct:       amp24hPct,
			rvol1h:          rvol1h,
			rvol4h:          rvol4h,
			maxRVOL4hPre:    maxRVOL4hPre,
			oiChg1h:         oiChg1h,
			oiChg4h:         oiChg4h,
			oiChg6h:         oiChg6h,
			trueOppWick1h:   trueOppWick1h,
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

	markSurvivorReady := func(c *asmPass1Survivor, ready bool) {
		if ready {
			dataReadyN++
			if c.inTargetCohort {
				targetReadyN++
			}
		}
	}

	// Pass-1 -> Pass-2 Top-8 per-direction ExpScore ranking, M3 15m reclaim & M4 24x4h RoomR (§1, §4, §5)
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
			if rank >= ASMPass1TopKPerDir {
				markSurvivorReady(c, true)
				addSuppression(c.sym, c.dir, ReasonASMPass1Top8Cap,
					fmt.Sprintf("pass1 %s rank=%d > top-%d 15m fetch budget (exp_score=%.4f)",
						c.dir, rank+1, ASMPass1TopKPerDir, c.expScore))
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
					TargetR:                ASMLadderTP1R,
					QuoteVolume24h:         c.curSnap.QuoteVolume24h,
					OpenInterestValueUSD:   &oiCopy,
					FundingRate:            c.curSnap.FundingRate,
					FundingKnown:           c.curSnap.FundingKnown,
					ExitMode:               store.RouteExitModeAmpLadderTrailV1,
					TimeExitHours:          ASMFixedTimeExitHours,
					MakerEntry:             store.DefaultBucketMakerEntry(e.BucketID()),
					VetoMode:               store.RouteVetoModePureVeto,
				})
				continue
			}

			// Pass-2: validate closed 15m bars (>= 20 contiguous trailing bars) & 24x4h HTF bars
			closed15m := filterClosedKlineBars(c.symIn.Bars15m, fifteenMinMs, evalHour)
			m15 := len(closed15m)
			ok15m := m15 >= ASMMin15mBars
			if ok15m {
				for k := 0; k < ASMMin15mBars; k++ {
					wantTs := evalHourMs - int64(ASMMin15mBars-k)*fifteenMinMs
					if closed15m[m15-ASMMin15mBars+k].Time != wantTs {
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
			roomDist, roomUnbounded, htfBarsOK := computeASM4hOpposingRoom(
				closed4h, evalHour, c.curSnap.LastPrice, c.isShort,
			)

			if !ok15m {
				markSurvivorReady(c, false)
				addSuppression(c.sym, c.dir, ReasonASMKline15mUnavailable,
					"closed 15m kline window (>=20 contiguous bars) or EMA20/ATR14 unavailable")
				continue
			}
			if !htfBarsOK {
				markSurvivorReady(c, false)
				addSuppression(c.sym, c.dir, ReasonASMHTFStructUnavailable,
					"insufficient or misaligned closed 4h (>=24) klines for M4 macro fractal RoomR")
				continue
			}

			// §3.1 Pass-2 15m Hard Disqualifiers (Evaluated First; Stage-2 M3 ceiling 2.20 ATR15m)
			maxDist15mExhaust := ASMExhaustStage1MaxDist15mATR
			if c.stage == ASMStageAcceleration {
				maxDist15mExhaust = ASMExhaustStage2MaxDist15mATR
			}
			if math.Abs(dist15mATR) > maxDist15mExhaust {
				markSurvivorReady(c, true)
				addSuppression(c.sym, c.dir, ReasonASMExhaustionVeto,
					fmt.Sprintf("15m overextension |dist_ema20_15m_atr|=%.3f > %.2f (stage=%d)",
						math.Abs(dist15mATR), maxDist15mExhaust, c.stage))
				continue
			}
			if c.all5Dir1h {
				anyTouched := false
				for j := m15 - ASMStaircaseLookback15mBars; j < m15; j++ {
					if !c.isShort {
						if closed15m[j].Low <= ema20Series15m[j]+ASMStaircaseTouchATR15mMult*atr14_15m {
							anyTouched = true
							break
						}
					} else {
						if closed15m[j].High >= ema20Series15m[j]-ASMStaircaseTouchATR15mMult*atr14_15m {
							anyTouched = true
							break
						}
					}
				}
				if !anyTouched {
					markSurvivorReady(c, true)
					addSuppression(c.sym, c.dir, ReasonASMExhaustionVeto,
						"5x1h directional staircase with zero 15m[-20..-1] touches within 0.50*ATR14_15m of EMA20_15m")
					continue
				}
			}

			// §4 Entry Triggers: Evaluate Trigger B (M3 pullback_reclaim) FIRST in Stage 1 & Stage 2;
			// evaluate Trigger A (continuation) ONLY in Stage 1 if Trigger B did not fire.
			n1h := len(c.closed1h)
			entryMode := 0
			var pbExtreme float64

			if c.trigB1hOK {
				win6_15m := closed15m[m15-ASMTrigBLookback15mBars : m15]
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

				c1 := closed15m[m15-1]
				c2 := closed15m[m15-2]
				c3 := closed15m[m15-3]
				e1 := ema20Series15m[m15-1]
				e2 := ema20Series15m[m15-2]
				e3 := ema20Series15m[m15-3]

				if range12h > 0 {
					if !c.isShort {
						touchOK := pbLow <= e1+ASMTrigBTouchATR15mMult*atr14_15m
						retraceOK := (hi6 - pbLow) <= ASMTrigBMaxRetrace12hRatio*range12h
						reclaimOK := c1.Close > e1 &&
							(c1.Close > c1.Open ||
								(c2.Close > e2 && c2.Close > c2.Open) ||
								(c3.Close > e3 && c3.Close > c3.Open && c2.Close > e2))
						distOK := dist15mATR > 0.0 && dist15mATR <= ASMTrigBMaxAbsDist15mATR
						if touchOK && retraceOK && reclaimOK && distOK {
							entryMode = ASMEntryPullbackReclaim
							pbExtreme = pbLow
						}
					} else {
						touchOK := pbHigh >= e1-ASMTrigBTouchATR15mMult*atr14_15m
						retraceOK := (pbHigh - lo6) <= ASMTrigBMaxRetrace12hRatio*range12h
						rejectOK := c1.Close < e1 &&
							(c1.Close < c1.Open ||
								(c2.Close < e2 && c2.Close < c2.Open) ||
								(c3.Close < e3 && c3.Close < c3.Open && c2.Close < e2))
						distOK := dist15mATR >= -ASMTrigBMaxAbsDist15mATR && dist15mATR < 0.0
						if touchOK && retraceOK && rejectOK && distOK {
							entryMode = ASMEntryPullbackReclaim
							pbExtreme = pbHigh
						}
					}
				}
			}

			if entryMode == 0 && c.stage == ASMStageIgnition && c.trigA1hPossible {
				distOK := false
				if !c.isShort {
					distOK = dist15mATR >= ASMTrigALongMinDist15mATR && dist15mATR <= ASMTrigALongMaxDist15mATR
				} else {
					distOK = dist15mATR >= ASMTrigAShortMinDist15mATR && dist15mATR <= ASMTrigAShortMaxDist15mATR
				}
				if distOK {
					if !c.okFlow1h {
						markSurvivorReady(c, false)
						addSuppression(c.sym, c.dir, ReasonRouteFlowBucketShortage,
							fmt.Sprintf("closed_flow_buckets_1h=%d < %d for Trigger A net_flow_1h", c.nf1hBuckets, ASMMinFlowBuckets1h))
						continue
					}
					flow1hAligned := (!c.isShort && c.nf1h > 0) || (c.isShort && c.nf1h < 0)
					if flow1hAligned {
						entryMode = ASMEntryContinuation
					}
				}
			}

			// All required Pass-1 and Pass-2 causal data domains are ready.
			markSurvivorReady(c, true)

			if entryMode == 0 {
				addSuppression(c.sym, c.dir, ReasonASMTrig15mNotMatched,
					fmt.Sprintf("no entry trigger fired (stage=%d dist15m_atr=%+.3f)", c.stage, dist15mATR))
				continue
			}

			// §5 Stop Distance (1R), Stop-Width Corridor [2.0%, 10.0%], and M4 24x4h RoomR >= 1.50
			entryRef := c.curSnap.LastPrice
			var stopDist float64
			if entryMode == ASMEntryPullbackReclaim {
				if (!c.isShort && entryRef <= pbExtreme) || (c.isShort && entryRef >= pbExtreme) {
					addSuppression(c.sym, c.dir, ReasonRouteInvalidStopGeometry,
						fmt.Sprintf("entry_ref=%.6g not beyond 15m pullback extreme=%.6g", entryRef, pbExtreme))
					continue
				}
				structDist := math.Abs(entryRef-pbExtreme) + ASMTrigBStopATR15mPadMult*atr14_15m
				stopDist = math.Max(structDist, ASMTrigBStopATR1hFloorMult*c.atr14_1h)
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
				structDist := math.Abs(entryRef-impExt) + ASMTrigAStopATR1hPadMult*c.atr14_1h
				stopDist = math.Max(structDist, ASMTrigAStopATR1hFloorMult*c.atr14_1h)
			}

			stopPct := stopDist / entryRef
			if stopPct > ASMMaxStopPct {
				addSuppression(c.sym, c.dir, ReasonRouteStopWidthExceeded,
					fmt.Sprintf("stop_pct=%.2f%% > %.1f%% ceiling", stopPct*100, ASMMaxStopPct*100))
				continue
			}
			if stopPct < ASMMinStopPct {
				addSuppression(c.sym, c.dir, ReasonRouteInvalidStopGeometry,
					fmt.Sprintf("stop_pct=%.2f%% < %.1f%% floor", stopPct*100, ASMMinStopPct*100))
				continue
			}

			var stopLoss, takeProfit float64
			if !c.isShort {
				stopLoss = entryRef - stopDist
				takeProfit = entryRef + ASMLadderTP1R*stopDist
			} else {
				stopLoss = entryRef + stopDist
				takeProfit = entryRef - ASMLadderTP1R*stopDist
			}
			if stopLoss <= 0 || takeProfit <= 0 {
				addSuppression(c.sym, c.dir, ReasonRouteInvalidStopGeometry, "non-positive stop_loss or take_profit")
				continue
			}

			roomRVal := ASMUnboundedRoomRSentinel
			roomRDisplay := "unbounded"
			if !roomUnbounded {
				roomR := roomDist / stopDist
				if roomR < ASMMinRoomR4h {
					addSuppression(c.sym, c.dir, ReasonASMInsufficientRoomR,
						fmt.Sprintf("room_r_4h=%.3f < %.2f", roomR, ASMMinRoomR4h))
					continue
				}
				roomRVal = roomR
				roomRDisplay = fmt.Sprintf("%.3fR", roomR)
			}

			if !in.DeferATR {
				out.NextCooldowns[P47CooldownKey(c.sym, c.dir)] = evalTime
			}

			stageDisplay := "ignition"
			if c.stage == ASMStageAcceleration {
				stageDisplay = "acceleration"
			}
			entryDisplay := "continuation"
			if entryMode == ASMEntryPullbackReclaim {
				entryDisplay = "pullback_reclaim"
			}

			// 19-Key Fixed Deterministic features_json Order:
			features := []RouteFeatureKV{
				{Key: "stage", Value: float64(c.stage), Display: stageDisplay},
				{Key: "entry_mode", Value: float64(entryMode), Display: entryDisplay},
				{Key: "exp_score", Value: c.expScore, Display: fmt.Sprintf("%.4f", c.expScore)},
				{Key: "btc_regime", Value: encodeTP1BTCRegimeNumeric(btcState.Regime), Display: btcState.Regime},
				{Key: "amp_24h_pct", Value: c.amp24hPct, Display: fmt.Sprintf("%.2f%%", c.amp24hPct), Unit: "pct"},
				{Key: "chg_1h", Value: c.chg1h, Display: fmt.Sprintf("%+.2f%%", c.chg1h), Unit: "pct"},
				{Key: "chg_4h", Value: c.chg4h, Display: fmt.Sprintf("%+.2f%%", c.chg4h), Unit: "pct"},
				{Key: "max_dir_chg_6h", Value: c.maxDirChg6h, Display: fmt.Sprintf("%+.2f%%", c.maxDirChg6h), Unit: "pct"},
				{Key: "chg_24h", Value: c.chg24h, Display: fmt.Sprintf("%+.2f%%", c.chg24h), Unit: "pct"},
				{Key: "rs_6h_vs_btc", Value: c.rs6h, Display: fmt.Sprintf("%+.2f%%", c.rs6h), Unit: "pct"},
				{Key: "rvol_1h", Value: c.rvol1h, Display: fmt.Sprintf("%.2fx", c.rvol1h), Unit: "x"},
				{Key: "rvol_4h", Value: c.rvol4h, Display: fmt.Sprintf("%.2fx", c.rvol4h), Unit: "x"},
				{Key: "max_rvol_4h_pre", Value: c.maxRVOL4hPre, Display: fmt.Sprintf("%.2fx", c.maxRVOL4hPre), Unit: "x"},
				{Key: "oi_delta_4h", Value: c.oiChg4h, Display: fmt.Sprintf("%+.2f%%", c.oiChg4h*100), Unit: "ratio"},
				{Key: "oi_delta_6h", Value: c.oiChg6h, Display: fmt.Sprintf("%+.2f%%", c.oiChg6h*100), Unit: "ratio"},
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
				TargetR:                ASMLadderTP1R,
				BTCRegime:              btcState.Regime,
				QuoteVolume24h:         c.curSnap.QuoteVolume24h,
				OpenInterestValueUSD:   &oiValCopy,
				FundingRate:            c.curSnap.FundingRate,
				FundingKnown:           c.curSnap.FundingKnown,
				ExitMode:               store.RouteExitModeAmpLadderTrailV1,
				TimeExitHours:          ASMFixedTimeExitHours,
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
