package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	ProviderCustom = "custom"

	MCPClientTemperature = 0.5
)

var (
	DefaultTimeout = 120 * time.Second

	MaxRetryTimes = 3

	retryableErrors = []string{
		"EOF",
		"timeout",
		"connection reset",
		"connection refused",
		"temporary failure",
		"no such host",
		"stream error",   // HTTP/2 stream error
		"INTERNAL_ERROR", // Server internal error
		"status 429",     // Rate limit / upstream gateway throttling
		"rate_limit_error",
		"upstream_empty_output",
		"status 502", // Bad Gateway
		"status 503", // Service Unavailable
		"status 520", // Cloudflare origin error
		"status 524", // Cloudflare timeout
	}

	// TokenUsageCallback is called after each AI request with token usage info
	TokenUsageCallback func(usage TokenUsage)
)

// TokenUsage represents token usage from AI API response
type TokenUsage struct {
	Provider         string // native provider name
	Model            string
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// RecordUsage stores the token usage of a completed call on this client
// instance so the caller that issued the call can attribute the usage to its
// own work (e.g. a persisted decision record). Provider response parsers call
// this wherever they previously only fired the global TokenUsageCallback.
func (client *Client) RecordUsage(usage TokenUsage) {
	client.usageMu.Lock()
	defer client.usageMu.Unlock()
	u := usage
	client.LastCallUsage = &u
}

// ClearLastUsage resets the recorded token usage on this client instance so a
// subsequent call that fails or omits usage never leaks stale usage from an
// earlier call.
func (client *Client) ClearLastUsage() {
	client.usageMu.Lock()
	defer client.usageMu.Unlock()
	client.LastCallUsage = nil
}

// LastUsage returns a copy of the token usage reported for the most recent
// completed call made through this client, or nil when no call has reported
// usage yet (or the provider returned no usage block).
func (client *Client) LastUsage() *TokenUsage {
	client.usageMu.Lock()
	defer client.usageMu.Unlock()
	if client.LastCallUsage == nil {
		return nil
	}
	u := *client.LastCallUsage
	return &u
}

// Client AI API configuration
type Client struct {
	Provider   string
	APIKey     string
	BaseURL    string
	Model      string
	UseFullURL bool // Whether to use full URL (without appending /chat/completions)
	MaxTokens  int  // Maximum tokens for AI response

	HTTPClient *http.Client // Exported for sub-packages
	Log        Logger       // Exported for sub-packages
	Cfg        *Config      // Exported for sub-packages

	// LastCallUsage is the token usage of the most recent completed call made
	// through this client instance. Guarded by usageMu; read it via LastUsage
	// and write it via RecordUsage — do not access the field directly.
	LastCallUsage *TokenUsage
	usageMu       sync.Mutex

	// Hooks are used to implement dynamic dispatch (polymorphism)
	// When provider.DeepSeekClient embeds Client, Hooks point to DeepSeekClient
	// This way methods called in Call() are automatically dispatched to the overridden version
	Hooks ClientHooks
}

// New creates default client (backward compatible)
//
// Deprecated: Recommend using NewClient(...opts) for better flexibility
func New() AIClient {
	return NewClient()
}

// NewClient creates client (supports options pattern)
//
// Usage examples:
//
//	// Basic usage (backward compatible)
//	client := mcp.NewClient()
//
//	// Custom logger
//	client := mcp.NewClient(mcp.WithLogger(customLogger))
//
//	// Custom timeout
//	client := mcp.NewClient(mcp.WithTimeout(60*time.Second))
//
//	// Combine multiple options
//	client := mcp.NewClient(
//	    mcp.WithDeepSeekConfig("sk-xxx"),
//	    mcp.WithLogger(customLogger),
//	    mcp.WithTimeout(60*time.Second),
//	)
func NewClient(opts ...ClientOption) AIClient {
	// 1. Create default config
	cfg := DefaultConfig()

	// 2. Apply user options
	for _, opt := range opts {
		opt(cfg)
	}

	// 3. Create client instance
	client := &Client{
		Provider:   cfg.Provider,
		APIKey:     cfg.APIKey,
		BaseURL:    cfg.BaseURL,
		Model:      cfg.Model,
		MaxTokens:  cfg.MaxTokens,
		UseFullURL: cfg.UseFullURL,
		HTTPClient: cfg.HTTPClient,
		Log:        cfg.Logger,
		Cfg:        cfg,
	}

	// 4. Set default Provider (if not set)
	if client.Provider == "" {
		client.Provider = ProviderDeepSeek
		client.BaseURL = DefaultDeepSeekBaseURL
		client.Model = DefaultDeepSeekModel
	}

	// 5. Set hooks to point to self
	client.Hooks = client

	return client
}

// ApplyCustomAPIURL sets BaseURL and UseFullURL from apiURL. If apiURL ends
// with "#", the trailing "#" is stripped and UseFullURL is set to true so
// BuildUrl sends requests to BaseURL verbatim without appending a path suffix.
func (client *Client) ApplyCustomAPIURL(apiURL string) {
	if strings.HasSuffix(apiURL, "#") {
		client.BaseURL = strings.TrimSuffix(apiURL, "#")
		client.UseFullURL = true
	} else {
		client.BaseURL = apiURL
		client.UseFullURL = false
	}
}

// SetCustomAPI sets custom OpenAI-compatible API
func (client *Client) SetAPIKey(apiKey, apiURL, customModel string) {
	client.Provider = ProviderCustom
	client.APIKey = apiKey
	client.ApplyCustomAPIURL(apiURL)
	client.Model = customModel
}

func (client *Client) SetTimeout(timeout time.Duration) {
	client.HTTPClient.Timeout = timeout
}

// CallWithMessages template method - fixed retry flow (cannot be overridden)
func (client *Client) CallWithMessages(systemPrompt, userPrompt string) (string, error) {
	client.ClearLastUsage()
	if client.APIKey == "" {
		return "", fmt.Errorf("AI API key not set, please call SetAPIKey first")
	}

	// Fixed retry flow
	var lastErr error
	maxRetries := client.Cfg.MaxRetries

	for attempt := 1; attempt <= maxRetries; attempt++ {
		if attempt > 1 {
			client.Log.Warnf("⚠️  AI API call failed, retrying (%d/%d)...", attempt, maxRetries)
		}

		// Call the fixed single-call flow
		result, err := client.Hooks.Call(systemPrompt, userPrompt)
		if err == nil {
			if attempt > 1 {
				client.Log.Infof("✓ AI API retry succeeded")
			}
			return result, nil
		}

		lastErr = err
		// Check if error is retryable via hooks (supports custom retry strategy)
		if !client.Hooks.IsRetryableError(err) {
			return "", err
		}

		// Wait before retry
		if attempt < maxRetries {
			waitTime := client.Cfg.RetryWaitBase * time.Duration(attempt)
			client.Log.Infof("⏳ Waiting %v before retry...", waitTime)
			if err := sleepWithContext(context.Background(), waitTime); err != nil {
				return "", err
			}
		}
	}

	return "", fmt.Errorf("still failed after %d retries: %w", maxRetries, lastErr)
}

func (client *Client) SetAuthHeader(reqHeader http.Header) {
	reqHeader.Set("Authorization", fmt.Sprintf("Bearer %s", client.APIKey))
}

// modelSupportsCustomTemperature reports whether the target model accepts a
// non-default temperature. Reasoning models (gpt-5/6 families, o-series,
// deepseek-reasoner — including vendor-prefixed IDs on OpenRouter/custom
// gateways like "openai/o3-mini" or "deepseek/deepseek-reasoner") reject or
// ignore custom temperature, so temperature must be omitted for them.
func modelSupportsCustomTemperature(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(m, "/"); idx >= 0 {
		m = m[idx+1:]
	}
	return !strings.HasPrefix(m, "gpt-5") &&
		!strings.HasPrefix(m, "gpt-6") &&
		!strings.HasPrefix(m, "o1") &&
		!strings.HasPrefix(m, "o3") &&
		!strings.HasPrefix(m, "o4") &&
		!strings.HasPrefix(m, "deepseek-reasoner")
}

func (client *Client) BuildMCPRequestBody(systemPrompt, userPrompt string) map[string]any {
	// Build messages array
	messages := []map[string]string{}

	// If system prompt exists, add system message
	if systemPrompt != "" {
		messages = append(messages, map[string]string{
			"role":    "system",
			"content": systemPrompt,
		})
	}
	// Add user message
	messages = append(messages, map[string]string{
		"role":    "user",
		"content": userPrompt,
	})

	// Guard: truncate messages if they would exceed the model's context window
	if client.Cfg.MaxContext > 0 {
		truncated, removed := truncateMessages(messages, client.Cfg.MaxContext, client.MaxTokens)
		if removed > 0 {
			client.Log.Warnf("⚠️  [%s] Context guard: truncated %d oldest messages to fit within %d token limit",
				client.String(), removed, client.Cfg.MaxContext)
			messages = truncated
		}
	}

	// Build request body
	requestBody := map[string]interface{}{
		"model":    client.Model,
		"messages": messages,
	}
	if modelSupportsCustomTemperature(client.Model) {
		requestBody["temperature"] = client.Cfg.Temperature
	}
	// OpenAI newer models use max_completion_tokens instead of max_tokens
	if client.Provider == ProviderOpenAI {
		requestBody["max_completion_tokens"] = client.MaxTokens
	} else {
		requestBody["max_tokens"] = client.MaxTokens
	}
	return requestBody
}

// MarshalRequestBody can be used to marshal the request body and can be overridden
func (client *Client) MarshalRequestBody(requestBody map[string]any) ([]byte, error) {
	jsonData, err := json.Marshal(requestBody)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize request: %w", err)
	}
	return jsonData, nil
}

