package provider

import (
	"strings"
	"testing"

	"nofx/mcp"
)

func TestClaudeClient_ConcatenatesMultiTextBlocksAndDetectsMaxTokensStopReason(t *testing.T) {
	c := NewClaudeClientWithOptions(
		mcp.WithAPIKey("sk-ant-test"),
		mcp.WithLogger(mcp.NewNoopLogger()),
		mcp.WithMaxTokens(8192),
	).(*ClaudeClient)

	t.Run("concatenates multiple text blocks in order without overwriting", func(t *testing.T) {
		body := []byte(`{
			"content": [
				{"type": "thinking", "thinking": "checking BTC and ETH risk"},
				{"type": "text", "text": "<reasoning>BTC holding support; ETH neutral.</reasoning>\n"},
				{"type": "text", "text": "<decision>[{\"symbol\":\"BTCUSDT\",\"action\":\"wait\",\"reasoning\":\"awaiting confirmation\"}]</decision>"}
			],
			"stop_reason": "end_turn",
			"usage": {"input_tokens": 420, "output_tokens": 95}
		}`)

		resp, err := c.ParseMCPResponseFull(body)
		if err != nil {
			t.Fatalf("ParseMCPResponseFull failed: %v", err)
		}
		want := "<reasoning>BTC holding support; ETH neutral.</reasoning>\n" +
			"<decision>[{\"symbol\":\"BTCUSDT\",\"action\":\"wait\",\"reasoning\":\"awaiting confirmation\"}]</decision>"
		if resp.Content != want {
			t.Fatalf("multi-block Content = %q, want %q", resp.Content, want)
		}
		if resp.ReasoningContent != "checking BTC and ETH risk" {
			t.Fatalf("ReasoningContent = %q", resp.ReasoningContent)
		}
		usage := c.LastUsage()
		if usage == nil || usage.PromptTokens != 420 || usage.CompletionTokens != 95 || usage.TotalTokens != 515 {
			t.Fatalf("unexpected usage: %+v", usage)
		}
	})

	t.Run("stop_reason=max_tokens returns explicit truncation error when <decision> is incomplete", func(t *testing.T) {
		truncatedBody := []byte(`{
			"content": [
				{"type": "text", "text": "<reasoning>Extended analysis across candidates...</reasoning>\n"},
				{"type": "text", "text": "<decision>[{\"symbol\":\"BTCUSDT\",\"action\":\"open_long\""}
			],
			"stop_reason": "max_tokens",
			"usage": {"input_tokens": 1200, "output_tokens": 8192}
		}`)

		_, err := c.ParseMCPResponseFull(truncatedBody)
		if err == nil || !strings.Contains(err.Error(), "LLM output truncated at max_tokens=8192 (finish_reason=max_tokens)") {
			t.Fatalf("expected explicit max_tokens truncation error, got: %v", err)
		}
	})

	t.Run("stop_reason=max_tokens succeeds when <decision> block is already complete", func(t *testing.T) {
		completeBody := []byte(`{
			"content": [
				{"type": "text", "text": "<reasoning>Concise trace.</reasoning>"},
				{"type": "text", "text": "<decision>[{\"symbol\":\"BTCUSDT\",\"action\":\"wait\"}]</decision>\nExtra postscript cut"}
			],
			"stop_reason": "max_tokens",
			"usage": {"input_tokens": 500, "output_tokens": 8192}
		}`)

		resp, err := c.ParseMCPResponseFull(completeBody)
		if err != nil {
			t.Fatalf("complete <decision> block should not error on trailing max_tokens stop_reason: %v", err)
		}
		if !strings.Contains(resp.Content, "<reasoning>Concise trace.</reasoning><decision>") {
			t.Fatalf("expected concatenated multi-block content, got: %q", resp.Content)
		}
	})
}

