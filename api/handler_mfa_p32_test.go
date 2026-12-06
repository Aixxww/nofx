package api

import (
	"net/http"
	"testing"
)

// P32/#13: a TOTP code already consumed at login must NOT be
// replayable against MFA disable inside its validity window. Before
// P32 the disable path used a window-only check (validTOTP) with no
// password and no attempt cap, so one captured code + a session could
// strip the second factor.
func TestP32MFADisableRejectsReplayedCode(t *testing.T) {
	s := newP24bTestServer(t)
	const (
		userID   = "user-p32-replay"
		email    = "p32-replay@example.com"
		password = "replay password 123"
	)
	secret, _ := enrollP26(t, s, userID, email, password)
	authCtx := map[string]interface{}{"user_id": userID, "email": email}

	// Consume the next-step code at LOGIN (CAS advances past it).
	mfaToken := loginChallenge(t, s, email, password)
	loginCode := nextStepTOTP(t, secret)
	code, resp := callP24bHandler(t, s.handleMFALoginVerify,
		map[string]string{"mfa_token": mfaToken, "code": loginCode}, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("login verify: got %d %v", code, resp)
	}

	// Replay the SAME code against disable with the correct password:
	// must be rejected even though the code is still inside its
	// validity window.
	code, resp = callP24bHandler(t, s.handleMFADisable,
		map[string]string{"code": loginCode, "password": password}, authCtx, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("replayed code at disable: got %d %v, want 400", code, resp)
	}
	code, resp = callP24bHandler(t, s.handleMFAStatus, nil, authCtx, nil)
	if code != http.StatusOK || resp["enabled"] != true {
		t.Fatalf("MFA must still be enabled after the rejected replay: %d %v", code, resp)
	}

	// Control leg on a second user: a FRESH, unconsumed code (the
	// step after the one enable consumed) disables successfully —
	// the rejection above is about reuse, not about disable itself.
	const (
		user2ID   = "user-p32-fresh"
		email2    = "p32-fresh@example.com"
		password2 = "fresh password 123"
	)
	secret2, _ := enrollP26(t, s, user2ID, email2, password2)
	authCtx2 := map[string]interface{}{"user_id": user2ID, "email": email2}
	code, resp = callP24bHandler(t, s.handleMFADisable,
		map[string]string{"code": nextStepTOTP(t, secret2), "password": password2}, authCtx2, nil)
	if code != http.StatusOK {
		t.Fatalf("disable with fresh code: got %d %v", code, resp)
	}
	code, resp = callP24bHandler(t, s.handleMFAStatus, nil, authCtx2, nil)
	if code != http.StatusOK || resp["enabled"] != false {
		t.Fatalf("MFA must be disabled after a legitimate disable: %d %v", code, resp)
	}
}

// P32/#13: disable attempts are capped per user — after the cap, even
// a fully valid request is refused with 429 until the window passes.
func TestP32MFADisableAttemptCap(t *testing.T) {
	s := newP24bTestServer(t)
	const (
		userID   = "user-p32-cap"
		email    = "p32-cap@example.com"
		password = "cap password 123"
	)
	secret, _ := enrollP26(t, s, userID, email, password)
	authCtx := map[string]interface{}{"user_id": userID, "email": email}

	// Filler attempts reach code evaluation (correct password, wrong
	// code): each one claims budget before evaluation.
	for i := 0; i < maxMFAAttempts; i++ {
		code, _ := callP24bHandler(t, s.handleMFADisable,
			map[string]string{"code": wrongTOTP(t, secret), "password": password}, authCtx, nil)
		if code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d must not be capped yet", i+1)
		}
	}
	code, resp := callP24bHandler(t, s.handleMFADisable,
		map[string]string{"code": nextStepTOTP(t, secret), "password": password}, authCtx, nil)
	if code != http.StatusTooManyRequests {
		t.Fatalf("attempt beyond the cap: got %d %v, want 429", code, resp)
	}
}

// P32/#114: if the account's AuthVersion moved after the MFA
// challenge was issued (password change / global sign-out), the
// challenge must not mint a session — the verify is refused and the
// user logs in again.
func TestP32MFALoginVerifyRejectsStaleAuthVersion(t *testing.T) {
	s := newP24bTestServer(t)
	const (
		userID   = "user-p32-ver"
		email    = "p32-ver@example.com"
		password = "version password 123"
	)
	secret, _ := enrollP26(t, s, userID, email, password)

	mfaToken := loginChallenge(t, s, email, password)
	if _, err := s.store.User().BumpAuthVersion(userID); err != nil {
		t.Fatalf("BumpAuthVersion: %v", err)
	}
	code, resp := callP24bHandler(t, s.handleMFALoginVerify,
		map[string]string{"mfa_token": mfaToken, "code": nextStepTOTP(t, secret)}, nil, nil)
	if code == http.StatusOK {
		t.Fatalf("stale-version challenge must not issue a session: %d %v", code, resp)
	}
	if resp["reason"] != "session_changed" {
		t.Fatalf("rejection must carry reason=session_changed, got %d %v", code, resp)
	}
}

// P32/#113: recovery codes must remain reachable when the stored
// TOTP secret can no longer be decrypted (key rotation / ciphertext
// corruption). Before P32 the recovery evaluation sat inside the
// decrypt-success branch, so the exact situation recovery codes
// exist for locked the user out — and burned the claimed attempt.
func TestP32MFARecoveryCodeWorksWithCorruptSecret(t *testing.T) {
	s := newP24bTestServer(t)
	const (
		userID   = "user-p32-corrupt"
		email    = "p32-corrupt@example.com"
		password = "corrupt secret pw 123"
	)
	_, recoveryCodes := enrollP26(t, s, userID, email, password)
	if len(recoveryCodes) == 0 {
		t.Fatal("enroll returned no recovery codes")
	}

	// Corrupt the stored secret ciphertext: TOTP can never validate
	// again, but the bcrypt recovery hashes are untouched.
	cfg, err := s.store.MFA().Get(userID)
	if err != nil {
		t.Fatalf("load mfa config: %v", err)
	}
	cfg.SecretEncrypted = "!!!not-a-ciphertext!!!"
	if err := s.store.MFA().Save(cfg); err != nil {
		t.Fatalf("save corrupted config: %v", err)
	}

	mfaToken := loginChallenge(t, s, email, password)
	code, resp := callP24bHandler(t, s.handleMFALoginVerify,
		map[string]string{"mfa_token": mfaToken, "code": recoveryCodes[0]}, nil, nil)
	if code != http.StatusOK || resp["token"] == nil {
		t.Fatalf("recovery login with corrupt secret: got %d %v, want 200 + token", code, resp)
	}
}