// FormatContentWithReasoning wraps non-empty reasoning in a <reasoning> CoT
// block prepended to content unless content already contains <reasoning>.
func FormatContentWithReasoning(content, reasoning string) string {
	trimmed := strings.TrimSpace(reasoning)
	if trimmed == "" || strings.Contains(strings.ToLower(content), "<reasoning>") {
		return content
	}
	return "<reasoning>\n" + trimmed + "\n</reasoning>\n" + content
}

func (client *Client) ParseMCPResponse(body []byte) (string, error) {
	r, err := client.ParseMCPResponseFull(body)
	if err != nil {
		return "", err
	}
	return FormatContentWithReasoning(r.Content, r.ReasoningContent), nil
}

// IsDecisionIncomplete reports whether an LLM response that stopped at the
// output token ceiling failed to emit a complete <decision>...</decision> JSON
// array block.
func IsDecisionIncomplete(content string) bool {
	openIdx := strings.Index(content, "<decision>")
	if openIdx < 0 {
		return true
	}
	afterOpen := content[openIdx+len("<decision>"):]
	closeIdx := strings.Index(afterOpen, "</decision>")
	if closeIdx < 0 {
		return true
	}
	inner := strings.TrimSpace(afterOpen[:closeIdx])
	if inner == "" {
		return true
	}
	lowerInner := strings.ToLower(inner)
	if strings.HasPrefix(lowerInner, "```json") {
		inner = strings.TrimSpace(inner[len("```json"):])
		if endFence := strings.LastIndex(inner, "```"); endFence >= 0 {
			inner = strings.TrimSpace(inner[:endFence])
		} else {
			return true
		}
	} else if strings.HasPrefix(inner, "```") {
		inner = strings.TrimSpace(inner[len("```"):])
		if endFence := strings.LastIndex(inner, "```"); endFence >= 0 {
			inner = strings.TrimSpace(inner[:endFence])
		} else {
			return true
		}
	}
	if !strings.HasPrefix(inner, "[") || !strings.HasSuffix(inner, "]") {
		return true
	}
	return !json.Valid([]byte(inner))
}

