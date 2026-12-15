package trader

import (
	"sync"
	"testing"
	"time"

	"nofx/notify"
)

type p1t10CaptureSink struct {
	mu       sync.Mutex
	traderID string
	events   []notify.Event
}

func (s *p1t10CaptureSink) Notify(ev notify.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ev.TraderID == s.traderID {
		s.events = append(s.events, ev)
	}
}

func (s *p1t10CaptureSink) snapshot() []notify.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]notify.Event(nil), s.events...)
}

// P1-T10: runtime-risk alerts are KindSystemAlert events routed to the trader
// owner and deduplicated for 15m per trader|category|symbol|side; Safe Mode
// activation is an immediate KindTraderError.
func TestRuntimeRiskAlertsDedupPerSymbolSideAndSafeModeIsImmediate(t *testing.T) {
	traderID := "p1t10-risk-" + time.Now().Format("150405.000000000")
	sink := &p1t10CaptureSink{traderID: traderID}
	notify.RegisterSink(sink)

	at := &AutoTrader{id: traderID, name: "BX", userID: "owner-1"}

	if !at.emitRuntimeRiskAlert(riskAlertEmergencyCloseFail, "ethusdt", "long", "EMERGENCY CLOSE FAILED", "boom") {
		t.Fatal("first runtime-risk alert must be emitted")
	}
	if at.emitRuntimeRiskAlert(riskAlertEmergencyCloseFail, "ETHUSDT", "LONG", "EMERGENCY CLOSE FAILED", "boom again") {
		t.Fatal("same category+symbol|side inside 15m must be suppressed (case-insensitive)")
	}
	if !at.emitRuntimeRiskAlert(riskAlertEmergencyCloseFail, "ETHUSDT", "SHORT", "EMERGENCY CLOSE FAILED", "boom") {
		t.Fatal("other side is a separate dedup key")
	}
	if !at.emitRuntimeRiskAlert(riskAlertNakedAdopted, "ETHUSDT", "LONG", "NAKED", "") {
		t.Fatal("other category is a separate dedup key")
	}
	at.emitSafeModeAlert(3, nil)
	at.emitSafeModeAlert(3, nil) // safe-mode alerts are not deduplicated

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(sink.snapshot()) < 5 {
		time.Sleep(10 * time.Millisecond)
	}
	evs := sink.snapshot()
	if len(evs) != 5 {
		t.Fatalf("expected 5 delivered events, got %d: %+v", len(evs), evs)
	}
	first := evs[0]
	if first.Kind != notify.KindSystemAlert || first.UserID != "owner-1" || first.Symbol != "ETHUSDT" ||
		first.Side != "LONG" || first.Component != "trader-risk" || first.Severity != notify.SeverityCritical ||
		first.TraderName != "BX" {
		t.Fatalf("unexpected runtime-risk event: %+v", first)
	}
	safe := 0
	for _, ev := range evs {
		if ev.Kind == notify.KindTraderError {
			safe++
		}
	}
	if safe != 2 {
		t.Fatalf("expected 2 immediate safe-mode KindTraderError events, got %d", safe)
	}
}
