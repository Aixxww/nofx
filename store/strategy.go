package store

import (
	"encoding/json"
	"fmt"
	"nofx/logger"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
)

// Hard limits to prevent token explosion in AI requests
const (
	MaxCandidateCoins = 10
	MaxPositions      = 8
	MaxTimeframes     = 4
	MinKlineCount     = 10
	MaxKlineCount     = 50
	MinLeverage       = 1
	MaxBTCETHLeverage = 125
	MaxAltLeverage    = 125
	MinPositionRatio  = 0.5
	MaxPositionRatio  = 10.0
	// MinRiskReward is 0: a configured min_risk_reward_ratio of 0 disables
	// the kernel risk/reward gate entirely (the user's explicit choice);
	// any positive value is enforced as-is by kernel decision validation.
	MinRiskReward   = 0.0
	MaxRiskReward   = 10.0
	MinMarginUsage  = 0.1
	MaxMarginUsage  = 1.0
	MinPositionSize = 10.0
	MaxPositionSize = 1000.0
	MinConfidence   = 50
	MaxConfidence   = 100
)

// DefaultAI500Limit is the number of ai500 board coins a strategy pushes
// to the LLM when it does not set an explicit ai500_limit. Widened from 3
// to 10 on 2026-12-06 per the live evaluation (AI500-LIVE-EVAL-20261206):
// the old Top-3 default was the worst-performing slice of the pool
// (extreme-momentum concentration, fee-net negative at nearly every
// horizon), while Top-10 was the only band with a significantly positive
// spread vs the pool tail. Explicit per-strategy limits are unaffected
// and still win over this default. oi_top/oi_low keep their own default
// of 3 — the evaluation only covered ai500.
const DefaultAI500Limit = 10

// DefaultAI500FunnelPromptLimit is the default Stage-2 prompt candidate cap
// when AI500FunnelEnabled is true and AI500FunnelPromptLimit is unset (P46-2, F-09).
const DefaultAI500FunnelPromptLimit = 6

// AI500 directional regime funnel (Stage 0 + Stage 1 + Stage 2) constants.
// All underlying thresholds are [UNVALIDATED] per AI500-FUNNEL-OPUS-REVIEW-0101 §5.
const (
	AI500SelectionModeLegacy = "legacy"
	AI500SelectionModeFunnel = "funnel"

	MaxFunnelPoolDepth            = 30
	MaxFunnelSendQuota            = 8
	DefaultFunnelTrendPoolDepth   = 12 // [UNVALIDATED] UP/DOWN trend side Stage 1 pool depth (UP 12L/0S, DOWN 0L/12S)
	DefaultFunnelChopPoolDepth    = 6  // [UNVALIDATED] per side in CHOP (6L/6S)
	DefaultFunnelTrendPromptCap   = 2  // [UNVALIDATED] UP/DOWN trend side Stage 2 prompt cap (UP 2L/0S, DOWN 0L/2S)
	DefaultFunnelChopPromptCap    = 1  // [UNVALIDATED] per side in CHOP (1L/1S)
	DefaultFunnelUngatedPromptCap = 4  // [UNVALIDATED] total across enabled sides when regime gate is off
)

const (
	DefaultShadowSupplementMaxSlots = 2
	MaxShadowSupplementSlots        = 2
)

// Multi-route bucket IDs and per-bucket governance / veto mode enums
// (MULTI-ROUTE-DESIGN.md §2.2, §5.1, §5.5). All buckets ship default-off ("off").
const (
	BucketIDP47H1                  = "p47_h1"                   // B1: Locked P47 H1 Retail-vs-Whale Positioning Crowding
	BucketIDP47H5                  = "p47_h5"                   // B2: Locked P47 H5 Volatility-Compressed Stealth Contract-OI Build
	BucketIDB3OverhangShort        = "b3_overhang_short"        // B3: Candidate Underwater Long Overhang Short (unvalidated proposal)
	BucketIDB5OIFlush              = "b5_oi_flush"              // B5: Candidate Contract-OI Capitulation Flush Reversal (unvalidated proposal)
	BucketIDTP1AlignedContinuation = "tp1_aligned_continuation" // Candidate TP1-Aligned Continuation (shadow-only unvalidated proposal)
	BucketIDAmpMomentum            = "amp_momentum"             // Candidate Amplitude-Momentum Family (shadow-only unvalidated proposal)
	BucketIDPosRetestMomentum      = "pos_retest_momentum"      // Candidate Positioning-Divergence Retest Momentum PRM1 (shadow-only unvalidated proposal)
	BucketIDAmpStructureMomentum   = "amp_structure_momentum"   // Candidate Structure-Decomposed Amplitude Momentum ASM1 (shadow-only unvalidated proposal)

	RouteModeOff           = "off"
	RouteModeShadow        = "shadow"
	RouteModeLiveProbation = "live_probation"
	RouteModeLiveFull      = "live_full"

	RouteVetoModePureVeto = "pure_veto"
	RouteVetoModeNone     = "none"

	RouteExitModeP47TimeSL        = "p47_time_sl"
	RouteExitModeAmpLadderTrailV1 = "amp_ladder_trail_v1"

	DefaultRouteTimeExitHours       = 12.0
	DefaultAmpMomentumTimeExitHours = 16.0
	DefaultRouteProbationRiskPct    = 0.75
	DefaultRouteFullRiskPct         = 1.50
)

// AllKnownRouteBucketIDs lists the canonical multi-route bucket identifiers in
// deterministic order.
var AllKnownRouteBucketIDs = []string{
	BucketIDP47H1,
	BucketIDB3OverhangShort,
	BucketIDP47H5,
	BucketIDB5OIFlush,
	BucketIDTP1AlignedContinuation,
	BucketIDAmpMomentum,
	BucketIDPosRetestMomentum,
	BucketIDAmpStructureMomentum,
}

// DefaultBucketMakerEntry returns the design-specified default Post-Only (GTX)
// maker-entry setting for a bucket when MakerEntry is omitted in JSON (§5.5:
// true for B1/B3/B2/TP1, false for B5 flush reversal, amp_momentum, pos_retest_momentum, and amp_structure_momentum taker-canonical).
func DefaultBucketMakerEntry(bucketID string) bool {
	switch strings.ToLower(strings.TrimSpace(bucketID)) {
	case BucketIDB5OIFlush, BucketIDAmpMomentum, BucketIDPosRetestMomentum, BucketIDAmpStructureMomentum:
		return false
	default:
		return true
	}
}

// DefaultBucketExitMode returns the canonical exit state-machine identifier for bucketID.
func DefaultBucketExitMode(bucketID string) string {
	switch strings.ToLower(strings.TrimSpace(bucketID)) {
	case BucketIDAmpMomentum, BucketIDAmpStructureMomentum:
		return RouteExitModeAmpLadderTrailV1
	default:
		return RouteExitModeP47TimeSL
	}
}

// DefaultBucketTimeExitHours returns the bucket's default max holding horizon in hours.
func DefaultBucketTimeExitHours(bucketID string) float64 {
	switch strings.ToLower(strings.TrimSpace(bucketID)) {
	case BucketIDAmpMomentum, BucketIDAmpStructureMomentum:
		return DefaultAmpMomentumTimeExitHours
	default:
		return DefaultRouteTimeExitHours
	}
}

// RouteBucketConfig configures one microstructure signal bucket under
// CoinSourceConfig.Routes (MULTI-ROUTE-DESIGN.md §5.5). An unset or empty Mode
// always resolves to "off" (inert).
type RouteBucketConfig struct {
	Mode          string  `json:"mode,omitempty"`            // "off" | "shadow" | "live_probation" | "live_full"
	VetoMode      string  `json:"veto_mode,omitempty"`       // "pure_veto" | "none"
	MakerEntry    *bool   `json:"maker_entry,omitempty"`     // nil => DefaultBucketMakerEntry(bucketID)
	TimeExitHours float64 `json:"time_exit_hours,omitempty"` // 0 => DefaultRouteTimeExitHours (12h)
}

// EffectiveMode normalizes Mode to a valid governance mode, defaulting to "off".
func (r RouteBucketConfig) EffectiveMode() string {
	switch strings.ToLower(strings.TrimSpace(r.Mode)) {
	case RouteModeShadow:
		return RouteModeShadow
	case RouteModeLiveProbation:
		return RouteModeLiveProbation
	case RouteModeLiveFull:
		return RouteModeLiveFull
	default:
		return RouteModeOff
	}
}

// IsLive reports whether this bucket is permitted to route live trade candidates.
func (r RouteBucketConfig) IsLive() bool {
	m := r.EffectiveMode()
	return m == RouteModeLiveProbation || m == RouteModeLiveFull
}

// EffectiveVetoMode returns "none" only when explicitly configured; defaults to "pure_veto".
func (r RouteBucketConfig) EffectiveVetoMode() string {
	if strings.EqualFold(strings.TrimSpace(r.VetoMode), RouteVetoModeNone) {
		return RouteVetoModeNone
	}
	return RouteVetoModePureVeto
}

// EffectiveMakerEntry resolves whether Post-Only GTX maker entry is active for bucketID.
func (r RouteBucketConfig) EffectiveMakerEntry(bucketID string) bool {
	if r.MakerEntry != nil {
		return *r.MakerEntry
	}
	return DefaultBucketMakerEntry(bucketID)
}

// EffectiveTimeExitHours resolves the route's mechanical time-exit horizon in hours.
func (r RouteBucketConfig) EffectiveTimeExitHours() float64 {
	if r.TimeExitHours > 0 {
		return r.TimeExitHours
	}
	return DefaultRouteTimeExitHours
}

// EffectiveTimeExitHoursForBucket resolves the route's time-exit horizon using
// bucketID's canonical default (16.0h for amp_momentum, 12.0h for baseline buckets)
// when TimeExitHours is unset.
func (r RouteBucketConfig) EffectiveTimeExitHoursForBucket(bucketID string) float64 {
	if r.TimeExitHours > 0 {
		return r.TimeExitHours
	}
	return DefaultBucketTimeExitHours(bucketID)
}

const (
	AutopilotDefaultMaxPositions          = 8
	AutopilotMaxPositionValueRatio        = 5.0
	legacyAutopilotAllocatedPositionRatio = 2.4
)

// MigrateLegacyAutopilotRiskDefaults upgrades NOFX Autopilot books saved by
// older releases. Trader deletion intentionally keeps strategies, so without
// this migration a newly created trader would bind to the same stale strategy
// and continue using the old limit.
// IsLegacyVergexSourceType reports whether a stored source type names the
// removed Vergex/Claw402 signal service. Normalization rewrites such values
// to "static", so callers that still need to recognize legacy books must
// check the raw value before normalizing.
func IsLegacyVergexSourceType(value string) bool {
	compact := strings.NewReplacer(" ", "", "_", "", "-", "").Replace(strings.ToLower(strings.TrimSpace(value)))
	return strings.Contains(compact, "vergex") || strings.Contains(compact, "claw402")
}

func MigrateLegacyAutopilotRiskDefaults(config *StrategyConfig) bool {
	if config == nil {
		return false
	}

	legacySource := IsLegacyVergexSourceType(config.CoinSource.SourceType)
	config.NormalizeProductSchema()
	if !legacySource {
		return false
	}

	risk := &config.RiskControl
	legacyTwoPositionBook := risk.MaxPositions == 2 &&
		isLegacyAutopilotPositionRatio(risk.BTCETHMaxPositionValueRatio) &&
		isLegacyAutopilotPositionRatio(risk.AltcoinMaxPositionValueRatio)
	legacyFourPositionBook := risk.MaxPositions == 4 &&
		risk.BTCETHMaxPositionValueRatio == legacyAutopilotAllocatedPositionRatio &&
		risk.AltcoinMaxPositionValueRatio == legacyAutopilotAllocatedPositionRatio
	if !legacyTwoPositionBook && !legacyFourPositionBook {
		return false
	}

	risk.MaxPositions = AutopilotDefaultMaxPositions
	risk.BTCETHMaxPositionValueRatio = AutopilotMaxPositionValueRatio
	risk.AltcoinMaxPositionValueRatio = AutopilotMaxPositionValueRatio
	return true
}

func isLegacyAutopilotPositionRatio(value float64) bool {
	return value == 5.0 || value == 10.0
}

