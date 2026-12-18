package store

import (
	"encoding/json"
	"testing"
)

func TestStrategyConfigMarshalSeparatesGridAndAIConfig(t *testing.T) {
	cfg := GetDefaultStrategyConfig("zh")
	cfg.StrategyType = "grid_trading"
	cfg.GridConfig = &GridStrategyConfig{
		Symbol:          "BTCUSDT",
		GridCount:       20,
		TotalInvestment: 200,
		Leverage:        2,
		UseATRBounds:    true,
		ATRMultiplier:   2,
		Distribution:    "uniform",
	}

	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal grid config: %v", err)
	}

	var asMap map[string]any
	if err := json.Unmarshal(raw, &asMap); err != nil {
		t.Fatalf("unmarshal grid config map: %v", err)
	}
	if asMap["strategy_type"] != "grid_trading" {
		t.Fatalf("expected grid strategy_type, got %v", asMap["strategy_type"])
	}
	if _, ok := asMap["grid_config"]; !ok {
		t.Fatalf("expected grid_config in grid strategy JSON: %s", string(raw))
	}
	for _, key := range []string{"ai_config", "coin_source", "indicators", "risk_control", "prompt_sections", "custom_prompt"} {
		if _, ok := asMap[key]; ok {
			t.Fatalf("did not expect %s in grid strategy JSON: %s", key, string(raw))
		}
	}
}

func TestStrategyConfigUnmarshalLegacyFlatAIConfig(t *testing.T) {
	raw := []byte(`{
		"strategy_type":"ai_trading",
		"coin_source":{"source_type":"static","static_coins":["ETHUSDT"]},
		"indicators":{"klines":{"primary_timeframe":"15m"}},
		"risk_control":{"max_positions":2,"min_confidence":80},
		"prompt_sections":{"entry_standards":"trend only"},
		"custom_prompt":"prefer ETH"
	}`)

	var cfg StrategyConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unmarshal legacy flat config: %v", err)
	}
	if cfg.CoinSource.SourceType != "static" || len(cfg.CoinSource.StaticCoins) != 1 || cfg.CoinSource.StaticCoins[0] != "ETHUSDT" {
		t.Fatalf("legacy coin source was not normalized: %+v", cfg.CoinSource)
	}
	if cfg.Indicators.Klines.PrimaryTimeframe != "15m" {
		t.Fatalf("legacy indicators were not normalized: %+v", cfg.Indicators.Klines)
	}

	normalized, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal normalized config: %v", err)
	}
	var asMap map[string]any
	if err := json.Unmarshal(normalized, &asMap); err != nil {
		t.Fatalf("unmarshal normalized map: %v", err)
	}
	if _, ok := asMap["ai_config"]; !ok {
		t.Fatalf("expected ai_config after normalizing legacy config: %s", string(normalized))
	}
	if _, ok := asMap["coin_source"]; ok {
		t.Fatalf("did not expect legacy coin_source at top level: %s", string(normalized))
	}
}

func TestStrategyConfigNormalizeProductSchemaForLLMLabels(t *testing.T) {
	cfg := GetDefaultStrategyConfig("zh")
	patch := map[string]any{
		"strategy_type": "AI strategy",
		"ai_config": map[string]any{
			"coin_source": map[string]any{
				"source_type": "AI500",
			},
			"indicators": map[string]any{
				"klines": map[string]any{
					"primary_timeframe":   "1 minute",
					"selected_timeframes": []any{`["1m"`, `"5m"`, `"15m"]`},
				},
			},
		},
	}

	merged, err := MergeStrategyConfig(cfg, patch)
	if err != nil {
		t.Fatalf("merge strategy config: %v", err)
	}
	merged.ClampLimits()

	if merged.StrategyType != "ai_trading" {
		t.Fatalf("strategy_type = %q, want ai_trading", merged.StrategyType)
	}
	if merged.CoinSource.SourceType != "ai500" {
		t.Fatalf("source_type = %q, want ai500", merged.CoinSource.SourceType)
	}
	if !merged.CoinSource.UseAI500 || merged.CoinSource.UseOITop || merged.CoinSource.UseOILow {
		t.Fatalf("coin source flags not normalized: %+v", merged.CoinSource)
	}
	if merged.Indicators.Klines.PrimaryTimeframe != "1m" {
		t.Fatalf("primary_timeframe = %q, want 1m", merged.Indicators.Klines.PrimaryTimeframe)
	}
	want := []string{"1m", "5m", "15m"}
	if len(merged.Indicators.Klines.SelectedTimeframes) != len(want) {
		t.Fatalf("selected_timeframes = %+v, want %+v", merged.Indicators.Klines.SelectedTimeframes, want)
	}
	for i := range want {
		if merged.Indicators.Klines.SelectedTimeframes[i] != want[i] {
			t.Fatalf("selected_timeframes = %+v, want %+v", merged.Indicators.Klines.SelectedTimeframes, want)
		}
	}
}

