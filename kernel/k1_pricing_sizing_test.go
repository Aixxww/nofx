package kernel

import (
	"math"
	"strings"
	"testing"
)

// K-1 (FULLCHAIN-AUDIT-0102 §2.5):
//  1. Guard pricing denominator unification: when structuralDist > stopDist
//     (model stop inside 15m swing), push d.StopLoss outward (never inward) to
//     the structural swing level so sizing riskDist, exchange SL, R:R, and
//     protector 1R share the exact same denominator, recording the adjustment
//     in d.PricingNotes.
//  2. Short minimum stop floor: reject open_short when stopPct < 0.80% (no
//     5% wide-stop cap).
//  3. Notional cap soft-clip: PositionSizeUSD > maxPositionValue clips to
//     maxPositionValue using the existing configured ratio (e.g. live 3.0x);
//     reject only when clipped < minPositionSize.

func TestK1GuardPricingPushesStopOutwardAndUnifiesRiskDenominator(t *testing.T) {
	t.Run("long inside-swing stop pushed outward so risk equals riskDist", func(t *testing.T) {
		const entry = 100.0
		const swingLow = 95.0 // structuralDist = 5.0
		gates := decisionGateParams{
			minPositionSize:    12,
			minRiskRewardRatio: 1.8,
			maxRiskPerTradePct: 2.5,
			minStopATRMultiple: 1.2, // 1.2 * 2.0 = 2.4 <= structuralDist 5.0
			guardPricingMode:   true,
			priceOf:            fixedPrice(entry),
			checksOf: func(string) *primaryChecks {
				return &primaryChecks{
					Timeframe: "15m",
					ATR14:     2.0,
					EMA20:     99.0,
					SwingLow:  swingLow,
					SwingHigh: 108.0,
					OK:        true,
				}
			},
		}

		// Model places stop at 97.5 (2.5% inside 5.0% swing low) with Leverage=20
		// (20x would not clamp at 2.5%, maxSafe=18 -> clamps to 12x once pushed to 5.0%).
		d := Decision{
			Symbol:          "MAGICUSDT",
			Action:          "open_long",
			Leverage:        20,
			PositionSizeUSD: 900,
			StopLoss:        97.5,
			TakeProfit:      107.5, // reward=7.5, unified R:R = 7.5/5.0 = 1.50 >= 1.2 hard floor
			Confidence:      80,
		}
		if err := validateDecision(&d, 1000, 20, 20, 5.0, 3.0, gates); err != nil {
			t.Fatalf("expected guard-pricing admission after outward stop push, got err: %v", err)
		}
		if d.StopLoss != swingLow {
			t.Fatalf("StopLoss = %.4f, want outward push to structural swing low %.4f", d.StopLoss, swingLow)
		}
		risk := entry - d.StopLoss
		riskDist := entry - swingLow
		if math.Abs(risk-riskDist) > 1e-12 {
			t.Fatalf("denominator split: post-validation risk %.6f != sizing riskDist %.6f", risk, riskDist)
		}
		wantSize := 1000 * 0.025 / (riskDist/entry + riskFeeSlipBuffer)
		if math.Abs(d.PositionSizeUSD-wantSize) > 1e-4 {
			t.Fatalf("PositionSizeUSD = %.4f, want %.4f (sized on unified riskDist %.4f)", d.PositionSizeUSD, wantSize, riskDist)
		}
		// 5.0% stop + 3.0% cushion => maxSafeLev = floor(1 / 0.08) = 12x.
		if d.Leverage != 12 {
			t.Fatalf("Leverage = %dx, want 12x liquidation clamp on pushed-out 5.0%% stop", d.Leverage)
		}
		notes := strings.Join(d.PricingNotes, " | ")
		if !strings.Contains(notes, "stop_loss pushed outward 97.5000 -> 95.0000") {
			t.Fatalf("expected PricingNotes to record outward stop adjustment, got %q", notes)
		}

		// A TP that only cleared 1.2x on the inner model stop (e.g. TP 104.8:
		// 4.8/2.5 = 1.92 on inner stop, but 4.8/5.0 = 0.96 < 1.2 on unified stop)
		// must be rejected against the unified denominator.
		badRR := d
		badRR.StopLoss = 97.5
		badRR.TakeProfit = 104.8
		badRR.PricingNotes = nil
		if err := validateDecision(&badRR, 1000, 20, 20, 5.0, 3.0, gates); err == nil || !strings.Contains(err.Error(), "hard floor") {
			t.Fatalf("expected sub-1.2 unified R:R after outward stop push to fail hard floor, got %v", err)
		}
	})

	t.Run("short inside-swing stop pushed outward so risk equals riskDist", func(t *testing.T) {
		const entry = 100.0
		const swingHigh = 104.0 // structuralDist = 4.0
		gates := decisionGateParams{
			minPositionSize:    12,
			minRiskRewardRatio: 1.8,
			maxRiskPerTradePct: 2.5,
			minStopATRMultiple: 1.2, // 1.2 * 1.5 = 1.8 <= structuralDist 4.0
			guardPricingMode:   true,
			priceOf:            fixedPrice(entry),
			checksOf: func(string) *primaryChecks {
				return &primaryChecks{
					Timeframe: "15m",
					ATR14:     1.5,
					EMA20:     101.0,
					SwingLow:  95.0,
					SwingHigh: swingHigh,
					OK:        true,
				}
			},
		}

		d := Decision{
			Symbol:          "ZECUSDT",
			Action:          "open_short",
			Leverage:        10,
			PositionSizeUSD: 900,
			StopLoss:        101.2, // 1.2% (>= 0.80% floor, inside 4.0% swingHigh)
			TakeProfit:      94.0,  // reward=6.0, unified R:R = 6.0/4.0 = 1.50
			Confidence:      82,
		}
		if err := validateDecision(&d, 1000, 20, 20, 5.0, 3.0, gates); err != nil {
			t.Fatalf("expected short guard-pricing admission, got err: %v", err)
		}
		if d.StopLoss != swingHigh {
			t.Fatalf("StopLoss = %.4f, want outward push to structural swing high %.4f", d.StopLoss, swingHigh)
		}
		risk := d.StopLoss - entry
		riskDist := swingHigh - entry
		if math.Abs(risk-riskDist) > 1e-12 {
			t.Fatalf("short denominator split: risk %.6f != riskDist %.6f", risk, riskDist)
		}
		wantSize := 1000 * 0.025 / (riskDist/entry + riskFeeSlipBuffer)
		if math.Abs(d.PositionSizeUSD-wantSize) > 1e-4 {
			t.Fatalf("PositionSizeUSD = %.4f, want %.4f", d.PositionSizeUSD, wantSize)
		}
		if !strings.Contains(strings.Join(d.PricingNotes, " | "), "stop_loss pushed outward 101.2000 -> 104.0000") {
			t.Fatalf("expected PricingNotes to record short outward stop push, got %v", d.PricingNotes)
		}
	})

	t.Run("stop already outside 15m swing is never moved inward", func(t *testing.T) {
		const entry = 100.0
		gates := decisionGateParams{
			minPositionSize:    12,
			minRiskRewardRatio: 1.8,
			maxRiskPerTradePct: 2.5,
			minStopATRMultiple: 1.2,
			guardPricingMode:   true,
			priceOf:            fixedPrice(entry),
			checksOf: func(string) *primaryChecks {
				return &primaryChecks{
					Timeframe: "15m",
					ATR14:     1.5,
					EMA20:     99.5,
					SwingLow:  97.0,  // structuralDist = 3.0
					SwingHigh: 103.0, // structuralDist = 3.0
					OK:        true,
				}
			},
		}

		// Long stop 95.0 (dist 5.0 > structuralDist 3.0) must NOT move inward to 97.0.
		longDec := Decision{
			Symbol: "SOLUSDT", Action: "open_long", Leverage: 5,
			PositionSizeUSD: 800, StopLoss: 95.0, TakeProfit: 110.0, Confidence: 85,
		}
		if err := validateDecision(&longDec, 1000, 20, 20, 5.0, 3.0, gates); err != nil {
			t.Fatalf("outer long stop: err = %v", err)
		}
		if longDec.StopLoss != 95.0 {
			t.Fatalf("long StopLoss moved inward to %.4f, want unchanged 95.0000", longDec.StopLoss)
		}
		if strings.Contains(strings.Join(longDec.PricingNotes, "|"), "pushed outward") {
			t.Fatalf("unexpected stop push note when stop was already outside swing: %v", longDec.PricingNotes)
		}

		// Short stop 105.0 (dist 5.0 > structuralDist 3.0) must NOT move inward to 103.0.
		shortDec := Decision{
			Symbol: "SOLUSDT", Action: "open_short", Leverage: 5,
			PositionSizeUSD: 800, StopLoss: 105.0, TakeProfit: 90.0, Confidence: 85,
		}
		if err := validateDecision(&shortDec, 1000, 20, 20, 5.0, 3.0, gates); err != nil {
			t.Fatalf("outer short stop: err = %v", err)
		}
		if shortDec.StopLoss != 105.0 {
			t.Fatalf("short StopLoss moved inward to %.4f, want unchanged 105.0000", shortDec.StopLoss)
		}
	})
}

