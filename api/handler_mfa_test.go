package api

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nofx/auth"
	"nofx/crypto"
	"nofx/store"

	"github.com/gin-gonic/gin"
)

// --- shared P24b test scaffolding -------------------------------------------

func newP24bTestServer(t *testing.T) *Server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	auth.SetJWTSecret("p24b-test-jwt-secret")

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	t.Setenv(crypto.EnvRSAPrivateKey, string(pemBytes))
	t.Setenv(crypto.EnvDataEncryptionKey, "p24b-test-data-key")
	cs, err := crypto.NewCryptoService()
	if err != nil {
		t.Fatalf("NewCryptoService: %v", err)
	}

	st, err := store.New(t.TempDir() + "/nofx.db")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &Server{store: st, cryptoHandler: NewCryptoHandler(cs)}
}

// callP24bHandler invokes a gin handler directly with a JSON body and
// optional context values / path params, returning status + decoded body.
func callP24bHandler(t *testing.T, h gin.HandlerFunc, body interface{}, ctxVals map[string]interface{}, params gin.Params) (int, map[string]interface{}) {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	c.Params = params
	for k, v := range ctxVals {
		c.Set(k, v)
	}
	h(c)
	var out map[string]interface{}
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode response %q: %v", rec.Body.String(), err)
		}
	}
	return rec.Code, out
}

func createP24bUser(t *testing.T, s *Server, id, email, password string) {
	t.Helper()
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if err := s.store.User().Create(&store.User{ID: id, Email: email, PasswordHash: hash}); err != nil {
		t.Fatalf("create user: %v", err)
	}
}

func currentTOTP(t *testing.T, secret string) string {
	t.Helper()
	code, err := totpCodeAt(secret, uint64(time.Now().Unix()/30))
	if err != nil {
		t.Fatalf("totpCodeAt: %v", err)
	}
	return code
}

func wrongTOTP(t *testing.T, secret string) string {
	t.Helper()
	valid := currentTOTP(t, secret)
	if valid != "000000" {
		return "000000"
	}
	return "999999"
}

// --- TOTP core ---------------------------------------------------------------

// RFC 6238 Appendix B test vectors (SHA-1, secret "12345678901234567890").
// The expected values were cross-verified against an independent Python
// HMAC-SHA1 implementation; all six agree (four also match the RFC table
// as commonly reproduced).
func TestTOTPRFC6238Vectors(t *testing.T) {
	const secret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" // base32 of the RFC seed
	vectors := []struct {
		unix int64
		code string // 6-digit truncation of the 8-digit value
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
		{20000000000, "353130"},
	}
	for _, v := range vectors {
		at := time.Unix(v.unix, 0).UTC()
		got, err := totpCodeAt(secret, uint64(at.Unix()/30))
		if err != nil {
			t.Fatalf("totpCodeAt(%d): %v", v.unix, err)
		}
		if got != v.code {
			t.Errorf("T=%d: got %s, want %s", v.unix, got, v.code)
		}
		if !validTOTP(secret, v.code, at) {
			t.Errorf("T=%d: validTOTP rejected the RFC code", v.unix)
		}
	}
	// A code from a distant window must not validate.
	if validTOTP(secret, "287082", time.Unix(1234567890, 0).UTC()) {
		t.Error("validTOTP accepted a code far outside the ±1 step window")
	}
	if validTOTP(secret, "12345", time.Now()) {
		t.Error("validTOTP accepted a 5-digit code")
	}
}

// --- Full MFA flow -----------------------------------------------------------

