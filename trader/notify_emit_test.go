package trader

import (
	"strings"
	"testing"
	"time"

	"nofx/notify"
	"nofx/store"
)

type captureSink struct{ events chan notify.Event }

func (s *captureSink) Notify(ev notify.Event) { s.events <- ev }

// The trader-error emit site in Run() must actually fire: a trader whose
// exchange account no longer exists fails the planning-lease ownership
// check, and that failure has to reach registered notification sinks.
func TestRunEmitsTraderErrorOnMissingExchange(t *testing.T) {
	st, err := store.New(t.TempDir() + "/nofx.db")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	localDispatcher := notify.NewDispatcher(16)
	origDispatcher := notify.Default
	notify.Default = localDispatcher
	t.Cleanup(func() {
		localDispatcher.Shutdown(100 * time.Millisecond)
		notify.Default = origDispatcher
	})

	sink := &captureSink{events: make(chan notify.Event, 4)}
	// Run() emits through the process-wide dispatcher (the same one main.go
	// registers the Telegram notifier on), so register there.
	notify.RegisterSink(sink)

	at := &AutoTrader{
		id:         "trader-notify-1",
		userID:     "user-notify-1",
		exchangeID: "exchange-does-not-exist",
		store:      st,
	}
	at.config.Name = "NotifyTest"

	err = at.Run()
	if err == nil {
		t.Fatal("Run should fail when the exchange account is missing")
	}
	if !strings.Contains(err.Error(), "cannot verify planning account ownership") {
		t.Fatalf("unexpected Run error: %v", err)
	}

	select {
	case ev := <-sink.events:
		if ev.Kind != notify.KindTraderError {
			t.Fatalf("expected trader_error event, got %s", ev.Kind)
		}
		if ev.UserID != "user-notify-1" || ev.TraderID != "trader-notify-1" {
			t.Fatalf("event routing fields wrong: %+v", ev)
		}
		if !strings.Contains(ev.Err, "cannot verify planning account ownership") {
			t.Fatalf("event should carry the start error, got %q", ev.Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no trader_error event delivered to the sink")
	}
}
