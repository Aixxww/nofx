package trader

import (
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"nofx/kernel"
	"nofx/store"
)

func TestDrawdownCloseArmsOnPriceBasisOnly(t *testing.T) {
	cases := []struct {
		name         string
		pricePnLPct  float64
		drawdownPct  float64
		shouldClose  bool
	}{
		// +0.5% price move (what +5% margin at 10x used to arm on) must NOT
		// arm the monitor, no matter how large the relative drawdown is.
		{"tiny price gain big drawdown", 0.5, 60.0, false},
		// Armed only from a real +5% price move, and still needs the 40% giveback.
		{"real gain small drawdown", 6.0, 20.0, false},
		{"real gain big drawdown", 6.0, 45.0, true},
		{"at threshold not armed", 5.0, 45.0, false},
		{"loss never triggers", -3.0, 80.0, false},
	}
	for _, c := range cases {
		if got := shouldDrawdownClose(c.pricePnLPct, c.drawdownPct); got != c.shouldClose {
			t.Fatalf("%s: shouldDrawdownClose(%.1f, %.1f) = %v, want %v",
				c.name, c.pricePnLPct, c.drawdownPct, got, c.shouldClose)
		}
	}
}

// P1-T9 / MF-19: RiskControl.MaxMarginUsage is CODE ENFORCED. Each new open
// may only consume equity×MaxMarginUsage minus the margin already occupied
// by earlier slots; >= 1.0 or <= 0 is a strict no-op. isBTCETH uses the
// exact-base classifier, and the default altcoin ratio is 1.0.
func TestMaxMarginUsageEnforcedAcrossMultiSlotOpens(t *testing.T) {
	// No-op values never change the usable balance.
	for _, mmu := range []float64{0, -0.2, 1.0, 1.5} {
		if got, capped := marginUsageCappedBalance(mmu, 1000, 700, 300); got != 700 || capped {
			t.Fatalf("mmu=%v must be a no-op: got %.2f capped=%v", mmu, got, capped)
		}
	}

	// Multi-slot sequence at equity 1000, max_margin_usage 60%.
	const equity, mmu = 1000.0, 0.6
	var positions []map[string]interface{}
	avail := 1000.0
	slotMargins := []float64{}
	for slot := 0; slot < 4; slot++ {
		usable, _ := marginUsageCappedBalance(mmu, equity, avail, sumPositionsMarginUsed(positions))
		// Each slot wants 250 margin; it gets at most what the cap leaves.
		take := math.Min(250, usable)
		slotMargins = append(slotMargins, take)
		if take <= 0 {
			continue
		}
		positions = append(positions, map[string]interface{}{
			"symbol": fmt.Sprintf("ALT%dUSDT", slot), "positionAmt": take * 5 / 100, "markPrice": 100.0,
			"leverage": 5.0, "initialMargin": take,
		})
		avail -= take
	}
	want := []float64{250, 250, 100, 0}
	for i := range want {
		if math.Abs(slotMargins[i]-want[i]) > 1e-9 {
			t.Fatalf("slot %d margin = %.2f, want %.2f (all slots %v)", i, slotMargins[i], want[i], slotMargins)
		}
	}
	if total := sumPositionsMarginUsed(positions); total > equity*mmu+1e-9 {
		t.Fatalf("total margin %.2f exceeds max_margin_usage cap %.2f", total, equity*mmu)
	}

	// Occupied margin = max(positions' margin, equity - available): an
	// exchange-reported shortfall (e.g. resting-order margin) still counts.
	if got, capped := marginUsageCappedBalance(0.5, 1000, 600, 100); got != 100 || !capped {
		t.Fatalf("equity-available occupancy: got %.2f capped=%v, want 100 true", got, capped)
	}
	// Notional/leverage fallback when initialMargin is absent: 10×100/5 = 200.
	noIM := []map[string]interface{}{{"positionAmt": -10.0, "markPrice": 100.0, "leverage": 5.0}}
	if got := sumPositionsMarginUsed(noIM); math.Abs(got-200) > 1e-9 {
		t.Fatalf("notional/leverage margin = %.2f, want 200", got)
	}
	// The cap never exceeds 98% of available balance.
	if got, _ := marginUsageCappedBalance(0.9, 1000, 1000, 0); math.Abs(got-900) > 1e-9 {
		t.Fatalf("cap 900 below 980: got %.2f", got)
	}
	if got, capped := marginUsageCappedBalance(0.99, 1000, 1000, 0); math.Abs(got-980) > 1e-9 || capped {
		t.Fatalf("98%% available binds before a 99%% cap: got %.2f capped=%v", got, capped)
	}

	// Trader wrapper reads the live strategy config.
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.MaxMarginUsage = 0.5
	at := &AutoTrader{config: AutoTraderConfig{StrategyConfig: &cfg}}
	occupied := []map[string]interface{}{{"positionAmt": 4.0, "markPrice": 100.0, "leverage": 1.0, "initialMargin": 400.0}}
	if got := at.applyMaxMarginUsage("SOLUSDT", 1000, 600, occupied); math.Abs(got-100) > 1e-9 {
		t.Fatalf("applyMaxMarginUsage = %.2f, want 100", got)
	}
	cfg.RiskControl.MaxMarginUsage = 1.0
	if got := at.applyMaxMarginUsage("SOLUSDT", 1000, 600, occupied); got != 600 {
		t.Fatalf("max_margin_usage 1.0 must be a no-op: got %.2f", got)
	}

	// isBTCETH: exact base only; prefix look-alikes are altcoins.
	for sym, want := range map[string]bool{
		"BTCUSDT": true, "ETHUSDT": true, "btc-usdt": true, "ETH-USDT-SWAP": true,
		"ETHFIUSDT": false, "BTCDOMUSDT": false, "ETHWUSDT": false, "SOLUSDT": false,
	} {
		if got := isBTCETH(sym); got != want {
			t.Fatalf("isBTCETH(%q) = %v, want %v", sym, got, want)
		}
	}

	// Default altcoin per-position cap matches the struct contract (1.0).
	if d := store.GetDefaultStrategyConfig("en"); d.RiskControl.AltcoinMaxPositionValueRatio != 1.0 {
		t.Fatalf("default AltcoinMaxPositionValueRatio = %v, want 1.0", d.RiskControl.AltcoinMaxPositionValueRatio)
	}
}

