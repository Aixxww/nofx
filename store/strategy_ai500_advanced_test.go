package store

import "testing"

// P30 normalization: unknown direction degrades to default, unknown or
// duplicate pattern tags drop, overheated is not a valid include tag,
// negative weights clamp to 0, valid values survive untouched.
func TestNormalizeAI500Advanced(t *testing.T) {
	neg := -1.5
	pos := 0.42
	cfg := &StrategyConfig{}
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.AI500Direction = "sideways"
	cfg.CoinSource.AI500Patterns = []string{"strong_breakout", "bogus_tag", "overheated", "strong_breakout", "squeeze_setup"}
	cfg.CoinSource.AI500Weights = &AI500ScoreWeights{Liquidity: &neg, Momentum24h: &pos}
	cfg.NormalizeProductSchema()

	if cfg.CoinSource.AI500Direction != "" {
		t.Fatalf("direction = %q, want \"\" (degraded)", cfg.CoinSource.AI500Direction)
	}
	want := []string{"strong_breakout", "squeeze_setup"}
	if len(cfg.CoinSource.AI500Patterns) != len(want) {
		t.Fatalf("patterns = %v, want %v", cfg.CoinSource.AI500Patterns, want)
	}
	for i := range want {
		if cfg.CoinSource.AI500Patterns[i] != want[i] {
			t.Fatalf("patterns = %v, want %v", cfg.CoinSource.AI500Patterns, want)
		}
	}
	if *cfg.CoinSource.AI500Weights.Liquidity != 0 {
		t.Fatalf("negative weight not clamped: %v", *cfg.CoinSource.AI500Weights.Liquidity)
	}
	if *cfg.CoinSource.AI500Weights.Momentum24h != 0.42 {
		t.Fatalf("valid weight mangled: %v", *cfg.CoinSource.AI500Weights.Momentum24h)
	}
}

// A strategy JSON without any P30 fields normalizes to a config whose
// ai500 advanced fields are all zero — byte-identical behavior.
func TestNormalizeAI500AdvancedAbsent(t *testing.T) {
	cfg := &StrategyConfig{}
	cfg.CoinSource.SourceType = "ai500"
	cfg.NormalizeProductSchema()
	cs := cfg.CoinSource
	if cs.AI500Weights != nil || cs.AI500Direction != "" || len(cs.AI500Patterns) != 0 ||
		cs.AI500ExcludeOverheated || cs.AI500Tiered {
		t.Fatalf("absent advanced fields became non-zero: %+v", cs)
	}
}

// Valid direction values survive normalization.
func TestNormalizeAI500AdvancedDirections(t *testing.T) {
	for _, dir := range []string{"both", "long_only", "long_short_split"} {
		cfg := &StrategyConfig{}
		cfg.CoinSource.SourceType = "ai500"
		cfg.CoinSource.AI500Direction = dir
		cfg.NormalizeProductSchema()
		if cfg.CoinSource.AI500Direction != dir {
			t.Fatalf("direction %q became %q", dir, cfg.CoinSource.AI500Direction)
		}
	}
}
