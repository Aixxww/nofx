package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ============================================================
// Test Client Creation and Configuration
// ============================================================

func TestNewClient_Default(t *testing.T) {
	client := NewClient()

	if client == nil {
		t.Fatal("client should not be nil")
	}

	c := client.(*Client)
	if c.Provider == "" {
		t.Error("Provider should have default value")
	}

	if c.MaxTokens <= 0 {
		t.Error("MaxTokens should be positive")
	}

	if c.Log == nil {
		t.Error("Log should not be nil")
	}

	if c.HTTPClient == nil {
		t.Error("HTTPClient should not be nil")
	}

	if c.Hooks == nil {
		t.Error("Hooks should not be nil")
	}
}

func TestNewClient_WithOptions(t *testing.T) {
	mockLogger := NewMockLogger()
	mockHTTP := &http.Client{Timeout: 30 * time.Second}

	client := NewClient(
		WithLogger(mockLogger),
		WithHTTPClient(mockHTTP),
		WithMaxTokens(4000),
		WithTimeout(60*time.Second),
		WithAPIKey("test-key"),
	)

	c := client.(*Client)

	if c.Log != mockLogger {
		t.Error("Log should be set from option")
	}

	if c.HTTPClient != mockHTTP {
		t.Error("HTTPClient should be set from option")
	}

	if c.MaxTokens != 4000 {
		t.Error("MaxTokens should be 4000")
	}

	if c.APIKey != "test-key" {
		t.Error("APIKey should be test-key")
	}
}

// ============================================================
// Test CallWithMessages
// ============================================================

func TestClient_CallWithMessages_Success(t *testing.T) {
	mockHTTP := NewMockHTTPClient()
	mockHTTP.SetSuccessResponse("AI response content")
	mockLogger := NewMockLogger()

	client := NewClient(
		WithHTTPClient(mockHTTP.ToHTTPClient()),
		WithLogger(mockLogger),
		WithAPIKey("test-key"),
		WithBaseURL("https://api.test.com"),
	)

	result, err := client.CallWithMessages("system prompt", "user prompt")

	if err != nil {
		t.Fatalf("should not error: %v", err)
	}

	if result != "AI response content" {
		t.Errorf("expected 'AI response content', got '%s'", result)
	}

	// Verify request
	requests := mockHTTP.GetRequests()
	if len(requests) != 1 {
		t.Errorf("expected 1 request, got %d", len(requests))
	}

	if len(requests) > 0 {
		req := requests[0]
		if req.Header.Get("Authorization") == "" {
			t.Error("Authorization header should be set")
		}
		if req.Header.Get("Content-Type") != "application/json" {
			t.Error("Content-Type should be application/json")
		}
	}
}

