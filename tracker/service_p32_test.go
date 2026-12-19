package tracker

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"nofx/store"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func p32Store(t *testing.T, name string) *store.Store {
	t.Helper()
	st, err := store.New(filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// p32TrackingRows returns the still-tracking score rows of one trader
// (the fixtures arrange entry prices to be available, so any seeded
// row starts out tracking and is visible here).
func p32TrackingRows(t *testing.T, st *store.Store, traderID string) []*store.SignalScore {
	t.Helper()
	rows, err := st.SignalScore().ListTracking(500)
	if err != nil {
		t.Fatalf("list tracking: %v", err)
	}
	out := make([]*store.SignalScore, 0, len(rows))
	for _, r := range rows {
		if r.TraderID == traderID {
			out = append(out, r)
		}
	}
	return out
}

// P32/#48+#93: a failed cycle seeds nothing at all — no plan rows, no
// horizon rows — even when it carries executed-looking actions.
func TestP32FailedRecordSeedsNothing(t *testing.T) {
	st := p32Store(t, "p32-failed.db")
	t0 := time.Now().UTC().Add(-time.Hour)
	savePath(t, st, "BTCUSDT", t0, 100, 101)

	rec := &store.DecisionRecord{
		TraderID:         "t-fail",
		Timestamp:        t0,
		Success:          false, // failed LLM cycle
		CandidateCoins:   []string{"BTCUSDT"},
		CandidateSources: map[string][]string{"BTCUSDT": {"ai500"}},
		Decisions: []store.DecisionAction{
			{Symbol: "BTCUSDT", Action: "open_long", StopLoss: 90, TakeProfit: 120, Success: true},
		},
	}
	if err := st.Decision().LogDecision(rec); err != nil {
		t.Fatalf("log: %v", err)
	}
	svc := NewService(st, DefaultConfig)
	svc.klineFallback = nil
	if err := svc.seedNewRecords(); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if rows := p32TrackingRows(t, st, "t-fail"); len(rows) != 0 {
		t.Fatalf("failed record must seed zero rows, got %d", len(rows))
	}
}

// P32/#48: a breaker-blocked / kernel-rejected open (Success=false)
// seeds watch rows only — never a plan row — while an executed open
// in the same record still seeds its plan.
func TestP32BlockedActionSeedsWatchNotPlan(t *testing.T) {
	st := p32Store(t, "p32-blocked.db")
	t0 := time.Now().UTC().Add(-time.Hour)
	savePath(t, st, "BTCUSDT", t0, 100, 101)
	savePath(t, st, "ETHUSDT", t0, 50, 51)

	rec := &store.DecisionRecord{
		TraderID:         "t-block",
		Timestamp:        t0,
		Success:          true,
		CandidateCoins:   []string{"BTCUSDT", "ETHUSDT"},
		CandidateSources: map[string][]string{"BTCUSDT": {"ai500"}, "ETHUSDT": {"ai500"}},
		Decisions: []store.DecisionAction{
			{Symbol: "BTCUSDT", Action: "open_long", StopLoss: 90, TakeProfit: 120, Success: false, Error: "circuit breaker tripped"},
			{Symbol: "ETHUSDT", Action: "open_long", StopLoss: 45, TakeProfit: 60, Success: true},
		},
	}
	if err := st.Decision().LogDecision(rec); err != nil {
		t.Fatalf("log: %v", err)
	}
	svc := NewService(st, DefaultConfig)
	svc.klineFallback = nil
	if err := svc.seedNewRecords(); err != nil {
		t.Fatalf("seed: %v", err)
	}
	rows := p32TrackingRows(t, st, "t-block")
	var btcPlans, btcWatch, ethPlans int
	for _, r := range rows {
		switch {
		case r.Symbol == "BTCUSDT" && r.Kind == store.SignalScoreKindPlan:
			btcPlans++
		case r.Symbol == "BTCUSDT" && r.Kind == store.SignalScoreKindHorizon:
			btcWatch++
			if r.Action != "" {
				t.Errorf("blocked action must not label a watch row, got action %q", r.Action)
			}
		case r.Symbol == "ETHUSDT" && r.Kind == store.SignalScoreKindPlan:
			ethPlans++
		}
	}
	if btcPlans != 0 {
		t.Errorf("blocked open must not seed a plan row, got %d", btcPlans)
	}
	if btcWatch != 1 {
		t.Errorf("blocked candidate must seed 1 (24h) watch row, got %d", btcWatch)
	}
	if ethPlans != 1 {
		t.Errorf("executed open must seed exactly 1 plan row, got %d", ethPlans)
	}
}

// P32/#7: with snapshot coverage anywhere in the scoring window, an
// empty incremental slice must NOT fire the kline fallback; a symbol
// with no coverage at all uses the fallback (within budget).
func TestP32FallbackOnlyForUncoveredSymbols(t *testing.T) {
	st := p32Store(t, "p32-fallback.db")
	now := time.Now().UTC().Truncate(time.Minute)
	t0 := now.Add(-30 * time.Minute)
	// Covered symbol: one snapshot at t0 (the entry). The advance slice
	// (t0, now] contains no further snapshots (cadence), which used to
	// trigger the fallback on almost every tick.
	savePath(t, st, "BTCUSDT", t0, 100)

	calls := map[string]int{}
	svc := NewService(st, DefaultConfig)
	svc.fallbackBudget = maxKlineFallbackPerTick // Tick normally resets this
	svc.klineFallback = func(symbol string, from, to time.Time) ([]store.PricePoint, error) {
		calls[symbol]++
		return []store.PricePoint{{T: from.Add(15 * time.Minute), Price: 42}}, nil
	}

	// Covered: entry from snapshot, advance over an empty slice.
	if _, ok := svc.entryPrice("BTCUSDT", t0); !ok {
		t.Fatal("covered symbol must resolve an entry price from snapshots")
	}
	pts := svc.pathPoints("BTCUSDT", t0, t0.Add(24*time.Hour), t0.Add(time.Minute), now)
	if len(pts) != 0 {
		t.Fatalf("empty slice must yield no points, got %d", len(pts))
	}
	if calls["BTCUSDT"] != 0 {
		t.Errorf("fallback must not fire for a snapshot-covered symbol, fired %d times", calls["BTCUSDT"])
	}

	// Uncovered: no snapshots at all → fallback serves the path.
	pts = svc.pathPoints("XYZUSDT", t0, t0.Add(24*time.Hour), t0, now)
	if len(pts) != 1 || calls["XYZUSDT"] != 1 {
		t.Errorf("uncovered symbol must use the fallback once, pts=%d calls=%d", len(pts), calls["XYZUSDT"])
	}

	// Budget: exhaust it and the fallback stops firing.
	svc.fallbackBudget = 0
	pts = svc.pathPoints("XYZUSDT", t0, t0.Add(24*time.Hour), t0, now)
	if len(pts) != 0 || calls["XYZUSDT"] != 1 {
		t.Errorf("exhausted budget must suppress the fallback, pts=%d calls=%d", len(pts), calls["XYZUSDT"])
	}
}

// P32/#40: a zero-sample horizon row is NOT expired the moment its
// horizon ends — it gets the finalization grace period; after grace
// it expires.
func TestP32ZeroSampleRowGracePeriod(t *testing.T) {
	st := p32Store(t, "p32-grace.db")
	now := time.Now().UTC()
	svc := NewService(st, DefaultConfig)
	svc.klineFallback = nil

	mkRow := func(trader string, decisionTime time.Time) {
		row := &store.SignalScore{
			DecisionRecordID: 1,
			TraderID:         trader,
			Symbol:           "NOPEUSDT",
			DecisionTime:     decisionTime,
			Kind:             store.SignalScoreKindHorizon,
			HorizonHours:     1,
			PlanEntry:        100,
			Status:           store.SignalScoreTracking,
			LastAdvanced:     decisionTime,
		}
		if _, err := st.SignalScore().Seed(row); err != nil {
			t.Fatalf("seed row: %v", err)
		}
	}

	// Horizon ended 10 minutes ago: inside grace → still tracking.
	mkRow("t-grace-in", now.Add(-70*time.Minute))
	// Horizon ended 2 hours ago: past grace → expired.
	mkRow("t-grace-out", now.Add(-3*time.Hour))

	if err := svc.advanceTracking(); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if rows := p32TrackingRows(t, st, "t-grace-in"); len(rows) != 1 {
		t.Errorf("in-grace zero-sample row must keep tracking, got %d tracking rows", len(rows))
	}
	if rows := p32TrackingRows(t, st, "t-grace-out"); len(rows) != 0 {
		t.Errorf("past-grace zero-sample row must expire (leave tracking), got %d tracking rows", len(rows))
	}
}

// P32/#39: when seeding a record fails, the watermark does NOT
// advance past it; the next pass retries and succeeds once the
// failure clears. A SQLite trigger makes every signal_scores insert
// fail deterministically.
func TestP32SeedFailureHoldsWatermarkAndRetries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p32-retry.db")
	st, err := store.New(path)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer st.Close()

	raw, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	if err != nil {
		t.Fatalf("raw gorm: %v", err)
	}
	if err := raw.Exec(`CREATE TRIGGER fail_seed BEFORE INSERT ON signal_scores BEGIN SELECT RAISE(ABORT, 'seed boom'); END`).Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	t0 := time.Now().UTC().Add(-time.Hour)
	savePath(t, st, "BTCUSDT", t0, 100, 101)
	rec := &store.DecisionRecord{
		TraderID:         "t-retry",
		Timestamp:        t0,
		Success:          true,
		CandidateCoins:   []string{"BTCUSDT"},
		CandidateSources: map[string][]string{"BTCUSDT": {"ai500"}},
	}
	if err := st.Decision().LogDecision(rec); err != nil {
		t.Fatalf("log: %v", err)
	}

	svc := NewService(st, DefaultConfig)
	svc.klineFallback = nil
	if err := svc.seedNewRecords(); err != nil {
		t.Fatalf("seed pass: %v", err)
	}
	if svc.watermark != 0 {
		t.Fatalf("watermark must not advance past a failed record, got %d", svc.watermark)
	}
	if svc.seedAttempts[rec.ID] != 1 {
		t.Fatalf("one failed attempt must be recorded, got %d", svc.seedAttempts[rec.ID])
	}
	if rows := p32TrackingRows(t, st, "t-retry"); len(rows) != 0 {
		t.Fatalf("no rows may exist while seeding fails, got %d", len(rows))
	}

	// Failure clears → retry seeds and the watermark advances.
	if err := raw.Exec(`DROP TRIGGER fail_seed`).Error; err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if err := svc.seedNewRecords(); err != nil {
		t.Fatalf("seed retry: %v", err)
	}
	if svc.watermark != rec.ID {
		t.Fatalf("watermark must advance after a successful retry, got %d want %d", svc.watermark, rec.ID)
	}
	if rows := p32TrackingRows(t, st, "t-retry"); len(rows) != 1 {
		t.Fatalf("retry must seed the 1 (24h) horizon row, got %d", len(rows))
	}

	// Full Tick still works end to end.
	svc.Tick(context.Background())
}

// P32/#36: an executed open whose stop-loss sits on the WRONG side of
// the scorer's entry price (long with SL above entry) must not seed a
// plan — its "stop-out" would otherwise score as +1R. The symbol
// falls back to watch rows.
func TestP32WrongSideStopLossSeedsWatchNotPlan(t *testing.T) {
	st := p32Store(t, "p32-geometry.db")
	t0 := time.Now().UTC().Add(-time.Hour)
	savePath(t, st, "BTCUSDT", t0, 100, 101)

	rec := &store.DecisionRecord{
		TraderID:         "t-geom",
		Timestamp:        t0,
		Success:          true,
		CandidateCoins:   []string{"BTCUSDT"},
		CandidateSources: map[string][]string{"BTCUSDT": {"ai500"}},
		Decisions: []store.DecisionAction{
			{Symbol: "BTCUSDT", Action: "open_long", StopLoss: 110, TakeProfit: 120, Success: true},
		},
	}
	if err := st.Decision().LogDecision(rec); err != nil {
		t.Fatalf("log: %v", err)
	}
	svc := NewService(st, DefaultConfig)
	svc.klineFallback = nil
	if err := svc.seedNewRecords(); err != nil {
		t.Fatalf("seed: %v", err)
	}
	rows := p32TrackingRows(t, st, "t-geom")
	var plans, watch int
	for _, r := range rows {
		switch r.Kind {
		case store.SignalScoreKindPlan:
			plans++
		case store.SignalScoreKindHorizon:
			watch++
		}
	}
	if plans != 0 {
		t.Errorf("wrong-side SL must not seed a plan row, got %d", plans)
	}
	if watch != 1 {
		t.Errorf("invalid-geometry candidate must seed 1 (24h) watch row, got %d", watch)
	}
}

// P32/#41: symbol spelling differences between the decisions and the
// candidate list must not demote a real open — the action keyed "BTC"
// matches the candidate "BTCUSDT" after normalization.
func TestP32SymbolFormMismatchStillSeedsPlan(t *testing.T) {
	st := p32Store(t, "p32-symform.db")
	t0 := time.Now().UTC().Add(-time.Hour)
	savePath(t, st, "BTCUSDT", t0, 100, 101)

	rec := &store.DecisionRecord{
		TraderID:         "t-form",
		Timestamp:        t0,
		Success:          true,
		CandidateCoins:   []string{"BTCUSDT"},
		CandidateSources: map[string][]string{"BTCUSDT": {"ai500"}},
		Decisions: []store.DecisionAction{
			{Symbol: "BTC", Action: "open_long", StopLoss: 90, TakeProfit: 120, Success: true},
		},
	}
	if err := st.Decision().LogDecision(rec); err != nil {
		t.Fatalf("log: %v", err)
	}
	svc := NewService(st, DefaultConfig)
	svc.klineFallback = nil
	if err := svc.seedNewRecords(); err != nil {
		t.Fatalf("seed: %v", err)
	}
	rows := p32TrackingRows(t, st, "t-form")
	var plans int
	for _, r := range rows {
		if r.Kind == store.SignalScoreKindPlan {
			plans++
		}
	}
	if plans != 1 {
		t.Errorf("normalized symbol match must seed exactly 1 plan row, got %d", plans)
	}
}

// P32/#41: an executed open on a symbol absent from CandidateCoins
// still traded — it seeds a plan row rather than vanishing.
func TestP32OpenOutsideCandidatesSeedsPlan(t *testing.T) {
	st := p32Store(t, "p32-outside.db")
	t0 := time.Now().UTC().Add(-time.Hour)
	savePath(t, st, "BTCUSDT", t0, 100, 101)
	savePath(t, st, "ETHUSDT", t0, 50, 51)

	rec := &store.DecisionRecord{
		TraderID:         "t-out",
		Timestamp:        t0,
		Success:          true,
		CandidateCoins:   []string{"ETHUSDT"},
		CandidateSources: map[string][]string{"ETHUSDT": {"ai500"}},
		Decisions: []store.DecisionAction{
			{Symbol: "BTCUSDT", Action: "open_long", StopLoss: 90, TakeProfit: 120, Success: true},
		},
	}
	if err := st.Decision().LogDecision(rec); err != nil {
		t.Fatalf("log: %v", err)
	}
	svc := NewService(st, DefaultConfig)
	svc.klineFallback = nil
	if err := svc.seedNewRecords(); err != nil {
		t.Fatalf("seed: %v", err)
	}
	rows := p32TrackingRows(t, st, "t-out")
	var btcPlans int
	for _, r := range rows {
		if r.Symbol == "BTCUSDT" && r.Kind == store.SignalScoreKindPlan {
			btcPlans++
		}
	}
	if btcPlans != 1 {
		t.Errorf("open outside candidates must seed exactly 1 plan row, got %d", btcPlans)
	}
}
