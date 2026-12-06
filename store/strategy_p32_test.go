package store

import (
	"testing"
)

// P32/#5: presence detection for min_risk_reward_ratio on raw config
// JSON — absent/null must be distinguishable from an explicit 0.
func TestP32RawConfigHasMinRiskReward(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"nested present", `{"ai_config":{"risk_control":{"min_risk_reward_ratio":2.5}}}`, true},
		{"nested explicit zero", `{"ai_config":{"risk_control":{"min_risk_reward_ratio":0}}}`, true},
		{"nested absent", `{"ai_config":{"risk_control":{"max_positions":3}}}`, false},
		{"nested null", `{"ai_config":{"risk_control":{"min_risk_reward_ratio":null}}}`, false},
		{"flat present", `{"risk_control":{"min_risk_reward_ratio":1.5}}`, true},
		{"flat explicit zero", `{"risk_control":{"min_risk_reward_ratio":0}}`, true},
		{"no risk control", `{"ai_config":{}}`, false},
		{"garbage", `not json`, false},
		{"empty", ``, false},
	}
	for _, tc := range cases {
		if got := RawConfigHasMinRiskReward(tc.raw); got != tc.want {
			t.Errorf("%s: RawConfigHasMinRiskReward = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// P32/#5: ApplyMinRiskRewardDefault fills the schema default only
// when the raw config never set the value.
func TestP32ApplyMinRiskRewardDefault(t *testing.T) {
	mk := func(rr float64) *StrategyConfig {
		cfg := &StrategyConfig{StrategyType: "ai_trading"}
		cfg.RiskControl.MinRiskRewardRatio = rr
		return cfg
	}

	cfg := mk(0)
	if !ApplyMinRiskRewardDefault(`{"ai_config":{"risk_control":{}}}`, cfg) {
		t.Fatal("absent RR should report defaulting")
	}
	if cfg.RiskControl.MinRiskRewardRatio != DefaultMinRiskRewardRatio {
		t.Errorf("absent RR defaulted to %v, want %v", cfg.RiskControl.MinRiskRewardRatio, DefaultMinRiskRewardRatio)
	}

	cfg = mk(0)
	if ApplyMinRiskRewardDefault(`{"ai_config":{"risk_control":{"min_risk_reward_ratio":0}}}`, cfg) {
		t.Error("explicit 0 must NOT be defaulted")
	}
	if cfg.RiskControl.MinRiskRewardRatio != 0 {
		t.Errorf("explicit 0 changed to %v", cfg.RiskControl.MinRiskRewardRatio)
	}

	cfg = mk(2.5)
	if ApplyMinRiskRewardDefault(`{"ai_config":{"risk_control":{"min_risk_reward_ratio":2.5}}}`, cfg) {
		t.Error("present RR must NOT be defaulted")
	}
	if cfg.RiskControl.MinRiskRewardRatio != 2.5 {
		t.Errorf("present RR changed to %v", cfg.RiskControl.MinRiskRewardRatio)
	}
}

// P32/#5 (runtime side): Strategy.ParseConfig on a stored config
// whose raw JSON lacks the value yields the default; the engine
// therefore never sees a silent 0 from an old/imported row. An
// explicit 0 in the stored JSON survives.
func TestP32ParseConfigDefaultsAbsentRR(t *testing.T) {
	absent := &Strategy{ID: "s-absent", Config: `{"strategy_type":"ai_trading","language":"en","ai_config":{"risk_control":{"max_positions":2}}}`}
	cfg, err := absent.ParseConfig()
	if err != nil {
		t.Fatalf("ParseConfig absent: %v", err)
	}
	if cfg.RiskControl.MinRiskRewardRatio != DefaultMinRiskRewardRatio {
		t.Errorf("absent RR must parse as the default %.1f, got %v", DefaultMinRiskRewardRatio, cfg.RiskControl.MinRiskRewardRatio)
	}

	explicitZero := &Strategy{ID: "s-zero", Config: `{"strategy_type":"ai_trading","language":"en","ai_config":{"risk_control":{"min_risk_reward_ratio":0}}}`}
	cfg, err = explicitZero.ParseConfig()
	if err != nil {
		t.Fatalf("ParseConfig zero: %v", err)
	}
	if cfg.RiskControl.MinRiskRewardRatio != 0 {
		t.Errorf("explicit RR 0 must parse as 0, got %v", cfg.RiskControl.MinRiskRewardRatio)
	}
}

// P32/#22: grid configs are clamped to sane bounds by ClampLimits —
// the same values the live path and the backtest simulator consume.
func TestP32ClampGridConfig(t *testing.T) {
	g := &GridStrategyConfig{
		Symbol:             "BTCUSDT",
		Leverage:           500,
		GridCount:          1000,
		TotalInvestment:    1, // below the $10 position-size floor
		StopLossPct:        250,
		DailyLossLimitPct:  -5,
		MaxDrawdownPct:     101,
		DirectionBiasRatio: 7,
		ATRMultiplier:      -3,
		UseATRBounds:       true,
		LowerPrice:         100,
		UpperPrice:         50, // inverted
	}
	ClampGridConfig(g)
	if g.Leverage != 20 {
		t.Errorf("leverage 500 must clamp to 20, got %d", g.Leverage)
	}
	if g.GridCount != 50 {
		t.Errorf("grid count 1000 must clamp to 50, got %d", g.GridCount)
	}
	if g.TotalInvestment < MinPositionSize {
		t.Errorf("total investment must be floored at %v, got %v", MinPositionSize, g.TotalInvestment)
	}
	if g.StopLossPct != 100 || g.DailyLossLimitPct != 0 || g.MaxDrawdownPct != 100 {
		t.Errorf("percentages must clamp into [0,100]: sl=%v daily=%v dd=%v", g.StopLossPct, g.DailyLossLimitPct, g.MaxDrawdownPct)
	}
	if g.DirectionBiasRatio != 1 {
		t.Errorf("direction bias ratio must clamp to [0,1], got %v", g.DirectionBiasRatio)
	}
	if g.ATRMultiplier != 2.0 {
		t.Errorf("negative ATR multiplier with ATR bounds on must become the 2.0 default, got %v", g.ATRMultiplier)
	}
	if g.LowerPrice != 0 || g.UpperPrice != 0 {
		t.Errorf("inverted bounds must reset to auto (0,0), got %v/%v", g.LowerPrice, g.UpperPrice)
	}

	// A sane config passes through untouched.
	ok := &GridStrategyConfig{
		Symbol: "ETHUSDT", Leverage: 5, GridCount: 20, TotalInvestment: 500,
		StopLossPct: 10, DailyLossLimitPct: 20, MaxDrawdownPct: 15,
		DirectionBiasRatio: 0.5, ATRMultiplier: 1.5, UseATRBounds: true,
		LowerPrice: 100, UpperPrice: 200,
	}
	ClampGridConfig(ok)
	if ok.Leverage != 5 || ok.GridCount != 20 || ok.TotalInvestment != 500 ||
		ok.StopLossPct != 10 || ok.ATRMultiplier != 1.5 || ok.LowerPrice != 100 || ok.UpperPrice != 200 {
		t.Errorf("sane grid config must pass through untouched, got %+v", ok)
	}

	// StrategyConfig.ClampLimits routes grid configs through the clamp.
	sc := &StrategyConfig{StrategyType: "grid_trading", GridConfig: &GridStrategyConfig{
		Symbol: "BTCUSDT", Leverage: 999, GridCount: 1, TotalInvestment: 100,
	}}
	sc.ClampLimits()
	if sc.GridConfig.Leverage != 20 || sc.GridConfig.GridCount != 5 {
		t.Errorf("ClampLimits must clamp grid configs, got lev=%d count=%d", sc.GridConfig.Leverage, sc.GridConfig.GridCount)
	}
}
