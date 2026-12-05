package trader

import (
	"path/filepath"
	"testing"
	"time"

	"nofx/store"
)

// Integration: the breaker persists its baseline + latch through the real
// store (system_config on SQLite), so a replacement breaker instance —
// e.g. after a process restart — resumes with the trip intact.
func TestDailyLossBreakerWithRealStore(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "nofx.db"))
	if err != nil {
		t.Fatalf("store.New failed: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC)

	armed := NewDailyLossBreaker("it-trader", 5, st)
	armed.nowFn = func() time.Time { return now }
	armed.Evaluate(2000)
	if st := armed.Evaluate(1880); !st.Tripped { // -6% vs 2000, limit 5%
		t.Fatalf("expected trip against the real store: %+v", st)
	}

	// The state really landed in system_config.
	raw, err := st.GetSystemConfig("daily_loss_breaker:it-trader")
	if err != nil || raw == "" {
		t.Fatalf("persisted breaker state missing: raw=%q err=%v", raw, err)
	}

	// A fresh instance (restart) restores baseline + latch.
	restarted := NewDailyLossBreaker("it-trader", 5, st)
	restarted.nowFn = func() time.Time { return now.Add(time.Hour) }
	status := restarted.Status()
	if !status.Tripped || status.DayStartEquity != 2000 {
		t.Fatalf("restarted status = %+v, want tripped with baseline 2000", status)
	}
	if !restarted.BlocksAction("open_short") || restarted.BlocksAction("close_short") {
		t.Fatal("restarted breaker must block opens only")
	}

	// A disabled breaker against the same store writes nothing.
	disabled := NewDailyLossBreaker("it-trader-off", 0, st)
	disabled.Evaluate(100)
	if raw, _ := st.GetSystemConfig("daily_loss_breaker:it-trader-off"); raw != "" {
		t.Fatalf("disabled breaker must not persist state, got %q", raw)
	}
}
