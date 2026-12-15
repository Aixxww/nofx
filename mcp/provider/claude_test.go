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
