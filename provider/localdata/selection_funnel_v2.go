package localdata

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"nofx/store"
)

// ============================================================================
// Revised AI500 Directional Regime Funnel — Stage 0 + Stage 1
//
// Authoritative specification: AI500-FUNNEL-OPUS-REVIEW-0101.md §5
// (superseding AI500-FUNNEL-DESIGN-0101.md where they differ).
//
// ALL THRESHOLDS BELOW ARE [UNVALIDATED] STARTING VALUES requiring historical
// replay calibration (W_cal) and out-of-sample shadow verification (W_OOS).
//
// Default selection_mode is "legacy": when FunnelV2Mode is false, none of this
// code runs and system_config state is never touched.
// ============================================================================

const (
	// Stage 0 regime labels.
	FunnelRegimeUP   = "UP"
	FunnelRegimeDOWN = "DOWN"
	FunnelRegimeCHOP = "CHOP"

	// Stage 1 directional archetype tags (never uses legacy oversold_bounce).
	PatternFunnelLong        = "funnel_long"
	PatternShortDowntrend    = "short_downtrend"
	PatternShortDistribution = "short_distribution"

	// FunnelV2SystemConfigKey persists Stage 0/1 hysteresis & cooldowns across
	// restarts when selection_mode == "funnel".
	FunnelV2SystemConfigKey = "localdata.ai500_funnel_v2_state"

	// Stage 0 breadth thresholds on the $5M eligible universe [UNVALIDATED].
	funnelV2BreadthMinQuoteVol = 5_000_000.0 // [UNVALIDATED] Opus §2.1: $5M breadth universe
	funnelV2UpB4Entry          = 0.65        // [UNVALIDATED] B4 >= 0.65
	funnelV2UpB4Exit           = 0.60        // [UNVALIDATED] hysteresis exit threshold
	funnelV2UpB1Min            = 0.50        // [UNVALIDATED] B1 >= 0.50
	funnelV2UpM4Min            = 0.80        // [UNVALIDATED] M4 >= +0.8%
	funnelV2UpM1Min            = 0.0         // [UNVALIDATED] raw UP requires M1 > 0%
	funnelV2UpB1Exit           = 0.50        // [UNVALIDATED] confirmed UP exits toward CHOP when B1 < 0.50 && M1 < 0%
	funnelV2UpM1Exit           = 0.0         // [UNVALIDATED] confirmed UP exits toward CHOP when B1 < 0.50 && M1 < 0%
	funnelV2DownB4Entry        = 0.35        // [UNVALIDATED] B4 <= 0.35
	funnelV2DownB4Exit         = 0.40        // [UNVALIDATED] hysteresis exit threshold
	funnelV2DownB1Max          = 0.50        // [UNVALIDATED] B1 <= 0.50
	funnelV2DownM4Max          = -0.80       // [UNVALIDATED] M4 <= -0.8%
	funnelV2DownM1Max          = 0.0         // [UNVALIDATED] raw DOWN requires M1 < 0%
	funnelV2DownB1Exit         = 0.50        // [UNVALIDATED] confirmed DOWN exits toward CHOP when B1 > 0.50 && M1 > 0%
	funnelV2DownM1Exit         = 0.0         // [UNVALIDATED] confirmed DOWN exits toward CHOP when B1 > 0.50 && M1 > 0%
	funnelV2RegimeSwitchCycles = 2           // [UNVALIDATED] 2 consecutive cycles to switch

	// Causal historical snapshot windows [UNVALIDATED].
	funnelV2Snap1hMinAge = 30 * time.Minute
	funnelV2Snap1hMaxAge = 90 * time.Minute
	funnelV2Snap4hMinAge = 195 * time.Minute // 3h15m [UNVALIDATED]
	funnelV2Snap4hMaxAge = 285 * time.Minute // 4h45m [UNVALIDATED]
	funnelV2ClockJitter  = 150 * time.Second // half of 5m cadence for SnapshotsAsOf

	// Stage 1 common hygiene thresholds [UNVALIDATED] (Opus §5.2).
	funnelV2EnterQuoteVol    = 10_000_000.0 // [UNVALIDATED] $10M entry liquidity floor
	funnelV2HoldQuoteVol     = 8_000_000.0  // [UNVALIDATED] $8M maintenance liquidity floor
	funnelV2MinTurnoverRatio = 0.30         // [UNVALIDATED] QuoteVol24h / OIVal >= 0.30
	funnelV2MaxAbsBasis      = 0.0040       // [UNVALIDATED] |Mark - Last| / Mark <= 40 bps
	funnelV2Amp24Min         = 5.0          // [UNVALIDATED] 24h range >= 5%
	funnelV2Amp24Max         = 60.0         // [UNVALIDATED] 24h range <= 60%

	// Stage 1 Long corridor thresholds [UNVALIDATED] (Opus §5.2; CHOP uses same mom4h/CLV-floor/TBR gates as UP, mom24 floor symmetric to shorts).
	funnelV2LongMom4hEnterMin  = 0.8    // [UNVALIDATED] +0.8%
	funnelV2LongMom4hHoldMin   = 0.6    // [UNVALIDATED] +0.6% (25% hysteresis buffer)
	funnelV2LongMom4hMax       = 18.0   // [UNVALIDATED] +18.0%
	funnelV2LongRel4hEnterMin  = 1.0    // [UNVALIDATED] mom4h - M4 >= +1.0% in CHOP/DOWN
	funnelV2LongRel4hHoldMin   = 0.75   // [UNVALIDATED] +0.75% maintenance
	funnelV2LongMom1hMin       = -1.5   // [UNVALIDATED] -1.5%
	funnelV2LongMom1hMax       = 5.0    // [UNVALIDATED] +5.0%
	funnelV2LongMom24Min       = -25.0  // [UNVALIDATED] >= -25.0% (no positive sign gate; symmetric to shorts for early reversal)
	funnelV2LongMom24Max       = 35.0   // [UNVALIDATED] <= +35.0% (top-3 gainers excluded)
	funnelV2LongCLVMin         = 0.55   // [UNVALIDATED] >= 0.55
	funnelV2LongCLVMaxNonUp    = 0.92   // [UNVALIDATED] <= 0.92 in CHOP/DOWN (unbounded in UP)
	funnelV2LongFunding8hMax   = 0.0005 // [UNVALIDATED] < +0.05% / 8h
	funnelV2LongFlowTrapTBRMax = 0.44   // [UNVALIDATED] veto when mom1h > 0 && TakerBuyShare_1h < 0.44

	// Stage 1 Short corridor thresholds [UNVALIDATED] (Opus §5.2).
	funnelV2ShortMom4hMin         = -18.0   // [UNVALIDATED] -18.0%
	funnelV2ShortMom4hEnterMax    = -0.8    // [UNVALIDATED] -0.8%
	funnelV2ShortMom4hHoldMax     = -0.6    // [UNVALIDATED] -0.6% (25% hysteresis buffer)
	funnelV2ShortRel4hEnterMax    = -1.0    // [UNVALIDATED] mom4h - M4 <= -1.0% in CHOP/UP
	funnelV2ShortRel4hHoldMax     = -0.75   // [UNVALIDATED] -0.75% maintenance
	funnelV2ShortMom1hMin         = -4.0    // [UNVALIDATED] -4.0%
	funnelV2ShortMom1hMax         = 1.0     // [UNVALIDATED] +1.0%
	funnelV2ShortMom24Min         = -25.0   // [UNVALIDATED] >= -25.0% (no negative sign cap!)
	funnelV2ShortDistMom24Min     = 8.0     // [UNVALIDATED] mom24 >= +8.0% -> short_distribution
	funnelV2ShortDistMom4hMax     = -1.5    // [UNVALIDATED] distribution extra: mom4h <= -1.5%
	funnelV2ShortDistCLVMax       = 0.75    // [UNVALIDATED] distribution extra: CLV <= 0.75
	funnelV2ShortDownCLVMax       = 0.50    // [UNVALIDATED] downtrend CLV <= 0.50 (no floor in DOWN)
	funnelV2ShortDownCLVMinNonDn  = 0.08    // [UNVALIDATED] downtrend CLV >= 0.08 in CHOP/UP
	funnelV2ShortFunding8hMin     = -0.0005 // [UNVALIDATED] > -0.05% / 8h
	funnelV2ShortBasisMin         = -0.0030 // [UNVALIDATED] (Mark - Last)/Mark > -30 bps
	funnelV2ShortAbsorbTBRMin     = 0.56    // [UNVALIDATED] veto when mom1h < 0 && TakerBuyShare_1h > 0.56
	funnelV2ShortDistMaxSlots     = 3       // [UNVALIDATED] <= 3 short_distribution slots per pool (DOWN / ungated / shadow)
	funnelV2ChopShortDistMaxSlots = 0       // [UNVALIDATED] short_distribution live quota closed/shadow-only in CHOP (FUNNEL-BACKTEST-0101 §3.2 & §7.2: CHOP p_res 25.0% [1W/3L])

	// ReachScore(amp24) trapezoid anchors [UNVALIDATED] (Opus §5.2).
	funnelV2ReachMinAmp      = 5.0
	funnelV2ReachPlateauLow  = 8.0
	funnelV2ReachPlateauHigh = 25.0
	funnelV2ReachMaxAmp      = 50.0

	// Stage 1 pool depth, counter-trend probe quotas & anti-churn hysteresis [UNVALIDATED] (Opus §2.3, §5.2 + FUNNEL-REBACKTEST-0101 §0.3/§4.1).
	funnelV2TrendAutoDepth        = store.DefaultFunnelTrendPoolDepth // 12 [UNVALIDATED] UP/DOWN trend side (UP 12L/6S, DOWN 6L/12S)
	funnelV2ChopAutoDepth         = store.DefaultFunnelChopPoolDepth  // 6  [UNVALIDATED] per side in CHOP (1L/1S)
	funnelV2ProbeAutoDepth        = store.DefaultFunnelChopPoolDepth  // 6  [UNVALIDATED] UP/DOWN counter-trend probe side Stage 1 pool depth
	funnelV2CounterProbeSendQuota = 1                                 // [UNVALIDATED] counter-trend Stage 2 probe send slots when total send quota >= 2
	funnelV2ProbeMinTotalQuota    = 2                                 // [UNVALIDATED] minimum total Stage 2 send quota required to reserve a counter-trend probe slot
	funnelV2ShadowEvalDepth       = 12                                // shadow always records top 12/side
	funnelV2MinTenureCycles       = 3                                 // 15m [UNVALIDATED]
	funnelV2ExitDebounceCycles    = 2                                 // 10m [UNVALIDATED]
	funnelV2HardReverse1hPct      = -2.0                              // d*mom1h < -2% bypasses min-tenure
	funnelV2PostStopCooldown      = 3 * time.Hour                     // 3h [UNVALIDATED]
	funnelV2FlipSideCooldown      = 1 * time.Hour                     // 1h [UNVALIDATED]
	funnelV2StateMaxGap           = 30 * time.Minute
)

