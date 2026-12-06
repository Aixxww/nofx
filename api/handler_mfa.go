package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"nofx/auth"
	"nofx/store"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

// TOTP MFA (P24b restore). Upstream deleted the whole OTP/MFA stack in
// 73f1fe10; this is a port of the AiT implementation (store/mfa.go +
// handler_mfa.go), adapted to NOFX's AuthVersion-bearing JWTs.
//
// The TOTP core is a self-contained RFC 6238 implementation over the Go
// standard library (HMAC-SHA1, 30s step, ±1 step acceptance window) — the
// same code AiT runs in production — so no third-party TOTP dependency is
// introduced. Enrollment is strictly opt-in: accounts that never enable
// MFA see no change to the login flow.

// maxMFAAttempts caps wrong-code guesses on a single challenge. A challenge
// is only discarded once it is redeemed, expires, or reaches this limit.
const maxMFAAttempts = 5

// mfaIssuer is the TOTP issuer label shown in authenticator apps.
const mfaIssuer = "NOFX"

type mfaLoginChallenge struct {
	UserID, Email string
	AuthVersion   int64
	ExpiresAt     time.Time
	Attempts      int
}

var mfaChallenges = struct {
	sync.Mutex
	m map[string]mfaLoginChallenge
}{m: make(map[string]mfaLoginChallenge)}

func newMFASecret() (string, error) {
	b := make([]byte, 20)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b), nil
}

// minMFASecretBytes is the shortest HMAC key an enrollment may use
// (P26, M3a). Server-generated secrets are 20 bytes; the floor exists so
// a degenerate (e.g. empty) key can never validate.
const minMFASecretBytes = 16

func decodeMFASecret(secret string) ([]byte, error) {
	return base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.ReplaceAll(secret, " ", "")))
}

// totpCodeForStep computes the 6-digit code for one step counter from a
// raw HMAC key.
func totpCodeForStep(key []byte, counter uint64) string {
	msg := make([]byte, 8)
	c := counter
	for i := 7; i >= 0; i-- {
		msg[i] = byte(c)
		c >>= 8
	}
	h := hmac.New(sha1.New, key)
	h.Write(msg)
	sum := h.Sum(nil)
	o := sum[len(sum)-1] & 15
	n := (uint32(sum[o])&127)<<24 | uint32(sum[o+1])<<16 | uint32(sum[o+2])<<8 | uint32(sum[o+3])
	return fmt.Sprintf("%06d", n%1000000)
}

// matchTOTPStep reports whether a 6-digit code is valid for the secret
// at time `now` (accepting the previous and next 30s steps for clock
// skew) and, if so, WHICH step it belongs to. The login path needs the
// step to enforce one-use semantics (RFC 6238 §5.2, P26 M3d): a step
// that was already accepted once must never validate again.
func matchTOTPStep(secret, code string, now time.Time) (int64, bool) {
	code = strings.TrimSpace(code)
	if len(code) != 6 {
		return 0, false
	}
	key, e := decodeMFASecret(secret)
	if e != nil || len(key) < minMFASecretBytes {
		return 0, false
	}
	cur := now.Unix() / 30
	for _, offset := range []int64{-1, 0, 1} {
		step := cur + offset
		if totpCodeForStep(key, uint64(step)) == code {
			return step, true
		}
	}
	return 0, false
}

// validTOTP checks a 6-digit code against the base32 secret at time `now`,
// accepting the previous and next 30s steps for clock skew.
func validTOTP(secret, code string, now time.Time) bool {
	_, ok := matchTOTPStep(secret, code, now)
	return ok
}

// totpCodeAt computes the expected code for a step counter — used by tests
// to prove validTOTP against the RFC 6238 test vectors.
func totpCodeAt(secret string, counter uint64) (string, error) {
	key, e := decodeMFASecret(secret)
	if e != nil {
		return "", e
	}
	return totpCodeForStep(key, counter), nil
}

