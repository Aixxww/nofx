package api

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"testing"
	"time"

	"nofx/auth"
	"nofx/config"
	"nofx/crypto"
	"nofx/manager"
	"nofx/store"
)

func newAuthSurfaceCryptoService(t *testing.T) *crypto.CryptoService {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(priv),
	})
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
	return cs
}

func TestPublicMarketAndPlanningRoutesRequireAuthByDefault(t *testing.T) {
	t.Setenv("NOFX_PUBLIC_ARENA", "")
	securityJWTSecret(t)

	st := securityStore(t)
	cs := newAuthSurfaceCryptoService(t)
	if err := st.User().Create(&store.User{
		ID:           "owner-1",
		Email:        "owner@example.test",
		PasswordHash: "hashed",
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	token, err := auth.GenerateJWT("owner-1", "owner@example.test", 0)
	if err != nil {
		t.Fatalf("GenerateJWT: %v", err)
	}

	s := NewServer(manager.NewTraderManager(), st, cs, 0)

	// Verify HTTP server timeout hardening on s.newHTTPServer.
	httpSrv := s.newHTTPServer("127.0.0.1:8080")
	if httpSrv.ReadHeaderTimeout != 10*time.Second {
		t.Fatalf("ReadHeaderTimeout = %v, want 10s", httpSrv.ReadHeaderTimeout)
	}
	if httpSrv.ReadTimeout != 60*time.Second {
		t.Fatalf("ReadTimeout = %v, want 60s", httpSrv.ReadTimeout)
	}
	if httpSrv.IdleTimeout != 120*time.Second {
		t.Fatalf("IdleTimeout = %v, want 120s", httpSrv.IdleTimeout)
	}

	// 1. All market, competition, Hyperliquid, and planning-market routes must
	// require JWT authentication by default (NOFX_PUBLIC_ARENA unset/false).
	gatedRoutes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/klines?symbol=BTCUSDT&interval=1h&limit=10", ""},
		{http.MethodGet, "/api/symbols?exchange=binance", ""},
		{http.MethodGet, "/api/market/costmap?symbol=BTCUSDT", ""},
		{http.MethodPost, "/api/strategies/estimate-tokens", `{}`},
		{http.MethodGet, "/api/hyperliquid/connect-config", ""},
		{http.MethodGet, "/api/hyperliquid/account?address=0x1111111111111111111111111111111111111111", ""},
		{http.MethodGet, "/api/hyperliquid/agent?address=0x1111111111111111111111111111111111111111", ""},
		{http.MethodPost, "/api/hyperliquid/submit-exchange", `{}`},
		{http.MethodGet, "/api/traders", ""},
		{http.MethodGet, "/api/competition", ""},
		{http.MethodGet, "/api/top-traders", ""},
		{http.MethodGet, "/api/equity-history?trader_id=t1", ""},
		{http.MethodPost, "/api/equity-history-batch", `{"trader_ids":["t1"]}`},
		{http.MethodGet, "/api/traders/t1/public-config", ""},
		{http.MethodGet, "/api/planning/markets?venue=binance", ""},
		{http.MethodGet, "/api/planning/instrument?venue=binance&symbol=BTCUSDT", ""},
		{http.MethodGet, "/api/planning/candles?venue=binance&symbol=BTCUSDT&interval=1h&limit=5", ""},
		{http.MethodGet, "/api/planning/feed?venue=binance&symbol=BTCUSDT&interval=1h", ""},
	}
	for _, tc := range gatedRoutes {
		w := securityRequest(s.router, tc.method, tc.path, tc.body, "")
		if w.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s %s = %d, want 401 (body=%s)", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// 2. Intended public bootstrap + auth endpoints remain accessible without JWT.
	publicRoutes := []struct {
		method   string
		path     string
		body     string
		wantCode int
	}{
		{http.MethodGet, "/api/health", "", http.StatusOK},
		{http.MethodGet, "/api/config", "", http.StatusOK},
		{http.MethodGet, "/api/supported-models", "", http.StatusOK},
		{http.MethodGet, "/api/supported-exchanges", "", http.StatusOK},
		{http.MethodGet, "/api/crypto/config", "", http.StatusOK},
		{http.MethodGet, "/api/crypto/public-key", "", http.StatusOK},
		{http.MethodPost, "/api/login", `{}`, http.StatusBadRequest},
		{http.MethodPost, "/api/register", `{}`, http.StatusBadRequest},
		{http.MethodPost, "/api/mfa/login/verify", `{}`, http.StatusBadRequest},
	}
	for _, tc := range publicRoutes {
		w := securityRequest(s.router, tc.method, tc.path, tc.body, "")
		if w.Code != tc.wantCode {
			t.Errorf("public %s %s = %d, want %d (body=%s)", tc.method, tc.path, w.Code, tc.wantCode, w.Body.String())
		}
	}

	// 3. Authenticated caller with valid JWT Bearer token reaches gated endpoints.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/traders", ""},
		{http.MethodGet, "/api/competition", ""},
		{http.MethodGet, "/api/top-traders", ""},
		{http.MethodGet, "/api/hyperliquid/connect-config", ""},
		{http.MethodPost, "/api/strategies/estimate-tokens", `{"config":{"strategy_type":"ai_trading","language":"en"}}`},
	} {
		w := securityRequest(s.router, tc.method, tc.path, tc.body, token)
		if w.Code != http.StatusOK {
			t.Errorf("authenticated %s %s = %d, want 200 (body=%s)", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// 4. Setting NOFX_PUBLIC_ARENA=true opts back into public arena/market routes,
	// while private account routes still require authentication.
	t.Setenv("NOFX_PUBLIC_ARENA", "true")
	sArena := NewServer(manager.NewTraderManager(), st, cs, 0)
	for _, path := range []string{"/api/traders", "/api/competition", "/api/hyperliquid/connect-config"} {
		w := securityRequest(sArena.router, http.MethodGet, path, "", "")
		if w.Code != http.StatusOK {
			t.Errorf("NOFX_PUBLIC_ARENA=true %s = %d, want 200", path, w.Code)
		}
	}
	for _, path := range []string{"/api/my-traders", "/api/planning/state"} {
		w := securityRequest(sArena.router, http.MethodGet, path, "", "")
		if w.Code != http.StatusUnauthorized {
			t.Errorf("NOFX_PUBLIC_ARENA=true private %s = %d, want 401", path, w.Code)
		}
	}

	// 5. NewServer fails fast if DATA_ENCRYPTION_KEY mismatches the stored key canary.
	otherKey, err := crypto.GenerateDataKey()
	if err != nil {
		t.Fatalf("GenerateDataKey(other): %v", err)
	}
	t.Setenv(crypto.EnvDataEncryptionKey, otherKey)
	csWrong, err := crypto.NewCryptoService()
	if err != nil {
		t.Fatalf("NewCryptoService(other): %v", err)
	}
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		_ = NewServer(nil, st, csWrong, 0)
	}()
	if !panicked {
		t.Fatalf("expected NewServer to panic on DATA_ENCRYPTION_KEY canary mismatch")
	}
}

func TestHealthEndpointReportsDBPingAndRFC3339Time(t *testing.T) {
	prevCommit := config.BuildCommit
	config.BuildCommit = "cf6ccdab"
	t.Cleanup(func() {
		config.BuildCommit = prevCommit
	})

	st := securityStore(t)
	s := NewServer(nil, st, nil, 0)

	// Healthy DB -> 200 OK with status="ok", db_ok=true, RFC3339 time, and git_sha.
	w := securityRequest(s.router, http.MethodGet, "/api/health", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("healthy /api/health status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	var healthy struct {
		Status string `json:"status"`
		DBOK   bool   `json:"db_ok"`
		Time   string `json:"time"`
		GitSHA string `json:"git_sha"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &healthy); err != nil {
		t.Fatalf("unmarshal healthy response: %v", err)
	}
	if healthy.Status != "ok" || !healthy.DBOK || healthy.GitSHA != "cf6ccdab" {
		t.Fatalf("unexpected healthy payload: %+v", healthy)
	}
	parsedTime, err := time.Parse(time.RFC3339, healthy.Time)
	if err != nil {
		t.Fatalf("health time %q is not valid RFC3339: %v", healthy.Time, err)
	}
	if time.Since(parsedTime) > time.Minute || time.Since(parsedTime) < -time.Minute {
		t.Fatalf("health time %v outside expected clock window", parsedTime)
	}

	// Closed DB -> 503 Service Unavailable with status="degraded", db_ok=false.
	sqlDB, err := st.GormDB().DB()
	if err != nil {
		t.Fatalf("GormDB().DB(): %v", err)
	}
	_ = sqlDB.Close()

	wDown := securityRequest(s.router, http.MethodGet, "/api/health", "", "")
	if wDown.Code != http.StatusServiceUnavailable {
		t.Fatalf("degraded /api/health status = %d, want 503 (body=%s)", wDown.Code, wDown.Body.String())
	}
	var degraded struct {
		Status string `json:"status"`
		DBOK   bool   `json:"db_ok"`
		Time   string `json:"time"`
		GitSHA string `json:"git_sha"`
	}
	if err := json.Unmarshal(wDown.Body.Bytes(), &degraded); err != nil {
		t.Fatalf("unmarshal degraded response: %v", err)
	}
	if degraded.Status != "degraded" || degraded.DBOK || degraded.GitSHA != "cf6ccdab" {
		t.Fatalf("unexpected degraded payload: %+v", degraded)
	}
	if _, err := time.Parse(time.RFC3339, degraded.Time); err != nil {
		t.Fatalf("degraded health time %q is not valid RFC3339: %v", degraded.Time, err)
	}
}
