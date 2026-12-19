package api

import (
	"errors"
	"net/http"
	"testing"

	"nofx/auth"
	"nofx/manager"
	"nofx/market"
	"nofx/store"
)

func TestKlinesHandlerDoesNotFallbackToCoinAnkByDefault(t *testing.T) {
	securityJWTSecret(t)
	st := securityStore(t)
	if err := st.User().Create(&store.User{
		ID:           "kline-user-1",
		Email:        "kline@example.test",
		PasswordHash: "hashed",
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	token, err := auth.GenerateJWT("kline-user-1", "kline@example.test", 0)
	if err != nil {
		t.Fatalf("GenerateJWT: %v", err)
	}

	coinankCalled := 0
	s := NewServer(manager.NewTraderManager(), st, nil, 0)
	s.klinesBinanceFetch = func(symbol, interval string, limit int) ([]market.Kline, error) {
		return nil, errors.New("simulated binance 418 cooldown")
	}
	s.klinesCoinankFetch = func(symbol, interval, exchange string, limit int) ([]market.Kline, error) {
		coinankCalled++
		return []market.Kline{{OpenTime: 1700000000000, Close: 90000}}, nil
	}

	// 1. Default (ENABLE_COINANK_FALLBACK unset): Binance failure must NOT fall back to CoinAnk.
	t.Setenv("ENABLE_COINANK_FALLBACK", "")
	w := securityRequest(s.router, http.MethodGet, "/api/klines?symbol=BTCUSDT&interval=1h&limit=10", "", token)
	if w.Code == http.StatusOK {
		t.Fatalf("expected non-200 when Binance fails and CoinAnk fallback is default-off, got 200 (body=%s)", w.Body.String())
	}
	if coinankCalled != 0 {
		t.Fatalf("CoinAnk fallback was called %d times when ENABLE_COINANK_FALLBACK was unset", coinankCalled)
	}

	// 2. Explicit false: non-binance exchange must also refuse CoinAnk by default.
	t.Setenv("ENABLE_COINANK_FALLBACK", "false")
	wOKX := securityRequest(s.router, http.MethodGet, "/api/klines?symbol=BTCUSDT&exchange=okx&interval=1h&limit=10", "", token)
	if wOKX.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for exchange=okx when CoinAnk fallback is off, got %d (body=%s)", wOKX.Code, wOKX.Body.String())
	}
	if coinankCalled != 0 {
		t.Fatalf("CoinAnk fallback was called %d times when ENABLE_COINANK_FALLBACK=false", coinankCalled)
	}

	// 3. Explicit opt-in ENABLE_COINANK_FALLBACK=true allows fallback when Binance fails.
	t.Setenv("ENABLE_COINANK_FALLBACK", "true")
	wOptIn := securityRequest(s.router, http.MethodGet, "/api/klines?symbol=BTCUSDT&interval=1h&limit=10", "", token)
	if wOptIn.Code != http.StatusOK {
		t.Fatalf("expected 200 when ENABLE_COINANK_FALLBACK=true, got %d (body=%s)", wOptIn.Code, wOptIn.Body.String())
	}
	if coinankCalled != 1 {
		t.Fatalf("expected CoinAnk fallback to be called once with ENABLE_COINANK_FALLBACK=true, got %d", coinankCalled)
	}
}
