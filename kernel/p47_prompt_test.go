package kernel

import (
	"math"
	"nofx/market"
	"nofx/store"
	"strings"
	"testing"
	"time"
)

func TestP47DefaultOffPromptAndValidatorPurity(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"

	if cfg.CoinSource.P47H1Enabled || cfg.RiskControl.P47ExitMode || cfg.RiskControl.P47MakerEntry {
		t.Fatal("expected all P47 flags default OFF")
	}

	eng := NewStrategyEngine(&cfg)
	sysPrompt := eng.BuildSystemPrompt(1000.0, "balanced")
	if strings.Contains(sysPrompt, "P47 H1") || strings.Contains(sysPrompt, "Anomaly-Veto") {
		t.Fatalf("default-off BuildSystemPrompt leaked P47 prompt text:\n%s", sysPrompt)
	}
	// Legacy P42.5 Decision Discipline must still be intact when P47H1Enabled=false.
	if !strings.Contains(sysPrompt, "# 🧭 Decision Discipline") {
		t.Fatal("default-off BuildSystemPrompt missing legacy Decision Discipline section")
	}

	evalT := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	bars15m := makeCompleted1hBars(evalT, 20, 100.0, 1.5, true)
	bars1h := makeCompleted1hBars(evalT, 20, 100.0, 3.0, true)
	ctx := &Context{
		CurrentTime: "2026-12-10 12:00:00 UTC",
		CallCount:   1,
		Account:     AccountInfo{TotalEquity: 1000, AvailableBalance: 1000},
		CandidateCoins: []CandidateCoin{
			{Symbol: "SOLUSDT", Sources: []string{"ai500"}, BoardSide: "long"},
		},
		MarketDataMap: map[string]*market.Data{
			"SOLUSDT": {
				Symbol:       "SOLUSDT",
				CurrentPrice: 100.0,
				TimeframeData: map[string]*market.TimeframeSeriesData{
					"15m": {Timeframe: "15m", Klines: bars15m, FullKlines: bars15m, ATR14: 1.5},
					"1h":  {Timeframe: "1h", Klines: bars1h, FullKlines: bars1h, ATR14: 3.0},
				},
			},
		},
	}

	userPrompt := eng.BuildUserPrompt(ctx)
	if strings.Contains(userPrompt, "Pre-Selected P47 H1 Candidates") || strings.Contains(userPrompt, "H1 Crowding Feature Summary") {
		t.Fatalf("default-off BuildUserPrompt leaked P47 candidate block:\n%s", userPrompt)
	}
	if !strings.Contains(userPrompt, "## Candidate Coins (1 coins)") {
		t.Fatalf("default-off BuildUserPrompt altered standard Candidate Coins header:\n%s", userPrompt)
	}
}