func TestK1ShortMinimumStopFloor(t *testing.T) {
	makeShortGates := func(swingHigh, atr float64, guardPricing bool) decisionGateParams {
		return decisionGateParams{
			minPositionSize:    12,
			minRiskRewardRatio: 1.8,
			maxRiskPerTradePct: 2.5,
			minStopATRMultiple: 1.2,
			guardPricingMode:   guardPricing,
			// ai500FunnelV2 off: P-1 post-LLM gate fail-closes without market
			// data; this test isolates the K-1 pricing floor.
			priceOf:            fixedPrice(100.0),
			checksOf: func(string) *primaryChecks {
				return &primaryChecks{
					Timeframe:    "15m",
					ATR14:        atr,
					EMA20:        100.3,
					SwingLow:     98.0,
					SwingHigh:    swingHigh,
					OK:           true,
					FundingRate:  0.0001,
					FundingKnown: true,
				}
			},
		}
	}

	// 1. Short stop 0.5% (100.5 vs 100.0) MUST be blocked (both with tight
	//    microstructure swing 100.4 and with wider swing 105.0, as well as bare price gate).
	for _, tc := range []struct {
		name  string
		gates decisionGateParams
	}{
		{"guard_pricing tight swing 0.4%", makeShortGates(100.4, 0.4, true)},
		{"guard_pricing wide swing 5.0%", makeShortGates(105.0, 1.5, true)},
		{"bare price lookup without P42 guards", decisionGateParams{minPositionSize: 12, priceOf: fixedPrice(100.0)}},
	} {
		t.Run("0.5% short blocked: "+tc.name, func(t *testing.T) {
			d := Decision{
				Symbol: "FFUSDT", Action: "open_short", Leverage: 10,
				PositionSizeUSD: 200, StopLoss: 100.5, TakeProfit: 90.0, Confidence: 82,
			}
			err := validateDecision(&d, 1000, 20, 20, 5.0, 3.0, tc.gates)
			if err == nil || !strings.Contains(err.Error(), "minimum short stop floor") {
				t.Fatalf("expected 0.5%% short stop to be blocked by 0.80%% floor, got err=%v", err)
			}
		})
	}

	// 2. Exact 0.80% boundary (100.8 vs 100.0 — float64 0.7999999999999972) and 0.90% (100.9) MUST pass.
	for _, sl := range []float64{100.8, 100.9} {
		d := Decision{
			Symbol: "WLDUSDT", Action: "open_short", Leverage: 10,
			PositionSizeUSD: 200, StopLoss: sl, TakeProfit: 98.0, Confidence: 82,
		}
		if err := validateDecision(&d, 1000, 20, 20, 5.0, 3.0, makeShortGates(100.75, 0.5, true)); err != nil {
			t.Fatalf("expected %.2f%% short stop (SL=%.2f) to pass 0.80%% floor, got err: %v", (sl-100.0), sl, err)
		}
	}

	// 3. No 5% wide-stop cap: wide short stops (6%, 9%, 12%) MUST pass.
	for _, sl := range []float64{106.0, 109.0, 112.0} {
		d := Decision{
			Symbol: "FIGHTUSDT", Action: "open_short", Leverage: 5,
			PositionSizeUSD: 150, StopLoss: sl, TakeProfit: 75.0, Confidence: 82,
		}
		if err := validateDecision(&d, 1000, 20, 20, 5.0, 3.0, makeShortGates(105.0, 2.0, true)); err != nil {
			t.Fatalf("wide short stop %.1f%% must NOT be capped/rejected, got err: %v", sl-100.0, err)
		}
	}
}

