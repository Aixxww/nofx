// Package telegram delivers NOFX event notifications to a user's own
// Telegram chat via a user-supplied bot (P24b restore — notification
// subset only; the conversational assistant is out of scope).
//
// Delivery is strictly fire-and-forget from the trading system's point of
// view: the Notifier is a notify.Sink invoked on the notify dispatcher's
// worker goroutine, every HTTP call carries a short timeout, and all
// failures are logged and swallowed.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the public Telegram Bot API endpoint. Tests and local
// stubs override it via the TELEGRAM_API_BASE_URL environment variable or
// by constructing a Client directly.
const DefaultBaseURL = "https://api.telegram.org"

// Client is a minimal Telegram Bot API client (sendMessage only).
type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient builds a client for the given Bot API base URL (no trailing
// slash). An empty baseURL selects DefaultBaseURL.
func NewClient(baseURL string) *Client {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: 10 * time.Second},
	}
}

// DefaultClient returns a client honoring the TELEGRAM_API_BASE_URL
// override (used to point the whole process at a local stub in tests).
func DefaultClient() *Client {
	return NewClient(os.Getenv("TELEGRAM_API_BASE_URL"))
}

// SendMessage posts one plain-text message to a chat. chatID is the raw
// string the user configured; numeric ids (including negative group ids)
// are sent as numbers, anything else (e.g. @channelusername) as a string.
func (c *Client) SendMessage(ctx context.Context, botToken, chatID, text string) error {
	if botToken == "" {
		return fmt.Errorf("telegram: empty bot token")
	}
	if strings.TrimSpace(chatID) == "" {
		return fmt.Errorf("telegram: empty chat id")
	}
	payload := map[string]interface{}{
		"text": text,
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(chatID), 10, 64); err == nil {
		payload["chat_id"] = n
	} else {
		payload["chat_id"] = chatID
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	url := c.baseURL + "/bot" + botToken + "/sendMessage"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		// P32/#117: this error is a *url.Error embedding the full
		// token-bearing URL — scrub it like the Do path below (the
		// error reaches logs and the telegram-test API response).
		return fmt.Errorf("telegram: build request failed: %s", scrubToken(err.Error(), botToken))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		// url.Error embeds the request URL — which contains the bot token.
		// Scrub it: errors from this client land in logs and API responses.
		return fmt.Errorf("telegram: send request failed: %s", scrubToken(err.Error(), botToken))
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var parsed struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(respBody, &parsed)
	if resp.StatusCode != http.StatusOK || !parsed.OK {
		desc := parsed.Description
		if desc == "" {
			desc = strings.TrimSpace(string(respBody))
		}
		return fmt.Errorf("telegram: send failed (HTTP %d): %s", resp.StatusCode, scrubToken(desc, botToken))
	}
	return nil
}

// scrubToken removes every occurrence of the bot token from s so client
// errors can be logged / returned without leaking the credential.
func scrubToken(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "•••")
}
