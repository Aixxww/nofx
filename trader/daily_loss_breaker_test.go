package trader

import (
	"errors"
	"strings"
	"testing"
	"time"
)

type fakeDailyLossKV struct {
	data   map[string]string
	writes int
}

func newFakeDailyLossKV() *fakeDailyLossKV {
	return &fakeDailyLossKV{data: map[string]string{}}
}

func (f *fakeDailyLossKV) GetSystemConfig(key string) (string, error) {
	return f.data[key], nil
}

func (f *fakeDailyLossKV) SetSystemConfig(key, value string) error {
	f.writes++
	f.data[key] = value
	return nil
}

func breakerAt(kv *fakeDailyLossKV, limit float64, now time.Time) *DailyLossBreaker {
	b := NewDailyLossBreaker("trader-1", limit, kv)
	b.nowFn = func() time.Time { return now }
	return b
}

var dayOne = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

// Disabled (unset/0 or negative) must be a strict no-op: not enabled, never
// blocks, and never touches persistent state.
func TestDailyLossBreakerDisabledIsNoOp(t *testing.T) {
	for _, limit := range []float64{0, -5} {
		kv := newFakeDailyLossKV()
		b := breakerAt(kv, limit, dayOne)
		if b.Enabled() {
			t.Fatalf("limit %v: breaker must be disabled", limit)
		}
		st := b.Evaluate(1000)
		if st.Enabled {
			t.Fatalf("limit %v: Evaluate must report disabled", limit)
		}
		// Even a catastrophic equity drop changes nothing.
		b.Evaluate(1)
		if b.BlocksAction("open_long") || b.BlocksAction("open_short") {
			t.Fatalf("limit %v: disabled breaker must never block opens", limit)
		}
		if kv.writes != 0 {
			t.Fatalf("limit %v: disabled breaker wrote state %d times, want 0", limit, kv.writes)
		}
	}
}

// Breach: loss vs the UTC day-start equity reaching the limit trips the
// latch; opens are blocked while closes/holds stay allowed; the latch holds
// even if equity recovers within the same day.
func TestDailyLossBreakerBreachBlocksOpensOnly(t *testing.T) {
	kv := newFakeDailyLossKV()
	b := breakerAt(kv, 5, dayOne) // 5% limit

	st := b.Evaluate(1000) // baseline
	if st.Tripped || st.DayStartEquity != 1000 {
		t.Fatalf("baseline: %+v", st)
	}

	st = b.Evaluate(960) // -4%: below the limit
	if st.Tripped {
		t.Fatalf("4%% loss must not trip a 5%% limit: %+v", st)
	}
	if b.BlocksAction("open_long") {
		t.Fatal("opens must be allowed before the trip")
	}

	st = b.Evaluate(949) // -5.1%: breach
	if !st.Tripped || !st.JustTripped {
		t.Fatalf("5.1%% loss must trip the latch: %+v", st)
	}
	if !b.BlocksAction("open_long") || !b.BlocksAction("open_short") {
		t.Fatal("tripped breaker must block new opens")
	}
	if b.BlocksAction("close_long") || b.BlocksAction("close_short") || b.BlocksAction("hold") {
		t.Fatal("closes and holds must never be blocked")
	}

	// Latch: same-day recovery does not clear the trip.
	st = b.Evaluate(1200)
	if !st.Tripped {
		t.Fatal("trip must latch until the next UTC day")
	}
	if b.Status().LossPct >= 0 {
		t.Fatalf("status should report the recovered (negative) loss pct, got %v", b.Status().LossPct)
	}
}

// Restart safety: a fresh breaker instance over the same store restores the
// day baseline and the latched trip.
func TestDailyLossBreakerPersistsAcrossInstances(t *testing.T) {
	kv := newFakeDailyLossKV()
	b1 := breakerAt(kv, 5, dayOne)
	b1.Evaluate(1000)
	b1.Evaluate(900) // -10%: trip

	key := "daily_loss_breaker:trader-1"
	if !strings.Contains(kv.data[key], `"tripped":true`) {
		t.Fatalf("persisted state missing the trip: %q", kv.data[key])
	}

	b2 := breakerAt(kv, 5, dayOne.Add(2*time.Hour))
	st := b2.Status()
	if !st.Tripped || st.DayStartEquity != 1000 {
		t.Fatalf("restored status = %+v, want tripped with baseline 1000", st)
	}
	if !b2.BlocksAction("open_long") {
		t.Fatal("restored breaker must keep blocking opens")
	}
}

