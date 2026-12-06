package tracker

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"nofx/store"
)

func savePath(t *testing.T, st *store.Store, symbol string, base time.Time, prices ...float64) {
	t.Helper()
	batches := map[time.Time][]store.MarketSnapshot{}
	for i, p := range prices {
		at := base.Add(time.Duration(i) * 5 * time.Minute)
		batches[at] = []store.MarketSnapshot{{
			Symbol: symbol, CapturedAt: at, LastPrice: p,
		}}
	}
	for _, rows := range batches {
		if err := st.MarketData().SaveSnapshots(rows); err != nil {
			t.Fatalf("save snapshots: %v", err)
		}
	}
}

// End-to-end: a decision record with one acted candidate (BTC, plan hits
// TP on the snapshot path) and one watch-only candidate (ETH, 1h horizon
// already elapsed) is seeded and finalized by one Tick.
func TestScorerEndToEnd(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "tracker.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Minute)
	t0 := now.Add(-2 * time.Hour)

	// BTC path from t0: 100 → 105 → 95 → 121 (TP=120 hit at the 4th point).
	savePath(t, st, "BTCUSDT", t0, 100, 105, 95, 121)
	// ETH path from t0: 50 → 52 → 55 at +1h, then flat.
	savePath(t, st, "ETHUSDT", t0, 50, 50.5, 51, 51.5, 52, 52, 52, 52, 52, 52, 52, 52, 55)

	rec := &store.DecisionRecord{
		TraderID:       "t1",
		CycleNumber:    7,
		Timestamp:      t0,
		Success:        true,
		CandidateCoins: []string{"BTCUSDT", "ETHUSDT"},
		CandidateSources: map[string][]string{
			"BTCUSDT": {"ai500"},
			"ETHUSDT": {"oi_top", "ai500"},
		},
		Decisions: []store.DecisionAction{
			// Success models an EXECUTED open (P32/#48: only executed
			// opens seed plan rows).
			{Symbol: "BTCUSDT", Action: "open_long", StopLoss: 90, TakeProfit: 120, Success: true},
		},
	}
	if err := st.Decision().LogDecision(rec); err != nil {
		t.Fatalf("log decision: %v", err)
	}

	svc := NewService(st, DefaultConfig)
	svc.klineFallback = nil // snapshots only in tests
	svc.Tick(context.Background())

	rows, err := st.SignalScore().ListTracking(100)
	if err != nil {
		t.Fatalf("list tracking: %v", err)
	}
	// ETH 4h and 24h horizon rows are still tracking; everything else done.
	if len(rows) != 2 {
		t.Fatalf("expected 2 tracking rows (ETH 4h/24h), got %d", len(rows))
	}

	bySource, _, err := st.SignalScore().AggregateScores("t1", t0.Add(-time.Hour))
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	var ai500, oiTop *store.SignalScoreGroup
	for i := range bySource {
		switch bySource[i].Key {
		case "ai500":
			ai500 = &bySource[i]
		case "oi_top":
			oiTop = &bySource[i]
		}
	}
	// BTC plan: primary source ai500, TP hit, fee-net R ≈ 1.978.
	if ai500 == nil || ai500.PlanN != 1 || ai500.PlanWins != 1 {
		t.Fatalf("ai500 plan group wrong: %+v", ai500)
	}
	if ai500.AvgFeeNetR == nil || *ai500.AvgFeeNetR < 1.97 || *ai500.AvgFeeNetR > 1.99 {
		t.Fatalf("ai500 avg fee-net R wrong: %v", ai500.AvgFeeNetR)
	}
	// ETH's primary source is ai500 too (priority over oi_top): its 24h
	// row is not finalized, so no horizon aggregate yet — and oi_top must
	// have no group at all.
	if oiTop != nil {
		t.Fatalf("oi_top must not appear (ai500 outranks it): %+v", oiTop)
	}
	if ai500.HorizonN != 0 {
		t.Fatalf("24h horizon not finalized yet, horizon_n must be 0: %+v", ai500)
	}

	// A second Tick must be a no-op (idempotent seeding, finalized rows
	// untouched).
	svc.Tick(context.Background())
	bySource2, _, _ := st.SignalScore().AggregateScores("t1", t0.Add(-time.Hour))
	if len(bySource2) != len(bySource) {
		t.Fatalf("second tick changed aggregates: %d vs %d groups", len(bySource2), len(bySource))
	}
}

// P30: pattern tags + board side recorded on the decision record are
// copied onto every seeded signal-score row for the candidate, and the
// candidate_meta column round-trips through the decision store.
func TestScorerSeedsPatternMeta(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "tracker-meta.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Minute)
	t0 := now.Add(-30 * time.Minute)
	savePath(t, st, "BTCUSDT", t0, 100, 101)

	rec := &store.DecisionRecord{
		TraderID:       "t-meta",
		CycleNumber:    3,
		Timestamp:      t0,
		Success:        true,
		CandidateCoins: []string{"BTCUSDT"},
		CandidateSources: map[string][]string{
			"BTCUSDT": {"ai500"},
		},
		CandidateMeta: map[string]store.CandidateMeta{
			"BTCUSDT": {Tags: []string{"strong_breakout", "trend_continuation"}, Side: "short"},
		},
	}
	if err := st.Decision().LogDecision(rec); err != nil {
		t.Fatalf("log decision: %v", err)
	}

	// Round-trip: the persisted record carries the meta back out.
	records, err := st.Decision().ListRecordsAfter(0, 10)
	if err != nil || len(records) != 1 {
		t.Fatalf("list records: %v (%d records)", err, len(records))
	}
	meta := records[0].CandidateMeta["BTCUSDT"]
	if meta.Side != "short" || len(meta.Tags) != 2 || meta.Tags[0] != "strong_breakout" {
		t.Fatalf("candidate_meta round-trip broken: %+v", meta)
	}

	svc := NewService(st, DefaultConfig)
	svc.klineFallback = nil
	if err := svc.seedNewRecords(); err != nil {
		t.Fatalf("seed: %v", err)
	}
	rows, err := st.SignalScore().ListTracking(100)
	if err != nil {
		t.Fatalf("list tracking: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("expected 3 horizon rows for the watch-only candidate, got %d", len(rows))
	}
	for _, row := range rows {
		if row.PatternTags != "strong_breakout,trend_continuation" {
			t.Fatalf("row %d pattern_tags = %q", row.ID, row.PatternTags)
		}
		if row.BoardSide != "short" {
			t.Fatalf("row %d board_side = %q, want short", row.ID, row.BoardSide)
		}
	}
}

// A candidate with no snapshot coverage and no kline fallback expires
// immediately as no_data instead of tracking forever.
func TestScorerNoDataExpires(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "tracker2.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer st.Close()

	rec := &store.DecisionRecord{
		TraderID:         "t1",
		Timestamp:        time.Now().UTC().Add(-time.Hour),
		Success:          true,
		CandidateCoins:   []string{"NOPEUSDT"},
		CandidateSources: map[string][]string{"NOPEUSDT": {"static"}},
	}
	if err := st.Decision().LogDecision(rec); err != nil {
		t.Fatalf("log decision: %v", err)
	}
	svc := NewService(st, DefaultConfig)
	svc.klineFallback = nil
	svc.Tick(context.Background())

	rows, err := st.SignalScore().ListTracking(100)
	if err != nil {
		t.Fatalf("list tracking: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("no-data rows must expire at seed time, %d still tracking", len(rows))
	}
}