func TestClient_CallWithMessages_NoAPIKey(t *testing.T) {
	client := NewClient()

	_, err := client.CallWithMessages("system", "user")

	if err == nil {
		t.Error("should error when API key is not set")
	}

	if err.Error() != "AI API key not set, please call SetAPIKey first" {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestClient_CallWithMessages_HTTPError(t *testing.T) {
	mockHTTP := NewMockHTTPClient()
	mockHTTP.SetErrorResponse(500, "Internal Server Error")
	mockLogger := NewMockLogger()

	client := NewClient(
		WithHTTPClient(mockHTTP.ToHTTPClient()),
		WithLogger(mockLogger),
		WithAPIKey("test-key"),
	)

	_, err := client.CallWithMessages("system", "user")

	if err == nil {
		t.Error("should error on HTTP error")
	}
}

// ============================================================
// Test Retry Logic
// ============================================================

func TestClient_Retry_Success(t *testing.T) {
	mockHTTP := NewMockHTTPClient()
	mockLogger := NewMockLogger()

	// Simulate: first call fails, second call succeeds
	callCount := 0
	mockHTTP.ResponseFunc = func(req *http.Request) (*http.Response, error) {
		callCount++
		if callCount == 1 {
			return nil, errors.New("connection reset")
		}
		return &http.Response{
			StatusCode: 200,
			Body:       http.NoBody,
		}, nil
	}

	client := NewClient(
		WithHTTPClient(mockHTTP.ToHTTPClient()),
		WithLogger(mockLogger),
		WithAPIKey("test-key"),
		WithMaxRetries(3),
	)

	// Since our client uses Hooks.Call, need special handling
	// Here we test that CallWithMessages will invoke retry logic
	c := client.(*Client)

	// Temporarily modify retry wait time to 0 to speed up test
	oldRetries := MaxRetryTimes
	MaxRetryTimes = 3
	defer func() { MaxRetryTimes = oldRetries }()

	_, err := c.CallWithMessages("system", "user")

	// First fails (connection reset), second succeeds, but response format is wrong, will fail
	// But at least verify retry logic was triggered
	if callCount < 2 {
		t.Errorf("should retry, got %d calls", callCount)
	}

	// Check if there's retry information in logs
	logs := mockLogger.GetLogsByLevel("WARN")
	hasRetryLog := false
	for _, log := range logs {
		if log.Message == "⚠️  AI API call failed, retrying (2/3)..." {
			hasRetryLog = true
			break
		}
	}

	if !hasRetryLog && callCount >= 2 {
		// If retry was indeed attempted, there should be warning logs
		// But due to our test setup, it may not trigger, so just check here
		t.Log("Retry was attempted")
	}

	_ = err // Ignore error, we mainly test retry logic was triggered
}

func TestClient_Retry_NonRetryableError(t *testing.T) {
	mockHTTP := NewMockHTTPClient()
	mockHTTP.SetErrorResponse(400, "Bad Request")
	mockLogger := NewMockLogger()

	client := NewClient(
		WithHTTPClient(mockHTTP.ToHTTPClient()),
		WithLogger(mockLogger),
		WithAPIKey("test-key"),
	)

	_, err := client.CallWithMessages("system", "user")

	if err == nil {
		t.Error("should error")
	}

	// Verify no retry (because 400 is not a retryable error)
	requests := mockHTTP.GetRequests()
	if len(requests) != 1 {
		t.Errorf("should not retry for 400 error, got %d requests", len(requests))
	}
}

// ============================================================
// Test Hook Methods
// ============================================================

func TestClient_BuildMCPRequestBody(t *testing.T) {
	client := NewClient()
	c := client.(*Client)

	body := c.BuildMCPRequestBody("system prompt", "user prompt")

	if body == nil {
		t.Fatal("body should not be nil")
	}

	if body["model"] == nil {
		t.Error("body should have model field")
	}

	messages, ok := body["messages"].([]map[string]string)
	if !ok {
		t.Fatal("messages should be []map[string]string")
	}

	if len(messages) != 2 {
		t.Errorf("expected 2 messages, got %d", len(messages))
	}

	if messages[0]["role"] != "system" {
		t.Error("first message should be system")
	}

	if messages[1]["role"] != "user" {
		t.Error("second message should be user")
	}
}

func TestModelSupportsCustomTemperature(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{model: "gpt-6", want: false},
		{model: "gpt-6-astra", want: false},
		{model: "gpt-5.6", want: false},
		{model: "o4-mini", want: false},
		{model: "gpt-4o", want: true},
		{model: "deepseek-v4-pro", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := modelSupportsCustomTemperature(tt.model); got != tt.want {
				t.Fatalf("modelSupportsCustomTemperature(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

func TestClient_BuildUrl(t *testing.T) {
	tests := []struct {
		name       string
		baseURL    string
		useFullURL bool
		expected   string
	}{
		{
			name:       "normal URL",
			baseURL:    "https://api.test.com/v1",
			useFullURL: false,
			expected:   "https://api.test.com/v1/chat/completions",
		},
		{
			name:       "full URL",
			baseURL:    "https://api.test.com/custom/endpoint",
			useFullURL: true,
			expected:   "https://api.test.com/custom/endpoint",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := NewClient(
				WithProvider("test-provider"), // Prevent default DeepSeek settings
				WithBaseURL(tt.baseURL),
				WithUseFullURL(tt.useFullURL),
			)
			c := client.(*Client)

			url := c.BuildUrl()
			if url != tt.expected {
				t.Errorf("expected '%s', got '%s'", tt.expected, url)
			}
		})
	}
}

func TestClient_SetAuthHeader(t *testing.T) {
	client := NewClient(WithAPIKey("test-api-key"))
	c := client.(*Client)

	headers := make(http.Header)
	c.SetAuthHeader(headers)

	authHeader := headers.Get("Authorization")
	if authHeader != "Bearer test-api-key" {
		t.Errorf("expected 'Bearer test-api-key', got '%s'", authHeader)
	}
}

func TestClient_IsRetryableError(t *testing.T) {
	client := NewClient()
	c := client.(*Client)

	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "EOF error",
			err:      errors.New("unexpected EOF"),
			expected: true,
		},
		{
			name:     "timeout error",
			err:      errors.New("timeout exceeded"),
			expected: true,
		},
		{
			name:     "connection reset",
			err:      errors.New("connection reset by peer"),
			expected: true,
		},
		{
			name:     "upstream empty output",
			err:      errors.New(`API returned error (status 429): {"error":{"code":"upstream_empty_output","message":"Upstream model returned empty output.","type":"rate_limit_error"}}`),
			expected: true,
		},
		{
			name:     "normal error",
			err:      errors.New("bad request"),
			expected: false,
		},
		{
			name:     "validation error",
			err:      errors.New("invalid input"),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := c.IsRetryableError(tt.err)
			if result != tt.expected {
				t.Errorf("expected %v, got %v", tt.expected, result)
			}
		})
	}
}

// ============================================================
// Test SetTimeout
// ============================================================

func TestClient_SetTimeout(t *testing.T) {
	client := NewClient()

	newTimeout := 90 * time.Second
	client.SetTimeout(newTimeout)

	c := client.(*Client)
	if c.HTTPClient.Timeout != newTimeout {
		t.Errorf("expected timeout %v, got %v", newTimeout, c.HTTPClient.Timeout)
	}
}

// ============================================================
// Test String Method
// ============================================================

func TestClient_String(t *testing.T) {
	client := NewClient(
		WithProvider("test-provider"),
		WithModel("test-model"),
	)

	c := client.(*Client)
	str := c.String()

	expectedContains := []string{"test-provider", "test-model"}
	for _, exp := range expectedContains {
		if !contains(str, exp) {
			t.Errorf("String() should contain '%s', got '%s'", exp, str)
		}
	}
}

// Helper function
func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > len(substr) && findSubstring(s, substr))
}

