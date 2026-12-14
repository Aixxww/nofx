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
	"sync"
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
	dataKey, err := crypto.GenerateDataKey()
	if err != nil {
		t.Fatalf("GenerateDataKey: %v", err)
	}
	t.Setenv(crypto.EnvRSAPrivateKey, string(pemBytes))
	t.Setenv(crypto.EnvDataEncryptionKey, dataKey)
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

// nextStepTOTP returns the code for the step AFTER the current one. It
// is inside the ±1 acceptance window, and — unlike the current step's
// code — it has not been consumed by an enrollment confirmation, so a
// post-enable login can use it (P26, M3d one-use semantics).
func nextStepTOTP(t *testing.T, secret string) string {
	t.Helper()
	code, err := totpCodeAt(secret, uint64(time.Now().Unix()/30)+1)
	if err != nil {
		t.Fatalf("totpCodeAt(next): %v", err)
	}
	return code
}

// waitForFreshTOTPStep sleeps until the next 30s step boundary (plus a
// small margin). One-use step semantics (P32/#13) mean that once the
// enable step N and the login step N+1 are consumed, NO code inside
// the current ±1 window can ever advance the CAS again — a further
// consumer (e.g. a successful disable) must wait for a fresh step,
// exactly like a real user waiting for their authenticator to roll.
func waitForFreshTOTPStep(t *testing.T) {
	t.Helper()
	now := time.Now()
	next := time.Unix((now.Unix()/30+1)*30, 0).Add(300 * time.Millisecond)
	time.Sleep(time.Until(next))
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
	code, _ = callP24bHandler(t, s.handleMFAEnable, map[string]string{"code": wrongTOTP(t, secret), "password": password}, authCtx, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("enable with wrong code: got %d, want 400", code)
	}

	// 4. Enable with the correct code → recovery codes issued once.
	code, resp = callP24bHandler(t, s.handleMFAEnable, map[string]string{"code": currentTOTP(t, secret), "password": password}, authCtx, nil)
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

	// 7. Correct code → session token; the challenge is single-use. The
	//    code belongs to the NEXT step: the enrollment confirmation
	//    already consumed the current step's code (P26, M3d).
	code, resp = callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": nextStepTOTP(t, secret)}, nil, nil)
	if code != http.StatusOK || resp["token"] == nil {
		t.Fatalf("verify correct code: got %d %v", code, resp)
	}
	code, resp = callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": nextStepTOTP(t, secret)}, nil, nil)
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

	// 10. Disable requires password re-authentication AND a fresh
	// TOTP code (P32/#13); afterwards login is direct again.
	code, _ = callP24bHandler(t, s.handleMFADisable, map[string]string{"code": wrongTOTP(t, secret), "password": password}, authCtx, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("disable with wrong code: got %d, want 400", code)
	}
	code, _ = callP24bHandler(t, s.handleMFADisable, map[string]string{"code": currentTOTP(t, secret), "password": "not the password"}, authCtx, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("disable with wrong password: got %d, want 401", code)
	}
	// The successful disable must wait for a FRESH step: enable
	// consumed step N and login verify consumed N+1, and P32/#13
	// codes are one-use across endpoints (monotone CAS) — no code in
	// the then-current window can ever succeed again. After the
	// roll, nextStepTOTP is unconsumed and inside the window.
	waitForFreshTOTPStep(t)
	code, _ = callP24bHandler(t, s.handleMFADisable, map[string]string{"code": nextStepTOTP(t, secret), "password": password}, authCtx, nil)
	if code != http.StatusOK {
		t.Fatalf("disable: got %d", code)
	}
	code, resp = login()
	if code != http.StatusOK || resp["mfa_required"] != nil {
		t.Fatalf("login after disable: got %d %v", code, resp)
	}
}

// --- P26 hardening -----------------------------------------------------------

