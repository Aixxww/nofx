package kernel

import (
	"math"
	"strings"
	"testing"

	"nofx/market"
)

// P42: execution guards — risk-budget size trim, minimum stop
// distance in ATR, structural stop placement — plus the computed
// primary-timeframe checks they verify against. All guards are
// opt-in; the baseline test proves validation is unchanged when
// they are off.

func p42Checks() *primaryChecks {
	return &primaryChecks{
		Timeframe: "15m",
		ATR14:     2,
		EMA20:     99,
		SwingLow:  95,
		SwingHigh: 110,
		OK:        true,
	}
}

func p42Gates() decisionGateParams {
	return decisionGateParams{
		minPositionSize: 12,
		priceOf:         func(string) (float64, bool) { return 100, true },
		checksOf:        func(string) *primaryChecks { return p42Checks() },
	}
}

func p42Open(action string, size, sl, tp float64) Decision {
	return Decision{
		Symbol:          "SOLUSDT",
		Action:          action,
		Leverage:        5,
		PositionSizeUSD: size,
		StopLoss:        sl,
		TakeProfit:      tp,
		Confidence:      90,
	}
}

func TestP42GuardsOffBaselineUnchanged(t *testing.T) {
	// Tight stop (dist 1) inside structure (swing low 95) at size
	// 500: rejected by nothing when the guards are off.
	d := p42Open("open_long", 500, 99, 130)
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, decisionGateParams{minPositionSize: 12}); err != nil {
		t.Fatalf("guards off: err = %v, want pass", err)
	}
	if d.PositionSizeUSD != 500 {
		t.Fatalf("guards off: size mutated to %v", d.PositionSizeUSD)
	}
}

func TestP42MinStopATRRejectsTightStop(t *testing.T) {
	gates := p42Gates()
	gates.minStopATRMultiple = 1.2 // needs dist ≥ 2.4 with ATR 2
	d := p42Open("open_long", 100, 98, 130) // dist 2
	err := validateDecision(&d, 1000, 10, 10, 3, 3, gates)
	if err == nil || !strings.Contains(err.Error(), "min_stop_atr_multiple") {
		t.Fatalf("tight stop: err = %v, want min_stop_atr_multiple rejection", err)
	}
	d2 := p42Open("open_long", 100, 97, 130) // dist 3 ≥ 2.4
	if err := validateDecision(&d2, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("wide enough stop: err = %v, want pass", err)
	}
}

func TestP42StructuralStopLongAndShort(t *testing.T) {
	gates := p42Gates()
	gates.requireStructuralStop = true
	// Long stop at 96 sits above swing low 95 → inside structure.
	d := p42Open("open_long", 100, 96, 130)
	err := validateDecision(&d, 1000, 10, 10, 3, 3, gates)
	if err == nil || !strings.Contains(err.Error(), "require_structural_stop") {
		t.Fatalf("long stop inside structure: err = %v, want rejection", err)
	}
	// Long stop at 94 is beyond the swing low → pass.
	d2 := p42Open("open_long", 100, 94, 130)
	if err := validateDecision(&d2, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("long stop beyond swing low: err = %v, want pass", err)
	}
	// Short stop at 108 is below swing high 110 → inside structure.
	d3 := p42Open("open_short", 100, 108, 70)
	err = validateDecision(&d3, 1000, 10, 10, 3, 3, gates)
	if err == nil || !strings.Contains(err.Error(), "require_structural_stop") {
		t.Fatalf("short stop inside structure: err = %v, want rejection", err)
	}
	// Short stop at 112 beyond the swing high → pass.
	d4 := p42Open("open_short", 100, 112, 70)
	if err := validateDecision(&d4, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("short stop beyond swing high: err = %v, want pass", err)
	}
}

func TestP42RiskBudgetTrimsSize(t *testing.T) {
	gates := p42Gates()
	gates.maxRiskPerTradePct = 2.5 // budget $25 on 1000 equity
	// Price 100, stop 98 → 2% distance → max notional
	// 25/(0.02 + 0.0015 fee buffer) = 1162.79 (P45/P1-3; pre-P45 1250).
	d := p42Open("open_long", 2000, 98, 130)
	if err := validateDecision(&d, 1000, 10, 10, 5, 5, gates); err != nil {
		t.Fatalf("trim case: err = %v, want pass after trim", err)
	}
	if math.Abs(d.PositionSizeUSD-1162.7907) > 0.01 {
		t.Fatalf("trimmed size = %v, want ~1162.79", d.PositionSizeUSD)
	}
	// A size already within budget is untouched.
	d2 := p42Open("open_long", 1000, 98, 130)
	if err := validateDecision(&d2, 1000, 10, 10, 5, 5, gates); err != nil {
		t.Fatalf("within budget: err = %v", err)
	}
	if d2.PositionSizeUSD != 1000 {
		t.Fatalf("within-budget size mutated to %v", d2.PositionSizeUSD)
	}
}

func TestP42RiskBudgetBelowMinSizeRejects(t *testing.T) {
	gates := p42Gates()
	gates.maxRiskPerTradePct = 2.5 // budget $2.50 on 100 equity
	// Stop distance 50% → max notional 5 < min size 12.
	d := p42Open("open_long", 100, 50, 130)
	err := validateDecision(&d, 100, 10, 10, 5, 5, gates)
	if err == nil || !strings.Contains(err.Error(), "max_risk_per_trade_pct") {
		t.Fatalf("below-min trim: err = %v, want max_risk_per_trade_pct rejection", err)
	}
}

