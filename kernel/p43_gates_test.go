package kernel

import (
	"strings"
	"testing"
	"time"

	"nofx/market"
	"nofx/store"
)

// P43: hard entry gates H1-H8 in the kernel (long opens), plus the
// prompt-side coherence changes (volume doctrine seam fix, P43
// wording under pricing mode, HTF facts in the Computed checks
// line). Thresholds are the prompt's Playbook-B bounds; the
// Playbook-A bounds stay prompt-side.

func p43Checks() *primaryChecks {
	oi1, oi4 := 1.2, 0.8
	return &primaryChecks{
		Timeframe:    "15m",
		ATR14:        2,
		EMA20:        99.4,
		DistATR:      0.3,
		SwingLow:     95,
		SwingHigh:    110,
		VolRatio:     0.7,
		VolBars:      14,
		OK:           true,
		HTFOK:        true,
		Aligned4h:    true,
		Aligned1h:    true,
		Dist1hATR:    0.8,
		RSI1h:        55,
		OIChange1h:   &oi1,
		OIChange4h:   &oi4,
		FundingRate:  0.0001,
		FundingKnown: true,
	}
}

func p43Gates(checks *primaryChecks) decisionGateParams {
	return decisionGateParams{
		minPositionSize:    12,
		minRiskRewardRatio: 1.8,
		guardPricingMode:   true,
		p43HardGates:       true,
		priceOf:            func(string) (float64, bool) { return 100, true },
		checksOf:           func(string) *primaryChecks { return checks },
		candidateMetaOf: func(string) (candidateMeta, bool) {
			return candidateMeta{BoardSide: "long", PatternTags: []string{"trend_continuation"}}, true
		},
	}
}

// Clean reference open: stop 94 below swing low 95 (dist 6), TP 112
// → R:R 2.0. Passes every gate.
func p43Open() Decision {
	return Decision{
		Symbol:          "SOLUSDT",
		Action:          "open_long",
		Leverage:        5,
		PositionSizeUSD: 100,
		StopLoss:        94,
		TakeProfit:      112,
		Confidence:      90,
	}
}

func p43WantReject(t *testing.T, name string, gates decisionGateParams, want string) {
	t.Helper()
	d := p43Open()
	err := validateDecision(&d, 1000, 10, 10, 3, 3, gates)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s: err = %v, want rejection containing %q", name, err, want)
	}
}

func TestP43CleanOpenPasses(t *testing.T) {
	d := p43Open()
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, p43Gates(p43Checks())); err != nil {
		t.Fatalf("clean open: err = %v, want pass", err)
	}
}

func TestP43H1BoardAndPattern(t *testing.T) {
	gates := p43Gates(p43Checks())
	gates.candidateMetaOf = func(string) (candidateMeta, bool) {
		return candidateMeta{BoardSide: "short", PatternTags: []string{"trend_continuation"}}, true
	}
	p43WantReject(t, "short board", gates, "H1 board gate")

	gates = p43Gates(p43Checks())
	gates.candidateMetaOf = func(string) (candidateMeta, bool) {
		return candidateMeta{BoardSide: "long", PatternTags: []string{"trend_continuation", "overheated"}}, true
	}
	p43WantReject(t, "overheated", gates, "H1 pattern gate")
}

func TestP43H2Alignment(t *testing.T) {
	c := p43Checks()
	c.Aligned4h = false
	p43WantReject(t, "4h misaligned", p43Gates(c), "H2")

	c = p43Checks()
	c.HTFOK = false
	p43WantReject(t, "HTF unavailable", p43Gates(c), "fail-closed, H2")
}

func TestP43H3ExtensionBounds(t *testing.T) {
	c := p43Checks()
	c.DistATR = 2.0
	p43WantReject(t, "extended +2.0", p43Gates(c), "H3")

	c = p43Checks()
	c.DistATR = -1.0
	p43WantReject(t, "breakdown -1.0", p43Gates(c), "H3")
}

func TestP43H4OneHourCeilings(t *testing.T) {
	c := p43Checks()
	c.Dist1hATR = 2.6
	p43WantReject(t, "1h dist 2.6", p43Gates(c), "H4")

	c = p43Checks()
	c.RSI1h = 79
	p43WantReject(t, "1h RSI 79", p43Gates(c), "H4")
}