func TestStrategyConfigNormalizeProductSchemaForLegacyVergexSignal(t *testing.T) {
	// The Vergex/Claw402 signal service was removed in P2: legacy labels and
	// stored "vergex_signal" values degrade to the static source, keeping the
	// strategy's own coin list and clearing every dynamic source flag.
	for _, sourceType := range []string{"Claw402 Vergex signal board", "vergex_signal"} {
		cfg := GetDefaultStrategyConfig("zh")
		cfg.CoinSource = CoinSourceConfig{
			SourceType:  sourceType,
			StaticCoins: []string{"xyz:nvda", "XYZ:AAPL"},
		}

		cfg.NormalizeProductSchema()

		if cfg.CoinSource.SourceType != "static" {
			t.Fatalf("source_type %q normalized to %q, want static", sourceType, cfg.CoinSource.SourceType)
		}
		if cfg.CoinSource.UseAI500 || cfg.CoinSource.UseOITop || cfg.CoinSource.UseOILow || cfg.CoinSource.UseHyperAll || cfg.CoinSource.UseHyperMain {
			t.Fatalf("legacy source must clear dynamic source flags, got %+v", cfg.CoinSource)
		}
		if got := cfg.CoinSource.StaticCoins; len(got) != 2 || got[0] != "XYZ:NVDA" || got[1] != "XYZ:AAPL" {
			t.Fatalf("static_coins = %+v, want normalized xyz symbols", got)
		}
	}
}

func TestNormalizeProductSchemaPreservesMixedAndClampsHyperMainLimit(t *testing.T) {
	cfg := GetDefaultStrategyConfig("en")
	cfg.CoinSource = CoinSourceConfig{
		SourceType:     "Mixed",
		UseAI500:       true,
		AI500Limit:     25,
		UseOITop:       true,
		OITopLimit:     15,
		UseOILow:       true,
		OILowLimit:     0,
		UseHyperMain:   true,
		HyperMainLimit: 50,
		StaticCoins:    []string{"btcusdt", "ethusdt"},
	}

	cfg.ClampLimits()

	if cfg.CoinSource.SourceType != "mixed" {
		t.Fatalf("source_type = %q, want mixed", cfg.CoinSource.SourceType)
	}
	if !cfg.CoinSource.UseAI500 || !cfg.CoinSource.UseOITop || !cfg.CoinSource.UseOILow || !cfg.CoinSource.UseHyperMain {
		t.Fatalf("mixed flags were wiped: %+v", cfg.CoinSource)
	}
	if cfg.CoinSource.AI500Limit != MaxCandidateCoins {
		t.Fatalf("ai500_limit = %d, want %d", cfg.CoinSource.AI500Limit, MaxCandidateCoins)
	}
	if cfg.CoinSource.OITopLimit != MaxCandidateCoins {
		t.Fatalf("oi_top_limit = %d, want %d", cfg.CoinSource.OITopLimit, MaxCandidateCoins)
	}
	if cfg.CoinSource.OILowLimit != 3 {
		t.Fatalf("oi_low_limit = %d, want default 3", cfg.CoinSource.OILowLimit)
	}
	if cfg.CoinSource.HyperMainLimit != MaxCandidateCoins {
		t.Fatalf("hyper_main_limit = %d, want %d", cfg.CoinSource.HyperMainLimit, MaxCandidateCoins)
	}

	// Verify GetContextLimitForClient handles uppercase + vendor/ prefix.
	if got := GetContextLimitForClient("Custom", "OpenAI/GPT-4o"); got != contextLimitOpenAI {
		t.Fatalf("GetContextLimitForClient(Custom, OpenAI/GPT-4o) = %d, want %d", got, contextLimitOpenAI)
	}
	if got := GetContextLimitForClient("openrouter", "anthropic/claude-3.5-sonnet"); got != contextLimitClaude {
		t.Fatalf("GetContextLimitForClient(openrouter, anthropic/claude-3.5-sonnet) = %d, want %d", got, contextLimitClaude)
	}

	// Verify EstimateTokens includes MultiRouteEnabled, worst-case MaxPositions
	// open-position OHLCV sections, and auto-appended "1h" klines.
	mrBase := GetDefaultStrategyConfig("en")
	mrBase.CoinSource = CoinSourceConfig{
		SourceType:        "static",
		StaticCoins:       []string{"BTCUSDT", "ETHUSDT"},
		MultiRouteEnabled: true,
	}
	mrBase.Indicators.Klines.PrimaryTimeframe = "15m"
	mrBase.Indicators.Klines.SelectedTimeframes = []string{"15m"}
	mrBase.Indicators.Klines.PrimaryCount = 30
	mrBase.RiskControl.MaxPositions = 0
	estNoPos := mrBase.EstimateTokens()
	if got := mrBase.getEffectiveCoinCount(); got != 1 {
		t.Fatalf("MultiRoute getEffectiveCoinCount with MaxPositions=0 = %d, want 1", got)
	}
	if got := mrBase.getEffectiveTimeframeCount(); got != 2 {
		t.Fatalf("MultiRoute getEffectiveTimeframeCount(['15m']) = %d, want 2 (15m + auto 1h)", got)
	}

	mrWithPos := mrBase
	mrWithPos.RiskControl.MaxPositions = 5
	estWithPos := mrWithPos.EstimateTokens()
	if got := mrWithPos.getEffectiveCoinCount(); got != 5 {
		t.Fatalf("MultiRoute getEffectiveCoinCount with MaxPositions=5 = %d, want 5", got)
	}
	if estWithPos.Breakdown.MarketData <= estNoPos.Breakdown.MarketData {
		t.Fatalf("expected MarketData tokens with MaxPositions=5 (%d) > MaxPositions=0 (%d)",
			estWithPos.Breakdown.MarketData, estNoPos.Breakdown.MarketData)
	}
}

