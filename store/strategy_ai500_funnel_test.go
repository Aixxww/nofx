package store

import (
	"encoding/json"
	"strings"
	"testing"
)

func boolPtrTest(v bool) *bool { return &v }

func TestAI500FunnelConfig_DefaultLegacyAndBackwardCompat(t *testing.T) {
	cfg := GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.ClampLimits()

	if got := cfg.CoinSource.EffectiveSelectionMode(); got != AI500SelectionModeLegacy {
		t.Fatalf("default EffectiveSelectionMode() = %q, want %q", got, AI500SelectionModeLegacy)
	}
	if cfg.CoinSource.IsAI500FunnelMode() {
		t.Fatalf("default IsAI500FunnelMode() = true, want false (legacy default)")
	}
	if !cfg.CoinSource.EffectiveFunnelLongEnabled() || !cfg.CoinSource.EffectiveFunnelShortEnabled() || !cfg.CoinSource.EffectiveFunnelRegimeGate() {
		t.Fatalf("expected absent funnel booleans to default to true")
	}
	if cfg.CoinSource.EffectiveFunnelPoolDepth() != 0 {
		t.Fatalf("default EffectiveFunnelPoolDepth() = %d, want 0 (auto)", cfg.CoinSource.EffectiveFunnelPoolDepth())
	}
	if cfg.CoinSource.EffectiveFunnelSendQuota() != 0 {
		t.Fatalf("default EffectiveFunnelSendQuota() = %d, want 0 (auto)", cfg.CoinSource.EffectiveFunnelSendQuota())
	}
	if !cfg.CoinSource.FunnelStage2Gates.EffectiveG4RoomRR() {
		t.Fatalf("default EffectiveG4RoomRR() = false, want true")
	}

	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal default config: %v", err)
	}
	jsonStr := string(raw)
	for _, key := range []string{
		"selection_mode",
		"funnel_long_enabled",
		"funnel_short_enabled",
		"funnel_regime_gate",
		"funnel_pool_depth",
		"funnel_send_quota",
		"funnel_stage2_gates",
	} {
		if strings.Contains(jsonStr, key) {
			t.Fatalf("default config JSON unexpectedly emitted %q: %s", key, jsonStr)
		}
	}
}