func TestP43H5OIGate(t *testing.T) {
	c := p43Checks()
	oi := -1.5
	c.OIChange1h = &oi
	p43WantReject(t, "OI 1h -1.5", p43Gates(c), "H5")

	c = p43Checks()
	oi1, oi4 := -0.2, -0.3
	c.OIChange1h, c.OIChange4h = &oi1, &oi4
	p43WantReject(t, "OI both falling", p43Gates(c), "H5")

	// Unavailable OI history does not hard-block (prompt-side soft
	// fail instead).
	c = p43Checks()
	c.OIChange1h, c.OIChange4h = nil, nil
	d := p43Open()
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, p43Gates(c)); err != nil {
		t.Fatalf("OI unavailable: err = %v, want pass", err)
	}
}

func TestP43H6ChasingBlock(t *testing.T) {
	c := p43Checks()
	c.VolRatio = 1.25
	c.DistATR = 0.6
	p43WantReject(t, "chasing band extended", p43Gates(c), "H6")

	// Same ratio band but price near EMA20 (a pullback, not a
	// chase): not blocked.
	c = p43Checks()
	c.VolRatio = 1.25
	c.DistATR = 0.3
	d := p43Open()
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, p43Gates(c)); err != nil {
		t.Fatalf("chasing band not extended: err = %v, want pass", err)
	}
}

func TestP43H7StructuralStopPricedAfterRevert(t *testing.T) {
	// H7 reverted (user, 2026-12-09): a stop inside the swing low
	// is no longer hard-rejected by the P43 block — the P42 pricing
	// block prices the size by the structural distance instead.
	gates := p43Gates(p43Checks())
	d := p43Open()
	d.StopLoss = 96
	d.TakeProfit = 118 // keep R:R ≥ 1.8 so the R:R gate stays out of the way
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("inside-structure stop under pricing+P43 after H7 revert: err = %v, want priced admission", err)
	}
}

func TestP43H7RRPricedAfterRevert(t *testing.T) {
	// H7 reverted (user, 2026-12-09): R:R 1.5 (stop 94 dist 6,
	// TP 109) under pricing+P43 is admitted at a priced size, the
	// same as with P43 off — only the 1.2 hard floor still rejects.
	gates := p43Gates(p43Checks())
	d := p43Open()
	d.TakeProfit = 109
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("sub-threshold R:R under pricing+P43 after H7 revert: err = %v, want priced admission", err)
	}
	if len(d.PricingNotes) == 0 {
		t.Fatal("priced admission should carry a pricing note")
	}

	// R:R 1.0 (TP 106) is below the pricing hard floor: rejected
	// even after the revert.
	d2 := p43Open()
	d2.TakeProfit = 106
	err := validateDecision(&d2, 1000, 10, 10, 3, 3, gates)
	if err == nil || !strings.Contains(err.Error(), "hard floor") {
		t.Fatalf("R:R below the pricing hard floor: err = %v, want hard-floor rejection", err)
	}
}

func TestP43H8FundingCap(t *testing.T) {
	c := p43Checks()
	c.FundingRate = 0.0006
	p43WantReject(t, "funding 0.06%", p43Gates(c), "H8")
}

func TestP43FailClosedOnMissingChecks(t *testing.T) {
	gates := p43Gates(nil)
	p43WantReject(t, "nil checks", gates, "fail-closed, H3")
}

func TestP43ShortOpensUnaffected(t *testing.T) {
	// The H-gates encode long-playbook geometry; a short open with
	// long-hostile checks is not the P43 block's business (other
	// gates still apply, all off here).
	c := p43Checks()
	c.Aligned4h = false
	gates := p43Gates(c)
	d := Decision{
		Symbol: "SOLUSDT", Action: "open_short", Leverage: 5,
		PositionSizeUSD: 100, StopLoss: 106, TakeProfit: 88, Confidence: 90,
	}
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("short open: err = %v, want pass (P43 is long-only)", err)
	}
}

