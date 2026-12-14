package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"nofx/crypto"
	"nofx/notify"
	"nofx/store"
)

// stubBotAPI records sendMessage calls and replies like the real Bot API.
type stubBotAPI struct {
	mu    sync.Mutex
	calls []stubCall
}

type stubCall struct {
	Path string
	Body map[string]interface{}
}

func (s *stubBotAPI) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var parsed map[string]interface{}
	_ = json.Unmarshal(body, &parsed)
	s.mu.Lock()
	s.calls = append(s.calls, stubCall{Path: r.URL.Path, Body: parsed})
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
}

func (s *stubBotAPI) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func TestClientSendMessageShape(t *testing.T) {
	stub := &stubBotAPI{}
	srv := httptest.NewServer(http.HandlerFunc(stub.handler))
	defer srv.Close()

	client := NewClient(srv.URL)
	ctx := context.Background()
	if err := client.SendMessage(ctx, "123456:ABC-DEF", "-1001234567890", "hello"); err != nil {
		t.Fatalf("SendMessage failed: %v", err)
	}
	if err := client.SendMessage(ctx, "123456:ABC-DEF", "@somechannel", "hi"); err != nil {
		t.Fatalf("SendMessage (channel) failed: %v", err)
	}
	if stub.count() != 2 {
		t.Fatalf("expected 2 stub calls, got %d", stub.count())
	}
	first := stub.calls[0]
	if first.Path != "/bot123456:ABC-DEF/sendMessage" {
		t.Fatalf("unexpected path: %s", first.Path)
	}
	if got, ok := first.Body["chat_id"].(float64); !ok || got != -1001234567890 {
		t.Fatalf("numeric chat id should be sent as a JSON number, got %#v", first.Body["chat_id"])
	}
	if first.Body["text"] != "hello" {
		t.Fatalf("unexpected text: %#v", first.Body["text"])
	}
	if got := stub.calls[1].Body["chat_id"]; got != "@somechannel" {
		t.Fatalf("channel chat id should stay a string, got %#v", got)
	}
}

// An unreachable Bot API endpoint must fail fast with an error — never
// hang — so notification delivery can never wedge the dispatcher.
func TestClientUnreachableEndpointFailsFast(t *testing.T) {
	// Port 1 on loopback is closed; connection refused is immediate.
	client := NewClient("http://127.0.0.1:1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	err := client.SendMessage(ctx, "123456:ABC", "42", "hello")
	if err == nil {
		t.Fatal("expected an error for an unreachable endpoint")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("unreachable endpoint took too long to fail: %v", elapsed)
	}
	if strings.Contains(err.Error(), "123456:ABC") {
		t.Fatalf("error must not leak the bot token: %v", err)
	}
}

func newTestCrypto(t *testing.T) *crypto.CryptoService {
	t.Helper()
	// CryptoService only needs the data key for Encrypt/DecryptFromStorage
	// in these tests; generate a throwaway RSA key for construction.
	key := generateRSAKeyPEM(t)
	dataKey, err := crypto.GenerateDataKey()
	if err != nil {
		t.Fatalf("GenerateDataKey: %v", err)
	}
	t.Setenv(crypto.EnvRSAPrivateKey, key)
	t.Setenv(crypto.EnvDataEncryptionKey, dataKey)
	cs, err := crypto.NewCryptoService()
	if err != nil {
		t.Fatalf("NewCryptoService: %v", err)
	}
	return cs
}

// The notifier delivers a formatted event to the configured chat via the
// stub, and stays silent when the config is disabled or the event type is
// switched off.
func TestNotifierDeliversAndRespectsSwitches(t *testing.T) {
	stub := &stubBotAPI{}
	srv := httptest.NewServer(http.HandlerFunc(stub.handler))
	defer srv.Close()

	st, err := store.New(t.TempDir() + "/nofx.db")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cs := newTestCrypto(t)
	const userID = "user-tg-1"
	enc, err := cs.EncryptForStorage("999:TESTTOKEN", "telegram", userID)
	if err != nil {
		t.Fatalf("EncryptForStorage: %v", err)
	}
	cfg := &store.TelegramNotifyConfig{
		UserID:            userID,
		BotTokenEncrypted: enc,
		ChatID:            "4242",
		Enabled:           true,
		NotifyOpen:        true,
		NotifyClose:       false, // close events switched off
		NotifyBreaker:     true,
		NotifyTraderError: true,
	}
	if err := st.Telegram().Save(cfg); err != nil {
		t.Fatalf("save telegram config: %v", err)
	}

	n := NewNotifierWithClient(st, cs, NewClient(srv.URL))
	n.Notify(notify.Event{Kind: notify.KindTradeOpen, UserID: userID, TraderName: "BX", Symbol: "BTCUSDT", Side: "LONG", Quantity: 0.5, Price: 100000, Leverage: 10})
	if stub.count() != 1 {
		t.Fatalf("expected 1 delivered message, got %d", stub.count())
	}
	if !strings.Contains(stub.calls[0].Body["text"].(string), "BTCUSDT") {
		t.Fatalf("open message should name the symbol: %v", stub.calls[0].Body["text"])
	}

	// Close event is switched off for this user.
	n.Notify(notify.Event{Kind: notify.KindTradeClose, UserID: userID, Symbol: "BTCUSDT", PnL: 12.5})
	if stub.count() != 1 {
		t.Fatalf("disabled event type must not be delivered, got %d calls", stub.count())
	}

	// Unknown user (no config) → silent no-op.
	n.Notify(notify.Event{Kind: notify.KindTradeOpen, UserID: "nobody", Symbol: "ETHUSDT"})
	if stub.count() != 1 {
		t.Fatalf("unconfigured user must not receive messages, got %d calls", stub.count())
	}
}

// With the Bot API down, Notify must return promptly (bounded by the send
// timeout context) and must not panic.
func TestNotifierOutageIsNonBlocking(t *testing.T) {
	st, err := store.New(t.TempDir() + "/nofx.db")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cs := newTestCrypto(t)
	const userID = "user-tg-2"
	enc, err := cs.EncryptForStorage("999:TESTTOKEN", "telegram", userID)
	if err != nil {
		t.Fatalf("EncryptForStorage: %v", err)
	}
	if err := st.Telegram().Save(&store.TelegramNotifyConfig{
		UserID: userID, BotTokenEncrypted: enc, ChatID: "1", Enabled: true,
		NotifyOpen: true, NotifyClose: true, NotifyBreaker: true, NotifyTraderError: true,
	}); err != nil {
		t.Fatalf("save telegram config: %v", err)
	}

	n := NewNotifierWithClient(st, cs, NewClient("http://127.0.0.1:1"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.Notify(notify.Event{Kind: notify.KindTradeOpen, UserID: userID, Symbol: "BTCUSDT"})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Notify blocked on an unreachable Telegram endpoint")
	}
}
