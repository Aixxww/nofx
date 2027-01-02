package trader

import (
	"encoding/json"
	"fmt"
	"math"
	"nofx/logger"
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
//   - When a DailyNetTransferProvider is attached (DL-1), same-day net capital
//     transfers (deposits positive, withdrawals negative) adjust the baseline:
//       LossPct = ((dayStartEquity + netTransferToday) - currentEquity) /
//                 max(dayStartEquity + netTransferToday, dayStartEquity) * 100.
//     Without a provider (or netTransferToday == 0), this reduces to
//       LossPct = (dayStartEquity - currentEquity) / dayStartEquity * 100.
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
	Day              string    `json:"day"` // UTC YYYY-MM-DD the baseline belongs to
	DayStartEquity   float64   `json:"day_start_equity"`
	NetTransferToday float64   `json:"net_transfer_today"`
	Tripped          bool      `json:"tripped"`
	TrippedAt        time.Time `json:"tripped_at,omitempty"`
	LastEquity       float64   `json:"last_equity"`
	LastLossPct      float64   `json:"last_loss_pct"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// DailyLossStatus is a point-in-time snapshot of the breaker, used for the
// cycle log line and the trader status API.
type DailyLossStatus struct {
	Enabled          bool
	LimitPct         float64
	Day              string
	DayStartEquity   float64
	NetTransferToday float64
	EffectiveBase    float64
	CurrentEquity    float64
	LossPct          float64
	Tripped          bool
	JustTripped      bool // true only on the Evaluate call that trips the latch
	TrippedAt        time.Time
}

type DailyLossBreaker struct {
	mu               sync.Mutex
	traderID         string
	limitPct         float64
	kv               dailyLossKV // nil = in-memory only (tests)
	transferProvider DailyNetTransferProvider
	nowFn            func() time.Time

	loaded bool
	state  dailyLossState
	// persistDirty records that the last persist attempt failed; the
	// next Evaluate retries (persistLocked runs on every Evaluate).
	persistDirty bool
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

// SetTransferProvider attaches an optional DailyNetTransferProvider used to
// adjust today's baseline for capital transfers (DL-1). Passing nil restores
// zero-transfer behavior.
func (b *DailyLossBreaker) SetTransferProvider(p DailyNetTransferProvider) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.transferProvider = p
}

// Enabled reports whether a positive limit is configured.
func (b *DailyLossBreaker) Enabled() bool {
	return b.LimitPct() > 0
}

// LimitPct returns the currently configured limit (0 for a nil breaker).
// limitPct is hot-reloadable (SetLimitPct), so it is read under b.mu.
func (b *DailyLossBreaker) LimitPct() float64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.limitPct
}

// SetLimitPct hot-reloads the breaker limit (P1-T9 / MF-36). The UTC
// day-start baseline (DayStartEquity) and the rest of the persisted state
// are preserved. When limit > 0 and today's state is known, the latch is
// immediately re-evaluated against the new limit from the last measured
// loss (Tripped = LastLossPct >= limit), so tightening the limit trips at
// once and loosening it releases a trip the old limit caused. limit <= 0
// disables the breaker (callers normally disarm by dropping it instead).
// If the persisted state cannot be read, only the limit changes — nothing
// is mutated or persisted, and the breaker keeps failing closed.
func (b *DailyLossBreaker) SetLimitPct(limit float64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if math.IsNaN(limit) || math.IsInf(limit, 0) {
		return
	}
	b.limitPct = limit
	if limit <= 0 || !b.loadLocked() {
		return
	}
	now := b.nowFn().UTC()
	if b.state.Day != now.Format("2006-01-02") || b.state.DayStartEquity <= 0 {
		// No baseline for today yet: the next Evaluate establishes it
		// and judges against the new limit.
		return
	}
	tripped := b.state.LastLossPct >= limit
	if tripped && !b.state.Tripped {
		b.state.TrippedAt = now
	}
	if !tripped {
		b.state.TrippedAt = time.Time{}
	}
	b.state.Tripped = tripped
	b.state.UpdatedAt = now
	b.persistLocked()
}

func (b *DailyLossBreaker) storageKey() string {
	return fmt.Sprintf("daily_loss_breaker:%s", b.traderID)
}

// loadLocked loads the persisted state once and reports whether the
// in-memory state is KNOWN afterwards:
//
//   - no kv, or the key is absent (the store returns ("", nil) for a
//     missing key): known — a fresh state is legitimate (first run).
//   - a stored value that parses: known.
//   - a read error or an unparseable stored value: NOT known. loaded
//     stays false so the next call retries, and callers must fail
//     closed. The pre-P26 code marked the state loaded BEFORE reading
//     and treated errors as a fresh state, so one failed read after a
//     restart silently cleared a latched trip and re-based the day at
//     the already-reduced equity (P25/agy M1a).
func (b *DailyLossBreaker) loadLocked() bool {
	if b.loaded {
		return true
	}
	if b.kv == nil {
		b.loaded = true
		return true
	}
	raw, err := b.kv.GetSystemConfig(b.storageKey())
	if err != nil {
		logger.Errorf("🛑 Daily-loss breaker [%s]: failed to read persisted state: %v (failing closed until a read succeeds)", b.traderID, err)
		return false
	}
	if raw == "" {
		b.loaded = true
		return true
	}
	var st dailyLossState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		logger.Errorf("🛑 Daily-loss breaker [%s]: persisted state is unparseable: %v (failing closed until the stored value is repaired)", b.traderID, err)
		return false
	}
	b.state = st
	b.loaded = true
	return true
}

// unknownStatus is the fail-closed snapshot used while the persisted
// state cannot be read: opens are blocked (Tripped), closes never are
// (BlocksAction only ever blocks opens).
func (b *DailyLossBreaker) unknownStatus() DailyLossStatus {
	return DailyLossStatus{Enabled: true, LimitPct: b.limitPct, Tripped: true}
}

// persistLocked writes the in-memory state. Persistence failures are
// NOT swallowed (P32/#42): the error is logged loudly and the dirty
// flag is set, so the next Evaluate retries the write. The in-memory
// latch always survives a failed save — the breaker keeps blocking in
// this process — and because the failure is on the record, a restart
// that reads back an older un-tripped state is diagnosable instead of
// silent. (The pre-P32 code discarded the error entirely: a failed
// tripping save followed by a restart quietly resumed opens the same
// UTC day.)
func (b *DailyLossBreaker) persistLocked() {
	if b.kv == nil || !b.loaded {
		// Never persist over a stored state we failed to read.
		return
	}
	raw, err := json.Marshal(b.state)
	if err != nil {
		logger.Errorf("🛑 Daily-loss breaker [%s]: failed to serialize state: %v", b.traderID, err)
		b.persistDirty = true
		return
	}
	if err := b.kv.SetSystemConfig(b.storageKey(), string(raw)); err != nil {
		logger.Errorf("🛑 Daily-loss breaker [%s]: FAILED TO PERSIST state (tripped=%v, day=%s): %v — latch held in memory, will retry on next evaluation; a restart before a successful save restores the older stored state", b.traderID, b.state.Tripped, b.state.Day, err)
		b.persistDirty = true
		return
	}
	if b.persistDirty {
		logger.Infof("🛑 Daily-loss breaker [%s]: persisted state recovered after earlier failure", b.traderID)
		b.persistDirty = false
	}
}

func (b *DailyLossBreaker) snapshotLocked(justTripped bool) DailyLossStatus {
	return DailyLossStatus{
		Enabled:          true,
		LimitPct:         b.limitPct,
		Day:              b.state.Day,
		DayStartEquity:   b.state.DayStartEquity,
		NetTransferToday: b.state.NetTransferToday,
		EffectiveBase:    b.state.DayStartEquity + b.state.NetTransferToday,
		CurrentEquity:    b.state.LastEquity,
		LossPct:          b.state.LastLossPct,
		Tripped:          b.state.Tripped,
		JustTripped:      justTripped,
		TrippedAt:        b.state.TrippedAt,
	}
}

// Evaluate folds one equity reading into the breaker state and returns the
// resulting status. A non-positive equity reading is treated as "no data":
// it never moves the baseline and never trips the latch.
func (b *DailyLossBreaker) Evaluate(currentEquity float64) DailyLossStatus {
	if b == nil {
		return DailyLossStatus{}
	}
	b.mu.Lock()
	if b.limitPct <= 0 {
		limit := b.limitPct
		b.mu.Unlock()
		return DailyLossStatus{Enabled: false, LimitPct: limit}
	}
	if !b.loadLocked() {
		// State unknown: mutate nothing, persist nothing, fail closed.
		st := b.unknownStatus()
		b.mu.Unlock()
		return st
	}
	now := b.nowFn().UTC()
	provider := b.transferProvider
	b.mu.Unlock()

	var (
		netTransfer     float64
		transferFetched bool
		transferErr     error
		queriedDay      string
	)
	if provider != nil && currentEquity > 0 {
		utcDayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		queriedDay = utcDayStart.Format("2006-01-02")
		netTransfer, transferErr = provider.GetDailyNetTransfer(utcDayStart)
		transferFetched = true
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limitPct <= 0 {
		return DailyLossStatus{Enabled: false, LimitPct: b.limitPct}
	}
	if !b.loadLocked() {
		// State unknown: mutate nothing, persist nothing, fail closed.
		return b.unknownStatus()
	}

	now = b.nowFn().UTC()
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
		if transferFetched && queriedDay == today {
			if transferErr == nil && !math.IsNaN(netTransfer) && !math.IsInf(netTransfer, 0) {
				b.state.NetTransferToday = netTransfer
			} else {
				logger.Warnf("⚠️ Daily-loss breaker [%s]: failed to query daily net transfer, keeping cached value %+.2f for %s: %v",
					b.traderID, b.state.NetTransferToday, today, transferErr)
			}
		}
		b.state.LastEquity = currentEquity
		if b.state.DayStartEquity > 0 {
			adjBase := b.state.DayStartEquity + b.state.NetTransferToday
			denom := math.Max(adjBase, b.state.DayStartEquity)
			lossPct := (adjBase - currentEquity) / denom * 100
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
	if b == nil {
		return DailyLossStatus{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limitPct <= 0 {
		return DailyLossStatus{Enabled: false, LimitPct: b.limitPct}
	}
	if !b.loadLocked() {
		return b.unknownStatus()
	}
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