func TestAI500FunnelConfig_MergeRoundTripAndExplicitFalsePersistence(t *testing.T) {
	base := GetDefaultStrategyConfig("en")
	base.CoinSource.SourceType = "ai500"
	base.CoinSource.UseAI500 = true

	// Enable funnel in long-only mode with regime gate off, pool depth 15, and L4 gate toggled off.
	merged, err := MergeStrategyConfig(base, map[string]any{
		"coin_source": map[string]any{
			"selection_mode":       "funnel",
			"funnel_long_enabled":  true,
			"funnel_short_enabled": false,
			"funnel_regime_gate":   false,
			"funnel_pool_depth":    15,
			"funnel_send_quota":    5,
			"funnel_stage2_gates": map[string]any{
				"l4_oi": false,
			},
		},
	})
	if err != nil {
		t.Fatalf("MergeStrategyConfig to funnel failed: %v", err)
	}
	merged.ClampLimits()

	if !merged.CoinSource.IsAI500FunnelMode() {
		t.Fatalf("expected IsAI500FunnelMode() == true after merge")
	}
	if !merged.CoinSource.EffectiveFunnelLongEnabled() {
		t.Fatalf("expected EffectiveFunnelLongEnabled() == true")
	}
	if merged.CoinSource.EffectiveFunnelShortEnabled() {
		t.Fatalf("expected EffectiveFunnelShortEnabled() == false (explicit false must persist)")
	}
	if merged.CoinSource.EffectiveFunnelRegimeGate() {
		t.Fatalf("expected EffectiveFunnelRegimeGate() == false (explicit false must persist)")
	}
	if merged.CoinSource.EffectiveFunnelPoolDepth() != 15 {
		t.Fatalf("EffectiveFunnelPoolDepth() = %d, want 15", merged.CoinSource.EffectiveFunnelPoolDepth())
	}
	if merged.CoinSource.EffectiveFunnelSendQuota() != 5 {
		t.Fatalf("EffectiveFunnelSendQuota() = %d, want 5", merged.CoinSource.EffectiveFunnelSendQuota())
	}
	if merged.CoinSource.FunnelStage2Gates.EffectiveL4OI() {
		t.Fatalf("expected FunnelStage2Gates.EffectiveL4OI() == false")
	}
	if !merged.CoinSource.FunnelStage2Gates.EffectiveL1Structure() {
		t.Fatalf("expected untouched stage-2 gate L1 to stay true")
	}
	if !merged.CoinSource.FunnelStage2Gates.EffectiveS1StructureTrigger() {
		t.Fatalf("expected untouched short gate S1 to stay true")
	}
	if !merged.CoinSource.FunnelStage2Gates.EffectiveG4RoomRR() {
		t.Fatalf("expected untouched G4RoomRR gate to stay true by default")
	}
	if merged.CoinSource.FunnelStage2Gates.EffectiveS2Extension() ||
		merged.CoinSource.FunnelStage2Gates.EffectiveS3OI() ||
		merged.CoinSource.FunnelStage2Gates.EffectiveS5Room() {
		t.Fatalf("expected S2/S3/S5 demoted to record-only (false) by default")
	}
	if merged.CoinSource.FunnelStage2Gates.EffectiveS4Climax() {
		t.Fatalf("expected S4 climax veto permanently false")
	}
	explicitS4 := &FunnelStage2GateConfig{S4Climax: boolPtrTest(true), S3OI: boolPtrTest(true)}
	if explicitS4.EffectiveS4Climax() {
		t.Fatalf("expected EffectiveS4Climax() to remain false even if legacy config set s4_climax=true")
	}
	if !explicitS4.EffectiveS3OI() {
		t.Fatalf("expected explicit s3_oi=true opt-in to enable S3")
	}
	if (&FunnelStage2GateConfig{Enabled: boolPtrTest(false)}).EffectiveG4RoomRR() {
		t.Fatalf("expected master enabled=false to disable EffectiveG4RoomRR()")
	}

	// Verify explicit g4_room_rr=false toggle persists across MergeStrategyConfig and JSON round-trip.
	g4Off, err := MergeStrategyConfig(merged, map[string]any{
		"coin_source": map[string]any{
			"funnel_stage2_gates": map[string]any{
				"g4_room_rr": false,
			},
		},
	})
	if err != nil {
		t.Fatalf("MergeStrategyConfig g4_room_rr=false failed: %v", err)
	}
	if g4Off.CoinSource.FunnelStage2Gates.EffectiveG4RoomRR() {
		t.Fatalf("expected EffectiveG4RoomRR() == false when g4_room_rr=false")
	}
	g4Blob, err := json.Marshal(g4Off)
	if err != nil {
		t.Fatalf("marshal g4Off: %v", err)
	}
	var g4Reloaded StrategyConfig
	if err := json.Unmarshal(g4Blob, &g4Reloaded); err != nil {
		t.Fatalf("unmarshal g4Off: %v", err)
	}
	if g4Reloaded.CoinSource.FunnelStage2Gates.EffectiveG4RoomRR() {
		t.Fatalf("g4_room_rr=false lost after JSON round-trip: %+v", g4Reloaded.CoinSource.FunnelStage2Gates)
	}
	if !g4Reloaded.CoinSource.FunnelStage2Gates.EffectiveL1Structure() {
		t.Fatalf("expected untouched L1 to remain true when g4_room_rr=false")
	}

	// Verify JSON round-trip preserves explicit false booleans.
	blob, err := json.Marshal(merged)
	if err != nil {
		t.Fatalf("marshal merged: %v", err)
	}
	var reloaded StrategyConfig
	if err := json.Unmarshal(blob, &reloaded); err != nil {
		t.Fatalf("unmarshal merged: %v", err)
	}
	if reloaded.CoinSource.EffectiveFunnelShortEnabled() || reloaded.CoinSource.EffectiveFunnelRegimeGate() {
		t.Fatalf("explicit false booleans lost after JSON round-trip: %+v", reloaded.CoinSource)
	}

	// Flipping selection_mode back to "legacy" turns funnel off while keeping stored settings inert.
	backToLegacy, err := MergeStrategyConfig(reloaded, map[string]any{
		"coin_source": map[string]any{
			"selection_mode": "legacy",
		},
	})
	if err != nil {
		t.Fatalf("MergeStrategyConfig back to legacy: %v", err)
	}
	if backToLegacy.CoinSource.IsAI500FunnelMode() {
		t.Fatalf("expected IsAI500FunnelMode() == false when selection_mode='legacy'")
	}
	if backToLegacy.CoinSource.EffectiveFunnelPoolDepth() != 15 {
		t.Fatalf("expected stored funnel_pool_depth=15 preserved inertly, got %d", backToLegacy.CoinSource.EffectiveFunnelPoolDepth())
	}
	if backToLegacy.CoinSource.EffectiveFunnelSendQuota() != 5 {
		t.Fatalf("expected stored funnel_send_quota=5 preserved inertly, got %d", backToLegacy.CoinSource.EffectiveFunnelSendQuota())
	}

	// Explicit 0 in deep-merge resets funnel_send_quota back to auto (0).
	resetQuota, err := MergeStrategyConfig(reloaded, map[string]any{
		"coin_source": map[string]any{
			"funnel_send_quota": 0,
		},
	})
	if err != nil {
		t.Fatalf("MergeStrategyConfig reset funnel_send_quota=0: %v", err)
	}
	if resetQuota.CoinSource.EffectiveFunnelSendQuota() != 0 {
		t.Fatalf("expected funnel_send_quota=0 after explicit reset, got %d", resetQuota.CoinSource.EffectiveFunnelSendQuota())
	}
}

