package telegram

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nofx/market/binancegate"
	"nofx/notify"
	"nofx/store"
)

// fakeClock is a mutex-guarded manual clock for EmitDedup.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (s *stubBotAPI) snapshot() []stubCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]stubCall, len(s.calls))
	copy(out, s.calls)
	return out
}

// waitForCalls polls the stub until it has recorded want calls (deliveries
// are asynchronous through the dispatcher worker).
func waitForCalls(t *testing.T, stub *stubBotAPI, want int) []stubCall {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if stub.count() >= want {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	calls := stub.snapshot()
	if len(calls) != want {
		t.Fatalf("expected %d delivered Telegram messages, got %d: %+v", want, len(calls), calls)
	}
	return calls
}

// settle gives the dispatcher worker time to (not) deliver a suppressed or
// dropped event before asserting the call count is unchanged.
func settle(t *testing.T, stub *stubBotAPI, want int) {
	t.Helper()
	time.Sleep(150 * time.Millisecond)
	if got := stub.count(); got != want {
		t.Fatalf("expected call count to stay %d, got %d: %+v", want, got, stub.snapshot())
	}
}

func lastText(calls []stubCall) string {
	if len(calls) == 0 {
		return ""
	}
	s, _ := calls[len(calls)-1].Body["text"].(string)
	return s
}

func chatIDOf(c stubCall) string {
	switch v := c.Body["chat_id"].(type) {
	case float64:
		return strconv.FormatInt(int64(v), 10)
	case string:
		return v
	}
	return ""
}

// P1-T10: process-wide system alerts (UserID == "") fan out to every enabled
// Telegram config that opted into error notifications, repeats inside the
// cooldown are suppressed, runtime-risk alerts dedup per symbol|side, Binance
// 418/429 trips reach Telegram through the injected binancegate hook, and no
// secrets / signed URLs leak into the message text.
func TestSystemAndRuntimeRiskAlertsDeliverToEnabledTelegramAndDeduplicateWithinCooldown(t *testing.T) {
	stub := &stubBotAPI{}
	srv := httptest.NewServer(http.HandlerFunc(stub.handler))
	defer srv.Close()

	st, err := store.New(t.TempDir() + "/nofx.db")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cs := newTestCrypto(t)

	save := func(userID, chatID string, enabled, notifyErr bool) {
		t.Helper()
		enc, err := cs.EncryptForStorage("999:TESTTOKEN-"+userID, "telegram", userID)
		if err != nil {
			t.Fatalf("EncryptForStorage: %v", err)
		}
		if err := st.Telegram().Save(&store.TelegramNotifyConfig{
			UserID: userID, BotTokenEncrypted: enc, ChatID: chatID, Enabled: enabled,
			NotifyOpen: true, NotifyClose: true, NotifyBreaker: true, NotifyTraderError: notifyErr,
		}); err != nil {
			t.Fatalf("save telegram config: %v", err)
		}
	}
	save("owner", "4242", true, true)     // receives system alerts
	save("muted", "5353", true, false)    // enabled but error alerts switched off
	save("disabled", "6464", false, true) // notifications disabled entirely

	enabled, err := st.Telegram().ListEnabled()
	if err != nil || len(enabled) != 2 {
		t.Fatalf("ListEnabled: want 2 enabled rows, got %d (err=%v)", len(enabled), err)
	}

	clock := &fakeClock{now: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	d := notify.NewDispatcher(64)
	d.SetClock(clock.Now)
	d.Register(NewNotifierWithClient(st, cs, NewClient(srv.URL)))
	t.Cleanup(func() { d.Shutdown(2 * time.Second) })

	// --- 1. Ownerless system alert: occurrence #1 delivered immediately,
	// only to the enabled + NotifyTraderError chat; secrets sanitized.
	leaky := "GET https://fapi.binance.com/fapi/v1/openInterest?symbol=BTCUSDT&signature=deadbeef failed: " +
		"apiKey=AbCdEfGhIjKlMnOpQrStUvWxYz0123456789AbCdEfGhIjKlMnOpQrStUvWx0123 " +
		"signature=9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08 bot 123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsawQ"
	ev := notify.SystemAlert("localdata", notify.SeverityCritical,
		"board refresh (RefreshOnce) failed 3 consecutive cycles", leaky)
	if !d.EmitDedup("localdata:refresh", notify.DefaultAlertCooldown, ev) {
		t.Fatal("first occurrence must be emitted")
	}
	calls := waitForCalls(t, stub, 1)
	if got := chatIDOf(calls[0]); got != "4242" {
		t.Fatalf("system alert must go to the enabled owner chat 4242, got %q", got)
	}
	if !strings.HasSuffix(calls[0].Path, "/bot999:TESTTOKEN-owner/sendMessage") {
		t.Fatalf("system alert must use the owner's decrypted bot token, path=%s", calls[0].Path)
	}
	text := lastText(calls)
	if !strings.HasPrefix(text, "🚨 [NOFX SYSTEM ALERT] localdata: board refresh (RefreshOnce) failed 3 consecutive cycles") {
		t.Fatalf("unexpected system alert format: %q", text)
	}
	for _, secret := range []string{"https://", "fapi.binance.com", "deadbeef",
		"AbCdEfGhIjKlMnOpQrStUvWxYz0123456789", "9f86d081884c7d659a2feaa0c55ad015",
		"AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsawQ"} {
		if strings.Contains(text, secret) {
			t.Fatalf("system alert leaked %q: %q", secret, text)
		}
	}
	if !strings.Contains(text, "CRITICAL") {
		t.Fatalf("system alert should carry severity: %q", text)
	}

	// --- 2. Same key inside the cooldown: suppressed.
	clock.Advance(14 * time.Minute)
	if d.EmitDedup("localdata:refresh", notify.DefaultAlertCooldown, ev) {
		t.Fatal("repeat inside the 15m cooldown must be suppressed")
	}
	settle(t, stub, 1)
	if d.Suppressed() != 1 {
		t.Fatalf("expected 1 suppressed emit, got %d", d.Suppressed())
	}

	// --- 3. After the cooldown elapses the alert fires again.
	clock.Advance(2 * time.Minute)
	if !d.EmitDedup("localdata:refresh", notify.DefaultAlertCooldown, ev) {
		t.Fatal("alert must fire again once the cooldown elapsed")
	}
	waitForCalls(t, stub, 2)

	// --- 4. Ownerless non-system events are never broadcast.
	d.Emit(notify.Event{Kind: notify.KindTradeOpen, Symbol: "BTCUSDT"})
	settle(t, stub, 2)

	// --- 5. Runtime-risk alert routed to the trader owner, dedup per
	// symbol|side: same symbol|side suppressed, other side delivered.
	risk := func(side string) notify.Event {
		return notify.Event{
			Kind: notify.KindSystemAlert, UserID: "owner", TraderName: "BX",
			Severity: notify.SeverityCritical, Component: "trader-risk",
			Title:  "EMERGENCY CLOSE FAILED — position may still be open and UNPROTECTED",
			Symbol: "ETHUSDT", Side: side, Err: "residual LONG position remains after close attempt 3",
		}
	}
	if !d.EmitDedup("trader:bx:emergency_close_failed:ETHUSDT|LONG", notify.DefaultAlertCooldown, risk("LONG")) {
		t.Fatal("first runtime-risk alert must be emitted")
	}
	calls = waitForCalls(t, stub, 3)
	if txt := lastText(calls); !strings.Contains(txt, "trader-risk") || !strings.Contains(txt, "ETHUSDT LONG") || !strings.Contains(txt, "BX") {
		t.Fatalf("runtime-risk alert missing context: %q", txt)
	}
	if d.EmitDedup("trader:bx:emergency_close_failed:ETHUSDT|LONG", notify.DefaultAlertCooldown, risk("LONG")) {
		t.Fatal("same symbol|side inside cooldown must be suppressed")
	}
	if !d.EmitDedup("trader:bx:emergency_close_failed:ETHUSDT|SHORT", notify.DefaultAlertCooldown, risk("SHORT")) {
		t.Fatal("different side is a different dedup key")
	}
	waitForCalls(t, stub, 4)

	// Owner-scoped alert for a user with error alerts muted: dropped.
	d.Emit(notify.Event{Kind: notify.KindSystemAlert, UserID: "muted", Component: "trader-risk", Title: "x"})
	settle(t, stub, 4)

	// --- 6. Binance 418/429 through the injected binancegate hook.
	prev := binancegate.SetAlertHook(NewBinanceGateAlertHook(d))
	t.Cleanup(func() { binancegate.SetAlertHook(prev) })
	g := binancegate.New()
	now := clock.Now()
	g.Record418(now, "/fapi/v1/ticker/24hr", http.Header{}, "IP banned until 1765800000000")
	calls = waitForCalls(t, stub, 5)
	if txt := lastText(calls); !strings.Contains(txt, "binancegate") || !strings.Contains(txt, "418") || !strings.Contains(txt, "level 1") {
		t.Fatalf("418 alert missing context: %q", txt)
	}
	// A second 418 escalates the ban level -> alerts immediately again.
	g.Record418(now.Add(time.Second), "/fapi/v1/ticker/24hr", http.Header{}, "")
	calls = waitForCalls(t, stub, 6)
	if txt := lastText(calls); !strings.Contains(txt, "level 2") {
		t.Fatalf("escalated 418 alert should report level 2: %q", txt)
	}
	// 429: first alerts, repeat inside 15m is deduplicated.
	g.Record429(now, "/futures/data/openInterestHist", http.Header{}, "Too many requests")
	calls = waitForCalls(t, stub, 7)
	if txt := lastText(calls); !strings.Contains(txt, "429") || !strings.Contains(txt, "futures_data") {
		t.Fatalf("429 alert missing context: %q", txt)
	}
	g.Record429(now.Add(time.Minute), "/futures/data/openInterestHist", http.Header{}, "Too many requests")
	settle(t, stub, 7)

	// Every delivery went to the single enabled+opted-in chat.
	for i, c := range stub.snapshot() {
		if got := chatIDOf(c); got != "4242" {
			t.Fatalf("call %d delivered to %q, want only 4242", i, got)
		}
	}
}
