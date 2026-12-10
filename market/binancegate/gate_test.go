package binancegate

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestGate418EscalationBannedUntilAndRecovery(t *testing.T) {
	g := New()
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// 1st 418 with no headers/body -> minimum 30m full stop across both localdata and market.
	err1 := g.Record418(t0, "/fapi/v1/klines", nil, `{"code":-1003,"msg":"too many requests"}`)
	if !IsCooldown(err1) || !Is418(err1) {
		t.Fatalf("expected 418 cooldown error, got %v", err1)
	}
	if err1.Remaining != 30*time.Minute {
		t.Fatalf("1st 418 duration = %v, want 30m", err1.Remaining)
	}
	if merr := g.CheckMarket(t0.Add(29 * time.Minute)); !Is418(merr) {
		t.Fatalf("CheckMarket at +29m must block on 418, got %v", merr)
	}
	if lerr := g.CheckLocaldata(t0.Add(29 * time.Minute)); !Is418(lerr) {
		t.Fatalf("CheckLocaldata at +29m must block on 418, got %v", lerr)
	}

	// At +31m: ban expired, but within 15m post-ban recovery window -> 400ms (2.5 req/s).
	tRecover := t0.Add(31 * time.Minute)
	if err := g.CheckLocaldata(tRecover); err != nil {
		t.Fatalf("CheckLocaldata at +31m = %v, want nil", err)
	}
	if got := g.RecommendedInterval(tRecover, 200*time.Millisecond); got != 400*time.Millisecond {
		t.Fatalf("post-418 recovery interval = %v, want 400ms", got)
	}
	// At +46m (after 30m ban + 15m recovery): back to 200ms (5.0 req/s).
	if got := g.RecommendedInterval(t0.Add(46*time.Minute), 200*time.Millisecond); got != 200*time.Millisecond {
		t.Fatalf("post-recovery interval = %v, want 200ms", got)
	}

	// 2nd consecutive 418 before Notify200 post-recovery -> escalates to 60m.
	t1 := t0.Add(35 * time.Minute)
	err2 := g.Record418(t1, "/futures/data/openInterestHist", nil, "")
	if err2.Remaining != 60*time.Minute {
		t.Fatalf("2nd 418 duration = %v, want 60m escalation", err2.Remaining)
	}

	// 3rd consecutive 418 -> escalates to 120m cap, unless "banned until <ms>" is even longer.
	t2 := t1.Add(61 * time.Minute)
	banTarget := t2.Add(150 * time.Minute)
	body := fmt.Sprintf(`{"code":-1003,"msg":"Way too many requests; IP banned until %d."}`, banTarget.UnixMilli())
	err3 := g.Record418(t2, "/fapi/v1/ticker/24hr", nil, body)
	if err3.Remaining != 150*time.Minute {
		t.Fatalf("banned-until parsed duration = %v, want 150m", err3.Remaining)
	}

	// Clean 200 after ban + recovery resets escalation back to 30m.
	g.Notify200(banTarget.Add(20 * time.Minute))
	err4 := g.Record418(banTarget.Add(25*time.Minute), "/fapi/v1/klines", nil, "")
	if err4.Remaining != 30*time.Minute {
		t.Fatalf("post-reset 418 duration = %v, want 30m", err4.Remaining)
	}
}

func TestGate429FloorAndRetryAfter(t *testing.T) {
	g := New()
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// Short Retry-After=30s still enforces 5m floor (1 full /futures/data/ window).
	h := make(http.Header)
	h.Set("Retry-After", "30")
	h.Set("X-MBX-USED-WEIGHT-1M", "950")
	err := g.Record429(t0, "/futures/data/globalLongShortAccountRatio", h, `{"code":-1003}`)
	if !IsCooldown(err) || !Is429(err) {
		t.Fatalf("expected 429 cooldown error, got %v", err)
	}
	if err.Remaining != 5*time.Minute {
		t.Fatalf("429 cooldown = %v, want 5m floor", err.Remaining)
	}
	if lerr := g.CheckLocaldata(t0.Add(4 * time.Minute)); !Is429(lerr) {
		t.Fatalf("CheckLocaldata at +4m = %v, want 429 block", lerr)
	}
	// Market client is NOT hard-blocked by localdata's 429 (only 418 halts market).
	if merr := g.CheckMarket(t0.Add(4 * time.Minute)); merr != nil {
		t.Fatalf("CheckMarket during 429 = %v, want nil", merr)
	}
	if lerr := g.CheckLocaldata(t0.Add(5*time.Minute + time.Second)); lerr != nil {
		t.Fatalf("CheckLocaldata after 5m = %v, want nil", lerr)
	}

	// Larger Retry-After=480s (8m) overrides the 5m floor.
	h.Set("Retry-After", "480")
	err2 := g.Record429(t0.Add(10*time.Minute), "/fapi/v1/klines", h, "")
	if err2.Remaining != 8*time.Minute {
		t.Fatalf("429 Retry-After duration = %v, want 8m", err2.Remaining)
	}
}

func TestGateWeightSoftThrottleAndPause(t *testing.T) {
	g := New()
	t0 := time.Date(2026, 12, 10, 12, 0, 10, 0, time.UTC)

	// Weight 1,650 -> clamps OI limit to 80 and stretches localdata pacing to 500ms for 60s.
	h := make(http.Header)
	h.Set("X-MBX-USED-WEIGHT-1M", "1650")
	g.ObserveHeaders(t0, h)
	if !g.ShouldClampOILimit(t0.Add(10 * time.Second)) {
		t.Fatal("expected ShouldClampOILimit=true at weight 1650")
	}
	if got := g.RecommendedInterval(t0.Add(10*time.Second), 200*time.Millisecond); got != 500*time.Millisecond {
		t.Fatalf("soft-throttle interval = %v, want 500ms", got)
	}
	if err := g.CheckLocaldata(t0.Add(10 * time.Second)); err != nil {
		t.Fatalf("weight 1650 must soft-throttle, not pause: %v", err)
	}

	// Weight >= 2,000 -> pauses localdata REST for 60s.
	h.Set("X-MBX-USED-WEIGHT-1M", "2050")
	g.ObserveHeaders(t0.Add(15*time.Second), h)
	if err := g.CheckLocaldata(t0.Add(30 * time.Second)); !IsCooldown(err) {
		t.Fatalf("weight 2050 must pause localdata REST, got %v", err)
	}

	// Next minute rollover with weight < 1,200 resets throttle, clamp, and pause immediately.
	h.Set("X-MBX-USED-WEIGHT-1M", "120")
	tNextMin := t0.Add(55 * time.Second) // 12:01:05 UTC
	g.ObserveHeaders(tNextMin, h)
	if err := g.CheckLocaldata(tNextMin); err != nil {
		t.Fatalf("after weight reset CheckLocaldata = %v, want nil", err)
	}
	if g.ShouldClampOILimit(tNextMin) {
		t.Fatal("expected ShouldClampOILimit=false after weight < 1200")
	}
	if got := g.RecommendedInterval(tNextMin, 200*time.Millisecond); got != 200*time.Millisecond {
		t.Fatalf("after weight reset interval = %v, want 200ms", got)
	}
}
