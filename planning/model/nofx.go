package model

import (
	"context"
	"encoding/json"
	"errors"
	"nofx/mcp"
	"sync/atomic"
)

// NOFXAdapter reuses NOFX's configured AI provider client and transient reasoning.
// Credentials remain in NOFX's configured client and never enter model messages.
type NOFXAdapter struct {
	Client    mcp.AIClient
	TextTools bool
	turn      atomic.Uint64
}

func (a *NOFXAdapter) Chat(ctx context.Context, messages []Message, tools []Tool) (Message, error) {
	wire := make([]mcp.Message, 0, len(messages))
	for _, m := range messages {
		v := mcp.Message{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID, ReasoningContent: m.ReasoningContent}
		for _, t := range m.ToolCalls {
			v.ToolCalls = append(v.ToolCalls, mcp.ToolCall{ID: t.ID, Type: t.Type, Function: mcp.ToolCallFunction{Name: t.Function.Name, Arguments: t.Function.Arguments}})
		}
		wire = append(wire, v)
	}
	defs := []mcp.Tool{}
	for _, t := range tools {
		raw, e := json.Marshal(t.Function.Parameters)
		if e != nil {
			return Message{}, e
		}
		var schema map[string]any
		if e = json.Unmarshal(raw, &schema); e != nil {
			return Message{}, e
		}
		defs = append(defs, mcp.Tool{Type: "function", Function: mcp.FunctionDef{Name: t.Function.Name, Description: t.Function.Description, Parameters: schema}})
	}
	maxTokens := 8192
	request := &mcp.Request{Ctx: ctx, Messages: wire, Tools: defs, MaxTokens: &maxTokens}
	if len(defs) > 0 {
		request.ToolChoice = "auto"
	}
	if a.TextTools {
		request.Messages = textToolMessages(wire, defs)
		request.Tools = nil
		request.ToolChoice = ""
	}
	result, e := a.Client.CallWithRequestFull(request)
	if e != nil {
		if ctx.Err() != nil {
			return Message{}, ctx.Err()
		}
		return Message{}, errors.New("NOFX AI request failed. Check the provider API key, balance and connectivity before another request.")
	}
	if result == nil || len(result.Content) > 24000 || len(result.ToolCalls) > 5 || len(result.ReasoningContent) > 256<<10 {
		return Message{}, errors.New("invalid NOFX AI response")
	}
	if a.TextTools {
		if len(result.ToolCalls) != 0 {
			return Message{}, errors.New("unexpected native tool response on text-only model")
		}
		return parseTextTools(result.Content, tools, a.turn.Add(1))
	}
	out := Message{Role: "assistant", Content: result.Content, ReasoningContent: result.ReasoningContent}
	for _, t := range result.ToolCalls {
		call := ToolCall{ID: t.ID, Type: t.Type}
		call.Function.Name = t.Function.Name
		call.Function.Arguments = t.Function.Arguments
		out.ToolCalls = append(out.ToolCalls, call)
	}
	if out.Content == "" && len(out.ToolCalls) == 0 {
		return Message{}, errors.New("NOFX AI did not return a final answer or a tool request")
	}
	return out, nil
}
