package kernel

import (
	"strings"
	"testing"
)

// gatesOff returns gate params with every P32 gate disabled, for tests
// that exercise unrelated validation paths.
func gatesOff() decisionGateParams {
	return decisionGateParams{}
}

// fixedPrice returns a priceLookup that always reports the given price.
func fixedPrice(p float64) priceLookup {
	return func(string) (float64, bool) { return p, true }
}

// TestLeverageFallback tests automatic correction when leverage exceeds limit
func TestLeverageFallback(t *testing.T) {
	tests := []struct {
		name            string
		decision        Decision
		accountEquity   float64
		btcEthLeverage  int
		altcoinLeverage int
		wantLeverage    int // Expected leverage after correction
		wantError       bool
	}{
		{
			name: "Altcoin leverage exceeded - auto-correct to limit",
			decision: Decision{
				Symbol:          "SOLUSDT",
				Action:          "open_long",
				Leverage:        20, // Exceeds limit
				PositionSizeUSD: 100,
				StopLoss:        50,
				TakeProfit:      200,
			},
			accountEquity:   100,
			btcEthLeverage:  10,
			altcoinLeverage: 5, // Limit 5x
			wantLeverage:    5, // Should be corrected to 5
			wantError:       false,
		},
		{
			name: "BTC leverage exceeded - auto-correct to limit",
			decision: Decision{
				Symbol:          "BTCUSDT",
				Action:          "open_long",
				Leverage:        20, // Exceeds limit
				PositionSizeUSD: 1000,
				StopLoss:        90000,
				TakeProfit:      110000,
			},
			accountEquity:   100,
			btcEthLeverage:  10, // Limit 10x
			altcoinLeverage: 5,
			wantLeverage:    10, // Should be corrected to 10
			wantError:       false,
		},
		{
			name: "Leverage within limit - no correction",
			decision: Decision{
				Symbol:          "ETHUSDT",
				Action:          "open_short",
				Leverage:        5, // Not exceeded
				PositionSizeUSD: 500,
				StopLoss:        4000,
				TakeProfit:      3000,
			},
			accountEquity:   100,
			btcEthLeverage:  10,
			altcoinLeverage: 5,
			wantLeverage:    5, // Stays unchanged
			wantError:       false,
		},
		{
			name: "Leverage is 0 - should error",
			decision: Decision{
				Symbol:          "SOLUSDT",
				Action:          "open_long",
				Leverage:        0, // Invalid
				PositionSizeUSD: 100,
				StopLoss:        50,
				TakeProfit:      200,
			},
			accountEquity:   100,
			btcEthLeverage:  10,
			altcoinLeverage: 5,
			wantLeverage:    0,
			wantError:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Use default position value ratios for testing (10x for BTC/ETH, 1.5x for altcoins)
			err := validateDecision(&tt.decision, tt.accountEquity, tt.btcEthLeverage, tt.altcoinLeverage, 10.0, 1.5, gatesOff())

			// Check error status
			if (err != nil) != tt.wantError {
				t.Errorf("validateDecision() error = %v, wantError %v", err, tt.wantError)
				return
			}

			// If shouldn't error, check if leverage was correctly corrected
			if !tt.wantError && tt.decision.Leverage != tt.wantLeverage {
				t.Errorf("Leverage not corrected: got %d, want %d", tt.decision.Leverage, tt.wantLeverage)
			}
		})
	}
}

func TestXyzAllowsFullTenXNotional(t *testing.T) {
	decision := Decision{
		Symbol:          "xyz:SP500",
		Action:          "open_long",
		Leverage:        10,
		PositionSizeUSD: 306.8,
		StopLoss:        95,
		TakeProfit:      120,
	}

	if err := validateDecision(&decision, 30.68, 10, 10, 10.0, 10.0, gatesOff()); err != nil {
		t.Fatalf("xyz TradeFi full 10x notional should pass validation: %v", err)
	}
}

func TestSignalManagedDecisionAllowsZeroTakeProfitWithProtectiveStop(t *testing.T) {
	decision := Decision{
		Symbol:          "BTC",
		Action:          "open_long",
		Leverage:        10,
		PositionSizeUSD: 300,
		StopLoss:        95000,
		TakeProfit:      0,
	}

	if err := validateDecisionForMode(&decision, 30, 10, 10, 10.0, 10.0, true, gatesOff()); err != nil {
		t.Fatalf("signal-managed open with a protective stop should pass validation: %v", err)
	}
}

