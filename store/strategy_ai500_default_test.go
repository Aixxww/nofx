package store

import "testing"

// TestAI500DefaultLimitResolution pins the 2026-12-06 default widening
// (AI500-LIVE-EVAL-20261206): an ai500 strategy without an explicit limit
// resolves to DefaultAI500Limit (10) through ClampLimits normalization,
// an explicit limit is left untouched, and the sibling board sources keep
// their own default of 3 (the evaluation only covered ai500).
func TestAI500DefaultLimitResolution(t *testing.T) {
	if DefaultAI500Limit != 10 {
		t.Fatalf("DefaultAI500Limit = %d, want 10", DefaultAI500Limit)
	}

	unset := StrategyConfig{}
	unset.CoinSource.SourceType = "ai500"
	unset.ClampLimits()
	if unset.CoinSource.AI500Limit != DefaultAI500Limit {
		t.Fatalf("ai500 without explicit limit resolved to %d, want %d",
			unset.CoinSource.AI500Limit, DefaultAI500Limit)
	}

	explicit := StrategyConfig{}
	explicit.CoinSource.SourceType = "ai500"
	explicit.CoinSource.AI500Limit = 5
	explicit.ClampLimits()
	if explicit.CoinSource.AI500Limit != 5 {
		t.Fatalf("explicit ai500 limit changed to %d, want 5", explicit.CoinSource.AI500Limit)
	}

	oiTop := StrategyConfig{}
	oiTop.CoinSource.SourceType = "oi_top"
	oiTop.ClampLimits()
	if oiTop.CoinSource.OITopLimit != 3 {
		t.Fatalf("oi_top default changed to %d, want 3 (out of P28 scope)", oiTop.CoinSource.OITopLimit)
	}

	oiLow := StrategyConfig{}
	oiLow.CoinSource.SourceType = "oi_low"
	oiLow.ClampLimits()
	if oiLow.CoinSource.OILowLimit != 3 {
		t.Fatalf("oi_low default changed to %d, want 3 (out of P28 scope)", oiLow.CoinSource.OILowLimit)
	}

	if got := GetDefaultStrategyConfig("en").CoinSource.AI500Limit; got != DefaultAI500Limit {
		t.Fatalf("default strategy template AI500Limit = %d, want %d", got, DefaultAI500Limit)
	}
}