// ParseMCPResponseFull parses the OpenAI-format response body and returns both
// the text content and any tool calls.
func (client *Client) ParseMCPResponseFull(body []byte) (*LLMResponse, error) {
	var result struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          string     `json:"content"`
				ReasoningContent string     `json:"reasoning_content"`
				ToolCalls        []ToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}

	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	if len(result.Choices) == 0 {
		return nil, fmt.Errorf("API returned empty response")
	}

	// Record token usage on this client instance (so the issuing caller can
	// attribute it) and report it via the global callback when set.
	usage := TokenUsage{
		Provider:         client.Provider,
		Model:            client.Model,
		PromptTokens:     result.Usage.PromptTokens,
		CompletionTokens: result.Usage.CompletionTokens,
		TotalTokens:      result.Usage.TotalTokens,
	}
	client.RecordUsage(usage)
	if TokenUsageCallback != nil && usage.TotalTokens > 0 {
		TokenUsageCallback(usage)
	}

	choice := result.Choices[0]
	msg := choice.Message
	if finishReason := strings.TrimSpace(choice.FinishReason); finishReason == "length" && IsDecisionIncomplete(msg.Content) {
		return nil, fmt.Errorf("LLM output truncated at max_tokens=%d (finish_reason=%s)", client.MaxTokens, finishReason)
	}
	return &LLMResponse{
		Content:          msg.Content,
		ReasoningContent: msg.ReasoningContent,
		ToolCalls:        msg.ToolCalls,
	}, nil
}

func (client *Client) BuildUrl() string {
	if client.UseFullURL {
		return client.BaseURL
	}
	return fmt.Sprintf("%s/chat/completions", client.BaseURL)
}

