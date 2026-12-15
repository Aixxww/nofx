package store

import (
	"time"

	"gorm.io/gorm"
)

// TelegramNotifyConfig is one user's Telegram *notification* binding
// (P24b restore, notification subset only — no conversational bot).
// The bot token is stored encrypted at rest via the crypto service
// (AAD "telegram" + user id); it is never returned to clients in full.
type TelegramNotifyConfig struct {
	UserID            string    `gorm:"primaryKey" json:"-"`
	BotTokenEncrypted string    `gorm:"column:bot_token_encrypted;not null;default:''" json:"-"`
	ChatID            string    `gorm:"column:chat_id;not null;default:''" json:"chat_id"`
	Enabled   bool `gorm:"not null;default:false" json:"enabled"`
	// The notify_* switches intentionally carry NO gorm default: GORM
	// treats false as "unset" on insert and would substitute a
	// `default:true`, silently re-enabling a switch the user turned off.
	// The opt-out defaults (all on) are applied where a config is first
	// created (API handler) instead.
	NotifyOpen        bool      `gorm:"column:notify_open;not null" json:"notify_open"`
	NotifyClose       bool      `gorm:"column:notify_close;not null" json:"notify_close"`
	NotifyBreaker     bool      `gorm:"column:notify_breaker;not null" json:"notify_breaker"`
	NotifyTraderError bool      `gorm:"column:notify_trader_error;not null" json:"notify_trader_error"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

func (TelegramNotifyConfig) TableName() string { return "user_telegram_notify" }

// TelegramStore persists per-user Telegram notification configuration.
type TelegramStore struct{ db *gorm.DB }

func (s *TelegramStore) initTables() error { return s.db.AutoMigrate(&TelegramNotifyConfig{}) }

// Get returns the user's config, or (nil, nil) when none was ever saved.
func (s *TelegramStore) Get(userID string) (*TelegramNotifyConfig, error) {
	var cfg TelegramNotifyConfig
	err := s.db.Where("user_id = ?", userID).First(&cfg).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ListEnabled returns every config with notifications enabled (P1-T10:
// process-wide system alerts fan out to these; a single-user deployment
// has at most one row).
func (s *TelegramStore) ListEnabled() ([]TelegramNotifyConfig, error) {
	var cfgs []TelegramNotifyConfig
	if err := s.db.Where("enabled = ?", true).Order("user_id").Find(&cfgs).Error; err != nil {
		return nil, err
	}
	return cfgs, nil
}

func (s *TelegramStore) Save(cfg *TelegramNotifyConfig) error {
	return s.db.Save(cfg).Error
}
