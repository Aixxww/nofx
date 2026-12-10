package trader

import (
	"testing"
	"time"

	"nofx/store"
)

// P45 / P1-2 stagnation guard: pure-evaluator coverage. Geometry:
// long entry 100, planned stop 98 (dist 2, so 1R = 2.00 and the
// -0.4R floor sits at 99.2); defaults 90m / peak<0.8 / cur<0.25.

func stagParams() stagnationParams {
	return stagnationParams{Mode: "live", HoldMinutes: 90, PeakMaxR: 0.8, CurMaxR: 0.25, FloorR: -0.4}
}

func TestStagnationFiresAndTightens(t *testing.T) {
	// Held 125m, peaked +0.42R, now +0.10R: the MARSCOIN shape.
	ev := stagnationEval{Side: "long", EntryPrice: 100, MarkPrice: 100.2, PeakPrice: 100.84, StopLoss: 98, HeldFor: 125 * time.Minute}
	dec := evaluateStagnation(ev, stagParams())
	if !dec.Fires || dec.CloseNow {
		t.Fatalf("want tighten-fire, got %+v", dec)
	}
	if dec.FloorStop != 99.2 {
		t.Fatalf("floor stop = %v, want 99.2", dec.FloorStop)
	}
}

func TestStagnationTooYoung(t *testing.T) {
	ev := stagnationEval{Side: "long", EntryPrice: 100, MarkPrice: 100.2, PeakPrice: 100.84, StopLoss: 98, HeldFor: 60 * time.Minute}
	if dec := evaluateStagnation(ev, stagParams()); dec.Fires {
		t.Fatalf("60m < 90m must not fire, got %+v", dec)
	}
}

func TestStagnationPeakTooHighIsProtectorDomain(t *testing.T) {
	// Peak 0.95R: real progress happened; the stagnation guard must
	// not touch it (the P44 protector owns this shape).
	ev := stagnationEval{Side: "long", EntryPrice: 100, MarkPrice: 100.2, PeakPrice: 101.9, StopLoss: 98, HeldFor: 200 * time.Minute}
	if dec := evaluateStagnation(ev, stagParams()); dec.Fires {
		t.Fatalf("peak 0.95R must not fire, got %+v", dec)
	}
}

func TestStagnationStillWorking(t *testing.T) {
	// Current R 0.4 >= 0.25 ceiling: still working, give it room.
	ev := stagnationEval{Side: "long", EntryPrice: 100, MarkPrice: 100.8, PeakPrice: 100.84, StopLoss: 98, HeldFor: 200 * time.Minute}
	if dec := evaluateStagnation(ev, stagParams()); dec.Fires {
		t.Fatalf("cur 0.4R must not fire, got %+v", dec)
	}
}

func TestStagnationAlreadyThroughFloorCloses(t *testing.T) {
	// Mark 99.0 is already below the 99.2 floor: the floor stop
	// cannot be placed, so the decision must be a market close.
	ev := stagnationEval{Side: "long", EntryPrice: 100, MarkPrice: 99.0, PeakPrice: 100.84, StopLoss: 98, HeldFor: 125 * time.Minute}
	dec := evaluateStagnation(ev, stagParams())
	if !dec.Fires || !dec.CloseNow {
		t.Fatalf("want close-now, got %+v", dec)
	}
}

func TestStagnationAlreadyProtected(t *testing.T) {
	// The protector already moved the stop to breakeven (100.1),
	// tighter than the 99.2 floor: no-op (also the one-shot path
	// after this guard itself placed the floor).
	ev := stagnationEval{Side: "long", EntryPrice: 100, MarkPrice: 100.2, PeakPrice: 100.84, StopLoss: 98, ActiveStop: 100.1, HeldFor: 125 * time.Minute}
	if dec := evaluateStagnation(ev, stagParams()); dec.Fires {
		t.Fatalf("already tighter than floor must not fire, got %+v", dec)
	}
}

func TestStagnationShortSide(t *testing.T) {
	// Short entry 100, stop 102 (dist 2), floor at 100 + 0.8 = 100.8.
	ev := stagnationEval{Side: "short", EntryPrice: 100, MarkPrice: 99.8, PeakPrice: 99.16, StopLoss: 102, HeldFor: 100 * time.Minute}
	dec := evaluateStagnation(ev, stagParams())
	if !dec.Fires || dec.CloseNow || dec.FloorStop != 100.8 {
		t.Fatalf("short: want tighten to 100.8, got %+v", dec)
	}
	// Short already through the floor (mark 101.0 > 100.8): close.
	ev.MarkPrice = 101.0
	dec = evaluateStagnation(ev, stagParams())
	if !dec.Fires || !dec.CloseNow {
		t.Fatalf("short through floor: want close-now, got %+v", dec)
	}
}

