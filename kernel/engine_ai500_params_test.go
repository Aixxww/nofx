package kernel

import (
	"testing"

	"nofx/provider/localdata"
	"nofx/store"
)

func f64p(v float64) *float64 { return &v }

// Default config (no P30 fields) must map to the zero SelectionParams,
// which is the global default behavior.
func TestAI500SelectionParamsDefault(t *testing.T) {
	params := ai500SelectionParams(store.CoinSourceConfig{SourceType: "ai500", UseAI500: true})
	if !params.IsDefault() {
		t.Fatalf("default config mapped to non-default params: %+v", params)
	}
}

// Custom weights: set fields override the P28 defaults component-wise;
// unset fields keep the defaults.
func TestAI500SelectionParamsWeights(t *testing.T) {
	cs := store.CoinSourceConfig{
		SourceType: "ai500",
		AI500Weights: &store.AI500ScoreWeights{
			Liquidity:   f64p(0.5),
			Momentum24h: f64p(0),
		},
	}
	params := ai500SelectionParams(cs)
	if params.Weights == nil {
		t.Fatal("weights not translated")
	}
	w := *params.Weights
	if w.Liquidity != 0.5 || w.Momentum24h != 0 {
		t.Fatalf("explicit weights lost: %+v", w)
	}
	if w.Momentum1h != localdata.DefaultScoreWeights.Momentum1h ||
		w.OIDelta1h != localdata.DefaultScoreWeights.OIDelta1h ||
		w.Volatility != localdata.DefaultScoreWeights.Volatility {
		t.Fatalf("unset components must keep P28 defaults: %+v", w)
	}
	if params.IsDefault() {
		t.Fatal("custom weights must not read as default params")
	}
}

// Direction / patterns / tiered pass through untouched.
func TestAI500SelectionParamsPassthrough(t *testing.T) {
	cs := store.CoinSourceConfig{
		SourceType:             "ai500",
		AI500Direction:         localdata.DirectionLongShortSplit,
		AI500Patterns:          []string{localdata.PatternStrongBreakout},
		AI500ExcludeOverheated: true,
		AI500Tiered:            true,
	}
	params := ai500SelectionParams(cs)
	if params.Direction != localdata.DirectionLongShortSplit ||
		len(params.IncludePatterns) != 1 || params.IncludePatterns[0] != localdata.PatternStrongBreakout ||
		!params.ExcludeOverheated || !params.Tiered {
		t.Fatalf("passthrough broken: %+v", params)
	}
}

// The store-side include-pattern allowlist (duplicated because store
// cannot import localdata) must stay in sync with localdata's list.
func TestAI500PatternListsInSync(t *testing.T) {
	cfg := &store.StrategyConfig{}
	cfg.CoinSource.AI500Patterns = append([]string{}, localdata.IncludePatterns...)
	cfg.NormalizeProductSchema()
	if len(cfg.CoinSource.AI500Patterns) != len(localdata.IncludePatterns) {
		t.Fatalf("store dropped localdata include patterns: %v -> %v",
			localdata.IncludePatterns, cfg.CoinSource.AI500Patterns)
	}
	// And the overheated tag must NOT survive as an include pattern.
	cfg.CoinSource.AI500Patterns = []string{localdata.PatternOverheated}
	cfg.NormalizeProductSchema()
	if len(cfg.CoinSource.AI500Patterns) != 0 {
		t.Fatalf("overheated must not be an include pattern, got %v", cfg.CoinSource.AI500Patterns)
	}
}
