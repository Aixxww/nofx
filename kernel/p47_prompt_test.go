package kernel

import (
	"math"
	"nofx/market"
	"nofx/mcp"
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

type stubPureVetoAIClient struct {
	resp       string
	lastSys    string
	lastUser   string
	callCount  int
}

func (s *stubPureVetoAIClient) SetAPIKey(string, string, string) {}
func (s *stubPureVetoAIClient) SetTimeout(time.Duration)         {}
func (s *stubPureVetoAIClient) CallWithMessages(sys, usr string) (string, error) {
	s.callCount++
	s.lastSys = sys
	s.lastUser = usr
	return s.resp, nil
}
func (s *stubPureVetoAIClient) CallWithRequest(*mcp.Request) (string, error) { return s.resp, nil }
func (s *stubPureVetoAIClient) CallWithRequestStream(*mcp.Request, func(string)) (string, error) {
	return s.resp, nil
}
func (s *stubPureVetoAIClient) CallWithRequestFull(*mcp.Request) (*mcp.LLMResponse, error) {
	return &mcp.LLMResponse{Content: s.resp}, nil
}

func TestPureVeto_LocksDeterministicSizeOverridesOverridePromptAndSkipsOpenPosImplicitVeto(t *testing.T) {
	evalH := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	// 1. Multi-Route & P47 H1 unconditionally overwrite BOTH under-sized ($62) and
	//    oversized ($500 > $309.24 maxPositionValue) LLM proposals with deterministic
	//    constant-R size & leverage, recording a PricingNotes entry.
	//    Equity = $309.24, effRiskPct = 1.50%, entry = 100.0, stopDist = 3.15
	//    -> denom = 0.0315 + 0.0015 = 0.033 -> floor(309.24 * 0.015 / 0.033 * 100)/100 = $140.56.
	routeSig := RouteSignal{
		BucketID:             store.BucketIDP47H1,
		RuleHash:             "b1_hash",
		EvalHour:             evalH,
		TriggerTime:          evalH,
		Symbol:               "SOLUSDT",
		Direction:            "long",
		EntryRefPrice:        100.0,
		ATR14_1h:             1.575,
		StopDistance:         3.15,
		StopLoss:             96.85,
		OpenInterestValueUSD: rf64p(15_000_000),
		FundingRate:          -0.0001,
		FundingKnown:         true,
		ExitMode:             store.RouteExitModeP47TimeSL,
		TimeExitHours:        12.0,
		MakerEntry:           true,
		VetoMode:             store.RouteVetoModePureVeto,
		RiskPctOverride:      1.50,
	}
	routeGates := decisionGateParams{
		minPositionSize:    12.0,
		minConfidence:      80,
		maxRiskPerTradePct: 1.50,
		routeMode:          true,
		routeCandidates:    []RouteSignal{routeSig},
		routeCandidateOf: func(sym string) (*RouteSignal, bool) {
			if market.Normalize(sym) == "SOLUSDT" {
				return &routeSig, true
			}
			return nil, false
		},
	}

	// 1a. Under-sized ($62) + wrong leverage (2x) overwritten to ($140.56, 5x).
	underResp := `<decision>[{"symbol":"SOLUSDT","action":"open_long","leverage":2,"position_size_usd":62,"stop_loss":96.85,"take_profit":0,"confidence":85,"reasoning":"PASS: clean"}]</decision>`
	fdUnder, err := parseFullDecisionResponse(underResp, 309.24, 10, 5, 5.0, 1.0, routeGates)
	if err != nil {
		t.Fatalf("parse under-sized pure-veto PASS: %v", err)
	}
	if len(fdUnder.Decisions) != 1 || math.Abs(fdUnder.Decisions[0].PositionSizeUSD-140.56) > 1e-6 || fdUnder.Decisions[0].Leverage != 5 {
		t.Fatalf("expected under-sized pure-veto PASS overwritten to (140.56, 5x), got %+v", fdUnder.Decisions)
	}
	if !strings.Contains(strings.Join(fdUnder.Decisions[0].PricingNotes, " | "), "pure-veto deterministic sizing locked") {
		t.Fatalf("expected PricingNotes on deterministic overwrite, got %v", fdUnder.Decisions[0].PricingNotes)
	}

	// 1b. Oversized ($500 > $309.24 1.0x maxPositionValue) + 15x leverage is overwritten
	//     BEFORE maxPositionValue check instead of dropping the valid PASS trade!
	overResp := `<decision>[{"symbol":"SOLUSDT","action":"open_long","leverage":15,"position_size_usd":500,"stop_loss":96.85,"take_profit":0,"confidence":85,"reasoning":"PASS: clean"}]</decision>`
	fdOver, err := parseFullDecisionResponse(overResp, 309.24, 10, 5, 5.0, 1.0, routeGates)
	if err != nil {
		t.Fatalf("parse oversized pure-veto PASS: %v", err)
	}
	if len(fdOver.DroppedDecisions) != 0 || len(fdOver.Decisions) != 1 || math.Abs(fdOver.Decisions[0].PositionSizeUSD-140.56) > 1e-6 || fdOver.Decisions[0].Leverage != 5 {
		t.Fatalf("expected oversized pure-veto PASS admitted at (140.56, 5x), got kept=%+v dropped=%+v", fdOver.Decisions, fdOver.DroppedDecisions)
	}

	// 1c. P47 H1 pure-veto mode likewise overwrites under-sized & oversized LLM numbers.
	h1Cand := P47H1Candidate{
		Symbol:        "SOLUSDT",
		Direction:     "long",
		EntryRefPrice: 100.0,
		ATR14_1h:      1.575,
		StopDistance:  3.15,
		StopLoss:      96.85,
		TriggerTime:   evalH,
	}
	h1Gates := decisionGateParams{
		minPositionSize:    12.0,
		minConfidence:      80,
		maxRiskPerTradePct: 1.50,
		p47H1Mode:          true,
		p47ExitMode:        true,
		p47H1Candidates:    []P47H1Candidate{h1Cand},
		p47H1CandidateOf: func(sym string) (*P47H1Candidate, bool) {
			if market.Normalize(sym) == "SOLUSDT" {
				return &h1Cand, true
			}
			return nil, false
		},
	}
	fdH1, err := parseFullDecisionResponse(overResp, 309.24, 10, 5, 5.0, 1.0, h1Gates)
	if err != nil || len(fdH1.Decisions) != 1 || math.Abs(fdH1.Decisions[0].PositionSizeUSD-140.56) > 1e-6 || fdH1.Decisions[0].Leverage != 5 {
		t.Fatalf("expected P47 H1 pure-veto PASS admitted at (140.56, 5x), got err=%v kept=%+v dropped=%+v", err, fdH1.Decisions, fdH1.DroppedDecisions)
	}

	// 1d. Discretionary mode runs maxRiskPerTradePct trim BEFORE maxPositionValue rejection:
	//     equity=1000, altcoinPosRatio=1.0 (maxPositionValue=1000), risk=2.0%, price=100, stop=95
	//     -> maxNotional = 20 / 0.0515 = 388.35 <= 1000, so proposed 1500 trims to ~388.35 instead of dropping!
	discDec := Decision{
		Symbol:          "SOLUSDT",
		Action:          "open_long",
		Leverage:        5,
		PositionSizeUSD: 1500,
		StopLoss:        95,
		TakeProfit:      115,
		Confidence:      85,
	}
	discGates := decisionGateParams{
		minPositionSize:    12.0,
		maxRiskPerTradePct: 2.0,
		priceOf:            func(string) (float64, bool) { return 100.0, true },
	}
	if err := validateDecision(&discDec, 1000.0, 10, 5, 5.0, 1.0, discGates); err != nil {
		t.Fatalf("discretionary open that trims below maxPositionValue must be admitted, got err=%v", err)
	}
	if math.Abs(discDec.PositionSizeUSD-388.3495) > 0.02 {
		t.Fatalf("expected discretionary size trimmed to ~388.35, got %.2f", discDec.PositionSizeUSD)
	}

	// 2. Pre-prompt sub-minimum drop in finalizeMultiRouteCandidates AND finalizeP47H1Candidates:
	//    equity = $100, minPositionSize = $12, risk = 0.75%, ATR14(1h) = 6.0 -> StopDistance = 12.0 (12%)
	//    -> sizeUSD = floor(100 * 0.0075 / 0.1215 * 100)/100 = $6.17 < $12.00 -> dropped pre-prompt!
	wideBars := makeCustomCompleted1hBars(evalH, 70, 100.0, 6.0, 6.0)
	mrSubCfg := store.GetDefaultStrategyConfig("en")
	mrSubCfg.CoinSource.MultiRouteEnabled = true
	mrSubCfg.CoinSource.Routes = map[string]store.RouteBucketConfig{
		store.BucketIDP47H1: {Mode: store.RouteModeLiveProbation, VetoMode: store.RouteVetoModePureVeto},
	}
	mrSubCfg.RiskControl.MinPositionSize = 12.0
	mrSubCfg.RiskControl.RouteProbationRiskPct = 0.75
	mrSubCfg.RiskControl.MaxRiskPerTradePct = 0.75
	mrSubCfg.RiskControl.AltcoinMaxLeverage = 5
	mrSubCfg.RiskControl.AltcoinMaxPositionValueRatio = 1.0
	mrSubEng := NewStrategyEngine(&mrSubCfg)

	wideSig := RouteSignal{
		BucketID:             store.BucketIDP47H1,
		RuleHash:             "b1_hash",
		EvalHour:             evalH,
		TriggerTime:          evalH,
		Symbol:               "WIDEUSDT",
		Direction:            "long",
		EntryRefPrice:        100.0,
		OpenInterestValueUSD: rf64p(20_000_000),
		FundingRate:          -0.0001,
		FundingKnown:         true,
		RiskPctOverride:      0.75,
	}
	mrSubCtx := &Context{
		Account: AccountInfo{TotalEquity: 100.0, AvailableBalance: 100.0},
		CandidateCoins: []CandidateCoin{
			{Symbol: "WIDEUSDT", Sources: []string{store.BucketIDP47H1}, BoardSide: "long", Route: &wideSig},
		},
		MarketDataMap: map[string]*market.Data{
			"WIDEUSDT": {
				Symbol:       "WIDEUSDT",
				CurrentPrice: 100.0,
				TimeframeData: map[string]*market.TimeframeSeriesData{
					"1h": {Timeframe: "1h", Klines: wideBars, FullKlines: wideBars, ATR14: 6.0},
				},
			},
		},
	}
	finalizeMultiRouteCandidates(mrSubCtx, mrSubEng)
	if len(mrSubCtx.CandidateCoins) != 0 || mrSubCtx.CandidateDrops["WIDEUSDT"] != "risk_budget_below_min_size" {
		t.Fatalf("expected MultiRoute sub-min candidate dropped with risk_budget_below_min_size, got coins=%+v drops=%v",
			mrSubCtx.CandidateCoins, mrSubCtx.CandidateDrops)
	}

	p47SubCfg := store.GetDefaultStrategyConfig("en")
	p47SubCfg.CoinSource.P47H1Enabled = true
	p47SubCfg.RiskControl.MinPositionSize = 12.0
	p47SubCfg.RiskControl.MaxRiskPerTradePct = 0.75
	p47SubCfg.RiskControl.AltcoinMaxLeverage = 5
	p47SubCfg.RiskControl.AltcoinMaxPositionValueRatio = 1.0
	p47SubEng := NewStrategyEngine(&p47SubCfg)
	wideH1 := P47H1Candidate{
		Symbol:        "WIDEUSDT",
		Direction:     "long",
		EntryRefPrice: 100.0,
		TriggerTime:   evalH,
	}
	p47SubCtx := &Context{
		Account: AccountInfo{TotalEquity: 100.0, AvailableBalance: 100.0},
		CandidateCoins: []CandidateCoin{
			{Symbol: "WIDEUSDT", Sources: []string{"p47_h1"}, BoardSide: "long", P47H1: &wideH1},
		},
		MarketDataMap: map[string]*market.Data{
			"WIDEUSDT": {
				Symbol:       "WIDEUSDT",
				CurrentPrice: 100.0,
				TimeframeData: map[string]*market.TimeframeSeriesData{
					"1h": {Timeframe: "1h", Klines: wideBars, FullKlines: wideBars, ATR14: 6.0},
				},
			},
		},
	}
	finalizeP47H1Candidates(p47SubCtx, p47SubEng)
	if len(p47SubCtx.CandidateCoins) != 0 || p47SubCtx.CandidateDrops["WIDEUSDT"] != "risk_budget_below_min_size" {
		t.Fatalf("expected P47 H1 sub-min candidate dropped with risk_budget_below_min_size, got coins=%+v drops=%v",
			p47SubCtx.CandidateCoins, p47SubCtx.CandidateDrops)
	}

	// 3. Pure-veto modes take precedence over traderPromptOverride=true (ignoring full
	//    base replacement while still allowing non-override traderPrompt as # Trader Directive).
	mrSubEng.SetTraderPrompt("DISCRETIONARY_FULL_BASE_OVERRIDE", true)
	mrSys := mrSubEng.BuildSystemPrompt(1000, "balanced")
	if !strings.Contains(mrSys, "Multi-Route Microstructure Pure Anomaly-Veto Filter") || strings.Contains(mrSys, "DISCRETIONARY_FULL_BASE_OVERRIDE") {
		t.Fatalf("Multi-Route pure-veto mode must ignore traderPromptOverride=true, got:\n%s", mrSys)
	}
	mrSubEng.SetTraderPrompt("Veto spike anomalies during CPI.", false)
	mrSysDir := mrSubEng.BuildSystemPrompt(1000, "balanced")
	if !strings.Contains(mrSysDir, "# Trader Directive") || !strings.Contains(mrSysDir, "Veto spike anomalies during CPI.") {
		t.Fatalf("Multi-Route pure-veto mode must append non-override traderPrompt as # Trader Directive, got:\n%s", mrSysDir)
	}

	p47SubEng.SetTraderPrompt("DISCRETIONARY_FULL_BASE_OVERRIDE", true)
	p47Sys := p47SubEng.BuildSystemPrompt(1000, "balanced")
	if !strings.Contains(p47Sys, "P47 H1 Pure Anomaly-Veto Filter") || strings.Contains(p47Sys, "DISCRETIONARY_FULL_BASE_OVERRIDE") {
		t.Fatalf("P47 H1 pure-veto mode must ignore traderPromptOverride=true, got:\n%s", p47Sys)
	}

	// 4. Open-position symbols omitted from pure-veto prompts must NOT log false
	//    "omitted from LLM decision array (implicit anomaly veto)" in VetoedDecisions.
	cleanBars := makeCustomCompleted1hBars(evalH, 70, 100.0, 2.0, 2.0)
	e2eCfg := store.GetDefaultStrategyConfig("en")
	e2eCfg.CoinSource.P47H1Enabled = true
	e2eCfg.RiskControl.P47ExitMode = true
	e2eCfg.RiskControl.MaxPositions = 3
	e2eCfg.RiskControl.MaxRiskPerTradePct = 1.5
	e2eCfg.RiskControl.AltcoinMaxLeverage = 5
	e2eCfg.RiskControl.AltcoinMaxPositionValueRatio = 1.0
	e2eEng := NewStrategyEngine(&e2eCfg)
	e2eEng.SetTraderPrompt("DISCRETIONARY_FULL_BASE_OVERRIDE", true)

	openCand := P47H1Candidate{Symbol: "OPENUSDT", Direction: "long", EntryRefPrice: 100.0, ATR14_1h: 2.0, StopDistance: 4.0, StopLoss: 96.0, TriggerTime: evalH}
	freshCand := P47H1Candidate{Symbol: "FRESHUSDT", Direction: "long", EntryRefPrice: 100.0, ATR14_1h: 2.0, StopDistance: 4.0, StopLoss: 96.0, TriggerTime: evalH}
	e2eCtx := &Context{
		CurrentTime: evalH.Format(time.RFC3339),
		Account:     AccountInfo{TotalEquity: 1000.0, AvailableBalance: 800.0, PositionCount: 1},
		Positions: []PositionInfo{
			{Symbol: "OPENUSDT", Side: "long", EntryPrice: 98.0, MarkPrice: 100.0, Quantity: 2.0, Leverage: 5},
		},
		CandidateCoins: []CandidateCoin{
			{Symbol: "OPENUSDT", Sources: []string{"p47_h1"}, BoardSide: "long", P47H1: &openCand},
			{Symbol: "FRESHUSDT", Sources: []string{"p47_h1"}, BoardSide: "long", P47H1: &freshCand},
		},
		MarketDataMap: map[string]*market.Data{
			"OPENUSDT":  {Symbol: "OPENUSDT", CurrentPrice: 100.0, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: cleanBars, FullKlines: cleanBars, ATR14: 2.0}}},
			"FRESHUSDT": {Symbol: "FRESHUSDT", CurrentPrice: 100.0, TimeframeData: map[string]*market.TimeframeSeriesData{"1h": {Timeframe: "1h", Klines: cleanBars, FullKlines: cleanBars, ATR14: 2.0}}},
		},
	}
	aiStub := &stubPureVetoAIClient{
		resp: `<reasoning>FRESHUSDT: PASS</reasoning><decision>[{"symbol":"FRESHUSDT","action":"open_long","leverage":2,"position_size_usd":50,"stop_loss":96,"take_profit":0,"confidence":85,"reasoning":"PASS: clean"}]</decision>`,
	}
	e2eDec, err := GetFullDecisionWithStrategy(e2eCtx, aiStub, e2eEng, "balanced")
	if err != nil {
		t.Fatalf("GetFullDecisionWithStrategy error: %v", err)
	}
	if len(e2eDec.VetoedDecisions) != 0 {
		t.Fatalf("expected 0 VetoedDecisions (open position OPENUSDT was omitted from prompt), got %+v", e2eDec.VetoedDecisions)
	}
	if len(e2eDec.Decisions) != 1 || e2eDec.Decisions[0].Symbol != "FRESHUSDT" || e2eDec.Decisions[0].Leverage != 5 {
		t.Fatalf("expected FRESHUSDT open_long kept with locked 5x leverage, got %+v", e2eDec.Decisions)
	}
	if strings.Contains(aiStub.lastSys, "DISCRETIONARY_FULL_BASE_OVERRIDE") {
		t.Fatalf("expected pure-veto system prompt sent to AI instead of trader override")
	}
}
