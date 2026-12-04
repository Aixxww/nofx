package kernel

import (
	"testing"
	"time"

	"nofx/mcp"
)

// fakeUsageClient is a minimal mcp.AIClient that also tracks usage, like
// the real provider clients that embed *mcp.Client.
type fakeUsageClient struct {
	usage *mcp.TokenUsage
}

func (f *fakeUsageClient) SetAPIKey(apiKey string, customURL string, customModel string) {}
func (f *fakeUsageClient) SetTimeout(timeout time.Duration)                              {}
func (f *fakeUsageClient) CallWithMessages(systemPrompt, userPrompt string) (string, error) {
	return "", nil
}
func (f *fakeUsageClient) CallWithRequest(req *mcp.Request) (string, error) { return "", nil }
func (f *fakeUsageClient) CallWithRequestStream(req *mcp.Request, onChunk func(string)) (string, error) {
	return "", nil
}
func (f *fakeUsageClient) CallWithRequestFull(req *mcp.Request) (*mcp.LLMResponse, error) {
	return nil, nil
}
func (f *fakeUsageClient) LastUsage() *mcp.TokenUsage { return f.usage }

// bareClient implements mcp.AIClient without any usage tracking (no
// LastUsage method), exercising the optional-interface miss path.
type bareClient struct{}

func (b *bareClient) SetAPIKey(apiKey string, customURL string, customModel string) {}
func (b *bareClient) SetTimeout(timeout time.Duration)                              {}
func (b *bareClient) CallWithMessages(systemPrompt, userPrompt string) (string, error) {
	return "", nil
}
func (b *bareClient) CallWithRequest(req *mcp.Request) (string, error) { return "", nil }
func (b *bareClient) CallWithRequestStream(req *mcp.Request, onChunk func(string)) (string, error) {
	return "", nil
}
func (b *bareClient) CallWithRequestFull(req *mcp.Request) (*mcp.LLMResponse, error) {
	return nil, nil
}

func TestApplyCallUsageCopiesTokens(t *testing.T) {
	decision := &FullDecision{}
	client := &fakeUsageClient{usage: &mcp.TokenUsage{
		PromptTokens:     28012,
		CompletionTokens: 409,
		TotalTokens:      28421,
	}}

	applyCallUsage(decision, client)

	if decision.InputTokens != 28012 || decision.OutputTokens != 409 || decision.TotalTokens != 28421 {
		t.Fatalf("usage not copied: input=%d output=%d total=%d",
			decision.InputTokens, decision.OutputTokens, decision.TotalTokens)
	}
}

func TestApplyCallUsageDerivesTotalWhenMissing(t *testing.T) {
	decision := &FullDecision{}
	client := &fakeUsageClient{usage: &mcp.TokenUsage{
		PromptTokens:     100,
		CompletionTokens: 23,
		// TotalTokens intentionally zero — some providers omit it.
	}}

	applyCallUsage(decision, client)

	if decision.TotalTokens != 123 {
		t.Fatalf("expected derived total 123, got %d", decision.TotalTokens)
	}
}

func TestApplyCallUsageNoTrackerOrNoUsage(t *testing.T) {
	decision := &FullDecision{}

	// Client without usage tracking: must be a silent no-op.
	applyCallUsage(decision, &bareClient{})
	// Client whose LastUsage is nil: also a no-op.
	applyCallUsage(decision, &fakeUsageClient{usage: nil})
	// Nil decision / nil client must not panic.
	applyCallUsage(nil, &fakeUsageClient{})
	applyCallUsage(decision, nil)

	if decision.InputTokens != 0 || decision.OutputTokens != 0 || decision.TotalTokens != 0 {
		t.Fatalf("expected zeros to remain, got input=%d output=%d total=%d",
			decision.InputTokens, decision.OutputTokens, decision.TotalTokens)
	}
}
