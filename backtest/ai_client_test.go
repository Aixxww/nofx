package backtest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nofx/mcp"
)


// TestConfigureMCPClientCustomProviderDispatchesToClone pins the P21 E2E
// regression: configureMCPClient clones the manager's default client and
// calls SetAPIKey on the clone. CallWithMessages dispatches through the
// client's Hooks, which for the default client point at the client itself —
// a clone that kept the original Hooks sent every call to the ORIGINAL
// (DeepSeek default) endpoint with the original (empty) key, silently
// ignoring the configured custom provider. The configured endpoint must
// be the one that receives the call.
func TestConfigureMCPClientCustomProviderDispatchesToClone(t *testing.T) {
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"created": 0,
			"model":   "stub-model",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "pong"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
	defer srv.Close()

	cfg := BacktestConfig{}
	cfg.AICfg.Provider = "custom"
	cfg.AICfg.APIKey = "stub-key"
	cfg.AICfg.BaseURL = srv.URL + "/v1"
	cfg.AICfg.Model = "stub-model"

	// The production transport is the SSRF-guarded client, which rightly
	// refuses loopback destinations; swap in a plain client so this test
	// exercises dispatch only (SSRF policy is covered by security tests).
	base := mcp.New().(*mcp.Client)
	base.HTTPClient = &http.Client{}
	client, err := configureMCPClient(cfg, base)
	if err != nil {
		t.Fatalf("configureMCPClient: %v", err)
	}
	out, err := client.CallWithMessages("sys", "user")
	if err != nil {
		t.Fatalf("CallWithMessages: %v", err)
	}
	if out != "pong" {
		t.Fatalf("response = %q, want pong (call did not reach the custom endpoint)", out)
	}
	if !strings.HasSuffix(gotPath, "/chat/completions") {
		t.Fatalf("stub saw path %q, want .../chat/completions", gotPath)
	}
	if gotAuth != "Bearer stub-key" {
		t.Fatalf("stub saw Authorization %q, want Bearer stub-key", gotAuth)
	}
}