func TestP42GuardsFailClosedWithoutData(t *testing.T) {
	// No price available.
	gates := p42Gates()
	gates.minStopATRMultiple = 1.2
	gates.priceOf = func(string) (float64, bool) { return 0, false }
	d := p42Open("open_long", 100, 97, 130)
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err == nil || !strings.Contains(err.Error(), "fail-closed") {
		t.Fatalf("no price: err = %v, want fail-closed rejection", err)
	}
	// Price present but checks unavailable.
	gates2 := p42Gates()
	gates2.requireStructuralStop = true
	gates2.checksOf = func(string) *primaryChecks { return nil }
	d2 := p42Open("open_long", 100, 94, 130)
	if err := validateDecision(&d2, 1000, 10, 10, 3, 3, gates2); err == nil || !strings.Contains(err.Error(), "fail-closed") {
		t.Fatalf("no checks: err = %v, want fail-closed rejection", err)
	}
}

func TestP42GuardsApplyToSignalManagedOpens(t *testing.T) {
	gates := p42Gates()
	gates.requireStructuralStop = true
	d := p42Open("open_long", 100, 96, 0) // signal-managed: TP must be 0
	err := validateDecisionForMode(&d, 1000, 10, 10, 3, 3, true, gates)
	if err == nil || !strings.Contains(err.Error(), "require_structural_stop") {
		t.Fatalf("signal-managed structural: err = %v, want rejection before the early return", err)
	}
}

func TestP42DroppedDecisionsRecorded(t *testing.T) {
	resp := `<reasoning>test</reasoning><decision>[{"symbol":"SOLUSDT","action":"open_long","leverage":5,"position_size_usd":100,"stop_loss":96,"take_profit":130,"confidence":90,"reasoning":"x"}]</decision>`
	gates := p42Gates()
	gates.requireStructuralStop = true
	fd, err := parseFullDecisionResponse(resp, 1000, 10, 10, 3, 3, gates)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(fd.Decisions) != 0 || len(fd.DroppedDecisions) != 1 {
		t.Fatalf("kept=%d dropped=%d, want 0/1", len(fd.Decisions), len(fd.DroppedDecisions))
	}
	if !strings.Contains(fd.DroppedDecisions[0].Reason, "require_structural_stop") {
		t.Fatalf("drop reason = %q", fd.DroppedDecisions[0].Reason)
	}
}

// --- computed checks -------------------------------------------------

func p42SeriesData() *market.Data {
	klines := make([]market.KlineBar, 0, 31)
	for i := 0; i < 31; i++ {
		price := 100 + float64(i)
		lo, hi := price-1, price+1
		if i == 20 {
			lo = 95 // pivot low: neighbours are 118/119-ish lows
		}
		vol := 100.0
		if i == 29 {
			vol = 200 // last completed bar (index 29; 30 is forming)
		}
		klines = append(klines, market.KlineBar{Open: price, High: hi, Low: lo, Close: price, Volume: vol})
	}
	ema := make([]float64, 31)
	for i := range ema {
		ema[i] = 100 + float64(i)
	}
	return &market.Data{
		Symbol:       "TESTUSDT",
		CurrentPrice: 130,
		TimeframeData: map[string]*market.TimeframeSeriesData{
			"15m": {Timeframe: "15m", Klines: klines, EMA20Values: ema, ATR14: 2},
		},
	}
}

func TestP42ComputePrimaryChecks(t *testing.T) {
	c := computePrimaryChecks(p42SeriesData(), "15m")
	if !c.OK {
		t.Fatalf("checks not OK: %+v", c)
	}
	if c.SwingLow != 95 {
		t.Fatalf("swing low = %v, want 95 (pivot at bar 20)", c.SwingLow)
	}
	// DistATR: (130 − EMA20 last 130) / 2 = 0.
	if c.DistATR != 0 {
		t.Fatalf("dist ATR = %v, want 0", c.DistATR)
	}
	// VolRatio: last completed bar (idx 29) vol 200 over mean 100.
	if c.VolRatio != 2 {
		t.Fatalf("vol ratio = %v, want 2", c.VolRatio)
	}
	if line := formatComputedChecks(c); !strings.Contains(line, "swing_low = 95") || !strings.Contains(line, "volume ratio = 2.00") {
		t.Fatalf("checks line = %q", line)
	}
}

func TestP42ComputePrimaryChecksShortSeries(t *testing.T) {
	d := p42SeriesData()
	d.TimeframeData["15m"].Klines = d.TimeframeData["15m"].Klines[:4]
	if c := computePrimaryChecks(d, "15m"); c.OK {
		t.Fatalf("short series must not be OK: %+v", c)
	}
	if c := computePrimaryChecks(nil, "15m"); c.OK {
		t.Fatal("nil data must not be OK")
	}
	if c := computePrimaryChecks(p42SeriesData(), "4h"); c.OK {
		t.Fatal("missing timeframe must not be OK")
	}
}
