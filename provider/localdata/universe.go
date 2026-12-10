package localdata

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

// FlowUniverseMode selects how RefreshFlowOnce determines its symbol universe
// and polling schedule.
type FlowUniverseMode string

const (
	// FlowUniverseModePool is the baseline production mode: Top-50 AI500Pool
	// polled unsharded every 5 minutes.
	FlowUniverseModePool FlowUniverseMode = "pool"
	// FlowUniverseModeShadow (Phase 1) keeps AI500Pool Top-50 unsharded at 5m
	// while collecting (FlowUniverse \ AI500Pool) alongside via K-way sharding.
	FlowUniverseModeShadow FlowUniverseMode = "shadow"
	// FlowUniverseModeDecoupled (Phase 2) collects FlowUniverse solely via
	// K-way sharded official stats + unsharded 5m klines + aggTrade WS.
	FlowUniverseModeDecoupled FlowUniverseMode = "decoupled"
)

// ParseFlowUniverseMode normalizes raw env/config mode strings, defaulting
// empty or unrecognized values safely back to FlowUniverseModePool.
func ParseFlowUniverseMode(raw string) FlowUniverseMode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "pool":
		return FlowUniverseModePool
	case "shadow":
		return FlowUniverseModeShadow
	case "decoupled":
		return FlowUniverseModeDecoupled
	default:
		log.Printf("⚠️ local flow stats: unknown FLOW_UNIVERSE_MODE=%q; falling back to %q", raw, FlowUniverseModePool)
		return FlowUniverseModePool
	}
}

// FlowUniverseSystemConfigKey is the system_config key persisting hysteresis
// membership and tenure across container restarts (§3.2 #5).
const FlowUniverseSystemConfigKey = "localdata.flow_universe_v1"

// SystemConfigStore is the optional key-value persistence surface implemented
// by *store.MarketDataStore for surviving restarts without cold-start churn.
type SystemConfigStore interface {
	GetSystemConfig(key string) (string, error)
	SetSystemConfig(key, value string) error
}

// FlowUniverseConfig parameterizes the liquidity hysteresis state machine.
type FlowUniverseConfig struct {
	EnterQuoteVolume         float64       // default $10,000,000
	ExitQuoteVolume          float64       // default $7,000,000
	ExitDebounceCycles       int           // default 3 consecutive 5m cycles (15m)
	MinTenure                time.Duration // default 6h
	MinSize                  int           // default 80
	MaxSize                  int           // default 220
	MinTopUpQuoteVolume      float64       // default $2,000,000 (bear-market floor top-up)
	AbsentEvictCycles        int           // default 3 consecutive absent cycles (15m)
	ShardCount               int           // default 3 (15m poll w/ limit=15)
	MaxWarmBackfillsPerCycle int           // default 25 symbols/cycle
}

// DefaultFlowUniverseConfig matches FLOW-DECOUPLE-DESIGN.md §3.2 & §7.1.
var DefaultFlowUniverseConfig = FlowUniverseConfig{
	EnterQuoteVolume:         10_000_000,
	ExitQuoteVolume:          7_000_000,
	ExitDebounceCycles:       3,
	MinTenure:                6 * time.Hour,
	MinSize:                  80,
	MaxSize:                  220,
	MinTopUpQuoteVolume:      2_000_000,
	AbsentEvictCycles:        3,
	ShardCount:               3,
	MaxWarmBackfillsPerCycle: 25,
}

func normalizeFlowUniverseConfig(cfg FlowUniverseConfig) FlowUniverseConfig {
	def := DefaultFlowUniverseConfig
	if cfg.EnterQuoteVolume <= 0 {
		cfg.EnterQuoteVolume = def.EnterQuoteVolume
	}
	if cfg.ExitQuoteVolume <= 0 {
		cfg.ExitQuoteVolume = def.ExitQuoteVolume
	}
	if cfg.ExitQuoteVolume > cfg.EnterQuoteVolume {
		cfg.ExitQuoteVolume = cfg.EnterQuoteVolume
	}
	if cfg.ExitDebounceCycles <= 0 {
		cfg.ExitDebounceCycles = def.ExitDebounceCycles
	}
	if cfg.MinTenure < 0 {
		cfg.MinTenure = 0
	}
	if cfg.MinSize <= 0 {
		cfg.MinSize = def.MinSize
	}
	if cfg.MaxSize <= 0 {
		cfg.MaxSize = def.MaxSize
	}
	if cfg.MaxSize < cfg.MinSize {
		cfg.MaxSize = cfg.MinSize
	}
	if cfg.MinTopUpQuoteVolume <= 0 {
		cfg.MinTopUpQuoteVolume = def.MinTopUpQuoteVolume
	}
	if cfg.AbsentEvictCycles <= 0 {
		cfg.AbsentEvictCycles = def.AbsentEvictCycles
	}
	if cfg.ShardCount <= 0 {
		cfg.ShardCount = def.ShardCount
	}
	if cfg.MaxWarmBackfillsPerCycle <= 0 {
		cfg.MaxWarmBackfillsPerCycle = def.MaxWarmBackfillsPerCycle
	}
	return cfg
}

