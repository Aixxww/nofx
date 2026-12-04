package store

import (
	"path/filepath"
	"testing"
	"time"
)

// CostStats: averages run over measured records only (total_tokens = 0
// means unmeasured and must not dilute the per-decision average); the
// 7-day window excludes older records; burn rates divide by 7.
func TestDecisionCostStats(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "cost.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	log := func(ts time.Time, in, out, total, latency int64) {
		rec := &DecisionRecord{
			TraderID: "t1", Timestamp: ts, Success: true,
			InputTokens: int(in), OutputTokens: int(out), TotalTokens: int(total),
			AIRequestDurationMs: latency,
		}
		if err := st.Decision().LogDecision(rec); err != nil {
			t.Fatalf("log decision: %v", err)
		}
	}
	// Today: two measured (10k in/2k out, 20k in/4k out) + one unmeasured.
	log(now.Add(-time.Hour), 10000, 2000, 12000, 2000)
	log(now.Add(-2*time.Hour), 20000, 4000, 24000, 4000)
	log(now.Add(-3*time.Hour), 0, 0, 0, 0)
	// 3 days ago: one measured (in the 7d window, not in today).
	log(now.AddDate(0, 0, -3), 5000, 1000, 6000, 3000)
	// 10 days ago: outside both windows.
	log(now.AddDate(0, 0, -10), 99000, 1000, 100000, 9000)
	// Another trader's records must not leak in.
	other := &DecisionRecord{TraderID: "t2", Timestamp: now, TotalTokens: 777777}
	if err := st.Decision().LogDecision(other); err != nil {
		t.Fatalf("log other: %v", err)
	}

	stats, err := st.Decision().CostStats("t1", now)
	if err != nil {
		t.Fatalf("cost stats: %v", err)
	}
	if stats.Today.Decisions != 3 || stats.Today.MeasuredDecisions != 2 {
		t.Fatalf("today counts wrong: %+v", stats.Today)
	}
	if stats.Today.TotalTokens != 36000 || stats.Today.InputTokens != 30000 || stats.Today.OutputTokens != 6000 {
		t.Fatalf("today tokens wrong: %+v", stats.Today)
	}
	if stats.Today.AvgTokensPerDecision != 18000 {
		t.Fatalf("today avg tokens must be over measured only (18000): %v", stats.Today.AvgTokensPerDecision)
	}
	if stats.Today.AvgLatencyMs != 3000 {
		t.Fatalf("today avg latency wrong: %v", stats.Today.AvgLatencyMs)
	}
	if stats.Last7Days.Decisions != 4 || stats.Last7Days.TotalTokens != 42000 {
		t.Fatalf("7d window wrong: %+v", stats.Last7Days)
	}
	if stats.DecisionsPerDay != 4.0/7 || stats.TokensPerDay != 6000 {
		t.Fatalf("burn rates wrong: dpd=%v tpd=%v", stats.DecisionsPerDay, stats.TokensPerDay)
	}
}