// Stage0RegimeResult captures one 5m round's market breadth classification
// (Opus §5.1). Recorded on every cycle regardless of whether regime gating is on.
type Stage0RegimeResult struct {
	Regime           string   `json:"regime"`     // confirmed regime: "UP" | "DOWN" | "CHOP"
	RawRegime        string   `json:"raw_regime"` // pre-hysteresis single-round classification
	B4               float64  `json:"b4"`         // share of $5M universe with mom4h > 0
	B1               float64  `json:"b1"`         // share of $5M universe with mom1h > 0
	M4               float64  `json:"m4"`         // median mom4h (%) across $5M universe
	M1               float64  `json:"m1"`         // median mom1h (%) across $5M universe
	EligibleCount    int      `json:"eligible_count"`
	Valid4hCount     int      `json:"valid_4h_count"`
	Valid1hCount     int      `json:"valid_1h_count"`
	DegradedNo4hSnap bool     `json:"degraded_no_4h_snap,omitempty"`
	BTCMom4h         *float64 `json:"btc_mom4h,omitempty"`
	RegimeGateActive bool     `json:"regime_gate_active"`
}

// Summary formats a compact diagnostic string for logs and CandidateMeta.
func (r Stage0RegimeResult) Summary() string {
	if r.DegradedNo4hSnap {
		return fmt.Sprintf("%s(degraded_no_4h_snap,B1=%.2f,M1=%+.2f%%,N=%d)",
			r.Regime, r.B1, r.M1, r.EligibleCount)
	}
	return fmt.Sprintf("%s(raw=%s,B4=%.2f,B1=%.2f,M4=%+.2f%%,M1=%+.2f%%,N=%d)",
		r.Regime, r.RawRegime, r.B4, r.B1, r.M4, r.M1, r.Valid4hCount)
}

// FunnelShadowClosedCoin records a Stage 1 candidate from an arm that was
// closed for live routing (either by Stage 0 regime gating or side config),
// preserving full shadow accounting in every regime (Opus §2.3, §6.1 D7).
type FunnelShadowClosedCoin struct {
	Coin   SelectedCoin `json:"coin"`
	Reason string       `json:"reason"`
}

// FunnelRoundReport bundles Stage 0 breadth, Stage 1 live pools, and Stage 1
// shadow pools for both arms on one snapshot round.
type FunnelRoundReport struct {
	RoundAt           time.Time                `json:"round_at"`
	Stage0            Stage0RegimeResult       `json:"stage0"`
	LongDepth         int                      `json:"long_depth"`
	ShortDepth        int                      `json:"short_depth"`
	LongSendQuota     int                      `json:"long_send_quota"`
	ShortSendQuota    int                      `json:"short_send_quota"`
	TotalSendQuota    int                      `json:"total_send_quota"`
	LongPassCount     int                      `json:"long_pass_count"`
	ShortPassCount    int                      `json:"short_pass_count"`
	LiveCoins         []SelectedCoin           `json:"live_coins"`
	ShadowLongPool    []SelectedCoin           `json:"shadow_long_pool"`
	ShadowShortPool   []SelectedCoin           `json:"shadow_short_pool"`
	ShadowClosedCoins []FunnelShadowClosedCoin `json:"shadow_closed_coins,omitempty"`
}

// FunnelPoolMemberState tracks one incumbent's tenure and soft-fail streak.
type FunnelPoolMemberState struct {
	Symbol       string    `json:"symbol"`
	Side         string    `json:"side"`
	Archetype    string    `json:"archetype"`
	EnteredAt    time.Time `json:"entered_at"`
	TenureCycles int       `json:"tenure_cycles"`
	FailStreak   int       `json:"fail_streak"`
	LastScore    float64   `json:"last_score"`
}

// FunnelV2State persists Stage 0 regime hysteresis, Stage 1 incumbent tenure,
// flip-side cooldowns, and post-stop (symbol, side) cooldowns.
type FunnelV2State struct {
	Version           int                              `json:"version"`
	LastRoundAt       time.Time                        `json:"last_round_at"`
	ConfirmedRegime   string                           `json:"confirmed_regime"`
	PendingRegime     string                           `json:"pending_regime,omitempty"`
	PendingStreak     int                              `json:"pending_streak,omitempty"`
	LongMembers       map[string]FunnelPoolMemberState `json:"long_members,omitempty"`
	ShortMembers      map[string]FunnelPoolMemberState `json:"short_members,omitempty"`
	ExitAt            map[string]time.Time             `json:"exit_at,omitempty"`             // "SYMBOL:side" -> exit time
	StopCooldownUntil map[string]time.Time             `json:"stop_cooldown_until,omitempty"` // "SYMBOL:side" -> unlock time
}

func newFunnelV2State() *FunnelV2State {
	return &FunnelV2State{
		Version:           1,
		LongMembers:       make(map[string]FunnelPoolMemberState),
		ShortMembers:      make(map[string]FunnelPoolMemberState),
		ExitAt:            make(map[string]time.Time),
		StopCooldownUntil: make(map[string]time.Time),
	}
}

func (s *FunnelV2State) ensureMaps() {
	if s.LongMembers == nil {
		s.LongMembers = make(map[string]FunnelPoolMemberState)
	}
	if s.ShortMembers == nil {
		s.ShortMembers = make(map[string]FunnelPoolMemberState)
	}
	if s.ExitAt == nil {
		s.ExitAt = make(map[string]time.Time)
	}
	if s.StopCooldownUntil == nil {
		s.StopCooldownUntil = make(map[string]time.Time)
	}
}

// RecordStopLoss registers a 3h post-stop freeze on (symbol, side) (Design §2.4).
func (s *FunnelV2State) RecordStopLoss(symbol, side string, stoppedAt time.Time) {
	if s == nil {
		return
	}
	s.ensureMaps()
	sym := NormalizeSymbol(symbol)
	sd := strings.ToLower(strings.TrimSpace(side))
	if sym == "" || (sd != "long" && sd != "short") {
		return
	}
	if stoppedAt.IsZero() {
		stoppedAt = time.Now().UTC()
	}
	key := sym + ":" + sd
	until := stoppedAt.UTC().Add(funnelV2PostStopCooldown)
	if cur, ok := s.StopCooldownUntil[key]; !ok || until.After(cur) {
		s.StopCooldownUntil[key] = until
	}
	if sd == "long" {
		delete(s.LongMembers, sym)
	} else {
		delete(s.ShortMembers, sym)
	}
}

func (s *FunnelV2State) pruneExpired(now time.Time) {
	if s == nil || now.IsZero() {
		return
	}
	for k, exp := range s.StopCooldownUntil {
		if !now.Before(exp) {
			delete(s.StopCooldownUntil, k)
		}
	}
	for k, ex := range s.ExitAt {
		if now.Sub(ex) > 2*funnelV2FlipSideCooldown {
			delete(s.ExitAt, k)
		}
	}
}

// FunnelV2FlowFacts holds causally bounded (ts <= roundAt) flow metrics for Stage 1.
type FunnelV2FlowFacts struct {
	TakerBuyShare1h *float64
	VolAccel1h      *float64 // (QuoteVol_1h * 24) / QuoteVol_24h
	LSDivergence    *float64 // TopLSPosition - GlobalLSAccount
	NetFlow1hUSD    *float64
	NetFlow4hUSD    *float64
}

// ReachScore computes the trapezoid amplitude reachability score in [0, 1]
// per Opus Review §5.2 [UNVALIDATED]:
//   - 1.0 when amp24 in [8%, 25%]
//   - linear 0 -> 1 across [5%, 8%)
//   - linear 1 -> 0 across (25%, 50%]
//   - 0.0 outside [5%, 50%]
func ReachScore(amp24Pct float64) float64 {
	if math.IsNaN(amp24Pct) || math.IsInf(amp24Pct, 0) {
		return 0
	}
	switch {
	case amp24Pct < funnelV2ReachMinAmp || amp24Pct > funnelV2ReachMaxAmp:
		return 0
	case amp24Pct < funnelV2ReachPlateauLow:
		return (amp24Pct - funnelV2ReachMinAmp) / (funnelV2ReachPlateauLow - funnelV2ReachMinAmp)
	case amp24Pct <= funnelV2ReachPlateauHigh:
		return 1.0
	default:
		return (funnelV2ReachMaxAmp - amp24Pct) / (funnelV2ReachMaxAmp - funnelV2ReachPlateauHigh)
	}
}

func medianFloat64(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := make([]float64, len(vals))
	copy(cp, vals)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return 0.5 * (cp[mid-1] + cp[mid])
}

