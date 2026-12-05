package trader

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// Daily-loss circuit breaker (trader/account level).
//
// Semantics (adapted from the AiT implementation, F08):
//   - The "day" is the UTC calendar day.
//   - Day-start equity is the first valid (positive) total-equity reading of
//     the day. Total equity already includes unrealized P&L, so the measured
//     loss is realized + unrealized versus the day-start baseline.
//   - LossPct = (dayStartEquity - currentEquity) / dayStartEquity * 100.
//   - When LossPct >= the configured limit, the breaker trips and LATCHES:
//     it stays tripped until the next UTC day, even if equity recovers.
//     While tripped, new opens (open_long/open_short) are blocked; closes,
//     holds and the position protector are unaffected — nothing is
//     force-closed.
//   - The baseline and the latch are persisted per trader in system_config,
//     so a process restart neither resets the baseline nor clears a trip.
//   - Limit <= 0 means DISABLED: Evaluate is a no-op and nothing is read or
//     written, so an unconfigured trader behaves exactly as before.

type dailyLossKV interface {
	GetSystemConfig(key string) (string, error)
	SetSystemConfig(key, value string) error
}

type dailyLossState struct {
	Day            string    `json:"day"` // UTC YYYY-MM-DD the baseline belongs to
	DayStartEquity float64   `json:"day_start_equity"`
	Tripped        bool      `json:"tripped"`
	TrippedAt      time.Time `json:"tripped_at,omitempty"`
	LastEquity     float64   `json:"last_equity"`
	LastLossPct    float64   `json:"last_loss_pct"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// DailyLossStatus is a point-in-time snapshot of the breaker, used for the
// cycle log line and the trader status API.
type DailyLossStatus struct {
	Enabled        bool
	LimitPct       float64
	Day            string
	DayStartEquity float64
	CurrentEquity  float64
	LossPct        float64
	Tripped        bool
	JustTripped    bool // true only on the Evaluate call that trips the latch
	TrippedAt      time.Time
}

type DailyLossBreaker struct {
	mu       sync.Mutex
	traderID string
	limitPct float64
	kv       dailyLossKV // nil = in-memory only (tests)
	nowFn    func() time.Time

	loaded bool
	state  dailyLossState
}

// NewDailyLossBreaker builds a breaker for one trader. kv may be nil, in
// which case state lives in memory only.
func NewDailyLossBreaker(traderID string, limitPct float64, kv dailyLossKV) *DailyLossBreaker {
	return &DailyLossBreaker{
		traderID: traderID,
		limitPct: limitPct,
		kv:       kv,
		nowFn:    time.Now,
	}
}

// Enabled reports whether a positive limit is configured.
func (b *DailyLossBreaker) Enabled() bool {
	return b != nil && b.limitPct > 0
}

func (b *DailyLossBreaker) storageKey() string {
	return fmt.Sprintf("daily_loss_breaker:%s", b.traderID)
}

func (b *DailyLossBreaker) loadLocked() {
	if b.loaded {
		return
	}
	b.loaded = true
	if b.kv == nil {
		return
	}
	raw, err := b.kv.GetSystemConfig(b.storageKey())
	if err != nil || raw == "" {
		return
	}
	var st dailyLossState
	if err := json.Unmarshal([]byte(raw), &st); err == nil {
		b.state = st
	}
}

func (b *DailyLossBreaker) persistLocked() {
	if b.kv == nil {
		return
	}
	raw, err := json.Marshal(b.state)
	if err != nil {
		return
	}
	// Best effort: a persistence failure must never break the trading loop.
	_ = b.kv.SetSystemConfig(b.storageKey(), string(raw))
}

func (b *DailyLossBreaker) snapshotLocked(justTripped bool) DailyLossStatus {
	return DailyLossStatus{
		Enabled:        true,
		LimitPct:       b.limitPct,
		Day:            b.state.Day,
		DayStartEquity: b.state.DayStartEquity,
		CurrentEquity:  b.state.LastEquity,
		LossPct:        b.state.LastLossPct,
		Tripped:        b.state.Tripped,
		JustTripped:    justTripped,
		TrippedAt:      b.state.TrippedAt,
	}
}

// Evaluate folds one equity reading into the breaker state and returns the
// resulting status. A non-positive equity reading is treated as "no data":
// it never moves the baseline and never trips the latch.
func (b *DailyLossBreaker) Evaluate(currentEquity float64) DailyLossStatus {
	if !b.Enabled() {
		return DailyLossStatus{Enabled: false, LimitPct: b.limitPctOrZero()}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	b.loadLocked()

	now := b.nowFn().UTC()
	today := now.Format("2006-01-02")

	// UTC day rollover: fresh baseline, latch cleared.
	if b.state.Day != today {
		b.state = dailyLossState{Day: today}
		if currentEquity > 0 {
			b.state.DayStartEquity = currentEquity
		}
	}

	// First valid reading of the day establishes the baseline.
	if b.state.DayStartEquity <= 0 && currentEquity > 0 {
		b.state.DayStartEquity = currentEquity
	}

	justTripped := false
	if currentEquity > 0 {
		b.state.LastEquity = currentEquity
		if b.state.DayStartEquity > 0 {
			lossPct := (b.state.DayStartEquity - currentEquity) / b.state.DayStartEquity * 100
			b.state.LastLossPct = lossPct
			if !b.state.Tripped && lossPct >= b.limitPct {
				b.state.Tripped = true
				b.state.TrippedAt = now
				justTripped = true
			}
		}
	}
	b.state.UpdatedAt = now
	b.persistLocked()
	return b.snapshotLocked(justTripped)
}

// Status returns the last evaluated state without folding in a new reading.
func (b *DailyLossBreaker) Status() DailyLossStatus {
	if !b.Enabled() {
		return DailyLossStatus{Enabled: false, LimitPct: b.limitPctOrZero()}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.loadLocked()
	// A stored trip from a previous UTC day no longer blocks.
	st := b.snapshotLocked(false)
	if st.Day != b.nowFn().UTC().Format("2006-01-02") {
		st.Tripped = false
	}
	return st
}

// BlocksAction reports whether the latched trip currently forbids the given
// decision action. Only new opens are blocked; closes and holds pass.
func (b *DailyLossBreaker) BlocksAction(action string) bool {
	if action != "open_long" && action != "open_short" {
		return false
	}
	return b.Status().Tripped
}

func (b *DailyLossBreaker) limitPctOrZero() float64 {
	if b == nil {
		return 0
	}
	return b.limitPct
}