func TestP43ComputedChecksPrintHTF(t *testing.T) {
	line := formatComputedChecks(p43Checks())
	for _, want := range []string{"4h_aligned = yes", "1h_aligned = yes", "1h dist_to_ema20 = +0.80 ATR", "1h RSI14 = 55.0"} {
		if !strings.Contains(line, want) {
			t.Errorf("computed checks line missing %q: %s", want, line)
		}
	}
}

func TestP43PromptCoherence(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.GuardPricingMode = true
	cfg.RiskControl.P43HardGates = true
	cfg.RiskControl.MinRiskRewardRatio = 1.8
	cfg.RiskControl.RequireStructuralStop = true
	prompt := NewStrategyEngine(&cfg).BuildSystemPrompt(1000, "balanced")

	for _, want := range []string{
		"P43 HARD GATES (kernel)",
		"P43 Entry Gates",
		"confirmed only by true expansion (ratio ≥ 1.5)",
		"chasing 1.0-1.5 / expanding >= 1.5",
		"H7 is NOT kernel-gated",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("P43 prompt missing %q", want)
		}
	}
	for _, gone := range []string{
		"must show expansion (ratio ≥ 1.0)",
		"are NOT rejected — the kernel prices your position size by the STRUCTURAL risk distance",
		"Kernel-enforced (P43 H7)",
	} {
		if strings.Contains(prompt, gone) {
			t.Errorf("P43 prompt still contains superseded wording %q", gone)
		}
	}
}