// End-to-end: the P47 maker open sizes against the MaxMarginUsage-capped
// margin when another slot already occupies most of the allowance.
func TestMaxMarginUsageCapsP47MakerOpenSize(t *testing.T) {
	run := func(mmu float64) (notional float64, lev int) {
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		ex := newP47MockExchange()
		ex.postOnlyRejectErr = errors.New("post-only would cross (test)")
		ex.balance = map[string]interface{}{"totalEquity": 1000.0, "totalWalletBalance": 1000.0, "availableBalance": 600.0}
		ex.positions = []map[string]interface{}{{
			"symbol": "BTCUSDT", "side": "long", "positionAmt": 0.01, "markPrice": 40000.0,
			"entryPrice": 40000.0, "leverage": 1.0, "initialMargin": 400.0, "unRealizedProfit": 0.0,
		}}
		cfg := store.GetDefaultStrategyConfig("en")
		cfg.CoinSource.P47H1Enabled = true
		cfg.RiskControl.P47ExitMode = true
		cfg.RiskControl.P47MakerEntry = true
		cfg.RiskControl.P47MakerTimeoutMinutes = 10
		cfg.RiskControl.MaxMarginUsage = mmu
		at := newP47TestAutoTrader(t, nil, ex, cfg, &now)
		dec := kernel.Decision{Symbol: "SOLUSDT", Action: "open_long", Leverage: 5, PositionSizeUSD: 1000,
			StopLoss: 94, Confidence: 85, DecisionRefPrice: 100, DecisionATR14: 3, DecisionStopDist: 6}
		_ = at.executeDecisionWithRecord(&dec, &store.DecisionAction{})
		if len(ex.postOnlyQtys) != 1 {
			t.Fatalf("mmu=%v: expected 1 post-only submission, got %d", mmu, len(ex.postOnlyQtys))
		}
		return ex.postOnlyQtys[0] * ex.postOnlyPrices[0], ex.postOnlyLeverages[0]
	}

	capped, lev := run(0.5) // allowance 500 - 400 occupied = 100 margin
	if margin := capped / float64(lev); margin > 100+1e-6 || margin <= 0 {
		t.Fatalf("max_margin_usage 50%%: new slot margin %.4f must be in (0, 100]", margin)
	}
	uncapped, _ := run(1.0)
	if math.Abs(uncapped-1000) > 1e-6 {
		t.Fatalf("max_margin_usage 1.0 (no-op): notional %.4f, want 1000", uncapped)
	}
}

