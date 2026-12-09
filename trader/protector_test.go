package trader

import (
	"testing"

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
