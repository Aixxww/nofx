package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// workBuddyErrorBody is the exact error shape returned by stream-only
// OpenAI-compatible gateways such as WorkBuddy (captured 2026-12-07).
const workBuddyErrorBody = `{"code":11101,"msg":"Non-stream chat request is currently not supported","requestId":"21bb375f-429d-4825-b917-1b4ba4f393aa","retry_policy":{"retry":false}}`

// streamOnlyServer rejects non-stream requests with the WorkBuddy 400 and
// serves an SSE stream when "stream":true is present in the request body.
func streamOnlyServer(t *testing.T, requests *atomic.Int32, sawStream *atomic.Bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		if parsed["stream"] == true {
			sawStream.Store(true)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello \"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"world\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, workBuddyErrorBody)
	}))
}

func p36TestClient(url string) *Client {
	c := NewClient(WithAPIKey("test-key"), WithModel("deepseek-v4.1-flash")).(*Client)
	// NewClient resets BaseURL to the default provider endpoint when no
	// provider option is given, so pin both fields directly: the tests must
	// never reach a real API.
	c.Provider = ProviderCustom
	c.BaseURL = url
	// The default transport carries SSRF protection that blocks loopback;
	// swap in a plain client so tests can reach the httptest server.
	c.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	return c
}

func TestP36CallWithMessagesFallsBackToStreaming(t *testing.T) {
	var requests atomic.Int32
	var sawStream atomic.Bool
	srv := streamOnlyServer(t, &requests, &sawStream)
	defer srv.Close()

	got, err := p36TestClient(srv.URL).CallWithMessages("sys", "user")
	if err != nil {
		t.Fatalf("CallWithMessages returned error: %v", err)
	}
	if got != "Hello world" {
		t.Fatalf("content = %q, want %q", got, "Hello world")
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d, want 2 (non-stream attempt + stream fallback)", requests.Load())
	}
	if !sawStream.Load() {
		t.Fatal("server never saw a stream=true request")
	}
}

func TestP36CallWithRequestFallsBackToStreaming(t *testing.T) {
	var requests atomic.Int32
	var sawStream atomic.Bool
	srv := streamOnlyServer(t, &requests, &sawStream)
	defer srv.Close()

	req := &Request{Messages: []Message{{Role: "user", Content: "hi"}}}
	got, err := p36TestClient(srv.URL).CallWithRequest(req)
	if err != nil {
		t.Fatalf("CallWithRequest returned error: %v", err)
	}
	if got != "Hello world" {
		t.Fatalf("content = %q, want %q", got, "Hello world")
	}
	if requests.Load() != 2 || !sawStream.Load() {
		t.Fatalf("requests = %d sawStream = %v, want 2/true", requests.Load(), sawStream.Load())
	}
}

func TestP36Plain400DoesNotTriggerFallback(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"message":"invalid model name"}}`)
	}))
	defer srv.Close()

	_, err := p36TestClient(srv.URL).CallWithMessages("sys", "user")
	if err == nil || !strings.Contains(err.Error(), "invalid model name") {
		t.Fatalf("err = %v, want the original 400 surfaced", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1 (no fallback for unrelated 400s)", requests.Load())
	}
}

func TestP36NonStreamSuccessUnaffected(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"plain answer"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer srv.Close()

	got, err := p36TestClient(srv.URL).CallWithMessages("sys", "user")
	if err != nil {
		t.Fatalf("CallWithMessages returned error: %v", err)
	}
	if got != "plain answer" {
		t.Fatalf("content = %q, want %q", got, "plain answer")
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
}

func TestP36StreamFallbackFailureSurfaces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"stream":true`) {
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, `{"error":{"message":"upstream unavailable"}}`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, workBuddyErrorBody)
	}))
	defer srv.Close()

	_, err := p36TestClient(srv.URL).CallWithMessages("sys", "user")
	if err == nil || !strings.Contains(err.Error(), "upstream unavailable") {
		t.Fatalf("err = %v, want the streaming attempt's error surfaced", err)
	}
}

func TestIsStreamRequiredError(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{`API returned error (status 400): {"code":11101,"msg":"Non-stream chat request is currently not supported"}`, true},
		{"this endpoint only supports streaming responses", true},
		{"stream is required for this model", true},
		{"API returned error (status 429): rate limit exceeded", false},
		{"http2: stream error", false},
		{"API returned error (status 400): invalid model name", false},
		{"connection reset by peer", false},
	}
	for _, tc := range cases {
		if got := isStreamRequiredError(fmt.Errorf("%s", tc.msg)); got != tc.want {
			t.Errorf("isStreamRequiredError(%q) = %v, want %v", tc.msg, got, tc.want)
		}
	}
	if isStreamRequiredError(nil) {
		t.Error("isStreamRequiredError(nil) = true, want false")
	}
}
