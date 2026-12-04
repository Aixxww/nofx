package mcp

import "testing"

// TestClientRecordAndLastUsage verifies per-instance usage recording: nil
// before any call, an exact copy of the recorded usage afterwards, and
// isolation from caller-side mutation of the returned struct.
func TestClientRecordAndLastUsage(t *testing.T) {
	client := NewClient(WithAPIKey("test-key")).(*Client)

	if got := client.LastUsage(); got != nil {
		t.Fatalf("expected nil usage before any call, got %+v", got)
	}

	client.RecordUsage(TokenUsage{
		Provider:         "deepseek",
		Model:            "deepseek-chat",
		PromptTokens:     28012,
		CompletionTokens: 409,
		TotalTokens:      28421,
	})

	got := client.LastUsage()
	if got == nil {
		t.Fatal("expected recorded usage, got nil")
	}
	if got.PromptTokens != 28012 || got.CompletionTokens != 409 || got.TotalTokens != 28421 {
		t.Fatalf("usage mismatch: %+v", got)
	}

	// Mutating the returned copy must not corrupt the stored value.
	got.PromptTokens = -1
	if again := client.LastUsage(); again.PromptTokens != 28012 {
		t.Fatalf("stored usage was mutated through returned copy: %+v", again)
	}

	// A later call overwrites the previous usage.
	client.RecordUsage(TokenUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12})
	if latest := client.LastUsage(); latest.TotalTokens != 12 {
		t.Fatalf("expected latest usage to win, got %+v", latest)
	}
}

// TestParseMCPResponseFullRecordsUsage verifies the OpenAI-format response
// parser records the usage block on the client instance (the path the
// decision engine relies on), and that a response without a usage block
// records zeros instead of leaving a previous call's usage in place.
func TestParseMCPResponseFullRecordsUsage(t *testing.T) {
	client := NewClient(WithAPIKey("test-key")).(*Client)

	body := []byte(`{
		"choices": [{"message": {"content": "ok"}}],
		"usage": {"prompt_tokens": 1200, "completion_tokens": 34, "total_tokens": 1234}
	}`)
	if _, err := client.ParseMCPResponseFull(body); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	usage := client.LastUsage()
	if usage == nil {
		t.Fatal("expected usage to be recorded")
	}
	if usage.PromptTokens != 1200 || usage.CompletionTokens != 34 || usage.TotalTokens != 1234 {
		t.Fatalf("recorded usage mismatch: %+v", usage)
	}

	noUsageBody := []byte(`{"choices": [{"message": {"content": "ok"}}]}`)
	if _, err := client.ParseMCPResponseFull(noUsageBody); err != nil {
		t.Fatalf("parse response without usage: %v", err)
	}
	usage = client.LastUsage()
	if usage == nil {
		t.Fatal("expected a recorded (zero) usage after second parse")
	}
	if usage.TotalTokens != 0 {
		t.Fatalf("stale usage leaked into next call: %+v", usage)
	}
}