func TestP47PureVetoPromptAndDecisionOutputContract(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.P47H1Enabled = true
	cfg.RiskControl.P47ExitMode = true
	cfg.RiskControl.P47TimeExitHours = 12
	cfg.RiskControl.MaxRiskPerTradePct = 2.0
	cfg.RiskControl.AltcoinMaxLeverage = 5

	eng := NewStrategyEngine(&cfg)
	sysPrompt := eng.BuildSystemPrompt(1000.0, "balanced")
	for _, mustHave := range []string{
		"# Role: P47 H1 Pure Anomaly-Veto Filter",
		"NO scoring or point rubrics",
		"NO direction choice",
		"NO alternative candidates",
		"Obvious Wick / Spike Distortion",
		"Extreme Structural Risk Within `0.5R`",
		"Major Macro / Market Dislocation Imminent",
		"\"confidence\": 85",
	} {
		if !strings.Contains(sysPrompt, mustHave) {
			t.Fatalf("P47 pure-Veto system prompt missing %q:\n%s", mustHave, sysPrompt)
		}
	}
	if strings.Contains(sysPrompt, "chasing 1.0-1.5") {
		t.Fatal("P47 pure-Veto system prompt must not include legacy 15m chasing doctrine")
	}

	trigT := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	bars1h := makeCompleted1hBars(trigT, 18, 100.0, 2.5, true)
	solCand := P47H1Candidate{
		Symbol:          "SOLUSDT",
		Direction:       "long",
		EntryRefPrice:   100.0,
		ATR14_1h:        2.5,
		StopDistance:    5.0,
		StopLoss:        95.0,
		TriggerTime:     trigT,
		SnapshotAt:      trigT.Add(-2 * time.Minute),
		QuoteVolume24h:  45_000_000,
		FundingRate:     -0.0001,
		TopLSPosition:   1.35,
		GlobalLSAccount: 0.95,
		LSDivergence:    0.40,
		NetFlow4hQuote:  850_000,
		NetFlowBuckets:  46,
	}
	dogeCand := P47H1Candidate{
		Symbol:          "DOGEUSDT",
		Direction:       "short",
		EntryRefPrice:   0.40,
		ATR14_1h:        0.01,
		StopDistance:    0.02,
		StopLoss:        0.42,
		TriggerTime:     trigT,
		SnapshotAt:      trigT.Add(-1 * time.Minute),
		QuoteVolume24h:  20_000_000,
		FundingRate:     0.0003,
		TopLSPosition:   1.05,
		GlobalLSAccount: 1.45,
		LSDivergence:    -0.40,
		NetFlow4hQuote:  -420_000,
		NetFlowBuckets:  44,
	}
	avaxCand := P47H1Candidate{
		Symbol:         "AVAXUSDT",
		Direction:      "long",
		EntryRefPrice:  40.0,
		ATR14_1h:       1.0,
		StopDistance:   2.0,
		StopLoss:       38.0,
		TriggerTime:    trigT,
		QuoteVolume24h: 18_000_000,
	}

	ctx := &Context{
		CurrentTime: "2026-12-10 12:00:05 UTC",
		CallCount:   1,
		Account:     AccountInfo{TotalEquity: 1000, AvailableBalance: 1000},
		CandidateCoins: []CandidateCoin{
			{Symbol: "SOLUSDT", Sources: []string{"p47_h1"}, BoardSide: "long", P47H1: &solCand},
			{Symbol: "DOGEUSDT", Sources: []string{"p47_h1"}, BoardSide: "short", P47H1: &dogeCand},
		},
		MarketDataMap: map[string]*market.Data{
			"SOLUSDT":  {Symbol: "SOLUSDT", CurrentPrice: 100.0, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: bars1h}}},
			"DOGEUSDT": {Symbol: "DOGEUSDT", CurrentPrice: 0.40, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: bars1h}}},
		},
	}

	userPrompt := eng.BuildUserPrompt(ctx)
	for _, mustHave := range []string{
		"## Pre-Selected P47 H1 Candidates (2)",
		"SOLUSDT [LOCKED DIRECTION: LONG -> open_long]",
		"DOGEUSDT [LOCKED DIRECTION: SHORT -> open_short]",
		"locked_stop_loss: 95",
		"opposing_wall_veto_zone (0.5R from entry): 102.5",
		"ls_crowding: top_ls_position=1.3500, global_ls_account=0.9500, divergence=+0.4000",
	} {
		if !strings.Contains(userPrompt, mustHave) {
			t.Fatalf("P47 user prompt missing %q:\n%s", mustHave, userPrompt)
		}
	}

	// Test parser + validator contract on mixed LLM response:
	// 1. SOLUSDT: PASS (with self-reported confidence 72 -> forced to 85; take_profit forced to 0; stop_loss locked to 95.0)
	// 2. DOGEUSDT: VETO ("wait" with one-line reason -> logged in VetoedDecisions)
	// 3. AVAXUSDT: omitted from JSON -> implicit veto logged in VetoedDecisions
	// 4. PEPEUSDT: hallucinated alternative symbol -> rejected into DroppedDecisions
	// 5. DOGEUSDT wrong direction attempt ("open_long" on locked SHORT) -> tested separately below
	rawResp := `<reasoning>
SOLUSDT [LOCKED LONG]: PASS - clean 1h structure.
DOGEUSDT [LOCKED SHORT]: VETO - 1h flash crash wick distortion (2.1x ATR).
</reasoning>
<decision>
` + "```json" + `
[
  {"symbol": "SOLUSDT", "action": "open_long", "leverage": 5, "position_size_usd": 300, "stop_loss": 97.0, "take_profit": 120.0, "confidence": 72, "reasoning": "PASS: clean completed 1h candles"},
  {"symbol": "DOGEUSDT", "action": "wait", "confidence": 0, "reasoning": "VETO: extreme 2.1x ATR lower rejection wick on last completed 1h bar"},
  {"symbol": "PEPEUSDT", "action": "open_long", "leverage": 5, "position_size_usd": 200, "stop_loss": 1.0, "take_profit": 2.0, "confidence": 85, "reasoning": "PASS: alternative coin"}
]
` + "```" + `
</decision>`

	cands := []P47H1Candidate{solCand, dogeCand, avaxCand}
	bySym := map[string]*P47H1Candidate{
		"SOLUSDT":  &solCand,
		"DOGEUSDT": &dogeCand,
		"AVAXUSDT": &avaxCand,
	}
	fullDec, err := parseFullDecisionResponse(rawResp, 1000.0, 5, 5, 5.0, 1.0, decisionGateParams{
		minPositionSize:    12,
		minConfidence:      80,
		maxRiskPerTradePct: 2.0,
		p47H1Mode:          true,
		p47ExitMode:        true,
		p47H1Candidates:    cands,
		p47H1CandidateOf: func(sym string) (*P47H1Candidate, bool) {
			c, ok := bySym[sym]
			return c, ok
		},
	})
	if err != nil {
		t.Fatalf("parseFullDecisionResponse failed: %v", err)
	}

	// PEPEUSDT alternative symbol must be dropped!
	if len(fullDec.DroppedDecisions) != 1 || fullDec.DroppedDecisions[0].Symbol != "PEPEUSDT" {
		t.Fatalf("expected hallucinated PEPEUSDT dropped, got %+v", fullDec.DroppedDecisions)
	}
	// DOGEUSDT explicit veto + AVAXUSDT omitted veto must both be recorded in VetoedDecisions!
	if len(fullDec.VetoedDecisions) != 2 {
		t.Fatalf("expected 2 vetoed decisions (DOGE explicit + AVAX implicit), got %+v", fullDec.VetoedDecisions)
	}

	// Kept decisions: SOLUSDT open_long + DOGEUSDT wait
	var solDec *Decision
	for i := range fullDec.Decisions {
		if fullDec.Decisions[i].Symbol == "SOLUSDT" {
			solDec = &fullDec.Decisions[i]
		}
	}
	if solDec == nil {
		t.Fatalf("expected SOLUSDT PASS decision kept, got %+v", fullDec.Decisions)
	}
	if solDec.Confidence != P47VetoFixedConfidence {
		t.Fatalf("PASS confidence = %d, want fixed %d", solDec.Confidence, P47VetoFixedConfidence)
	}
	if math.Abs(solDec.StopLoss-95.0) > 1e-9 || solDec.TakeProfit != 0 || math.Abs(solDec.DecisionStopDist-5.0) > 1e-9 {
		t.Fatalf("SOL locked stop/TP mismatch: sl=%.4f tp=%.4f stopDist=%.4f", solDec.StopLoss, solDec.TakeProfit, solDec.DecisionStopDist)
	}

	// Verify direction lock rejects flipping DOGEUSDT (locked SHORT) to open_long
	flipResp := `<decision>[{"symbol":"DOGEUSDT","action":"open_long","leverage":5,"position_size_usd":100,"stop_loss":0.38,"confidence":85,"reasoning":"PASS"}]</decision>`
	flipDec, err := parseFullDecisionResponse(flipResp, 1000.0, 5, 5, 5.0, 1.0, decisionGateParams{
		minPositionSize: 12,
		p47H1Mode:       true,
		p47ExitMode:     true,
		p47H1Candidates: []P47H1Candidate{dogeCand},
		p47H1CandidateOf: func(sym string) (*P47H1Candidate, bool) {
			if sym == "DOGEUSDT" {
				return &dogeCand, true
			}
			return nil, false
		},
	})
	if err != nil {
		t.Fatalf("parse flip response error: %v", err)
	}
	if len(flipDec.Decisions) != 0 || len(flipDec.DroppedDecisions) != 1 {
		t.Fatalf("expected flipped direction rejected, got kept=%+v dropped=%+v", flipDec.Decisions, flipDec.DroppedDecisions)
	}
}