func (s *Server) mfaConfig(userID string) (*store.MFAConfig, error) {
	c, e := s.store.MFA().Get(userID)
	if e == gorm.ErrRecordNotFound {
		return nil, nil
	}
	return c, e
}

func (s *Server) decryptMFASecret(c *store.MFAConfig) (string, error) {
	return s.cryptoHandler.cryptoService.DecryptFromStorage(c.SecretEncrypted, "mfa", c.UserID)
}

func (s *Server) handleMFAStatus(c *gin.Context) {
	cfg, e := s.mfaConfig(c.GetString("user_id"))
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load MFA status"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"enabled": cfg != nil && cfg.Enabled})
}

func (s *Server) handleMFASetup(c *gin.Context) {
	uid := c.GetString("user_id")
	cfg, e := s.mfaConfig(uid)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load MFA status"})
		return
	}
	if cfg != nil && cfg.Enabled {
		c.JSON(http.StatusBadRequest, gin.H{"error": "MFA is already enabled; disable it before setting up a new authenticator"})
		return
	}
	// The secret is generated AND kept server-side (P26, M3a): enable
	// consumes the pending enrollment, so a client can never substitute
	// a secret of its own choosing (the pre-P26 flow accepted any
	// client-posted secret — including an empty one — and overwrote any
	// existing enrollment with nothing but a session token).
	secret, e := newMFASecret()
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create MFA secret"})
		return
	}
	enc, e := s.cryptoHandler.cryptoService.EncryptForStorage(secret, "mfa", uid)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to protect MFA secret"})
		return
	}
	if e = s.store.MFA().SavePending(uid, enc); e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start MFA setup"})
		return
	}
	email := c.GetString("email")
	uri := "otpauth://totp/" + mfaIssuer + ":" + email + "?secret=" + secret + "&issuer=" + mfaIssuer + "&algorithm=SHA1&digits=6&period=30"
	c.JSON(http.StatusOK, gin.H{"secret": secret, "otpauth_uri": uri, "issuer": mfaIssuer})
}

func (s *Server) handleMFAEnable(c *gin.Context) {
	var r struct {
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if c.ShouldBindJSON(&r) != nil || strings.TrimSpace(r.Code) == "" || r.Password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Authenticator code and password are required"})
		return
	}
	uid := c.GetString("user_id")

	// Re-authentication (P26, M3a): enabling a second factor changes the
	// account's security posture, so a bare session token is not enough.
	user, e := s.store.User().GetByID(uid)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load account"})
		return
	}
	if !auth.CheckPassword(r.Password, user.PasswordHash) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid password"})
		return
	}

	cfg, e := s.mfaConfig(uid)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load MFA status"})
		return
	}
	if cfg != nil && cfg.Enabled {
		c.JSON(http.StatusBadRequest, gin.H{"error": "MFA is already enabled; disable it before enabling a new authenticator"})
		return
	}
	if cfg == nil || cfg.PendingSecretEncrypted == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No MFA setup in progress; start setup first"})
		return
	}
	pendingSecret, e := s.cryptoHandler.cryptoService.DecryptFromStorage(cfg.PendingSecretEncrypted, "mfa", uid)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load pending MFA secret"})
		return
	}
	step, ok := matchTOTPStep(pendingSecret, r.Code, time.Now())
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid authenticator code"})
		return
	}

	raw := make([]string, 10)
	hashes := make([]string, 10)
	for i := range raw {
		b := make([]byte, 8)
		if _, e := rand.Read(b); e != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create recovery codes"})
			return
		}
		raw[i] = strings.ToUpper(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
		h, _ := bcrypt.GenerateFromPassword([]byte(raw[i]), bcrypt.DefaultCost)
		hashes[i] = string(h)
	}
	data, _ := json.Marshal(hashes)
	now := time.Now().UTC()
	// Session refresh BEFORE the commit (P32/#112): enabling MFA
	// invalidates every previously issued session (M3e), so bump the
	// AuthVersion and mint the fresh token first. If Activate then
	// fails or conflicts, the account is left with MFA still OFF and
	// sessions invalidated — the user simply signs in again and
	// retries. The old order committed Activate first, so a failure
	// afterwards stranded the account with MFA enabled, the one-time
	// recovery codes never delivered, and old sessions never
	// invalidated.
	newVersion, e := s.store.User().BumpAuthVersion(uid)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to refresh session"})
		return
	}
	token, e := auth.GenerateJWT(uid, user.Email, newVersion)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to refresh session"})
		return
	}
	// Atomic promotion, guarded on the verified pending secret: if a
	// disable or a fresher setup landed in between, this misses and the
	// enable is refused instead of resurrecting stale state. The
	// confirming code's step is recorded as consumed so it cannot be
	// replayed at the very next login (M3d).
	activated, e := s.store.MFA().Activate(uid, cfg.PendingSecretEncrypted, string(data), now, step)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to enable MFA"})
		return
	}
	if !activated {
		c.JSON(http.StatusConflict, gin.H{"error": "MFA setup changed while enabling; please start over"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "MFA enabled", "recovery_codes": raw, "token": token})
}