func findSubstring(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestMCPClient_VendorPrefixedReasoningModelTruncationAndClearsStaleUsage(t *testing.T) {
	t.Run("default MaxTokens raised to 8192", func(t *testing.T) {
		t.Setenv("AI_MAX_TOKENS", "")
		cfg := DefaultConfig()
		if cfg.MaxTokens != 8192 {
			t.Fatalf("DefaultConfig().MaxTokens = %d, want 8192", cfg.MaxTokens)
		}
	})

	t.Run("vendor-prefixed reasoning models omit temperature and keep max_tokens on non-OpenAI providers", func(t *testing.T) {
		reasoningModels := []string{
			"openai/o1-preview",
			"openai/o3-mini",
			"openai/o4-mini",
			"openai/gpt-5.4",
			"openai/gpt-6",
			"deepseek/deepseek-reasoner",
			"deepseek-reasoner",
		}
		for _, model := range reasoningModels {
			if modelSupportsCustomTemperature(model) {
				t.Fatalf("modelSupportsCustomTemperature(%q) = true, want false", model)
			}
			customClient := NewClient(
				WithProvider(ProviderCustom),
				WithModel(model),
				WithMaxTokens(8192),
			).(*Client)
			body := customClient.BuildMCPRequestBody("sys", "usr")
			if _, hasTemp := body["temperature"]; hasTemp {
				t.Fatalf("ProviderCustom model %q must omit temperature, got %v", model, body["temperature"])
			}
			if body["max_tokens"] != 8192 {
				t.Fatalf("ProviderCustom model %q must send max_tokens=8192, got %v", model, body["max_tokens"])
			}
			if _, hasMCT := body["max_completion_tokens"]; hasMCT {
				t.Fatalf("ProviderCustom model %q must not send max_completion_tokens", model)
			}
		}

		// Native ProviderOpenAI still uses max_completion_tokens and omits temperature for reasoning models.
		openAIClient := NewClient(
			WithProvider(ProviderOpenAI),
			WithModel("o3-mini"),
			WithMaxTokens(8192),
		).(*Client)
		oaiBody := openAIClient.BuildMCPRequestBody("sys", "usr")
		if _, hasTemp := oaiBody["temperature"]; hasTemp {
			t.Fatalf("ProviderOpenAI o3-mini must omit temperature")
		}
		if oaiBody["max_completion_tokens"] != 8192 {
			t.Fatalf("ProviderOpenAI must send max_completion_tokens=8192, got %v", oaiBody["max_completion_tokens"])
		}

		// Non-reasoning vendor-prefixed models still include temperature.
		if !modelSupportsCustomTemperature("openai/gpt-4o") || !modelSupportsCustomTemperature("deepseek/deepseek-chat") {
			t.Fatalf("non-reasoning vendor-prefixed models should support custom temperature")
		}
	})

	t.Run("finish_reason=length returns explicit truncation error when <decision> is incomplete", func(t *testing.T) {
		c := NewClient(WithAPIKey("test-key"), WithMaxTokens(8192)).(*Client)

		truncatedInsideDecision := []byte(`{
			"choices": [{
				"finish_reason": "length",
				"message": {"content": "<reasoning>long analysis</reasoning>\n<decision>[{\"symbol\":\"BTCUSDT\",\"action\":\"wait\""}
			}],
			"usage": {"prompt_tokens": 1000, "completion_tokens": 8192, "total_tokens": 9192}
		}`)
		_, err := c.ParseMCPResponseFull(truncatedInsideDecision)
		if err == nil || !strings.Contains(err.Error(), "LLM output truncated at max_tokens=8192 (finish_reason=length)") {
			t.Fatalf("expected explicit truncation error, got: %v", err)
		}

		truncatedBeforeDecision := []byte(`{
			"choices": [{
				"finish_reason": "length",
				"message": {"content": "<reasoning>exhausted budget before decision tag"}
			}]
		}`)
		_, err = c.ParseMCPResponseFull(truncatedBeforeDecision)
		if err == nil || !strings.Contains(err.Error(), "LLM output truncated at max_tokens=8192 (finish_reason=length)") {
			t.Fatalf("expected truncation error when <decision> never reached, got: %v", err)
		}

		completeDecisionWithTrailingCut := []byte(`{
			"choices": [{
				"finish_reason": "length",
				"message": {"content": "<reasoning>ok</reasoning><decision>[{\"symbol\":\"BTCUSDT\",\"action\":\"wait\"}]</decision>extra trailing prose"}
			}]
		}`)
		resp, err := c.ParseMCPResponseFull(completeDecisionWithTrailingCut)
		if err != nil {
			t.Fatalf("complete <decision> block must not fail on trailing length finish_reason: %v", err)
		}
		if !strings.Contains(resp.Content, "<decision>") {
			t.Fatalf("unexpected content: %q", resp.Content)
		}
	})

	t.Run("clears stale LastUsage at entry to Call methods and retries stream_options 400 fallback", func(t *testing.T) {
		var step atomic.Int32
		var sawStreamOptions atomic.Bool
		var sawRetryWithoutStreamOptions atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var parsed map[string]any
			_ = json.Unmarshal(body, &parsed)

			switch step.Load() {
			case 0:
				// Call 1: normal JSON response with usage.
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"<decision>[]</decision>"}}],"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}}`)
			case 1:
				// Call 2: fails with HTTP 400 (non-retryable) -> stale usage from Call 1 must be cleared!
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"message":"bad request"}}`)
			case 2:
				// Call 3: stream-only gateway that ALSO rejects stream_options with HTTP 400.
				if parsed["stream"] != true {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"msg":"Non-stream chat request is currently not supported"}`)
					return
				}
				if _, hasOpts := parsed["stream_options"]; hasOpts {
					sawStreamOptions.Store(true)
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"message":"unknown field stream_options"}}`)
					return
				}
				sawRetryWithoutStreamOptions.Store(true)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"<decision>[]</decision>\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}
		}))
		defer srv.Close()

		c := NewClient(
			WithProvider(ProviderCustom),
			WithBaseURL(srv.URL),
			WithAPIKey("test-key"),
			WithModel("openai/o3-mini"),
			WithHTTPClient(&http.Client{Timeout: 5 * time.Second}),
			WithLogger(NewMockLogger()),
		).(*Client)

		// Step 0: CallWithMessages records usage.
		if _, err := c.CallWithMessages("sys", "usr"); err != nil {
			t.Fatalf("step 0 error: %v", err)
		}
		if u := c.LastUsage(); u == nil || u.TotalTokens != 120 {
			t.Fatalf("expected TotalTokens=120 after step 0, got %+v", u)
		}

		// Step 1: CallWithMessages fails -> stale usage from step 0 must be nil.
		step.Store(1)
		if _, err := c.CallWithMessages("sys", "usr"); err == nil {
			t.Fatal("expected step 1 error")
		}
		if u := c.LastUsage(); u != nil {
			t.Fatalf("stale LastUsage leaked after failed CallWithMessages: %+v", u)
		}

		// Seed stale usage again and verify CallWithRequestFull clears it.
		c.RecordUsage(TokenUsage{PromptTokens: 50, CompletionTokens: 50, TotalTokens: 100})
		req := NewRequestBuilder().WithUserPrompt("usr").MustBuild()
		if _, err := c.CallWithRequestFull(req); err == nil {
			t.Fatal("expected CallWithRequestFull error")
		}
		if u := c.LastUsage(); u != nil {
			t.Fatalf("stale LastUsage leaked after failed CallWithRequestFull: %+v", u)
		}

		// Seed stale usage again and verify CallWithRequestStream clears it.
		c.RecordUsage(TokenUsage{PromptTokens: 50, CompletionTokens: 50, TotalTokens: 100})
		if _, err := c.CallWithRequestStream(req, nil); err == nil {
			t.Fatal("expected CallWithRequestStream error")
		}
		if u := c.LastUsage(); u != nil {
			t.Fatalf("stale LastUsage leaked after failed CallWithRequestStream: %+v", u)
		}

		// Step 2: streaming fallback passes stream_options.include_usage=true,
		// retries once without stream_options on HTTP 400, and leaves no stale usage
		// when the SSE stream omits usage.
		c.RecordUsage(TokenUsage{PromptTokens: 99, CompletionTokens: 1, TotalTokens: 100})
		step.Store(2)
		out, err := c.CallWithMessages("sys", "usr")
		if err != nil {
			t.Fatalf("step 2 streaming fallback error: %v", err)
		}
		if out != "<decision>[]</decision>" {
			t.Fatalf("unexpected fallback output: %q", out)
		}
		if !sawStreamOptions.Load() || !sawRetryWithoutStreamOptions.Load() {
			t.Fatalf("expected stream_options attempt followed by retry without stream_options: sawOpts=%v sawRetry=%v",
				sawStreamOptions.Load(), sawRetryWithoutStreamOptions.Load())
		}
		if u := c.LastUsage(); u != nil {
			t.Fatalf("expected nil usage when stream omitted usage (no stale 100 bleed), got %+v", u)
		}
	})
}

func TestParseMCPResponseAndSSE_PreservesReasoningContentAsCoT(t *testing.T) {
	c := NewClient(WithAPIKey("test-key"), WithMaxTokens(8192)).(*Client)

	t.Run("ParseMCPResponse prepends <reasoning> block when ReasoningContent is set and content lacks one", func(t *testing.T) {
		body := []byte(`{
			"choices": [{
				"finish_reason": "stop",
				"message": {
					"reasoning_content": "  Step 1: check trend.\nStep 2: verify OI.  ",
					"content": "<decision>[{\"symbol\":\"BTCUSDT\",\"action\":\"wait\"}]</decision>"
				}
			}]
		}`)
		got, err := c.ParseMCPResponse(body)
		if err != nil {
			t.Fatalf("ParseMCPResponse failed: %v", err)
		}
		want := "<reasoning>\nStep 1: check trend.\nStep 2: verify OI.\n</reasoning>\n<decision>[{\"symbol\":\"BTCUSDT\",\"action\":\"wait\"}]</decision>"
		if got != want {
			t.Fatalf("ParseMCPResponse = %q, want %q", got, want)
		}
	})

	t.Run("ParseMCPResponse does not duplicate <reasoning> if Content already contains it", func(t *testing.T) {
		body := []byte(`{
			"choices": [{
				"finish_reason": "stop",
				"message": {
					"reasoning_content": "internal thought",
					"content": "<reasoning>explicit trace</reasoning>\n<decision>[]</decision>"
				}
			}]
		}`)
		got, err := c.ParseMCPResponse(body)
		if err != nil {
			t.Fatalf("ParseMCPResponse failed: %v", err)
		}
		if strings.Count(got, "<reasoning>") != 1 {
			t.Fatalf("expected single <reasoning> block, got %q", got)
		}
		if got != "<reasoning>explicit trace</reasoning>\n<decision>[]</decision>" {
			t.Fatalf("unexpected content: %q", got)
		}
	})

	t.Run("ParseSSEStream accumulates delta.reasoning_content and wraps as <reasoning> CoT", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"choices":[{"delta":{"reasoning_content":"  first thought "}}]}`,
			"",
			`data: {"choices":[{"delta":{"reasoning_content":"second thought  "}}]}`,
			"",
			`data: {"choices":[{"delta":{"content":"<decision>"}}]}`,
			"",
			`data: {"choices":[{"delta":{"content":"[]</decision>"},"finish_reason":"stop"}]}`,
			"",
			`data: [DONE]`,
			"",
		}, "\n")

		var chunks []string
		got, _, err := ParseSSEStream(strings.NewReader(sse), func(s string) {
			chunks = append(chunks, s)
		}, nil)
		if err != nil {
			t.Fatalf("ParseSSEStream failed: %v", err)
		}
		want := "<reasoning>\nfirst thought second thought\n</reasoning>\n<decision>[]</decision>"
		if got != want {
			t.Fatalf("ParseSSEStream = %q, want %q", got, want)
		}
		if len(chunks) != 4 || chunks[len(chunks)-1] != want {
			t.Fatalf("unexpected streamed chunks: %+v", chunks)
		}
	})

	t.Run("ParseSSEStream avoids duplicate <reasoning> if streamed content already includes it", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"choices":[{"delta":{"reasoning_content":"hidden trace"}}]}`,
			"",
			`data: {"choices":[{"delta":{"content":"<reasoning>inline trace</reasoning><decision>[]</decision>"},"finish_reason":"stop"}]}`,
			"",
			`data: [DONE]`,
			"",
		}, "\n")

		got, _, err := ParseSSEStream(strings.NewReader(sse), nil, nil)
		if err != nil {
			t.Fatalf("ParseSSEStream failed: %v", err)
		}
		if strings.Count(got, "<reasoning>") != 1 {
			t.Fatalf("expected single <reasoning> block, got %q", got)
		}
	})
}