// FlowMemberState tracks one symbol's continuous membership, debounce counters,
// and warm-backfill status in FlowUniverse.
type FlowMemberState struct {
	EnteredAt            time.Time `json:"entered_at"`
	BelowExitStreak      int       `json:"below_exit_streak"`
	AbsentStreak         int       `json:"absent_streak,omitempty"`
	NeedsWarmBackfill    bool      `json:"needs_warm_backfill,omitempty"`
	WarmBackfillAttempts int       `json:"warm_backfill_attempts,omitempty"`
	LastFullStatsAt      time.Time `json:"last_full_stats_at,omitempty"`
	LastQuoteVolume      float64   `json:"last_quote_volume,omitempty"`
}

type persistedFlowUniverseState struct {
	Version   int                        `json:"version"`
	Cycle     uint64                     `json:"cycle"`
	UpdatedAt time.Time                  `json:"updated_at"`
	Members   map[string]FlowMemberState `json:"members"`
}

// FlowUniverseUpdate summarizes one cycle's membership transition.
type FlowUniverseUpdate struct {
	Cycle                uint64
	ShardIndex           int
	Active               []string // sorted ascending
	Added                []string // newly admitted vs prior cycle, sorted ascending
	Removed              []string // evicted vs prior cycle, sorted ascending
	WarmBackfillBatch    []string // <= MaxWarmBackfillsPerCycle symbols prioritized by QV desc
	PendingWarmBackfills int      // total active members with NeedsWarmBackfill=true
}

// ShardForSymbol assigns symbol deterministically to a shard in [0, shardCount)
// using 32-bit FNV-1a so adding or removing symbols never shifts peers' shards.
func ShardForSymbol(symbol string, shardCount int) int {
	if shardCount <= 1 {
		return 0
	}
	norm := strings.ToUpper(strings.TrimSpace(symbol))
	h := fnv.New32a()
	_, _ = h.Write([]byte(norm))
	return int(h.Sum32() % uint32(shardCount))
}

// FlowUniverseManager maintains the hysteresis-stabilized liquidity universe.
type FlowUniverseManager struct {
	mu        sync.Mutex
	cfg       FlowUniverseConfig
	cycle     uint64
	updatedAt time.Time
	members   map[string]*FlowMemberState
}

// NewFlowUniverseManager creates a manager with normalized defaults.
// Pass MinTenure explicitly; 0 is honored when ZeroTenureAllowed, so callers
// constructing from DefaultFlowUniverseConfig get 6h automatically.
func NewFlowUniverseManager(cfg FlowUniverseConfig) *FlowUniverseManager {
	norm := normalizeFlowUniverseConfig(cfg)
	if cfg.MinTenure == 0 && cfg.EnterQuoteVolume == 0 && cfg.ExitQuoteVolume == 0 && cfg.MaxSize == 0 {
		norm.MinTenure = DefaultFlowUniverseConfig.MinTenure
	}
	return &FlowUniverseManager{
		cfg:     norm,
		members: make(map[string]*FlowMemberState),
	}
}

// Config returns the normalized universe configuration.
func (m *FlowUniverseManager) Config() FlowUniverseConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

// LoadFromStore restores persisted membership state from system_config.
// Missing keys are treated as a clean cold start (no error).
func (m *FlowUniverseManager) LoadFromStore(st SystemConfigStore) (bool, error) {
	if st == nil {
		return false, nil
	}
	raw, err := st.GetSystemConfig(FlowUniverseSystemConfigKey)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(raw) == "" {
		return false, nil
	}
	if err := m.UnmarshalState([]byte(raw)); err != nil {
		return false, err
	}
	return true, nil
}

// SaveToStore serializes current membership and cycle state to system_config.
func (m *FlowUniverseManager) SaveToStore(st SystemConfigStore) error {
	if st == nil {
		return nil
	}
	data, err := m.MarshalState()
	if err != nil {
		return err
	}
	return st.SetSystemConfig(FlowUniverseSystemConfigKey, string(data))
}

