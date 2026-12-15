package telegram

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"nofx/crypto"
	"nofx/logger"
	"nofx/notify"
	"nofx/store"
)

// sendTimeout bounds a single delivery attempt. The notify dispatcher runs
// sinks serially, so a dead Telegram endpoint can delay the queue by at
// most this much per event — it can never block a trade path, because Emit
// itself is non-blocking.
const sendTimeout = 6 * time.Second

// Notifier is a notify.Sink that delivers events to the event owner's
// configured Telegram chat. Configuration is re-read from the store for
// every event, so settings changes take effect without a restart.
type Notifier struct {
	store  *store.Store
	crypto *crypto.CryptoService
	client *Client
}

// NewNotifier wires the notifier to the app store and crypto service.
// The client honors TELEGRAM_API_BASE_URL (local stub override).
func NewNotifier(st *store.Store, cryptoService *crypto.CryptoService) *Notifier {
	return &Notifier{store: st, crypto: cryptoService, client: DefaultClient()}
}

// NewNotifierWithClient is NewNotifier with an explicit API client
// (used by tests against a stub Bot API server).
func NewNotifierWithClient(st *store.Store, cryptoService *crypto.CryptoService, client *Client) *Notifier {
	return &Notifier{store: st, crypto: cryptoService, client: client}
}