// ClampLimits enforces product-level limits on strategy config to prevent token overflow.
func (c *StrategyConfig) ClampLimits() {
	c.NormalizeProductSchema()

	// Clamp coin source limits
	if c.CoinSource.AI500Limit > MaxCandidateCoins {
		c.CoinSource.AI500Limit = MaxCandidateCoins
	}
	if c.CoinSource.AI500FunnelStage1Limit < 0 {
		c.CoinSource.AI500FunnelStage1Limit = 0
	}
	if c.CoinSource.AI500FunnelStage1Limit > 50 {
		c.CoinSource.AI500FunnelStage1Limit = 50
	}
	if c.CoinSource.AI500FunnelPromptLimit < 0 {
		c.CoinSource.AI500FunnelPromptLimit = 0
	}
	if c.CoinSource.AI500FunnelPromptLimit > MaxCandidateCoins {
		c.CoinSource.AI500FunnelPromptLimit = MaxCandidateCoins
	}
	if c.CoinSource.AI500FunnelMinRoomATR < 0 {
		c.CoinSource.AI500FunnelMinRoomATR = 0
	}
	if c.CoinSource.AI500FunnelMinRoomATR > 10.0 {
		c.CoinSource.AI500FunnelMinRoomATR = 10.0
	}
	if c.CoinSource.FunnelPoolDepth < 0 {
		c.CoinSource.FunnelPoolDepth = 0
	}
	if c.CoinSource.FunnelPoolDepth > MaxFunnelPoolDepth {
		c.CoinSource.FunnelPoolDepth = MaxFunnelPoolDepth
	}
	if c.CoinSource.FunnelSendQuota < 0 {
		c.CoinSource.FunnelSendQuota = 0
	}
	if c.CoinSource.FunnelSendQuota > MaxFunnelSendQuota {
		c.CoinSource.FunnelSendQuota = MaxFunnelSendQuota
	}
	if c.CoinSource.OITopLimit > MaxCandidateCoins {
		c.CoinSource.OITopLimit = MaxCandidateCoins
	}
	if c.CoinSource.OILowLimit > MaxCandidateCoins {
		c.CoinSource.OILowLimit = MaxCandidateCoins
	}
	if c.CoinSource.HyperMainLimit < 0 {
		c.CoinSource.HyperMainLimit = 0
	}
	if c.CoinSource.HyperMainLimit > MaxCandidateCoins {
		c.CoinSource.HyperMainLimit = MaxCandidateCoins
	}
	if c.CoinSource.ShadowSupplementMaxSlots < 0 {
		c.CoinSource.ShadowSupplementMaxSlots = 0
	}
	if c.CoinSource.ShadowSupplementMaxSlots > MaxShadowSupplementSlots {
		c.CoinSource.ShadowSupplementMaxSlots = MaxShadowSupplementSlots
	}

	// Clamp static coins
	if len(c.CoinSource.StaticCoins) > MaxCandidateCoins {
		c.CoinSource.StaticCoins = c.CoinSource.StaticCoins[:MaxCandidateCoins]
	}

	// Clamp kline count
	if c.Indicators.Klines.PrimaryCount < MinKlineCount {
		c.Indicators.Klines.PrimaryCount = MinKlineCount
	}
	if c.Indicators.Klines.PrimaryCount > MaxKlineCount {
		c.Indicators.Klines.PrimaryCount = MaxKlineCount
	}
	if c.Indicators.Klines.LongerCount > MaxKlineCount {
		c.Indicators.Klines.LongerCount = MaxKlineCount
	}

	// Clean per-timeframe bar count overrides: clamp each into
	// [1, MaxKlineCount] and drop entries for timeframes that are no
	// longer selected (the primary timeframe always stays valid).
	if len(c.Indicators.Klines.TimeframeCounts) > 0 {
		keep := make(map[string]bool, len(c.Indicators.Klines.SelectedTimeframes)+1)
		for _, tf := range c.Indicators.Klines.SelectedTimeframes {
			keep[tf] = true
		}
		if c.Indicators.Klines.PrimaryTimeframe != "" {
			keep[c.Indicators.Klines.PrimaryTimeframe] = true
		}
		cleaned := make(map[string]int, len(c.Indicators.Klines.TimeframeCounts))
		for tf, cnt := range c.Indicators.Klines.TimeframeCounts {
			if len(keep) > 0 && !keep[tf] {
				continue
			}
			if cnt < 1 {
				cnt = 1
			}
			if cnt > MaxKlineCount {
				cnt = MaxKlineCount
			}
			cleaned[tf] = cnt
		}
		if len(cleaned) > 0 {
			c.Indicators.Klines.TimeframeCounts = cleaned
		} else {
			c.Indicators.Klines.TimeframeCounts = nil
		}
	}

	// Clamp timeframes
	if len(c.Indicators.Klines.SelectedTimeframes) > MaxTimeframes {
		c.Indicators.Klines.SelectedTimeframes = c.Indicators.Klines.SelectedTimeframes[:MaxTimeframes]
	}

	// Clamp max positions
	if c.RiskControl.MaxPositions < 1 {
		c.RiskControl.MaxPositions = 1
	}
	if c.RiskControl.MaxPositions > MaxPositions {
		c.RiskControl.MaxPositions = MaxPositions
	}

	// Clamp leverage limits to the platform-wide bounds (1–125x). Within
	// these bounds the strategy's configured value is the real cap: kernel
	// decision validation clamps AI decisions to exactly these numbers.
	if c.RiskControl.BTCETHMaxLeverage < MinLeverage {
		c.RiskControl.BTCETHMaxLeverage = MinLeverage
	}
	if c.RiskControl.BTCETHMaxLeverage > MaxBTCETHLeverage {
		c.RiskControl.BTCETHMaxLeverage = MaxBTCETHLeverage
	}
	if c.RiskControl.AltcoinMaxLeverage < MinLeverage {
		c.RiskControl.AltcoinMaxLeverage = MinLeverage
	}
	if c.RiskControl.AltcoinMaxLeverage > MaxAltLeverage {
		c.RiskControl.AltcoinMaxLeverage = MaxAltLeverage
	}

	// Clamp position value ratio limits.
	if c.RiskControl.BTCETHMaxPositionValueRatio < MinPositionRatio {
		c.RiskControl.BTCETHMaxPositionValueRatio = MinPositionRatio
	}
	if c.RiskControl.BTCETHMaxPositionValueRatio > MaxPositionRatio {
		c.RiskControl.BTCETHMaxPositionValueRatio = MaxPositionRatio
	}
	if c.RiskControl.AltcoinMaxPositionValueRatio < MinPositionRatio {
		c.RiskControl.AltcoinMaxPositionValueRatio = MinPositionRatio
	}
	if c.RiskControl.AltcoinMaxPositionValueRatio > MaxPositionRatio {
		c.RiskControl.AltcoinMaxPositionValueRatio = MaxPositionRatio
	}
	// Universal per-position hard cap (mirrors the runtime enforcement in
	// trader.enforcePositionValueRatio): no strategy may size a single
	// position beyond the autopilot maximum ratio.
	if c.RiskControl.BTCETHMaxPositionValueRatio > AutopilotMaxPositionValueRatio {
		c.RiskControl.BTCETHMaxPositionValueRatio = AutopilotMaxPositionValueRatio
	}
	if c.RiskControl.AltcoinMaxPositionValueRatio > AutopilotMaxPositionValueRatio {
		c.RiskControl.AltcoinMaxPositionValueRatio = AutopilotMaxPositionValueRatio
	}

	// Clamp risk parameters and entry requirements.
	if c.RiskControl.MinRiskRewardRatio < MinRiskReward {
		c.RiskControl.MinRiskRewardRatio = MinRiskReward
	}
	if c.RiskControl.MinRiskRewardRatio > MaxRiskReward {
		c.RiskControl.MinRiskRewardRatio = MaxRiskReward
	}
	if c.RiskControl.MaxMarginUsage < MinMarginUsage {
		c.RiskControl.MaxMarginUsage = MinMarginUsage
	}
	if c.RiskControl.MaxMarginUsage > MaxMarginUsage {
		c.RiskControl.MaxMarginUsage = MaxMarginUsage
	}
	if c.RiskControl.MinPositionSize < MinPositionSize {
		c.RiskControl.MinPositionSize = MinPositionSize
	}
	if c.RiskControl.MinPositionSize > MaxPositionSize {
		c.RiskControl.MinPositionSize = MaxPositionSize
	}
	if c.RiskControl.MinConfidence < MinConfidence {
		c.RiskControl.MinConfidence = MinConfidence
	}
	if c.RiskControl.MinConfidence > MaxConfidence {
		c.RiskControl.MinConfidence = MaxConfidence
	}
	// P45 code-confidence gate: ceiling/non-negative clamped only (0 = off).
	if c.RiskControl.MinCodeConfidence < 0 {
		c.RiskControl.MinCodeConfidence = 0
	}
	if c.RiskControl.MinCodeConfidence > MaxConfidence {
		c.RiskControl.MinCodeConfidence = MaxConfidence
	}
	// P42 execution guards: ceiling-clamped only. Zero means OFF and
	// must stay reachable (the P41 audit showed a floor would
	// silently re-enable a guard the user turned off).
	if c.RiskControl.MaxRiskPerTradePct < 0 {
		c.RiskControl.MaxRiskPerTradePct = 0
	}
	if c.RiskControl.MaxRiskPerTradePct > 10 {
		c.RiskControl.MaxRiskPerTradePct = 10
	}
	if c.RiskControl.MinStopATRMultiple < 0 {
		c.RiskControl.MinStopATRMultiple = 0
	}
	if c.RiskControl.MinStopATRMultiple > 5 {
		c.RiskControl.MinStopATRMultiple = 5
	}
	// P46-1 price-drift execution guard: ceiling clamps only (0 = off).
	if c.RiskControl.PriceDriftMaxATR < 0 {
		c.RiskControl.PriceDriftMaxATR = 0
	}
	if c.RiskControl.PriceDriftMaxATR > 3.0 {
		c.RiskControl.PriceDriftMaxATR = 3.0
	}
	if c.RiskControl.PriceDriftMinRR < 0 {
		c.RiskControl.PriceDriftMinRR = 0
	}
	if c.RiskControl.PriceDriftMinRR > MaxRiskReward {
		c.RiskControl.PriceDriftMinRR = MaxRiskReward
	}
	// P44 protector: ceiling clamps only — the mode string is the
	// on/off switch, so zero numeric values must stay reachable (they
	// select the code defaults when the protector is enabled).
	if c.RiskControl.ProtectorTriggerR < 0 {
		c.RiskControl.ProtectorTriggerR = 0
	}
	if c.RiskControl.ProtectorTriggerR > 3 {
		c.RiskControl.ProtectorTriggerR = 3
	}
	if c.RiskControl.ProtectorPartialRatio < 0 {
		c.RiskControl.ProtectorPartialRatio = 0
	}
	if c.RiskControl.ProtectorPartialRatio > 0.9 {
		c.RiskControl.ProtectorPartialRatio = 0.9
	}
	if c.RiskControl.ProtectorBEBufferR < 0 {
		c.RiskControl.ProtectorBEBufferR = 0
	}
	if c.RiskControl.ProtectorBEBufferR > 0.5 {
		c.RiskControl.ProtectorBEBufferR = 0.5
	}
	if c.RiskControl.ProtectorTrailStartR < 0 {
		c.RiskControl.ProtectorTrailStartR = 0
	}
	if c.RiskControl.ProtectorTrailStartR > 5 {
		c.RiskControl.ProtectorTrailStartR = 5
	}
	if c.RiskControl.ProtectorTrailOffsetR < 0 {
		c.RiskControl.ProtectorTrailOffsetR = 0
	}
	if c.RiskControl.ProtectorTrailOffsetR > 2 {
		c.RiskControl.ProtectorTrailOffsetR = 2
	}
	// P45/P1-2 stagnation: ceiling clamps only, same rationale as
	// the protector (zero selects the code defaults once enabled).
	// The floor is an R loss bound, so its valid range is [-2, 0].
	if c.RiskControl.StagnationHoldMinutes < 0 {
		c.RiskControl.StagnationHoldMinutes = 0
	}
	if c.RiskControl.StagnationHoldMinutes > 1440 {
		c.RiskControl.StagnationHoldMinutes = 1440
	}
	if c.RiskControl.StagnationPeakMaxR < 0 {
		c.RiskControl.StagnationPeakMaxR = 0
	}
	if c.RiskControl.StagnationPeakMaxR > 3 {
		c.RiskControl.StagnationPeakMaxR = 3
	}
	if c.RiskControl.StagnationCurMaxR < 0 {
		c.RiskControl.StagnationCurMaxR = 0
	}
	if c.RiskControl.StagnationCurMaxR > 3 {
		c.RiskControl.StagnationCurMaxR = 3
	}
	if c.RiskControl.StagnationFloorR < -2 {
		c.RiskControl.StagnationFloorR = -2
	}
	if c.RiskControl.StagnationFloorR > 0 {
		c.RiskControl.StagnationFloorR = 0
	}
	// P47 right-tail exit & maker entry: ceiling clamps only (0 = default
	// 12h / 10m once the corresponding boolean mode flag is enabled).
	if c.RiskControl.P47TimeExitHours < 0 {
		c.RiskControl.P47TimeExitHours = 0
	}
	if c.RiskControl.P47TimeExitHours > 168 {
		c.RiskControl.P47TimeExitHours = 168
	}
	if c.RiskControl.P47MakerTimeoutMinutes < 0 {
		c.RiskControl.P47MakerTimeoutMinutes = 0
	}
	if c.RiskControl.P47MakerTimeoutMinutes > 120 {
		c.RiskControl.P47MakerTimeoutMinutes = 120
	}
	// Multi-route & symmetric short gate parameters (§5.2, §5.5): ceiling
	// clamps only so 0/false stays 100% default-off and byte-identical to
	// baseline when unset.
	if c.RiskControl.RouteProbationRiskPct < 0 {
		c.RiskControl.RouteProbationRiskPct = 0
	}
	if c.RiskControl.RouteProbationRiskPct > 10 {
		c.RiskControl.RouteProbationRiskPct = 10
	}
	if c.RiskControl.MaxSameSidePerBucket < 0 {
		c.RiskControl.MaxSameSidePerBucket = 0
	}
	if c.RiskControl.MaxSameSidePerBucket > MaxPositions {
		c.RiskControl.MaxSameSidePerBucket = MaxPositions
	}
	// Under MultiRouteEnabled, MaxSameSideOpensPerHour == 0 defaults to 1 at
	// arbitration time while < 0 (canonicalized to -1) explicitly disables the
	// hourly same-side cap. When MultiRouteEnabled is false, < 0 clamps to 0.
	if c.CoinSource.MultiRouteEnabled {
		if c.RiskControl.MaxSameSideOpensPerHour < -1 {
			c.RiskControl.MaxSameSideOpensPerHour = -1
		}
	} else if c.RiskControl.MaxSameSideOpensPerHour < 0 {
		c.RiskControl.MaxSameSideOpensPerHour = 0
	}
	if c.RiskControl.MaxSameSideOpensPerHour > MaxPositions {
		c.RiskControl.MaxSameSideOpensPerHour = MaxPositions
	}
	if c.RiskControl.DailyLossLimitPct < 0 {
		c.RiskControl.DailyLossLimitPct = 0
	}
	if c.RiskControl.DailyLossLimitPct > 100 {
		c.RiskControl.DailyLossLimitPct = 100
	}
	if c.RiskControl.PriceDriftMaxAdverseATR < 0 {
		c.RiskControl.PriceDriftMaxAdverseATR = 0
	}
	if c.RiskControl.PriceDriftMaxAdverseATR > 3.0 {
		c.RiskControl.PriceDriftMaxAdverseATR = 3.0
	}
	if len(c.CoinSource.Routes) > 0 {
		for k, rc := range c.CoinSource.Routes {
			if rc.TimeExitHours < 0 {
				rc.TimeExitHours = 0
			}
			if rc.TimeExitHours > 168 {
				rc.TimeExitHours = 168
			}
			c.CoinSource.Routes[k] = rc
		}
	}

	// Clamp grid trading parameters (P32/#22). ClampLimits previously
	// never looked at GridConfig at all: leverage, grid count,
	// investment and the percentage limits were saved exactly as sent
	// and the backtest simulator consumed them raw (a 500x grid ran
	// as-is). The bounds mirror the documented grid contract — the
	// same 1–20 leverage range the grid editor exposes.
	if c.GridConfig != nil {
		ClampGridConfig(c.GridConfig)
	}
}

// Grid leverage bounds: the grid editor and the GridStrategyConfig
// contract both document 1–20 (unlike AI strategies, whose configured
// leverage cap runs to 125).
const (
	MinGridLeverage = 1
	MaxGridLeverage = 20
	MinGridCount    = 5
	MaxGridCount    = 50
)

// ClampGridConfig brings a grid config inside its documented bounds.
// Shared by StrategyConfig.ClampLimits and the backtest validator so a
// grid runs with the same values live and in simulation.
func ClampGridConfig(g *GridStrategyConfig) {
	if g == nil {
		return
	}
	if g.Leverage < MinGridLeverage {
		g.Leverage = MinGridLeverage
	}
	if g.Leverage > MaxGridLeverage {
		g.Leverage = MaxGridLeverage
	}
	if g.GridCount < MinGridCount {
		g.GridCount = MinGridCount
	}
	if g.GridCount > MaxGridCount {
		g.GridCount = MaxGridCount
	}
	if g.TotalInvestment < MinPositionSize {
		g.TotalInvestment = MinPositionSize
	}
	for _, pct := range []*float64{&g.MaxDrawdownPct, &g.StopLossPct, &g.DailyLossLimitPct} {
		if *pct < 0 {
			*pct = 0
		}
		if *pct > 100 {
			*pct = 100
		}
	}
	if g.DirectionBiasRatio < 0 {
		g.DirectionBiasRatio = 0
	}
	if g.DirectionBiasRatio > 1 {
		g.DirectionBiasRatio = 1
	}
	if g.ATRMultiplier < 0 {
		g.ATRMultiplier = 0
	}
	if g.UseATRBounds && g.ATRMultiplier == 0 {
		g.ATRMultiplier = 2.0 // documented default
	}
	if g.UpperPrice < 0 {
		g.UpperPrice = 0
	}
	if g.LowerPrice < 0 {
		g.LowerPrice = 0
	}
	if g.UpperPrice > 0 && g.LowerPrice > 0 && g.LowerPrice >= g.UpperPrice {
		// Inverted explicit bounds are unusable; fall back to
		// auto-calculated bounds rather than running a crossed grid.
		g.UpperPrice = 0
		g.LowerPrice = 0
	}
}

// NormalizeProductSchema keeps saved strategy JSON aligned with the product
// editor schema. LLMs may emit user-facing labels such as "AI500"; persistence
// must use the exact frontend/backend enum values.
func (c *StrategyConfig) NormalizeProductSchema() {
	c.StrategyType = normalizeStrategyType(c.StrategyType)
	c.CoinSource.normalizeAI500Advanced()
	c.CoinSource.normalizeMultiRoutes()
	c.CoinSource.normalizeShadowSupplement()
	c.CoinSource.StaticCoins = normalizeSymbols(c.CoinSource.StaticCoins)
	c.CoinSource.ExcludedCoins = normalizeSymbols(c.CoinSource.ExcludedCoins)
	c.CoinSource.SourceType = normalizeCoinSourceType(c.CoinSource.SourceType)
	if c.CoinSource.SourceType == "" {
		c.CoinSource.SourceType = inferCoinSourceType(c.CoinSource)
	}

	switch c.CoinSource.SourceType {
	case "ai500":
		c.CoinSource.UseAI500 = true
		c.CoinSource.UseOITop = false
		c.CoinSource.UseOILow = false
		c.CoinSource.UseHyperAll = false
		c.CoinSource.UseHyperMain = false
		if c.CoinSource.AI500Limit <= 0 {
			c.CoinSource.AI500Limit = DefaultAI500Limit
		}
	case "oi_top":
		c.CoinSource.UseAI500 = false
		c.CoinSource.UseOITop = true
		c.CoinSource.UseOILow = false
		c.CoinSource.UseHyperAll = false
		c.CoinSource.UseHyperMain = false
		if c.CoinSource.OITopLimit <= 0 {
			c.CoinSource.OITopLimit = 3
		}
	case "oi_low":
		c.CoinSource.UseAI500 = false
		c.CoinSource.UseOITop = false
		c.CoinSource.UseOILow = true
		c.CoinSource.UseHyperAll = false
		c.CoinSource.UseHyperMain = false
		if c.CoinSource.OILowLimit <= 0 {
			c.CoinSource.OILowLimit = 3
		}
	case "static":
		c.CoinSource.UseAI500 = false
		c.CoinSource.UseOITop = false
		c.CoinSource.UseOILow = false
		c.CoinSource.UseHyperAll = false
		c.CoinSource.UseHyperMain = false
	case "hyper_all":
		c.CoinSource.UseAI500 = false
		c.CoinSource.UseOITop = false
		c.CoinSource.UseOILow = false
		c.CoinSource.UseHyperAll = true
		c.CoinSource.UseHyperMain = false
	case "hyper_main":
		c.CoinSource.UseAI500 = false
		c.CoinSource.UseOITop = false
		c.CoinSource.UseOILow = false
		c.CoinSource.UseHyperAll = false
		c.CoinSource.UseHyperMain = true
		if c.CoinSource.HyperMainLimit <= 0 {
			c.CoinSource.HyperMainLimit = MaxCandidateCoins
		}
	case "mixed":
		// Preserve active boolean source flags and per-source defaults instead
		// of falling into default: and wiping "mixed" to "static".
		if c.CoinSource.UseAI500 && c.CoinSource.AI500Limit <= 0 {
			c.CoinSource.AI500Limit = DefaultAI500Limit
		}
		if c.CoinSource.UseOITop && c.CoinSource.OITopLimit <= 0 {
			c.CoinSource.OITopLimit = 3
		}
		if c.CoinSource.UseOILow && c.CoinSource.OILowLimit <= 0 {
			c.CoinSource.OILowLimit = 3
		}
		if c.CoinSource.UseHyperMain && c.CoinSource.HyperMainLimit <= 0 {
			c.CoinSource.HyperMainLimit = MaxCandidateCoins
		}
	case "hyper_rank":
		c.CoinSource.UseAI500 = false
		c.CoinSource.UseOITop = false
		c.CoinSource.UseOILow = false
		c.CoinSource.UseHyperAll = false
		c.CoinSource.UseHyperMain = false
		if c.CoinSource.HyperRankCategory == "" {
			c.CoinSource.HyperRankCategory = "stock"
		}
		if c.CoinSource.HyperRankDirection == "" {
			c.CoinSource.HyperRankDirection = "gainers"
		}
		if c.CoinSource.HyperRankLimit <= 0 {
			c.CoinSource.HyperRankLimit = 5
		}
	default:
		// Unknown or removed source types (including the legacy
		// "vergex_signal") degrade to the static source: trade the
		// strategy's own coin list, with every dynamic source off.
		c.CoinSource.SourceType = "static"
		c.CoinSource.UseAI500 = false
		c.CoinSource.UseOITop = false
		c.CoinSource.UseOILow = false
		c.CoinSource.UseHyperAll = false
		c.CoinSource.UseHyperMain = false
	}

	c.Indicators.Klines.PrimaryTimeframe = normalizeTimeframe(c.Indicators.Klines.PrimaryTimeframe)
	c.Indicators.Klines.LongerTimeframe = normalizeTimeframe(c.Indicators.Klines.LongerTimeframe)
	c.Indicators.Klines.SelectedTimeframes = normalizeTimeframes(c.Indicators.Klines.SelectedTimeframes)
	if len(c.Indicators.Klines.SelectedTimeframes) > 0 {
		c.Indicators.Klines.EnableMultiTimeframe = true
	}
}