func (client *Client) BuildRequest(url string, jsonData []byte) (*http.Request, error) {
	// Create HTTP request
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, fmt.Errorf("fail to build request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	// Set auth header via hooks (supports overriding)
	client.Hooks.SetAuthHeader(req.Header)

	return req, nil
}

func contextFromRequest(req *Request) context.Context {
	if req != nil && req.Ctx != nil {
		return req.Ctx
	}
	return context.Background()
}

func (client *Client) buildHTTPRequestWithContext(ctx context.Context, url string, jsonData []byte) (*http.Request, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	httpReq, err := client.Hooks.BuildRequest(url, jsonData)
	if err != nil {
		return nil, err
	}
	return httpReq.WithContext(ctx), nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Call single AI API call (fixed flow, cannot be overridden)
func (client *Client) Call(systemPrompt, userPrompt string) (string, error) {
	// Print current AI configuration
	client.Log.Infof("📡 [%s] Request AI Server: BaseURL: %s", client.String(), client.BaseURL)
	client.Log.Debugf("[%s] UseFullURL: %v", client.String(), client.UseFullURL)
	if len(client.APIKey) > 8 {
		client.Log.Debugf("[%s]   API Key: %s...%s", client.String(), client.APIKey[:4], client.APIKey[len(client.APIKey)-4:])
	}

	// Step 1: Build request body (via hooks for dynamic dispatch)
	requestBody := client.Hooks.BuildMCPRequestBody(systemPrompt, userPrompt)

	// Step 2: Serialize request body (via hooks for dynamic dispatch)
	jsonData, err := client.Hooks.MarshalRequestBody(requestBody)
	if err != nil {
		return "", err
	}

	// Step 3: Build URL (via hooks for dynamic dispatch)
	url := client.Hooks.BuildUrl()
	client.Log.Infof("📡 [MCP %s] Request URL: %s", client.String(), url)

	// Step 4: Create HTTP request (fixed logic)
	req, err := client.Hooks.BuildRequest(url, jsonData)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	// Step 5: Send HTTP request (fixed logic)
	resp, err := client.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	// Step 6: Read response body (fixed logic)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response: %w", err)
	}

	// Step 7: Check HTTP status code (fixed logic)
	if resp.StatusCode != http.StatusOK {
		callErr := fmt.Errorf("API returned error (status %d): %s", resp.StatusCode, string(body))
		// Some OpenAI-compatible providers (e.g. WorkBuddy) reject non-stream
		// chat requests outright. Retry once with stream=true and accumulate
		// the SSE response instead of failing the call.
		if client.supportsStreamFallback() && isStreamRequiredError(callErr) {
			client.Log.Warnf("⚠️  [%s] Provider requires streaming chat requests; retrying with stream=true", client.String())
			return client.callStreamingFallback(requestBody)
		}
		return "", callErr
	}

	// Step 8: Parse response (via hooks for dynamic dispatch)
	result, err := client.Hooks.ParseMCPResponse(body)
	if err != nil {
		return "", fmt.Errorf("fail to parse AI server response: %w", err)
	}

	return result, nil
}

// isStreamRequiredError reports whether an API error indicates the provider
// only accepts streaming chat requests. It matches the wording used by
// stream-only OpenAI-compatible gateways (e.g. WorkBuddy: "Non-stream chat
// request is currently not supported").
func isStreamRequiredError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if !strings.Contains(s, "stream") {
		return false
	}
	return strings.Contains(s, "non-stream") ||
		strings.Contains(s, "not supported") ||
		strings.Contains(s, "stream is required") ||
		strings.Contains(s, "streaming is required") ||
		strings.Contains(s, "only supports streaming")
}

// supportsStreamFallback reports whether the streaming fallback may be used
// for this provider. Claude uses the Anthropic SSE dialect, which
// ParseSSEStream does not speak, so it is excluded.
func (client *Client) supportsStreamFallback() bool {
	return client.Provider != ProviderClaude
}

