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
	// ETH 24h horizon row is still tracking; everything else done.
	if len(rows) != 1 || rows[0].Symbol != "ETHUSDT" || rows[0].HorizonHours != 24 {
		t.Fatalf("expected 1 tracking row (ETH 24h), got %+v", rows)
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
	if len(rows) != 1 || rows[0].HorizonHours != 24 {
		t.Fatalf("expected 1 (24h) horizon row for the watch-only candidate, got %d (%+v)", len(rows), rows)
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

func TestTracker_Single24hRowRoundRobinBatchedAdvanceTPZeroPlanAndShortHorizonSign(t *testing.T) {
	t.Run("single_24h_horizon_row_and_causal_entry", func(t *testing.T) {
		st, err := store.New(filepath.Join(t.TempDir(), "single24.db"))
		if err != nil {
			t.Fatalf("store: %v", err)
		}
		defer st.Close()

		now := time.Now().UTC().Truncate(time.Minute)
		t0 := now.Add(-2 * time.Hour)
		// BTC has a snapshot at t0 (causal); FUTUREUSDT has only a +5m snapshot (lookahead!).
		savePath(t, st, "BTCUSDT", t0, 100, 102)
		if err := st.MarketData().SaveSnapshots([]store.MarketSnapshot{
			{Symbol: "FUTUREUSDT", CapturedAt: t0.Add(5 * time.Minute), LastPrice: 50},
		}); err != nil {
			t.Fatalf("save future snapshot: %v", err)
		}

		rec := &store.DecisionRecord{
			TraderID:         "t-single",
			CycleNumber:      1,
			Timestamp:        t0,
			Success:          true,
			CandidateCoins:   []string{"BTCUSDT", "FUTUREUSDT"},
			CandidateSources: map[string][]string{"BTCUSDT": {"ai500"}, "FUTUREUSDT": {"ai500"}},
		}
		if err := st.Decision().LogDecision(rec); err != nil {
			t.Fatalf("log decision: %v", err)
		}

		svc := NewService(st, DefaultConfig)
		svc.klineFallback = nil
		if err := svc.seedNewRecords(); err != nil {
			t.Fatalf("seed: %v", err)
		}

		var all []*store.SignalScore
		if err := st.GormDB().Order("id ASC").Find(&all).Error; err != nil {
			t.Fatalf("query signal_scores: %v", err)
		}
		var btcRows, futureRows []*store.SignalScore
		for _, r := range all {
			switch r.Symbol {
			case "BTCUSDT":
				btcRows = append(btcRows, r)
			case "FUTUREUSDT":
				futureRows = append(futureRows, r)
			}
		}
		if len(btcRows) != 1 || btcRows[0].Kind != store.SignalScoreKindHorizon || btcRows[0].HorizonHours != 24 {
			t.Fatalf("expected single 24h horizon row for BTCUSDT, got %+v", btcRows)
		}
		if len(futureRows) != 1 || futureRows[0].Status != store.SignalScoreExpired || futureRows[0].Outcome != store.SignalOutcomeNoData {
			t.Fatalf("future-only snapshot must NOT satisfy entryPrice (+15m lookahead blocked), got %+v", futureRows)
		}
	})

	t.Run("round_robin_above_500_and_empty_short_circuit", func(t *testing.T) {
		st, err := store.New(filepath.Join(t.TempDir(), "rr.db"))
		if err != nil {
			t.Fatalf("store: %v", err)
		}
		defer st.Close()

		svc := NewService(st, DefaultConfig)
		svc.klineFallback = nil

		// Empty-queue short-circuit (<1ms, zero errors).
		if err := svc.advanceTracking(); err != nil {
			t.Fatalf("empty advanceTracking: %v", err)
		}

		now := time.Now().UTC().Truncate(time.Minute)
		t0 := now.Add(-30 * time.Minute)
		tSnap := t0.Add(5 * time.Minute)
		if err := st.MarketData().SaveSnapshots([]store.MarketSnapshot{
			{Symbol: "BTCUSDT", CapturedAt: t0, LastPrice: 100},
			{Symbol: "BTCUSDT", CapturedAt: tSnap, LastPrice: 101},
			{Symbol: "ETHUSDT", CapturedAt: t0, LastPrice: 50},
			{Symbol: "ETHUSDT", CapturedAt: tSnap, LastPrice: 51},
		}); err != nil {
			t.Fatalf("save snapshots: %v", err)
		}

		const totalRows = 550
		for i := 0; i < totalRows; i++ {
			sym := "BTCUSDT"
			entry := 100.0
			if i%2 == 1 {
				sym = "ETHUSDT"
				entry = 50.0
			}
			row := &store.SignalScore{
				DecisionRecordID: int64(i + 1),
				TraderID:         "t-rr",
				Symbol:           sym,
				DecisionTime:     t0,
				Kind:             store.SignalScoreKindHorizon,
				HorizonHours:     24,
				PlanEntry:        entry,
				Status:           store.SignalScoreTracking,
				LastAdvanced:     t0,
			}
			if _, err := st.SignalScore().Seed(row); err != nil {
				t.Fatalf("seed row %d: %v", i, err)
			}
		}

		// Tick 1 advances 500 rows to tSnap; 50 remain at t0.
		if err := svc.advanceTracking(); err != nil {
			t.Fatalf("advanceTracking 1: %v", err)
		}
		var atT0, atTSnap int64
		st.GormDB().Model(&store.SignalScore{}).Where("last_advanced_at = ?", t0).Count(&atT0)
		st.GormDB().Model(&store.SignalScore{}).Where("last_advanced_at = ?", tSnap).Count(&atTSnap)
		if atTSnap != 500 || atT0 != 50 {
			t.Fatalf("after 1st batch: atTSnap=%d atT0=%d, want 500 / 50", atTSnap, atT0)
		}

		// Tick 2 picks the 50 least-recently-advanced rows first (round-robin!) and advances them to tSnap.
		if err := svc.advanceTracking(); err != nil {
			t.Fatalf("advanceTracking 2: %v", err)
		}
		st.GormDB().Model(&store.SignalScore{}).Where("last_advanced_at = ?", t0).Count(&atT0)
		st.GormDB().Model(&store.SignalScore{}).Where("last_advanced_at = ?", tSnap).Count(&atTSnap)
		if atTSnap != totalRows || atT0 != 0 {
			t.Fatalf("after 2nd batch: atTSnap=%d atT0=%d, want %d / 0 (no FIFO starvation)", atTSnap, atT0, totalRows)
		}
	})

	t.Run("tp_zero_plan_sl_hit_and_12h_timeout_and_short_horizon_sign", func(t *testing.T) {
		st, err := store.New(filepath.Join(t.TempDir(), "tp0-short.db"))
		if err != nil {
			t.Fatalf("store: %v", err)
		}
		defer st.Close()

		now := time.Now().UTC().Truncate(time.Minute)
		// Case A: TP==0 long hits SL=90 after rallying to 115 (115 must not trigger tp_hit).
		tSL := now.Add(-1 * time.Hour)
		savePath(t, st, "SOLUSDT", tSL, 100, 115, 89)
		recSL := &store.DecisionRecord{
			TraderID:         "t-tp0",
			CycleNumber:      1,
			Timestamp:        tSL,
			Success:          true,
			CandidateCoins:   []string{"SOLUSDT"},
			CandidateSources: map[string][]string{"SOLUSDT": {"p47_h1"}},
			Decisions: []store.DecisionAction{
				{Symbol: "SOLUSDT", Action: "open_long", StopLoss: 90, TakeProfit: 0, Success: true},
			},
		}
		if err := st.Decision().LogDecision(recSL); err != nil {
			t.Fatalf("log recSL: %v", err)
		}

		// Case B: TP==0 long survives 12h without hitting SL=90 -> finalizes at 12h as timeout.
		t12 := now.Add(-13 * time.Hour)
		// Save entry at t12, intermediate peak 112 at t12+5m, and 108 at t12+12h.
		if err := st.MarketData().SaveSnapshots([]store.MarketSnapshot{
			{Symbol: "AVAXUSDT", CapturedAt: t12, LastPrice: 100},
		}); err != nil {
			t.Fatalf("save avax t0: %v", err)
		}
		if err := st.MarketData().SaveSnapshots([]store.MarketSnapshot{
			{Symbol: "AVAXUSDT", CapturedAt: t12.Add(5 * time.Minute), LastPrice: 112},
		}); err != nil {
			t.Fatalf("save avax mid: %v", err)
		}
		if err := st.MarketData().SaveSnapshots([]store.MarketSnapshot{
			{Symbol: "AVAXUSDT", CapturedAt: t12.Add(12 * time.Hour), LastPrice: 108},
		}); err != nil {
			t.Fatalf("save avax 12h: %v", err)
		}
		recTimeout := &store.DecisionRecord{
			TraderID:         "t-tp0",
			CycleNumber:      2,
			Timestamp:        t12,
			Success:          true,
			CandidateCoins:   []string{"AVAXUSDT"},
			CandidateSources: map[string][]string{"AVAXUSDT": {"p47_h1"}},
			Decisions: []store.DecisionAction{
				{Symbol: "AVAXUSDT", Action: "open_long", StopLoss: 90, TakeProfit: 0, Success: true},
			},
		}
		if err := st.Decision().LogDecision(recTimeout); err != nil {
			t.Fatalf("log recTimeout: %v", err)
		}

		// Case C: Short watch-only candidate -> negated return and swapped MFE/MAE.
		t25 := now.Add(-25 * time.Hour)
		if err := st.MarketData().SaveSnapshots([]store.MarketSnapshot{
			{Symbol: "DOGEUSDT", CapturedAt: t25, LastPrice: 100},
		}); err != nil {
			t.Fatalf("save doge t0: %v", err)
		}
		if err := st.MarketData().SaveSnapshots([]store.MarketSnapshot{
			{Symbol: "DOGEUSDT", CapturedAt: t25.Add(1 * time.Hour), LastPrice: 110},
		}); err != nil {
			t.Fatalf("save doge +1h: %v", err)
		}
		if err := st.MarketData().SaveSnapshots([]store.MarketSnapshot{
			{Symbol: "DOGEUSDT", CapturedAt: t25.Add(6 * time.Hour), LastPrice: 80},
		}); err != nil {
			t.Fatalf("save doge +6h: %v", err)
		}
		if err := st.MarketData().SaveSnapshots([]store.MarketSnapshot{
			{Symbol: "DOGEUSDT", CapturedAt: t25.Add(24 * time.Hour), LastPrice: 90},
		}); err != nil {
			t.Fatalf("save doge +24h: %v", err)
		}
		recShort := &store.DecisionRecord{
			TraderID:         "t-tp0",
			CycleNumber:      3,
			Timestamp:        t25,
			Success:          true,
			CandidateCoins:   []string{"DOGEUSDT"},
			CandidateSources: map[string][]string{"DOGEUSDT": {"ai500"}},
			CandidateMeta: map[string]store.CandidateMeta{
				"DOGEUSDT": {Side: "short", Tags: []string{"overhang_short"}},
			},
		}
		if err := st.Decision().LogDecision(recShort); err != nil {
			t.Fatalf("log recShort: %v", err)
		}

		svc := NewService(st, DefaultConfig)
		svc.klineFallback = nil
		svc.Tick(context.Background())

		var rows []*store.SignalScore
		if err := st.GormDB().Order("id ASC").Find(&rows).Error; err != nil {
			t.Fatalf("load scores: %v", err)
		}
		bySym := make(map[string]*store.SignalScore, len(rows))
		for _, r := range rows {
			bySym[r.Symbol] = r
		}

		sol := bySym["SOLUSDT"]
		if sol == nil || sol.Kind != store.SignalScoreKindPlan || sol.HorizonHours != 12 {
			t.Fatalf("SOLUSDT TP==0 must seed 12h plan row, got %+v", sol)
		}
		if sol.Status != store.SignalScoreDone || sol.Outcome != store.SignalOutcomeSLHit || sol.ExitPrice != 90 {
			t.Fatalf("SOLUSDT TP==0 plan must finalize as sl_hit at 90, got %+v", sol)
		}
		if sol.MFEPct < 14.9 || sol.MFEPct > 15.1 || sol.MAEPct > -10.9 || sol.MAEPct < -11.1 {
			t.Fatalf("SOLUSDT excursions wrong: mfe=%v mae=%v", sol.MFEPct, sol.MAEPct)
		}

		avax := bySym["AVAXUSDT"]
		if avax == nil || avax.Kind != store.SignalScoreKindPlan || avax.HorizonHours != 12 {
			t.Fatalf("AVAXUSDT TP==0 must seed 12h plan row, got %+v", avax)
		}
		if avax.Status != store.SignalScoreDone || !avax.Matured || avax.Outcome != store.SignalOutcomeTimeout || avax.ExitPrice != 108 {
			t.Fatalf("AVAXUSDT TP==0 plan must timeout at 12h with exit=108, got %+v", avax)
		}
		if avax.FeeNetR == nil || *avax.FeeNetR <= 0 {
			t.Fatalf("AVAXUSDT positive timeout should yield positive FeeNetR, got %v", avax.FeeNetR)
		}

		doge := bySym["DOGEUSDT"]
		if doge == nil || doge.Kind != store.SignalScoreKindHorizon || doge.HorizonHours != 24 {
			t.Fatalf("DOGEUSDT must seed single 24h horizon row, got %+v", doge)
		}
		if doge.Status != store.SignalScoreDone || !doge.Matured {
			t.Fatalf("DOGEUSDT 24h row must finalize, got %+v", doge)
		}
		if doge.FwdReturnPct < 9.99 || doge.FwdReturnPct > 10.01 {
			t.Fatalf("DOGEUSDT short FwdReturnPct = %v, want +10.0", doge.FwdReturnPct)
		}
		if doge.MFEPct < 19.99 || doge.MFEPct > 20.01 || doge.MAEPct < -10.01 || doge.MAEPct > -9.99 {
			t.Fatalf("DOGEUSDT short MFE/MAE = %v / %v, want +20 / -10", doge.MFEPct, doge.MAEPct)
		}
	})
}