func normalizeStrategyType(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "grid", "grid_strategy", "grid-trading", "grid trading", "grid_trading", "grid strategy":
		return "grid_trading"
	case "", "ai", "ai_strategy", "ai-trading", "ai trading", "ai_trading", "ai strategy", "ai smart strategy":
		return "ai_trading"
	default:
		return value
	}
}

func normalizeCoinSourceType(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	compact := strings.NewReplacer(" ", "", "_", "", "-", "", "datasource", "", "coinselection", "", "coin", "").Replace(value)
	switch {
	case compact == "":
		return ""
	case strings.Contains(compact, "ai500"):
		return "ai500"
	case strings.Contains(compact, "oitop") || strings.Contains(value, "oi top") || strings.Contains(value, "highest open interest") || strings.Contains(value, "top open interest"):
		return "oi_top"
	case strings.Contains(compact, "oilow") || strings.Contains(value, "oi low") || strings.Contains(value, "lowest open interest") || strings.Contains(value, "low open interest"):
		return "oi_low"
	case strings.Contains(compact, "hyperrank"):
		return "hyper_rank"
	case strings.Contains(compact, "vergex") || strings.Contains(compact, "claw402") || strings.Contains(compact, "dynamicranking") || strings.Contains(value, "dynamic board") || strings.Contains(value, "gainers board") || strings.Contains(value, "signal board"):
		// The Vergex/Claw402 signal service was removed in P2; legacy labels
		// degrade to the static source (the strategy's own coin list).
		return "static"
	case strings.Contains(compact, "hyperall"):
		return "hyper_all"
	case strings.Contains(compact, "hypermain"):
		return "hyper_main"
	case compact == "mixed" || strings.Contains(compact, "mixed"):
		return "mixed"
	case strings.Contains(value, "static") || strings.Contains(value, "fixed"):
		return "static"
	default:
		return value
	}
}

func inferCoinSourceType(source CoinSourceConfig) string {
	switch {
	case len(source.StaticCoins) > 0:
		return "static"
	case source.UseAI500:
		return "ai500"
	case source.UseOITop:
		return "oi_top"
	case source.UseOILow:
		return "oi_low"
	case source.UseHyperAll:
		return "hyper_all"
	case source.UseHyperMain:
		return "hyper_main"
	// Legacy Vergex-shaped configs carry no recognized flag and degrade to
	// the static source via the default branch below.
	case source.HyperRankCategory != "" || source.HyperRankDirection != "" || source.HyperRankLimit > 0:
		return "hyper_rank"
	default:
		return "static"
	}
}

func normalizeSymbols(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range splitLooseStringList(values) {
		value = strings.ToUpper(strings.TrimSpace(value))
		value = strings.Trim(value, "，,;； ")
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func normalizeTimeframes(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range splitLooseStringList(values) {
		tf := normalizeTimeframe(value)
		if tf == "" || seen[tf] {
			continue
		}
		seen[tf] = true
		out = append(out, tf)
	}
	return out
}

func splitLooseStringList(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	joined := strings.TrimSpace(strings.Join(values, ","))
	if strings.HasPrefix(joined, "[") && strings.HasSuffix(joined, "]") {
		var parsed []string
		if err := json.Unmarshal([]byte(joined), &parsed); err == nil {
			return parsed
		}
	}
	parts := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
			var parsed []string
			if err := json.Unmarshal([]byte(value), &parsed); err == nil {
				parts = append(parts, parsed...)
				continue
			}
		}
		value = strings.Trim(value, "[]")
		for _, part := range strings.FieldsFunc(value, func(r rune) bool {
			return r == ',' || r == '，' || r == ';' || r == '；' || r == '\n'
		}) {
			part = strings.Trim(strings.TrimSpace(part), "\"'")
			if part != "" {
				parts = append(parts, part)
			}
		}
	}
	return parts
}

func normalizeTimeframe(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.Trim(value, "\"', . ")
	if value == "" {
		return ""
	}
	aliases := map[string]string{
		"1 minute":  "1m",
		"3 minute":  "3m",
		"5 minute":  "5m",
		"15 minute": "15m",
		"30 minute": "30m",
		"1 hour":    "1h",
		"2 hour":    "2h",
		"4 hour":    "4h",
		"6 hour":    "6h",
		"8 hour":    "8h",
		"12 hour":   "12h",
		"1 day":     "1d",
		"3 day":     "3d",
		"1 week":    "1w",
	}
	if alias, ok := aliases[value]; ok {
		return alias
	}
	allowed := map[string]bool{
		"1m": true, "3m": true, "5m": true, "15m": true, "30m": true,
		"1h": true, "2h": true, "4h": true, "6h": true, "8h": true, "12h": true,
		"1d": true, "3d": true, "1w": true,
	}
	if !allowed[value] {
		return ""
	}
	return value
}

// MergeStrategyConfig applies a partial JSON-style patch onto a full strategy config.
// Nested objects are merged recursively so omitted fields keep their previous values.
func MergeStrategyConfig(base StrategyConfig, patch map[string]any) (StrategyConfig, error) {
	baseJSON, err := json.Marshal(base)
	if err != nil {
		return StrategyConfig{}, err
	}

	var mergedMap map[string]any
	if err := json.Unmarshal(baseJSON, &mergedMap); err != nil {
		return StrategyConfig{}, err
	}

	normalizeStrategyConfigPatch(patch)
	if fmt.Sprint(patch["strategy_type"]) == "grid_trading" {
		ensureDefaultGridConfigMap(mergedMap)
	}
	mergeJSONMaps(mergedMap, patch)

	mergedJSON, err := json.Marshal(mergedMap)
	if err != nil {
		return StrategyConfig{}, err
	}

	var merged StrategyConfig
	if err := json.Unmarshal(mergedJSON, &merged); err != nil {
		return StrategyConfig{}, err
	}
	return merged, nil
}

func DefaultGridStrategyConfig() GridStrategyConfig {
	return GridStrategyConfig{
		Symbol:                "BTCUSDT",
		GridCount:             10,
		TotalInvestment:       1000,
		Leverage:              5,
		UpperPrice:            0,
		LowerPrice:            0,
		UseATRBounds:          true,
		ATRMultiplier:         2.0,
		Distribution:          "gaussian",
		MaxDrawdownPct:        15,
		StopLossPct:           5,
		DailyLossLimitPct:     10,
		UseMakerOnly:          true,
		EnableDirectionAdjust: false,
		DirectionBiasRatio:    0.7,
	}
}

func ensureDefaultGridConfigMap(config map[string]any) {
	if config == nil {
		return
	}
	if existing, ok := config["grid_config"].(map[string]any); ok && len(existing) > 0 {
		return
	}
	defaultGrid := DefaultGridStrategyConfig()
	raw, err := json.Marshal(defaultGrid)
	if err != nil {
		return
	}
	var gridMap map[string]any
	if err := json.Unmarshal(raw, &gridMap); err != nil {
		return
	}
	config["grid_config"] = gridMap
}

func normalizeStrategyConfigPatch(patch map[string]any) {
	if patch == nil {
		return
	}

	if gridConfig, hasGrid := patch["grid_config"]; hasGrid && gridConfig != nil {
		if _, hasType := patch["strategy_type"]; !hasType {
			patch["strategy_type"] = "grid_trading"
		}
	}

	aiKeys := []string{"coin_source", "indicators", "risk_control", "prompt_sections", "custom_prompt"}
	for _, key := range aiKeys {
		value, ok := patch[key]
		if !ok {
			continue
		}
		aiConfig, _ := patch["ai_config"].(map[string]any)
		if aiConfig == nil {
			aiConfig = map[string]any{}
			patch["ai_config"] = aiConfig
		}
		aiConfig[key] = value
		delete(patch, key)
	}

	if aiConfig, ok := patch["ai_config"].(map[string]any); ok && aiConfig != nil {
		normalizeP47ShorthandsInAIConfig(aiConfig)
	}

	if fmt.Sprint(patch["strategy_type"]) == "grid_trading" {
		delete(patch, "ai_config")
	}

	if _, hasType := patch["strategy_type"]; hasType {
		return
	}
	if gridConfig, hasGrid := patch["grid_config"]; hasGrid && gridConfig != nil {
		patch["strategy_type"] = "grid_trading"
	}
}

func normalizeP47ShorthandsInAIConfig(aiConfig map[string]any) {
	moveShorthand := func(shorthandKey, sectionKey, nestedKey string) {
		val, hasShorthand := aiConfig[shorthandKey]
		if !hasShorthand {
			return
		}
		delete(aiConfig, shorthandKey)
		section, ok := aiConfig[sectionKey].(map[string]any)
		if !ok || section == nil {
			section = map[string]any{}
			aiConfig[sectionKey] = section
		}
		if _, exists := section[nestedKey]; !exists {
			section[nestedKey] = val
		}
	}

	moveShorthand("p47_h1_enabled", "coin_source", "p47_h1_enabled")
	moveShorthand("p47_exit_mode", "risk_control", "p47_exit_mode")
	moveShorthand("p47_time_exit_hours", "risk_control", "p47_time_exit_hours")
	moveShorthand("p47_wide_trailing_enabled", "risk_control", "p47_wide_trailing_enabled")
	moveShorthand("p47_maker_entry", "risk_control", "p47_maker_entry")
	moveShorthand("p47_maker_timeout_minutes", "risk_control", "p47_maker_timeout_minutes")
}

func mergeJSONMaps(dst, src map[string]any) {
	for key, srcVal := range src {
		if key == "routes" {
			if srcVal == nil {
				delete(dst, key)
				continue
			}
			if srcMap, srcIsMap := srcVal.(map[string]any); srcIsMap && len(srcMap) == 0 {
				delete(dst, key)
				continue
			}
		}
		srcMap, srcIsMap := srcVal.(map[string]any)
		dstMap, dstIsMap := dst[key].(map[string]any)
		if srcIsMap && dstIsMap {
			mergeJSONMaps(dstMap, srcMap)
			continue
		}
		dst[key] = srcVal
	}
}

