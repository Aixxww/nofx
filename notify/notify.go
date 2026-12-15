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
	KindTradeOpen      Kind = "trade_open"
	KindTradeClose     Kind = "trade_close"
	KindBreakerTripped Kind = "daily_loss_breaker_tripped"
	KindTraderError    Kind = "trader_error"
	// KindSystemAlert is an operational / runtime-risk alert (P1-T10):
	// Binance 418/429 bans, localdata refresh failures, bucket-shadow
	// coverage decay, naked positions, failed stop-loss placement, etc.
	// UserID == "" means a process-wide alert that sinks fan out to every
	// enabled recipient (single-user deployment = one chat); a non-empty
	// UserID routes it to that user only.
	KindSystemAlert Kind = "system_alert"
)

// Severity levels for KindSystemAlert events.
const (
	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// Default cooldowns for EmitDedup call sites (P1-T10).
const (
	DefaultAlertCooldown = 15 * time.Minute
	BucketAlertCooldown  = 30 * time.Minute
)

// maxDedupEntries bounds the EmitDedup lastSent map; above this the map is
// pruned of expired keys (and, if still too large, of the oldest keys).
const maxDedupEntries = 512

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

	// System alerts (KindSystemAlert).
	Severity  string // SeverityWarning / SeverityCritical
	Component string // e.g. "binancegate", "localdata", "bucket-shadow", "trader"
	Title     string // short human-readable headline
	DedupKey  string // EmitDedup key (informational once emitted)
}

// Sink delivers events. Implementations must be safe to call from the
// dispatcher worker goroutine and should bound their own latency
// (network calls need timeouts).
type Sink interface {
	Notify(ev Event)
}

// Dispatcher fans events out to registered sinks from one worker goroutine.
type Dispatcher struct {
	mu       sync.RWMutex
	sinks    []Sink
	queue    chan Event
	stopCh   chan struct{}
	workerWg sync.WaitGroup
	closed   atomic.Bool
	dropped  atomic.Int64
	once     sync.Once
	stopOnce sync.Once

	// EmitDedup state (P1-T10): last successful emit time per dedup key.
	dedupMu     sync.Mutex
	lastSent    map[string]time.Time
	maxCooldown time.Duration
	suppressed  atomic.Int64
	// now is the clock used by EmitDedup (overridable in tests).
	now func() time.Time
}

// NewDispatcher creates a dispatcher with the given queue capacity.
func NewDispatcher(queueSize int) *Dispatcher {
	if queueSize <= 0 {
		queueSize = 128
	}
	return &Dispatcher{
		queue:  make(chan Event, queueSize),
		stopCh: make(chan struct{}),
	}
}

// Register adds a sink and starts the worker on first use.
func (d *Dispatcher) Register(s Sink) {
	if s == nil || d.closed.Load() {
		return
	}
	d.mu.Lock()
	if d.closed.Load() {
		d.mu.Unlock()
		return
	}
	d.sinks = append(d.sinks, s)
	d.once.Do(func() {
		d.workerWg.Add(1)
		go d.run()
	})
	d.mu.Unlock()
}

