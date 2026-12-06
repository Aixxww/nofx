package backtest

import (
	"path/filepath"
	"strings"
	"testing"

	"nofx/kernel"
	"nofx/market"
)

// P32 regression tests for the backtest findings: #2 (cache key must
// identify provider/model + prompt + strategy config) and #14
// (ai_cache_path confinement), plus the #73 grid restore guard.

func p32Ctx() *kernel.Context {
	return &kernel.Context{
		CurrentTime: "2025-11-11 00:15:00 UTC",
		Account: kernel.AccountInfo{
			TotalEquity: 10000, AvailableBalance: 10000,
		},
		CandidateCoins: []kernel.CandidateCoin{{Symbol: "BTCUSDT", Sources: []string{"backtest"}}},
		MarketDataMap:  map[string]*market.Data{"BTCUSDT": {Symbol: "BTCUSDT", CurrentPrice: 100000}},
		RuntimeMinutes: 15,
		CallCount:      1,
	}
}

// #2: identical market state under two different run identities must
// produce different cache keys — otherwise a shared cache silently
// replays one model's decisions for another.
func TestP32CacheKeyIncludesIdentity(t *testing.T) {
	kA, err := computeCacheKey(p32Ctx(), "baseline", 1762849799999, "identity-a")
	if err != nil {
		t.Fatal(err)
	}
	kA2, err := computeCacheKey(p32Ctx(), "baseline", 1762849799999, "identity-a")
	if err != nil {
		t.Fatal(err)
	}
	kB, err := computeCacheKey(p32Ctx(), "baseline", 1762849799999, "identity-b")
	if err != nil {
		t.Fatal(err)
	}
	if kA != kA2 {
		t.Error("same identity produced different keys")
	}
	if kA == kB {
		t.Error("different identities produced the same cache key")
	}
}

// #2: the runner identity changes with the model and with the prompt
// material, and is stable for identical configs.
func TestP32CacheIdentityFingerprint(t *testing.T) {
	mkRunner := func(mut func(*BacktestConfig)) *Runner {
		cfg := BacktestConfig{RunID: "p32", PromptVariant: "baseline"}
		cfg.AICfg.Provider = "openai"
		cfg.AICfg.Model = "model-a"
		if mut != nil {
			mut(&cfg)
		}
		return &Runner{cfg: cfg}
	}
	base := mkRunner(nil).cacheIdentity()
	if base == "" {
		t.Fatal("empty identity")
	}
	if got := mkRunner(nil).cacheIdentity(); got != base {
		t.Error("identical configs produced different identities")
	}
	if got := mkRunner(func(c *BacktestConfig) { c.AICfg.Model = "model-b" }).cacheIdentity(); got == base {
		t.Error("model change did not change the cache identity")
	}
	if got := mkRunner(func(c *BacktestConfig) { c.AICfg.Provider = "deepseek" }).cacheIdentity(); got == base {
		t.Error("provider change did not change the cache identity")
	}
	if got := mkRunner(func(c *BacktestConfig) { c.CustomPrompt = "be bolder" }).cacheIdentity(); got == base {
		t.Error("custom prompt change did not change the cache identity")
	}
}

// #14: ai_cache_path is confined to the backtest data directory.
func TestP32ResolveAICachePathConfinement(t *testing.T) {
	if got, err := resolveAICachePath(""); err != nil || got != "" {
		t.Fatalf("empty path = %q, %v; want \"\", nil", got, err)
	}
	for _, bad := range []string{"/etc/passwd", "../escape.json", "a/../../escape.json", "/tmp/x.json"} {
		if _, err := resolveAICachePath(bad); err == nil {
			t.Errorf("path %q accepted, want rejection", bad)
		}
	}
	got, err := resolveAICachePath("shared/cache.json")
	if err != nil {
		t.Fatalf("relative path rejected: %v", err)
	}
	root, err := filepath.Abs(backtestsRootDir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, root+string(filepath.Separator)) {
		t.Errorf("resolved path %q is not under backtest root %q", got, root)
	}
}

// #73: a snapshot level marked "holding" with a zero-quantity lot
// restores as armed (it holds nothing) and bar processing afterwards
// must not dereference a nil lot.
func TestP32GridRestoreHoldingWithoutLot(t *testing.T) {
	sim := NewGridSim(gridTestCfg(), 10000, 0, 0)
	if err := sim.Initialize(100, 0); err != nil {
		t.Fatal(err)
	}
	snap := sim.Snapshot()
	if len(snap.Levels) == 0 {
		t.Fatal("snapshot has no levels")
	}
	snap.Levels[0].State = "holding"
	snap.Levels[0].LotQty = 0

	restored := NewGridSim(gridTestCfg(), 10000, 0, 0)
	if err := restored.Restore(snap); err != nil {
		t.Fatal(err)
	}
	if restored.levels[0].State != "armed" || restored.levels[0].Lot != nil {
		t.Fatalf("level 0 restored as state=%q lot=%v, want armed/nil", restored.levels[0].State, restored.levels[0].Lot)
	}
	// Drive bars across the grid (fills and exits on other levels);
	// the inconsistent level must never panic the sim.
	for i, px := range []float64{100, 90, 100, 110, 100, 90} {
		restored.ProcessBar(gridBar(px, px, px, px, i), gridBar(px, px, px, px, i).CloseTime)
	}
}