func TestK1NotionalCapSoftClipAndMinSizeFloor(t *testing.T) {
	t.Run("oversize altcoin clipped not rejected at live ratio 3.0", func(t *testing.T) {
		// Live WIN scale: equity = 274 USDT, altcoin_max_position_value_ratio = 3.0
		// => maxPositionValue = 822.0 USDT. Proposal of 1200 USDT clips to 822.0 USDT.
		const equity = 274.0
		const altRatio = 3.0
		gates := decisionGateParams{
			minPositionSize:    12,
			minRiskRewardRatio: 1.8,
			guardPricingMode:   true,
			priceOf:            fixedPrice(100.0),
			checksOf: func(string) *primaryChecks {
				return &primaryChecks{
					Timeframe: "15m", ATR14: 0.6, EMA20: 100.2,
					SwingLow: 98.0, SwingHigh: 100.85, OK: true,
				}
			},
		}
		d := Decision{
			Symbol:          "PENGUUSDT",
			Action:          "open_short",
			Leverage:        10,
			PositionSizeUSD: 1200,
			StopLoss:        100.9, // 0.90% passes short floor
			TakeProfit:      98.2,  // R:R = 1.8 / 0.9 = 2.0
			Confidence:      82,
		}
		if err := validateDecision(&d, equity, 20, 20, 5.0, altRatio, gates); err != nil {
			t.Fatalf("oversize open at ratio 3.0 must soft-clip rather than reject, got err: %v", err)
		}
		wantCap := equity * altRatio // 822.0
		if math.Abs(d.PositionSizeUSD-wantCap) > 1e-6 {
			t.Fatalf("clipped PositionSizeUSD = %.4f, want %.4f (3.0x equity)", d.PositionSizeUSD, wantCap)
		}
		if !strings.Contains(strings.Join(d.PricingNotes, "|"), "clipped to 3.0x equity cap 822.00 USDT") {
			t.Fatalf("expected notional soft-clip PricingNotes entry, got %v", d.PricingNotes)
		}
	})

	t.Run("clipped below min_position_size is rejected", func(t *testing.T) {
		// Equity = 3.5 USDT, ratio = 3.0 => maxPositionValue = 10.5 USDT < minPositionSize (12 USDT).
		// Proposal of 25 USDT passes initial >= 12 check, clips to 10.5, and must be rejected!
		d := Decision{
			Symbol:          "SOLUSDT",
			Action:          "open_long",
			Leverage:        5,
			PositionSizeUSD: 25,
			StopLoss:        95,
			TakeProfit:      110,
			Confidence:      85,
		}
		err := validateDecision(&d, 3.5, 20, 20, 5.0, 3.0, decisionGateParams{
			minPositionSize: 12,
			priceOf:         fixedPrice(100.0),
		})
		if err == nil || !strings.Contains(err.Error(), "below minimum position size 12.00 USDT") {
			t.Fatalf("expected clipped notional 10.5 < min 12.0 to be rejected, got err=%v (size=%.2f)", err, d.PositionSizeUSD)
		}
	})
}
