package trader

import (
	"testing"
	"time"

	"nofx/kernel"
	"nofx/store"
)

func p44Params() protectorParams {
	return protectorParams{
		Mode:         "live",
		TriggerR:     1.0,
		PartialRatio: 0.5,
		BEBufferR:    0.05,
		TrailStartR:  1.2,
		TrailOffsetR: 0.5,
	}
}

func TestProtectorBelowTrigger(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 101, PeakPrice: 101,
		StopLoss: 98, Quantity: 100,
	}, p44Params())
	if dec.Triggered {
		t.Fatalf("0.5R peak must not trigger: %+v", dec)
	}
}

func TestProtectorTriggerPartialAndBE(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 102.1, PeakPrice: 102.1,
		StopLoss: 98, TakeProfit: 104, Quantity: 100,
	}, p44Params())
	if !dec.Triggered || dec.PartialQty != 50 {
		t.Fatalf("expected partial 50 at trigger, got %+v", dec)
	}
	if dec.NewStop != 100.1 || dec.NewStage != 1 {
		t.Fatalf("expected BE stop 100.1 stage 1, got stop=%v stage=%d", dec.NewStop, dec.NewStage)
	}
}

func TestProtectorPartialSkippedBelowMinNotional(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 102.1, PeakPrice: 102.1,
		StopLoss: 98, Quantity: 0.1, // ~$10 total — cannot split
	}, p44Params())
	if !dec.Triggered || dec.PartialQty != 0 || dec.NewStop != 100.1 {
		t.Fatalf("expected breakeven-only trigger, got %+v", dec)
	}
}

func TestProtectorBEOnlyMode(t *testing.T) {
	p := p44Params()
	p.PartialRatio = 0
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 102.1, PeakPrice: 102.1,
		StopLoss: 98, Quantity: 100,
	}, p)
	if !dec.Triggered || dec.PartialQty != 0 || dec.NewStop != 100.1 {
		t.Fatalf("expected BE-only trigger, got %+v", dec)
	}
}

func TestProtectorTrailRatchet(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 102.8, PeakPrice: 103,
		StopLoss: 98, Quantity: 50, Stage: 1, ActiveStop: 100.1,
	}, p44Params())
	// peak 1.5R >= trail start 1.2R: stop = 103 - 0.5*2 = 102.
	if !dec.Triggered || dec.NewStop != 102 || dec.NewStage != 2 {
		t.Fatalf("expected trail stop 102 stage 2, got %+v", dec)
	}
}

func TestProtectorNoChurnBelowTrail(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 102.0, PeakPrice: 102.1,
		StopLoss: 98, Quantity: 50, Stage: 1, ActiveStop: 100.1,
	}, p44Params())
	if dec.Triggered {
		t.Fatalf("stage-1 position below trail start must not churn: %+v", dec)
	}
}

func TestProtectorGapPastTrailStart(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 103.5, PeakPrice: 103.5,
		StopLoss: 98, Quantity: 100,
	}, p44Params())
	// peak 1.75R: partial fires and the stop lands on the trail
	// (103.5 - 1.0 = 102.5), not on bare breakeven.
	if !dec.Triggered || dec.PartialQty != 50 || dec.NewStop != 102.5 || dec.NewStage != 2 {
		t.Fatalf("expected gap-to-trail decision, got %+v", dec)
	}
}

func TestProtectorShort(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "short", EntryPrice: 100, MarkPrice: 97.9, PeakPrice: 97.9,
		StopLoss: 102, Quantity: 100,
	}, p44Params())
	if !dec.Triggered || dec.PartialQty != 50 || dec.NewStop != 99.9 {
		t.Fatalf("expected short partial + BE 99.9, got %+v", dec)
	}
}

func TestProtectorNoPlanNoAction(t *testing.T) {
	dec := evaluateProtector(protectorEval{
		Side: "long", EntryPrice: 100, MarkPrice: 110, PeakPrice: 110,
		StopLoss: 0, Quantity: 100,
	}, p44Params())
	if dec.Triggered {
		t.Fatalf("no planned stop = no protector action, got %+v", dec)
	}
}

func TestSummarizeSkipsBlockedActions(t *testing.T) {
	record := &store.DecisionRecord{Success: true}
	record.Decisions = []store.DecisionAction{
		{Action: "close_long", Symbol: "ENAUSDT", Blocked: true, Error: "trade throttle"},
	}
	summarizeDecisionExecution(record)
	if !record.Success {
		t.Fatal("a cycle whose only action was gate-blocked must not be marked failed")
	}
	record.Decisions = append(record.Decisions, store.DecisionAction{Action: "open_long", Symbol: "XUSDT", Success: false, Error: "boom"})
	summarizeDecisionExecution(record)
	if record.Success {
		t.Fatal("a real execution failure must still mark the cycle failed")
	}
}

// --- P44 audit-fix regressions (agy audit 2026-12-10, NO-GO fixes) ---