func TestAI500FunnelConfig_ClampAndTokenEstimate(t *testing.T) {
	cfg := GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.AI500Limit = 10
	legacyEst := cfg.EstimateTokens()

	cfg.CoinSource.SelectionMode = "funnel"
	cfg.CoinSource.FunnelPoolDepth = 99
	cfg.CoinSource.FunnelSendQuota = 15
	before := cfg
	cfg.ClampLimits()

	if cfg.CoinSource.FunnelPoolDepth != MaxFunnelPoolDepth {
		t.Fatalf("FunnelPoolDepth = %d, want clamped %d", cfg.CoinSource.FunnelPoolDepth, MaxFunnelPoolDepth)
	}
	if cfg.CoinSource.FunnelSendQuota != MaxFunnelSendQuota {
		t.Fatalf("FunnelSendQuota = %d, want clamped %d", cfg.CoinSource.FunnelSendQuota, MaxFunnelSendQuota)
	}
	warnings := StrategyClampWarnings(before, cfg, "en")
	foundWarn := false
	foundQuotaWarn := false
	for _, w := range warnings {
		if strings.Contains(w, "funnel_pool_depth") {
			foundWarn = true
		}
		if strings.Contains(w, "funnel_send_quota") {
			foundQuotaWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("expected clamp warning for funnel_pool_depth, got %v", warnings)
	}
	if !foundQuotaWarn {
		t.Fatalf("expected clamp warning for funnel_send_quota, got %v", warnings)
	}

	// Verify negative FunnelSendQuota clamps to 0 with warning.
	negCfg := cfg
	negCfg.CoinSource.FunnelSendQuota = -3
	beforeNeg := negCfg
	negCfg.ClampLimits()
	if negCfg.CoinSource.FunnelSendQuota != 0 {
		t.Fatalf("negative FunnelSendQuota = %d, want clamped 0", negCfg.CoinSource.FunnelSendQuota)
	}
	negWarns := StrategyClampWarnings(beforeNeg, negCfg, "en")
	foundNegWarn := false
	for _, w := range negWarns {
		if strings.Contains(w, "funnel_send_quota") {
			foundNegWarn = true
			break
		}
	}
	if !foundNegWarn {
		t.Fatalf("expected clamp warning for negative funnel_send_quota, got %v", negWarns)
	}

	// Reset send quota to auto (0) to verify auto coin-count estimation, then test custom send quota.
	cfg.CoinSource.FunnelSendQuota = 0
	// Funnel mode ensures 15m/1h/4h timeframes and caps prompt coins (2 with regime gate on).
	if got := cfg.getEffectiveCoinCount(); got != DefaultFunnelTrendPromptCap {
		t.Fatalf("funnel gated getEffectiveCoinCount() = %d, want %d", got, DefaultFunnelTrendPromptCap)
	}
	// Odd send quota N=3 in gated mixed: UP=3L, DOWN=3S, CHOP=2L+2S=4 -> worst-case 4.
	cfg.CoinSource.FunnelPoolDepth = 0
	cfg.CoinSource.FunnelSendQuota = 3
	if got := cfg.getEffectiveCoinCount(); got != 4 {
		t.Fatalf("funnel gated send_quota=3 getEffectiveCoinCount() = %d, want 4", got)
	}
	// Send quota N=8 capped by custom pool depth 3 in gated mixed: UP=3, DOWN=3, CHOP=3L+3S=6 -> worst-case 6.
	cfg.CoinSource.FunnelPoolDepth = 3
	cfg.CoinSource.FunnelSendQuota = 8
	if got := cfg.getEffectiveCoinCount(); got != 6 {
		t.Fatalf("funnel gated send_quota=8 pool_depth=3 getEffectiveCoinCount() = %d, want 6", got)
	}

	cfg.CoinSource.FunnelPoolDepth = 0
	cfg.CoinSource.FunnelSendQuota = 0
	cfg.CoinSource.FunnelRegimeGate = boolPtrTest(false)
	if got := cfg.getEffectiveCoinCount(); got != DefaultFunnelUngatedPromptCap {
		t.Fatalf("funnel ungated mixed getEffectiveCoinCount() = %d, want %d", got, DefaultFunnelUngatedPromptCap)
	}
	_ = legacyEst
}