// mfaDisableAttempts rate-limits MFA-disable code guesses per user
// (P32/#13). The disable endpoint is authenticated, but a stolen
// session must not get unlimited TOTP guesses: claims are counted
// BEFORE evaluation under the same lock discipline as login
// challenges (M3b), capped at maxMFAAttempts per window.
var mfaDisableAttempts = struct {
	sync.Mutex
	m map[string]*disableAttemptWindow
}{m: make(map[string]*disableAttemptWindow)}

type disableAttemptWindow struct {
	Count     int
	ExpiresAt time.Time
}

// claimMFADisableAttempt counts one disable attempt for the user.
// ok=false means the cap for the current window is already reached and
// the caller must refuse WITHOUT evaluating the code.
func claimMFADisableAttempt(uid string) bool {
	now := time.Now()
	mfaDisableAttempts.Lock()
	defer mfaDisableAttempts.Unlock()
	w, exists := mfaDisableAttempts.m[uid]
	if !exists || now.After(w.ExpiresAt) {
		mfaDisableAttempts.m[uid] = &disableAttemptWindow{Count: 1, ExpiresAt: now.Add(5 * time.Minute)}
		return true
	}
	if w.Count >= maxMFAAttempts {
		return false
	}
	w.Count++
	return true
}

func resetMFADisableAttempts(uid string) {
	mfaDisableAttempts.Lock()
	delete(mfaDisableAttempts.m, uid)
	mfaDisableAttempts.Unlock()
}

