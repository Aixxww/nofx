package binancegate

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// Min418Cooldown is the minimum full-stop duration on the first HTTP 418 IP ban.
	// Consecutive 418s escalate 30m -> 60m -> 120m.
	Min418Cooldown = 30 * time.Minute
	Max418Cooldown = 120 * time.Minute

	// Post418RecoveryWindow is the post-ban half-rate (2.5 req/s = 400ms) window.
	Post418RecoveryWindow   = 15 * time.Minute
	Post418RecoveryInterval = 400 * time.Millisecond

	// Min429Cooldown is the minimum localdata cycle-abort cooldown on HTTP 429
	// (one full /futures/data/ 5-minute quota window).
	Min429Cooldown = 5 * time.Minute

	// Soft-throttle thresholds on Binance X-MBX-USED-WEIGHT-1M (out of 2,400/min).
	WeightClampOIThreshold   = 1600
	WeightThrottleThreshold  = 1600
	WeightPauseThreshold     = 2000
	WeightResetThreshold     = 1200
	WeightThrottleWindow     = 60 * time.Second
	WeightThrottleInterval   = 500 * time.Millisecond // 2.0 req/s
)

var bannedUntilRe = regexp.MustCompile(`(?i)banned until\s+(\d{10,16})`)

// CooldownReason classifies why the Binance circuit breaker blocked a call.
type CooldownReason string

const (
	ReasonBan418      CooldownReason = "http_418_ban"
	ReasonRate429     CooldownReason = "http_429_cooldown"
	ReasonWeightPause CooldownReason = "weight_pause"
)

// CooldownError is returned when the circuit breaker trips or rejects a call
// during an active cooldown window. Callers check IsCooldown(err) to abort
// loops immediately without issuing follow-on requests.
type CooldownError struct {
	Reason     CooldownReason
	StatusCode int
	Path       string
	Until      time.Time
	Remaining  time.Duration
	UsedWeight int
	Detail     string
}

func (e *CooldownError) Error() string {
	if e == nil {
		return ""
	}
	rem := e.Remaining.Round(time.Second)
	if e.Path != "" {
		return fmt.Sprintf("binance circuit breaker (%s, HTTP %d on %s): cooldown %s until %s (weight=%d) %s",
			e.Reason, e.StatusCode, e.Path, rem, e.Until.UTC().Format(time.RFC3339), e.UsedWeight, e.Detail)
	}
	return fmt.Sprintf("binance circuit breaker (%s, HTTP %d): cooldown %s until %s (weight=%d)",
		e.Reason, e.StatusCode, rem, e.Until.UTC().Format(time.RFC3339), e.UsedWeight)
}

// IsCooldown reports whether err (or any wrapped cause) is a CooldownError.
func IsCooldown(err error) bool {
	var ce *CooldownError
	return errors.As(err, &ce)
}

// Is418 reports whether err is specifically an HTTP 418 IP-ban CooldownError.
func Is418(err error) bool {
	var ce *CooldownError
	return errors.As(err, &ce) && ce.Reason == ReasonBan418
}

// Is429 reports whether err is specifically an HTTP 429 rate-limit CooldownError.
func Is429(err error) bool {
	var ce *CooldownError
	return errors.As(err, &ce) && ce.Reason == ReasonRate429
}

// Snapshot captures observable circuit-breaker telemetry counters.
type Snapshot struct {
	Count418        int64     `json:"count_418"`
	Count429        int64     `json:"count_429"`
	LastUsedWeight  int       `json:"last_used_weight_1m"`
	MaxUsedWeight   int       `json:"max_used_weight_1m"`
	Ban418Until     time.Time `json:"ban_418_until,omitempty"`
	Cooldown429Till time.Time `json:"cooldown_429_until,omitempty"`
	SoftThrottleEnd time.Time `json:"soft_throttle_until,omitempty"`
}

// Gate coordinates process-wide HTTP 418/429 circuit breaking and
// X-MBX-USED-WEIGHT-1M proactive soft-throttling across localdata and market.
type Gate struct {
	mu sync.Mutex

	ban418Until         time.Time
	post418RecoverUntil time.Time
	consecutive418      int
	last418LoggedCycle  uint64

	cooldown429Until time.Time

	weightThrottleUntil time.Time
	weightPauseUntil    time.Time
	clampOIUntil        time.Time
	weightMinute        time.Time
	lastUsedWeight      int
	maxUsedWeight       int

	count418 int64
	count429 int64
}