// Notify implements notify.Sink. It never returns an error and never
// panics outward: every failure mode is logged and dropped.
func (n *Notifier) Notify(ev notify.Event) {
	if n == nil || n.store == nil {
		return
	}
	if ev.UserID == "" {
		// P1-T10: process-wide system alerts have no owner; fan out to
		// every enabled chat that opted into error notifications. Any
		// other ownerless event stays dropped (never broadcast trade data).
		if ev.Kind == notify.KindSystemAlert {
			n.broadcastSystemAlert(ev)
		}
		return
	}
	cfg, err := n.store.Telegram().Get(ev.UserID)
	if err != nil {
		logger.Warnf("telegram notify: failed to load config for user %s: %v", ev.UserID, err)
		return
	}
	if cfg == nil || !cfg.Enabled || cfg.BotTokenEncrypted == "" || strings.TrimSpace(cfg.ChatID) == "" {
		return
	}
	if !eventEnabled(cfg, ev.Kind) {
		return
	}
	if n.crypto == nil {
		logger.Warnf("telegram notify: crypto service unavailable, dropping %s event", ev.Kind)
		return
	}
	token, err := n.crypto.DecryptFromStorage(cfg.BotTokenEncrypted, "telegram", ev.UserID)
	if err != nil {
		logger.Warnf("telegram notify: failed to decrypt bot token for user %s: %v", ev.UserID, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	if err := n.client.SendMessage(ctx, token, cfg.ChatID, FormatEvent(ev)); err != nil {
		logger.Warnf("telegram notify: delivery failed (kind=%s): %v", ev.Kind, err)
	}
}

// broadcastSystemAlert delivers an ownerless KindSystemAlert to every
// enabled config with NotifyTraderError on (single-user deployment = 1 chat).
func (n *Notifier) broadcastSystemAlert(ev notify.Event) {
	cfgs, err := n.store.Telegram().ListEnabled()
	if err != nil {
		logger.Warnf("telegram notify: failed to list enabled configs for system alert: %v", err)
		return
	}
	if len(cfgs) == 0 {
		return
	}
	if n.crypto == nil {
		logger.Warnf("telegram notify: crypto service unavailable, dropping %s event", ev.Kind)
		return
	}
	text := FormatEvent(ev)
	for i := range cfgs {
		cfg := &cfgs[i]
		if !cfg.Enabled || !cfg.NotifyTraderError || cfg.BotTokenEncrypted == "" || strings.TrimSpace(cfg.ChatID) == "" {
			continue
		}
		token, err := n.crypto.DecryptFromStorage(cfg.BotTokenEncrypted, "telegram", cfg.UserID)
		if err != nil {
			logger.Warnf("telegram notify: failed to decrypt bot token for user %s: %v", cfg.UserID, err)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
		if err := n.client.SendMessage(ctx, token, cfg.ChatID, text); err != nil {
			logger.Warnf("telegram notify: system alert delivery failed (component=%s): %v", ev.Component, err)
		}
		cancel()
	}
}

func eventEnabled(cfg *store.TelegramNotifyConfig, kind notify.Kind) bool {
	switch kind {
	case notify.KindTradeOpen:
		return cfg.NotifyOpen
	case notify.KindTradeClose:
		return cfg.NotifyClose
	case notify.KindBreakerTripped:
		return cfg.NotifyBreaker
	case notify.KindTraderError, notify.KindSystemAlert:
		// System / runtime-risk alerts share the trader-error switch.
		return cfg.NotifyTraderError
	}
	return false
}

// telegramMaxMessage is Telegram's hard message-length limit;
// longer messages are rejected by the API and the notification is
// lost (P32/#118).
const telegramMaxMessage = 4096

// maxFreeText caps one free-text field (error / reason) inside a
// formatted event.
const maxFreeText = 500

var urlLikePattern = regexp.MustCompile(`(?i)(?:https?|wss?)://\S+`)

// secretParamPattern matches query-string / key=value credentials that can
// leak into exchange error strings even without a full URL (P1-T10).
var secretParamPattern = regexp.MustCompile(`(?i)\b(signature|api[_-]?key|apikey|secret|token|listenkey|passphrase|x-mbx-apikey|authorization)\s*[=:]\s*"?[^\s&",}]+`)

// telegramBotTokenPattern matches a raw Telegram bot token ("<id>:<35 chars>").
var telegramBotTokenPattern = regexp.MustCompile(`\b\d{6,12}:[A-Za-z0-9_-]{30,}\b`)

// longOpaquePattern matches long opaque alphanumeric runs (exchange API keys,
// HMAC hex signatures) which never carry useful diagnostic information.
var longOpaquePattern = regexp.MustCompile(`\b[A-Za-z0-9]{40,}\b`)

// sanitizeFreeText prepares an unbounded, unsanitized string (an
// exchange/HTTP error, a close reason) for forwarding to Telegram
// (P32/#118): URLs — which can carry signatures and account details —
// are redacted, control characters are stripped, and the text is
// length-capped.
func sanitizeFreeText(s string) string {
	s = urlLikePattern.ReplaceAllString(s, "[url]")
	s = secretParamPattern.ReplaceAllString(s, "$1=[redacted]")
	s = telegramBotTokenPattern.ReplaceAllString(s, "[redacted]")
	s = longOpaquePattern.ReplaceAllString(s, "[redacted]")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if runes := []rune(s); len(runes) > maxFreeText {
		s = string(runes[:maxFreeText]) + "…"
	}
	return s
}

// capMessage truncates a rendered message to Telegram's limit.
func capMessage(s string) string {
	if runes := []rune(s); len(runes) > telegramMaxMessage {
		return string(runes[:telegramMaxMessage-1]) + "…"
	}
	return s
}

// formatSystemAlert renders a KindSystemAlert as
// "🚨 [NOFX SYSTEM ALERT] <Component>: <Title/Err>" plus optional context.
// Every free-text field is sanitized.
func formatSystemAlert(ev notify.Event, trader string) string {
	component := sanitizeFreeText(strings.TrimSpace(ev.Component))
	if component == "" {
		component = "system"
	}
	headline := strings.TrimSpace(ev.Title)
	detail := strings.TrimSpace(ev.Err)
	if headline == "" {
		headline, detail = detail, ""
	}
	if headline == "" {
		headline = "alert"
	}
	msg := fmt.Sprintf("🚨 [NOFX SYSTEM ALERT] %s: %s", component, sanitizeFreeText(headline))
	if sev := strings.TrimSpace(ev.Severity); sev != "" {
		msg += "\nSeverity: " + strings.ToUpper(sanitizeFreeText(sev))
	}
	if trader != "" {
		msg += "\nTrader: " + sanitizeFreeText(trader)
	}
	if ev.Symbol != "" {
		sym := ev.Symbol
		if ev.Side != "" {
			sym += " " + ev.Side
		}
		msg += "\nSymbol: " + sanitizeFreeText(sym)
	}
	if detail != "" {
		msg += "\n" + sanitizeFreeText(detail)
	}
	if ev.Reason != "" {
		msg += "\nContext: " + sanitizeFreeText(ev.Reason)
	}
	if !ev.At.IsZero() {
		msg += "\nAt: " + ev.At.UTC().Format(time.RFC3339)
	}
	return msg
}

// FormatEvent renders an event as a compact plain-text Telegram message.
func FormatEvent(ev notify.Event) string {
	trader := ev.TraderName
	if trader == "" {
		trader = ev.TraderID
	}
	var msg string
	switch ev.Kind {
	case notify.KindTradeOpen:
		msg = fmt.Sprintf("📈 NOFX 开仓\n交易员: %s\n标的: %s %s %dx\n数量: %.6f @ %.4f",
			trader, ev.Symbol, ev.Side, ev.Leverage, ev.Quantity, ev.Price)
	case notify.KindTradeClose:
		sign := ""
		if ev.PnL > 0 {
			sign = "+"
		}
		msg = fmt.Sprintf("🏁 NOFX 平仓\n交易员: %s\n标的: %s %s\n入场 %.4f → 出场 %.4f\n盈亏: %s%.2f (手续费 %.4f)",
			trader, ev.Symbol, ev.Side, ev.EntryPrice, ev.Price, sign, ev.PnL, ev.Fee)
		if ev.Reason != "" {
			msg += "\n原因: " + sanitizeFreeText(ev.Reason)
		}
	case notify.KindBreakerTripped:
		msg = fmt.Sprintf("🛑 NOFX 日亏损熔断触发\n交易员: %s\n当日亏损 %.2f%% 已达上限 %.2f%%\n日初权益 %.2f → 当前 %.2f\n新开仓已阻断至下一个 UTC 日（平仓与保护不受影响）",
			trader, ev.LossPct, ev.LimitPct, ev.DayStartEquity, ev.CurrentEquity)
	case notify.KindTraderError:
		msg = fmt.Sprintf("⚠️ NOFX 交易员异常\n交易员: %s\n%s", trader, sanitizeFreeText(ev.Err))
	case notify.KindSystemAlert:
		msg = formatSystemAlert(ev, trader)
	default:
		msg = fmt.Sprintf("NOFX 通知: %s", ev.Kind)
	}
	return capMessage(msg)
}
