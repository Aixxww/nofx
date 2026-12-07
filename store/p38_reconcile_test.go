package store

import "testing"

// P38: finalized horizon rows of one signal must obey the
// max/min-over-window invariant — a longer horizon's MFE can only
// widen, its MAE can only deepen. Production rows violated it
// (independently advanced horizons fed by different sample sources).

func TestP38ReconcileHorizonExtremes(t *testing.T) {
	h1 := &SignalScore{ID: 1, Kind: SignalScoreKindHorizon, HorizonHours: 1, Status: SignalScoreDone, MFEPct: 0.272, MAEPct: -0.05}
	h4 := &SignalScore{ID: 2, Kind: SignalScoreKindHorizon, HorizonHours: 4, Status: SignalScoreDone, MFEPct: 0.253, MAEPct: -0.03}
	h24 := &SignalScore{ID: 3, Kind: SignalScoreKindHorizon, HorizonHours: 24, Status: SignalScoreDone, MFEPct: 0.31, MAEPct: -0.02}
	tracking := &SignalScore{ID: 4, Kind: SignalScoreKindHorizon, HorizonHours: 48, Status: SignalScoreTracking, MFEPct: 0.01, MAEPct: -0.01}

	changed := ReconcileHorizonExtremes([]*SignalScore{h24, tracking, h4, h1})

	if h1.MFEPct != 0.272 || h1.MAEPct != -0.05 {
		t.Fatalf("shortest horizon must stay untouched, got MFE %v MAE %v", h1.MFEPct, h1.MAEPct)
	}
	if h4.MFEPct != 0.272 {
		t.Fatalf("h4 MFE must inherit h1's wider excursion 0.272, got %v", h4.MFEPct)
	}
	if h4.MAEPct != -0.05 {
		t.Fatalf("h4 MAE must inherit h1's deeper excursion -0.05, got %v", h4.MAEPct)
	}
	if h24.MFEPct != 0.31 {
		t.Fatalf("h24 already has the widest MFE and must keep it, got %v", h24.MFEPct)
	}
	if h24.MAEPct != -0.05 {
		t.Fatalf("h24 MAE must inherit the running minimum -0.05, got %v", h24.MAEPct)
	}
	if tracking.MFEPct != 0.01 || tracking.MAEPct != -0.01 {
		t.Fatalf("in-progress rows must not be reconciled, got MFE %v MAE %v", tracking.MFEPct, tracking.MAEPct)
	}
	if len(changed) != 2 {
		t.Fatalf("expected exactly h4 and h24 to change, got %d rows", len(changed))
	}
}

func TestP38ReconcileHorizonExtremesNoopWhenMonotonic(t *testing.T) {
	rows := []*SignalScore{
		{ID: 1, HorizonHours: 1, Status: SignalScoreDone, MFEPct: 0.1, MAEPct: -0.1},
		{ID: 2, HorizonHours: 4, Status: SignalScoreDone, MFEPct: 0.2, MAEPct: -0.2},
	}
	if changed := ReconcileHorizonExtremes(rows); len(changed) != 0 {
		t.Fatalf("already-monotonic rows must not change, got %d", len(changed))
	}
}
