package backtest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"nofx/kernel"
	"nofx/market"
)

type cachedDecision struct {
	Key           string               `json:"key"`
	PromptVariant string               `json:"prompt_variant"`
	Timestamp     int64                `json:"ts"`
	Decision      *kernel.FullDecision `json:"decision"`
}

// resolveAICachePath confines a client-supplied ai_cache_path to the
// backtest data directory (P32/#14): relative paths are resolved
// under backtests/, absolute paths and ".." escapes are rejected.
// Returns the absolute path to use. An empty input resolves to ""
// (caller falls back to the per-run default).
func resolveAICachePath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if filepath.IsAbs(p) {
		return "", fmt.Errorf("ai_cache_path must be a path relative to the backtest data directory, got absolute path %q", p)
	}
	root, err := filepath.Abs(backtestsRootDir)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(filepath.Join(root, p))
	if err != nil {
		return "", err
	}
	if abs != root && !strings.HasPrefix(abs, root+string(filepath.Separator)) {
		return "", fmt.Errorf("ai_cache_path %q escapes the backtest data directory", p)
	}
	return abs, nil
}

// AICache persists AI decisions for repeated backtesting or replay.
type AICache struct {
	mu      sync.RWMutex
	path    string
	Entries map[string]cachedDecision `json:"entries"`
}

func LoadAICache(path string) (*AICache, error) {
	if path == "" {
		return nil, fmt.Errorf("ai cache path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	cache := &AICache{
		path:    path,
		Entries: make(map[string]cachedDecision),
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cache, nil
		}
		return nil, err
	}
	if len(data) == 0 {
		return cache, nil
	}
	if err := json.Unmarshal(data, cache); err != nil {
		return nil, err
	}
	if cache.Entries == nil {
		cache.Entries = make(map[string]cachedDecision)
	}
	return cache, nil
}

func (c *AICache) Path() string {
	if c == nil {
		return ""
	}
	return c.path
}

func (c *AICache) Get(key string) (*kernel.FullDecision, bool) {
	if c == nil || key == "" {
		return nil, false
	}
	c.mu.RLock()
	entry, ok := c.Entries[key]
	c.mu.RUnlock()
	if !ok || entry.Decision == nil {
		return nil, false
	}
	return cloneDecision(entry.Decision), true
}

func (c *AICache) Put(key string, variant string, ts int64, decision *kernel.FullDecision) error {
	if c == nil || key == "" || decision == nil {
		return nil
	}
	entry := cachedDecision{
		Key:           key,
		PromptVariant: variant,
		Timestamp:     ts,
		Decision:      cloneDecision(decision),
	}
	c.mu.Lock()
	c.Entries[key] = entry
	c.mu.Unlock()
	return c.save()
}

func (c *AICache) save() error {
	if c == nil || c.path == "" {
		return nil
	}
	c.mu.RLock()
	data, err := json.MarshalIndent(c, "", "  ")
	c.mu.RUnlock()
	if err != nil {
		return err
	}
	return writeFileAtomic(c.path, data, 0o644)
}

func cloneDecision(src *kernel.FullDecision) *kernel.FullDecision {
	if src == nil {
		return nil
	}
	data, err := json.Marshal(src)
	if err != nil {
		return nil
	}
	var dst kernel.FullDecision
	if err := json.Unmarshal(data, &dst); err != nil {
		return nil
	}
	return &dst
}

// keyPositions returns the positions as they enter the cache key.
// PositionInfo.UpdateTime is the WALL-CLOCK moment the simulated
// account last touched the position — process-local noise, not
// replay state. Including it (the pre-P27 behavior) made every key
// after the first fill unrepeatable, so CacheAI/ReplayOnly could
// never hit the cache across runs while a position was open. It is
// zeroed here; every other field is genuine account/market state.
func keyPositions(in []kernel.PositionInfo) []kernel.PositionInfo {
	if in == nil {
		return nil
	}
	out := make([]kernel.PositionInfo, len(in))
	for i, p := range in {
		p.UpdateTime = 0
		out[i] = p
	}
	return out
}

// cacheIdentity fingerprints everything that determines what the
// model would answer for a given market state but is NOT part of the
// market-state payload: the provider/model, the prompt material
// (template + custom prompt + override flag) and the effective
// strategy config (P32/#2). The pre-P32 key hashed only market state,
// so two runs differing only in model or prompt collided on a shared
// cache and silently replayed each other's decisions — a "model
// comparison" compared a run with itself. Credentials are never
// included; the strategy config enters only as marshaled JSON fed
// into the hash.
func (r *Runner) cacheIdentity() string {
	h := sha256.New()
	fmt.Fprintf(h, "provider=%s\nmodel=%s\n", r.cfg.AICfg.Provider, r.cfg.AICfg.Model)
	fmt.Fprintf(h, "template=%q\ncustom=%q\noverride=%v\n", r.cfg.PromptTemplate, r.cfg.CustomPrompt, r.cfg.OverrideBasePrompt)
	if sc := r.cfg.ToStrategyConfig(); sc != nil {
		if raw, err := json.Marshal(sc); err == nil {
			h.Write(raw)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func computeCacheKey(ctx *kernel.Context, variant string, ts int64, identity string) (string, error) {
	if ctx == nil {
		return "", fmt.Errorf("context is nil")
	}
	payload := struct {
		Variant        string                 `json:"variant"`
		Identity       string                 `json:"identity"`
		Timestamp      int64                  `json:"ts"`
		CurrentTime    string                 `json:"current_time"`
		Account        kernel.AccountInfo     `json:"account"`
		Positions      []kernel.PositionInfo  `json:"positions"`
		CandidateCoins []kernel.CandidateCoin `json:"candidate_coins"`
		MarketData     map[string]market.Data `json:"market"`
		MarginUsedPct  float64                `json:"margin_used_pct"`
		Runtime        int                    `json:"runtime_minutes"`
		CallCount      int                    `json:"call_count"`
	}{
		Variant:        variant,
		Identity:       identity,
		Timestamp:      ts,
		CurrentTime:    ctx.CurrentTime,
		Account:        ctx.Account,
		Positions:      keyPositions(ctx.Positions),
		CandidateCoins: ctx.CandidateCoins,
		MarginUsedPct:  ctx.Account.MarginUsedPct,
		Runtime:        ctx.RuntimeMinutes,
		CallCount:      ctx.CallCount,
		MarketData:     make(map[string]market.Data, len(ctx.MarketDataMap)),
	}

	for symbol, data := range ctx.MarketDataMap {
		if data == nil {
			continue
		}
		payload.MarketData[symbol] = *data
	}

	bytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(bytes)
	return hex.EncodeToString(sum[:]), nil
}