// ComputeStage0Regime evaluates raw Stage 0 market breadth from the $5M
// eligible snapshot universe and causal 1h/4h deltas (Opus §2.3, §5.1).
func ComputeStage0Regime(current []SymbolSnapshot, priceDelta1hPct, priceDelta4hPct map[string]float64, regimeGateActive bool) Stage0RegimeResult {
	res := Stage0RegimeResult{
		Regime:           FunnelRegimeCHOP,
		RawRegime:        FunnelRegimeCHOP,
		B1:               0.5,
		RegimeGateActive: regimeGateActive,
	}
	var vals4h, vals1h []float64
	pos4h, pos1h := 0, 0

	for _, s := range current {
		if NormalizeSymbol(s.Symbol) == "BTCUSDT" {
			if m4, ok := priceDelta4hPct[s.Symbol]; ok && !math.IsNaN(m4) && !math.IsInf(m4, 0) {
				v := m4
				res.BTCMom4h = &v
			} else if m4, ok := priceDelta4hPct["BTCUSDT"]; ok && !math.IsNaN(m4) && !math.IsInf(m4, 0) {
				v := m4
				res.BTCMom4h = &v
			}
		}
		if s.LastPrice <= 0 || s.QuoteVolume < funnelV2BreadthMinQuoteVol {
			continue
		}
		res.EligibleCount++
		if m1, ok := priceDelta1hPct[s.Symbol]; ok && !math.IsNaN(m1) && !math.IsInf(m1, 0) {
			vals1h = append(vals1h, m1)
			if m1 > 0 {
				pos1h++
			}
		}
		if m4, ok := priceDelta4hPct[s.Symbol]; ok && !math.IsNaN(m4) && !math.IsInf(m4, 0) {
			vals4h = append(vals4h, m4)
			if m4 > 0 {
				pos4h++
			}
		}
	}

	res.Valid1hCount = len(vals1h)
	res.Valid4hCount = len(vals4h)
	if len(vals1h) > 0 {
		res.B1 = float64(pos1h) / float64(len(vals1h))
		res.M1 = medianFloat64(vals1h)
	}
	if len(vals4h) == 0 {
		res.DegradedNo4hSnap = true
		return res
	}
	res.B4 = float64(pos4h) / float64(len(vals4h))
	res.M4 = medianFloat64(vals4h)

	// Design choice for M1 in raw classification [UNVALIDATED]:
	// Require conjunctive signed 1h median confirmation (M1 > 0 for raw UP,
	// M1 < 0 for raw DOWN) directly in stateless raw evaluation. This keeps
	// ComputeStage0Regime pure and symmetric while ensuring an M1 sign flip
	// against the 4h trend (including on the even-N B1 == 0.50 tie boundary or
	// flat M1 == 0 median) immediately breaks raw trend into CHOP without adding
	// extra magnitude parameters.
	switch {
	case res.B4 >= funnelV2UpB4Entry && res.B1 >= funnelV2UpB1Min && res.M4 >= funnelV2UpM4Min && res.M1 > funnelV2UpM1Min:
		res.RawRegime = FunnelRegimeUP
	case res.B4 <= funnelV2DownB4Entry && res.B1 <= funnelV2DownB1Max && res.M4 <= funnelV2DownM4Max && res.M1 < funnelV2DownM1Max:
		res.RawRegime = FunnelRegimeDOWN
	default:
		res.RawRegime = FunnelRegimeCHOP
	}
	res.Regime = res.RawRegime
	return res
}

// advanceStage0RegimeHysteresis applies the 2-cycle regime switch debounce,
// widened 0.60 / 0.40 4h exit bands (Opus §2.3, §5.1), and 1h breadth+momentum
// reversal exit conditions [UNVALIDATED] so confirmed trend exits to CHOP within
// 2 cycles when 1h flips against the confirmed trend (DOWN exits on B1 > 0.50 &&
// M1 > 0; UP exits on B1 < 0.50 && M1 < 0) even while 4h B4/M4 lag behind.
func advanceStage0RegimeHysteresis(state *FunnelV2State, roundAt time.Time, raw Stage0RegimeResult) Stage0RegimeResult {
	if state == nil {
		return raw
	}
	if raw.DegradedNo4hSnap {
		state.ConfirmedRegime = FunnelRegimeCHOP
		state.PendingRegime = ""
		state.PendingStreak = 0
		raw.Regime = FunnelRegimeCHOP
		return raw
	}
	// Cold start or stale >30m outage gap initializes directly to RawRegime.
	if state.ConfirmedRegime == "" || (!state.LastRoundAt.IsZero() && !roundAt.IsZero() && roundAt.Sub(state.LastRoundAt) > funnelV2StateMaxGap) {
		state.ConfirmedRegime = raw.RawRegime
		state.PendingRegime = ""
		state.PendingStreak = 0
		raw.Regime = state.ConfirmedRegime
		return raw
	}
	// Idempotent within the same 5m snapshot round.
	if !roundAt.IsZero() && roundAt.Equal(state.LastRoundAt) {
		raw.Regime = state.ConfirmedRegime
		return raw
	}

	desired := raw.RawRegime
	switch state.ConfirmedRegime {
	case FunnelRegimeUP:
		upExit1h := raw.B1 < funnelV2UpB1Exit && raw.M1 < funnelV2UpM1Exit
		if raw.RawRegime == FunnelRegimeDOWN {
			desired = FunnelRegimeDOWN
		} else if !upExit1h && raw.B4 >= funnelV2UpB4Exit && raw.M4 > 0 {
			desired = FunnelRegimeUP
		} else {
			desired = FunnelRegimeCHOP
		}
	case FunnelRegimeDOWN:
		downExit1h := raw.B1 > funnelV2DownB1Exit && raw.M1 > funnelV2DownM1Exit
		if raw.RawRegime == FunnelRegimeUP {
			desired = FunnelRegimeUP
		} else if !downExit1h && raw.B4 <= funnelV2DownB4Exit && raw.M4 < 0 {
			desired = FunnelRegimeDOWN
		} else {
			desired = FunnelRegimeCHOP
		}
	default: // CHOP
		desired = raw.RawRegime
	}

	if desired == state.ConfirmedRegime {
		state.PendingRegime = ""
		state.PendingStreak = 0
	} else if state.PendingRegime == desired {
		state.PendingStreak++
		if state.PendingStreak >= funnelV2RegimeSwitchCycles {
			state.ConfirmedRegime = desired
			state.PendingRegime = ""
			state.PendingStreak = 0
		}
	} else if state.ConfirmedRegime != FunnelRegimeCHOP && state.PendingRegime != "" {
		// Both the prior pending regime and current desired regime exit the
		// confirmed trend (one is CHOP, the other is the opposite trend).
		// Count consecutive non-trend cycles toward exiting to CHOP so an
		// accelerating reversal (e.g. CHOP -> UP while confirmed DOWN) still
		// exits the stale trend within 2 cycles instead of resetting the streak.
		state.PendingStreak++
		if state.PendingStreak >= funnelV2RegimeSwitchCycles {
			state.ConfirmedRegime = FunnelRegimeCHOP
			if desired != FunnelRegimeCHOP {
				state.PendingRegime = desired
				state.PendingStreak = 1
			} else {
				state.PendingRegime = ""
				state.PendingStreak = 0
			}
		} else {
			state.PendingRegime = FunnelRegimeCHOP
		}
	} else {
		state.PendingRegime = desired
		state.PendingStreak = 1
		if state.PendingStreak >= funnelV2RegimeSwitchCycles {
			state.ConfirmedRegime = desired
			state.PendingRegime = ""
			state.PendingStreak = 0
		}
	}
	raw.Regime = state.ConfirmedRegime
	return raw
}

// ResolveFunnelStage1Quotas computes per-side live Stage 1 pool depths from
// regime, funnel_long_enabled, funnel_short_enabled, funnel_regime_gate, and
// funnel_pool_depth (Opus §2.3, §5.2 + FUNNEL-REBACKTEST-0101 §0.3/§4.1):
//   - UP keeps trend longs at 12 and counter-trend probe shorts at 6 auto (12L / 6S).
//   - DOWN keeps counter-trend probe longs at 6 and trend shorts at 12 auto (6L / 12S).
//   - CHOP keeps 6L / 6S auto (-> 1L/1S Stage 2 quota).
func ResolveFunnelStage1Quotas(regime string, longEnabled, shortEnabled, regimeGate bool, customDepth int) (longDepth, shortDepth int) {
	depthFor := func(auto int) int {
		if customDepth > 0 {
			if customDepth > store.MaxFunnelPoolDepth {
				return store.MaxFunnelPoolDepth
			}
			return customDepth
		}
		return auto
	}

	if regimeGate {
		switch regime {
		case FunnelRegimeUP:
			if longEnabled {
				longDepth = depthFor(funnelV2TrendAutoDepth)
			}
			if shortEnabled {
				shortDepth = depthFor(funnelV2ProbeAutoDepth)
			}
		case FunnelRegimeDOWN:
			if longEnabled {
				longDepth = depthFor(funnelV2ProbeAutoDepth)
			}
			if shortEnabled {
				shortDepth = depthFor(funnelV2TrendAutoDepth)
			}
		default: // CHOP
			if longEnabled {
				longDepth = depthFor(funnelV2ChopAutoDepth)
			}
			if shortEnabled {
				shortDepth = depthFor(funnelV2ChopAutoDepth)
			}
		}
		return longDepth, shortDepth
	}

	// Regime gate OFF: regime is still logged, and never closes an enabled side.
	auto := funnelV2TrendAutoDepth
	if regime == FunnelRegimeCHOP {
		auto = funnelV2ChopAutoDepth
	}
	if longEnabled {
		longDepth = depthFor(auto)
	}
	if shortEnabled {
		shortDepth = depthFor(auto)
	}
	return longDepth, shortDepth
}

// ResolveFunnelSendQuotas computes per-side and total Stage 2 send-to-LLM
// quotas from regime, enabled sides, regimeGate, Stage 1 customDepth, and
// customSendQuota (clamped to [0, store.MaxFunnelSendQuota], i.e. 0..8),
// capped by the Stage 1 per-side pool depth:
//   - Auto quota decision (customSendQuota == 0, default total = store.DefaultFunnelTrendPromptCap = 2):
//     we preserve the default total budget of 2 by applying the same >=2 probe split
//     (1 trend + 1 counter-trend probe when both sides are enabled; 2 trend if counter-trend side is disabled):
//   - gated UP:   1L / 1S (2L / 0S if short disabled)
//   - gated DOWN: 1L / 1S (0L / 2S if long disabled)
//   - gated CHOP: 1L / 1S
//   - ungated mixed: 4 total merged by score; ungated single-side: 2
//   - customSendQuota == 1 (trend side only, no counter-trend probe):
//   - gated UP:   min(1, longPool) L / 0S
//   - gated DOWN: 0L / min(1, shortPool) S
//   - gated CHOP: min(1, longPool) L + min(1, shortPool) S
//   - customSendQuota == N (2..8):
//   - gated UP:   min(N-1, longPool) L + min(1, shortPool) S (or min(N, longPool) L / 0S if short disabled)
//   - gated DOWN: min(1, longPool) L + min(N-1, shortPool) S (or 0L / min(N, shortPool) S if long disabled)
//   - gated CHOP: min(ceil(N/2), longPool) L + min(ceil(N/2), shortPool) S
//   - ungated mixed: min(N, longPool+shortPool) total merged by score;
//     ungated single-side: min(N, sidePool)
func ResolveFunnelSendQuotas(
	regime string,
	longEnabled, shortEnabled, regimeGate bool,
	customDepth, customSendQuota int,
) (longQuota, shortQuota, totalQuota int, mergeByScoreOnly bool) {
	if !longEnabled && !shortEnabled {
		return 0, 0, 0, false
	}
	if customSendQuota < 0 {
		customSendQuota = 0
	}
	if customSendQuota > store.MaxFunnelSendQuota {
		customSendQuota = store.MaxFunnelSendQuota
	}

	longPool, shortPool := ResolveFunnelStage1Quotas(regime, longEnabled, shortEnabled, regimeGate, customDepth)

	if regimeGate {
		totalWant := store.DefaultFunnelTrendPromptCap
		chopWant := store.DefaultFunnelChopPromptCap
		if customSendQuota > 0 {
			totalWant = customSendQuota
			chopWant = (customSendQuota + 1) / 2
		}
		switch regime {
		case FunnelRegimeUP:
			probeWant := 0
			if shortEnabled && totalWant >= funnelV2ProbeMinTotalQuota {
				probeWant = funnelV2CounterProbeSendQuota
			}
			trendWant := totalWant - probeWant
			if longEnabled {
				longQuota = min(trendWant, longPool)
			}
			if shortEnabled {
				shortQuota = min(probeWant, shortPool)
			}
		case FunnelRegimeDOWN:
			probeWant := 0
			if longEnabled && totalWant >= funnelV2ProbeMinTotalQuota {
				probeWant = funnelV2CounterProbeSendQuota
			}
			trendWant := totalWant - probeWant
			if longEnabled {
				longQuota = min(probeWant, longPool)
			}
			if shortEnabled {
				shortQuota = min(trendWant, shortPool)
			}
		default: // CHOP
			if longEnabled {
				longQuota = min(chopWant, longPool)
			}
			if shortEnabled {
				shortQuota = min(chopWant, shortPool)
			}
		}
		totalQuota = longQuota + shortQuota
		return longQuota, shortQuota, totalQuota, false
	}

	// Regime gate OFF: enabled sides stay open; mixed mode merges purely by score.
	if longEnabled && shortEnabled {
		want := store.DefaultFunnelUngatedPromptCap
		if customSendQuota > 0 {
			want = customSendQuota
		}
		totalQuota = min(want, longPool+shortPool)
		longQuota = min(totalQuota, longPool)
		shortQuota = min(totalQuota, shortPool)
		return longQuota, shortQuota, totalQuota, true
	}
	want := store.DefaultFunnelTrendPromptCap
	if customSendQuota > 0 {
		want = customSendQuota
	}
	if longEnabled {
		longQuota = min(want, longPool)
		return longQuota, 0, longQuota, false
	}
	shortQuota = min(want, shortPool)
	return 0, shortQuota, shortQuota, false
}

