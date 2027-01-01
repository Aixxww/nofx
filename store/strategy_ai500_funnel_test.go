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
	if merged.CoinSource.FunnelStage2Gates.EffectiveL4OI() {
		t.Fatalf("expected FunnelStage2Gates.EffectiveL4OI() == false")
	}
	if !merged.CoinSource.FunnelStage2Gates.EffectiveL1Structure() {
		t.Fatalf("expected untouched stage-2 gate L1 to stay true")
	}
	if !merged.CoinSource.FunnelStage2Gates.EffectiveS1StructureTrigger() {
		t.Fatalf("expected untouched short gate S1 to stay true")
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
}

func TestAI500FunnelConfig_ClampAndTokenEstimate(t *testing.T) {
	cfg := GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.AI500Limit = 10
	legacyEst := cfg.EstimateTokens()

	cfg.CoinSource.SelectionMode = "funnel"
	cfg.CoinSource.FunnelPoolDepth = 99
	before := cfg
	cfg.ClampLimits()

	if cfg.CoinSource.FunnelPoolDepth != MaxFunnelPoolDepth {
		t.Fatalf("FunnelPoolDepth = %d, want clamped %d", cfg.CoinSource.FunnelPoolDepth, MaxFunnelPoolDepth)
	}
	warnings := StrategyClampWarnings(before, cfg, "en")
	foundWarn := false
	for _, w := range warnings {
		if strings.Contains(w, "funnel_pool_depth") {
			foundWarn = true
			break
		}
	}
	if !foundWarn {
		t.Fatalf("expected clamp warning for funnel_pool_depth, got %v", warnings)
	}

	// Funnel mode ensures 15m/1h/4h timeframes and caps prompt coins (2 with regime gate on).
	if got := cfg.getEffectiveCoinCount(); got != DefaultFunnelTrendPromptCap {
		t.Fatalf("funnel gated getEffectiveCoinCount() = %d, want %d", got, DefaultFunnelTrendPromptCap)
	}
	cfg.CoinSource.FunnelRegimeGate = boolPtrTest(false)
	if got := cfg.getEffectiveCoinCount(); got != DefaultFunnelUngatedPromptCap {
		t.Fatalf("funnel ungated mixed getEffectiveCoinCount() = %d, want %d", got, DefaultFunnelUngatedPromptCap)
	}
	_ = legacyEst
}
