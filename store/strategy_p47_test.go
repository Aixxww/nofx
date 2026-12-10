package store

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestP47StrategyConfigDefaultsOffAndJSONRoundTrip(t *testing.T) {
	def := GetDefaultStrategyConfig("en")
	if def.CoinSource.P47H1Enabled ||
		def.RiskControl.P47ExitMode ||
		def.RiskControl.P47TimeExitHours != 0 ||
		def.RiskControl.P47WideTrailingEnabled ||
		def.RiskControl.P47MakerEntry ||
		def.RiskControl.P47MakerTimeoutMinutes != 0 {
		t.Fatalf("expected all P47 config flags default OFF/0, got coin=%+v risk=%+v", def.CoinSource, def.RiskControl)
	}

	rawDef, err := json.Marshal(def)
	if err != nil {
		t.Fatalf("Marshal default config: %v", err)
	}
	if strings.Contains(string(rawDef), "p47_") {
		t.Fatalf("default-off marshaled config must omit p47_* keys, got: %s", string(rawDef))
	}

	// Test top-level ai_config.p47_* shorthand unmarshaling
	shorthandJSON := `{
		"strategy_type": "ai_trading",
		"language": "en",
		"ai_config": {
			"p47_h1_enabled": true,
			"p47_exit_mode": true,
			"p47_time_exit_hours": 12,
			"p47_wide_trailing_enabled": true,
			"p47_maker_entry": true,
			"p47_maker_timeout_minutes": 10,
			"coin_source": {"source_type": "ai500"},
			"indicators": {"klines": {"primary_timeframe": "1h"}},
			"risk_control": {"max_positions": 3}
		}
	}`
	var parsed StrategyConfig
	if err := json.Unmarshal([]byte(shorthandJSON), &parsed); err != nil {
		t.Fatalf("Unmarshal shorthand P47 JSON: %v", err)
	}
	if !parsed.CoinSource.P47H1Enabled ||
		!parsed.RiskControl.P47ExitMode ||
		parsed.RiskControl.P47TimeExitHours != 12 ||
		!parsed.RiskControl.P47WideTrailingEnabled ||
		!parsed.RiskControl.P47MakerEntry ||
		parsed.RiskControl.P47MakerTimeoutMinutes != 10 {
		t.Fatalf("shorthand P47 flags did not populate: coin=%+v risk=%+v", parsed.CoinSource, parsed.RiskControl)
	}

	// ClampLimits bounds check
	parsed.RiskControl.P47TimeExitHours = 999
	parsed.RiskControl.P47MakerTimeoutMinutes = -5
	parsed.ClampLimits()
	if parsed.RiskControl.P47TimeExitHours != 168 || parsed.RiskControl.P47MakerTimeoutMinutes != 0 {
		t.Fatalf("unexpected clamped P47 bounds: hours=%v timeout=%v",
			parsed.RiskControl.P47TimeExitHours, parsed.RiskControl.P47MakerTimeoutMinutes)
	}
}
