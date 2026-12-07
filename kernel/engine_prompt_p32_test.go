package kernel

import (
	"strings"
	"testing"

	"nofx/market"
	"nofx/store"
)

// P32/#8: in single-symbol mode the prompt must mandate the SAME
// normalized symbol form the market data and validators use — not the
// raw stored spelling.
func TestP32SingleSymbolPromptUsesNormalizedSymbol(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "static"
	cfg.CoinSource.StaticCoins = []string{"BTC"}
	engine := NewStrategyEngine(&cfg)

	if single, sym := engine.singleSymbolInfo(); !single || sym != "BTCUSDT" {
		t.Fatalf("singleSymbolInfo = (%v, %q), want (true, BTCUSDT)", single, sym)
	}
	prompt := engine.BuildSystemPrompt(1000, "balanced")
	if !strings.Contains(prompt, `"symbol": "BTCUSDT"`) {
		t.Error("output example must use the normalized BTCUSDT symbol")
	}
	if strings.Contains(prompt, `"symbol": "BTC"`) {
		t.Error("output example must not use the raw BTC spelling (#8)")
	}

	// XYZ single-symbol: raw "ARM-USDC" normalizes to "xyz:ARM".
	cfg2 := store.GetDefaultStrategyConfig("en")
	cfg2.CoinSource.SourceType = "static"
	cfg2.CoinSource.StaticCoins = []string{"ARM-USDC"}
	engine2 := NewStrategyEngine(&cfg2)
	if single, sym := engine2.singleSymbolInfo(); !single || sym != "xyz:ARM" {
		t.Fatalf("singleSymbolInfo XYZ = (%v, %q), want (true, xyz:ARM)", single, sym)
	}
	prompt2 := engine2.BuildSystemPrompt(1000, "balanced")
	if !strings.Contains(prompt2, "xyz:ARM") {
		t.Error("XYZ prompt must reference the normalized xyz:ARM symbol")
	}
	if strings.Contains(prompt2, "ARM-USDC") {
		t.Error("XYZ prompt must not mandate the raw ARM-USDC spelling (#8)")
	}
}

// P32/#9: the single-symbol output example must carry plausible
// non-zero stop_loss / take_profit / risk_usd — the validator rejects
// opens with SL/TP ≤ 0, so a 0/0/0 example teaches a rejected shape.
func TestP32SingleSymbolExampleHasNonZeroRiskFields(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "static"
	cfg.CoinSource.StaticCoins = []string{"SOL"}
	engine := NewStrategyEngine(&cfg)
	prompt := engine.BuildSystemPrompt(1000, "balanced")

	if strings.Contains(prompt, `"stop_loss": 0`) || strings.Contains(prompt, `"take_profit": 0`) || strings.Contains(prompt, `"risk_usd": 0`) {
		t.Error("single-symbol example must not ship zero SL/TP/risk (#9)")
	}
	if !strings.Contains(prompt, `"stop_loss": 95`) || !strings.Contains(prompt, `"take_profit": 115`) {
		t.Error("single-symbol example must carry the plausible non-zero SL/TP")
	}
}

// P32/#98: the sizing guidance is written with WriteString, so a
// literal %% in the source reached the model as a double percent.
// (P42.2 rewrote the guidance itself — risk-based sizing, cap as a
// ceiling — the %% regression check stays, the content anchor moves.)
func TestP32SizingGuidanceHasSinglePercents(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	engine := NewStrategyEngine(&cfg)
	prompt := engine.BuildSystemPrompt(1000, "balanced")
	if strings.Contains(prompt, "80-100%%") || strings.Contains(prompt, "50-80%%") || strings.Contains(prompt, "30-50%%") {
		t.Error("sizing guidance must not contain literal double percents (#98)")
	}
	if !strings.Contains(prompt, "ceiling, not a target") {
		t.Error("sizing guidance missing after the %% fix")
	}
}

// P32/#56: a user prompt section containing CJK is dropped by the
// English-only shaping (now logged); an English section survives; the
// trader-prompt override path applies the same shaping instead of
// bypassing it.
func TestP32CJKSectionDroppedEnglishSurvives(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.PromptSections.EntryStandards = "# Entry\nNever short anything. Max leverage 2x. 绝不做空。"
	cfg.PromptSections.DecisionProcess = "# Decision\nCheck positions first, then scan."
	engine := NewStrategyEngine(&cfg)
	prompt := engine.BuildSystemPrompt(1000, "balanced")
	if strings.Contains(prompt, "Never short anything") {
		t.Error("a section containing CJK must be dropped by the English-only shaping (#56)")
	}
	if !strings.Contains(prompt, "Check positions first") {
		t.Error("a pure-English section must survive the shaping")
	}

	// Override path: a CJK override no longer bypasses the filter —
	// the generated prompt is used instead.
	engine2 := NewStrategyEngine(&cfg)
	engine2.traderPrompt = "全中文的覆盖提示词"
	engine2.traderPromptOverride = true
	prompt2 := engine2.BuildSystemPrompt(1000, "balanced")
	if strings.Contains(prompt2, "全中文的覆盖提示词") {
		t.Error("CJK trader override must not bypass the English-only shaping (#56)")
	}
	if !strings.Contains(prompt2, "Output Format") {
		t.Error("dropped override must fall back to the generated prompt")
	}

	// An English override still replaces the prompt wholesale.
	engine3 := NewStrategyEngine(&cfg)
	engine3.traderPrompt = "CUSTOM OVERRIDE PROMPT"
	engine3.traderPromptOverride = true
	if got := engine3.BuildSystemPrompt(1000, "balanced"); got != "CUSTOM OVERRIDE PROMPT" {
		t.Errorf("English override must pass through, got %q", got)
	}
}

// P32/#100: zero equity must not put NaN/Inf into the user prompt.
func TestP32UserPromptZeroEquityNoNaN(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	engine := NewStrategyEngine(&cfg)
	ctx := &Context{
		MarketDataMap: map[string]*market.Data{},
	}
	ctx.Account.TotalEquity = 0
	ctx.Account.AvailableBalance = 0
	prompt := engine.BuildUserPrompt(ctx)
	if strings.Contains(prompt, "NaN") || strings.Contains(prompt, "+Inf") || strings.Contains(prompt, "-Inf") {
		t.Errorf("zero-equity user prompt must not contain NaN/Inf:\n%s", prompt)
	}
}