// MarshalState serializes the manager's persisted state as compact JSON.
func (m *FlowUniverseManager) MarshalState() ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	payload := persistedFlowUniverseState{
		Version:   1,
		Cycle:     m.cycle,
		UpdatedAt: m.updatedAt,
		Members:   make(map[string]FlowMemberState, len(m.members)),
	}
	for sym, st := range m.members {
		payload.Members[sym] = *st
	}
	return json.Marshal(payload)
}

// UnmarshalState loads previously serialized state into the manager.
func (m *FlowUniverseManager) UnmarshalState(data []byte) error {
	var payload persistedFlowUniverseState
	if err := json.Unmarshal(data, &payload); err != nil {
		return fmt.Errorf("decode flow universe state: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cycle = payload.Cycle
	m.updatedAt = payload.UpdatedAt
	m.members = make(map[string]*FlowMemberState, len(payload.Members))
	for sym, st := range payload.Members {
		norm := strings.ToUpper(strings.TrimSpace(sym))
		if norm == "" {
			continue
		}
		cp := st
		m.members[norm] = &cp
	}
	return nil
}

// Update advances the hysteresis universe by one 5-minute snapshot batch:
//  1. Incumbents absent (or LastPrice <= 0) for >= AbsentEvictCycles (3) are evicted.
//  2. Incumbents with QuoteVolume < ExitQuoteVolume ($7M) increment BelowExitStreak
//     (resetting to 0 whenever QuoteVolume >= $7M) and evict only when
//     BelowExitStreak >= 3 AND tenure >= MinTenure (6h).
//  3. Non-members with LastPrice > 0 and QuoteVolume >= EnterQuoteVolume ($10M)
//     enter immediately with NeedsWarmBackfill=true.
//  4. Hard bounds [MinSize=80, MaxSize=220] top up from highest-QV tradable
//     symbols (>= $2M) or evict excess lowest-QV symbols (tie-break:
//     lexicographically greatest symbol evicted first).
//  5. Selects up to MaxWarmBackfillsPerCycle (25) symbols needing warm backfill,
//     prioritized by current QuoteVolume descending.
func (m *FlowUniverseManager) Update(batch []SymbolSnapshot, now time.Time) FlowUniverseUpdate {
	now = now.UTC()
	m.mu.Lock()
	defer m.mu.Unlock()

	prev := make(map[string]bool, len(m.members))
	for sym := range m.members {
		prev[sym] = true
	}

	tradable := make(map[string]SymbolSnapshot, len(batch))
	for _, snap := range batch {
		sym := strings.ToUpper(strings.TrimSpace(snap.Symbol))
		if sym == "" || snap.LastPrice <= 0 {
			continue
		}
		snap.Symbol = sym
		tradable[sym] = snap
	}

	// 1 & 2. Evaluate incumbent retention / hysteresis exit.
	for sym, st := range m.members {
		snap, ok := tradable[sym]
		if !ok {
			st.AbsentStreak++
			st.LastQuoteVolume = 0
			if st.AbsentStreak >= m.cfg.AbsentEvictCycles {
				delete(m.members, sym)
			}
			continue
		}
		st.AbsentStreak = 0
		st.LastQuoteVolume = snap.QuoteVolume
		if snap.QuoteVolume < m.cfg.ExitQuoteVolume {
			st.BelowExitStreak++
		} else {
			st.BelowExitStreak = 0
		}
		if snap.QuoteVolume < m.cfg.ExitQuoteVolume &&
			st.BelowExitStreak >= m.cfg.ExitDebounceCycles &&
			now.Sub(st.EnteredAt) >= m.cfg.MinTenure {
			delete(m.members, sym)
		}
	}

	// 3. Admit new entrants meeting EnterQuoteVolume ($10M).
	for sym, snap := range tradable {
		if _, exists := m.members[sym]; exists {
			continue
		}
		if snap.QuoteVolume >= m.cfg.EnterQuoteVolume {
			m.members[sym] = &FlowMemberState{
				EnteredAt:         now,
				BelowExitStreak:   0,
				NeedsWarmBackfill: true,
				LastQuoteVolume:   snap.QuoteVolume,
			}
		}
	}

	// 4a. Enforce hard floor (MinSize = 80) from highest-QV tradable non-members >= $2M.
	if len(m.members) < m.cfg.MinSize {
		var candidates []SymbolSnapshot
		for sym, snap := range tradable {
			if _, exists := m.members[sym]; exists {
				continue
			}
			if snap.QuoteVolume >= m.cfg.MinTopUpQuoteVolume {
				candidates = append(candidates, snap)
			}
		}
		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].QuoteVolume != candidates[j].QuoteVolume {
				return candidates[i].QuoteVolume > candidates[j].QuoteVolume
			}
			return candidates[i].Symbol < candidates[j].Symbol
		})
		for _, snap := range candidates {
			if len(m.members) >= m.cfg.MinSize {
				break
			}
			m.members[snap.Symbol] = &FlowMemberState{
				EnteredAt:         now,
				BelowExitStreak:   0,
				NeedsWarmBackfill: true,
				LastQuoteVolume:   snap.QuoteVolume,
			}
		}
	}

	// 4b. Enforce hard ceiling (MaxSize = 220): evict lowest current QV ascending,
	// breaking ties by lexicographically greatest Symbol first.
	if len(m.members) > m.cfg.MaxSize {
		allSyms := make([]string, 0, len(m.members))
		for sym := range m.members {
			allSyms = append(allSyms, sym)
		}
		sort.Slice(allSyms, func(i, j int) bool {
			qvi := m.members[allSyms[i]].LastQuoteVolume
			qvj := m.members[allSyms[j]].LastQuoteVolume
			if qvi != qvj {
				return qvi < qvj
			}
			return allSyms[i] > allSyms[j]
		})
		excess := len(m.members) - m.cfg.MaxSize
		for i := 0; i < excess; i++ {
			delete(m.members, allSyms[i])
		}
	}

	// 5. Build deterministic output + prioritized warm-backfill batch.
	active := make([]string, 0, len(m.members))
	var added []string
	var warmCandidates []string
	for sym, st := range m.members {
		active = append(active, sym)
		if !prev[sym] {
			added = append(added, sym)
		}
		if st.NeedsWarmBackfill {
			warmCandidates = append(warmCandidates, sym)
		}
	}
	sort.Strings(active)
	sort.Strings(added)

	var removed []string
	for sym := range prev {
		if _, stillIn := m.members[sym]; !stillIn {
			removed = append(removed, sym)
		}
	}
	sort.Strings(removed)

	sort.Slice(warmCandidates, func(i, j int) bool {
		qvi := m.members[warmCandidates[i]].LastQuoteVolume
		qvj := m.members[warmCandidates[j]].LastQuoteVolume
		if qvi != qvj {
			return qvi > qvj
		}
		return warmCandidates[i] < warmCandidates[j]
	})
	pendingWarm := len(warmCandidates)
	warmBatch := warmCandidates
	if len(warmBatch) > m.cfg.MaxWarmBackfillsPerCycle {
		warmBatch = warmBatch[:m.cfg.MaxWarmBackfillsPerCycle]
	}
	warmBatchCopy := append([]string(nil), warmBatch...)

	cycleIdx := m.cycle
	shardIdx := int(cycleIdx % uint64(m.cfg.ShardCount))
	m.cycle++
	m.updatedAt = now

	return FlowUniverseUpdate{
		Cycle:                cycleIdx,
		ShardIndex:           shardIdx,
		Active:               active,
		Added:                added,
		Removed:              removed,
		WarmBackfillBatch:    warmBatchCopy,
		PendingWarmBackfills: pendingWarm,
	}
}

