package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestPlanningCoinFlowHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/planning/coin-flow", (&Server{}).handlePlanningCoinFlow)

	// No localdata provider is wired in this test binary, so a valid
	// symbol returns the graceful symbol-only shape (HTTP 200).
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/planning/coin-flow?symbol=btcusdt", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("valid symbol: status = %d, body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"symbol":"BTCUSDT"`) {
		t.Fatalf("valid symbol: body = %s", w.Body.String())
	}

	// Invalid symbols are rejected before any data read.
	for _, path := range []string{
		"/planning/coin-flow",
		"/planning/coin-flow?symbol=",
		"/planning/coin-flow?symbol=BTCUSD",
		"/planning/coin-flow?symbol=../../etc",
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", path, w.Code)
		}
	}
}