func TestMFAFullFlow(t *testing.T) {
	s := newP24bTestServer(t)
	const (
		userID   = "user-mfa-1"
		email    = "mfa@example.com"
		password = "correct horse battery"
	)
	createP24bUser(t, s, userID, email, password)
	authCtx := map[string]interface{}{"user_id": userID, "email": email}

	login := func() (int, map[string]interface{}) {
		return callP24bHandler(t, s.handleLogin, map[string]string{"email": email, "password": password}, nil, nil)
	}

	// 1. Before enrollment, login is direct (no MFA prompt) — the
	//    deploy-safety property for existing accounts.
	code, resp := login()
	if code != http.StatusOK || resp["token"] == nil || resp["mfa_required"] != nil {
		t.Fatalf("pre-enrollment login: got %d %v", code, resp)
	}

	// 2. Status reports disabled.
	code, resp = callP24bHandler(t, s.handleMFAStatus, nil, authCtx, nil)
	if code != http.StatusOK || resp["enabled"] != false {
		t.Fatalf("status before setup: got %d %v", code, resp)
	}

	// 3. Setup issues a secret; enabling with a wrong code fails.
	code, resp = callP24bHandler(t, s.handleMFASetup, nil, authCtx, nil)
	if code != http.StatusOK {
		t.Fatalf("setup: got %d %v", code, resp)
	}
	secret, _ := resp["secret"].(string)
	if secret == "" {
		t.Fatal("setup returned no secret")
	}
	if uri, _ := resp["otpauth_uri"].(string); uri == "" {
		t.Fatal("setup returned no otpauth uri")
	}
	code, _ = callP24bHandler(t, s.handleMFAEnable, map[string]string{"secret": secret, "code": wrongTOTP(t, secret)}, authCtx, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("enable with wrong code: got %d, want 400", code)
	}

	// 4. Enable with the correct code → recovery codes issued once.
	code, resp = callP24bHandler(t, s.handleMFAEnable, map[string]string{"secret": secret, "code": currentTOTP(t, secret)}, authCtx, nil)
	if code != http.StatusOK {
		t.Fatalf("enable: got %d %v", code, resp)
	}
	rawCodes, _ := resp["recovery_codes"].([]interface{})
	if len(rawCodes) != 10 {
		t.Fatalf("expected 10 recovery codes, got %d", len(rawCodes))
	}
	recoveryCode, _ := rawCodes[0].(string)

	code, resp = callP24bHandler(t, s.handleMFAStatus, nil, authCtx, nil)
	if code != http.StatusOK || resp["enabled"] != true {
		t.Fatalf("status after enable: got %d %v", code, resp)
	}

	// 5. Login now requires the second factor.
	code, resp = login()
	if code != http.StatusAccepted || resp["mfa_required"] != true {
		t.Fatalf("login with MFA on: got %d %v", code, resp)
	}
	mfaToken, _ := resp["mfa_token"].(string)
	if mfaToken == "" {
		t.Fatal("login returned no mfa_token")
	}

	// 6. Wrong code → 401 invalid_code, challenge survives for a retry.
	code, resp = callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": wrongTOTP(t, secret)}, nil, nil)
	if code != http.StatusUnauthorized || resp["reason"] != "invalid_code" || resp["attempts_left"] != float64(4) {
		t.Fatalf("verify wrong code: got %d %v", code, resp)
	}

	// 7. Correct code → session token; the challenge is single-use.
	code, resp = callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": currentTOTP(t, secret)}, nil, nil)
	if code != http.StatusOK || resp["token"] == nil {
		t.Fatalf("verify correct code: got %d %v", code, resp)
	}
	code, resp = callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": currentTOTP(t, secret)}, nil, nil)
	if code != http.StatusUnauthorized || resp["reason"] != "expired" {
		t.Fatalf("verify replayed challenge: got %d %v", code, resp)
	}

	// 8. Recovery code works exactly once.
	code, resp = login()
	mfaToken, _ = resp["mfa_token"].(string)
	code, resp = callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": recoveryCode}, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("verify recovery code: got %d %v", code, resp)
	}
	code, resp = login()
	mfaToken, _ = resp["mfa_token"].(string)
	code, resp = callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": recoveryCode}, nil, nil)
	if code != http.StatusUnauthorized || resp["reason"] != "invalid_code" {
		t.Fatalf("verify reused recovery code: got %d %v", code, resp)
	}

	// 9. Five wrong codes exhaust the challenge (brute-force cap). The
	//    reused-recovery-code attempt above already consumed attempt #1 on
	//    this challenge, so three more 401s precede the 429.
	for i := 0; i < 3; i++ {
		code, _ = callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": wrongTOTP(t, secret)}, nil, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("wrong code %d: got %d, want 401", i+2, code)
		}
	}
	code, resp = callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": wrongTOTP(t, secret)}, nil, nil)
	if code != http.StatusTooManyRequests || resp["reason"] != "too_many_attempts" {
		t.Fatalf("fifth wrong code on the challenge: got %d %v", code, resp)
	}

	// 10. Disable requires a valid code; afterwards login is direct again.
	code, _ = callP24bHandler(t, s.handleMFADisable, map[string]string{"code": wrongTOTP(t, secret)}, authCtx, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("disable with wrong code: got %d, want 400", code)
	}
	code, _ = callP24bHandler(t, s.handleMFADisable, map[string]string{"code": currentTOTP(t, secret)}, authCtx, nil)
	if code != http.StatusOK {
		t.Fatalf("disable: got %d", code)
	}
	code, resp = login()
	if code != http.StatusOK || resp["mfa_required"] != nil {
		t.Fatalf("login after disable: got %d %v", code, resp)
	}
}
