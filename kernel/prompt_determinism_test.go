package kernel

import (
	"strings"
	"testing"
	"time"

	"nofx/market"
	"nofx/store"
)

func TestBuildSystemPrompt_ByteIdenticalAcross50CallsAndVaryingAccountEquity(t *testing.T) {
	equities := []float64{50, 100, 250.5, 1000, 2543.21, 15000, 99999.99}

	assertByteIdentical := func(name string, cfg store.StrategyConfig) {
		t.Helper()
		eng := NewStrategyEngine(&cfg)
		baseline := eng.BuildSystemPrompt(equities[0], "balanced")
		if baseline == "" {
			t.Fatalf("%s: BuildSystemPrompt returned empty string", name)
		}
		for i := 0; i < 50; i++ {
			eq := equities[i%len(equities)]
			got := eng.BuildSystemPrompt(eq, "balanced")
			if got != baseline {
				t.Fatalf("%s: BuildSystemPrompt diverged on call %d (equity=%.2f)", name, i, eq)
			}
		}
	}

	// 1. Default multi-symbol mode
	multiCfg := store.GetDefaultStrategyConfig("en")
	multiCfg.CoinSource.SourceType = "ai500"
	assertByteIdentical("default-multi", multiCfg)

	// 2. Single-symbol altcoin and major modes
	singleAltCfg := store.GetDefaultStrategyConfig("en")
	singleAltCfg.CoinSource.SourceType = "static"
	singleAltCfg.CoinSource.StaticCoins = []string{"SOLUSDT"}
	assertByteIdentical("single-alt", singleAltCfg)

	singleMajorCfg := store.GetDefaultStrategyConfig("en")
	singleMajorCfg.CoinSource.SourceType = "static"
	singleMajorCfg.CoinSource.StaticCoins = []string{"BTCUSDT"}
	assertByteIdentical("single-major", singleMajorCfg)

	// 3. P47 H1 pure-veto mode
	p47Cfg := store.GetDefaultStrategyConfig("en")
	p47Cfg.CoinSource.P47H1Enabled = true
	p47Cfg.RiskControl.P47ExitMode = true
	assertByteIdentical("p47-h1", p47Cfg)

	// 4. Multi-Route pure-veto mode
	mrCfg := store.GetDefaultStrategyConfig("en")
	mrCfg.CoinSource.MultiRouteEnabled = true
	assertByteIdentical("multi-route", mrCfg)

	// 5. GetSchemaPrompt determinism (both EN and ZH) + accurate field definitions
	schemaEN0 := GetSchemaPrompt(LangEnglish)
	schemaZH0 := GetSchemaPrompt(LangChinese)
	for i := 0; i < 50; i++ {
		if got := GetSchemaPrompt(LangEnglish); got != schemaEN0 {
			t.Fatalf("GetSchemaPrompt(LangEnglish) diverged on call %d", i)
		}
		if got := GetSchemaPrompt(LangChinese); got != schemaZH0 {
			t.Fatalf("GetSchemaPrompt(LangChinese) diverged on call %d", i)
		}
	}
	for _, want := range []string{
		"Wallet Balance (Available + Used Margin) + Unrealized PnL",
		"SideSign × (Exit Price - Entry Price) / Entry Price × Position Value (Long=+1, Short=-1)",
		"SideSign × (Exit - Entry) / Entry × Leverage × 100 (Long=+1, Short=-1)",
		"contracts (base asset; $ notional shown alongside)",
	} {
		if !strings.Contains(schemaEN0, want) {
			t.Fatalf("GetSchemaPrompt(LangEnglish) missing %q", want)
		}
	}

	// 6. Exchange-neutral default role fallback & OI notional display
	fallbackCfg := multiCfg
	fallbackCfg.PromptSections = store.PromptSectionsConfig{}
	fallbackPrompt := NewStrategyEngine(&fallbackCfg).BuildSystemPrompt(1000, "balanced")
	if strings.Contains(fallbackPrompt, "Hyperliquid USDC") {
		t.Fatalf("default role fallback must be exchange-neutral, found Hyperliquid USDC")
	}
	if !strings.Contains(fallbackPrompt, "perpetual futures multi-asset trading AI") {
		t.Fatalf("default role fallback missing exchange-neutral perpetual futures wording")
	}
	oiEng := NewStrategyEngine(&multiCfg)
	oiEng.config.Indicators.EnableOI = true
	oiStr := oiEng.formatMarketData(&market.Data{
		Symbol:       "BTCUSDT",
		CurrentPrice: 50000,
		OpenInterest: &market.OIData{Latest: 300},
	})
	if !strings.Contains(oiStr, "300.00 contracts ($15.00M notional)") {
		t.Fatalf("expected OI line to show contracts and $ notional, got: %s", oiStr)
	}

	// 7. BuildUserPrompt still renders live dollar equity, live dollar caps, and
	// deterministic recommended_position_size_usd for candidates.
	userStandard := oiEng.BuildUserPrompt(&Context{
		CurrentTime:   "2026-12-19 08:00:00 UTC",
		CallCount:     1,
		Account:       AccountInfo{TotalEquity: 2500, AvailableBalance: 2500},
		MarketDataMap: map[string]*market.Data{},
	})
	if !strings.Contains(userStandard, "Account: Equity 2500.00") ||
		!strings.Contains(userStandard, "Altcoin/Stock max 2500 USDT (= equity 2500 × 1.0x) | BTC/ETH max 12500 USDT (= equity 2500 × 5.0x)") {
		t.Fatalf("standard BuildUserPrompt missing live dollar equity/caps:\n%s", userStandard)
	}

	p47Eng := NewStrategyEngine(&p47Cfg)
	trigT := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	bars1h := makeCompleted1hBars(trigT, 18, 100.0, 2.5, true)
	userP47 := p47Eng.BuildUserPrompt(&Context{
		CurrentTime: "2026-12-19 08:00:00 UTC",
		CallCount:   1,
		Account:     AccountInfo{TotalEquity: 2500, AvailableBalance: 2500},
		CandidateCoins: []CandidateCoin{
			{
				Symbol:    "SOLUSDT",
				BoardSide: "long",
				P47H1: &P47H1Candidate{
					Symbol:        "SOLUSDT",
					Direction:     "long",
					EntryRefPrice: 100.0,
					ATR14_1h:      2.5,
					StopDistance:  5.0,
					StopLoss:      95.0,
					TriggerTime:   trigT,
				},
			},
		},
		MarketDataMap: map[string]*market.Data{
			"SOLUSDT": {
				Symbol:       "SOLUSDT",
				CurrentPrice: 100.0,
				TimeframeData: map[string]*market.TimeframeSeriesData{
					"1h": {Timeframe: "1h", Klines: bars1h, FullKlines: bars1h, ATR14: 2.5},
				},
			},
		},
	})
	if !strings.Contains(userP47, "Account: Equity 2500.00 USDT") ||
		!strings.Contains(userP47, "recommended_position_size_usd:") {
		t.Fatalf("P47 BuildUserPrompt missing live dollar equity or recommended_position_size_usd:\n%s", userP47)
	}
}