// enrollP26 runs setup+enable for a fresh user and returns the
// server-issued secret and the recovery codes.
func enrollP26(t *testing.T, s *Server, userID, email, password string) (string, []string) {
	t.Helper()
	createP24bUser(t, s, userID, email, password)
	authCtx := map[string]interface{}{"user_id": userID, "email": email}
	code, resp := callP24bHandler(t, s.handleMFASetup, nil, authCtx, nil)
	if code != http.StatusOK {
		t.Fatalf("setup: got %d %v", code, resp)
	}
	secret, _ := resp["secret"].(string)
	code, resp = callP24bHandler(t, s.handleMFAEnable, map[string]string{"code": currentTOTP(t, secret), "password": password}, authCtx, nil)
	if code != http.StatusOK {
		t.Fatalf("enable: got %d %v", code, resp)
	}
	rawCodes, _ := resp["recovery_codes"].([]interface{})
	codes := make([]string, 0, len(rawCodes))
	for _, rc := range rawCodes {
		if str, ok := rc.(string); ok {
			codes = append(codes, str)
		}
	}
	return secret, codes
}

func loginChallenge(t *testing.T, s *Server, email, password string) string {
	t.Helper()
	code, resp := callP24bHandler(t, s.handleLogin, map[string]string{"email": email, "password": password}, nil, nil)
	if code != http.StatusAccepted {
		t.Fatalf("login: got %d %v, want 202 MFA challenge", code, resp)
	}
	token, _ := resp["mfa_token"].(string)
	if token == "" {
		t.Fatal("login returned no mfa_token")
	}
	return token
}

// M3a: enable consumes the SERVER-side pending secret, demands the
// password, and can never overwrite an existing enrollment.
func TestMFAEnableHardening(t *testing.T) {
	s := newP24bTestServer(t)
	const (
		userID   = "user-mfa-hard"
		email    = "hard@example.com"
		password = "hard password 123"
	)
	createP24bUser(t, s, userID, email, password)
	authCtx := map[string]interface{}{"user_id": userID, "email": email}

	// Enable without setup → refused (no pending enrollment).
	code, _ := callP24bHandler(t, s.handleMFAEnable, map[string]string{"code": "123456", "password": password}, authCtx, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("enable without setup: got %d, want 400", code)
	}

	// Setup issues the server-side secret.
	code, resp := callP24bHandler(t, s.handleMFASetup, nil, authCtx, nil)
	if code != http.StatusOK {
		t.Fatalf("setup: got %d %v", code, resp)
	}
	serverSecret, _ := resp["secret"].(string)
	if serverSecret == "" {
		t.Fatal("setup returned no secret")
	}

	// Wrong password → refused even with a valid code.
	code, _ = callP24bHandler(t, s.handleMFAEnable, map[string]string{"code": currentTOTP(t, serverSecret), "password": "wrong password"}, authCtx, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("enable with wrong password: got %d, want 401", code)
	}

	// A code computed for an ATTACKER-chosen secret must not enable:
	// the client-supplied secret is ignored entirely.
	attackerSecret, err := newMFASecret()
	if err != nil {
		t.Fatalf("newMFASecret: %v", err)
	}
	code, _ = callP24bHandler(t, s.handleMFAEnable, map[string]string{"secret": attackerSecret, "code": currentTOTP(t, attackerSecret), "password": password}, authCtx, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("enable with attacker secret: got %d, want 400", code)
	}
	code, resp = callP24bHandler(t, s.handleMFAStatus, nil, authCtx, nil)
	if code != http.StatusOK || resp["enabled"] != false {
		t.Fatalf("MFA must still be off after attacker-secret attempt: %d %v", code, resp)
	}

	// Correct code + password against the server secret → enabled.
	code, resp = callP24bHandler(t, s.handleMFAEnable, map[string]string{"code": currentTOTP(t, serverSecret), "password": password}, authCtx, nil)
	if code != http.StatusOK {
		t.Fatalf("enable: got %d %v", code, resp)
	}

	// Once enabled, neither a fresh setup nor another enable may
	// overwrite the enrollment (the pre-P26 takeover path).
	code, _ = callP24bHandler(t, s.handleMFASetup, nil, authCtx, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("setup while enabled: got %d, want 400", code)
	}
	code, _ = callP24bHandler(t, s.handleMFAEnable, map[string]string{"code": currentTOTP(t, serverSecret), "password": password}, authCtx, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("enable while enabled: got %d, want 400", code)
	}

	// The stored secret is the server-issued one: a login challenge
	// verifies against it.
	mfaToken := loginChallenge(t, s, email, password)
	code, resp = callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": nextStepTOTP(t, serverSecret)}, nil, nil)
	if code != http.StatusOK || resp["token"] == nil {
		t.Fatalf("login verify with server secret: got %d %v", code, resp)
	}
}