func (s *Server) handleMFADisable(c *gin.Context) {
	var r struct {
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if c.ShouldBindJSON(&r) != nil || strings.TrimSpace(r.Code) == "" || r.Password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Authenticator code and password are required"})
		return
	}
	uid := c.GetString("user_id")

	// Re-authentication (P32/#13): disabling a second factor mirrors
	// enable's rigor — a bare (possibly stolen) session token is not
	// enough; the password must be presented too.
	user, e := s.store.User().GetByID(uid)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load account"})
		return
	}
	if !auth.CheckPassword(r.Password, user.PasswordHash) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid password"})
		return
	}

	cfg, e := s.mfaConfig(uid)
	if e != nil || cfg == nil || !cfg.Enabled {
		c.JSON(http.StatusBadRequest, gin.H{"error": "MFA is not enabled"})
		return
	}

	// Claim the attempt BEFORE evaluating the code (M3b discipline).
	if !claimMFADisableAttempt(uid) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many invalid codes; try again later"})
		return
	}

	secret, e := s.decryptMFASecret(cfg)
	if e != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid authenticator code"})
		return
	}
	// One-use step semantics (P32/#13): the code must win the same
	// AdvanceTOTPStep CAS the login path uses — a code already consumed
	// at login (or by an earlier disable attempt) inside its validity
	// window can never disable MFA. The old handler used validTOTP
	// only, so any code replayed within ±1 step worked.
	step, ok := matchTOTPStep(secret, r.Code, time.Now())
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid authenticator code"})
		return
	}
	advanced, aerr := s.store.MFA().AdvanceTOTPStep(uid, step)
	if aerr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to verify authenticator code"})
		return
	}
	if !advanced {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Authenticator code already used; wait for a new code"})
		return
	}

	// Bump + mint BEFORE the destructive write (P32/#112 discipline):
	// if anything below fails, the account is left with MFA still on
	// and sessions invalidated — a forced re-login — never with MFA
	// half-removed.
	newVersion, e := s.store.User().BumpAuthVersion(uid)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to refresh session"})
		return
	}
	token, e := auth.GenerateJWT(uid, user.Email, newVersion)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to refresh session"})
		return
	}
	if e = s.store.MFA().Disable(uid); e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to disable MFA"})
		return
	}
	resetMFADisableAttempts(uid)
	c.JSON(http.StatusOK, gin.H{"message": "MFA disabled", "token": token})
}

func (s *Server) createMFAChallenge(uid, email string, authVersion int64) string {
	t := uuid.NewString() + base64.RawURLEncoding.EncodeToString([]byte(uuid.NewString()))
	now := time.Now()
	mfaChallenges.Lock()
	defer mfaChallenges.Unlock()
	// Opportunistically evict expired challenges so the map cannot grow forever.
	for k, v := range mfaChallenges.m {
		if now.After(v.ExpiresAt) {
			delete(mfaChallenges.m, k)
		}
	}
	mfaChallenges.m[t] = mfaLoginChallenge{UserID: uid, Email: email, AuthVersion: authVersion, ExpiresAt: now.Add(5 * time.Minute)}
	return t
}

// dropMFAChallenge removes a challenge, e.g. once it has been redeemed.
func dropMFAChallenge(token string) {
	mfaChallenges.Lock()
	delete(mfaChallenges.m, token)
	mfaChallenges.Unlock()
}

// claimMFAChallengeAttempt atomically claims one verification slot on a
// challenge BEFORE any code is evaluated (P26, M3b). The pre-P26 flow
// peeked, validated (including up to 10 bcrypt compares), and only then
// counted the attempt — so parallel requests could evaluate far more
// than maxMFAAttempts codes against one challenge. Now the counter
// moves first, under the same lock, and once the cap is reached the
// challenge is spent: late claims are refused WITHOUT evaluation.
//
// Returns the challenge and the claimed attempt number. ok=false means
// the challenge is unknown or expired (both surface as "expired").
// spent=true means the cap was already reached: the challenge has been
// dropped and the caller must refuse without evaluating the code.
func claimMFAChallengeAttempt(token string) (ch mfaLoginChallenge, attempts int, ok bool, spent bool) {
	mfaChallenges.Lock()
	defer mfaChallenges.Unlock()
	ch, ok = mfaChallenges.m[token]
	if !ok {
		return ch, 0, false, false
	}
	if time.Now().After(ch.ExpiresAt) {
		delete(mfaChallenges.m, token)
		return ch, 0, false, false
	}
	if ch.Attempts >= maxMFAAttempts {
		delete(mfaChallenges.m, token)
		return ch, ch.Attempts, true, true
	}
	ch.Attempts++
	mfaChallenges.m[token] = ch
	return ch, ch.Attempts, true, false
}

