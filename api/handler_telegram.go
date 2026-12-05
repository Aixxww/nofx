package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"nofx/store"
	"nofx/telegram"

	"github.com/gin-gonic/gin"
)

// Telegram notification settings (P24b restore — notification subset only).
//
// The bot token is encrypted at rest with the crypto service (AAD
// "telegram" + user id) and NEVER returned in full: GET reports only
// has_token and a last-4 hint. On PUT, an empty bot_token means "keep the
// stored token"; the literal "__clear__" removes it.

// telegramTokenClearSentinel is the explicit "remove my token" value for
// the update payload (an empty string means "unchanged").
const telegramTokenClearSentinel = "__clear__"

type telegramConfigView struct {
	HasToken          bool   `json:"has_token"`
	TokenHint         string `json:"token_hint,omitempty"` // last 4 chars, display only
	ChatID            string `json:"chat_id"`
	Enabled           bool   `json:"enabled"`
	NotifyOpen        bool   `json:"notify_open"`
	NotifyClose       bool   `json:"notify_close"`
	NotifyBreaker     bool   `json:"notify_breaker"`
	NotifyTraderError bool   `json:"notify_trader_error"`
}

func (s *Server) telegramConfigView(userID string, cfg *store.TelegramNotifyConfig) telegramConfigView {
	view := telegramConfigView{
		NotifyOpen:        true,
		NotifyClose:       true,
		NotifyBreaker:     true,
		NotifyTraderError: true,
	}
	if cfg == nil {
		return view
	}
	view.ChatID = cfg.ChatID
	view.Enabled = cfg.Enabled
	view.NotifyOpen = cfg.NotifyOpen
	view.NotifyClose = cfg.NotifyClose
	view.NotifyBreaker = cfg.NotifyBreaker
	view.NotifyTraderError = cfg.NotifyTraderError
	if cfg.BotTokenEncrypted != "" {
		view.HasToken = true
		if token, err := s.cryptoHandler.cryptoService.DecryptFromStorage(cfg.BotTokenEncrypted, "telegram", userID); err == nil && len(token) >= 4 {
			view.TokenHint = "••••" + token[len(token)-4:]
		} else {
			view.TokenHint = "••••"
		}
	}
	return view
}

func (s *Server) handleGetTelegramConfig(c *gin.Context) {
	userID := c.GetString("user_id")
	cfg, err := s.store.Telegram().Get(userID)
	if err != nil {
		SafeInternalError(c, "Failed to load Telegram config", err)
		return
	}
	c.JSON(http.StatusOK, s.telegramConfigView(userID, cfg))
}

func (s *Server) handleUpdateTelegramConfig(c *gin.Context) {
	userID := c.GetString("user_id")
	var req struct {
		BotToken          *string `json:"bot_token"` // nil/"" = keep, "__clear__" = remove
		ChatID            *string `json:"chat_id"`
		Enabled           *bool   `json:"enabled"`
		NotifyOpen        *bool   `json:"notify_open"`
		NotifyClose       *bool   `json:"notify_close"`
		NotifyBreaker     *bool   `json:"notify_breaker"`
		NotifyTraderError *bool   `json:"notify_trader_error"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SafeBadRequest(c, "Invalid request parameters")
		return
	}

	cfg, err := s.store.Telegram().Get(userID)
	if err != nil {
		SafeInternalError(c, "Failed to load Telegram config", err)
		return
	}
	if cfg == nil {
		cfg = &store.TelegramNotifyConfig{
			UserID:            userID,
			NotifyOpen:        true,
			NotifyClose:       true,
			NotifyBreaker:     true,
			NotifyTraderError: true,
		}
	}

	if req.BotToken != nil {
		switch {
		case *req.BotToken == telegramTokenClearSentinel:
			cfg.BotTokenEncrypted = ""
		case strings.TrimSpace(*req.BotToken) != "":
			enc, err := s.cryptoHandler.cryptoService.EncryptForStorage(strings.TrimSpace(*req.BotToken), "telegram", userID)
			if err != nil {
				SafeInternalError(c, "Failed to protect bot token", err)
				return
			}
			cfg.BotTokenEncrypted = enc
		}
	}
	if req.ChatID != nil {
		cfg.ChatID = strings.TrimSpace(*req.ChatID)
	}
	if req.Enabled != nil {
		cfg.Enabled = *req.Enabled
	}
	if req.NotifyOpen != nil {
		cfg.NotifyOpen = *req.NotifyOpen
	}
	if req.NotifyClose != nil {
		cfg.NotifyClose = *req.NotifyClose
	}
	if req.NotifyBreaker != nil {
		cfg.NotifyBreaker = *req.NotifyBreaker
	}
	if req.NotifyTraderError != nil {
		cfg.NotifyTraderError = *req.NotifyTraderError
	}

	if err := s.store.Telegram().Save(cfg); err != nil {
		SafeInternalError(c, "Failed to save Telegram config", err)
		return
	}
	c.JSON(http.StatusOK, s.telegramConfigView(userID, cfg))
}

// handleTelegramTest sends a test message using the STORED configuration
// (the token the user already saved). It is user-initiated, so unlike event
// delivery it reports the real outcome synchronously.
func (s *Server) handleTelegramTest(c *gin.Context) {
	userID := c.GetString("user_id")
	cfg, err := s.store.Telegram().Get(userID)
	if err != nil {
		SafeInternalError(c, "Failed to load Telegram config", err)
		return
	}
	if cfg == nil || cfg.BotTokenEncrypted == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Save a bot token first"})
		return
	}
	if strings.TrimSpace(cfg.ChatID) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Save a chat ID first"})
		return
	}
	token, err := s.cryptoHandler.cryptoService.DecryptFromStorage(cfg.BotTokenEncrypted, "telegram", userID)
	if err != nil {
		SafeInternalError(c, "Failed to decrypt bot token", err)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	client := telegram.DefaultClient()
	if err := client.SendMessage(ctx, token, cfg.ChatID, "✅ NOFX 测试消息\nTelegram 通知已连通，交易事件将推送到这里。"); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Telegram delivery failed: " + err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Test message sent"})
}