func TestSignalManagedDecisionStillRequiresProtectiveStop(t *testing.T) {
	decision := Decision{
		Symbol:          "BTC",
		Action:          "open_long",
		Leverage:        10,
		PositionSizeUSD: 300,
		StopLoss:        0,
		TakeProfit:      0,
	}

	if err := validateDecisionForMode(&decision, 30, 10, 10, 10.0, 10.0, true, gatesOff()); err == nil {
		t.Fatal("signal-managed open without a protective stop should fail validation")
	}
}

func TestFixedExitDecisionStillRequiresTakeProfit(t *testing.T) {
	decision := Decision{
		Symbol:          "BTCUSDT",
		Action:          "open_long",
		Leverage:        10,
		PositionSizeUSD: 300,
		StopLoss:        95000,
		TakeProfit:      0,
	}

	if err := validateDecision(&decision, 30, 10, 10, 10.0, 10.0, gatesOff()); err == nil {
		t.Fatal("ordinary fixed-exit strategy should still reject zero take profit")
	}
}

// TestRiskRewardGateUsesRealPrice pins the P32/#1 fix: the RR gate must
// be computed from the symbol's ACTUAL current market price, not a
// fabricated entry at SL ± 0.2·(TP−SL) (which made the ratio identically
// 4.0 — gates ≤4 never rejected, gates in (4,10] rejected everything).
func TestRiskRewardGateUsesRealPrice(t *testing.T) {
	// Long at price 100, SL 90, TP 115: risk 10, reward 15 → RR 1.5.
	long := Decision{
		Symbol:          "SOLUSDT",
		Action:          "open_long",
		Leverage:        5,
		PositionSizeUSD: 100,
		StopLoss:        90,
		TakeProfit:      115,
	}
	gates := func(rr float64, p priceLookup) decisionGateParams {
		return decisionGateParams{minRiskRewardRatio: rr, priceOf: p}
	}

	d := long
	if err := validateDecision(&d, 1000, 10, 10, 10.0, 10.0, gates(3.0, fixedPrice(100))); err == nil {
		t.Fatal("RR gate 3.0 should reject a 1.5 RR long at the real price")
	}
	d = long
	if err := validateDecision(&d, 1000, 10, 10, 10.0, 10.0, gates(1.5, fixedPrice(100))); err != nil {
		t.Fatalf("RR gate 1.5 should accept a 1.5 RR long: %v", err)
	}
	d = long
	if err := validateDecision(&d, 1000, 10, 10, 10.0, 10.0, gates(0, nil)); err != nil {
		t.Fatalf("RR gate 0 (explicitly off) should accept without any price: %v", err)
	}

	// A gate of 5 must NOT reject everything (the old fabricated ratio
	// was identically 4.0, so any gate >4 blocked all opens). Long at
	// price 100, SL 99, TP 106: risk 1, reward 6 → RR 6.0 ≥ 5.
	steep := Decision{
		Symbol:          "SOLUSDT",
		Action:          "open_long",
		Leverage:        5,
		PositionSizeUSD: 100,
		StopLoss:        99,
		TakeProfit:      106,
	}
	d = steep
	if err := validateDecision(&d, 1000, 10, 10, 10.0, 10.0, gates(5.0, fixedPrice(100))); err != nil {
		t.Fatalf("RR gate 5.0 should accept a 6.0 RR long at the real price: %v", err)
	}

	// Short mirrored: price 100, SL 110, TP 85 → risk 10, reward 15 → 1.5.
	short := Decision{
		Symbol:          "SOLUSDT",
		Action:          "open_short",
		Leverage:        5,
		PositionSizeUSD: 100,
		StopLoss:        110,
		TakeProfit:      85,
	}
	d = short
	if err := validateDecision(&d, 1000, 10, 10, 10.0, 10.0, gates(3.0, fixedPrice(100))); err == nil {
		t.Fatal("RR gate 3.0 should reject a 1.5 RR short at the real price")
	}
	d = short
	if err := validateDecision(&d, 1000, 10, 10, 10.0, 10.0, gates(1.5, fixedPrice(100))); err != nil {
		t.Fatalf("RR gate 1.5 should accept a 1.5 RR short: %v", err)
	}

	// Price outside the SL/TP bracket is rejected: long with the market
	// already below the stop.
	d = long
	if err := validateDecision(&d, 1000, 10, 10, 10.0, 10.0, gates(1.0, fixedPrice(85))); err == nil {
		t.Fatal("long with current price below the stop loss should be rejected")
	}

	// Fail-closed: gate on but no trustworthy price → reject, never
	// fabricate.
	noPrice := func(string) (float64, bool) { return 0, false }
	d = long
	err := validateDecision(&d, 1000, 10, 10, 10.0, 10.0, gates(2.0, noPrice))
	if err == nil || !strings.Contains(err.Error(), "fail-closed") {
		t.Fatalf("missing price with the gate on should fail closed, got: %v", err)
	}
	d = long
	if err := validateDecision(&d, 1000, 10, 10, 10.0, 10.0, gates(2.0, nil)); err == nil {
		t.Fatal("nil price lookup with the gate on should fail closed")
	}
}

