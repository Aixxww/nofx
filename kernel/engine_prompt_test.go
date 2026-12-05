package kernel

import (
	"strings"
	"testing"

	"nofx/store"
)

func TestBuildSystemPromptFallsBackToEnglishWhenConfiguredLanguageIsChinese(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("zh")
	cfg.CoinSource.SourceType = "static"
	cfg.CoinSource.StaticCoins = []string{"BTCUSDT", "ETHUSDT"}
	cfg.CoinSource.VergexLimit = 0
	cfg.CoinSource.VergexMarketType = ""
	cfg.CoinSource.VergexChain = ""
	cfg.PromptSections.RoleDefinition = "# You are a Chinese system prompt"
	cfg.PromptSections.TradingFrequency = "# High-frequency trading\nTrade every minute."
	cfg.PromptSections.EntryStandards = "# Entry\nOpen positions freely."
	cfg.PromptSections.DecisionProcess = "# Decision\nOutput directly."
	cfg.CustomPrompt = "Chinese preference should not enter the system prompt."

	engine := NewStrategyEngine(&cfg)
	prompt := engine.BuildSystemPrompt(30, "balanced")

	required := []string{
		"Data Dictionary & Trading Rules",
		"You are a professional Hyperliquid USDC multi-asset trading AI",
		"Trading Frequency Awareness",
		"Entry Standards",
		"Decision Process",
	}
	for _, phrase := range required {
		if !strings.Contains(prompt, phrase) {
			t.Fatalf("English fallback prompt missing %q:\n%s", phrase, prompt)
		}
	}
	if containsCJK(prompt) {
		t.Fatalf("system prompt must be English-only, got CJK text:\n%s", prompt)
	}
}

func TestBuildSystemPromptDoesNotForceLongOnlyForSingleXYZ(t *testing.T) {
	prompt := buildXYZStockCustomPrompt("XYZ:INTC")

	required := []string{
		"DIRECTIONAL, STRUCTURE-DRIVEN",
		"You may open long or short",
		"open_short",
	}
	for _, phrase := range required {
		if !strings.Contains(prompt, phrase) {
			t.Fatalf("single XYZ prompt missing %q:\n%s", phrase, prompt)
		}
	}

	forbidden := []string{
		"LONG-ONLY",
		"Do not short",
		"MUST open a long",
		"Probing > waiting",
	}
	for _, phrase := range forbidden {
		if strings.Contains(prompt, phrase) {
			t.Fatalf("single XYZ prompt still contains forced-long phrase %q:\n%s", phrase, prompt)
		}
	}
}

func TestBuildSystemPromptTraderDirective(t *testing.T) {
	newEngine := func() *StrategyEngine {
		cfg := store.GetDefaultStrategyConfig("en")
		cfg.CoinSource.SourceType = "static"
		cfg.CoinSource.StaticCoins = []string{"BTCUSDT", "ETHUSDT"}
		return NewStrategyEngine(&cfg)
	}

	// NOTE: BuildSystemPrompt is not byte-deterministic across calls (the
	// schema dictionary iterates a Go map), so these assertions are
	// structural rather than byte-equality checks.

	// No trader prompt: a normal generated prompt, no directive section.
	plain := newEngine().BuildSystemPrompt(1000, "balanced")
	if strings.Contains(plain, "Trader Directive") {
		t.Fatalf("plain prompt unexpectedly contains a trader directive")
	}
	withEmpty := newEngine()
	withEmpty.SetTraderPrompt("", false)
	if got := withEmpty.BuildSystemPrompt(1000, "balanced"); strings.Contains(got, "Trader Directive") {
		t.Fatalf("empty trader prompt added a directive section")
	}

	// Append mode: trader text lands in its own section, framed as taking
	// precedence, and the generated base prompt is still there.
	appended := newEngine()
	appended.SetTraderPrompt("TRADER_DIRECTIVE_MARKER: never trade on Mondays.", false)
	got := appended.BuildSystemPrompt(1000, "balanced")
	if !strings.Contains(got, "# 📌 Trader Directive") ||
		!strings.Contains(got, "TRADER_DIRECTIVE_MARKER") {
		t.Fatalf("append-mode trader directive missing:\n%s", got)
	}
	if !strings.Contains(got, "# Output Format (Strictly Follow)") {
		t.Fatalf("append mode must keep the generated base prompt")
	}
	if strings.Index(got, "TRADER_DIRECTIVE_MARKER") < strings.Index(got, "# Output Format (Strictly Follow)") {
		t.Fatalf("trader directive must come after the strategy-level sections")
	}

	// Override mode: the trader text replaces the generated prompt entirely.
	overridden := newEngine()
	overridden.SetTraderPrompt("FULL_OVERRIDE_MARKER", true)
	if got := overridden.BuildSystemPrompt(1000, "balanced"); got != "FULL_OVERRIDE_MARKER" {
		t.Fatalf("override mode must return the trader prompt verbatim, got:\n%s", got)
	}

	// Override flag with empty text must not blank the prompt.
	emptyOverride := newEngine()
	emptyOverride.SetTraderPrompt("  ", true)
	gotEmpty := emptyOverride.BuildSystemPrompt(1000, "balanced")
	if !strings.Contains(gotEmpty, "# Output Format (Strictly Follow)") {
		t.Fatalf("empty override text must fall back to the generated prompt")
	}

	// Non-English trader text is filtered in append mode (English-only
	// model contract), exactly like the strategy custom prompt.
	filtered := newEngine()
	filtered.SetTraderPrompt("交易员指令：周一不交易。", false)
	gotFiltered := filtered.BuildSystemPrompt(1000, "balanced")
	if strings.Contains(gotFiltered, "Trader Directive") || containsCJK(gotFiltered) {
		t.Fatalf("Chinese trader directive should be filtered in append mode")
	}
}

func containsCJK(text string) bool {
	for _, r := range text {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}