func TestMergeStrategyConfigDisablesP47ShorthandAndClearsRoutes(t *testing.T) {
	base := GetDefaultStrategyConfig("en")
	enablePatch := map[string]any{
		"ai_config": map[string]any{
			"p47_h1_enabled":            true,
			"p47_exit_mode":             true,
			"p47_time_exit_hours":       12.0,
			"p47_wide_trailing_enabled": true,
			"p47_maker_entry":           true,
			"p47_maker_timeout_minutes": 10.0,
			"coin_source": map[string]any{
				"multi_route_enabled": true,
				"routes": map[string]any{
					"p47_h1": map[string]any{"mode": "live_probation"},
					"p47_h5": map[string]any{"mode": "shadow"},
				},
			},
		},
	}

	enabled, err := MergeStrategyConfig(base, enablePatch)
	if err != nil {
		t.Fatalf("enable patch failed: %v", err)
	}
	if !enabled.CoinSource.P47H1Enabled ||
		!enabled.RiskControl.P47ExitMode ||
		enabled.RiskControl.P47TimeExitHours != 12 ||
		!enabled.RiskControl.P47WideTrailingEnabled ||
		!enabled.RiskControl.P47MakerEntry ||
		enabled.RiskControl.P47MakerTimeoutMinutes != 10 {
		t.Fatalf("enable patch did not set all P47 fields: coin=%+v risk=%+v", enabled.CoinSource, enabled.RiskControl)
	}
	if len(enabled.CoinSource.Routes) != 2 {
		t.Fatalf("expected 2 routes after enable patch, got %+v", enabled.CoinSource.Routes)
	}

	// Bidirectional shorthand patch: turn booleans OFF, update non-zero durations,
	// and clear routes via "routes": {}.
	disablePatch := map[string]any{
		"ai_config": map[string]any{
			"p47_h1_enabled":            false,
			"p47_exit_mode":             false,
			"p47_time_exit_hours":       24.0,
			"p47_wide_trailing_enabled": false,
			"p47_maker_entry":           false,
			"p47_maker_timeout_minutes": 5.0,
			"coin_source": map[string]any{
				"routes": map[string]any{},
			},
		},
	}
	disabled, err := MergeStrategyConfig(enabled, disablePatch)
	if err != nil {
		t.Fatalf("disable patch failed: %v", err)
	}
	if disabled.CoinSource.P47H1Enabled ||
		disabled.RiskControl.P47ExitMode ||
		disabled.RiskControl.P47WideTrailingEnabled ||
		disabled.RiskControl.P47MakerEntry {
		t.Fatalf("p47_* shorthand false failed to disable flags: coin=%+v risk=%+v", disabled.CoinSource, disabled.RiskControl)
	}
	if disabled.RiskControl.P47TimeExitHours != 24 || disabled.RiskControl.P47MakerTimeoutMinutes != 5 {
		t.Fatalf("p47_* shorthand durations failed to update: hours=%v timeout=%v",
			disabled.RiskControl.P47TimeExitHours, disabled.RiskControl.P47MakerTimeoutMinutes)
	}
	if len(disabled.CoinSource.Routes) != 0 {
		t.Fatalf("routes: {} failed to clear routes, got %+v", disabled.CoinSource.Routes)
	}

	// Also confirm "routes": null clears routes after re-enabling.
	clearNull, err := MergeStrategyConfig(enabled, map[string]any{
		"ai_config": map[string]any{
			"coin_source": map[string]any{
				"routes": nil,
			},
		},
	})
	if err != nil {
		t.Fatalf("routes null patch failed: %v", err)
	}
	if len(clearNull.CoinSource.Routes) != 0 {
		t.Fatalf("routes: null failed to clear routes, got %+v", clearNull.CoinSource.Routes)
	}

	// Verify StrategyClampWarnings reports P44-MultiRoute and HyperMainLimit clamps.
	before := GetDefaultStrategyConfig("en")
	before.CoinSource.HyperMainLimit = 50
	before.RiskControl.ProtectorTriggerR = 9.0
	before.RiskControl.StagnationHoldMinutes = 5000
	before.RiskControl.P47TimeExitHours = 500
	before.RiskControl.RouteProbationRiskPct = 50
	after := before
	after.ClampLimits()
	warnings := StrategyClampWarnings(before, after, "en")
	if len(warnings) < 5 {
		t.Fatalf("expected >=5 clamp warnings for P44-MultiRoute/HyperMainLimit fields, got %v", warnings)
	}
}