type funnelV2CandidateRaw struct {
	snap       SymbolSnapshot
	symbol     string
	side       string // "long" | "short"
	archetype  string
	amp24      float64
	clv        float64
	hasCLV     bool
	funding8h  float64
	mom24      float64
	mom4h      *float64
	mom1h      *float64
	volAccel1h *float64
	tbr1h      *float64
	lsDiv      *float64
	netflow1h  *float64
	entryPass  bool // met strict entry thresholds
	holdPass   bool // met incumbent maintenance thresholds
	score      float64
}

func funding8hEquivalent(symbol string, rawRate float64) float64 {
	hours := FundingIntervalHours(symbol)
	if hours <= 0 {
		hours = DefaultFundingIntervalHours
	}
	return rawRate * (8.0 / float64(hours))
}

func snapshotBasisFraction(s SymbolSnapshot) (float64, bool) {
	if s.MarkPrice <= 0 || s.LastPrice <= 0 {
		return 0, false
	}
	return (s.MarkPrice - s.LastPrice) / s.MarkPrice, true
}

func passesFunnelV2CommonHygiene(s SymbolSnapshot, oiFloor, minQuoteVol float64) (amp24, clv float64, hasCLV bool, ok bool) {
	if s.LastPrice <= 0 || s.QuoteVolume < minQuoteVol {
		return 0, 0, false, false
	}
	if oiFloor > 0 && s.OpenInterestVal != nil && *s.OpenInterestVal < oiFloor {
		return 0, 0, false, false
	}
	if s.OpenInterestVal != nil && *s.OpenInterestVal > 0 {
		if s.QuoteVolume / *s.OpenInterestVal < funnelV2MinTurnoverRatio {
			return 0, 0, false, false
		}
	}
	if basis, hasBasis := snapshotBasisFraction(s); hasBasis {
		if math.Abs(basis) > funnelV2MaxAbsBasis {
			return 0, 0, false, false
		}
	}
	amp24 = (s.HighPrice - s.LowPrice) / s.LastPrice * 100.0
	if math.IsNaN(amp24) || amp24 < funnelV2Amp24Min || amp24 > funnelV2Amp24Max {
		return 0, 0, false, false
	}
	clv, hasCLV = snapshotCLV(s)
	return amp24, clv, hasCLV, true
}

func evalFunnelV2LongCorridor(
	s SymbolSnapshot,
	stage0 Stage0RegimeResult,
	oiFloor float64,
	isTopGainer bool,
	mom4h, mom1h *float64,
	flow *FunnelV2FlowFacts,
	isHold bool,
) (funnelV2CandidateRaw, bool) {
	minQV := funnelV2EnterQuoteVol
	mom4Min := funnelV2LongMom4hEnterMin
	rel4Min := funnelV2LongRel4hEnterMin
	if isHold {
		minQV = funnelV2HoldQuoteVol
		mom4Min = funnelV2LongMom4hHoldMin
		rel4Min = funnelV2LongRel4hHoldMin
	}
	amp24, clv, hasCLV, ok := passesFunnelV2CommonHygiene(s, oiFloor, minQV)
	if !ok || isTopGainer {
		return funnelV2CandidateRaw{}, false
	}
	if s.PriceChangePct < funnelV2LongMom24Min || s.PriceChangePct > funnelV2LongMom24Max {
		return funnelV2CandidateRaw{}, false
	}
	if !stage0.DegradedNo4hSnap {
		if mom4h == nil || *mom4h < mom4Min || *mom4h > funnelV2LongMom4hMax {
			return funnelV2CandidateRaw{}, false
		}
		if stage0.Regime != FunnelRegimeUP {
			if (*mom4h - stage0.M4) < rel4Min {
				return funnelV2CandidateRaw{}, false
			}
		}
	} else if s.PriceChangePct < mom4Min {
		// Cold-start fallback when -4h snapshot does not exist yet.
		return funnelV2CandidateRaw{}, false
	}
	if mom1h != nil && (*mom1h < funnelV2LongMom1hMin || *mom1h > funnelV2LongMom1hMax) {
		return funnelV2CandidateRaw{}, false
	}
	if !hasCLV || clv < funnelV2LongCLVMin {
		return funnelV2CandidateRaw{}, false
	}
	if stage0.Regime != FunnelRegimeUP && clv > funnelV2LongCLVMaxNonUp {
		return funnelV2CandidateRaw{}, false
	}
	f8h := funding8hEquivalent(s.Symbol, s.FundingRate)
	if f8h >= funnelV2LongFunding8hMax {
		return funnelV2CandidateRaw{}, false
	}
	// Order-flow trap veto: mom1h > 0 while 1h active taker buying is depleted (< 0.44).
	if flow != nil && flow.TakerBuyShare1h != nil && mom1h != nil && *mom1h > 0 && *flow.TakerBuyShare1h < funnelV2LongFlowTrapTBRMax {
		return funnelV2CandidateRaw{}, false
	}

	out := funnelV2CandidateRaw{
		snap:      s,
		symbol:    NormalizeSymbol(s.Symbol),
		side:      "long",
		archetype: PatternFunnelLong,
		amp24:     amp24,
		clv:       clv,
		hasCLV:    hasCLV,
		funding8h: f8h,
		mom24:     s.PriceChangePct,
		mom4h:     mom4h,
		mom1h:     mom1h,
	}
	if flow != nil {
		out.volAccel1h = flow.VolAccel1h
		out.tbr1h = flow.TakerBuyShare1h
		out.lsDiv = flow.LSDivergence
		out.netflow1h = flow.NetFlow1hUSD
	}
	return out, true
}

func evalFunnelV2ShortCorridor(
	s SymbolSnapshot,
	stage0 Stage0RegimeResult,
	oiFloor float64,
	mom4h, mom1h *float64,
	flow *FunnelV2FlowFacts,
	isHold bool,
) (funnelV2CandidateRaw, bool) {
	minQV := funnelV2EnterQuoteVol
	mom4Max := funnelV2ShortMom4hEnterMax
	rel4Max := funnelV2ShortRel4hEnterMax
	if isHold {
		minQV = funnelV2HoldQuoteVol
		mom4Max = funnelV2ShortMom4hHoldMax
		rel4Max = funnelV2ShortRel4hHoldMax
	}
	amp24, clv, hasCLV, ok := passesFunnelV2CommonHygiene(s, oiFloor, minQV)
	if !ok || !hasCLV {
		return funnelV2CandidateRaw{}, false
	}
	if s.PriceChangePct < funnelV2ShortMom24Min {
		return funnelV2CandidateRaw{}, false
	}
	archetype := PatternShortDowntrend
	if s.PriceChangePct >= funnelV2ShortDistMom24Min {
		archetype = PatternShortDistribution
	}

	if !stage0.DegradedNo4hSnap {
		if mom4h == nil || *mom4h < funnelV2ShortMom4hMin || *mom4h > mom4Max {
			return funnelV2CandidateRaw{}, false
		}
		if stage0.Regime != FunnelRegimeDOWN {
			if (*mom4h - stage0.M4) > rel4Max {
				return funnelV2CandidateRaw{}, false
			}
		}
		if archetype == PatternShortDistribution && *mom4h > funnelV2ShortDistMom4hMax {
			return funnelV2CandidateRaw{}, false
		}
	} else {
		// Cold-start fallback without 4h snapshot: distribution requires 4h rollover so only downtrend can pass.
		if archetype == PatternShortDistribution || s.PriceChangePct > mom4Max {
			return funnelV2CandidateRaw{}, false
		}
	}

	if mom1h != nil && (*mom1h < funnelV2ShortMom1hMin || *mom1h > funnelV2ShortMom1hMax) {
		return funnelV2CandidateRaw{}, false
	}

	if archetype == PatternShortDistribution {
		if clv > funnelV2ShortDistCLVMax {
			return funnelV2CandidateRaw{}, false
		}
	} else {
		if clv > funnelV2ShortDownCLVMax {
			return funnelV2CandidateRaw{}, false
		}
		if stage0.Regime != FunnelRegimeDOWN && clv < funnelV2ShortDownCLVMinNonDn {
			return funnelV2CandidateRaw{}, false
		}
	}

	f8h := funding8hEquivalent(s.Symbol, s.FundingRate)
	if f8h <= funnelV2ShortFunding8hMin {
		return funnelV2CandidateRaw{}, false
	}
	if basis, hasBasis := snapshotBasisFraction(s); hasBasis && basis <= funnelV2ShortBasisMin {
		return funnelV2CandidateRaw{}, false
	}
	// Absorption veto: mom1h < 0 while active taker buying absorbs sell flow (> 0.56).
	if flow != nil && flow.TakerBuyShare1h != nil && mom1h != nil && *mom1h < 0 && *flow.TakerBuyShare1h > funnelV2ShortAbsorbTBRMin {
		return funnelV2CandidateRaw{}, false
	}

	out := funnelV2CandidateRaw{
		snap:      s,
		symbol:    NormalizeSymbol(s.Symbol),
		side:      "short",
		archetype: archetype,
		amp24:     amp24,
		clv:       clv,
		hasCLV:    hasCLV,
		funding8h: f8h,
		mom24:     s.PriceChangePct,
		mom4h:     mom4h,
		mom1h:     mom1h,
	}
	if flow != nil {
		out.volAccel1h = flow.VolAccel1h
		out.tbr1h = flow.TakerBuyShare1h
		out.lsDiv = flow.LSDivergence
		out.netflow1h = flow.NetFlow1hUSD
	}
	return out, true
}