// UTC day rollover: the next day starts from a fresh baseline and the latch
// clears; the new day's first reading becomes the new baseline.
func TestDailyLossBreakerDayRolloverResets(t *testing.T) {
	kv := newFakeDailyLossKV()
	b := breakerAt(kv, 5, dayOne)
	b.Evaluate(1000)
	if st := b.Evaluate(900); !st.Tripped {
		t.Fatalf("expected trip on day one: %+v", st)
	}

	nextDay := dayOne.Add(24 * time.Hour)
	b.nowFn = func() time.Time { return nextDay }
	if b.BlocksAction("open_long") {
		t.Fatal("a trip from yesterday must not block today")
	}
	st := b.Evaluate(880)
	if st.Tripped {
		t.Fatalf("new day must start untripped: %+v", st)
	}
	if st.DayStartEquity != 880 || st.Day != "2026-12-07" {
		t.Fatalf("rollover baseline = %+v, want day 2026-12-07 baseline 880", st)
	}
	// And the new day enforces against its own baseline.
	if st := b.Evaluate(830); !st.Tripped { // -5.68% vs 880
		t.Fatalf("new day must enforce its own baseline: %+v", st)
	}
}

// A zero/negative equity reading is "no data": it must not move the baseline
// and must not trip.
func TestDailyLossBreakerIgnoresInvalidEquity(t *testing.T) {
	kv := newFakeDailyLossKV()
	b := breakerAt(kv, 5, dayOne)
	b.Evaluate(0)
	st := b.Evaluate(-50)
	if st.DayStartEquity != 0 || st.Tripped {
		t.Fatalf("invalid readings must not set a baseline or trip: %+v", st)
	}
	st = b.Evaluate(500)
	if st.DayStartEquity != 500 {
		t.Fatalf("first valid reading sets the baseline: %+v", st)
	}
}

// --- P26 M1a: load failure must fail closed, never silently reset ----------

type flakyDailyLossKV struct {
	data   map[string]string
	fail   bool
	writes int
}

func (f *flakyDailyLossKV) GetSystemConfig(key string) (string, error) {
	if f.fail {
		return "", errors.New("database is locked")
	}
	return f.data[key], nil
}

func (f *flakyDailyLossKV) SetSystemConfig(key, value string) error {
	f.writes++
	f.data[key] = value
	return nil
}

func flakyBreakerAt(kv *flakyDailyLossKV, limit float64, now time.Time) *DailyLossBreaker {
	b := NewDailyLossBreaker("trader-1", limit, kv)
	b.nowFn = func() time.Time { return now }
	return b
}

// A stored trip must survive a restart whose first store read fails:
// while the state is unknown the breaker blocks opens (and only opens),
// persists nothing, and once the store recovers the original trip and
// baseline are still in force.
func TestDailyLossBreakerLoadFailureFailsClosed(t *testing.T) {
	kv := &flakyDailyLossKV{data: map[string]string{}}
	b1 := flakyBreakerAt(kv, 5, dayOne)
	b1.Evaluate(1000)
	if st := b1.Evaluate(900); !st.Tripped { // -10%: trip
		t.Fatalf("expected trip: %+v", st)
	}
	key := "daily_loss_breaker:trader-1"
	storedTrip := kv.data[key]
	writesBefore := kv.writes

	// Restart with a failing store.
	kv.fail = true
	b2 := flakyBreakerAt(kv, 5, dayOne.Add(time.Hour))
	if st := b2.Status(); !st.Tripped {
		t.Fatalf("unknown state must fail closed (tripped): %+v", st)
	}
	if !b2.BlocksAction("open_long") || !b2.BlocksAction("open_short") {
		t.Fatal("unknown state must block opens")
	}
	if b2.BlocksAction("close_long") || b2.BlocksAction("close_short") {
		t.Fatal("unknown state must never block closes")
	}
	// Even a huge equity reading folds nothing and persists nothing.
	if st := b2.Evaluate(5000); !st.Tripped {
		t.Fatalf("Evaluate during outage must stay fail-closed: %+v", st)
	}
	if kv.writes != writesBefore {
		t.Fatalf("breaker persisted during outage: writes %d -> %d", writesBefore, kv.writes)
	}
	if kv.data[key] != storedTrip {
		t.Fatalf("stored trip was overwritten during outage:\n got %q\nwant %q", kv.data[key], storedTrip)
	}

	// Store recovers: the original trip and baseline are still in force.
	kv.fail = false
	st := b2.Status()
	if !st.Tripped || st.DayStartEquity != 1000 {
		t.Fatalf("after recovery: %+v, want tripped with baseline 1000", st)
	}
	if st := b2.Evaluate(990); !st.Tripped {
		t.Fatalf("latch must hold after recovery: %+v", st)
	}
}

// A corrupt stored value is also "unknown": fail closed, never reset.
func TestDailyLossBreakerCorruptStateFailsClosed(t *testing.T) {
	kv := &flakyDailyLossKV{data: map[string]string{
		"daily_loss_breaker:trader-1": "{not-json",
	}}
	b := flakyBreakerAt(kv, 5, dayOne)
	if !b.BlocksAction("open_long") {
		t.Fatal("corrupt stored state must fail closed for opens")
	}
	if b.BlocksAction("close_long") {
		t.Fatal("corrupt stored state must not block closes")
	}
	b.Evaluate(1000)
	if kv.writes != 0 {
		t.Fatalf("corrupt state must never be persisted over, writes=%d", kv.writes)
	}
	if kv.data["daily_loss_breaker:trader-1"] != "{not-json" {
		t.Fatal("corrupt stored value must be left untouched")
	}
}
