package backtest

import (
	"fmt"
	"strings"

	"nofx/mcp"
	_ "nofx/mcp/provider"
)

// configureMCPClient creates/clones an MCP client based on configuration (returns mcp.AIClient interface).
// Note: mcp.New() returns an interface type; here we convert to concrete implementation before copying to avoid concurrent shared state.
func configureMCPClient(cfg BacktestConfig, base mcp.AIClient) (mcp.AIClient, error) {
	providerName := strings.ToLower(strings.TrimSpace(cfg.AICfg.Provider))

	// Inherit base client
	if providerName == "" || providerName == "inherit" || providerName == "default" {
		client := cloneBaseClient(base)
		if cfg.AICfg.APIKey != "" || cfg.AICfg.BaseURL != "" || cfg.AICfg.Model != "" {
			client.SetAPIKey(cfg.AICfg.APIKey, cfg.AICfg.BaseURL, cfg.AICfg.Model)
		}
		return client, nil
	}

	// Custom provider uses cloned base
	if providerName == "custom" {
		if cfg.AICfg.BaseURL == "" || cfg.AICfg.APIKey == "" || cfg.AICfg.Model == "" {
			return nil, fmt.Errorf("custom provider requires base_url, api key and model")
		}
		client := cloneBaseClient(base)
		client.SetAPIKey(cfg.AICfg.APIKey, cfg.AICfg.BaseURL, cfg.AICfg.Model)
		return client, nil
	}

	// Create client via registry
	client := mcp.NewAIClientByProvider(providerName)
	if client == nil {
		return nil, fmt.Errorf("unsupported ai provider %s", cfg.AICfg.Provider)
	}

	if cfg.AICfg.APIKey == "" {
		return nil, fmt.Errorf("%s provider requires api key", providerName)
	}

	client.SetAPIKey(cfg.AICfg.APIKey, cfg.AICfg.BaseURL, cfg.AICfg.Model)
	return client, nil
}

// cloneBaseClient copies the base client to avoid shared mutable state.
// Uses the ClientEmbedder interface to extract the underlying *mcp.Client
// from any provider type that embeds it.
//
// Adaptation (P21): the current mcp.Client contains a sync.Mutex guarding
// per-call usage stats, so the historical whole-struct copy is no longer
// acceptable (go vet: copies lock value). The clone is rebuilt field by
// field instead — configuration and provider dispatch Hooks carry over,
// usage stats intentionally start fresh for the run.
func cloneBaseClient(base mcp.AIClient) *mcp.Client {
	var inner *mcp.Client
	if embedder, ok := base.(mcp.ClientEmbedder); ok {
		inner = embedder.BaseClient()
	} else if c, ok := base.(*mcp.Client); ok {
		inner = c
	}
	if inner == nil {
		// Fall back to a new default client
		return mcp.NewClient().(*mcp.Client)
	}
	clone := &mcp.Client{
		Provider:   inner.Provider,
		APIKey:     inner.APIKey,
		BaseURL:    inner.BaseURL,
		Model:      inner.Model,
		UseFullURL: inner.UseFullURL,
		MaxTokens:  inner.MaxTokens,
		HTTPClient: inner.HTTPClient,
		Log:        inner.Log,
		Cfg:        inner.Cfg,
		Hooks:      inner.Hooks,
	}
	// CallWithMessages dispatches through Hooks, and the default client's
	// Hooks point at itself (NewClient sets Hooks = client). A clone that
	// keeps the original Hooks would dispatch every call through the
	// ORIGINAL client's fields — silently ignoring the clone's provider,
	// URL and key (caught in P21 E2E: custom-provider runs were sent to
	// the default DeepSeek endpoint with an empty key). Rebind self-hooks
	// to the clone; provider-embedded hooks keep their own dispatch.
	if self, ok := inner.Hooks.(*mcp.Client); ok && self == inner {
		clone.Hooks = clone
	}
	return clone
}
