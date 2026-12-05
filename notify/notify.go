// Package notify is a tiny fire-and-forget event bus for user-facing
// notifications (P24b). Trading code emits events; sinks (currently the
// Telegram notifier) deliver them asynchronously.
//
// Emit NEVER blocks the caller: events go into a bounded queue drained by a
// single worker goroutine, and an event is dropped (counted, logged) when
// the queue is full. A panicking or slow sink can therefore never stall or
// crash a trade path. This package intentionally imports nothing from the
// rest of the project so any layer may emit without import cycles.
package notify

import (
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// Kind identifies a notification event type.
type Kind string

const (
	KindTradeOpen       Kind = "trade_open"
	KindTradeClose      Kind = "trade_close"
	KindBreakerTripped  Kind = "daily_loss_breaker_tripped"
	KindTraderError     Kind = "trader_error"
)

// Event is one notification-worthy occurrence. Fields are kind-specific;
// unused fields stay zero.
type Event struct {
	Kind       Kind
	UserID     string // account owner — sinks resolve per-user config from it
	TraderID   string
	TraderName string
	At         time.Time

	// Trade open / close.
	Symbol     string
	Side       string // LONG / SHORT
	Action     string // open_long / open_short / close_long / close_short
	Quantity   float64
	Price      float64 // entry price (open) or exit price (close)
	EntryPrice float64 // close only
	Leverage   int
	PnL        float64 // close only: realized P/L (quote currency)
	Fee        float64 // close only
	Reason     string  // close reason, or error context

	// Daily-loss breaker.
	LossPct        float64
	LimitPct       float64
	DayStartEquity float64
	CurrentEquity  float64

	// Trader start/stop errors.
	Err string
}

// Sink delivers events. Implementations must be safe to call from the
// dispatcher worker goroutine and should bound their own latency
// (network calls need timeouts).
type Sink interface {
	Notify(ev Event)
}

// Dispatcher fans events out to registered sinks from one worker goroutine.
type Dispatcher struct {
	mu      sync.RWMutex
	sinks   []Sink
	queue   chan Event
	dropped atomic.Int64
	once    sync.Once
}

// NewDispatcher creates a dispatcher with the given queue capacity.
func NewDispatcher(queueSize int) *Dispatcher {
	if queueSize <= 0 {
		queueSize = 128
	}
	return &Dispatcher{queue: make(chan Event, queueSize)}
}

// Register adds a sink and starts the worker on first use.
func (d *Dispatcher) Register(s Sink) {
	if s == nil {
		return
	}
	d.mu.Lock()
	d.sinks = append(d.sinks, s)
	d.mu.Unlock()
	d.once.Do(func() { go d.run() })
}

func (d *Dispatcher) run() {
	for ev := range d.queue {
		d.mu.RLock()
		sinks := make([]Sink, len(d.sinks))
		copy(sinks, d.sinks)
		d.mu.RUnlock()
		for _, s := range sinks {
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("notify: sink %T panicked on %s event: %v", s, ev.Kind, r)
					}
				}()
				s.Notify(ev)
			}()
		}
	}
}

// Emit queues an event without blocking. It returns false when the event
// was dropped because the queue is full (or no sink is registered yet and
// the worker has not started — events are still queued in that case, so
// this only reports queue-full drops).
func (d *Dispatcher) Emit(ev Event) bool {
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	select {
	case d.queue <- ev:
		return true
	default:
		n := d.dropped.Add(1)
		if n == 1 || n%100 == 0 {
			log.Printf("notify: queue full, dropped %d event(s), latest kind=%s", n, ev.Kind)
		}
		return false
	}
}

// Dropped reports how many events were dropped due to a full queue.
func (d *Dispatcher) Dropped() int64 { return d.dropped.Load() }

// Default is the process-wide dispatcher used by Emit/RegisterSink.
var Default = NewDispatcher(128)

// RegisterSink registers a sink on the default dispatcher.
func RegisterSink(s Sink) { Default.Register(s) }

// Emit queues an event on the default dispatcher. Safe to call from any
// goroutine, including trade paths: it never blocks and never panics.
func Emit(ev Event) bool { return Default.Emit(ev) }
