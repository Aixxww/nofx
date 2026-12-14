package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestPublicDecryptRouteNotRegistered is a security regression test: the
// unauthenticated POST /api/crypto/decrypt route was a decryption oracle and
// must never be re-registered. A built server's router must not route to it.
func TestPublicDecryptRouteNotRegistered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := &Server{router: gin.New()}
	s.setupRoutes()

	for _, r := range s.router.Routes() {
		if r.Method == http.MethodPost && r.Path == "/api/crypto/decrypt" {
			t.Fatalf("SECURITY REGRESSION: public decryption oracle POST /api/crypto/decrypt is registered")
		}
	}

	// Also assert at the HTTP layer that the route is not handled.
	req := httptest.NewRequest(http.MethodPost, "/api/crypto/decrypt", nil)
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for POST /api/crypto/decrypt, got %d", w.Code)
	}
}

// TestUpdateTraderRequest_MaxDailyLoss verifies the trader create/update
// contract after P24a: max_daily_loss is a real, parsed field, and the
// removed system_prompt_template input is ignored (the engine never read
// it; the list endpoints derive the displayed template name from the live
// strategy config instead).
func TestUpdateTraderRequest_MaxDailyLoss(t *testing.T) {
	jsonData := `{
		"name": "Test Trader",
		"ai_model_id": "gpt-4",
		"exchange_id": "binance",
		"initial_balance": 1000,
		"scan_interval_minutes": 5,
		"max_daily_loss": 7.5,
		"system_prompt_template": "nof1"
	}`

	var req UpdateTraderRequest
	if err := json.Unmarshal([]byte(jsonData), &req); err != nil {
		t.Fatalf("Failed to unmarshal JSON: %v", err)
	}
	if req.Name == nil || *req.Name != "Test Trader" {
		t.Errorf("Name mismatch: got %v", req.Name)
	}
	if req.MaxDailyLoss == nil || *req.MaxDailyLoss != 7.5 {
		t.Errorf("MaxDailyLoss mismatch: expected 7.5, got %v", req.MaxDailyLoss)
	}
}


func TestVergexRoutesRemoved(t *testing.T) {
	// The Vergex/Claw402 signal service was removed in P2; none of its
	// routes may be registered anymore.
	gin.SetMode(gin.TestMode)
	s := &Server{router: gin.New()}
	s.setupRoutes()

	for _, r := range s.router.Routes() {
		if strings.HasPrefix(r.Path, "/api/vergex/") {
			t.Fatalf("removed Vergex route still registered: %s %s", r.Method, r.Path)
		}
	}
}
