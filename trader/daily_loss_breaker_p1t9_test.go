package trader

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"nofx/store"
)

// P1-T9 / MF-36: the daily-loss breaker arms from the strategy's
// DailyLossLimitPct in EVERY mode (not only multi-route), hot-reloads
// (arm / retune / disarm) mid-run with the strategy config while keeping
// the persisted day-start baseline, and stays unarmed (nil) when neither
// the trader MaxDailyLoss nor DailyLossLimitPct is configured.
func TestDailyLossBreakerArmsAcrossAllModesAndHotReloadsMidRun(t *testing.T) {
	// ── effectiveDailyLossLimit: mode-independent resolution ──────────
	mk := func(pct float64, multiRoute, p47 bool) *store.StrategyConfig {
		c := store.GetDefaultStrategyConfig("en")
		c.RiskControl.DailyLossLimitPct = pct
		c.CoinSource.MultiRouteEnabled = multiRoute
		c.CoinSource.P47H1Enabled = p47
		return &c
	}
	if d := store.GetDefaultStrategyConfig("en"); d.RiskControl.DailyLossLimitPct != 0 {
		t.Fatalf("default strategy must not arm the breaker implicitly: DailyLossLimitPct=%v", d.RiskControl.DailyLossLimitPct)
	}
	limitCases := []struct {
		name      string
		traderMax float64
		cfg       *store.StrategyConfig
		want      float64
	}{
		{"plain AI mode uses strategy pct", 0, mk(4, false, false), 4},
		{"p47 mode uses strategy pct", 0, mk(4, false, true), 4},
		{"multi-route mode uses strategy pct", 0, mk(4, true, false), 4},
		{"trader MaxDailyLoss wins", 2.5, mk(4, true, false), 2.5},
		{"trader MaxDailyLoss alone", 2.5, mk(0, false, false), 2.5},
		{"both zero stays unarmed", 0, mk(0, false, false), 0},
		{"both zero (multi-route) stays unarmed", 0, mk(0, true, false), 0},
		{"nil strategy stays unarmed", 0, nil, 0},
	}
	for _, c := range limitCases {
		if got := effectiveDailyLossLimit(c.traderMax, c.cfg); got != c.want {
			t.Fatalf("%s: effectiveDailyLossLimit = %v, want %v", c.name, got, c.want)
		}
	}

	// ── SetLimitPct: baseline preserved, latch re-evaluated ───────────
	kv := newFakeDailyLossKV()
	b := breakerAt(kv, 5, dayOne)
	b.Evaluate(1000)
	if st := b.Evaluate(960); st.Tripped || st.LossPct != 4 {
		t.Fatalf("4%% loss under a 5%% limit must not trip: %+v", st)
	}
	b.SetLimitPct(3)
	st := b.Status()
	if !st.Tripped || st.LimitPct != 3 || st.DayStartEquity != 1000 {
		t.Fatalf("tightening to 3%% must trip at once and keep the 1000 baseline: %+v", st)
	}
	if !b.BlocksAction("open_long") || b.BlocksAction("close_long") {
		t.Fatalf("tripped breaker must block opens only")
	}
	var persisted dailyLossState
	if err := json.Unmarshal([]byte(kv.data[b.storageKey()]), &persisted); err != nil || !persisted.Tripped || persisted.DayStartEquity != 1000 {
		t.Fatalf("retune trip must be persisted with the baseline: %+v err=%v", persisted, err)
	}
	b.SetLimitPct(6)
	if st := b.Status(); st.Tripped || st.DayStartEquity != 1000 || st.LimitPct != 6 {
		t.Fatalf("loosening to 6%% must release the trip and keep the baseline: %+v", st)
	}
	if st := b.Evaluate(930); !st.Tripped || !st.JustTripped {
		t.Fatalf("7%% loss vs the preserved 1000 baseline must trip the 6%% limit: %+v", st)
	}
	b.SetLimitPct(0)
	if b.Enabled() || b.BlocksAction("open_long") {
		t.Fatalf("SetLimitPct(0) must disable the breaker")
	}
	// A stale (previous-day) state is not re-judged by a retune.
	stale := breakerAt(newFakeDailyLossKV(), 5, dayOne)
	stale.Evaluate(1000)
	stale.Evaluate(960)
	stale.nowFn = func() time.Time { return dayOne.Add(24 * time.Hour) }
	stale.SetLimitPct(1)
	if stale.Status().Tripped {
		t.Fatalf("retune must not trip on a previous UTC day's loss")
	}

	// ── AutoTrader hot reload via the real strategy store ─────────────
	st0, err := store.New(filepath.Join(t.TempDir(), "p1t9.db"))
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { st0.Close() })

	const userID, strategyID = "user-p1t9", "strat-p1t9"
	save := func(pct float64, create bool) {
		t.Helper()
		cfg := store.GetDefaultStrategyConfig("en")
		cfg.CoinSource.MultiRouteEnabled = false // plain mode: used to be ignored
		cfg.RiskControl.DailyLossLimitPct = pct
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		s := &store.Strategy{ID: strategyID, UserID: userID, Name: "p1t9", Config: string(raw), ConfigVisible: true}
		if create {
			err = st0.Strategy().Create(s)
		} else {
			err = st0.Strategy().Update(s)
		}
		if err != nil {
			t.Fatalf("save strategy: %v", err)
		}
	}
	reload := func(at *AutoTrader) {
		t.Helper()
		if err := at.reloadStrategyConfigIfChanged(); err != nil {
			t.Fatalf("reload: %v", err)
		}
	}

	save(0, true)
	at := &AutoTrader{
		id:     "trader-p1t9",
		name:   "P1T9",
		userID: userID,
		store:  st0,
		config: AutoTraderConfig{ID: "trader-p1t9", Name: "P1T9", StrategyID: strategyID},
	}
	reload(at)
	if at.getDailyLossBreaker() != nil {
		t.Fatalf("MaxDailyLoss=0 + DailyLossLimitPct=0 must leave the breaker unarmed (nil)")
	}

	// Strategy edit arms it mid-run, in plain (non-multi-route) mode.
	save(5, false)
	reload(at)
	armed := at.getDailyLossBreaker()
	if armed == nil || armed.LimitPct() != 5 {
		t.Fatalf("DailyLossLimitPct=5 must arm the breaker on reload in plain mode, got %v", armed)
	}
	armed.Evaluate(1000)
	if s := armed.Evaluate(960); s.Tripped {
		t.Fatalf("4%% loss must not trip a 5%% limit: %+v", s)
	}

	// Tightening retunes the SAME breaker (baseline kept) and trips it.
	save(3, false)
	reload(at)
	retuned := at.getDailyLossBreaker()
	if retuned != armed {
		t.Fatalf("a limit change must retune the existing breaker, not replace it")
	}
	if s := retuned.Status(); !s.Tripped || s.LimitPct != 3 || s.DayStartEquity != 1000 {
		t.Fatalf("hot-reloaded 3%% limit must trip on the 4%% loss with the 1000 baseline: %+v", s)
	}

	// An unrelated edit (same limit) leaves the breaker untouched.
	cfgSame := store.GetDefaultStrategyConfig("en")
	cfgSame.RiskControl.DailyLossLimitPct = 3
	cfgSame.RiskControl.MinPositionSize = 15
	rawSame, _ := json.Marshal(cfgSame)
	if err := st0.Strategy().Update(&store.Strategy{ID: strategyID, UserID: userID, Name: "p1t9", Config: string(rawSame), ConfigVisible: true}); err != nil {
		t.Fatalf("update: %v", err)
	}
	reload(at)
	if at.getDailyLossBreaker() != armed || !armed.Status().Tripped {
		t.Fatalf("same-limit reload must keep the breaker and its latch")
	}

	// Clearing the strategy limit disarms (nil).
	save(0, false)
	reload(at)
	if at.getDailyLossBreaker() != nil {
		t.Fatalf("DailyLossLimitPct back to 0 must nil-disarm the breaker")
	}

	// The trader-level MaxDailyLoss takes precedence over the strategy.
	at.configMu.Lock()
	at.config.MaxDailyLoss = 2
	at.configMu.Unlock()
	save(7, false)
	reload(at)
	if b := at.getDailyLossBreaker(); b == nil || b.LimitPct() != 2 {
		t.Fatalf("trader MaxDailyLoss=2 must win over strategy 7%%, got %v", b)
	}
	// The re-armed breaker reloads the persisted same-day state (latch kept).
	if s := at.getDailyLossBreaker().Status(); !s.Tripped || s.DayStartEquity != 1000 {
		t.Fatalf("re-armed breaker must restore the persisted same-day latch/baseline: %+v", s)
	}
}