func TestSymmetricShortGates_PrintsShortAlignedAndCloseRejectsEmptyOrAllSymbol(t *testing.T) {
	// 1. Default-off (SymmetricShortGates=false): Computed checks & system prompt
	//    must NOT print 4h_short_aligned / 1h_short_aligned or G-S2 / G-S3 docs,
	//    and when P43HardGates=false, Discipline #4 must NOT claim kernel rejection.
	c := p43Checks()
	c.Aligned4h = false
	c.Aligned1h = false
	c.ShortAligned4h = true
	c.ShortAligned1h = false // tangled EMAs on 1h: neither Aligned1h nor ShortAligned1h!

	lineOff := formatComputedChecks(c)
	if strings.Contains(lineOff, "4h_short_aligned") || strings.Contains(lineOff, "1h_short_aligned") {
		t.Fatalf("default-off formatComputedChecks leaked short_aligned fields: %s", lineOff)
	}
	lineOn := formatComputedChecks(c, true)
	for _, want := range []string{"4h_aligned = no", "1h_aligned = no", "4h_short_aligned = yes", "1h_short_aligned = no"} {
		if !strings.Contains(lineOn, want) {
			t.Fatalf("SymmetricShortGates=true formatComputedChecks missing %q: %s", want, lineOn)
		}
	}

	defCfg := store.GetDefaultStrategyConfig("en")
	defPrompt := NewStrategyEngine(&defCfg).BuildSystemPrompt(1000, "balanced")
	if strings.Contains(defPrompt, "The kernel rejects such opens outright") {
		t.Fatalf("P43HardGates=false prompt must not claim kernel H6 rejection")
	}
	if strings.Contains(defPrompt, "G-S2") || strings.Contains(defPrompt, "G-S3") || strings.Contains(defPrompt, "4h_short_aligned") {
		t.Fatalf("SymmetricShortGates=false prompt must not include G-S2/G-S3 short gate text")
	}
	for _, wantRubric := range []string{
		"up-to-20-bar mean",
		"1.0 <= ratio < 1.5",
		"0.6 <= ratio < 1.0",
		"soft fail (-5 pts)",
	} {
		if !strings.Contains(defPrompt, wantRubric) {
			t.Fatalf("prompt missing reconciled CodeConfidence volume rubric text %q", wantRubric)
		}
	}

	// 2. SymmetricShortGates=true + P43HardGates=true: BuildSystemPrompt documents G-S2/G-S3
	//    and BuildUserPrompt renders 4h_short_aligned / 1h_short_aligned on candidates.
	symCfg := store.GetDefaultStrategyConfig("en")
	symCfg.RiskControl.P43HardGates = true
	symCfg.RiskControl.GuardPricingMode = true
	symCfg.RiskControl.SymmetricShortGates = true
	symCfg.Indicators.Klines.PrimaryTimeframe = "15m"
	symCfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	symEng := NewStrategyEngine(&symCfg)
	symSys := symEng.BuildSystemPrompt(1000, "balanced")
	for _, want := range []string{
		"The kernel rejects such opens outright",
		"G-S2",
		"G-S3",
		"4h_short_aligned",
		"1h_short_aligned",
		"-0.05%",
		"+0.05%",
	} {
		if !strings.Contains(symSys, want) {
			t.Fatalf("SymmetricShortGates=true system prompt missing %q", want)
		}
	}

	evalT := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	bars15m := makeCompleted1hBars(evalT, 25, 100.0, 1.5, false)
	bars1h := makeCompleted1hBars(evalT, 60, 100.0, 2.0, false)
	bars4h := makeCompleted1hBars(evalT, 60, 100.0, 4.0, false)
	ema20Down := make([]float64, 60)
	ema50Down := make([]float64, 60)
	rsi1h := make([]float64, 60)
	for i := range ema20Down {
		ema20Down[i] = 105.0
		ema50Down[i] = 110.0 // price 90..100 < EMA20(105) < EMA50(110) -> ShortAligned = true!
		rsi1h[i] = 42.0
	}
	uCtx := &Context{
		CurrentTime: "2026-12-15 12:00:00 UTC",
		Account:     AccountInfo{TotalEquity: 1000, AvailableBalance: 1000},
		CandidateCoins: []CandidateCoin{
			{Symbol: "SOLUSDT", Sources: []string{"ai500"}, BoardSide: "short"},
		},
		MarketDataMap: map[string]*market.Data{
			"SOLUSDT": {
				Symbol:       "SOLUSDT",
				CurrentPrice: 95.0,
				TimeframeData: map[string]*market.TimeframeSeriesData{
					"15m": {Timeframe: "15m", Klines: bars15m, FullKlines: bars15m, EMA20Values: ema20Down[:len(bars15m)], ATR14: 1.5},
					"1h":  {Timeframe: "1h", Klines: bars1h, FullKlines: bars1h, EMA20Values: ema20Down, EMA50Values: ema50Down, RSI14Values: rsi1h, ATR14: 2.0},
					"4h":  {Timeframe: "4h", Klines: bars4h, FullKlines: bars4h, EMA20Values: ema20Down, EMA50Values: ema50Down, ATR14: 4.0},
				},
			},
		},
	}
	userPromptOn := symEng.BuildUserPrompt(uCtx)
	if !strings.Contains(userPromptOn, "4h_short_aligned = yes | 1h_short_aligned = yes") {
		t.Fatalf("expected BuildUserPrompt with SymmetricShortGates=true to print short alignment, got:\n%s", userPromptOn)
	}

	// 3. Single-symbol altcoin (ETHFIUSDT, BTCDOMUSDT, SOLUSDT) prompt cap & validator cap align on altcoin tier.
	singleAltCfg := store.GetDefaultStrategyConfig("en")
	singleAltCfg.CoinSource.SourceType = "static"
	singleAltCfg.CoinSource.StaticCoins = []string{"ETHFIUSDT"}
	singleAltCfg.RiskControl.AltcoinMaxPositionValueRatio = 1.0
	singleAltCfg.RiskControl.BTCETHMaxPositionValueRatio = 5.0
	singleAltCfg.RiskControl.AltcoinMaxLeverage = 5
	singleAltCfg.RiskControl.BTCETHMaxLeverage = 20
	singleAltEngine := NewStrategyEngine(&singleAltCfg)
	singleAltPrompt := singleAltEngine.BuildSystemPrompt(1000, "balanced")
	for _, want := range []string{
		"- Position Value Limit (ETHFIUSDT): max 1.0x account equity (exact USDT cap in User Prompt)",
		"- Trading Leverage (ETHFIUSDT): max 5x",
		`"symbol": "ETHFIUSDT", "action": "open_long", "leverage": 5, "position_size_usd": 100`,
	} {
		if !strings.Contains(singleAltPrompt, want) {
			t.Fatalf("single-symbol altcoin ETHFIUSDT prompt missing %q:\n%s", want, singleAltPrompt)
		}
	}
	singleAltUserPrompt := singleAltEngine.BuildUserPrompt(&Context{
		Account:       AccountInfo{TotalEquity: 1000, AvailableBalance: 1000},
		MarketDataMap: map[string]*market.Data{},
	})
	if !strings.Contains(singleAltUserPrompt, "Position Value Limit (ETHFIUSDT): max 1000 USDT (= equity 1000 × 1.0x)") {
		t.Fatalf("single-symbol altcoin ETHFIUSDT user prompt missing live dollar cap:\n%s", singleAltUserPrompt)
	}
	ethfiOver := Decision{Symbol: "ETHFIUSDT", Action: "open_long", Leverage: 5, PositionSizeUSD: 1500, StopLoss: 90, TakeProfit: 120, Confidence: 85}
	if err := validateDecision(&ethfiOver, 1000, 20, 5, 5.0, 1.0, decisionGateParams{minPositionSize: 12}); err != nil {
		t.Fatalf("expected ETHFIUSDT oversize open to soft-clip at 1.0x altcoin cap, got err %v", err)
	}
	if ethfiOver.PositionSizeUSD != 1000 || !strings.Contains(strings.Join(ethfiOver.PricingNotes, "|"), "(altcoin) notional 1500.00 USDT clipped to 1.0x equity cap 1000.00 USDT") {
		t.Fatalf("expected ETHFIUSDT to soft-clip to 1.0x altcoin cap 1000 (not BTC/ETH 5.0x), got size=%.2f notes=%v", ethfiOver.PositionSizeUSD, ethfiOver.PricingNotes)
	}
	btcMajor := Decision{Symbol: "BTC-USDC", Action: "open_long", Leverage: 10, PositionSizeUSD: 4000, StopLoss: 90000, TakeProfit: 110000, Confidence: 85}
	if err := validateDecision(&btcMajor, 1000, 20, 5, 5.0, 1.0, decisionGateParams{minPositionSize: 12}); err != nil {
		t.Fatalf("expected BTC-USDC to use major 5.0x cap, got %v", err)
	}

	// 4. Reject empty / "ALL" symbols on open_long, open_short, close_long, and close_short,
	//    while keeping {"symbol":"ALL","action":"wait"} valid.
	for _, action := range []string{"open_long", "open_short", "close_long", "close_short"} {
		for _, badSym := range []string{"", "   ", "ALL", "all", " ALL ", "ALLUSDT", "USDT", "ALL-USDC"} {
			d := Decision{
				Symbol:          badSym,
				Action:          action,
				Leverage:        5,
				PositionSizeUSD: 100,
				StopLoss:        90,
				TakeProfit:      120,
				Confidence:      85,
			}
			if action == "open_short" {
				d.StopLoss = 110
				d.TakeProfit = 80
			}
			if err := validateDecision(&d, 1000, 10, 5, 5.0, 1.0, decisionGateParams{minPositionSize: 12}); err == nil {
				t.Fatalf("expected %s with symbol %q to be rejected, but passed", action, badSym)
			}
		}
	}
	waitAll := Decision{Symbol: "ALL", Action: "wait"}
	if err := validateDecision(&waitAll, 1000, 10, 5, 5.0, 1.0, decisionGateParams{minPositionSize: 12}); err != nil {
		t.Fatalf("wait with symbol ALL must remain valid: %v", err)
	}
	validClose := Decision{Symbol: "SOLUSDT", Action: "close_short"}
	if err := validateDecision(&validClose, 1000, 10, 5, 5.0, 1.0, decisionGateParams{minPositionSize: 12}); err != nil {
		t.Fatalf("valid concrete close_short should pass: %v", err)
	}
}