// M3d: a TOTP code is single-use — replaying the very same code on a
// fresh challenge is rejected even inside its validity window.
func TestMFATOTPReuseRejected(t *testing.T) {
	s := newP24bTestServer(t)
	const (
		email    = "reuse@example.com"
		password = "reuse password 123"
	)
	secret, _ := enrollP26(t, s, "user-mfa-reuse", email, password)

	code := nextStepTOTP(t, secret)
	mfaToken := loginChallenge(t, s, email, password)
	st, resp := callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": code}, nil, nil)
	if st != http.StatusOK || resp["token"] == nil {
		t.Fatalf("first use: got %d %v", st, resp)
	}

	mfaToken = loginChallenge(t, s, email, password)
	st, resp = callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": code}, nil, nil)
	if st != http.StatusUnauthorized || resp["reason"] != "invalid_code" {
		t.Fatalf("replayed code: got %d %v, want 401 invalid_code", st, resp)
	}
}

// M3b (unit level): the claim helper hands out exactly maxMFAAttempts
// evaluation slots, then reports the challenge spent, then gone.
func TestMFAChallengeClaimCap(t *testing.T) {
	s := newP24bTestServer(t)
	_ = s
	token := s.createMFAChallenge("user-claim", "claim@example.com", 1)
	for want := 1; want <= maxMFAAttempts; want++ {
		_, attempts, ok, spent := claimMFAChallengeAttempt(token)
		if !ok || spent || attempts != want {
			t.Fatalf("claim %d: attempts=%d ok=%v spent=%v", want, attempts, ok, spent)
		}
	}
	_, _, ok, spent := claimMFAChallengeAttempt(token)
	if !ok || !spent {
		t.Fatalf("claim past cap: ok=%v spent=%v, want spent", ok, spent)
	}
	_, _, ok, _ = claimMFAChallengeAttempt(token)
	if ok {
		t.Fatal("spent challenge must be dropped")
	}
}

// M3b (handler level): 20 parallel wrong guesses against one challenge
// evaluate at most maxMFAAttempts codes — the rest are refused as
// spent/expired without evaluation.
func TestMFALoginVerifyConcurrentCap(t *testing.T) {
	s := newP24bTestServer(t)
	const (
		email    = "race@example.com"
		password = "race password 123"
	)
	secret, _ := enrollP26(t, s, "user-mfa-race", email, password)
	mfaToken := loginChallenge(t, s, email, password)
	wrong := wrongTOTP(t, secret)

	const parallel = 20
	results := make([]int, parallel)
	reasons := make([]string, parallel)
	var wg sync.WaitGroup
	for i := 0; i < parallel; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			code, resp := callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": wrong}, nil, nil)
			results[idx] = code
			reasons[idx], _ = resp["reason"].(string)
		}(i)
	}
	wg.Wait()

	invalid, tooMany, expired := 0, 0, 0
	for i := 0; i < parallel; i++ {
		if results[i] == http.StatusOK {
			t.Fatalf("parallel wrong guess %d unexpectedly succeeded", i)
		}
		switch reasons[i] {
		case "invalid_code":
			invalid++
		case "too_many_attempts":
			tooMany++
		case "expired":
			expired++
		}
	}
	// Only attempts 1..max-1 can answer invalid_code; the evaluated set
	// (invalid + the final too_many) plus at most one spent-gate refusal
	// bounds the non-expired answers.
	if invalid > maxMFAAttempts-1 {
		t.Errorf("invalid_code responses = %d, want <= %d (cap bypassed)", invalid, maxMFAAttempts-1)
	}
	if invalid+tooMany > maxMFAAttempts+1 {
		t.Errorf("evaluated/refused-at-gate = %d, want <= %d", invalid+tooMany, maxMFAAttempts+1)
	}
	if expired == 0 {
		t.Error("expected the excess parallel guesses to be refused as expired")
	}
	// The challenge is gone afterwards.
	code, resp := callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": wrong}, nil, nil)
	if code != http.StatusUnauthorized || resp["reason"] != "expired" {
		t.Errorf("post-barrage verify: got %d %v, want expired", code, resp)
	}
}