// candidateCrossPercentiles computes average-rank percentiles in (0, 1] across
// one side's passing candidate slice; unavailable values receive neutral 0.50.
func candidateCrossPercentiles(cands []funnelV2CandidateRaw, get func(funnelV2CandidateRaw) (float64, bool)) []float64 {
	out := make([]float64, len(cands))
	type entry struct {
		idx int
		val float64
	}
	entries := make([]entry, 0, len(cands))
	for i := range cands {
		if v, ok := get(cands[i]); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			entries = append(entries, entry{idx: i, val: v})
		} else {
			out[i] = 0.50
		}
	}
	if len(entries) == 0 {
		return out
	}
	sort.Slice(entries, func(a, b int) bool {
		if entries[a].val != entries[b].val {
			return entries[a].val < entries[b].val
		}
		return cands[entries[a].idx].symbol < cands[entries[b].idx].symbol
	})
	n := float64(len(entries))
	for start := 0; start < len(entries); {
		end := start + 1
		for end < len(entries) && entries[end].val == entries[start].val {
			end++
		}
		avgRank := (float64(start+1) + float64(end)) / 2.0
		pct := avgRank / n
		for k := start; k < end; k++ {
			out[entries[k].idx] = pct
		}
		start = end
	}
	return out
}

// scoreFunnelV2Side scores and sorts one side's passing candidates per Opus §5.2:
//   - Trend side (UP longs / DOWN shorts):
//     S = 0.50*Pct(d*mom4h) + 0.20*Pct(d*(mom1h - M1)) + 0.20*Pct(vol_accel_1h) + 0.10*ReachScore
//   - CHOP (and counter-trend shadow pool):
//     S = 0.50*Pct(d*(mom4h - M4)/amp24) + 0.20*Pct(d*(mom1h - M1)) + 0.20*Pct(vol_accel_1h) + 0.10*ReachScore
func scoreFunnelV2Side(cands []funnelV2CandidateRaw, side string, stage0 Stage0RegimeResult) {
	if len(cands) == 0 {
		return
	}
	d := 1.0
	isTrendSide := stage0.Regime == FunnelRegimeUP
	if side == "short" {
		d = -1.0
		isTrendSide = stage0.Regime == FunnelRegimeDOWN
	}

	pctPrimary := candidateCrossPercentiles(cands, func(c funnelV2CandidateRaw) (float64, bool) {
		if c.mom4h == nil {
			if isTrendSide {
				return d * c.mom24, true
			}
			if c.amp24 <= 0 {
				return 0, false
			}
			return d * c.mom24 / c.amp24, true
		}
		if isTrendSide {
			return d * (*c.mom4h), true
		}
		if c.amp24 <= 0 {
			return 0, false
		}
		return d * (*c.mom4h - stage0.M4) / c.amp24, true
	})

	pctMom1h := candidateCrossPercentiles(cands, func(c funnelV2CandidateRaw) (float64, bool) {
		if c.mom1h == nil {
			return 0, false
		}
		return d * (*c.mom1h - stage0.M1), true
	})

	pctVolAccel := candidateCrossPercentiles(cands, func(c funnelV2CandidateRaw) (float64, bool) {
		if c.volAccel1h == nil {
			return 0, false
		}
		return *c.volAccel1h, true
	})

	for i := range cands {
		reach := ReachScore(cands[i].amp24)
		cands[i].score = 0.50*pctPrimary[i] + 0.20*pctMom1h[i] + 0.20*pctVolAccel[i] + 0.10*reach
	}

	sort.Slice(cands, func(a, b int) bool {
		if cands[a].score != cands[b].score {
			return cands[a].score > cands[b].score
		}
		return cands[a].symbol < cands[b].symbol
	})
}

func (c funnelV2CandidateRaw) toSelectedCoin(stage0 Stage0RegimeResult) SelectedCoin {
	var clvPtr *float64
	if c.hasCLV {
		v := c.clv
		clvPtr = &v
	}
	return SelectedCoin{
		Symbol:          c.symbol,
		Score:           c.score,
		Tags:            []string{c.archetype},
		Side:            c.side,
		Archetype:       c.archetype,
		Regime:          stage0.Regime,
		RegimeDetail:    stage0.Summary(),
		Mom24hPct:       c.mom24,
		Mom4hPct:        c.mom4h,
		Mom1hPct:        c.mom1h,
		Amp24Pct:        c.amp24,
		CLV24h:          clvPtr,
		Funding8hEquiv:  c.funding8h,
		TakerBuyShare1h: c.tbr1h,
		VolAccel1h:      c.volAccel1h,
		LSDivergence:    c.lsDiv,
		NetFlow1hUSD:    c.netflow1h,
	}
}

