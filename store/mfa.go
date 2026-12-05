package store

import (
	"time"

	"gorm.io/gorm"
)

// MFAConfig holds the encrypted TOTP credential for one user. Recovery codes
// are bcrypt hashes serialized as JSON; plaintext codes are never persisted.
// Restored in P24b from the AiT implementation (upstream Nofx deleted its
// OTP/MFA stack in 73f1fe10).
type MFAConfig struct {
	UserID            string    `gorm:"primaryKey"`
	SecretEncrypted   string    `gorm:"column:secret_encrypted;not null"`
	RecoveryCodesJSON string    `gorm:"column:recovery_codes_json;not null"`
	Enabled           bool      `gorm:"not null;default:false"`
	EnabledAt         time.Time `gorm:"not null"`
	// PendingSecretEncrypted holds the server-generated secret of an
	// enrollment that setup issued but enable has not confirmed yet
	// (P26, M3a). The client never supplies a secret; enable consumes
	// this value and Activate clears it.
	PendingSecretEncrypted string `gorm:"column:pending_secret_encrypted;not null;default:''"`
	// LastTOTPStep is the highest TOTP step counter ever accepted for
	// this user; codes at or below it are replays and rejected
	// (RFC 6238 §5.2, P26, M3d).
	LastTOTPStep int64 `gorm:"column:last_totp_step;not null;default:0"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

func (MFAConfig) TableName() string { return "user_mfa" }

// MFAStore persists per-user MFA configuration.
type MFAStore struct{ db *gorm.DB }

func (s *MFAStore) initTables() error { return s.db.AutoMigrate(&MFAConfig{}) }

func (s *MFAStore) Get(userID string) (*MFAConfig, error) {
	var item MFAConfig
	if err := s.db.Where("user_id = ?", userID).First(&item).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *MFAStore) Save(item *MFAConfig) error { return s.db.Save(item).Error }

// SavePending records the server-generated secret of an in-progress
// enrollment (P26, M3a). It touches ONLY the pending column, so calling
// setup can never disturb an active enrollment.
func (s *MFAStore) SavePending(userID, encSecret string) error {
	res := s.db.Model(&MFAConfig{}).Where("user_id = ?", userID).
		Update("pending_secret_encrypted", encSecret)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 1 {
		return nil
	}
	return s.db.Create(&MFAConfig{UserID: userID, PendingSecretEncrypted: encSecret}).Error
}

// Activate atomically promotes a pending enrollment to enabled. The
// update only lands if the pending secret is still exactly the verified
// one and MFA is not already enabled — a concurrent Disable wipes the
// pending secret, which makes this update miss instead of resurrecting
// the enrollment from a stale read (P26, M3a/M3c). Reports whether the
// row was actually updated.
func (s *MFAStore) Activate(userID, expectedPendingEnc, recoveryJSON string, enabledAt time.Time, lastStep int64) (bool, error) {
	res := s.db.Model(&MFAConfig{}).
		Where("user_id = ? AND pending_secret_encrypted = ? AND enabled = ?", userID, expectedPendingEnc, false).
		Updates(map[string]interface{}{
			"secret_encrypted":         expectedPendingEnc,
			"pending_secret_encrypted": "",
			"recovery_codes_json":      recoveryJSON,
			"enabled":                  true,
			"enabled_at":               enabledAt,
			"last_totp_step":           lastStep,
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// ConsumeRecoveryCodes atomically replaces the stored recovery-code
// hash list, but only if it still equals expectedJSON (compare-and-swap,
// P26, M3c). A concurrent consume or Disable changes the stored value
// first and makes this call report false — the caller must then fail
// the login instead of honoring an already-spent code. A database error
// is returned, never swallowed.
func (s *MFAStore) ConsumeRecoveryCodes(userID, expectedJSON, newJSON string) (bool, error) {
	res := s.db.Model(&MFAConfig{}).
		Where("user_id = ? AND recovery_codes_json = ?", userID, expectedJSON).
		Update("recovery_codes_json", newJSON)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// AdvanceTOTPStep records an accepted TOTP step, but only if it is
// newer than every step accepted before (P26, M3d). Reports false when
// the code's step was already consumed — by this or a concurrent
// request — making the code a replay.
func (s *MFAStore) AdvanceTOTPStep(userID string, step int64) (bool, error) {
	res := s.db.Model(&MFAConfig{}).
		Where("user_id = ? AND last_totp_step < ?", userID, step).
		Update("last_totp_step", step)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// Disable turns MFA off and wipes the stored secret and recovery-code hashes,
// so a later re-enrollment always starts from a fresh secret.
func (s *MFAStore) Disable(userID string) error {
	return s.db.Model(&MFAConfig{}).Where("user_id = ?", userID).Updates(map[string]interface{}{
		"enabled":                  false,
		"secret_encrypted":         "",
		"pending_secret_encrypted": "",
		"recovery_codes_json":      "",
		"last_totp_step":           0,
		"enabled_at":               time.Time{},
	}).Error
}
