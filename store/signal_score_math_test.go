package store

import (
	"math"
	"testing"
	"time"
)

func pts(prices ...float64) []PricePoint {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	out := make([]PricePoint, len(prices))
	for i, p := range prices {
		out[i] = PricePoint{T: base.Add(time.Duration(i) * 5 * time.Minute), Price: p}
	}
	return out
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// Long plan: entry 100, SL 90, TP 120. Path 105 → 95 → 121: TP is the
// first hit (at the plan price 120, not the sample 121). Excursions cover
// every consumed sample including the terminal one, so MFE is +21% (the
// 121 print) and MAE −5% (the 95 print).
func TestAdvancePlanLongTPHit(t *testing.T) {
	st := AdvancePlan("long", 100, 90, 120, PlanState{}, pts(105, 95, 121, 130))
	if st.Hit != "tp_hit" {
		t.Fatalf("expected tp_hit, got %q", st.Hit)
	}
	if st.ExitPrice != 120 {
		t.Fatalf("exit must be the plan TP price 120, got %v", st.ExitPrice)
	}
	if !approx(st.MFEPct, 21) || !approx(st.MAEPct, -5) {
		t.Fatalf("excursions wrong: mfe=%v mae=%v", st.MFEPct, st.MAEPct)
	}
	if st.Samples != 3 {
		t.Fatalf("samples after hit must not be consumed: got %d", st.Samples)
	}
	gross, net, ok := FeeNetR("long", 100, 90, st.ExitPrice)
	if !ok || !approx(gross, 2.0) || !approx(net, 2.0-0.001*220/10) {
		t.Fatalf("fee-net R wrong: gross=%v net=%v ok=%v", gross, net, ok)
	}
}

// Short plan: entry 100, SL 110, TP 80. A drop to 79 hits TP at 80.
func TestAdvancePlanShortTPHit(t *testing.T) {
	st := AdvancePlan("short", 100, 110, 80, PlanState{}, pts(102, 79))
	if st.Hit != "tp_hit" || st.ExitPrice != 80 {
		t.Fatalf("short tp: hit=%q exit=%v", st.Hit, st.ExitPrice)
	}
	gross, net, ok := FeeNetR("short", 100, 110, 80)
	if !ok || !approx(gross, 2.0) || !approx(net, 2.0-0.001*180/10) {
		t.Fatalf("short fee-net R wrong: gross=%v net=%v", gross, net)
	}
}

// SL first: exit at the plan SL, gross −1R, fees make it slightly worse.
func TestAdvancePlanSLHit(t *testing.T) {
	st := AdvancePlan("long", 100, 90, 120, PlanState{}, pts(98, 89.5))
	if st.Hit != "sl_hit" || st.ExitPrice != 90 {
		t.Fatalf("sl: hit=%q exit=%v", st.Hit, st.ExitPrice)
	}
	gross, net, ok := FeeNetR("long", 100, 90, 90)
	if !ok || !approx(gross, -1.0) || !approx(net, -1.0-0.001*190/10) {
		t.Fatalf("sl fee-net R wrong: gross=%v net=%v", gross, net)
	}
}

// Incremental advancement in two batches equals one batch (the tracker
// advances rows tick by tick as snapshots land).
func TestAdvancePlanIncremental(t *testing.T) {
	series := pts(105, 95, 121)
	one := AdvancePlan("long", 100, 90, 120, PlanState{}, series)
	two := AdvancePlan("long", 100, 90, 120, PlanState{}, series[:1])
	two = AdvancePlan("long", 100, 90, 120, two, series[1:])
	if one != two {
		t.Fatalf("incremental mismatch:\none=%+v\ntwo=%+v", one, two)
	}
}

// No hit: only excursions and the sample count move.
func TestAdvancePlanNoHit(t *testing.T) {
	st := AdvancePlan("long", 100, 90, 120, PlanState{}, pts(110, 92))
	if st.Hit != "" || !approx(st.MFEPct, 10) || !approx(st.MAEPct, -8) || st.Samples != 2 || st.LastPrice != 92 {
		t.Fatalf("no-hit state wrong: %+v", st)
	}
}

func TestFeeNetRDegenerate(t *testing.T) {
	if _, _, ok := FeeNetR("long", 100, 100, 110); ok {
		t.Fatal("zero risk unit must be rejected")
	}
	if _, _, ok := FeeNetR("long", 0, 90, 110); ok {
		t.Fatal("zero entry must be rejected")
	}
}

// Horizon metrics from a synthetic path: 100 → 90 → 110 → 102.
func TestHorizonMetrics(t *testing.T) {
	fwd, mfe, mae, last, n := HorizonMetrics(100, pts(90, 110, 102))
	if n != 3 || last != 102 || !approx(fwd, 2) || !approx(mfe, 10) || !approx(mae, -10) {
		t.Fatalf("horizon metrics wrong: fwd=%v mfe=%v mae=%v last=%v n=%d", fwd, mfe, mae, last, n)
	}
	if _, _, _, _, n := HorizonMetrics(0, pts(1, 2)); n != 0 {
		t.Fatal("zero entry must yield no samples")
	}
}