func (d *Dispatcher) deliver(ev Event) {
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

func (d *Dispatcher) run() {
	defer d.workerWg.Done()
	for {
		select {
		case ev := <-d.queue:
			d.deliver(ev)
		case <-d.stopCh:
			for {
				select {
				case ev := <-d.queue:
					d.deliver(ev)
				default:
					return
				}
			}
		}
	}
}

// Emit queues an event without blocking. It returns false when the event
// was dropped because the queue is full or the dispatcher has been shut down
// (or no sink is registered yet and the worker has not started — events are
// still queued in that case, so this only reports queue-full/closed drops).
func (d *Dispatcher) Emit(ev Event) bool {
	if d == nil || d.closed.Load() {
		return false
	}
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	select {
	case <-d.stopCh:
		return false
	default:
	}
	select {
	case d.queue <- ev:
		return true
	case <-d.stopCh:
		return false
	default:
		n := d.dropped.Add(1)
		if n == 1 || n%100 == 0 {
			log.Printf("notify: queue full, dropped %d event(s), latest kind=%s", n, ev.Kind)
		}
		return false
	}
}

// EmitDedup emits ev unless an event with the same dedupKey was emitted
// within the last cooldown. The first occurrence always goes out
// immediately; repeats inside the cooldown are suppressed (counted) and
// return false. A cooldown <= 0 means DefaultAlertCooldown. When dedupKey is
// empty it falls back to ev.DedupKey, then to Kind|Component|Title.
//
// The cooldown window only starts when the event was actually queued, so a
// queue-full drop does not silence the next occurrence. Never blocks.
func (d *Dispatcher) EmitDedup(dedupKey string, cooldown time.Duration, ev Event) bool {
	if d == nil || d.closed.Load() {
		return false
	}
	if cooldown <= 0 {
		cooldown = DefaultAlertCooldown
	}
	if dedupKey == "" {
		dedupKey = ev.DedupKey
	}
	if dedupKey == "" {
		dedupKey = string(ev.Kind) + "|" + ev.Component + "|" + ev.Title
	}
	ev.DedupKey = dedupKey

	d.dedupMu.Lock()
	defer d.dedupMu.Unlock()
	now := time.Now()
	if d.now != nil {
		now = d.now()
	}
	if d.lastSent == nil {
		d.lastSent = make(map[string]time.Time)
	}
	if last, ok := d.lastSent[dedupKey]; ok && now.Sub(last) < cooldown {
		d.suppressed.Add(1)
		return false
	}
	if ev.At.IsZero() {
		ev.At = now
	}
	if !d.Emit(ev) {
		return false
	}
	if cooldown > d.maxCooldown {
		d.maxCooldown = cooldown
	}
	d.lastSent[dedupKey] = now
	if len(d.lastSent) > maxDedupEntries {
		d.pruneLocked(now)
	}
	return true
}

// pruneLocked drops expired dedup keys; if the map is still over the cap
// it evicts the oldest keys until it is back to half the cap. Caller holds
// dedupMu.
func (d *Dispatcher) pruneLocked(now time.Time) {
	for k, t := range d.lastSent {
		if now.Sub(t) >= d.maxCooldown {
			delete(d.lastSent, k)
		}
	}
	for len(d.lastSent) > maxDedupEntries/2 {
		var oldestKey string
		var oldest time.Time
		first := true
		for k, t := range d.lastSent {
			if first || t.Before(oldest) {
				oldestKey, oldest, first = k, t, false
			}
		}
		delete(d.lastSent, oldestKey)
	}
}

// DedupSize reports how many dedup keys are currently tracked.
func (d *Dispatcher) DedupSize() int {
	d.dedupMu.Lock()
	defer d.dedupMu.Unlock()
	return len(d.lastSent)
}

// Suppressed reports how many EmitDedup calls were suppressed by cooldown.
func (d *Dispatcher) Suppressed() int64 { return d.suppressed.Load() }

// SetClock overrides the EmitDedup clock (tests only; nil restores time.Now).
func (d *Dispatcher) SetClock(now func() time.Time) {
	d.dedupMu.Lock()
	d.now = now
	d.dedupMu.Unlock()
}

// Shutdown stops accepting new events and drains already-queued events up to
// timeout. Safe to call multiple times; never closes d.queue so concurrent or
// late Emit calls cannot panic.
func (d *Dispatcher) Shutdown(timeout time.Duration) {
	if d == nil {
		return
	}
	d.stopOnce.Do(func() {
		d.mu.Lock()
		d.closed.Store(true)
		close(d.stopCh)
		d.mu.Unlock()
	})
	done := make(chan struct{})
	go func() {
		d.workerWg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		log.Printf("notify: shutdown timed out after %v waiting for sink delivery", timeout)
	}
}

// Dropped reports how many events were dropped due to a full queue.
func (d *Dispatcher) Dropped() int64 { return d.dropped.Load() }

// Default is the process-wide dispatcher used by Emit/RegisterSink/Shutdown.
var Default = NewDispatcher(128)

// RegisterSink registers a sink on the default dispatcher.
func RegisterSink(s Sink) { Default.Register(s) }

// Emit queues an event on the default dispatcher. Safe to call from any
// goroutine, including trade paths: it never blocks and never panics.
func Emit(ev Event) bool { return Default.Emit(ev) }

// EmitDedup queues an event on the default dispatcher with cooldown dedup.
func EmitDedup(dedupKey string, cooldown time.Duration, ev Event) bool {
	return Default.EmitDedup(dedupKey, cooldown, ev)
}

// SystemAlert builds a process-wide KindSystemAlert event (UserID == "").
func SystemAlert(component, severity, title, detail string) Event {
	return Event{
		Kind:      KindSystemAlert,
		Severity:  severity,
		Component: component,
		Title:     title,
		Err:       detail,
	}
}

// Shutdown drains queued events on the default dispatcher up to timeout.
func Shutdown(timeout time.Duration) { Default.Shutdown(timeout) }