// callStreamingFallback re-sends an already-built request body with
// stream=true (requesting stream_options.include_usage=true, with a single
// fallback retry without stream_options on HTTP 400) and accumulates the SSE
// response into the final text. Token usage from the stream is recorded
// exactly like a normal call.
func (client *Client) callStreamingFallback(requestBody map[string]any) (string, error) {
	resp, err := client.doStreamingFallbackRequest(requestBody, true)
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusBadRequest {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		client.Log.Warnf("⚠️  [%s] Streaming request with stream_options rejected (HTTP 400); retrying once without stream_options", client.String())
		resp, err = client.doStreamingFallbackRequest(requestBody, false)
		if err != nil {
			return "", err
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("API returned error (status %d): %s", resp.StatusCode, string(body))
	}

	text, usage, err := ParseSSEStream(resp.Body, nil, nil)
	if usage != nil {
		u := *usage
		if u.Provider == "" {
			u.Provider = client.Provider
		}
		if u.Model == "" {
			u.Model = client.Model
		}
		client.RecordUsage(u)
	}
	ReportStreamUsage(usage, client.Provider, client.Model)
	return text, err
}

func (client *Client) doStreamingFallbackRequest(requestBody map[string]any, includeStreamOptions bool) (*http.Response, error) {
	streamBody := make(map[string]any, len(requestBody)+2)
	for k, v := range requestBody {
		if !includeStreamOptions && k == "stream_options" {
			continue
		}
		streamBody[k] = v
	}
	streamBody["stream"] = true
	if includeStreamOptions {
		streamBody["stream_options"] = map[string]any{"include_usage": true}
	}

	jsonData, err := client.Hooks.MarshalRequestBody(streamBody)
	if err != nil {
		return nil, err
	}

	url := client.Hooks.BuildUrl()
	httpReq, err := client.Hooks.BuildRequest(url, jsonData)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := client.HTTPClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to send streaming request: %w", err)
	}
	return resp, nil
}

func (client *Client) String() string {
	return fmt.Sprintf("[Provider: %s, Model: %s]",
		client.Provider, client.Model)
}

// BaseClient returns the underlying *Client (satisfies ClientEmbedder interface).
func (c *Client) BaseClient() *Client { return c }

// IsRetryableError determines if error is retryable (network errors, timeouts, etc.)
func (client *Client) IsRetryableError(err error) bool {
	if err == nil {
		return false
	}
	var policy interface{ Retryable() bool }
	if errors.As(err, &policy) && !policy.Retryable() {
		return false
	}
	errStr := err.Error()
	// Network errors, timeouts, EOF, etc. can be retried
	for _, retryable := range client.Cfg.RetryableErrors {
		if strings.Contains(errStr, retryable) {
			return true
		}
	}
	return false
}

// ============================================================
// Builder Pattern API (Advanced Features)
// ============================================================

// CallWithRequest calls AI API using Request object (supports advanced features)
func (client *Client) CallWithRequest(req *Request) (string, error) {
	client.ClearLastUsage()
	if client.APIKey == "" {
		return "", fmt.Errorf("AI API key not set, please call SetAPIKey first")
	}

	// If Model is not set in Request, use Client's Model
	if req.Model == "" {
		req.Model = client.Model
	}

	// Fixed retry flow
	var lastErr error
	maxRetries := client.Cfg.MaxRetries

	for attempt := 1; attempt <= maxRetries; attempt++ {
		if attempt > 1 {
			client.Log.Warnf("⚠️  AI API call failed, retrying (%d/%d)...", attempt, maxRetries)
		}

		// Call single request
		result, err := client.callWithRequest(req)
		if err == nil {
			if attempt > 1 {
				client.Log.Infof("✓ AI API retry succeeded")
			}
			return result, nil
		}

		// Stream-only providers (e.g. WorkBuddy) reject the non-stream
		// request; serve the call through the SSE path instead.
		if client.supportsStreamFallback() && isStreamRequiredError(err) {
			client.Log.Warnf("⚠️  [%s] Provider requires streaming chat requests; retrying with stream=true", client.String())
			return client.CallWithRequestStream(req, nil)
		}

		lastErr = err
		// Check if error is retryable
		if !client.Hooks.IsRetryableError(err) {
			return "", err
		}

		// Wait before retry
		if attempt < maxRetries {
			waitTime := client.Cfg.RetryWaitBase * time.Duration(attempt)
			client.Log.Infof("⏳ Waiting %v before retry...", waitTime)
			if err := sleepWithContext(contextFromRequest(req), waitTime); err != nil {
				return "", err
			}
		}
	}

	return "", fmt.Errorf("still failed after %d retries: %w", maxRetries, lastErr)
}

// CallWithRequestFull calls the AI API and returns both text content and tool calls.
func (client *Client) CallWithRequestFull(req *Request) (*LLMResponse, error) {
	client.ClearLastUsage()
	if client.APIKey == "" {
		return nil, fmt.Errorf("AI API key not set, please call SetAPIKey first")
	}
	if req.Model == "" {
		req.Model = client.Model
	}

	var lastErr error
	maxRetries := client.Cfg.MaxRetries
	for attempt := 1; attempt <= maxRetries; attempt++ {
		if attempt > 1 {
			client.Log.Warnf("⚠️  AI API call failed, retrying (%d/%d)...", attempt, maxRetries)
		}
		result, err := client.callWithRequestFull(req)
		if err == nil {
			return result, nil
		}
		lastErr = err
		if !client.Hooks.IsRetryableError(err) {
			return nil, err
		}
		if attempt < maxRetries {
			waitTime := client.Cfg.RetryWaitBase * time.Duration(attempt)
			if err := sleepWithContext(contextFromRequest(req), waitTime); err != nil {
				return nil, err
			}
		}
	}
	return nil, fmt.Errorf("still failed after %d retries: %w", maxRetries, lastErr)
}