func (s *Server) handleMFALoginVerify(c *gin.Context) {
	var r struct {
		MFAToken string `json:"mfa_token"`
		Code     string `json:"code"`
	}
	if c.ShouldBindJSON(&r) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Verification code is required"})
		return
	}
	// Claim the attempt slot FIRST (P26, M3b): the guess is counted
	// before any validation work happens, so concurrency cannot smuggle
	// extra evaluations past the cap. The challenge survives a wrong
	// code below the cap, so a typo does not force the user back through
	// the password step.
	ch, attempts, ok, spent := claimMFAChallengeAttempt(r.MFAToken)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "MFA verification expired; sign in again", "reason": "expired"})
		return
	}
	if spent {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many invalid codes; sign in again", "reason": "too_many_attempts", "attempts_left": 0})
		return
	}
	cfg, e := s.mfaConfig(ch.UserID)
	if e != nil || cfg == nil || !cfg.Enabled {
		dropMFAChallenge(r.MFAToken)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "MFA is not available", "reason": "unavailable"})
		return
	}
	secret, e := s.decryptMFASecret(cfg)
	valid := false
	if e == nil {
		// TOTP first (P26, M3b): the cheap HMAC check runs before any
		// bcrypt work, and a matching code must also win the one-use
		// step race (M3d) — a step at or below the last accepted one is
		// a replay and never validates again.
		if step, isTOTP := matchTOTPStep(secret, r.Code, time.Now()); isTOTP {
			advanced, aerr := s.store.MFA().AdvanceTOTPStep(ch.UserID, step)
			valid = aerr == nil && advanced
		}
	}
	if !valid {
		// Recovery code: consume it with a compare-and-swap on the
		// stored hash list (P26, M3c). If a concurrent request spent
		// the code first, or a disable wiped the list, or the write
		// fails, the login FAILS — the code is never honored twice
		// and a save error is never swallowed.
		// P32/#113: this path must NOT depend on the TOTP secret
		// decrypting — recovery codes are bcrypt hashes precisely so
		// they still work when the secret ciphertext is damaged or
		// the key rotated, which is exactly the situation they exist
		// for. (Pre-P32 the whole block sat inside the decrypt-
		// success branch and the claimed attempt was simply burned.)
		var hs []string
		_ = json.Unmarshal([]byte(cfg.RecoveryCodesJSON), &hs)
		for i, h := range hs {
			if bcrypt.CompareHashAndPassword([]byte(h), []byte(strings.ToUpper(strings.TrimSpace(r.Code)))) == nil {
				rest := append(hs[:i:i], hs[i+1:]...)
				b, _ := json.Marshal(rest)
				consumed, cerr := s.store.MFA().ConsumeRecoveryCodes(ch.UserID, cfg.RecoveryCodesJSON, string(b))
				valid = cerr == nil && consumed
				break
			}
		}
	}
	if !valid {
		if attempts >= maxMFAAttempts {
			dropMFAChallenge(r.MFAToken)
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many invalid codes; sign in again", "reason": "too_many_attempts", "attempts_left": 0})
			return
		}
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid authenticator or recovery code", "reason": "invalid_code", "attempts_left": maxMFAAttempts - attempts})
		return
	}
	dropMFAChallenge(r.MFAToken)
	// P32/#114: re-check the account's CURRENT AuthVersion before
	// minting the token. The challenge carries the version from
	// password-login time; a password change (or an MFA enable/disable)
	// inside the 5-minute window bumps it, and a token minted at the
	// stale version would be instantly rejected — while the TOTP step
	// or recovery code has already been consumed. Refuse cleanly so
	// the user signs in again instead of burning a code for a dead
	// token.
	current, e := s.store.User().GetByID(ch.UserID)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load account"})
		return
	}
	if current.AuthVersion != ch.AuthVersion {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Session changed during verification; sign in again", "reason": "session_changed"})
		return
	}
	token, e := auth.GenerateJWT(ch.UserID, ch.Email, ch.AuthVersion)
	if e != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create session"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"token": token, "user_id": ch.UserID, "email": ch.Email, "message": "Login successful"})
}