// M3c: the same recovery code presented on two challenges concurrently
// is honored exactly once — the CAS consume lets a single request win.
func TestMFARecoveryCodeConcurrentConsume(t *testing.T) {
	s := newP24bTestServer(t)
	const (
		email    = "cas@example.com"
		password = "cas password 123"
	)
	_, codes := enrollP26(t, s, "user-mfa-cas", email, password)
	if len(codes) == 0 {
		t.Fatal("enrollment issued no recovery codes")
	}
	recovery := codes[0]
	tokenA := loginChallenge(t, s, email, password)
	tokenB := loginChallenge(t, s, email, password)

	results := make([]int, 2)
	var wg sync.WaitGroup
	for i, token := range []string{tokenA, tokenB} {
		wg.Add(1)
		go func(idx int, mfaToken string) {
			defer wg.Done()
			code, _ := callP24bHandler(t, s.handleMFALoginVerify, map[string]string{"mfa_token": mfaToken, "code": recovery}, nil, nil)
			results[idx] = code
		}(i, token)
	}
	wg.Wait()

	successes := 0
	for _, code := range results {
		if code == http.StatusOK {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("same recovery code honored %d times, want exactly 1 (results=%v)", successes, results)
	}
}

// M3e: enabling and disabling MFA both bump the user's AuthVersion, so
// sessions issued before the change stop validating.
func TestMFAAuthVersionBump(t *testing.T) {
	s := newP24bTestServer(t)
	const (
		userID   = "user-mfa-ver"
		email    = "ver@example.com"
		password = "ver password 123"
	)
	createP24bUser(t, s, userID, email, password)
	authCtx := map[string]interface{}{"user_id": userID, "email": email}
	version := func() int64 {
		u, err := s.store.User().GetByID(userID)
		if err != nil {
			t.Fatalf("GetByID: %v", err)
		}
		return u.AuthVersion
	}
	v0 := version()

	code, resp := callP24bHandler(t, s.handleMFASetup, nil, authCtx, nil)
	if code != http.StatusOK {
		t.Fatalf("setup: got %d %v", code, resp)
	}
	secret, _ := resp["secret"].(string)
	code, resp = callP24bHandler(t, s.handleMFAEnable, map[string]string{"code": currentTOTP(t, secret), "password": password}, authCtx, nil)
	if code != http.StatusOK {
		t.Fatalf("enable: got %d %v", code, resp)
	}
	v1 := version()
	if v1 <= v0 {
		t.Fatalf("enable must bump AuthVersion: %d -> %d", v0, v1)
	}

	// P32/#13: disable requires the password and a FRESH code — the
	// enable step was consumed by enable's own CAS, so the next step
	// is used here.
	code, resp = callP24bHandler(t, s.handleMFADisable, map[string]string{"code": nextStepTOTP(t, secret), "password": password}, authCtx, nil)
	if code != http.StatusOK {
		t.Fatalf("disable: got %d %v", code, resp)
	}
	if resp["token"] == nil {
		t.Error("disable should return a fresh token at the new AuthVersion")
	}
	if v2 := version(); v2 <= v1 {
		t.Fatalf("disable must bump AuthVersion again: after-enable=%d now=%d", v1, v2)
	}
}
