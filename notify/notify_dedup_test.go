package notify

import (
	"strconv"
	"sync"
	"testing"
	"time"
)

type captureSink struct {
	mu  sync.Mutex
	evs []Event
}

func (c *captureSink) Notify(ev Event) {
	c.mu.Lock()
	c.evs = append(c.evs, ev)
	c.mu.Unlock()
}

func (c *captureSink) n() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.evs)
}

func TestEmitDedupCooldownAndFallbackKey(t *testing.T) {
	d := NewDispatcher(16)
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	d.SetClock(func() time.Time { mu.Lock(); defer mu.Unlock(); return now })
	advance := func(x time.Duration) { mu.Lock(); now = now.Add(x); mu.Unlock() }
	sink := &captureSink{}
	d.Register(sink)
	defer d.Shutdown(time.Second)

	ev := SystemAlert("localdata", SeverityCritical, "refresh failed", "err")
	if !d.EmitDedup("", 0, ev) { // fallback key + default cooldown
		t.Fatal("first emit must pass")
	}
	advance(DefaultAlertCooldown - time.Second)
	if d.EmitDedup("", 0, ev) {
		t.Fatal("repeat inside default cooldown must be suppressed")
	}
	if !d.EmitDedup("other", 0, ev) {
		t.Fatal("distinct key must pass")
	}
	advance(2 * time.Second)
	if !d.EmitDedup("", 0, ev) {
		t.Fatal("must pass after cooldown")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && sink.n() < 3 {
		time.Sleep(5 * time.Millisecond)
	}
	if sink.n() != 3 || d.Suppressed() != 1 {
		t.Fatalf("delivered=%d suppressed=%d, want 3/1", sink.n(), d.Suppressed())
	}
	sink.mu.Lock()
	gotKey := sink.evs[0].DedupKey
	sink.mu.Unlock()
	if gotKey != "system_alert|localdata|refresh failed" {
		t.Fatalf("unexpected fallback dedup key %q", gotKey)
	}
}

func TestEmitDedupBoundedAndClosed(t *testing.T) {
	d := NewDispatcher(4096)
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	d.SetClock(func() time.Time { return now })
	for i := 0; i < 2000; i++ {
		now = now.Add(time.Millisecond)
		d.EmitDedup("k"+strconv.Itoa(i), DefaultAlertCooldown, SystemAlert("t", "", "x", ""))
	}
	if n := d.DedupSize(); n > maxDedupEntries+1 {
		t.Fatalf("dedup map must stay bounded, got %d", n)
	}
	d.Shutdown(time.Second)
	if d.EmitDedup("after-close", 0, SystemAlert("t", "", "x", "")) {
		t.Fatal("EmitDedup after Shutdown must return false")
	}
	var nilD *Dispatcher
	if nilD.EmitDedup("k", 0, Event{}) {
		t.Fatal("nil dispatcher must return false")
	}
}