// K-1 (FULLCHAIN-AUDIT-0102 §2.5): trader notional cap soft-clip & min-size
// rejection unified with kernel validateDecisionForMode. Existing config ratio
// (e.g. live 3.0x) is preserved unchanged.
func TestK1TraderNotionalSoftClipAndMinSizeFloor(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.AltcoinMaxPositionValueRatio = 3.0
	cfg.RiskControl.BTCETHMaxPositionValueRatio = 5.0
	cfg.RiskControl.MinPositionSize = 12.0
	at := &AutoTrader{config: AutoTraderConfig{StrategyConfig: &cfg}}

	// 1. Oversize altcoin position at live ratio 3.0 clips to 3.0x equity (not rejected).
	adjusted, capped, err := at.enforcePositionValueCap(1200.0, 274.0, "PENGUUSDT")
	if err != nil {
		t.Fatalf("oversize altcoin at ratio 3.0 must soft-clip, got err: %v", err)
	}
	if !capped || math.Abs(adjusted-822.0) > 1e-6 {
		t.Fatalf("enforcePositionValueCap(1200, 274, PENGUUSDT) = (%.2f, %v), want (822.00, true)", adjusted, capped)
	}

	// 2. Within-cap position is untouched.
	adjustedWithin, cappedWithin, err := at.enforcePositionValueCap(500.0, 274.0, "PENGUUSDT")
	if err != nil || cappedWithin || adjustedWithin != 500.0 {
		t.Fatalf("within-cap position mutated: got (%.2f, %v, %v), want (500.00, false, nil)", adjustedWithin, cappedWithin, err)
	}

	// 3. Clipped below min_position_size (3.5 * 3.0 = 10.5 < 12.0) is rejected.
	clippedLow, wasCapped, err := at.enforcePositionValueCap(25.0, 3.5, "SOLUSDT")
	if !wasCapped || math.Abs(clippedLow-10.5) > 1e-6 {
		t.Fatalf("expected clip to 10.50 before min-size rejection, got (%.2f, %v)", clippedLow, wasCapped)
	}
	if err == nil {
		t.Fatal("expected clipped size 10.50 < min_position_size 12.00 to be rejected")
	}

	// 4. Fallback when MinPositionSize == 0 uses store.MinPositionSize (10.0), matching kernel.
	cfgZeroMin := cfg
	cfgZeroMin.RiskControl.MinPositionSize = 0
	atZeroMin := &AutoTrader{config: AutoTraderConfig{StrategyConfig: &cfgZeroMin}}
	if _, _, err := atZeroMin.enforcePositionValueCap(25.0, 3.0, "SOLUSDT"); err == nil {
		t.Fatal("expected 3.0 * 3.0 = 9.0 < store.MinPositionSize (10.0) to be rejected")
	}
	if _, _, err := atZeroMin.enforcePositionValueCap(25.0, 3.5, "SOLUSDT"); err != nil {
		t.Fatalf("expected 3.5 * 3.0 = 10.5 >= store.MinPositionSize (10.0) to pass when MinPositionSize=0, got %v", err)
	}
}