// callWithRequestFull single call that returns LLMResponse (content + tool calls).
func (client *Client) callWithRequestFull(req *Request) (*LLMResponse, error) {
	client.Log.Infof("📡 [%s] Request AI Server (full): BaseURL: %s", client.String(), client.BaseURL)

	requestBody := client.Hooks.BuildRequestBodyFromRequest(req)
	jsonData, err := client.Hooks.MarshalRequestBody(requestBody)
	if err != nil {
		return nil, err
	}

	url := client.Hooks.BuildUrl()
	httpReq, err := client.buildHTTPRequestWithContext(contextFromRequest(req), url, jsonData)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := client.HTTPClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("API returned error (status %d): %s", resp.StatusCode, string(body))
	}

	return client.Hooks.ParseMCPResponseFull(body)
}

// callWithRequest single AI API call (using Request object)
func (client *Client) callWithRequest(req *Request) (string, error) {
	// Print current AI configuration
	client.Log.Infof("📡 [%s] Request AI Server with Builder: BaseURL: %s", client.String(), client.BaseURL)
	client.Log.Debugf("[%s] Messages count: %d", client.String(), len(req.Messages))

	requestBody := client.Hooks.BuildRequestBodyFromRequest(req)

	jsonData, err := client.Hooks.MarshalRequestBody(requestBody)
	if err != nil {
		return "", err
	}

	url := client.Hooks.BuildUrl()
	client.Log.Infof("📡 [MCP %s] Request URL: %s", client.String(), url)

	httpReq, err := client.buildHTTPRequestWithContext(contextFromRequest(req), url, jsonData)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := client.HTTPClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("API returned error (status %d): %s", resp.StatusCode, string(body))
	}

	result, err := client.Hooks.ParseMCPResponse(body)
	if err != nil {
		return "", fmt.Errorf("fail to parse AI server response: %w", err)
	}

	return result, nil
}

// BuildRequestBodyFromRequest builds request body from Request object
func (client *Client) BuildRequestBodyFromRequest(req *Request) map[string]any {
	// Convert Message to API format — must use map[string]any to support
	// tool-call messages (tool_calls, tool_call_id fields).
	messages := make([]map[string]any, 0, len(req.Messages))
	for _, msg := range req.Messages {
		m := map[string]any{"role": msg.Role}
		if len(msg.ToolCalls) > 0 {
			// Assistant message that contains tool invocations.
			// content must be null/omitted for OpenAI compatibility.
			m["tool_calls"] = msg.ToolCalls
		} else if msg.ToolCallID != "" {
			// Tool result message (role="tool").
			m["tool_call_id"] = msg.ToolCallID
			m["content"] = msg.Content
		} else {
			m["content"] = msg.Content
		}
		// DeepSeek thinking models require reasoning_content to be echoed back
		// in multi-turn conversations when present in assistant messages.
		if msg.ReasoningContent != "" {
			m["reasoning_content"] = msg.ReasoningContent
		}
		messages = append(messages, m)
	}

	// Guard: truncate messages if they would exceed the model's context window
	maxOut := client.MaxTokens
	if req.MaxTokens != nil {
		maxOut = *req.MaxTokens
	}
	if client.Cfg.MaxContext > 0 {
		truncated, removed := truncateMessagesAny(messages, client.Cfg.MaxContext, maxOut)
		if removed > 0 {
			client.Log.Warnf("⚠️  [%s] Context guard: truncated %d oldest messages to fit within %d token limit",
				client.String(), removed, client.Cfg.MaxContext)
			messages = truncated
		}
	}

	// Build basic request body
	requestBody := map[string]interface{}{
		"model":    req.Model,
		"messages": messages,
	}

	// Add optional parameters (only add non-nil parameters)
	if modelSupportsCustomTemperature(req.Model) {
		if req.Temperature != nil {
			requestBody["temperature"] = *req.Temperature
		} else {
			// If not set in Request, use Client's configuration
			requestBody["temperature"] = client.Cfg.Temperature
		}
	}

	// OpenAI newer models use max_completion_tokens instead of max_tokens
	tokenKey := "max_tokens"
	if client.Provider == ProviderOpenAI {
		tokenKey = "max_completion_tokens"
	}
	if req.MaxTokens != nil {
		requestBody[tokenKey] = *req.MaxTokens
	} else {
		// If not set in Request, use Client's MaxTokens
		requestBody[tokenKey] = client.MaxTokens
	}

	if req.TopP != nil {
		requestBody["top_p"] = *req.TopP
	}

	if req.FrequencyPenalty != nil {
		requestBody["frequency_penalty"] = *req.FrequencyPenalty
	}

	if req.PresencePenalty != nil {
		requestBody["presence_penalty"] = *req.PresencePenalty
	}

	if len(req.Stop) > 0 {
		requestBody["stop"] = req.Stop
	}

	if len(req.Tools) > 0 {
		requestBody["tools"] = req.Tools
	}

	if req.ToolChoice != "" {
		requestBody["tool_choice"] = req.ToolChoice
	}

	if req.Stream {
		requestBody["stream"] = true
	}

	return requestBody
}

