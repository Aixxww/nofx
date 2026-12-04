package store

import (
	"path/filepath"
	"testing"
	"time"
)

func newScoreTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := New(filepath.Join(t.TempDir(), "scores.db"))
	if err != nil {
		t.Fatalf("New store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func donePlanRow(recID int64, symbol, source string, netR float64) *SignalScore {
	return &SignalScore{
		DecisionRecordID: recID, TraderID: "t1", Symbol: symbol, Source: source,
		DecisionTime: time.Now().Add(-time.Hour), Kind: SignalScoreKindPlan,
		HorizonHours: 24, Status: SignalScoreDone, Outcome: SignalOutcomeTPHit,
		FeeNetR: &netR,
	}
}

func TestScoreSeedIdempotent(t *testing.T) {
	st := newScoreTestStore(t)
	row := donePlanRow(1, "BTCUSDT", "ai500", 1.5)
	row.Status = SignalScoreTracking
	created, err := st.SignalScore().Seed(row)
	if err != nil || !created {
		t.Fatalf("first seed: created=%v err=%v", created, err)
	}
	dup := donePlanRow(1, "BTCUSDT", "ai500", 1.5)
	dup.Status = SignalScoreTracking
	created, err = st.SignalScore().Seed(dup)
	if err != nil || created {
		t.Fatalf("duplicate seed must be a no-op: created=%v err=%v", created, err)
	}
	// A different horizon for the same record+symbol is a different row.
	h := donePlanRow(1, "BTCUSDT", "ai500", 0)
	h.Kind = SignalScoreKindHorizon
	h.HorizonHours = 4
	if created, err := st.SignalScore().Seed(h); err != nil || !created {
		t.Fatalf("horizon seed: created=%v err=%v", created, err)
	}
}

func TestScoreAggregation(t *testing.T) {
	st := newScoreTestStore(t)
	now := time.Now()
	seed := func(r *SignalScore) {
		r.DecisionTime = now.Add(-2 * time.Hour)
		if _, err := st.SignalScore().Seed(r); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	// ai500: two plans, one win (+1.978) one loss (−1.019) → win rate 50%,
	// avg fee-net R ≈ 0.4795.
	seed(donePlanRow(1, "BTCUSDT", "ai500", 1.978))
	seed(donePlanRow(2, "ETHUSDT", "ai500", -1.019))
	// static: no plan rows, one finalized 24h horizon row.
	h := &SignalScore{
		DecisionRecordID: 3, TraderID: "t1", Symbol: "SOLUSDT", Source: "static",
		Kind: SignalScoreKindHorizon, HorizonHours: 24, Status: SignalScoreDone,
		Outcome: SignalOutcomeDone, FwdReturnPct: 3.5, MFEPct: 6, MAEPct: -2,
	}
	seed(h)
	// A tracking row must not pollute the aggregates.
	tr := donePlanRow(4, "BTCUSDT", "ai500", 99)
	tr.Status = SignalScoreTracking
	seed(tr)

	bySource, bySymbol, err := st.SignalScore().AggregateScores("t1", now.Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	var ai500, static *SignalScoreGroup
	for i := range bySource {
		switch bySource[i].Key {
		case "ai500":
			ai500 = &bySource[i]
		case "static":
			static = &bySource[i]
		}
	}
	if ai500 == nil || ai500.PlanN != 2 || ai500.PlanWins != 1 || ai500.PlanWinRate != 50 {
		t.Fatalf("ai500 group wrong: %+v", ai500)
	}
	if ai500.AvgFeeNetR == nil || *ai500.AvgFeeNetR < 0.47 || *ai500.AvgFeeNetR > 0.49 {
		t.Fatalf("ai500 avg fee-net R wrong: %v", ai500.AvgFeeNetR)
	}
	if static == nil || static.PlanN != 0 || static.AvgFeeNetR != nil {
		t.Fatalf("static group must have no plan aggregate: %+v", static)
	}
	if static.HorizonN != 1 || static.AvgFwdPct == nil || *static.AvgFwdPct != 3.5 {
		t.Fatalf("static horizon aggregate wrong: %+v", static)
	}
	// By symbol: BTCUSDT has exactly one finalized plan.
	found := false
	for _, g := range bySymbol {
		if g.Key == "BTCUSDT" {
			found = true
			if g.PlanN != 1 || g.AvgFeeNetR == nil || *g.AvgFeeNetR != 1.978 {
				t.Fatalf("BTCUSDT group wrong: %+v", g)
			}
		}
	}
	if !found {
		t.Fatal("BTCUSDT group missing")
	}
	if n, err := st.SignalScore().CountTracking("t1"); err != nil || n != 1 {
		t.Fatalf("tracking count: n=%d err=%v", n, err)
	}
}