// selectSideWithQuotaAndHysteresis picks up to depth coins from scored candidates,
// enforcing the short_distribution sub-quota (distMaxSlots), rank buffer, min-tenure (3 cycles),
// exit debounce (2 cycles), and post-stop / flip-side cooldowns.
func selectSideWithQuotaAndHysteresis(
	scored []funnelV2CandidateRaw,
	bySymbolSnap map[string]SymbolSnapshot,
	priceDelta1hPct map[string]float64,
	flowMap map[string]*FunnelV2FlowFacts,
	oiFloor float64,
	side string,
	depth int,
	distMaxSlots int,
	stage0 Stage0RegimeResult,
	roundAt time.Time,
	state *FunnelV2State,
	mutateState bool,
) []SelectedCoin {
	if depth <= 0 {
		if mutateState && state != nil {
			// Opus §5.2: when a side is closed by regime switch, clear its live pool immediately.
			if side == "long" {
				state.LongMembers = make(map[string]FunnelPoolMemberState)
			} else {
				state.ShortMembers = make(map[string]FunnelPoolMemberState)
			}
		}
		return nil
	}

	isOnCooldown := func(sym, archetype string) bool {
		if state == nil || roundAt.IsZero() {
			return false
		}
		if until, ok := state.StopCooldownUntil[sym+":"+side]; ok && roundAt.Before(until) {
			return true
		}
		oppSide := "short"
		if side == "short" {
			oppSide = "long"
		}
		// Design §2.4: explicit short_distribution rollover is exempt from flip-side cooldown.
		if !(side == "short" && archetype == PatternShortDistribution) {
			if exAt, ok := state.ExitAt[sym+":"+oppSide]; ok && !roundAt.Before(exAt) && roundAt.Sub(exAt) < funnelV2FlipSideCooldown {
				return true
			}
		}
		return false
	}

	var prevMembers map[string]FunnelPoolMemberState
	if state != nil {
		if side == "long" {
			prevMembers = state.LongMembers
		} else {
			prevMembers = state.ShortMembers
		}
	}

	// Stateless or cold-pool fast path: pick top depth entry-passing candidates
	// respecting cooldowns and short_distribution <= distMaxSlots cap.
	if len(prevMembers) == 0 {
		out := make([]SelectedCoin, 0, min(depth, len(scored)))
		nextMembers := make(map[string]FunnelPoolMemberState)
		distUsed := 0
		for _, c := range scored {
			if len(out) >= depth {
				break
			}
			if !c.entryPass || isOnCooldown(c.symbol, c.archetype) {
				continue
			}
			if side == "short" && c.archetype == PatternShortDistribution && distUsed >= distMaxSlots {
				continue
			}
			if side == "short" && c.archetype == PatternShortDistribution {
				distUsed++
			}
			out = append(out, c.toSelectedCoin(stage0))
			if mutateState && state != nil {
				nextMembers[c.symbol] = FunnelPoolMemberState{
					Symbol:       c.symbol,
					Side:         side,
					Archetype:    c.archetype,
					EnteredAt:    roundAt,
					TenureCycles: 1,
					FailStreak:   0,
					LastScore:    c.score,
				}
			}
		}
		if mutateState && state != nil {
			if side == "long" {
				state.LongMembers = nextMembers
			} else {
				state.ShortMembers = nextMembers
			}
		}
		return out
	}

	// Stateful hysteresis path:
	// 1) Incumbents ranked within holdRankCap (depth + max(3, (depth+1)/2), e.g. Top 18 for depth 12)
	//    that pass holdPass keep priority.
	// 2) Incumbents failing soft corridor thresholds (not hard safety vetoes) stay buffered
	//    while TenureCycles < 3 or FailStreak+1 < 2.
	// 3) Remaining slots fill with top entryPass candidates.
	holdRankCap := depth + max(3, (depth+1)/2)
	if depth >= 12 && holdRankCap < 18 {
		holdRankCap = 18
	}

	rankOf := make(map[string]int, len(scored))
	candOf := make(map[string]funnelV2CandidateRaw, len(scored))
	for idx, c := range scored {
		rankOf[c.symbol] = idx + 1 // 1-based rank
		candOf[c.symbol] = c
	}

	passesHardSafetyOnly := func(sym string) (SymbolSnapshot, bool) {
		snap, ok := bySymbolSnap[sym]
		if !ok {
			return SymbolSnapshot{}, false
		}
		_, _, hasCLV, hyOK := passesFunnelV2CommonHygiene(snap, oiFloor, funnelV2HoldQuoteVol)
		if !hyOK || !hasCLV {
			return SymbolSnapshot{}, false
		}
		f8h := funding8hEquivalent(snap.Symbol, snap.FundingRate)
		var m1 *float64
		if v, has := priceDelta1hPct[snap.Symbol]; has {
			vv := v
			m1 = &vv
		}
		fl := flowMap[sym]
		d := 1.0
		if side == "long" {
			if f8h >= funnelV2LongFunding8hMax {
				return SymbolSnapshot{}, false
			}
			if fl != nil && fl.TakerBuyShare1h != nil && m1 != nil && *m1 > 0 && *fl.TakerBuyShare1h < funnelV2LongFlowTrapTBRMax {
				return SymbolSnapshot{}, false
			}
		} else {
			d = -1.0
			if f8h <= funnelV2ShortFunding8hMin {
				return SymbolSnapshot{}, false
			}
			if basis, hasB := snapshotBasisFraction(snap); hasB && basis <= funnelV2ShortBasisMin {
				return SymbolSnapshot{}, false
			}
			if fl != nil && fl.TakerBuyShare1h != nil && m1 != nil && *m1 < 0 && *fl.TakerBuyShare1h > funnelV2ShortAbsorbTBRMin {
				return SymbolSnapshot{}, false
			}
		}
		if m1 != nil && d*(*m1) < funnelV2HardReverse1hPct {
			return SymbolSnapshot{}, false
		}
		return snap, true
	}

	out := make([]SelectedCoin, 0, depth)
	selectedSet := make(map[string]bool, depth)
	nextMembers := make(map[string]FunnelPoolMemberState, depth)
	distUsed := 0

	// Sort incumbents deterministically by current score desc (or prior score desc if soft-buffered).
	incKeys := make([]string, 0, len(prevMembers))
	for sym := range prevMembers {
		incKeys = append(incKeys, sym)
	}
	sort.Slice(incKeys, func(a, b int) bool {
		ca, oka := candOf[incKeys[a]]
		cb, okb := candOf[incKeys[b]]
		sa := prevMembers[incKeys[a]].LastScore
		sb := prevMembers[incKeys[b]].LastScore
		if oka {
			sa = ca.score
		}
		if okb {
			sb = cb.score
		}
		if sa != sb {
			return sa > sb
		}
		return incKeys[a] < incKeys[b]
	})

	for _, sym := range incKeys {
		if len(out) >= depth {
			break
		}
		pm := prevMembers[sym]
		if c, ok := candOf[sym]; ok && c.holdPass && rankOf[sym] <= holdRankCap && !isOnCooldown(sym, c.archetype) {
			if side == "short" && c.archetype == PatternShortDistribution && distUsed >= distMaxSlots {
				continue
			}
			if side == "short" && c.archetype == PatternShortDistribution {
				distUsed++
			}
			out = append(out, c.toSelectedCoin(stage0))
			selectedSet[sym] = true
			nextMembers[sym] = FunnelPoolMemberState{
				Symbol:       sym,
				Side:         side,
				Archetype:    c.archetype,
				EnteredAt:    pm.EnteredAt,
				TenureCycles: pm.TenureCycles + 1,
				FailStreak:   0,
				LastScore:    c.score,
			}
			continue
		}

		// Soft-fail debounce / min-tenure check for incumbents that did not fail a hard safety gate.
		snap, hardOK := passesHardSafetyOnly(sym)
		if !hardOK || isOnCooldown(sym, pm.Archetype) {
			continue
		}
		newFail := pm.FailStreak + 1
		if pm.TenureCycles < funnelV2MinTenureCycles || newFail < funnelV2ExitDebounceCycles {
			if side == "short" && pm.Archetype == PatternShortDistribution && distUsed >= distMaxSlots {
				continue
			}
			if side == "short" && pm.Archetype == PatternShortDistribution {
				distUsed++
			}
			amp24 := (snap.HighPrice - snap.LowPrice) / snap.LastPrice * 100.0
			clv, hasCLV := snapshotCLV(snap)
			var clvPtr *float64
			if hasCLV {
				clvPtr = &clv
			}
			bufferedScore := pm.LastScore * 0.90
			sc := SelectedCoin{
				Symbol:         sym,
				Score:          bufferedScore,
				Tags:           []string{pm.Archetype},
				Side:           side,
				Archetype:      pm.Archetype,
				Regime:         stage0.Regime,
				RegimeDetail:   stage0.Summary(),
				Mom24hPct:      snap.PriceChangePct,
				Amp24Pct:       amp24,
				CLV24h:         clvPtr,
				Funding8hEquiv: funding8hEquivalent(snap.Symbol, snap.FundingRate),
			}
			if fl := flowMap[sym]; fl != nil {
				sc.TakerBuyShare1h = fl.TakerBuyShare1h
				sc.VolAccel1h = fl.VolAccel1h
				sc.LSDivergence = fl.LSDivergence
				sc.NetFlow1hUSD = fl.NetFlow1hUSD
			}
			out = append(out, sc)
			selectedSet[sym] = true
			nextMembers[sym] = FunnelPoolMemberState{
				Symbol:       sym,
				Side:         side,
				Archetype:    pm.Archetype,
				EnteredAt:    pm.EnteredAt,
				TenureCycles: pm.TenureCycles + 1,
				FailStreak:   newFail,
				LastScore:    bufferedScore,
			}
		}
	}

	// Fill remaining slots with highest-ranked new entrants meeting strict entryPass.
	for _, c := range scored {
		if len(out) >= depth {
			break
		}
		if selectedSet[c.symbol] || !c.entryPass || isOnCooldown(c.symbol, c.archetype) {
			continue
		}
		if side == "short" && c.archetype == PatternShortDistribution && distUsed >= distMaxSlots {
			continue
		}
		if side == "short" && c.archetype == PatternShortDistribution {
			distUsed++
		}
		out = append(out, c.toSelectedCoin(stage0))
		selectedSet[c.symbol] = true
		nextMembers[c.symbol] = FunnelPoolMemberState{
			Symbol:       c.symbol,
			Side:         side,
			Archetype:    c.archetype,
			EnteredAt:    roundAt,
			TenureCycles: 1,
			FailStreak:   0,
			LastScore:    c.score,
		}
	}

	sort.Slice(out, func(a, b int) bool {
		if out[a].Score != out[b].Score {
			return out[a].Score > out[b].Score
		}
		return out[a].Symbol < out[b].Symbol
	})

	if mutateState && state != nil {
		for sym := range prevMembers {
			if !selectedSet[sym] && !roundAt.IsZero() {
				state.ExitAt[sym+":"+side] = roundAt
			}
		}
		if side == "long" {
			state.LongMembers = nextMembers
		} else {
			state.ShortMembers = nextMembers
		}
	}
	return out
}