func TestProtectorStalePeakDoesNotArm(t *testing.T) {
	// F-02: peak 1.05R was printed earlier; the price has since
	// faded to -0.25R. Arming now would market-close a partial at a
	// loss and place the breakeven stop above the market (-2021 →
	// emergency close). The protector must wait for a live trigger.
	ev := protectorEval{Side: "long", EntryPrice: 100, MarkPrice: 99.5, PeakPrice: 102.1, StopLoss: 98, TakeProfit: 110, Quantity: 10, Stage: 0}
	dec := evaluateProtector(ev, p44Params())
	if dec.Triggered {
		t.Fatalf("stale peak must not arm, got %+v", dec)
	}
	// And when the price carries the trigger again, it arms.
	ev.MarkPrice = 102.4 // curR 1.2R
	dec = evaluateProtector(ev, p44Params())
	if !dec.Triggered || dec.PartialQty != 5 {
		t.Fatalf("live trigger should arm with partial 5, got %+v", dec)
	}
}

func TestProtectorGapThroughTrailSkipsPlacement(t *testing.T) {
	// F-02 (stage >= 1): peak 2.0R implies a trail stop at 103, but
	// the mark has already gapped to 101 — placing 103 would -2021.
	// The active breakeven stop (100.1) must remain in force.
	ev := protectorEval{Side: "long", EntryPrice: 100, MarkPrice: 101, PeakPrice: 104, StopLoss: 98, TakeProfit: 110, Quantity: 5, Stage: 1, ActiveStop: 100.1}
	dec := evaluateProtector(ev, p44Params())
	if dec.Triggered {
		t.Fatalf("gap-through must skip placement, got %+v", dec)
	}
	// Control: mark above the trailed level → ratchet proceeds.
	ev.MarkPrice = 103.5
	dec = evaluateProtector(ev, p44Params())
	if !dec.Triggered || dec.NewStop != 103 {
		t.Fatalf("ratchet should place 103, got %+v", dec)
	}
}

func TestProtectorConfigSafetyFloors(t *testing.T) {
	// F-09: hostile-but-clampable config values must be floored to
	// safe ones: trigger 0.05 → 0.2, BE buffer 0.5 → trigger-0.05,
	// trail offset 0.01 → 0.1.
	cfg := store.StrategyConfig{}
	cfg.RiskControl.ProtectorMode = "live"
	cfg.RiskControl.ProtectorTriggerR = 0.05
	cfg.RiskControl.ProtectorBEBufferR = 0.5
	cfg.RiskControl.ProtectorTrailOffsetR = 0.01
	at := &AutoTrader{config: AutoTraderConfig{StrategyConfig: &cfg}}
	p, ok := at.protectorConfig()
	if !ok {
		t.Fatal("protector should be enabled")
	}
	if p.TriggerR != 0.2 || p.TrailOffsetR != 0.1 || p.BEBufferR > p.TriggerR-0.05+1e-9 {
		t.Fatalf("floors not applied: %+v", p)
	}
}

func fadeTestLifecycle(t *testing.T, at *AutoTrader, symbol, side string, entry, stop, peak float64) {
	t.Helper()
	lc := &store.PositionLifecycle{TraderID: "trader-1", Symbol: symbol, Side: side, StopLoss: stop, TakeProfit: 1}
	if err := at.store.Lifecycle().CreateIntent(lc); err != nil {
		t.Fatalf("create intent: %v", err)
	}
	if err := at.store.Lifecycle().MarkFilled(lc.ID, 1, entry, 1, 1, "ord-1"); err != nil {
		t.Fatalf("mark filled: %v", err)
	}
	if peak != 0 {
		if err := at.store.GormDB().Model(&store.PositionLifecycle{}).Where("id = ?", lc.ID).Update("peak_price", peak).Error; err != nil {
			t.Fatalf("set peak: %v", err)
		}
	}
}

func TestFadeExemptionShortWithoutPeakStaysThrottled(t *testing.T) {
	// F-06: a fresh underwater short has PeakPrice = 0; the old
	// code fabricated peakR = (100-0)/2 = +50R and exempted it from
	// minute zero. Must stay throttled now.
	at := newLifecycleTestTrader(t)
	fadeTestLifecycle(t, at, "BTCUSDT", "SHORT", 100, 102, 0)
	pos := &kernel.PositionInfo{Symbol: "BTCUSDT", EntryPrice: 100, MarkPrice: 101}
	if at.positionFadedFromPeak("BTCUSDT", "short", pos, 20*time.Minute) {
		t.Fatal("short with no recorded peak must not be fade-exempt")
	}
}

func TestFadeExemptionLongPeakAndHoldFloor(t *testing.T) {
	// Positive control + F-12 hold floor: peak +0.6R faded to
	// +0.05R is exempt at 20m held, but not at 10m (wick guard).
	at := newLifecycleTestTrader(t)
	fadeTestLifecycle(t, at, "ETHUSDT", "LONG", 100, 98, 101.2)
	pos := &kernel.PositionInfo{Symbol: "ETHUSDT", EntryPrice: 100, MarkPrice: 100.1}
	if !at.positionFadedFromPeak("ETHUSDT", "long", pos, 20*time.Minute) {
		t.Fatal("faded winner at 20m should be exempt")
	}
	if at.positionFadedFromPeak("ETHUSDT", "long", pos, 10*time.Minute) {
		t.Fatal("fade exemption must respect the 15m hold floor")
	}
}