// MarkOfficialPolled records a successful official-stats fetch for symbol and
// clears NeedsWarmBackfill when warmCompleted is true.
func (m *FlowUniverseManager) MarkOfficialPolled(symbol string, at time.Time, warmCompleted bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.members[strings.ToUpper(strings.TrimSpace(symbol))]
	if !ok {
		return
	}
	st.LastFullStatsAt = at.UTC()
	if warmCompleted {
		st.NeedsWarmBackfill = false
		st.WarmBackfillAttempts = 0
	}
}

// RecordWarmBackfillFailure increments the retry counter for a failed warm
// backfill (non-429/418 endpoint failure), retiring NeedsWarmBackfill after
// 3 failed cycles so permanently broken contracts never starve the 25/cycle cap.
func (m *FlowUniverseManager) RecordWarmBackfillFailure(symbol string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.members[strings.ToUpper(strings.TrimSpace(symbol))]
	if !ok || !st.NeedsWarmBackfill {
		return
	}
	st.WarmBackfillAttempts++
	if st.WarmBackfillAttempts >= 3 {
		st.NeedsWarmBackfill = false
	}
}

// MemberState returns a copy of one symbol's current state (for tests/telemetry).
func (m *FlowUniverseManager) MemberState(symbol string) (FlowMemberState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.members[strings.ToUpper(strings.TrimSpace(symbol))]
	if !ok {
		return FlowMemberState{}, false
	}
	return *st, true
}

// ActiveCount returns the current number of active members.
func (m *FlowUniverseManager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.members)
}