// SelectFunnelFromSnapshots executes pure, zero-HTTP Stage 0 regime classification
// and Stage 1 directional long/short corridor selection on one snapshot round.
// When state is nil, evaluation is stateless; when non-nil, Stage 0/1 hysteresis
// and cooldowns are applied and state is updated in place.
func SelectFunnelFromSnapshots(
	current []SymbolSnapshot,
	roundAt time.Time,
	priceDelta1hPct, priceDelta4hPct map[string]float64,
	flowFacts map[string]*FunnelV2FlowFacts,
	params SelectionParams,
	state *FunnelV2State,
) *FunnelRoundReport {
	if state != nil {
		state.ensureMaps()
		state.pruneExpired(roundAt)
	}

	rawStage0 := ComputeStage0Regime(current, priceDelta1hPct, priceDelta4hPct, params.FunnelRegimeGate)
	stage0 := advanceStage0RegimeHysteresis(state, roundAt, rawStage0)

	longDepth, shortDepth := ResolveFunnelStage1Quotas(
		stage0.Regime,
		params.FunnelLongEnabled,
		params.FunnelShortEnabled,
		params.FunnelRegimeGate,
		params.FunnelPoolDepth,
	)
	longSendQuota, shortSendQuota, totalSendQuota, _ := ResolveFunnelSendQuotas(
		stage0.Regime,
		params.FunnelLongEnabled,
		params.FunnelShortEnabled,
		params.FunnelRegimeGate,
		params.FunnelPoolDepth,
		params.FunnelSendQuota,
	)
	// When a side has zero Stage 2 send quota (e.g. side disabled, or counter-trend
	// probe suppressed at funnel_send_quota == 1), close its live Stage 1 pool so
	// un-sendable candidates do not enter LiveCoins and ShadowClosedCoins records
	// the closed arm consistently.
	if longSendQuota == 0 {
		longDepth = 0
	}
	if shortSendQuota == 0 {
		shortDepth = 0
	}

	rep := &FunnelRoundReport{
		RoundAt:        roundAt,
		Stage0:         stage0,
		LongDepth:      longDepth,
		ShortDepth:     shortDepth,
		LongSendQuota:  longSendQuota,
		ShortSendQuota: shortSendQuota,
		TotalSendQuota: totalSendQuota,
		LiveCoins:      []SelectedCoin{},
	}
	if len(current) == 0 {
		if state != nil && !roundAt.IsZero() {
			state.LastRoundAt = roundAt
		}
		return rep
	}

	// Top-3 24h gainers are computed over the $5M eligible universe (Opus §5.2).
	baseFeatures := extractFeatures(current, priceDelta1hPct, nil, funnelV2BreadthMinQuoteVol)
	gainers := topGainerSymbols(baseFeatures)

	excluded := make(map[string]bool, len(params.ExcludedSymbols))
	for _, rawSym := range params.ExcludedSymbols {
		if ns := NormalizeSymbol(rawSym); ns != "" {
			excluded[ns] = true
		}
	}

	oiFloor := params.EffectiveMinOIValueUSD()
	bySymbolSnap := make(map[string]SymbolSnapshot, len(current))
	longCands := make([]funnelV2CandidateRaw, 0, 32)
	shortCands := make([]funnelV2CandidateRaw, 0, 32)

	sameRoundRepeat := state != nil && !roundAt.IsZero() && roundAt.Equal(state.LastRoundAt)

	for _, s := range current {
		normSym := NormalizeSymbol(s.Symbol)
		if normSym == "" || excluded[normSym] {
			continue
		}
		bySymbolSnap[normSym] = s

		var m4, m1 *float64
		if v, ok := priceDelta4hPct[s.Symbol]; ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			vv := v
			m4 = &vv
		} else if v, ok := priceDelta4hPct[normSym]; ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			vv := v
			m4 = &vv
		}
		if v, ok := priceDelta1hPct[s.Symbol]; ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			vv := v
			m1 = &vv
		} else if v, ok := priceDelta1hPct[normSym]; ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			vv := v
			m1 = &vv
		}
		var fl *FunnelV2FlowFacts
		if flowFacts != nil {
			fl = flowFacts[normSym]
			if fl == nil {
				fl = flowFacts[s.Symbol]
			}
		}
		isTopG := gainers[s.Symbol] || gainers[normSym]

		// Evaluate Long corridor (both strict entry and incumbent hold thresholds).
		lEntry, okLE := evalFunnelV2LongCorridor(s, stage0, oiFloor, isTopG, m4, m1, fl, false)
		_, isLongIncumbent := false, false
		if state != nil {
			_, isLongIncumbent = state.LongMembers[normSym]
		}
		if okLE {
			lEntry.entryPass = true
			lEntry.holdPass = true
			longCands = append(longCands, lEntry)
		} else if isLongIncumbent {
			if lHold, okLH := evalFunnelV2LongCorridor(s, stage0, oiFloor, isTopG, m4, m1, fl, true); okLH {
				lHold.entryPass = false
				lHold.holdPass = true
				longCands = append(longCands, lHold)
			}
		}

		// Evaluate Short corridor (both strict entry and incumbent hold thresholds).
		sEntry, okSE := evalFunnelV2ShortCorridor(s, stage0, oiFloor, m4, m1, fl, false)
		isShortIncumbent := false
		if state != nil {
			_, isShortIncumbent = state.ShortMembers[normSym]
		}
		if okSE {
			sEntry.entryPass = true
			sEntry.holdPass = true
			shortCands = append(shortCands, sEntry)
		} else if isShortIncumbent {
			if sHold, okSH := evalFunnelV2ShortCorridor(s, stage0, oiFloor, m4, m1, fl, true); okSH {
				sHold.entryPass = false
				sHold.holdPass = true
				shortCands = append(shortCands, sHold)
			}
		}
	}

	for _, c := range longCands {
		if c.entryPass {
			rep.LongPassCount++
		}
	}
	for _, c := range shortCands {
		if c.entryPass {
			rep.ShortPassCount++
		}
	}

	scoreFunnelV2Side(longCands, "long", stage0)
	scoreFunnelV2Side(shortCands, "short", stage0)

	// Always build shadow pools for BOTH arms regardless of regime/side toggles (Opus §2.3, §6.1 D7).
	shadowDepth := max(funnelV2ShadowEvalDepth, params.FunnelPoolDepth)
	rep.ShadowLongPool = selectSideWithQuotaAndHysteresis(
		longCands, bySymbolSnap, priceDelta1hPct, flowFacts, oiFloor,
		"long", shadowDepth, funnelV2ShortDistMaxSlots, stage0, roundAt, nil, false,
	)
	rep.ShadowShortPool = selectSideWithQuotaAndHysteresis(
		shortCands, bySymbolSnap, priceDelta1hPct, flowFacts, oiFloor,
		"short", shadowDepth, funnelV2ShortDistMaxSlots, stage0, roundAt, nil, false,
	)

	// Live pools respect quotas, hysteresis, cooldown state, and CHOP short_distribution demotion (§7.2).
	liveShortDistCap := funnelV2ShortDistMaxSlots
	if params.FunnelRegimeGate && !stage0.DegradedNo4hSnap && stage0.Regime == FunnelRegimeCHOP {
		liveShortDistCap = funnelV2ChopShortDistMaxSlots
	}
	mutate := state != nil && !sameRoundRepeat
	liveLong := selectSideWithQuotaAndHysteresis(
		longCands, bySymbolSnap, priceDelta1hPct, flowFacts, oiFloor,
		"long", longDepth, funnelV2ShortDistMaxSlots, stage0, roundAt, state, mutate,
	)
	liveShort := selectSideWithQuotaAndHysteresis(
		shortCands, bySymbolSnap, priceDelta1hPct, flowFacts, oiFloor,
		"short", shortDepth, liveShortDistCap, stage0, roundAt, state, mutate,
	)

	if mutate && !roundAt.IsZero() {
		state.LastRoundAt = roundAt
	}

	// Record shadow-only picks from closed arms (and shadow-demoted CHOP short_distribution picks)
	// so decision_records.candidate_meta and validation logs capture counter-regime / demoted picks.
	if longDepth == 0 && len(rep.ShadowLongPool) > 0 {
		reason := "funnel_long_disabled"
		if params.FunnelLongEnabled && params.FunnelRegimeGate {
			reason = "funnel_regime_closed_" + stage0.Regime
		}
		for _, sc := range rep.ShadowLongPool {
			rep.ShadowClosedCoins = append(rep.ShadowClosedCoins, FunnelShadowClosedCoin{Coin: sc, Reason: reason})
		}
	}
	if shortDepth == 0 && len(rep.ShadowShortPool) > 0 {
		reason := "funnel_short_disabled"
		if params.FunnelShortEnabled && params.FunnelRegimeGate {
			reason = "funnel_regime_closed_" + stage0.Regime
		}
		for _, sc := range rep.ShadowShortPool {
			rep.ShadowClosedCoins = append(rep.ShadowClosedCoins, FunnelShadowClosedCoin{Coin: sc, Reason: reason})
		}
	} else if shortDepth > 0 && liveShortDistCap == 0 && len(rep.ShadowShortPool) > 0 {
		for _, sc := range rep.ShadowShortPool {
			if sc.Archetype == PatternShortDistribution {
				rep.ShadowClosedCoins = append(rep.ShadowClosedCoins, FunnelShadowClosedCoin{
					Coin:   sc,
					Reason: "funnel_chop_short_distribution_shadow",
				})
			}
		}
	}

	// Merge live survivors across enabled sides by Stage 1 score descending
	// (each SelectedCoin retains its Side: "long" | "short" and Archetype).
	merged := make([]SelectedCoin, 0, len(liveLong)+len(liveShort))
	merged = append(merged, liveLong...)
	merged = append(merged, liveShort...)
	sort.Slice(merged, func(a, b int) bool {
		if merged[a].Score != merged[b].Score {
			return merged[a].Score > merged[b].Score
		}
		return merged[a].Symbol < merged[b].Symbol
	})
	rep.LiveCoins = merged
	return rep
}

// ---------------------------------------------------------------------------
// Provider Causal Snapshot, Flow & Persistence Wiring
// ---------------------------------------------------------------------------

type funnelCausalSnapRepo interface {
	SnapshotsAsOf(t time.Time, maxStale time.Duration) ([]store.MarketSnapshot, error)
}