// TestMinPositionSizeFollowsConfig pins P32/#29: the configured
// min_position_size is the floor for all opens; the hard-coded 12/60
// constants are gone.
func TestMinPositionSizeFollowsConfig(t *testing.T) {
	mk := func(symbol string, size float64) Decision {
		return Decision{
			Symbol:          symbol,
			Action:          "open_long",
			Leverage:        5,
			PositionSizeUSD: size,
			StopLoss:        90,
			TakeProfit:      115,
		}
	}

	// Configured floor 100: a 50 USDT open is rejected even for BTC.
	d := mk("BTCUSDT", 50)
	g := decisionGateParams{minPositionSize: 100}
	if err := validateDecision(&d, 10000, 10, 10, 10.0, 10.0, g); err == nil {
		t.Fatal("configured min_position_size 100 should reject a 50 USDT BTC open")
	}

	// Configured floor 10: a 50 USDT BTC open passes — the old
	// hard-coded BTC floor of 60 would have rejected it.
	d = mk("BTCUSDT", 50)
	g = decisionGateParams{minPositionSize: 10}
	if err := validateDecision(&d, 10000, 10, 10, 10.0, 10.0, g); err != nil {
		t.Fatalf("configured min_position_size 10 should accept a 50 USDT BTC open: %v", err)
	}

	// Configured floor 100: a 50 USDT altcoin open is rejected — the
	// configured value, not the old general floor of 12, governs.
	d = mk("SOLUSDT", 50)
	g = decisionGateParams{minPositionSize: 100}
	if err := validateDecision(&d, 10000, 10, 10, 10.0, 10.0, g); err == nil {
		t.Fatal("configured min_position_size 100 should reject a 50 USDT altcoin open")
	}
}

// TestParseDropsInvalidDecisionKeepsValidClose pins P32/#10: validation
// is per-decision — one invalid open must not cancel a valid close in
// the same batch.
func TestParseDropsInvalidDecisionKeepsValidClose(t *testing.T) {
	resp := `<decision>[{"symbol":"SOLUSDT","action":"open_long","leverage":0,"position_size_usd":100,"stop_loss":90,"take_profit":115,"reasoning":"bad leverage"},{"symbol":"SOLUSDT","action":"close_long","reasoning":"exit"}]</decision>`
	fd, err := parseFullDecisionResponse(resp, 1000, 10, 10, 10.0, 10.0, gatesOff())
	if err != nil {
		t.Fatalf("per-decision validation should not error the batch: %v", err)
	}
	if len(fd.Decisions) != 1 || fd.Decisions[0].Action != "close_long" {
		t.Fatalf("expected only the valid close to survive, got %+v", fd.Decisions)
	}
}

// TestMalformedModelOutputIsAnError pins P32/#51: a missing/malformed
// decisions array surfaces as an error (failed cycle), never a silent
// successful wait.
func TestMalformedModelOutputIsAnError(t *testing.T) {
	for _, resp := range []string{
		"I cannot help with that.",
		`{"action":"wait","reasoning":"bare object, not an array"}`,
		`[{"symbol":"SOLUSDT","action":"open_long","leverage":5,`, // truncated
		"",
	} {
		if _, err := extractDecisions(resp); err == nil {
			t.Fatalf("malformed output %q should be an error, not a silent wait", resp)
		}
		if _, err := parseFullDecisionResponse(resp, 1000, 10, 10, 10.0, 10.0, gatesOff()); err == nil {
			t.Fatalf("parse of malformed output %q should fail the cycle", resp)
		}
	}

	// A well-formed explicit wait still parses fine.
	fd, err := parseFullDecisionResponse(`[{"symbol":"ALL","action":"wait","reasoning":"no setup"}]`, 1000, 10, 10, 10.0, 10.0, gatesOff())
	if err != nil {
		t.Fatalf("explicit wait array should parse: %v", err)
	}
	if len(fd.Decisions) != 1 || fd.Decisions[0].Action != "wait" {
		t.Fatalf("expected the explicit wait decision, got %+v", fd.Decisions)
	}
}

// contains checks if string contains substring (helper function)
func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(substr) == 0 ||
		(len(s) > 0 && len(substr) > 0 && stringContains(s, substr)))
}

func stringContains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