var sharedGate = New()

// Shared returns the process-wide BinanceCooldownGate singleton.
func Shared() *Gate {
	return sharedGate
}

// New constructs an isolated Gate (used by Shared and unit tests).
func New() *Gate {
	return &Gate{}
}

// Reset clears all active cooldowns and counters (intended for unit tests).
func (g *Gate) Reset() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ban418Until = time.Time{}
	g.post418RecoverUntil = time.Time{}
	g.consecutive418 = 0
	g.last418LoggedCycle = 0
	g.cooldown429Until = time.Time{}
	g.weightThrottleUntil = time.Time{}
	g.weightPauseUntil = time.Time{}
	g.clampOIUntil = time.Time{}
	g.weightMinute = time.Time{}
	g.lastUsedWeight = 0
	g.maxUsedWeight = 0
	g.count418 = 0
	g.count429 = 0
}

// CheckMarket enforces the process-wide HTTP 418 IP-ban gate on market client calls.
func (g *Gate) CheckMarket(now time.Time) error {
	if g == nil {
		return nil
	}
	now = now.UTC()
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Before(g.ban418Until) {
		return &CooldownError{
			Reason:     ReasonBan418,
			StatusCode: http.StatusTeapot,
			Until:      g.ban418Until,
			Remaining:  g.ban418Until.Sub(now),
			UsedWeight: g.lastUsedWeight,
		}
	}
	return nil
}

// CheckLocaldata enforces HTTP 418 full stop, HTTP 429 cycle abort, and
// X-MBX-USED-WEIGHT-1M >= 2000 pause on localdata REST requests.
func (g *Gate) CheckLocaldata(now time.Time) error {
	if g == nil {
		return nil
	}
	now = now.UTC()
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Before(g.ban418Until) {
		return &CooldownError{
			Reason:     ReasonBan418,
			StatusCode: http.StatusTeapot,
			Until:      g.ban418Until,
			Remaining:  g.ban418Until.Sub(now),
			UsedWeight: g.lastUsedWeight,
		}
	}
	if now.Before(g.cooldown429Until) {
		return &CooldownError{
			Reason:     ReasonRate429,
			StatusCode: http.StatusTooManyRequests,
			Until:      g.cooldown429Until,
			Remaining:  g.cooldown429Until.Sub(now),
			UsedWeight: g.lastUsedWeight,
		}
	}
	if now.Before(g.weightPauseUntil) {
		return &CooldownError{
			Reason:     ReasonWeightPause,
			StatusCode: http.StatusTooManyRequests,
			Until:      g.weightPauseUntil,
			Remaining:  g.weightPauseUntil.Sub(now),
			UsedWeight: g.lastUsedWeight,
			Detail:     "X-MBX-USED-WEIGHT-1M >= 2000 proactive pause",
		}
	}
	return nil
}

// RecommendedInterval returns the effective request spacing for localdata,
// stretching baseInterval during post-418 recovery (400ms) or high 1m weight (500ms).
func (g *Gate) RecommendedInterval(now time.Time, baseInterval time.Duration) time.Duration {
	if g == nil {
		return baseInterval
	}
	now = now.UTC()
	g.mu.Lock()
	defer g.mu.Unlock()
	out := baseInterval
	if now.Before(g.post418RecoverUntil) && Post418RecoveryInterval > out {
		out = Post418RecoveryInterval
	}
	if now.Before(g.weightThrottleUntil) && WeightThrottleInterval > out {
		out = WeightThrottleInterval
	}
	return out
}

// ShouldClampOILimit reports whether FetchUniverse should clamp OICandidateLimit
// back to 80 due to elevated X-MBX-USED-WEIGHT-1M (>= 1,600).
func (g *Gate) ShouldClampOILimit(now time.Time) bool {
	if g == nil {
		return false
	}
	now = now.UTC()
	g.mu.Lock()
	defer g.mu.Unlock()
	return now.Before(g.clampOIUntil)
}

// LogSkipped418CycleOnce logs at most one [CRITICAL][418-BAN] line per skipped
// localdata cycle while an HTTP 418 ban is active.
func (g *Gate) LogSkipped418CycleOnce(cycleID uint64, now time.Time) {
	if g == nil {
		return
	}
	now = now.UTC()
	g.mu.Lock()
	if !now.Before(g.ban418Until) || (cycleID > 0 && g.last418LoggedCycle == cycleID) {
		g.mu.Unlock()
		return
	}
	g.last418LoggedCycle = cycleID
	until := g.ban418Until
	rem := until.Sub(now).Round(time.Second)
	g.mu.Unlock()
	log.Printf("[CRITICAL][418-BAN] Binance IP ban active; skipping cycle %d (%s remaining until %s)",
		cycleID, rem, until.Format(time.RFC3339))
}