// "daily_pnl" is now honest: current equity minus the UTC day-start
// equity (breaker baseline when armed, else the first snapshot of the day).
func TestDailyPnLUsesDayStartEquity(t *testing.T) {
	st0, err := store.New(filepath.Join(t.TempDir(), "p1t9-pnl.db"))
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { st0.Close() })
	now := time.Now().UTC()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	at := &AutoTrader{id: "trader-pnl", store: st0}
	if _, ok := at.dayStartEquity(now); ok {
		t.Fatalf("no breaker and no snapshots: dayStartEquity must be unavailable")
	}
	// Yesterday's snapshot is ignored; today's earliest wins.
	for _, s := range []*store.EquitySnapshot{
		{TraderID: "trader-pnl", Timestamp: dayStart.Add(-time.Hour), TotalEquity: 500},
		{TraderID: "trader-pnl", Timestamp: dayStart.Add(time.Second), TotalEquity: 1100},
		{TraderID: "trader-pnl", Timestamp: dayStart.Add(2 * time.Second), TotalEquity: 1050},
	} {
		if err := st0.Equity().Save(s); err != nil {
			t.Fatalf("save snapshot: %v", err)
		}
	}
	if v, ok := at.dayStartEquity(now); !ok || v != 1100 {
		t.Fatalf("dayStartEquity from snapshots = %v,%v want 1100,true", v, ok)
	}
	// An armed breaker's same-day baseline takes precedence.
	b := NewDailyLossBreaker("trader-pnl", 5, nil)
	b.Evaluate(1200)
	at.dailyLossBreaker = b
	if v, ok := at.dayStartEquity(now); !ok || v != 1200 {
		t.Fatalf("dayStartEquity from breaker = %v,%v want 1200,true", v, ok)
	}
}