// CallWithRequestStream streams the LLM response via SSE (Server-Sent Events).
// onChunk is called with the full accumulated text so far after each received chunk.
// Returns the complete final text when the stream ends.
//
// Idle timeout: if no chunk arrives for 30 seconds the stream is cancelled automatically.
// This prevents the scanner from blocking indefinitely on a hung or stalled connection.
func (client *Client) CallWithRequestStream(req *Request, onChunk func(string)) (string, error) {
	client.ClearLastUsage()
	if client.APIKey == "" {
		return "", fmt.Errorf("AI API key not set")
	}
	if req.Model == "" {
		req.Model = client.Model
	}
	req.Stream = true

	requestBody := client.Hooks.BuildRequestBodyFromRequest(req)
	jsonData, err := client.Hooks.MarshalRequestBody(requestBody)
	if err != nil {
		return "", err
	}

	url := client.Hooks.BuildUrl()
	httpReq, err := client.buildHTTPRequestWithContext(contextFromRequest(req), url, jsonData)
	if err != nil {
		return "", err
	}

	// Idle-timeout watchdog: cancel the request if no SSE line arrives for 60 seconds.
	// This breaks the scanner out of an indefinitely blocking Read on a hung connection.
	const idleTimeout = 60 * time.Second
	ctx, cancel := context.WithCancel(contextFromRequest(req))
	defer cancel()
	resetCh := make(chan struct{}, 1)
	go func() {
		t := time.NewTimer(idleTimeout)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				cancel() // idle timeout: kill the connection
				return
			case <-resetCh:
				// received a line — reset the idle timer
				if !t.Stop() {
					select {
					case <-t.C:
					default:
					}
				}
				t.Reset(idleTimeout)
			}
		}
	}()

	httpReq = httpReq.WithContext(ctx)
	resp, err := client.HTTPClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("streaming request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("API error (status %d): %s", resp.StatusCode, string(body))
	}

	text, usage, err := ParseSSEStream(resp.Body, onChunk, func() {
		select {
		case resetCh <- struct{}{}:
		default:
		}
	})
	if usage != nil {
		u := *usage
		if u.Provider == "" {
			u.Provider = client.Provider
		}
		if u.Model == "" {
			u.Model = client.Model
		}
		client.RecordUsage(u)
	}
	ReportStreamUsage(usage, client.Provider, client.Model)
	return text, err
}

type sseStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"delta"`
		Message struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"message"`
		Text         string  `json:"text"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage,omitempty"`
}

func sseData(line string) (string, bool) {
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	// The optional space after ':' is not required by the SSE specification.
	return strings.TrimSpace(strings.TrimPrefix(line, "data:")), true
}