// ObserveHeaders inspects Binance response headers (X-MBX-USED-WEIGHT-1M) and
// manages dynamic soft-throttle activation and minute-rollover reset.
func (g *Gate) ObserveHeaders(now time.Time, h http.Header) int {
	if g == nil || h == nil {
		return 0
	}
	now = now.UTC()
	curMin := now.Truncate(time.Minute)

	raw := strings.TrimSpace(h.Get("X-MBX-USED-WEIGHT-1M"))
	if raw == "" {
		raw = strings.TrimSpace(h.Get("X-Mbx-Used-Weight-1m"))
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	// Automatic reset when the 1-minute weight bucket rolls over.
	if !g.weightMinute.IsZero() && curMin.After(g.weightMinute) && raw == "" {
		g.weightThrottleUntil = time.Time{}
		g.weightPauseUntil = time.Time{}
		g.clampOIUntil = time.Time{}
	}

	if raw == "" {
		return g.lastUsedWeight
	}
	w, err := strconv.Atoi(raw)
	if err != nil || w < 0 {
		return g.lastUsedWeight
	}

	prevMin := g.weightMinute
	g.weightMinute = curMin
	g.lastUsedWeight = w
	if w > g.maxUsedWeight {
		g.maxUsedWeight = w
	}

	switch {
	case w >= WeightPauseThreshold:
		until := now.Add(WeightThrottleWindow)
		if until.After(g.weightPauseUntil) {
			g.weightPauseUntil = until
		}
		if until.After(g.weightThrottleUntil) {
			g.weightThrottleUntil = until
		}
		if until.After(g.clampOIUntil) {
			g.clampOIUntil = until
		}
	case w >= WeightThrottleThreshold:
		until := now.Add(WeightThrottleWindow)
		if until.After(g.weightThrottleUntil) {
			g.weightThrottleUntil = until
		}
		if until.After(g.clampOIUntil) {
			g.clampOIUntil = until
		}
	case w < WeightResetThreshold || (!prevMin.IsZero() && curMin.After(prevMin)):
		g.weightThrottleUntil = time.Time{}
		g.weightPauseUntil = time.Time{}
		g.clampOIUntil = time.Time{}
	}
	return w
}

// Record418 trips the process-wide HTTP 418 IP-ban circuit breaker.
// Cooldown is max(Retry-After, parsed "banned until <ms>", escalated 30m->60m->120m).
func (g *Gate) Record418(now time.Time, path string, h http.Header, body string) *CooldownError {
	now = now.UTC()
	w := 0
	if g != nil {
		w = g.ObserveHeaders(now, h)
	}
	retryDur := parseRetryAfter(now, h)
	banBodyDur := parseBannedUntil(now, body)

	if g == nil {
		dur := maxDuration(Min418Cooldown, maxDuration(retryDur, banBodyDur))
		return &CooldownError{
			Reason:     ReasonBan418,
			StatusCode: http.StatusTeapot,
			Path:       path,
			Until:      now.Add(dur),
			Remaining:  dur,
			UsedWeight: w,
			Detail:     strings.TrimSpace(body),
		}
	}

	g.mu.Lock()
	g.count418++
	g.consecutive418++
	floor := Min418Cooldown
	for i := 1; i < g.consecutive418; i++ {
		floor *= 2
		if floor >= Max418Cooldown {
			floor = Max418Cooldown
			break
		}
	}
	dur := maxDuration(floor, maxDuration(retryDur, banBodyDur))
	until := now.Add(dur)
	if until.After(g.ban418Until) {
		g.ban418Until = until
	} else {
		until = g.ban418Until
		dur = until.Sub(now)
	}
	recoverUntil := until.Add(Post418RecoveryWindow)
	if recoverUntil.After(g.post418RecoverUntil) {
		g.post418RecoverUntil = recoverUntil
	}
	usedW := g.lastUsedWeight
	level := g.consecutive418
	g.mu.Unlock()

	trimmed := truncateBody(body, 240)
	log.Printf("[CRITICAL][418-BAN] Binance HTTP 418 on %s (weight_1m=%d): halting all Binance REST for %s until %s; body=%s",
		path, usedW, dur.Round(time.Second), until.Format(time.RFC3339), trimmed)

	fireAlert(Alert{
		Reason:      ReasonBan418,
		StatusCode:  http.StatusTeapot,
		Path:        path,
		Until:       until,
		Remaining:   dur,
		UsedWeight:  usedW,
		Consecutive: level,
		Detail:      trimmed,
	})

	return &CooldownError{
		Reason:     ReasonBan418,
		StatusCode: http.StatusTeapot,
		Path:       path,
		Until:      until,
		Remaining:  dur,
		UsedWeight: usedW,
		Detail:     trimmed,
	}
}

// Record429 trips the HTTP 429 rate-limit circuit breaker (aborting the current
// localdata cycle immediately for at least 5 minutes).
func (g *Gate) Record429(now time.Time, path string, h http.Header, body string) *CooldownError {
	now = now.UTC()
	w := 0
	if g != nil {
		w = g.ObserveHeaders(now, h)
	}
	retryDur := parseRetryAfter(now, h)
	dur := maxDuration(Min429Cooldown, retryDur)
	until := now.Add(dur)

	if g != nil {
		g.mu.Lock()
		g.count429++
		if until.After(g.cooldown429Until) {
			g.cooldown429Until = until
		} else {
			until = g.cooldown429Until
			dur = until.Sub(now)
		}
		w = g.lastUsedWeight
		g.mu.Unlock()
	}

	trimmed := truncateBody(body, 240)
	endpointClass := "fapi_v1"
	if strings.HasPrefix(path, "/futures/data/") {
		endpointClass = "futures_data"
	}
	log.Printf("⚠️ [BINANCE-429] HTTP 429 on %s (class=%s, weight_1m=%d): aborting localdata cycle for %s until %s; body=%s",
		path, endpointClass, w, dur.Round(time.Second), until.Format(time.RFC3339), trimmed)

	if g != nil {
		fireAlert(Alert{
			Reason:        ReasonRate429,
			StatusCode:    http.StatusTooManyRequests,
			Path:          path,
			EndpointClass: endpointClass,
			Until:         until,
			Remaining:     dur,
			UsedWeight:    w,
			Detail:        trimmed,
		})
	}

	return &CooldownError{
		Reason:     ReasonRate429,
		StatusCode: http.StatusTooManyRequests,
		Path:       path,
		Until:      until,
		Remaining:  dur,
		UsedWeight: w,
		Detail:     trimmed,
	}
}

// Notify200 resets consecutive418 escalation once a request succeeds cleanly
// after both the 418 ban and its 15-minute post-ban recovery window have elapsed.
func (g *Gate) Notify200(now time.Time) {
	if g == nil {
		return
	}
	now = now.UTC()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.consecutive418 > 0 && !now.Before(g.ban418Until) && !now.Before(g.post418RecoverUntil) {
		g.consecutive418 = 0
	}
}

// SnapshotAndResetMaxWeight returns current gate counters and optionally resets
// the per-cycle maxUsedWeight high-water mark to lastUsedWeight.
func (g *Gate) Stats(resetCycleMax bool) Snapshot {
	if g == nil {
		return Snapshot{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	snap := Snapshot{
		Count418:        g.count418,
		Count429:        g.count429,
		LastUsedWeight:  g.lastUsedWeight,
		MaxUsedWeight:   g.maxUsedWeight,
		Ban418Until:     g.ban418Until,
		Cooldown429Till: g.cooldown429Until,
		SoftThrottleEnd: g.weightThrottleUntil,
	}
	if resetCycleMax {
		g.maxUsedWeight = g.lastUsedWeight
	}
	return snap
}

func parseRetryAfter(now time.Time, h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

func parseBannedUntil(now time.Time, body string) time.Duration {
	if body == "" {
		return 0
	}
	m := bannedUntilRe.FindStringSubmatch(body)
	if len(m) < 2 {
		return 0
	}
	v, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	var until time.Time
	if v >= 1_000_000_000_000 { // milliseconds
		until = time.UnixMilli(v).UTC()
	} else {
		until = time.Unix(v, 0).UTC()
	}
	if until.After(now) {
		return until.Sub(now)
	}
	return 0
}

func maxDuration(a, b time.Duration) time.Duration {
	if a >= b {
		return a
	}
	return b
}

func truncateBody(s string, limit int) string {
	s = strings.TrimSpace(s)
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "..."
}