func StrategyClampWarnings(before, after StrategyConfig, lang string) []string {
	if lang != "zh" {
		lang = "en"
	}
	warnings := make([]string, 0, 8)
	appendInt := func(labelZH, labelEN string, from, to int) {
		if from == to {
			return
		}
		if lang == "zh" {
			warnings = append(warnings, fmt.Sprintf("%s adjusted from %d to %d", labelZH, from, to))
			return
		}
		warnings = append(warnings, fmt.Sprintf("%s adjusted from %d to %d", labelEN, from, to))
	}
	appendFloat := func(labelZH, labelEN string, from, to float64) {
		if from == to {
			return
		}
		if lang == "zh" {
			warnings = append(warnings, fmt.Sprintf("%s adjusted from %.2f to %.2f", labelZH, from, to))
			return
		}
		warnings = append(warnings, fmt.Sprintf("%s adjusted from %.2f to %.2f", labelEN, from, to))
	}

	appendInt("Max Positions", "max_positions", before.RiskControl.MaxPositions, after.RiskControl.MaxPositions)
	appendInt("BTC/ETH Max Leverage", "btc_eth_max_leverage", before.RiskControl.BTCETHMaxLeverage, after.RiskControl.BTCETHMaxLeverage)
	appendInt("Altcoin Max Leverage", "altcoin_max_leverage", before.RiskControl.AltcoinMaxLeverage, after.RiskControl.AltcoinMaxLeverage)
	appendFloat("BTC/ETH Max Position Value Ratio", "btc_eth_max_position_value_ratio", before.RiskControl.BTCETHMaxPositionValueRatio, after.RiskControl.BTCETHMaxPositionValueRatio)
	appendFloat("Altcoin Max Position Value Ratio", "altcoin_max_position_value_ratio", before.RiskControl.AltcoinMaxPositionValueRatio, after.RiskControl.AltcoinMaxPositionValueRatio)
	appendFloat("Min Risk/Reward Ratio", "min_risk_reward_ratio", before.RiskControl.MinRiskRewardRatio, after.RiskControl.MinRiskRewardRatio)
	appendFloat("Max Margin Usage", "max_margin_usage", before.RiskControl.MaxMarginUsage, after.RiskControl.MaxMarginUsage)
	appendFloat("Min Position Size", "min_position_size", before.RiskControl.MinPositionSize, after.RiskControl.MinPositionSize)
	appendInt("Min Confidence", "min_confidence", before.RiskControl.MinConfidence, after.RiskControl.MinConfidence)
	// P42.1: the P42 guards were missing here — out-of-range API
	// values were clamped silently with no warning returned.
	appendFloat("Max Risk Per Trade %", "max_risk_per_trade_pct", before.RiskControl.MaxRiskPerTradePct, after.RiskControl.MaxRiskPerTradePct)
	appendFloat("Min Stop ATR Multiple", "min_stop_atr_multiple", before.RiskControl.MinStopATRMultiple, after.RiskControl.MinStopATRMultiple)

	// Coin source limits
	if before.CoinSource.AI500Limit > after.CoinSource.AI500Limit {
		appendInt("AI500 Limit", "ai500_limit", before.CoinSource.AI500Limit, after.CoinSource.AI500Limit)
	}
	if before.CoinSource.OITopLimit > after.CoinSource.OITopLimit {
		appendInt("OI Top Limit", "oi_top_limit", before.CoinSource.OITopLimit, after.CoinSource.OITopLimit)
	}
	if before.CoinSource.OILowLimit > after.CoinSource.OILowLimit {
		appendInt("OI Low Limit", "oi_low_limit", before.CoinSource.OILowLimit, after.CoinSource.OILowLimit)
	}
	if before.CoinSource.HyperMainLimit < 0 || before.CoinSource.HyperMainLimit > after.CoinSource.HyperMainLimit {
		appendInt("Hyperliquid Main Limit", "hyper_main_limit", before.CoinSource.HyperMainLimit, after.CoinSource.HyperMainLimit)
	}
	appendInt("AI500 Funnel Stage-1 Limit", "ai500_funnel_stage1_limit", before.CoinSource.AI500FunnelStage1Limit, after.CoinSource.AI500FunnelStage1Limit)
	appendInt("AI500 Funnel Prompt Limit", "ai500_funnel_prompt_limit", before.CoinSource.AI500FunnelPromptLimit, after.CoinSource.AI500FunnelPromptLimit)
	appendFloat("AI500 Funnel Min Room ATR", "ai500_funnel_min_room_atr", before.CoinSource.AI500FunnelMinRoomATR, after.CoinSource.AI500FunnelMinRoomATR)
	appendInt("AI500 Funnel Pool Depth", "funnel_pool_depth", before.CoinSource.FunnelPoolDepth, after.CoinSource.FunnelPoolDepth)
	appendInt("AI500 Funnel Send Quota", "funnel_send_quota", before.CoinSource.FunnelSendQuota, after.CoinSource.FunnelSendQuota)
	appendInt("Shadow Supplement Max Slots", "shadow_supplement_max_slots", before.CoinSource.ShadowSupplementMaxSlots, after.CoinSource.ShadowSupplementMaxSlots)

	// P44 profit protector
	appendFloat("Protector Trigger R", "protector_trigger_r", before.RiskControl.ProtectorTriggerR, after.RiskControl.ProtectorTriggerR)
	appendFloat("Protector Partial Ratio", "protector_partial_ratio", before.RiskControl.ProtectorPartialRatio, after.RiskControl.ProtectorPartialRatio)
	appendFloat("Protector BE Buffer R", "protector_be_buffer_r", before.RiskControl.ProtectorBEBufferR, after.RiskControl.ProtectorBEBufferR)
	appendFloat("Protector Trail Start R", "protector_trail_start_r", before.RiskControl.ProtectorTrailStartR, after.RiskControl.ProtectorTrailStartR)
	appendFloat("Protector Trail Offset R", "protector_trail_offset_r", before.RiskControl.ProtectorTrailOffsetR, after.RiskControl.ProtectorTrailOffsetR)

	// P45/P1-2 stagnation exit
	appendInt("Stagnation Hold Minutes", "stagnation_hold_minutes", before.RiskControl.StagnationHoldMinutes, after.RiskControl.StagnationHoldMinutes)
	appendFloat("Stagnation Peak Max R", "stagnation_peak_max_r", before.RiskControl.StagnationPeakMaxR, after.RiskControl.StagnationPeakMaxR)
	appendFloat("Stagnation Cur Max R", "stagnation_cur_max_r", before.RiskControl.StagnationCurMaxR, after.RiskControl.StagnationCurMaxR)
	appendFloat("Stagnation Floor R", "stagnation_floor_r", before.RiskControl.StagnationFloorR, after.RiskControl.StagnationFloorR)

	// P46-1 price-drift guard
	appendFloat("Price Drift Max ATR", "price_drift_max_atr", before.RiskControl.PriceDriftMaxATR, after.RiskControl.PriceDriftMaxATR)
	appendFloat("Price Drift Min R:R", "price_drift_min_rr", before.RiskControl.PriceDriftMinRR, after.RiskControl.PriceDriftMinRR)
	appendFloat("Price Drift Max Adverse ATR", "price_drift_max_adverse_atr", before.RiskControl.PriceDriftMaxAdverseATR, after.RiskControl.PriceDriftMaxAdverseATR)

	// P47 exit & maker timeouts
	appendFloat("P47 Time Exit Hours", "p47_time_exit_hours", before.RiskControl.P47TimeExitHours, after.RiskControl.P47TimeExitHours)
	appendFloat("P47 Maker Timeout Minutes", "p47_maker_timeout_minutes", before.RiskControl.P47MakerTimeoutMinutes, after.RiskControl.P47MakerTimeoutMinutes)

	// Multi-route & daily loss guard
	appendFloat("Route Probation Risk %", "route_probation_risk_pct", before.RiskControl.RouteProbationRiskPct, after.RiskControl.RouteProbationRiskPct)
	appendInt("Max Same Side Per Bucket", "max_same_side_per_bucket", before.RiskControl.MaxSameSidePerBucket, after.RiskControl.MaxSameSidePerBucket)
	appendInt("Max Same Side Opens Per Hour", "max_same_side_opens_per_hour", before.RiskControl.MaxSameSideOpensPerHour, after.RiskControl.MaxSameSideOpensPerHour)
	appendFloat("Daily Loss Limit %", "daily_loss_limit_pct", before.RiskControl.DailyLossLimitPct, after.RiskControl.DailyLossLimitPct)

	if len(after.CoinSource.Routes) > 0 && len(before.CoinSource.Routes) > 0 {
		keys := make([]string, 0, len(after.CoinSource.Routes))
		for k := range after.CoinSource.Routes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			afterRoute := after.CoinSource.Routes[k]
			beforeRoute, ok := before.CoinSource.Routes[k]
			if !ok {
				for bk, bv := range before.CoinSource.Routes {
					if strings.EqualFold(strings.TrimSpace(bk), k) {
						beforeRoute = bv
						ok = true
						break
					}
				}
			}
			if ok {
				appendFloat(
					fmt.Sprintf("Route %s Time Exit Hours", k),
					fmt.Sprintf("routes.%s.time_exit_hours", k),
					beforeRoute.TimeExitHours,
					afterRoute.TimeExitHours,
				)
			}
		}
	}
	return warnings
}

// StrategyStore strategy storage
type StrategyStore struct {
	db *gorm.DB
}