// P1-T9 / MF-19: leverage is stepped down so liquidation stays beyond the
// stop plus LiquidationSafetyCushion (3%). Only leverage changes — the
// PositionSizeUSD risk budget and every signal threshold are untouched.
func TestLeverageAutoClampedAboveStopDistanceLiquidationThreshold(t *testing.T) {
	// Pure helper: 15% stop → floor(1/0.18) = 5x; 6% stop → floor(1/0.09) = 11x;
	// a stop wider than ~97% still floors at 1x; unusable inputs never clamp.
	cases := []struct {
		name               string
		lev                int
		stopDist, refPrice float64
		wantLev            int
		wantNote           bool
	}{
		{"15% stop clamps 10x to 5x", 10, 15, 100, 5, true},
		{"15% stop leaves 5x alone", 5, 15, 100, 5, false},
		{"6% stop leaves 10x alone", 10, 6, 100, 10, false},
		{"6% stop clamps 20x to 11x", 20, 6, 100, 11, true},
		{"1% stop clamps 50x to 25x", 50, 1, 100, 25, true},
		{"huge stop floors at 1x", 3, 99, 100, 1, true},
		{"no stop distance: no clamp", 20, 0, 100, 20, false},
		{"no ref price: no clamp", 20, 15, 0, 20, false},
	}
	for _, c := range cases {
		gotLev, note := ClampLeverageForLiquidation(c.lev, c.stopDist, c.refPrice)
		if gotLev != c.wantLev || (note != "") != c.wantNote {
			t.Fatalf("%s: ClampLeverageForLiquidation(%d, %.2f, %.2f) = (%d, %q), want lev %d note=%v",
				c.name, c.lev, c.stopDist, c.refPrice, gotLev, note, c.wantLev, c.wantNote)
		}
		if c.wantNote && !strings.Contains(note, "to keep liquidation outside") {
			t.Fatalf("%s: note %q missing liquidation wording", c.name, note)
		}
	}

	gates := decisionGateParams{
		minPositionSize:    12,
		minRiskRewardRatio: 1.8,
		priceOf:            func(string) (float64, bool) { return 100, true },
	}

	// Validator path, long: 10x with a 15% stop (85 vs ref 100) → 5x.
	long := Decision{Symbol: "SOLUSDT", Action: "open_long", Leverage: 10, PositionSizeUSD: 100,
		StopLoss: 85, TakeProfit: 160, Confidence: 90, DecisionRefPrice: 100}
	if err := validateDecision(&long, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("long 15%% stop: err = %v, want pass with clamp", err)
	}
	if long.Leverage != 5 {
		t.Fatalf("long 15%% stop: leverage = %dx, want 5x", long.Leverage)
	}
	if long.PositionSizeUSD != 100 {
		t.Fatalf("clamp must not touch the risk budget: size = %.2f, want 100", long.PositionSizeUSD)
	}
	if !strings.Contains(strings.Join(long.PricingNotes, "|"), "leverage stepped down 10x -> 5x to keep liquidation outside 15.00% stop") {
		t.Fatalf("long 15%% stop: missing clamp pricing note, notes=%v", long.PricingNotes)
	}

	// Validator path, short: 10x with a 15% stop above (115 vs 100) → 5x.
	short := Decision{Symbol: "SOLUSDT", Action: "open_short", Leverage: 10, PositionSizeUSD: 100,
		StopLoss: 115, TakeProfit: 40, Confidence: 90, DecisionRefPrice: 100}
	if err := validateDecision(&short, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("short 15%% stop: err = %v, want pass with clamp", err)
	}
	if short.Leverage != 5 {
		t.Fatalf("short 15%% stop: leverage = %dx, want 5x", short.Leverage)
	}

	// No DecisionRefPrice: falls back to the live price (priceOf = 100).
	noRef := Decision{Symbol: "SOLUSDT", Action: "open_long", Leverage: 10, PositionSizeUSD: 100,
		StopLoss: 85, TakeProfit: 160, Confidence: 90}
	if err := validateDecision(&noRef, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("live-price fallback: err = %v, want pass with clamp", err)
	}
	if noRef.Leverage != 5 {
		t.Fatalf("live-price fallback: leverage = %dx, want 5x", noRef.Leverage)
	}

	// Tight 6% stop: 10x is already liquidation-safe (max 11x) → unchanged, no note.
	tight := Decision{Symbol: "SOLUSDT", Action: "open_long", Leverage: 10, PositionSizeUSD: 100,
		StopLoss: 94, TakeProfit: 120, Confidence: 90, DecisionRefPrice: 100}
	if err := validateDecision(&tight, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("tight stop: err = %v, want pass", err)
	}
	if tight.Leverage != 10 || len(tight.PricingNotes) != 0 {
		t.Fatalf("tight stop: leverage = %dx notes=%v, want 10x and no notes", tight.Leverage, tight.PricingNotes)
	}
}