// ParseSSEStream reads an SSE response body, accumulates text deltas,
// and calls onChunk with the full accumulated text after each chunk.
// It accepts OpenAI delta chunks, final message chunks, and legacy text chunks.
// If onLine is non-nil, it is called after each raw SSE line is scanned
// (useful for resetting idle-timeout watchdogs).
// Returns the complete accumulated text and any parsed token usage (nil if absent).
func ParseSSEStream(body io.Reader, onChunk func(string), onLine func()) (string, *TokenUsage, error) {
	var accumulated strings.Builder
	var reasoning strings.Builder
	var usage *TokenUsage
	scanner := bufio.NewScanner(body)
	// Scanner defaults to 64 KiB. Some gateways put a complete final response
	// on one SSE line, so allow a bounded large event instead of dropping it.
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)

	var eventData []string
	completed := false
	finishSeen := false
	var parseErr error
	processEvent := func() {
		if len(eventData) == 0 || completed || parseErr != nil {
			return
		}
		data := strings.Join(eventData, "\n")
		eventData = eventData[:0]
		if strings.TrimSpace(data) == "[DONE]" {
			completed = true
			return
		}
		var chunk sseStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			parseErr = fmt.Errorf("malformed SSE data event: %w", err)
			return
		}
		if chunk.Usage != nil && chunk.Usage.TotalTokens > 0 {
			usage = &TokenUsage{
				PromptTokens:     chunk.Usage.PromptTokens,
				CompletionTokens: chunk.Usage.CompletionTokens,
				TotalTokens:      chunk.Usage.TotalTokens,
			}
		}
		if len(chunk.Choices) == 0 {
			return
		}
		choice := chunk.Choices[0]
		if choice.FinishReason != nil {
			// Usage-only events commonly follow the finish chunk. Keep parsing
			// until [DONE]/EOF so settled token usage is not discarded.
			finishSeen = true
		}
		updated := false
		if choice.Delta.ReasoningContent != "" {
			reasoning.WriteString(choice.Delta.ReasoningContent)
			updated = true
		}
		if choice.Message.ReasoningContent != "" {
			reasoning.Reset()
			reasoning.WriteString(choice.Message.ReasoningContent)
			updated = true
		}
		switch {
		case choice.Delta.Content != "":
			accumulated.WriteString(choice.Delta.Content)
			updated = true
		case choice.Message.Content != "":
			accumulated.Reset()
			accumulated.WriteString(choice.Message.Content)
			updated = true
		case choice.Text != "":
			accumulated.WriteString(choice.Text)
			updated = true
		}
		if !updated {
			return
		}
		if onChunk != nil {
			onChunk(FormatContentWithReasoning(accumulated.String(), reasoning.String()))
		}
	}

	for scanner.Scan() {
		if onLine != nil {
			onLine()
		}
		line := scanner.Text()
		if line == "" {
			processEvent()
			if completed || parseErr != nil {
				break
			}
			continue
		}
		if data, ok := sseData(line); ok {
			eventData = append(eventData, data)
		}
	}
	processEvent()

	finalText := FormatContentWithReasoning(accumulated.String(), reasoning.String())
	if err := scanner.Err(); err != nil {
		return finalText, usage, fmt.Errorf("stream interrupted: %w", err)
	}
	if parseErr != nil {
		return finalText, usage, parseErr
	}
	if !completed && !finishSeen {
		return finalText, usage, fmt.Errorf("stream ended without a completion marker")
	}

	return finalText, usage, nil
}

// DescribeSSEBody returns bounded, content-free diagnostics for an SSE body.
// It intentionally reports only shape counters so prompts and model output are
// never copied into logs or errors.
func DescribeSSEBody(body []byte) string {
	var lines, dataLines, jsonLines, malformed, choices int
	var contentChunks, reasoningChunks, messageChunks, textChunks int
	var done bool
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		lines++
		data, ok := sseData(scanner.Text())
		if !ok {
			continue
		}
		dataLines++
		if data == "[DONE]" {
			done = true
			continue
		}
		var chunk sseStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			malformed++
			continue
		}
		jsonLines++
		choices += len(chunk.Choices)
		for _, choice := range chunk.Choices {
			if choice.Delta.Content != "" {
				contentChunks++
			}
			if choice.Delta.ReasoningContent != "" {
				reasoningChunks++
			}
			if choice.Message.Content != "" {
				messageChunks++
			}
			if choice.Text != "" {
				textChunks++
			}
		}
	}
	if scanner.Err() != nil {
		malformed++
	}
	return fmt.Sprintf("lines=%d, data_lines=%d, json_lines=%d, malformed=%d, choices=%d, content_chunks=%d, reasoning_chunks=%d, message_chunks=%d, text_chunks=%d, done=%t",
		lines, dataLines, jsonLines, malformed, choices, contentChunks, reasoningChunks, messageChunks, textChunks, done)
}

// ReportStreamUsage fires TokenUsageCallback with the given usage, provider, and model.
// No-op if usage is nil or callback is unset.
func ReportStreamUsage(usage *TokenUsage, provider, model string) {
	if usage == nil || TokenUsageCallback == nil || usage.TotalTokens <= 0 {
		return
	}
	TokenUsageCallback(TokenUsage{
		Provider:         provider,
		Model:            model,
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		TotalTokens:      usage.TotalTokens,
	})
}
