package binancegate

import (
	"log"
	"sync"
	"time"
)

// Alert describes a circuit-breaker trip worth surfacing to operators
// (P1-T10). It is delivered to the hook installed with SetAlertHook.
type Alert struct {
	Reason        CooldownReason
	StatusCode    int
	Path          string
	EndpointClass string // 429 only: "fapi_v1" / "futures_data"
	Until         time.Time
	Remaining     time.Duration
	UsedWeight    int
	// Consecutive is the 418 escalation level (1 = first ban, 2 = 60m, ...).
	Consecutive int
	Detail      string // truncated response body (may be unsanitized)
}

// AlertHook receives circuit-breaker alerts. It is called synchronously on
// the request goroutine (outside the gate mutex) and therefore MUST NOT
// block — the production hook only enqueues onto notify's non-blocking
// dispatcher. Injected (instead of importing notify) to keep binancegate a
// leaf package with no project imports.
type AlertHook func(Alert)

var (
	alertHookMu sync.RWMutex
	alertHook   AlertHook
)

// SetAlertHook installs (or, with nil, removes) the process-wide alert hook.
// Returns the previously installed hook so tests can restore it.
func SetAlertHook(h AlertHook) AlertHook {
	alertHookMu.Lock()
	prev := alertHook
	alertHook = h
	alertHookMu.Unlock()
	return prev
}

func fireAlert(a Alert) {
	alertHookMu.RLock()
	h := alertHook
	alertHookMu.RUnlock()
	if h == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("binancegate: alert hook panicked (reason=%s): %v", a.Reason, r)
		}
	}()
	h(a)
}