// loadCausalSnapshotsAtOffset loads the stored snapshot batch nearest to
// (roundAt - offset) within [roundAt - maxAge, roundAt - minAge] and NEVER
// reads any batch with CapturedAt > roundAt (zero lookahead).
func (p *Provider) loadCausalSnapshotsAtOffset(roundAt time.Time, offset, minAge, maxAge time.Duration) []store.MarketSnapshot {
	if p == nil || p.repo == nil || roundAt.IsZero() {
		return nil
	}
	if causal, ok := p.repo.(funnelCausalSnapRepo); ok {
		upperNear := roundAt.Add(-offset + funnelV2ClockJitter)
		staleNear := maxAge - offset + funnelV2ClockJitter
		if rows, err := causal.SnapshotsAsOf(upperNear, staleNear); err == nil && len(rows) > 0 {
			bt := batchTime(rows)
			age := roundAt.Sub(bt)
			if !bt.After(roundAt) && age >= minAge && age <= maxAge {
				return rows
			}
		}
		// Fallback within [roundAt - maxAge, roundAt - minAge] when the exact
		// offset had a brief polling gap.
		if rows, err := causal.SnapshotsAsOf(roundAt.Add(-minAge), maxAge-minAge); err == nil && len(rows) > 0 {
			bt := batchTime(rows)
			age := roundAt.Sub(bt)
			if !bt.After(roundAt) && age >= minAge && age <= maxAge {
				return rows
			}
		}
		return nil
	}

	// Fallback for lightweight mock Repository implementations in unit tests:
	// strip any row with CapturedAt > roundAt and enforce [minAge, maxAge].
	raw, err := p.repo.SnapshotsNear(roundAt.Add(-offset))
	if err != nil || len(raw) == 0 {
		return nil
	}
	filtered := make([]store.MarketSnapshot, 0, len(raw))
	for i := range raw {
		if !raw[i].CapturedAt.After(roundAt) {
			filtered = append(filtered, raw[i])
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	age := roundAt.Sub(batchTime(filtered))
	if age < minAge || age > maxAge {
		return nil
	}
	return filtered
}

func deriveCausalWindowDeltas(round, prev []store.MarketSnapshot, minAge, maxAge time.Duration) (pricePct, oiPct map[string]float64) {
	if len(round) == 0 || len(prev) == 0 {
		return nil, nil
	}
	roundAt, prevAt := batchTime(round), batchTime(prev)
	age := roundAt.Sub(prevAt)
	if prevAt.After(roundAt) || prevAt.Equal(roundAt) || age < minAge || age > maxAge {
		return nil, nil
	}
	prevIdx := snapshotIndex(prev)
	pricePct = make(map[string]float64, len(round))
	oiPct = make(map[string]float64, len(round))
	for i := range round {
		cur := &round[i]
		old, ok := prevIdx[cur.Symbol]
		if !ok {
			continue
		}
		if old.LastPrice > 0 {
			pricePct[cur.Symbol] = (cur.LastPrice/old.LastPrice - 1.0) * 100.0
		}
		if cur.OpenInterest != nil && old.OpenInterest != nil && *old.OpenInterest > 0 {
			oiPct[cur.Symbol] = (*cur.OpenInterest - *old.OpenInterest) / *old.OpenInterest * 100.0
		}
	}
	return pricePct, oiPct
}

// ComputeFunnelV2FlowFacts extracts strictly causal (ts <= roundAt) trailing 1h
// taker buy share, 1h volume acceleration, 1h/4h net flow, and LS divergence.
func ComputeFunnelV2FlowFacts(rows []store.FlowStatsSnapshot, roundAt time.Time, quoteVol24h float64) *FunnelV2FlowFacts {
	if len(rows) == 0 || roundAt.IsZero() {
		return nil
	}
	roundUnix := roundAt.Unix()
	maxFlowStale := int64(microFlowMaxStaleness.Seconds())
	maxLSStale := int64(microLSMaxStaleness.Seconds())

	out := &FunnelV2FlowFacts{}
	hasAny := false

	// 1. Official TopLSPosition - GlobalLSAccount divergence (staleness <= 2h).
	var latestLSTs int64
	for i := range rows {
		r := &rows[i]
		if r.Ts > roundUnix || r.TopLSPosition == nil || r.GlobalLSAccount == nil {
			continue
		}
		if r.Ts >= latestLSTs && roundUnix-r.Ts <= maxLSStale {
			div := *r.TopLSPosition - *r.GlobalLSAccount
			if !math.IsNaN(div) && !math.IsInf(div, 0) {
				latestLSTs = r.Ts
				v := div
				out.LSDivergence = &v
				hasAny = true
			}
		}
	}

	// 2. 5m bucket quote volume & taker buy quote volume (staleness <= 30m, >= 10/12 buckets).
	var newestBktTs int64
	hasBkt := false
	for i := range rows {
		r := &rows[i]
		if r.Ts > roundUnix || r.BucketQuoteVolume == nil || r.BucketTakerBuyQuote == nil {
			continue
		}
		if *r.BucketQuoteVolume < 0 || *r.BucketTakerBuyQuote < 0 ||
			math.IsNaN(*r.BucketQuoteVolume) || math.IsNaN(*r.BucketTakerBuyQuote) {
			continue
		}
		if !hasBkt || r.Ts > newestBktTs {
			newestBktTs = r.Ts
			hasBkt = true
		}
	}
	if hasBkt && roundUnix-newestBktTs <= maxFlowStale {
		cut1h := newestBktTs - 3600
		var sumQV, sumTBQ float64
		cnt := 0
		for i := range rows {
			r := &rows[i]
			if r.Ts <= cut1h || r.Ts > newestBktTs || r.BucketQuoteVolume == nil || r.BucketTakerBuyQuote == nil {
				continue
			}
			if *r.BucketQuoteVolume < 0 || *r.BucketTakerBuyQuote < 0 {
				continue
			}
			sumQV += *r.BucketQuoteVolume
			sumTBQ += *r.BucketTakerBuyQuote
			cnt++
		}
		if cnt >= microMinBuckets1h && sumQV > 0 && sumTBQ <= sumQV {
			tbr := sumTBQ / sumQV
			out.TakerBuyShare1h = &tbr
			hasAny = true
			if quoteVol24h > 0 {
				scaled1h := sumQV * (12.0 / float64(cnt))
				va := (scaled1h * 24.0) / quoteVol24h
				if !math.IsNaN(va) && !math.IsInf(va, 0) {
					out.VolAccel1h = &va
				}
			}
		}
	}

	// Fallback TakerBuyShare1h from official TakerLSRatio when bucket quote volume wasn't populated.
	if out.TakerBuyShare1h == nil {
		var latestTakerTs int64
		for i := range rows {
			r := &rows[i]
			if r.Ts > roundUnix || r.TakerLSRatio == nil || *r.TakerLSRatio <= 0 || math.IsNaN(*r.TakerLSRatio) {
				continue
			}
			if r.Ts >= latestTakerTs && roundUnix-r.Ts <= maxFlowStale {
				latestTakerTs = r.Ts
				share := *r.TakerLSRatio / (1.0 + *r.TakerLSRatio)
				out.TakerBuyShare1h = &share
				hasAny = true
			}
		}
	}

	// 3. Computed 1h and 4h NetFlowQuote sums (staleness <= 30m).
	var newestNetTs int64
	hasNet := false
	for i := range rows {
		r := &rows[i]
		if r.Ts > roundUnix || r.NetFlowQuote == nil || math.IsNaN(*r.NetFlowQuote) || math.IsInf(*r.NetFlowQuote, 0) {
			continue
		}
		if !hasNet || r.Ts > newestNetTs {
			newestNetTs = r.Ts
			hasNet = true
		}
	}
	if hasNet && roundUnix-newestNetTs <= maxFlowStale {
		cut1h := newestNetTs - 3600
		cut4h := newestNetTs - 4*3600
		var sum1h, sum4h float64
		var n1h, n4h int
		for i := range rows {
			r := &rows[i]
			if r.Ts > newestNetTs || r.NetFlowQuote == nil || math.IsNaN(*r.NetFlowQuote) {
				continue
			}
			if r.Ts > cut1h {
				sum1h += *r.NetFlowQuote
				n1h++
			}
			if r.Ts > cut4h {
				sum4h += *r.NetFlowQuote
				n4h++
			}
		}
		if n1h >= microMinBuckets1h {
			v1 := sum1h
			out.NetFlow1hUSD = &v1
			hasAny = true
		}
		if n4h >= microMinBuckets4h {
			v4 := sum4h
			out.NetFlow4hUSD = &v4
			hasAny = true
		}
	}

	if !hasAny {
		return nil
	}
	return out
}

func (p *Provider) loadFunnelV2FlowFacts(universe []SymbolSnapshot, roundAt time.Time) map[string]*FunnelV2FlowFacts {
	if p == nil || p.repo == nil || len(universe) == 0 || roundAt.IsZero() {
		return nil
	}
	qvBySym := make(map[string]float64, len(universe))
	syms := make([]string, 0, len(universe))
	for _, s := range universe {
		if s.LastPrice <= 0 || s.QuoteVolume < funnelV2HoldQuoteVol {
			continue
		}
		ns := NormalizeSymbol(s.Symbol)
		if ns == "" {
			continue
		}
		if _, seen := qvBySym[ns]; !seen {
			qvBySym[ns] = s.QuoteVolume
			syms = append(syms, ns)
		}
	}
	if len(syms) == 0 {
		return nil
	}
	since := roundAt.Add(-4*time.Hour - 15*time.Minute)
	batch, err := p.repo.FlowStatsWindowBatch("binance", syms, since, roundAt)
	if err != nil || len(batch) == 0 {
		return nil
	}
	out := make(map[string]*FunnelV2FlowFacts, len(batch))
	for _, ns := range syms {
		if facts := ComputeFunnelV2FlowFacts(batch[ns], roundAt, qvBySym[ns]); facts != nil {
			out[ns] = facts
		}
	}
	return out
}

var funnelV2StateMu sync.Mutex

func (p *Provider) loadFunnelV2StateLocked() *FunnelV2State {
	st := newFunnelV2State()
	if p == nil || p.repo == nil {
		return st
	}
	kv, ok := p.repo.(SystemConfigStore)
	if !ok {
		return st
	}
	raw, err := kv.GetSystemConfig(FunnelV2SystemConfigKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return st
	}
	var parsed FunnelV2State
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		log.Printf("⚠️ ai500 funnel v2: ignoring unreadable persisted state: %v", err)
		return st
	}
	parsed.ensureMaps()
	return &parsed
}

func (p *Provider) saveFunnelV2StateLocked(st *FunnelV2State) {
	if p == nil || p.repo == nil || st == nil {
		return
	}
	kv, ok := p.repo.(SystemConfigStore)
	if !ok {
		return
	}
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	if err := kv.SetSystemConfig(FunnelV2SystemConfigKey, string(data)); err != nil {
		log.Printf("⚠️ ai500 funnel v2: failed to persist state: %v", err)
	}
}

// RecordFunnelStopCooldown persists a 3h post-stop (symbol, side) freeze when
// a funnel-selected position closes at a loss.
func (p *Provider) RecordFunnelStopCooldown(symbol, side string, stoppedAt time.Time) {
	if p == nil || p.repo == nil {
		return
	}
	funnelV2StateMu.Lock()
	defer funnelV2StateMu.Unlock()
	st := p.loadFunnelV2StateLocked()
	st.RecordStopLoss(symbol, side, stoppedAt)
	p.saveFunnelV2StateLocked(st)
}

// SelectAI500Funnel runs the revised AI500 Stage 0 + Stage 1 pipeline against
// the latest stored snapshot round with causal -1h and -4h snapshot batches,
// persisting hysteresis state ONLY when FunnelV2Mode is active.
func (p *Provider) SelectAI500Funnel(params SelectionParams) (*FunnelRoundReport, error) {
	if p == nil || p.repo == nil {
		return &FunnelRoundReport{LiveCoins: []SelectedCoin{}}, nil
	}
	latest, err := p.repo.LatestSnapshots()
	if err != nil {
		return nil, err
	}
	if len(latest) == 0 {
		return &FunnelRoundReport{LiveCoins: []SelectedCoin{}}, nil
	}
	roundAt := batchTime(latest)
	if age := p.nowUTC().Sub(roundAt); age > maxAI500SnapshotAge {
		log.Printf("ai500 funnel v2: latest snapshot %s is stale (%s > %s); returning empty pool",
			roundAt.UTC().Format(time.RFC3339), age.Round(time.Second), maxAI500SnapshotAge)
		return &FunnelRoundReport{RoundAt: roundAt, LiveCoins: []SelectedCoin{}}, nil
	}

	prev1h := p.loadCausalSnapshotsAtOffset(roundAt, time.Hour, funnelV2Snap1hMinAge, funnelV2Snap1hMaxAge)
	prev4h := p.loadCausalSnapshotsAtOffset(roundAt, 4*time.Hour, funnelV2Snap4hMinAge, funnelV2Snap4hMaxAge)
	priceDelta1h, _ := deriveCausalWindowDeltas(latest, prev1h, funnelV2Snap1hMinAge, funnelV2Snap1hMaxAge)
	priceDelta4h, _ := deriveCausalWindowDeltas(latest, prev4h, funnelV2Snap4hMinAge, funnelV2Snap4hMaxAge)

	universe := snapshotsToUniverse(latest)
	flowFacts := p.loadFunnelV2FlowFacts(universe, roundAt)

	funnelV2StateMu.Lock()
	var st *FunnelV2State
	if _, hasKV := p.repo.(SystemConfigStore); hasKV {
		st = p.loadFunnelV2StateLocked()
	}
	rep := SelectFunnelFromSnapshots(universe, roundAt, priceDelta1h, priceDelta4h, flowFacts, params, st)
	if st != nil {
		p.saveFunnelV2StateLocked(st)
	}
	funnelV2StateMu.Unlock()

	shadowLongSyms := make([]string, 0, len(rep.ShadowLongPool))
	for _, c := range rep.ShadowLongPool {
		shadowLongSyms = append(shadowLongSyms, fmt.Sprintf("%s(%.2f)", c.Symbol, c.Score))
	}
	shadowShortSyms := make([]string, 0, len(rep.ShadowShortPool))
	for _, c := range rep.ShadowShortPool {
		shadowShortSyms = append(shadowShortSyms, fmt.Sprintf("%s[%s:%.2f]", c.Symbol, c.Archetype, c.Score))
	}
	log.Printf("ai500 funnel stage-0/1: %s gate=%v quotas=(L:%d,S:%d) send=(L:%d,S:%d,tot:%d) pass=(L:%d,S:%d) live=%d shadow_L=%v shadow_S=%v",
		rep.Stage0.Summary(), params.FunnelRegimeGate, rep.LongDepth, rep.ShortDepth,
		rep.LongSendQuota, rep.ShortSendQuota, rep.TotalSendQuota,
		rep.LongPassCount, rep.ShortPassCount, len(rep.LiveCoins), shadowLongSyms, shadowShortSyms)

	return rep, nil
}