func TestClaudeClient_SystemPromptEphemeralCacheControlAndFullURL(t *testing.T) {
	c := NewClaudeClientWithOptions(
		mcp.WithAPIKey("sk-ant-test"),
		mcp.WithLogger(mcp.NewNoopLogger()),
	).(*ClaudeClient)

	t.Run("BuildMCPRequestBody attaches ephemeral cache_control to system block", func(t *testing.T) {
		body := c.BuildMCPRequestBody("cached system prompt", "live user prompt")
		blocks, ok := body["system"].([]map[string]any)
		if !ok || len(blocks) != 1 {
			t.Fatalf("expected system block slice, got %T (%+v)", body["system"], body["system"])
		}
		if blocks[0]["type"] != "text" || blocks[0]["text"] != "cached system prompt" {
			t.Fatalf("unexpected system block content: %+v", blocks[0])
		}
		cc, ok := blocks[0]["cache_control"].(map[string]string)
		if !ok || cc["type"] != "ephemeral" {
			t.Fatalf("expected cache_control={type:ephemeral}, got %+v", blocks[0]["cache_control"])
		}
	})

	t.Run("BuildRequestBodyFromRequest attaches ephemeral cache_control to system block", func(t *testing.T) {
		req := mcp.NewRequestBuilder().
			WithSystemPrompt("cached sys").
			WithUserPrompt("usr").
			MustBuild()
		body := c.BuildRequestBodyFromRequest(req)
		blocks, ok := body["system"].([]map[string]any)
		if !ok || len(blocks) != 1 {
			t.Fatalf("expected system block slice, got %T (%+v)", body["system"], body["system"])
		}
		cc, ok := blocks[0]["cache_control"].(map[string]string)
		if !ok || cc["type"] != "ephemeral" {
			t.Fatalf("expected cache_control={type:ephemeral}, got %+v", blocks[0]["cache_control"])
		}
	})

	t.Run("ParseMCPResponse preserves thinking blocks as <reasoning> CoT", func(t *testing.T) {
		body := []byte(`{
			"content": [
				{"type": "thinking", "thinking": "checking BTC support"},
				{"type": "text", "text": "<decision>[{\"symbol\":\"BTCUSDT\",\"action\":\"wait\"}]</decision>"}
			],
			"stop_reason": "end_turn"
		}`)
		got, err := c.ParseMCPResponse(body)
		if err != nil {
			t.Fatalf("ParseMCPResponse failed: %v", err)
		}
		want := "<reasoning>\nchecking BTC support\n</reasoning>\n<decision>[{\"symbol\":\"BTCUSDT\",\"action\":\"wait\"}]</decision>"
		if got != want {
			t.Fatalf("ParseMCPResponse = %q, want %q", got, want)
		}
	})

	t.Run("SetAPIKey honors trailing # UseFullURL across all providers", func(t *testing.T) {
		providers := []struct {
			name    string
			client  mcp.AIClient
			fullURL string
			baseURL string
			wantURL string
		}{
			{"claude", NewClaudeClientWithOptions(mcp.WithLogger(mcp.NewNoopLogger())), "https://gw.example.com/anthropic/v1/messages#", "https://gw.example.com/anthropic/v1", "https://gw.example.com/anthropic/v1/messages"},
			{"deepseek", NewDeepSeekClientWithOptions(mcp.WithLogger(mcp.NewNoopLogger())), "https://gw.example.com/ds/chat#", "https://gw.example.com/ds", "https://gw.example.com/ds/chat/completions"},
			{"gemini", NewGeminiClientWithOptions(mcp.WithLogger(mcp.NewNoopLogger())), "https://gw.example.com/gem/chat#", "https://gw.example.com/gem", "https://gw.example.com/gem/chat/completions"},
			{"grok", NewGrokClientWithOptions(mcp.WithLogger(mcp.NewNoopLogger())), "https://gw.example.com/grok/chat#", "https://gw.example.com/grok", "https://gw.example.com/grok/chat/completions"},
			{"kimi", NewKimiClientWithOptions(mcp.WithLogger(mcp.NewNoopLogger())), "https://gw.example.com/kimi/chat#", "https://gw.example.com/kimi", "https://gw.example.com/kimi/chat/completions"},
			{"minimax", NewMiniMaxClientWithOptions(mcp.WithLogger(mcp.NewNoopLogger())), "https://gw.example.com/mm/chat#", "https://gw.example.com/mm", "https://gw.example.com/mm/chat/completions"},
			{"openai", NewOpenAIClientWithOptions(mcp.WithLogger(mcp.NewNoopLogger())), "https://gw.example.com/oai/chat#", "https://gw.example.com/oai", "https://gw.example.com/oai/chat/completions"},
			{"qwen", NewQwenClientWithOptions(mcp.WithLogger(mcp.NewNoopLogger())), "https://gw.example.com/qwen/chat#", "https://gw.example.com/qwen", "https://gw.example.com/qwen/chat/completions"},
		}
		for _, p := range providers {
			p.client.SetAPIKey("sk-test-1234567890", p.fullURL, "test-model")
			type baseGetter interface {
				BaseClient() *mcp.Client
				BuildUrl() string
			}
			bg := p.client.(baseGetter)
			if !bg.BaseClient().UseFullURL {
				t.Fatalf("%s: expected UseFullURL=true for trailing #", p.name)
			}
			wantFull := strings.TrimSuffix(p.fullURL, "#")
			if got := bg.BuildUrl(); got != wantFull {
				t.Fatalf("%s: BuildUrl() with # = %q, want %q", p.name, got, wantFull)
			}

			p.client.SetAPIKey("sk-test-1234567890", p.baseURL, "test-model")
			if bg.BaseClient().UseFullURL {
				t.Fatalf("%s: expected UseFullURL=false without #", p.name)
			}
			if got := bg.BuildUrl(); got != p.wantURL {
				t.Fatalf("%s: BuildUrl() without # = %q, want %q", p.name, got, p.wantURL)
			}
		}
	})
}