// Strategy strategy configuration
type Strategy struct {
	ID          string `gorm:"primaryKey" json:"id"`
	UserID      string `gorm:"column:user_id;not null;default:'';index" json:"user_id"`
	Name        string `gorm:"not null" json:"name"`
	Description string `gorm:"default:''" json:"description"`
	IsActive    bool   `gorm:"column:is_active;default:false;index" json:"is_active"`
	IsDefault   bool   `gorm:"column:is_default;default:false" json:"is_default"`
	IsPublic    bool   `gorm:"column:is_public;default:false;index" json:"is_public"` // whether visible in strategy market
	// ConfigVisible intentionally has NO gorm default (P24b): GORM treats
	// false as "unset" on insert and would substitute `default:true`,
	// silently overriding an author's explicit choice to hide the config
	// summary in the strategy market. Callers assign the value explicitly
	// (the create handler defaults it in code when no publish config is
	// supplied).
	ConfigVisible bool      `gorm:"column:config_visible;not null" json:"config_visible"` // whether config details are visible
	Config        string    `gorm:"not null;default:'{}'" json:"config"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (Strategy) TableName() string { return "strategies" }

// StrategyConfig strategy configuration details (JSON structure)
type StrategyConfig struct {
	// Strategy type: "ai_trading" (default) or "grid_trading"
	StrategyType string `json:"strategy_type,omitempty"`

	// language setting: "zh" for Chinese, "en" for English
	// This determines the language used for data formatting and prompt generation
	Language string `json:"language,omitempty"`
	// AI trading configuration fields are kept on the Go struct for engine
	// compatibility, but JSON persistence nests them under ai_config.
	CoinSource     CoinSourceConfig     `json:"-"`
	Indicators     IndicatorConfig      `json:"-"`
	CustomPrompt   string               `json:"-"`
	RiskControl    RiskControlConfig    `json:"-"`
	PromptSections PromptSectionsConfig `json:"-"`

	// Grid trading configuration (only used when StrategyType == "grid_trading")
	GridConfig *GridStrategyConfig `json:"grid_config,omitempty"`

	// Publish settings are shared by AI and grid strategies. The database still
	// stores the authoritative booleans on Strategy, but config JSON may carry
	// this object for agent/frontend schema consistency.
	PublishConfig *PublishStrategyConfig `json:"publish_config,omitempty"`
}

// AIStrategyConfig contains fields only used by AI trading strategies.
type AIStrategyConfig struct {
	CoinSource     CoinSourceConfig     `json:"coin_source"`
	Indicators     IndicatorConfig      `json:"indicators"`
	CustomPrompt   string               `json:"custom_prompt,omitempty"`
	RiskControl    RiskControlConfig    `json:"risk_control"`
	PromptSections PromptSectionsConfig `json:"prompt_sections,omitempty"`
}

// PublishStrategyConfig contains settings shared by all strategy types.
type PublishStrategyConfig struct {
	IsPublic      bool `json:"is_public"`
	ConfigVisible bool `json:"config_visible"`
}

// MarshalJSON writes the product-facing strategy schema:
// strategy_type + grid_config or ai_config + shared publish_config.
func (c StrategyConfig) MarshalJSON() ([]byte, error) {
	strategyType := strings.TrimSpace(c.StrategyType)
	if strategyType == "" {
		strategyType = "ai_trading"
	}

	out := struct {
		StrategyType  string                 `json:"strategy_type"`
		Language      string                 `json:"language,omitempty"`
		AIConfig      *AIStrategyConfig      `json:"ai_config,omitempty"`
		GridConfig    *GridStrategyConfig    `json:"grid_config,omitempty"`
		PublishConfig *PublishStrategyConfig `json:"publish_config,omitempty"`
	}{
		StrategyType:  strategyType,
		Language:      c.Language,
		PublishConfig: c.PublishConfig,
	}

	if strategyType == "grid_trading" {
		out.GridConfig = c.GridConfig
	} else {
		out.AIConfig = &AIStrategyConfig{
			CoinSource:     c.CoinSource,
			Indicators:     c.Indicators,
			CustomPrompt:   c.CustomPrompt,
			RiskControl:    c.RiskControl,
			PromptSections: c.PromptSections,
		}
	}

	return json.Marshal(out)
}

// UnmarshalJSON accepts both the new nested schema and old flat configs. Old
// top-level AI fields are normalized into the Go compatibility fields.
func (c *StrategyConfig) UnmarshalJSON(data []byte) error {
	type rawAIConfig struct {
		AIStrategyConfig
		P47H1Enabled           *bool    `json:"p47_h1_enabled"`
		P47ExitMode            *bool    `json:"p47_exit_mode"`
		P47TimeExitHours       *float64 `json:"p47_time_exit_hours"`
		P47WideTrailingEnabled *bool    `json:"p47_wide_trailing_enabled"`
		P47MakerEntry          *bool    `json:"p47_maker_entry"`
		P47MakerTimeoutMinutes *float64 `json:"p47_maker_timeout_minutes"`
	}
	type rawStrategyConfig struct {
		StrategyType  string                 `json:"strategy_type"`
		Language      string                 `json:"language"`
		AIConfig      *rawAIConfig           `json:"ai_config"`
		GridConfig    *GridStrategyConfig    `json:"grid_config"`
		PublishConfig *PublishStrategyConfig `json:"publish_config"`

		CoinSource     *CoinSourceConfig     `json:"coin_source"`
		Indicators     *IndicatorConfig      `json:"indicators"`
		CustomPrompt   *string               `json:"custom_prompt"`
		RiskControl    *RiskControlConfig    `json:"risk_control"`
		PromptSections *PromptSectionsConfig `json:"prompt_sections"`
	}

	var raw rawStrategyConfig
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	c.StrategyType = raw.StrategyType
	c.Language = raw.Language
	c.GridConfig = raw.GridConfig
	c.PublishConfig = raw.PublishConfig

	if raw.AIConfig != nil {
		c.CoinSource = raw.AIConfig.CoinSource
		c.Indicators = raw.AIConfig.Indicators
		c.CustomPrompt = raw.AIConfig.CustomPrompt
		c.RiskControl = raw.AIConfig.RiskControl
		c.PromptSections = raw.AIConfig.PromptSections
		// Allow top-level ai_config.p47_* shorthand in addition to
		// ai_config.coin_source.p47_h1_enabled and ai_config.risk_control.p47_*.
		if raw.AIConfig.P47H1Enabled != nil && !c.CoinSource.P47H1Enabled {
			c.CoinSource.P47H1Enabled = *raw.AIConfig.P47H1Enabled
		}
		if raw.AIConfig.P47ExitMode != nil && !c.RiskControl.P47ExitMode {
			c.RiskControl.P47ExitMode = *raw.AIConfig.P47ExitMode
		}
		if raw.AIConfig.P47TimeExitHours != nil && c.RiskControl.P47TimeExitHours == 0 {
			c.RiskControl.P47TimeExitHours = *raw.AIConfig.P47TimeExitHours
		}
		if raw.AIConfig.P47WideTrailingEnabled != nil && !c.RiskControl.P47WideTrailingEnabled {
			c.RiskControl.P47WideTrailingEnabled = *raw.AIConfig.P47WideTrailingEnabled
		}
		if raw.AIConfig.P47MakerEntry != nil && !c.RiskControl.P47MakerEntry {
			c.RiskControl.P47MakerEntry = *raw.AIConfig.P47MakerEntry
		}
		if raw.AIConfig.P47MakerTimeoutMinutes != nil && c.RiskControl.P47MakerTimeoutMinutes == 0 {
			c.RiskControl.P47MakerTimeoutMinutes = *raw.AIConfig.P47MakerTimeoutMinutes
		}
	} else {
		if raw.CoinSource != nil {
			c.CoinSource = *raw.CoinSource
		}
		if raw.Indicators != nil {
			c.Indicators = *raw.Indicators
		}
		if raw.CustomPrompt != nil {
			c.CustomPrompt = *raw.CustomPrompt
		}
		if raw.RiskControl != nil {
			c.RiskControl = *raw.RiskControl
		}
		if raw.PromptSections != nil {
			c.PromptSections = *raw.PromptSections
		}
	}

	if strings.TrimSpace(c.StrategyType) == "" && c.GridConfig != nil {
		c.StrategyType = "grid_trading"
	}
	return nil
}

// GridStrategyConfig grid trading specific configuration
type GridStrategyConfig struct {
	// Trading pair (e.g., "BTCUSDT")
	Symbol string `json:"symbol"`
	// Number of grid levels (5-50)
	GridCount int `json:"grid_count"`
	// Total investment in USDT
	TotalInvestment float64 `json:"total_investment"`
	// Leverage (1-20)
	Leverage int `json:"leverage"`
	// Upper price boundary (0 = auto-calculate from ATR)
	UpperPrice float64 `json:"upper_price"`
	// Lower price boundary (0 = auto-calculate from ATR)
	LowerPrice float64 `json:"lower_price"`
	// Use ATR to auto-calculate bounds
	UseATRBounds bool `json:"use_atr_bounds"`
	// ATR multiplier for bound calculation (default 2.0)
	ATRMultiplier float64 `json:"atr_multiplier"`
	// Position distribution: "uniform" | "gaussian" | "pyramid"
	Distribution string `json:"distribution"`
	// Maximum drawdown percentage before emergency exit
	MaxDrawdownPct float64 `json:"max_drawdown_pct"`
	// Stop loss percentage per position
	StopLossPct float64 `json:"stop_loss_pct"`
	// Daily loss limit percentage
	DailyLossLimitPct float64 `json:"daily_loss_limit_pct"`
	// Use maker-only orders for lower fees
	UseMakerOnly bool `json:"use_maker_only"`
	// Enable automatic grid direction adjustment based on box breakouts
	EnableDirectionAdjust bool `json:"enable_direction_adjust"`
	// Direction bias ratio for long_bias/short_bias modes (default 0.7 = 70%/30%)
	DirectionBiasRatio float64 `json:"direction_bias_ratio"`
}

// PromptSectionsConfig editable sections of System Prompt
type PromptSectionsConfig struct {
	// role definition (title + description)
	RoleDefinition string `json:"role_definition,omitempty"`
	// trading frequency awareness
	TradingFrequency string `json:"trading_frequency,omitempty"`
	// entry standards
	EntryStandards string `json:"entry_standards,omitempty"`
	// decision process
	DecisionProcess string `json:"decision_process,omitempty"`
}

// CoinSourceConfig coin source configuration
type CoinSourceConfig struct {
	// source type shown in the product editor: "static" | "ai500" | "oi_top" | "oi_low"
	SourceType string `json:"source_type"`
	// static coin list (used when source_type = "static")
	StaticCoins []string `json:"static_coins,omitempty"`
	// excluded coins list (filtered out from all sources)
	ExcludedCoins []string `json:"excluded_coins,omitempty"`
	// whether to use AI500 coin pool
	UseAI500 bool `json:"use_ai500"`
	// AI500 coin pool maximum count
	AI500Limit int `json:"ai500_limit,omitempty"`
	// P30 AI500 advanced settings (all optional; absent = global default
	// behavior). They apply at candidate-selection time: the latest
	// snapshot round is re-ranked per strategy (see
	// provider/localdata/selection.go).
	// Custom scoring weights; nil fields fall back to the global
	// DefaultScoreWeights component, a nil object to the full defaults.
	AI500Weights *AI500ScoreWeights `json:"ai500_weights,omitempty"`
	// Direction mode: "" | "both" | "long_only" | "long_short_split"
	AI500Direction string `json:"ai500_direction,omitempty"`
	// Include-pattern screens: a candidate must match at least one.
	// Only the include tags are valid here (overheated is an exclusion,
	// below); unknown tags are dropped at normalization.
	AI500Patterns []string `json:"ai500_patterns,omitempty"`
	// Exclude candidates matching the overheated pattern.
	AI500ExcludeOverheated bool `json:"ai500_exclude_overheated,omitempty"`
	// Exclude candidates carrying the top_gainer tag (P31: the round's
	// top-3 by raw 24h gain). top_gainer is also a valid include screen
	// (AI500Patterns); when both are set the exclusion wins.
	AI500ExcludeTopGainer bool `json:"ai500_exclude_top_gainer,omitempty"`
	// Tiered percentiles (majors = top 30 by liquidity) for scoring and
	// pattern checks. Default false = pooled percentiles.
	AI500Tiered bool `json:"ai500_tiered,omitempty"`
	// Minimum open-interest value in USDT (P39): candidates whose
	// sampled OI value (OI x price) falls below it are screened out at
	// selection time, and the kernel's fetch-stage backstop applies the
	// same floor to candidates from every source. Nil = the global
	// default ($5M); an explicit 0 disables the gate; negative values
	// are clamped to 0 (disabled) at normalization.
	AI500MinOIValueUSD *float64 `json:"ai500_min_oi_value_usd,omitempty"`
	// Revised AI500 regime funnel (Stage 0 market breadth regime + Stage 1
	// long/short corridors + Stage 2 5 gates/side; AI500-FUNNEL-OPUS-REVIEW-0101 §5).
	// Default selection_mode is "legacy" (when absent or "legacy") so existing
	// strategies stay 100% unchanged until explicitly flipped to "funnel".
	// All underlying thresholds are [UNVALIDATED].
	SelectionMode      string                  `json:"selection_mode,omitempty"`       // "legacy" | "funnel" (absent = "legacy")
	FunnelLongEnabled  *bool                   `json:"funnel_long_enabled,omitempty"`  // absent = true
	FunnelShortEnabled *bool                   `json:"funnel_short_enabled,omitempty"` // absent = true; both true = mixed mode (merged by score)
	FunnelRegimeGate   *bool                   `json:"funnel_regime_gate,omitempty"`   // absent = true; false = regime recorded but does not close a side
	FunnelPoolDepth    int                     `json:"funnel_pool_depth,omitempty"`    // per-side Stage 1 depth; 0 = auto by regime (trend 12, CHOP 6)
	FunnelSendQuota    int                     `json:"funnel_send_quota,omitempty"`    // Stage 2 send-to-LLM quota; 0 = auto (UP 2L, DOWN 2S, CHOP 1L+1S), 1..8 = UP NL, DOWN NS, CHOP ceil(N/2)L+ceil(N/2)S capped by Stage 1 pool
	FunnelStage2Gates  *FunnelStage2GateConfig `json:"funnel_stage2_gates,omitempty"`  // optional Stage 2 per-gate toggles (absent = all enabled)
	// P46-2 two-stage AI500 funnel (opt-in; false = exact pre-P46 behavior).
	// Stage 1 applies absolute momentum corridors, CLV range location,
	// raised liquidity/OI floors, and CoinFlow CVD divergence filters to
	// pull up to AI500FunnelStage1Limit candidates; Stage 2 pre-filters
	// on multi-TF structure, RoomATR, and BTC regime, passing only the
	// top AI500FunnelPromptLimit strike-zone candidates to the LLM.
	AI500FunnelEnabled       bool    `json:"ai500_funnel_enabled,omitempty"`
	AI500FunnelStage1Limit   int     `json:"ai500_funnel_stage1_limit,omitempty"`
	AI500FunnelPromptLimit   int     `json:"ai500_funnel_prompt_limit,omitempty"`
	AI500FunnelMinRoomATR    float64 `json:"ai500_funnel_min_room_atr,omitempty"`
	AI500FunnelBTCRegimeGate bool    `json:"ai500_funnel_btc_regime_gate,omitempty"`
	// P47 H1 1h microstructure crowding selector + minimal pure-Veto prompt
	// (opt-in; default false = exact pre-P47 behavior). When true, replaces
	// AI500 candidate selection with hourly-evaluated H1 crowding triggers.
	P47H1Enabled bool `json:"p47_h1_enabled,omitempty"`
	// Multi-route architecture (MULTI-ROUTE-DESIGN.md §5.5, 100% default-off).
	// Inert unless MultiRouteEnabled is true AND at least one entry in Routes
	// explicitly sets mode to "live_probation" or "live_full".
	MultiRouteEnabled bool                         `json:"multi_route_enabled,omitempty"`
	Routes            map[string]RouteBucketConfig `json:"routes,omitempty"`
	// Scheme C* de-anchored shadow candidate supplement + symmetric microstructure
	// context panel (100% default-off; when false, selection and prompt stay
	// byte-identical to baseline).
	ShadowSupplementEnabled     bool     `json:"shadow_supplement_enabled,omitempty"`
	ShadowSupplementBuckets     []string `json:"shadow_supplement_buckets,omitempty"`
	ShadowSupplementMaxSlots    int      `json:"shadow_supplement_max_slots,omitempty"`
	EnableMicrostructureContext bool     `json:"enable_microstructure_context,omitempty"`
	// whether to use OI Top (OI increase ranking, suitable for long positions)
	UseOITop bool `json:"use_oi_top"`
	// OI Top maximum count
	OITopLimit int `json:"oi_top_limit,omitempty"`
	// whether to use OI Low (OI decrease ranking, suitable for short positions)
	UseOILow bool `json:"use_oi_low"`
	// OI Low maximum count
	OILowLimit int `json:"oi_low_limit,omitempty"`
	// whether to use Hyperliquid All coins (all available perp pairs)
	UseHyperAll bool `json:"use_hyper_all"`
	// whether to use Hyperliquid Main coins (top N by 24h volume)
	UseHyperMain bool `json:"use_hyper_main"`
	// Hyperliquid Main maximum count (default 20)
	HyperMainLimit int `json:"hyper_main_limit,omitempty"`
	// Hyperliquid dynamic ranking category: stock, commodity, index, forex, pre_ipo, crypto, all
	HyperRankCategory string `json:"hyper_rank_category,omitempty"`
	// Hyperliquid dynamic ranking direction: gainers, losers, volume
	HyperRankDirection string `json:"hyper_rank_direction,omitempty"`
	// Hyperliquid dynamic ranking maximum count. Defaults to 5 and is hard capped at 10 for AI context safety.
	HyperRankLimit int `json:"hyper_rank_limit,omitempty"`
	// Removed in P24a: vergex_limit / vergex_market_type / vergex_chain /
	// vergex_liq_band. The Vergex panels and API were removed in P2/P16 and
	// nothing read these fields; stored JSON carrying them is ignored on
	// load (unknown keys) and dropped on the next save.
}

// AI500ScoreWeights carries a strategy's custom ai500 scoring weights
// (P30). Pointer fields distinguish "not set" (fall back to the global
// default for that component) from an explicit value — including an
// explicit 0, which disables the component. Negative values are clamped
// to 0 at normalization; the engine renormalizes over available
// components, so only ratios matter.
type AI500ScoreWeights struct {
	Liquidity   *float64 `json:"liquidity,omitempty"`
	Momentum24h *float64 `json:"momentum_24h,omitempty"`
	Momentum1h  *float64 `json:"momentum_1h,omitempty"`
	OIDelta1h   *float64 `json:"oi_delta_1h,omitempty"`
	Volatility  *float64 `json:"volatility,omitempty"`
}

// FunnelStage2GateConfig holds optional toggles for the revised AI500 Stage 2
// deterministic gates (Opus Review §5.3 + FUNNEL-BACKTEST-0101 §5.1/§7, all
// thresholds [UNVALIDATED]).
//   - Long gates L1..L5, short gate S1, G4RoomRR (S2-1 room4h >= 1.20R), and
//     BTCFlashValve default to true (enforced).
//   - Short gates S2, S3, S5 default to false (demoted to record-only after
//     FUNNEL-BACKTEST-0101 §5.1 showed Δp_res < +2.5pp [Opus H6] and 91.8%
//     short empty-round starvation); setting their pointer explicitly to true
//     re-enables hard filtering for experiments.
//   - Short S4 selling-climax veto is permanently removed (EffectiveS4Climax
//     always returns false after FUNNEL-BACKTEST-0101 §0.4/§5.1/§7.2 showed
//     rejected episodes had p_res = 63.9%, Δp_res = -19.4pp); S4 remains a
//     recorded feature in candidate telemetry.
type FunnelStage2GateConfig struct {
	Enabled            *bool `json:"enabled,omitempty"`
	L1Structure        *bool `json:"l1_structure,omitempty"`
	L2Volume           *bool `json:"l2_volume,omitempty"`
	L3Extension        *bool `json:"l3_extension,omitempty"`
	L4OI               *bool `json:"l4_oi,omitempty"`
	L5Room             *bool `json:"l5_room,omitempty"`
	S1StructureTrigger *bool `json:"s1_structure_trigger,omitempty"`
	S2Extension        *bool `json:"s2_extension,omitempty"`
	S3OI               *bool `json:"s3_oi,omitempty"`
	S4Climax           *bool `json:"s4_climax,omitempty"`
	S5Room             *bool `json:"s5_room,omitempty"`
	G4RoomRR           *bool `json:"g4_room_rr,omitempty"`
	BTCFlashValve      *bool `json:"btc_flash_valve,omitempty"`
}

func boolPtrDefaultTrue(p *bool) bool {
	return p == nil || *p
}

func boolPtrDefaultFalse(p *bool) bool {
	return p != nil && *p
}

func (g *FunnelStage2GateConfig) EffectiveEnabled() bool {
	return g == nil || boolPtrDefaultTrue(g.Enabled)
}
func (g *FunnelStage2GateConfig) EffectiveL1Structure() bool {
	return g == nil || (g.EffectiveEnabled() && boolPtrDefaultTrue(g.L1Structure))
}
func (g *FunnelStage2GateConfig) EffectiveL2Volume() bool {
	return g == nil || (g.EffectiveEnabled() && boolPtrDefaultTrue(g.L2Volume))
}
func (g *FunnelStage2GateConfig) EffectiveL3Extension() bool {
	return g == nil || (g.EffectiveEnabled() && boolPtrDefaultTrue(g.L3Extension))
}
func (g *FunnelStage2GateConfig) EffectiveL4OI() bool {
	return g == nil || (g.EffectiveEnabled() && boolPtrDefaultTrue(g.L4OI))
}
func (g *FunnelStage2GateConfig) EffectiveL5Room() bool {
	return g == nil || (g.EffectiveEnabled() && boolPtrDefaultTrue(g.L5Room))
}
func (g *FunnelStage2GateConfig) EffectiveS1StructureTrigger() bool {
	return g == nil || (g.EffectiveEnabled() && boolPtrDefaultTrue(g.S1StructureTrigger))
}
func (g *FunnelStage2GateConfig) EffectiveS2Extension() bool {
	// Demoted to record-only by default (FUNNEL-BACKTEST-0101 §5.1: Δp_res = -6.5pp, CHOP +0.5pp).
	return g != nil && g.EffectiveEnabled() && boolPtrDefaultFalse(g.S2Extension)
}
func (g *FunnelStage2GateConfig) EffectiveS3OI() bool {
	// Demoted to record-only by default (FUNNEL-BACKTEST-0101 §5.1: Δp_res = -1.6pp, CHOP +1.2pp).
	return g != nil && g.EffectiveEnabled() && boolPtrDefaultFalse(g.S3OI)
}
func (g *FunnelStage2GateConfig) EffectiveS4Climax() bool {
	// Selling climax veto removed (FUNNEL-BACKTEST-0101 §0.4/§5.1/§7.2: rejected p_res = 63.9%, Δp_res = -19.4pp).
	// Kept strictly as a recorded feature on FunnelCandidateMeta / CandidateMeta.
	return false
}
func (g *FunnelStage2GateConfig) EffectiveS5Room() bool {
	// Demoted to record-only by default (FUNNEL-BACKTEST-0101 §5.1: Δp_res = +0.2pp, CHOP -3.5pp).
	return g != nil && g.EffectiveEnabled() && boolPtrDefaultFalse(g.S5Room)
}
func (g *FunnelStage2GateConfig) EffectiveG4RoomRR() bool {
	return g == nil || (g.EffectiveEnabled() && boolPtrDefaultTrue(g.G4RoomRR))
}
func (g *FunnelStage2GateConfig) EffectiveBTCFlashValve() bool {
	return g == nil || (g.EffectiveEnabled() && boolPtrDefaultTrue(g.BTCFlashValve))
}

// EffectiveSelectionMode returns "funnel" only when explicitly configured;
// absent or any other value defaults to "legacy".
func (c CoinSourceConfig) EffectiveSelectionMode() string {
	if strings.EqualFold(strings.TrimSpace(c.SelectionMode), AI500SelectionModeFunnel) {
		return AI500SelectionModeFunnel
	}
	return AI500SelectionModeLegacy
}

// IsAI500FunnelMode reports whether the revised AI500 Stage 0+1+2 funnel is
// active on an AI500-backed coin source. Inert when selection_mode is unset
// or "legacy", or when the strategy uses a non-AI500 source (e.g. static).
func (c CoinSourceConfig) IsAI500FunnelMode() bool {
	if c.EffectiveSelectionMode() != AI500SelectionModeFunnel {
		return false
	}
	if c.UseAI500 {
		return true
	}
	st := strings.ToLower(strings.TrimSpace(c.SourceType))
	return st == "ai500"
}

// EffectiveFunnelLongEnabled defaults to true when FunnelLongEnabled is nil.
func (c CoinSourceConfig) EffectiveFunnelLongEnabled() bool {
	return boolPtrDefaultTrue(c.FunnelLongEnabled)
}

// EffectiveFunnelShortEnabled defaults to true when FunnelShortEnabled is nil.
func (c CoinSourceConfig) EffectiveFunnelShortEnabled() bool {
	return boolPtrDefaultTrue(c.FunnelShortEnabled)
}

// EffectiveFunnelRegimeGate defaults to true when FunnelRegimeGate is nil.
func (c CoinSourceConfig) EffectiveFunnelRegimeGate() bool {
	return boolPtrDefaultTrue(c.FunnelRegimeGate)
}

// EffectiveFunnelPoolDepth returns 0 (auto by regime) or the clamped [1, 30] depth.
func (c CoinSourceConfig) EffectiveFunnelPoolDepth() int {
	if c.FunnelPoolDepth <= 0 {
		return 0
	}
	if c.FunnelPoolDepth > MaxFunnelPoolDepth {
		return MaxFunnelPoolDepth
	}
	return c.FunnelPoolDepth
}

// EffectiveFunnelSendQuota returns 0 (auto by regime: UP 2L/0S, DOWN 0L/2S,
// CHOP 1L/1S) or the clamped [1, 8] Stage 2 send-to-LLM quota.
func (c CoinSourceConfig) EffectiveFunnelSendQuota() int {
	if c.FunnelSendQuota <= 0 {
		return 0
	}
	if c.FunnelSendQuota > MaxFunnelSendQuota {
		return MaxFunnelSendQuota
	}
	return c.FunnelSendQuota
}

// ai500IncludePatterns is the set of pattern tags valid as include
// screens. Kept in sync with provider/localdata's IncludePatterns —
// store cannot import localdata (localdata imports store), so the list
// is duplicated deliberately and pinned by a kernel test.
var ai500IncludePatterns = map[string]bool{
	"strong_breakout":    true,
	"trend_continuation": true,
	"oversold_bounce":    true,
	"squeeze_setup":      true,
	"top_gainer":         true,
}

// normalizeAI500Advanced validates the P30 ai500 advanced fields in
// place: unknown direction values degrade to "" (both), unknown pattern
// tags are dropped, negative weights clamp to 0. Called from
// NormalizeProductSchema for every source type — the fields are inert
// unless the ai500 source actually runs.
func (c *CoinSourceConfig) normalizeAI500Advanced() {
	switch c.AI500Direction {
	case "", "both", "long_only", "long_short_split":
	default:
		c.AI500Direction = ""
	}
	if len(c.AI500Patterns) > 0 {
		kept := c.AI500Patterns[:0]
		seen := make(map[string]bool, len(c.AI500Patterns))
		for _, tag := range c.AI500Patterns {
			if ai500IncludePatterns[tag] && !seen[tag] {
				seen[tag] = true
				kept = append(kept, tag)
			}
		}
		c.AI500Patterns = kept
	}
	if w := c.AI500Weights; w != nil {
		clamp := func(p *float64) {
			if p != nil && *p < 0 {
				*p = 0
			}
		}
		clamp(w.Liquidity)
		clamp(w.Momentum24h)
		clamp(w.Momentum1h)
		clamp(w.OIDelta1h)
		clamp(w.Volatility)
	}
	// P39: a negative OI value floor is meaningless; clamp to 0, which
	// the kernel/selection translation reads as "gate disabled".
	if c.AI500MinOIValueUSD != nil && *c.AI500MinOIValueUSD < 0 {
		*c.AI500MinOIValueUSD = 0
	}
	switch strings.ToLower(strings.TrimSpace(c.SelectionMode)) {
	case "":
		c.SelectionMode = ""
	case AI500SelectionModeLegacy:
		c.SelectionMode = AI500SelectionModeLegacy
	case AI500SelectionModeFunnel:
		c.SelectionMode = AI500SelectionModeFunnel
	default:
		c.SelectionMode = ""
	}
}

// normalizeMultiRoutes normalizes explicit route bucket entries in place when
// Routes is non-nil. When Routes is nil (default-off), it stays nil so JSON
// marshaling remains byte-identical to baseline.
func (c *CoinSourceConfig) normalizeMultiRoutes() {
	if len(c.Routes) == 0 {
		if c.Routes != nil && len(c.Routes) == 0 {
			c.Routes = nil
		}
		return
	}
	normalized := make(map[string]RouteBucketConfig, len(c.Routes))
	for rawKey, cfg := range c.Routes {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		if key == "" {
			continue
		}
		cfg.Mode = cfg.EffectiveMode()
		if cfg.VetoMode != "" {
			cfg.VetoMode = cfg.EffectiveVetoMode()
		}
		if cfg.TimeExitHours < 0 {
			cfg.TimeExitHours = 0
		}
		normalized[key] = cfg
	}
	if len(normalized) == 0 {
		c.Routes = nil
		return
	}
	c.Routes = normalized
}

// normalizeShadowSupplement normalizes explicit shadow_supplement_buckets in
// place when non-empty. Empty/nil slices stay nil so default-off JSON marshaling
// remains byte-identical to baseline.
func (c *CoinSourceConfig) normalizeShadowSupplement() {
	if len(c.ShadowSupplementBuckets) == 0 {
		c.ShadowSupplementBuckets = nil
		return
	}
	out := make([]string, 0, len(c.ShadowSupplementBuckets))
	seen := make(map[string]bool, len(c.ShadowSupplementBuckets))
	for _, raw := range splitLooseStringList(c.ShadowSupplementBuckets) {
		b := strings.ToLower(strings.TrimSpace(raw))
		if b == "" || seen[b] {
			continue
		}
		seen[b] = true
		out = append(out, b)
	}
	if len(out) == 0 {
		c.ShadowSupplementBuckets = nil
		return
	}
	c.ShadowSupplementBuckets = out
}

// EffectiveShadowSupplementBuckets returns the active shadow supplement bucket
// whitelist when ShadowSupplementEnabled is true, defaulting to
// ["pos_retest_momentum", "amp_structure_momentum"] when empty.
func (c CoinSourceConfig) EffectiveShadowSupplementBuckets() []string {
	if !c.ShadowSupplementEnabled {
		return nil
	}
	if len(c.ShadowSupplementBuckets) > 0 {
		out := make([]string, 0, len(c.ShadowSupplementBuckets))
		seen := make(map[string]bool, len(c.ShadowSupplementBuckets))
		for _, raw := range splitLooseStringList(c.ShadowSupplementBuckets) {
			b := strings.ToLower(strings.TrimSpace(raw))
			if b == "" || seen[b] {
				continue
			}
			seen[b] = true
			out = append(out, b)
		}
		if len(out) > 0 {
			return out
		}
	}
	return []string{BucketIDPosRetestMomentum, BucketIDAmpStructureMomentum}
}

// EffectiveShadowSupplementMaxSlots resolves the active supplement slot cap
// (0 => 2, clamped to [0, 2]) when ShadowSupplementEnabled is true.
func (c CoinSourceConfig) EffectiveShadowSupplementMaxSlots() int {
	if !c.ShadowSupplementEnabled {
		return 0
	}
	if c.ShadowSupplementMaxSlots <= 0 {
		return DefaultShadowSupplementMaxSlots
	}
	if c.ShadowSupplementMaxSlots > MaxShadowSupplementSlots {
		return MaxShadowSupplementSlots
	}
	return c.ShadowSupplementMaxSlots
}

// IndicatorConfig indicator configuration
type IndicatorConfig struct {
	// K-line configuration
	Klines KlineConfig `json:"klines"`
	// raw kline data (OHLCV) - always enabled, required for AI analysis
	EnableRawKlines bool `json:"enable_raw_klines"`
	// technical indicator switches
	EnableEMA         bool `json:"enable_ema"`
	EnableMACD        bool `json:"enable_macd"`
	EnableRSI         bool `json:"enable_rsi"`
	EnableATR         bool `json:"enable_atr"`
	EnableBOLL        bool `json:"enable_boll"` // Bollinger Bands
	EnableVolume      bool `json:"enable_volume"`
	EnableOI          bool `json:"enable_oi"`           // open interest
	EnableFundingRate bool `json:"enable_funding_rate"` // funding rate
	// Cost/liquidation structure digest (P10): appends the local
	// model-estimated cost-basis / liquidation summary (provider/costmap)
	// to the decision prompt for candidate and position coins. Default
	// OFF — enabling it changes prompt content, never execution rules.
	EnableCostMap bool `json:"enable_cost_map"`
	// EMA period configuration
	EMAPeriods []int `json:"ema_periods,omitempty"` // default [20, 50]
	// RSI period configuration
	RSIPeriods []int `json:"rsi_periods,omitempty"` // default [7, 14]
	// ATR period configuration
	ATRPeriods []int `json:"atr_periods,omitempty"` // default [14]
	// BOLL period configuration (period, standard deviation multiplier is fixed at 2)
	BOLLPeriods []int `json:"boll_periods,omitempty"` // default [20] - can select multiple timeframes
	// external data sources
	ExternalDataSources []ExternalDataSource `json:"external_data_sources,omitempty"`

	// Removed in P24a: nofxos_api_key. The NofxOS data service was removed
	// with the upstream cleanup and nothing read this key; stored JSON
	// carrying it is ignored on load and dropped on the next save.

	// quantitative data sources (capital flow, position changes, price changes)
	EnableQuantData    bool `json:"enable_quant_data"`    // whether to enable quantitative data
	EnableQuantOI      bool `json:"enable_quant_oi"`      // whether to show OI data
	EnableQuantNetflow bool `json:"enable_quant_netflow"` // whether to show Netflow data

	// OI ranking data (market-wide open interest increase/decrease rankings)
	EnableOIRanking   bool   `json:"enable_oi_ranking"`             // whether to enable OI ranking data
	OIRankingDuration string `json:"oi_ranking_duration,omitempty"` // duration: 1h, 4h, 24h
	OIRankingLimit    int    `json:"oi_ranking_limit,omitempty"`    // number of entries (default 10)

	// NetFlow ranking data (market-wide fund flow rankings - institution/personal)
	EnableNetFlowRanking   bool   `json:"enable_netflow_ranking"`             // whether to enable NetFlow ranking data
	NetFlowRankingDuration string `json:"netflow_ranking_duration,omitempty"` // duration: 1h, 4h, 24h
	NetFlowRankingLimit    int    `json:"netflow_ranking_limit,omitempty"`    // number of entries (default 10)

	// Price ranking data (market-wide gainers/losers)
	EnablePriceRanking   bool   `json:"enable_price_ranking"`             // whether to enable price ranking data
	PriceRankingDuration string `json:"price_ranking_duration,omitempty"` // durations: "1h" or "1h,4h,24h"
	PriceRankingLimit    int    `json:"price_ranking_limit,omitempty"`    // number of entries per ranking (default 10)
}

// KlineConfig K-line configuration
type KlineConfig struct {
	// primary timeframe: "1m", "3m", "5m", "15m", "1h", "4h"
	PrimaryTimeframe string `json:"primary_timeframe"`
	// primary timeframe K-line count
	PrimaryCount int `json:"primary_count"`
	// longer timeframe
	LongerTimeframe string `json:"longer_timeframe,omitempty"`
	// longer timeframe K-line count
	LongerCount int `json:"longer_count,omitempty"`
	// whether to enable multi-timeframe analysis
	EnableMultiTimeframe bool `json:"enable_multi_timeframe"`
	// selected timeframe list (new: supports multi-timeframe selection)
	SelectedTimeframes []string `json:"selected_timeframes,omitempty"`
	// optional per-timeframe bar count overrides (e.g. {"15m": 12, "1h": 6, "4h": 4});
	// a timeframe without an override uses PrimaryCount
	TimeframeCounts map[string]int `json:"timeframe_counts,omitempty"`
}

// CountFor returns the configured bar count for timeframe tf, falling back
// to PrimaryCount (and then to 30) when no override is set.
func (k KlineConfig) CountFor(tf string) int {
	if k.TimeframeCounts != nil {
		if cnt, ok := k.TimeframeCounts[tf]; ok && cnt > 0 {
			return cnt
		}
	}
	if k.PrimaryCount > 0 {
		return k.PrimaryCount
	}
	return 30
}

// ExternalDataSource external data source configuration
type ExternalDataSource struct {
	Name        string            `json:"name"`   // data source name
	Type        string            `json:"type"`   // type: "api" | "webhook"
	URL         string            `json:"url"`    // API URL
	Method      string            `json:"method"` // HTTP method
	Headers     map[string]string `json:"headers,omitempty"`
	DataPath    string            `json:"data_path,omitempty"`    // JSON data path
	RefreshSecs int               `json:"refresh_secs,omitempty"` // refresh interval (seconds)
	// Disabled skips this source at fetch time. Defaults to false so
	// sources stored before the field existed stay enabled (P24a).
	Disabled bool `json:"disabled,omitempty"`
}

// RiskControlConfig risk control configuration
type RiskControlConfig struct {
	// Max number of coins held simultaneously (CODE ENFORCED)
	MaxPositions int `json:"max_positions"`

	// BTC/ETH exchange leverage for opening positions (AI guided)
	BTCETHMaxLeverage int `json:"btc_eth_max_leverage"`
	// Altcoin exchange leverage for opening positions (AI guided)
	AltcoinMaxLeverage int `json:"altcoin_max_leverage"`

	// BTC/ETH single position max value = equity × this ratio (CODE ENFORCED, default: 5)
	BTCETHMaxPositionValueRatio float64 `json:"btc_eth_max_position_value_ratio"`
	// Altcoin single position max value = equity × this ratio (CODE ENFORCED, default: 1)
	AltcoinMaxPositionValueRatio float64 `json:"altcoin_max_position_value_ratio"`

	// Max margin utilization (e.g. 0.9 = 90%) (CODE ENFORCED)
	MaxMarginUsage float64 `json:"max_margin_usage"`
	// Min position size in USDT (CODE ENFORCED)
	MinPositionSize float64 `json:"min_position_size"`

	// Min take_profit / stop_loss ratio (AI guided)
	MinRiskRewardRatio float64 `json:"min_risk_reward_ratio"`
	// Min AI confidence to open position (AI guided)
	MinConfidence int `json:"min_confidence"`
	// MinCodeConfidence (2026-12-31, user decision after WIN loss
	// review): kernel gate on the deterministic P45 code confidence
	// for scored legacy playbook opens (trend_continuation,
	// strong_breakout, oversold_bounce). 0 = off. Unscored opens —
	// explicitly including revised AI500 funnel archetypes
	// (funnel_long, short_downtrend, short_distribution), where the
	// legacy P45 rubric is inverted on funnel survivors
	// (FUNNEL-BACKTEST-0101 §4/§7.1: <70 bucket p_res 60.6% vs 70-79
	// 28.6%-35.0%) — stay scored=false (exempt) and emit explicit
	// cycle/decision telemetry when MinCodeConfidence > 0.
	MinCodeConfidence int `json:"min_code_confidence,omitempty"`
	// RelaxAlignment1hOnly (2026-12-31 user decision): P43 H2 requires
	// only 1h alignment; 4h misalignment lowers code-confidence base.
	RelaxAlignment1hOnly bool `json:"relax_alignment_1h_only,omitempty"`

	// P42 execution guards (CODE ENFORCED, all opt-in: zero/false =
	// off, and ClampLimits deliberately never floors them on — a
	// strategy that does not set them trades exactly as before).
	// MaxRiskPerTradePct caps one open's stop-loss risk at this
	// percent of equity; the kernel trims the position size to fit.
	MaxRiskPerTradePct float64 `json:"max_risk_per_trade_pct"`
	// MinStopATRMultiple rejects opens whose stop is closer than
	// this multiple of the primary timeframe's ATR14.
	MinStopATRMultiple float64 `json:"min_stop_atr_multiple"`
	// RequireStructuralStop rejects opens whose stop is not beyond
	// the computed primary-timeframe swing point (below swing_low
	// for longs, above swing_high for shorts).
	RequireStructuralStop bool `json:"require_structural_stop"`
	// GuardPricingMode (P42.3) converts the structural-stop and
	// risk/reward gates from binary vetoes into risk pricing: a stop
	// inside the swing point or an R:R below MinRiskRewardRatio no
	// longer rejects the open; instead the risk-budget clamp sizes
	// the position by the STRUCTURAL risk distance (to the swing
	// point, floored by the ATR distance when MinStopATRMultiple is
	// set). R:R below the hard floor (1.2) still rejects. The model
	// must justify sub-threshold geometry in its reasoning; the
	// kernel records an audit note for every priced admission.
	GuardPricingMode bool `json:"guard_pricing_mode"`
	// P43HardGates (P43) turns the prompt's H1-H8 entry rules into
	// kernel rejections for long opens: board/pattern hygiene,
	// higher-timeframe (4h/1h) EMA alignment, primary-timeframe
	// extension bounds, 1h extension and RSI ceilings, OI
	// participation, the volume-chasing block, a structural stop
	// (hard even under GuardPricingMode) and an extreme-funding cap.
	// Opt-in like the other guards; off = pre-P43 behavior.
	P43HardGates bool `json:"p43_hard_gates"`

	// P44 profit protector (CODE ENFORCED, opt-in via mode). The
	// 1-minute position monitor evaluates open system positions in
	// R units (planned stop distance from the position lifecycle):
	// at ProtectorTriggerR it banks ProtectorPartialRatio of the
	// position and moves the stop to breakeven + ProtectorBEBufferR;
	// past ProtectorTrailStartR the stop trails the peak price by
	// ProtectorTrailOffsetR. Mode "" or "off" disables the protector
	// entirely (pre-P44 behavior); "shadow" evaluates and logs the
	// actions it WOULD take without executing them; "live" executes.
	// Zero numeric fields fall back to the replay-validated defaults
	// (trigger 1.0R, BE buffer 0.05R, trail start 1.2R, trail offset
	// 0.5R); ProtectorPartialRatio is the exception — 0 is a real
	// choice (breakeven-only, no partial close) — see
	// trader/protector.go.
	ProtectorMode         string  `json:"protector_mode"`
	ProtectorTriggerR     float64 `json:"protector_trigger_r"`
	ProtectorPartialRatio float64 `json:"protector_partial_ratio"`
	ProtectorBEBufferR    float64 `json:"protector_be_buffer_r"`
	// ProtectorEarlyTriggerR/EarlyStopR (2026-12-31, user
	// decision): pre-trigger profit ratchet. When peak and current
	// R both reach EarlyTriggerR (below the main trigger), the
	// stop moves to entry + EarlyStopR (long) without partial
	// close or stage advance, so the 1.0R partial still fires.
	// Zero = off.
	ProtectorEarlyTriggerR float64 `json:"protector_early_trigger_r,omitempty"`
	ProtectorEarlyStopR    float64 `json:"protector_early_stop_r,omitempty"`
	ProtectorTrailStartR  float64 `json:"protector_trail_start_r"`
	ProtectorTrailOffsetR float64 `json:"protector_trail_offset_r"`

	// P45/P1-2 stagnation exit (CODE ENFORCED, opt-in via mode). A
	// position held at least StagnationHoldMinutes whose peak never
	// reached StagnationPeakMaxR and whose current R is below
	// StagnationCurMaxR is going nowhere: the monitor tightens its
	// stop to StagnationFloorR (or closes at market when the price
	// is already through the floor). Mode "" disables; "shadow"
	// logs only; "live" executes. Zero numerics select the defaults
	// (90m / 0.8R / 0.25R / -0.4R) — see trader/stagnation.go.
	StagnationMode        string  `json:"stagnation_mode"`
	StagnationHoldMinutes int     `json:"stagnation_hold_minutes"`
	StagnationPeakMaxR    float64 `json:"stagnation_peak_max_r"`
	StagnationCurMaxR     float64 `json:"stagnation_cur_max_r"`
	StagnationFloorR      float64 `json:"stagnation_floor_r"`

	// P46-1 execution price-drift guard (CODE ENFORCED, opt-in; 0 = off).
	// Blocks market opens when live price drifted favorably past
	// PriceDriftMaxATR * ATR14 during LLM inference or live R:R fell
	// below PriceDriftMinRR. Recommended: 0.35 / 1.35.
	PriceDriftMaxATR float64 `json:"price_drift_max_atr"`
	PriceDriftMinRR  float64 `json:"price_drift_min_rr"`

	// P47 right-tail exit mode + Post-Only maker entry (all opt-in, default OFF).
	// P47ExitMode: exchange-side algo SL at entry ∓ 2.0*ATR14(1h) sized to filled
	// quantity, no +1R partial, no take-profit order, gates off P44 protector &
	// P45 stagnation & 5% drawdown close, and closes at market after
	// P47TimeExitHours (default 12h when 0).
	P47ExitMode            bool    `json:"p47_exit_mode,omitempty"`
	P47TimeExitHours       float64 `json:"p47_time_exit_hours,omitempty"`
	P47WideTrailingEnabled bool    `json:"p47_wide_trailing_enabled,omitempty"`
	// P47MakerEntry (meaningful with P47H1Enabled): Post-Only GTX limit order
	// at the H1 entry reference price; unfilled/remainder cancelled after
	// P47MakerTimeoutMinutes (default 10m when 0) with no taker fallback.
	P47MakerEntry          bool    `json:"p47_maker_entry,omitempty"`
	P47MakerTimeoutMinutes float64 `json:"p47_maker_timeout_minutes,omitempty"`

	// Multi-route capital allocation, hourly burst throttling, and symmetric
	// short kernel gates (MULTI-ROUTE-DESIGN.md §3.3, §5.2, §5.5). All fields
	// default to 0/false (OFF), leaving baseline behavior byte-identical.
	RouteProbationRiskPct   float64 `json:"route_probation_risk_pct,omitempty"`
	MaxSameSidePerBucket    int     `json:"max_same_side_per_bucket,omitempty"`
	MaxSameSideOpensPerHour int     `json:"max_same_side_opens_per_hour,omitempty"`
	BreadthStormCapSlots    *bool   `json:"breadth_storm_cap_slots,omitempty"`
	DailyLossLimitPct       float64 `json:"daily_loss_limit_pct,omitempty"`
	SymmetricShortGates     bool    `json:"symmetric_short_gates,omitempty"`
	PriceDriftMaxAdverseATR float64 `json:"price_drift_max_adverse_atr,omitempty"`
}

// EffectiveBreadthStormCapSlots resolves whether breadth-storm slot capping
// (§7.1 #2) is active. When multiRouteEnabled is true, nil defaults to true;
// an explicit false (*BreadthStormCapSlots == false) disables it.
func (rc RiskControlConfig) EffectiveBreadthStormCapSlots(multiRouteEnabled bool) bool {
	if rc.BreadthStormCapSlots != nil {
		return *rc.BreadthStormCapSlots
	}
	return multiRouteEnabled
}

// EffectiveMaxSameSideOpensPerHour resolves the hourly same-side open cap
// (§3.3). Under multiRouteEnabled, 0 defaults to 1 while < 0 explicitly
// disables the cap.
func (rc RiskControlConfig) EffectiveMaxSameSideOpensPerHour(multiRouteEnabled bool) int {
	if rc.MaxSameSideOpensPerHour < 0 {
		return -1
	}
	if rc.MaxSameSideOpensPerHour == 0 && multiRouteEnabled {
		return 1
	}
	return rc.MaxSameSideOpensPerHour
}

// NewStrategyStore creates a new StrategyStore
func NewStrategyStore(db *gorm.DB) *StrategyStore {
	return &StrategyStore{db: db}
}

func (s *StrategyStore) initTables() error {
	// AutoMigrate will add missing columns without dropping existing data
	return s.db.AutoMigrate(&Strategy{})
}

func (s *StrategyStore) initDefaultData() error {
	// No longer pre-populate strategies - create on demand when user configures
	return nil
}

// GetDefaultStrategyConfig returns the default strategy configuration for the given language
func GetDefaultStrategyConfig(lang string) StrategyConfig {
	// Normalize language to "zh" or "en"
	normalizedLang := "en"
	if lang == "zh" {
		normalizedLang = "zh"
	}

	config := StrategyConfig{
		Language: normalizedLang,
		CoinSource: CoinSourceConfig{
			SourceType:        "hyper_main",
			UseAI500:          false,
			AI500Limit:        DefaultAI500Limit,
			UseOITop:          false,
			OITopLimit:        3,
			UseOILow:          false,
			OILowLimit:        3,
			UseHyperAll:       false,
			UseHyperMain:      true,
			HyperMainLimit:    MaxCandidateCoins,
			HyperRankCategory: "all",
		},
		Indicators: IndicatorConfig{
			Klines: KlineConfig{
				PrimaryTimeframe:     "15m",
				PrimaryCount:         30,
				LongerTimeframe:      "",
				LongerCount:          0,
				EnableMultiTimeframe: false,
				SelectedTimeframes:   []string{"15m"},
			},
			EnableRawKlines:   true, // Required - raw OHLCV data for AI analysis
			EnableEMA:         false,
			EnableMACD:        false,
			EnableRSI:         false,
			EnableATR:         false,
			EnableBOLL:        false,
			EnableVolume:      false,
			EnableOI:          false,
			EnableFundingRate: false,
			EMAPeriods:        []int{20, 50},
			RSIPeriods:        []int{7, 14},
			ATRPeriods:        []int{14},
			BOLLPeriods:       []int{20},
			// Hyperliquid strategies must use native Hyperliquid market data by default.
			// The quant datasets do not cover all Hyperliquid XYZ assets, so keep them off.
			EnableQuantData:        false,
			EnableQuantOI:          false,
			EnableQuantNetflow:     false,
			EnableOIRanking:        false,
			OIRankingDuration:      "1h",
			OIRankingLimit:         10,
			EnableNetFlowRanking:   false,
			NetFlowRankingDuration: "1h",
			NetFlowRankingLimit:    10,
			EnablePriceRanking:     false,
			PriceRankingDuration:   "1h,4h,24h",
			PriceRankingLimit:      10,
		},
		RiskControl: RiskControlConfig{
			MaxPositions:                 AutopilotDefaultMaxPositions,   // Eight-position default book (CODE ENFORCED)
			BTCETHMaxLeverage:            10,                             // Moderate leverage: a wide (-5%) stop is ~-50% margin, survivable, not an instant liquidation
			AltcoinMaxLeverage:           10,                             // Moderate leverage: a wide (-5%) stop is ~-50% margin, survivable, not an instant liquidation
			BTCETHMaxPositionValueRatio:  AutopilotMaxPositionValueRatio, // Per-position hard cap = equity × 5
			AltcoinMaxPositionValueRatio: 1.0,                            // Altcoin per-position cap = equity × 1 (matches struct contract "default: 1"; P1-T9)
			MaxMarginUsage:               1.0,                            // Autopilot intentionally uses full margin when opening
			MinPositionSize:              12,                             // Min 12 USDT per position (CODE ENFORCED)
			MinRiskRewardRatio:           3.0,                            // Min 3:1 profit/loss ratio (AI guided)
			MinConfidence:                78,                             // Min 78% confidence (AI guided)
		},
	}

	if lang == "zh" {
		config.PromptSections = PromptSectionsConfig{
			RoleDefinition: `# You are the NOFX auto-trader

	Trade the Hyperliquid main-universe instruments provided each cycle. Decide from the raw candles and the configured risk controls only; there is no external signal board.`,
			TradingFrequency: `# Trading Frequency

	- Open long or short only when the candle structure supports the direction with the configured minimum confidence.
	- Hold while the thesis remains intact; close when the structure breaks or the risk controls require it.`,
			EntryStandards: `# Entry Standards

	Every open must carry a stop loss and a take profit that satisfy the configured minimum risk-reward ratio. When no setup qualifies, hold and wait for the next cycle.`,
			DecisionProcess: `# Decision Process

	1. Review open positions first: hold, adjust, or close each one.
	2. Scan the candidate universe for setups that meet the entry standards.
	3. Size new positions within the configured per-position and margin caps.
	4. Output strict JSON decisions only.`,
		}
	} else {
		config.PromptSections = PromptSectionsConfig{
			RoleDefinition: `# You are the NOFX auto-trader

	Trade the Hyperliquid main-universe instruments provided each cycle. Decide from the raw candles and the configured risk controls only; there is no external signal board.`,
			TradingFrequency: `# Trading Frequency

	- Open long or short only when the candle structure supports the direction with the configured minimum confidence.
	- Hold while the thesis remains intact; close when the structure breaks or the risk controls require it.`,
			EntryStandards: `# Entry Standards

	Every open must carry a stop loss and a take profit that satisfy the configured minimum risk-reward ratio. When no setup qualifies, hold and wait for the next cycle.`,
			DecisionProcess: `# Decision Process

	1. Review open positions first: hold, adjust, or close each one.
	2. Scan the candidate universe for setups that meet the entry standards.
	3. Size new positions within the configured per-position and margin caps.
	4. Output strict JSON decisions only.`,
		}
	}

	return config
}

// Create create a strategy
func (s *StrategyStore) Create(strategy *Strategy) error {
	return s.db.Create(strategy).Error
}

// Update update a strategy
func (s *StrategyStore) Update(strategy *Strategy) error {
	return s.db.Model(&Strategy{}).
		Where("id = ? AND user_id = ?", strategy.ID, strategy.UserID).
		Updates(map[string]interface{}{
			"name":           strategy.Name,
			"description":    strategy.Description,
			"config":         strategy.Config,
			"is_public":      strategy.IsPublic,
			"config_visible": strategy.ConfigVisible,
			"updated_at":     time.Now().UTC(),
		}).Error
}

// Delete delete a strategy
func (s *StrategyStore) Delete(userID, id string) error {
	// do not allow deleting system default strategy
	var st Strategy
	if err := s.db.Where("id = ?", id).First(&st).Error; err == nil {
		if st.IsDefault {
			return fmt.Errorf("cannot delete system default strategy")
		}
		if st.IsActive {
			return fmt.Errorf("cannot delete active strategy")
		}
	}

	// Check if any trader references this strategy
	var count int64
	if err := s.db.Model(&Trader{}).
		Where("user_id = ? AND strategy_id = ?", userID, id).
		Count(&count).Error; err == nil && count > 0 {
		return fmt.Errorf("cannot delete strategy in use by %d trader(s) - reassign those traders first", count)
	}

	return s.db.Where("id = ? AND user_id = ?", id, userID).Delete(&Strategy{}).Error
}

// List get user's strategy list
func (s *StrategyStore) List(userID string) ([]*Strategy, error) {
	var strategies []*Strategy
	err := s.db.Where("user_id = ? OR is_default = ?", userID, true).
		Order("is_default DESC, created_at DESC").
		Find(&strategies).Error
	if err != nil {
		return nil, err
	}
	return strategies, nil
}

// Get get a single strategy
func (s *StrategyStore) Get(userID, id string) (*Strategy, error) {
	var st Strategy
	err := s.db.Where("id = ? AND (user_id = ? OR is_default = ?)", id, userID, true).
		First(&st).Error
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// ListPublic returns every strategy published to the strategy market
// (is_public = true), newest updates first. Callers must serialize these
// through the whitelist view in the API layer — the raw Config field can
// carry credential-adjacent material (P24b security gate).
func (s *StrategyStore) ListPublic() ([]*Strategy, error) {
	var strategies []*Strategy
	err := s.db.Where("is_public = ?", true).
		Order("updated_at DESC").
		Find(&strategies).Error
	if err != nil {
		return nil, err
	}
	return strategies, nil
}

// GetPublicByID returns one published strategy by id, or ErrRecordNotFound
// when it does not exist or is not public.
func (s *StrategyStore) GetPublicByID(id string) (*Strategy, error) {
	var st Strategy
	err := s.db.Where("id = ? AND is_public = ?", id, true).First(&st).Error
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// CountTradersByStrategy returns, for each given strategy id, how many
// traders (across all users) reference it — the market's "used_by"
// aggregate. Ids with no traders are absent from the map.
func (s *StrategyStore) CountTradersByStrategy(ids []string) (map[string]int, error) {
	out := make(map[string]int, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	type row struct {
		StrategyID string `gorm:"column:strategy_id"`
		N          int    `gorm:"column:n"`
	}
	var rows []row
	err := s.db.Model(&Trader{}).
		Select("strategy_id, COUNT(*) AS n").
		Where("strategy_id IN ?", ids).
		Group("strategy_id").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.StrategyID] = r.N
	}
	return out, nil
}

// GetActive get user's currently active strategy
func (s *StrategyStore) GetActive(userID string) (*Strategy, error) {
	var st Strategy
	err := s.db.Where("user_id = ? AND is_active = ?", userID, true).First(&st).Error
	if err == gorm.ErrRecordNotFound {
		// no active strategy, return system default strategy
		return s.GetDefault()
	}
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// GetDefault get system default strategy
func (s *StrategyStore) GetDefault() (*Strategy, error) {
	var st Strategy
	err := s.db.Where("is_default = ?", true).First(&st).Error
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// SetActive set active strategy (will first deactivate other strategies)
func (s *StrategyStore) SetActive(userID, strategyID string) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		// first deactivate all strategies for the user
		if err := tx.Model(&Strategy{}).Where("user_id = ?", userID).
			Update("is_active", false).Error; err != nil {
			return err
		}

		// activate specified strategy
		return tx.Model(&Strategy{}).
			Where("id = ? AND (user_id = ? OR is_default = ?)", strategyID, userID, true).
			Update("is_active", true).Error
	})
}

// Duplicate duplicate a strategy (used to create custom strategy based on default strategy)
func (s *StrategyStore) Duplicate(userID, sourceID, newID, newName string) error {
	// get source strategy
	source, err := s.Get(userID, sourceID)
	if err != nil {
		return fmt.Errorf("failed to get source strategy: %w", err)
	}

	// create new strategy
	newStrategy := &Strategy{
		ID:            newID,
		UserID:        userID,
		Name:          newName,
		Description:   "Created based on [" + source.Name + "]",
		IsActive:      false,
		IsDefault:     false,
		ConfigVisible: source.ConfigVisible,
		Config:        source.Config,
	}

	return s.Create(newStrategy)
}

// ParseConfig parse strategy configuration JSON
// DefaultMinRiskRewardRatio is the schema default for
// min_risk_reward_ratio — the same value the default strategy template
// ships (GetDefaultStrategyConfig). It applies when a config OMITS the
// field entirely; an explicit 0 remains 0 (the user's choice to disable
// the risk/reward gate).
const DefaultMinRiskRewardRatio = 3.0

// RawConfigHasMinRiskReward reports whether the raw strategy JSON
// explicitly sets risk_control.min_risk_reward_ratio, in either the
// nested (ai_config.risk_control) or the legacy flat (risk_control)
// location. A JSON null counts as absent. This presence check is the
// only way to distinguish "user never set it" from "user set it to 0":
// the decoded float64 is 0 in both cases (P32/#5 — absent used to
// silently disable the RR gate).
func RawConfigHasMinRiskReward(raw string) bool {
	var probe struct {
		AIConfig *struct {
			RiskControl *struct {
				MinRiskRewardRatio *float64 `json:"min_risk_reward_ratio"`
			} `json:"risk_control"`
		} `json:"ai_config"`
		RiskControl *struct {
			MinRiskRewardRatio *float64 `json:"min_risk_reward_ratio"`
		} `json:"risk_control"`
	}
	if err := json.Unmarshal([]byte(raw), &probe); err != nil {
		return false
	}
	if probe.AIConfig != nil && probe.AIConfig.RiskControl != nil && probe.AIConfig.RiskControl.MinRiskRewardRatio != nil {
		return true
	}
	return probe.RiskControl != nil && probe.RiskControl.MinRiskRewardRatio != nil
}

// ApplyMinRiskRewardDefault sets the schema default on a decoded config
// whose raw JSON omitted min_risk_reward_ratio, reporting whether it
// did so (callers surface that as a clamp warning). Explicit values —
// including an explicit 0 — are never touched.
func ApplyMinRiskRewardDefault(raw string, config *StrategyConfig) bool {
	if config == nil || RawConfigHasMinRiskReward(raw) {
		return false
	}
	config.RiskControl.MinRiskRewardRatio = DefaultMinRiskRewardRatio
	return true
}

func (s *Strategy) ParseConfig() (*StrategyConfig, error) {
	var config StrategyConfig
	if err := json.Unmarshal([]byte(s.Config), &config); err != nil {
		return nil, fmt.Errorf("failed to parse strategy configuration: %w", err)
	}
	// P32/#5: a stored config that omits min_risk_reward_ratio runs
	// with the schema default, not with the gate silently off. Every
	// runtime load path decodes through ParseConfig, so legacy rows
	// are covered even before their next save.
	if ApplyMinRiskRewardDefault(s.Config, &config) {
		logger.Infof("Strategy %s: min_risk_reward_ratio absent in stored config; applying schema default %.1f (an explicit 0 disables the gate)", s.ID, DefaultMinRiskRewardRatio)
	}
	return &config, nil
}

// SetConfig set strategy configuration
func (s *Strategy) SetConfig(config *StrategyConfig) error {
	data, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to serialize strategy configuration: %w", err)
	}
	s.Config = string(data)
	return nil
}

// ============================================================================
// Token Estimation
// ============================================================================

// TokenEstimate holds the result of token estimation
type TokenEstimate struct {
	Total       int            `json:"total"`
	Breakdown   TokenBreakdown `json:"breakdown"`
	ModelLimits []ModelLimit   `json:"model_limits"`
	Suggestions []string       `json:"suggestions"`
}

// TokenBreakdown shows estimated tokens per component
type TokenBreakdown struct {
	SystemPrompt  int `json:"system_prompt"`
	MarketData    int `json:"market_data"`
	RankingData   int `json:"ranking_data"`
	QuantData     int `json:"quant_data"`
	FixedOverhead int `json:"fixed_overhead"`
}

// ModelLimit shows token usage against a specific model's context limit
type ModelLimit struct {
	Name         string `json:"name"`
	ContextLimit int    `json:"context_limit"`
	UsagePct     int    `json:"usage_pct"`
	Level        string `json:"level"` // "ok" | "warning" | "danger"
}

// Context window sizes (tokens) for each model family
const (
	contextLimitDeepSeek = 131_072   // 128K
	contextLimitOpenAI   = 128_000   // 128K
	contextLimitClaude   = 200_000   // 200K
	contextLimitQwen     = 131_072   // 128K
	contextLimitGemini   = 1_000_000 // 1M
	contextLimitGrok     = 131_072   // 128K
	contextLimitKimi     = 131_072   // 128K
	contextLimitMinimax  = 1_000_000 // 1M
)

// ModelContextLimits maps provider names to their context window sizes (in tokens)
var ModelContextLimits = map[string]int{
	"deepseek": contextLimitDeepSeek,
	"openai":   contextLimitOpenAI,
	"claude":   contextLimitClaude,
	"qwen":     contextLimitQwen,
	"gemini":   contextLimitGemini,
	"grok":     contextLimitGrok,
	"kimi":     contextLimitKimi,
	"minimax":  contextLimitMinimax,
}

// GetContextLimit returns the context limit for a given provider
func GetContextLimit(provider string) int {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if limit, ok := ModelContextLimits[provider]; ok {
		return limit
	}
	return contextLimitDeepSeek // safe default
}

// GetContextLimitForClient returns context limit for a provider+model pair.
// For custom endpoints (and legacy claw402 rows), the underlying model is
// inferred from the model name prefix.
func GetContextLimitForClient(provider, model string) int {
	provider = strings.ToLower(strings.TrimSpace(provider))
	model = strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(model, "/"); idx >= 0 {
		model = model[idx+1:]
	}
	if provider == "custom" || provider == "claw402" || provider == "openrouter" {
		switch {
		case strings.HasPrefix(model, "claude"):
			return ModelContextLimits["claude"]
		case strings.HasPrefix(model, "gpt"), strings.HasPrefix(model, "o1"), strings.HasPrefix(model, "o3"):
			return ModelContextLimits["openai"]
		case strings.HasPrefix(model, "gemini"):
			return ModelContextLimits["gemini"]
		case strings.HasPrefix(model, "grok"):
			return ModelContextLimits["grok"]
		case strings.HasPrefix(model, "kimi"):
			return ModelContextLimits["kimi"]
		case strings.HasPrefix(model, "qwen"):
			return ModelContextLimits["qwen"]
		case strings.HasPrefix(model, "minimax"):
			return ModelContextLimits["minimax"]
		case strings.HasPrefix(model, "deepseek"):
			return ModelContextLimits["deepseek"]
		default:
			return ModelContextLimits["deepseek"]
		}
	}
	return GetContextLimit(provider)
}

// EstimateTokens estimates the total token count for a strategy configuration.
// This is a pure computation based on config fields — no network calls.
func (c *StrategyConfig) EstimateTokens() TokenEstimate {
	breakdown := TokenBreakdown{}

	// --- System Prompt ---
	// Base system prompt: schema + role + rules + output format
	baseChars := 4000 // English default
	if c.Language == "zh" {
		baseChars = 3000
	}
	// Add prompt sections
	baseChars += len(c.PromptSections.RoleDefinition)
	baseChars += len(c.PromptSections.TradingFrequency)
	baseChars += len(c.PromptSections.EntryStandards)
	baseChars += len(c.PromptSections.DecisionProcess)
	baseChars += len(c.CustomPrompt)

	if c.Language == "zh" {
		breakdown.SystemPrompt = baseChars / 2 // CJK: ~2 chars per token
	} else {
		breakdown.SystemPrompt = baseChars / 4 // English: ~4 chars per token
	}

	// --- Fixed Overhead ---
	// Time, BTC price, account info, section headers
	breakdown.FixedOverhead = 800 / 4 // ~200 tokens

	// --- Market Data (compact CSV candles + tail-windowed indicators,
	// per-timeframe bar counts) ---
	numCoins := c.getEffectiveCoinCount()
	openPosCoins := c.RiskControl.MaxPositions
	if openPosCoins < 0 {
		openPosCoins = 0
	}
	totalCoinsForMarket := numCoins + openPosCoins
	tfs := c.effectiveTimeframes()
	numTimeframes := len(tfs)
	klineCount := c.Indicators.Klines.PrimaryCount
	if klineCount <= 0 {
		klineCount = 20
	}

	// Total printed bars per coin across all timeframes (per-timeframe
	// overrides respected via CountFor).
	totalBarsPerCoin := 0
	for _, tf := range tfs {
		totalBarsPerCoin += c.Indicators.Klines.CountFor(tf)
	}

	// Compact indicator summary per timeframe (tail-3 windows, one-line
	// BOLL) instead of full-length series dumps.
	indicatorCharsPerTF := 0
	if c.Indicators.EnableEMA {
		indicatorCharsPerTF += 60
	}
	if c.Indicators.EnableMACD {
		indicatorCharsPerTF += 35
	}
	if c.Indicators.EnableRSI {
		indicatorCharsPerTF += 45
	}
	if c.Indicators.EnableATR {
		indicatorCharsPerTF += 25
	}
	if c.Indicators.EnableBOLL {
		indicatorCharsPerTF += 55
	}
	if c.Indicators.EnableVolume {
		indicatorCharsPerTF += 30
	}

	// ~46 chars per compact CSV candle row.
	totalMarketChars := totalCoinsForMarket * (totalBarsPerCoin*46 + len(tfs)*indicatorCharsPerTF)

	// OI + Funding per coin
	if c.Indicators.EnableOI || c.Indicators.EnableFundingRate {
		totalMarketChars += totalCoinsForMarket * 100
	}

	breakdown.MarketData = totalMarketChars / 4 // numeric data: ~4 chars per token

	// --- Quant Data ---
	if c.Indicators.EnableQuantData {
		quantCharsPerCoin := 0
		if c.Indicators.EnableQuantOI {
			quantCharsPerCoin += 300
		}
		if c.Indicators.EnableQuantNetflow {
			quantCharsPerCoin += 300
		}
		breakdown.QuantData = (totalCoinsForMarket * quantCharsPerCoin) / 4
	}

	// --- Ranking Data ---
	rankingChars := 0
	if c.Indicators.EnableOIRanking {
		limit := c.Indicators.OIRankingLimit
		if limit <= 0 {
			limit = 10
		}
		rankingChars += limit * 60
	}
	if c.Indicators.EnableNetFlowRanking {
		limit := c.Indicators.NetFlowRankingLimit
		if limit <= 0 {
			limit = 10
		}
		rankingChars += limit * 80
	}
	if c.Indicators.EnablePriceRanking {
		limit := c.Indicators.PriceRankingLimit
		if limit <= 0 {
			limit = 10
		}
		// Count durations (comma-separated)
		numDurations := 1
		if c.Indicators.PriceRankingDuration != "" {
			numDurations = len(strings.Split(c.Indicators.PriceRankingDuration, ","))
		}
		rankingChars += limit * numDurations * 40
	}
	breakdown.RankingData = rankingChars / 4

	// --- Total with 15% safety margin ---
	subtotal := breakdown.SystemPrompt + breakdown.MarketData + breakdown.RankingData + breakdown.QuantData + breakdown.FixedOverhead
	total := subtotal * 115 / 100

	// --- Model limits ---
	modelLimits := make([]ModelLimit, 0, len(ModelContextLimits))
	for name, limit := range ModelContextLimits {
		pct := total * 100 / limit
		level := "ok"
		if pct >= 100 {
			level = "danger"
		} else if pct >= 80 {
			level = "warning"
		}
		modelLimits = append(modelLimits, ModelLimit{
			Name:         name,
			ContextLimit: limit,
			UsagePct:     pct,
			Level:        level,
		})
	}

	// Sort by usage_pct desc, then name asc for deterministic order
	sort.Slice(modelLimits, func(i, j int) bool {
		if modelLimits[i].UsagePct != modelLimits[j].UsagePct {
			return modelLimits[i].UsagePct > modelLimits[j].UsagePct
		}
		return modelLimits[i].Name < modelLimits[j].Name
	})

	// --- Suggestions ---
	var suggestions []string
	// Find the strictest model (smallest context)
	minLimit := 0
	for _, limit := range ModelContextLimits {
		if minLimit == 0 || limit < minLimit {
			minLimit = limit
		}
	}
	if minLimit > 0 && total > minLimit {
		if numTimeframes > 1 {
			savedPerTF := (totalCoinsForMarket * (klineCount*46 + indicatorCharsPerTF)) / 4 * 115 / 100
			suggestions = append(suggestions, fmt.Sprintf("Reduce 1 timeframe to save ~%d tokens", savedPerTF))
		}
		if numCoins > 1 {
			savedPerCoin := (totalBarsPerCoin*46 + len(tfs)*indicatorCharsPerTF) / 4 * 115 / 100
			suggestions = append(suggestions, fmt.Sprintf("Reduce 1 coin to save ~%d tokens", savedPerCoin))
		}
		if klineCount > 15 {
			suggestions = append(suggestions, "Reduce K-line count to 15 to save tokens")
		}
	}

	return TokenEstimate{
		Total:       total,
		Breakdown:   breakdown,
		ModelLimits: modelLimits,
		Suggestions: suggestions,
	}
}

// getEffectiveCoinCount returns the estimated number of coins that will be analyzed
func (c *StrategyConfig) getEffectiveCoinCount() int {
	if c.CoinSource.MultiRouteEnabled {
		count := c.RiskControl.MaxPositions
		if count <= 0 {
			count = 1
		}
		if count > MaxCandidateCoins {
			count = MaxCandidateCoins
		}
		return count
	}
	if c.CoinSource.P47H1Enabled {
		return DefaultAI500FunnelPromptLimit
	}
	if c.CoinSource.IsAI500FunnelMode() {
		longOn := c.CoinSource.EffectiveFunnelLongEnabled()
		shortOn := c.CoinSource.EffectiveFunnelShortEnabled()
		if !longOn && !shortOn {
			return 0
		}
		if sq := c.CoinSource.EffectiveFunnelSendQuota(); sq > 0 {
			trendPool := DefaultFunnelTrendPoolDepth
			chopPool := DefaultFunnelChopPoolDepth
			if d := c.CoinSource.EffectiveFunnelPoolDepth(); d > 0 {
				trendPool = d
				chopPool = d
			}
			capCount := 0
			if c.CoinSource.EffectiveFunnelRegimeGate() {
				if longOn {
					capCount = max(capCount, min(sq, trendPool))
				}
				if shortOn {
					capCount = max(capCount, min(sq, trendPool))
				}
				chopSide := (sq + 1) / 2
				chopTot := 0
				if longOn {
					chopTot += min(chopSide, chopPool)
				}
				if shortOn {
					chopTot += min(chopSide, chopPool)
				}
				capCount = max(capCount, chopTot)
			} else if longOn && shortOn {
				capCount = min(sq, 2*trendPool)
			} else {
				capCount = min(sq, trendPool)
			}
			if c.CoinSource.ShadowSupplementEnabled {
				capCount += c.CoinSource.EffectiveShadowSupplementMaxSlots()
			}
			if capCount > MaxCandidateCoins {
				capCount = MaxCandidateCoins
			}
			return capCount
		}
		if c.CoinSource.AI500FunnelPromptLimit > 0 {
			count := c.CoinSource.AI500FunnelPromptLimit
			if count > MaxCandidateCoins {
				count = MaxCandidateCoins
			}
			return count
		}
		capCount := DefaultFunnelUngatedPromptCap
		if c.CoinSource.EffectiveFunnelRegimeGate() || !longOn || !shortOn {
			capCount = DefaultFunnelTrendPromptCap
		}
		if c.CoinSource.AI500Limit > 0 && c.CoinSource.AI500Limit < capCount {
			capCount = c.CoinSource.AI500Limit
		}
		if c.CoinSource.ShadowSupplementEnabled {
			capCount += c.CoinSource.EffectiveShadowSupplementMaxSlots()
			if capCount > MaxCandidateCoins {
				capCount = MaxCandidateCoins
			}
		}
		return capCount
	}
	if c.CoinSource.AI500FunnelEnabled {
		count := c.CoinSource.AI500FunnelPromptLimit
		if count <= 0 {
			count = DefaultAI500FunnelPromptLimit
		}
		if count > MaxCandidateCoins {
			count = MaxCandidateCoins
		}
		return count
	}
	count := 0
	switch c.CoinSource.SourceType {
	case "static":
		count = len(c.CoinSource.StaticCoins)
	case "ai500":
		count = c.CoinSource.AI500Limit
		if c.CoinSource.ShadowSupplementEnabled {
			if count <= 0 {
				count = DefaultAI500Limit
			}
			count += c.CoinSource.EffectiveShadowSupplementMaxSlots()
			if count > MaxCandidateCoins {
				count = MaxCandidateCoins
			}
		}
	case "oi_top":
		count = c.CoinSource.OITopLimit
	case "oi_low":
		count = c.CoinSource.OILowLimit
	case "hyper_rank":
		count = c.CoinSource.HyperRankLimit
	case "hyper_main":
		count = c.CoinSource.HyperMainLimit
	case "hyper_all":
		count = MaxCandidateCoins
	case "mixed":
		if c.CoinSource.UseAI500 {
			n := c.CoinSource.AI500Limit
			if n <= 0 {
				n = DefaultAI500Limit
			}
			count += n
		}
		if c.CoinSource.UseOITop {
			n := c.CoinSource.OITopLimit
			if n <= 0 {
				n = 3
			}
			count += n
		}
		if c.CoinSource.UseOILow {
			n := c.CoinSource.OILowLimit
			if n <= 0 {
				n = 3
			}
			count += n
		}
		if c.CoinSource.UseHyperMain {
			n := c.CoinSource.HyperMainLimit
			if n <= 0 {
				n = MaxCandidateCoins
			}
			count += n
		}
		if c.CoinSource.UseHyperAll {
			count += MaxCandidateCoins
		}
		count += len(c.CoinSource.StaticCoins)
	default:
		count = c.CoinSource.HyperRankLimit
	}
	if count <= 0 {
		count = 3
	}
	return count
}

func (c *StrategyConfig) effectiveTimeframes() []string {
	tfs := append([]string(nil), c.Indicators.Klines.SelectedTimeframes...)
	if len(tfs) == 0 {
		ptf := c.Indicators.Klines.PrimaryTimeframe
		if ptf == "" {
			ptf = "15m"
		}
		tfs = []string{ptf}
		if ltf := c.Indicators.Klines.LongerTimeframe; ltf != "" && ltf != ptf {
			tfs = append(tfs, ltf)
		}
	}
	if c.CoinSource.P47H1Enabled || c.CoinSource.MultiRouteEnabled {
		has1h := false
		for _, tf := range tfs {
			if tf == "1h" {
				has1h = true
				break
			}
		}
		if !has1h {
			tfs = append(tfs, "1h")
		}
	}
	if c.CoinSource.IsAI500FunnelMode() {
		for _, reqTF := range []string{"15m", "1h", "4h"} {
			found := false
			for _, tf := range tfs {
				if tf == reqTF {
					found = true
					break
				}
			}
			if !found {
				tfs = append(tfs, reqTF)
			}
		}
	}
	return tfs
}

// getEffectiveTimeframeCount returns the number of timeframes that will be used
func (c *StrategyConfig) getEffectiveTimeframeCount() int {
	return len(c.effectiveTimeframes())
}
