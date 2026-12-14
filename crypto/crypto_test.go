package crypto_test

import (
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"nofx/crypto"
	"nofx/store"

	"github.com/joho/godotenv"
)

func mustTestRSAPrivateKey(t *testing.T) string {
	t.Helper()
	privPEM, _, err := crypto.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	return privPEM
}

func TestMustInitAndDataKeyRejectEnvExamplePlaceholders(t *testing.T) {
	privPEM := mustTestRSAPrivateKey(t)
	t.Setenv(crypto.EnvRSAPrivateKey, privPEM)
	t.Setenv(crypto.EnvAllowLegacyRawDataKey, "")

	envMap, err := godotenv.Read("../.env.example")
	if err != nil {
		t.Fatalf("read ../.env.example: %v", err)
	}
	exampleDataKey := envMap[crypto.EnvDataEncryptionKey]
	if exampleDataKey == "" {
		t.Fatalf("expected %s in .env.example", crypto.EnvDataEncryptionKey)
	}

	short16BBase64 := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	short16BHex := hex.EncodeToString([]byte("0123456789abcdef"))

	rejectedKeys := []struct {
		name  string
		value string
	}{
		{"env_example_placeholder", exampleDataKey},
		{"your_base64_placeholder", "your-base64-encoded-32-byte-key-0123456789"},
		{"change_this_placeholder", "0123456789abcdef-change-this-0123456789abcdef"},
		{"example_placeholder", "0123456789abcdef-example-key-0123456789abcdef"},
		{"your_key_placeholder", "YOUR_KEY_HERE_0123456789ABCDEF0123456789"},
		{"arbitrary_short_passphrase", "p24b-test-data-key"},
		{"arbitrary_non_encoded_passphrase", "not-base64-or-hex-because-of-hyphens!!"},
		{"under_32_raw_bytes_base64", short16BBase64},
		{"under_32_raw_bytes_hex", short16BHex},
	}

	for _, tc := range rejectedKeys {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(crypto.EnvDataEncryptionKey, tc.value)
			if _, err := crypto.NewCryptoService(); err == nil {
				t.Fatalf("expected NewCryptoService() to reject %s=%q", crypto.EnvDataEncryptionKey, tc.value)
			}
		})
	}

	// Valid 32-byte base64 key must pass.
	validBase64Key, err := crypto.GenerateDataKey()
	if err != nil {
		t.Fatalf("GenerateDataKey: %v", err)
	}
	t.Setenv(crypto.EnvDataEncryptionKey, validBase64Key)
	if _, err := crypto.NewCryptoService(); err != nil {
		t.Fatalf("expected valid 32-byte base64 key to pass, got: %v", err)
	}

	// Valid 32-byte hex key must also pass.
	validHexKey := hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	t.Setenv(crypto.EnvDataEncryptionKey, validHexKey)
	if _, err := crypto.NewCryptoService(); err != nil {
		t.Fatalf("expected valid 32-byte hex key to pass, got: %v", err)
	}
}

func TestEncryptedStringScanFailsClosedOnKeyMismatchAndCanaryDetectsWrongKey(t *testing.T) {
	privPEM := mustTestRSAPrivateKey(t)
	t.Setenv(crypto.EnvRSAPrivateKey, privPEM)
	t.Cleanup(func() {
		crypto.SetGlobalCryptoService(nil)
	})

	key1, err := crypto.GenerateDataKey()
	if err != nil {
		t.Fatalf("GenerateDataKey(1): %v", err)
	}
	key2, err := crypto.GenerateDataKey()
	if err != nil {
		t.Fatalf("GenerateDataKey(2): %v", err)
	}

	t.Setenv(crypto.EnvDataEncryptionKey, key1)
	cs1, err := crypto.NewCryptoService()
	if err != nil {
		t.Fatalf("NewCryptoService(1): %v", err)
	}

	t.Setenv(crypto.EnvDataEncryptionKey, key2)
	cs2, err := crypto.NewCryptoService()
	if err != nil {
		t.Fatalf("NewCryptoService(2): %v", err)
	}

	st, err := store.New(t.TempDir() + "/canary_scan.db")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// 1. Storage key canary: first boot initializes system_config['crypto.key_canary_v1'].
	if err := crypto.VerifyOrInitStorageCanary(st, cs1); err != nil {
		t.Fatalf("initial VerifyOrInitStorageCanary(cs1): %v", err)
	}
	storedCanary, err := st.GetSystemConfig(crypto.StorageCanaryConfigKey)
	if err != nil {
		t.Fatalf("GetSystemConfig(%s): %v", crypto.StorageCanaryConfigKey, err)
	}
	if !strings.HasPrefix(storedCanary, "ENC:v1:") {
		t.Fatalf("expected encrypted canary in system_config, got %q", storedCanary)
	}

	// Subsequent boot with the same key succeeds.
	if err := crypto.VerifyOrInitStorageCanary(st, cs1); err != nil {
		t.Fatalf("repeat VerifyOrInitStorageCanary(cs1): %v", err)
	}

	// Subsequent boot with a mismatched key fails fast.
	if err := crypto.VerifyOrInitStorageCanary(st, cs2); err == nil {
		t.Fatalf("expected VerifyOrInitStorageCanary(cs2) to fail on key mismatch")
	}

	// 2. EncryptedString.Scan: fail closed instead of silently assigning raw "ENC:v1:..." ciphertext.
	crypto.SetGlobalCryptoService(cs1)
	if err := st.Exchange().CreateLegacy("user-1", "ex-canary-1", "Binance Main", "binance", true, "real-binance-api-key", "real-binance-secret-key", false, "", "", "", ""); err != nil {
		t.Fatalf("create encrypted exchange: %v", err)
	}

	// Verify round-trip read succeeds under cs1.
	loadedOK, err := st.Exchange().GetByID("user-1", "ex-canary-1")
	if err != nil {
		t.Fatalf("GetByID under matching key cs1: %v", err)
	}
	if string(loadedOK.APIKey) != "real-binance-api-key" {
		t.Fatalf("decrypted APIKey = %q, want %q", loadedOK.APIKey, "real-binance-api-key")
	}

	// Swap globalCryptoService to wrong key cs2: both direct Scan() and GORM read MUST fail closed.
	crypto.SetGlobalCryptoService(cs2)
	cipherVal, err := cs1.EncryptForStorage("secret-payload")
	if err != nil {
		t.Fatalf("EncryptForStorage: %v", err)
	}
	var scanned crypto.EncryptedString
	scanErr := scanned.Scan(cipherVal)
	if scanErr == nil {
		t.Fatalf("expected EncryptedString.Scan to return error on key mismatch, got nil (value=%q)", scanned)
	}
	if !strings.Contains(scanErr.Error(), "decrypt EncryptedString failed (DATA_ENCRYPTION_KEY mismatch?)") {
		t.Fatalf("unexpected Scan error message: %v", scanErr)
	}
	if strings.HasPrefix(string(scanned), "ENC:v1:") {
		t.Fatalf("EncryptedString.Scan leaked raw ENC:v1: ciphertext on error: %q", scanned)
	}

	if wrongRead, err := st.Exchange().GetByID("user-1", "ex-canary-1"); err == nil {
		t.Fatalf("expected GORM read under mismatched key to fail closed, got APIKey=%q", wrongRead.APIKey)
	}
}