func TestStagnationConfigDefaultsAndOff(t *testing.T) {
	cfg := &store.StrategyConfig{}
	cfg.RiskControl.StagnationMode = "shadow"
	at := &AutoTrader{config: AutoTraderConfig{StrategyConfig: cfg}}
	p, ok := at.stagnationConfig()
	if !ok || p.HoldMinutes != 90 || p.PeakMaxR != 0.8 || p.CurMaxR != 0.25 || p.FloorR != -0.4 {
		t.Fatalf("defaults not applied: %+v ok=%v", p, ok)
	}
	cfg.RiskControl.StagnationMode = ""
	if _, ok := at.stagnationConfig(); ok {
		t.Fatal("empty mode must disable the guard")
	}
}

func TestStagnationConfigSafetyFloors(t *testing.T) {
	cfg := &store.StrategyConfig{}
	cfg.RiskControl.StagnationMode = "live"
	cfg.RiskControl.StagnationHoldMinutes = 1
	cfg.RiskControl.StagnationPeakMaxR = 0.05
	cfg.RiskControl.StagnationFloorR = -0.01
	at := &AutoTrader{config: AutoTraderConfig{StrategyConfig: cfg}}
	p, ok := at.stagnationConfig()
	if !ok {
		t.Fatal("stagnation should be enabled")
	}
	if p.HoldMinutes != 15 {
		t.Fatalf("HoldMinutes = %d, want safety floor 15", p.HoldMinutes)
	}
	if p.PeakMaxR != 0.2 {
		t.Fatalf("PeakMaxR = %v, want safety floor 0.2", p.PeakMaxR)
	}
	if p.FloorR != -0.15 {
		t.Fatalf("FloorR = %v, want safety floor -0.15", p.FloorR)
	}
}

func TestPositionStalledShadowAndLive(t *testing.T) {
	at := newLifecycleTestTrader(t)
	cfg := &store.StrategyConfig{}
	at.config.StrategyConfig = cfg

	// Create an intent-origin open lifecycle that has been held 120m with
	// peak 100.5 (+0.25R < 0.8R) and current 100.1 (+0.05R < 0.25R).
	lc := &store.PositionLifecycle{
		TraderID: "trader-1", Symbol: "BTCUSDT", Side: "LONG",
		StopLoss: 98, TakeProfit: 106,
	}
	if err := at.store.Lifecycle().CreateIntent(lc); err != nil {
		t.Fatalf("create intent: %v", err)
	}
	entryMs := time.Now().Add(-120 * time.Minute).UnixMilli()
	if err := at.store.Lifecycle().MarkFilled(lc.ID, 1, 100, 1, entryMs, "ord-1"); err != nil {
		t.Fatalf("mark filled: %v", err)
	}
	_ = at.store.Lifecycle().UpdatePeak(lc.ID, 5.0, 0.5, 100.5)

	// 1. Shadow mode MUST produce NO prompt annotation (D-01).
	cfg.RiskControl.StagnationMode = "shadow"
	if at.positionStalled("BTCUSDT", "long", 100, 100.1) {
		t.Fatal("shadow mode must never set Stalled=true on live LLM prompts")
	}

	// 2. Off mode MUST return false.
	cfg.RiskControl.StagnationMode = ""
	if at.positionStalled("BTCUSDT", "long", 100, 100.1) {
		t.Fatal("disabled stagnation must return false")
	}

	// 3. Live mode BEFORE floor stop placed: Stalled=true.
	cfg.RiskControl.StagnationMode = "live"
	if !at.positionStalled("BTCUSDT", "long", 100, 100.1) {
		t.Fatal("live mode stalled position must return true before guard fires")
	}

	// 4. Live mode AFTER floor stop armed (ProtectorStopPrice = 99.2, Stage = 0):
	// annotation is decoupled from ActiveStop so it MUST remain true (D-01).
	if err := at.store.Lifecycle().UpdateProtector(lc.ID, 0, 99.2, 0.25); err != nil {
		t.Fatalf("update protector: %v", err)
	}
	if !at.positionStalled("BTCUSDT", "long", 100, 100.1) {
		t.Fatal("live mode stalled position must remain Stalled=true even after -0.4R floor stop is armed")
	}

	// 5. Once ProtectorStage > 0 (protector took over), Stalled=false.
	if err := at.store.Lifecycle().UpdateProtector(lc.ID, 1, 100.1, 1.1); err != nil {
		t.Fatalf("update protector stage 1: %v", err)
	}
	if at.positionStalled("BTCUSDT", "long", 100, 100.1) {
		t.Fatal("position with ProtectorStage > 0 must not be marked stalled")
	}
}
