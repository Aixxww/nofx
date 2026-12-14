package notify

import (
	"sync/atomic"
	"testing"
	"time"
)

// blockingSink blocks forever on the first event; used to prove Emit never
// waits on sink delivery.
type blockingSink struct{ release chan struct{} }

func (s *blockingSink) Notify(Event) { <-s.release }

type countingSink struct{ n atomic.Int64 }

func (s *countingSink) Notify(Event) { s.n.Add(1) }

type panicSink struct{}

func (panicSink) Notify(Event) { panic("sink exploded") }

// A stuck sink must not stall Emit: the queue fills, further events are
// dropped and counted, and Emit keeps returning immediately.
func TestEmitNeverBlocksOnStuckSink(t *testing.T) {
	d := NewDispatcher(4)
	release := make(chan struct{})
	defer close(release)
	d.Register(&blockingSink{release: release})

	start := time.Now()
	accepted := 0
	for i := 0; i < 50; i++ {
		if d.Emit(Event{Kind: KindTradeOpen, UserID: "u1"}) {
			accepted++
		}
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Emit blocked on a stuck sink: 50 emits took %v", elapsed)
	}
	// 1 event is being processed by the worker, 4 fit the queue.
	if accepted != 5 {
		t.Fatalf("expected 5 accepted events (1 in-flight + 4 queued), got %d", accepted)
	}
	if d.Dropped() != 45 {
		t.Fatalf("expected 45 dropped events, got %d", d.Dropped())
	}
}

// A panicking sink must not kill the worker: later events still deliver.
func TestSinkPanicDoesNotKillWorker(t *testing.T) {
	d := NewDispatcher(8)
	counter := &countingSink{}
	d.Register(panicSink{})
	d.Register(counter)

	for i := 0; i < 3; i++ {
		d.Emit(Event{Kind: KindTradeClose, UserID: "u1"})
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if counter.n.Load() == 3 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("counting sink received %d/3 events after a panicking sink", counter.n.Load())
}

type slowCountingSink struct {
	delay time.Duration
	n     atomic.Int64
}

func (s *slowCountingSink) Notify(Event) {
	time.Sleep(s.delay)
	s.n.Add(1)
}

func TestDispatcherShutdownDrainsQueuedEventsAndRejectsLateEmit(t *testing.T) {
	d := NewDispatcher(16)
	sink := &slowCountingSink{delay: 5 * time.Millisecond}
	d.Register(sink)

	for i := 0; i < 6; i++ {
		if !d.Emit(Event{Kind: KindTradeOpen, UserID: "u1"}) {
			t.Fatalf("expected event %d to be accepted before shutdown", i)
		}
	}

	d.Shutdown(2 * time.Second)
	if got := sink.n.Load(); got != 6 {
		t.Fatalf("expected Shutdown to drain all 6 queued events, got %d", got)
	}

	// Late Emit after Shutdown must return false cleanly and never panic.
	if d.Emit(Event{Kind: KindTradeClose, UserID: "u1"}) {
		t.Fatal("expected Emit after Shutdown to return false")
	}
	// Idempotent second Shutdown call must return immediately.
	d.Shutdown(100 * time.Millisecond)
}

func TestDispatcherShutdownHonorsTimeoutOnStuckSink(t *testing.T) {
	d := NewDispatcher(4)
	release := make(chan struct{})
	defer close(release)
	d.Register(&blockingSink{release: release})
	d.Emit(Event{Kind: KindTraderError, UserID: "u1"})

	start := time.Now()
	d.Shutdown(40 * time.Millisecond)
	if elapsed := time.Since(start); elapsed > 1*time.Second {
		t.Fatalf("Shutdown ignored timeout on stuck sink: took %v", elapsed)
	}
}
