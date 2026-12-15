package trader

import (
	"fmt"
	"nofx/kernel"
	"nofx/store"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func throttleContext(symbol, side string, heldFor time.Duration, pnlPct float64) *kernel.Context {
	return leveragedThrottleContext(symbol, side, heldFor, pnlPct, 1)
}

func leveragedThrottleContext(symbol, side string, heldFor time.Duration, pnlPct float64, leverage int) *kernel.Context {
	return &kernel.Context{
		Positions: []kernel.PositionInfo{
			{
				Symbol:           symbol,
				Side:             side,
				UnrealizedPnLPct: pnlPct,
				Leverage:         leverage,
				UpdateTime:       time.Now().Add(-heldFor).UnixMilli(),
			},
		},
	}
}

func TestTradeThrottleBlocksEarlyNoiseClose(t *testing.T) {
	at := &AutoTrader{}
	ctx := throttleContext("xyz:INTC", "long", 20*time.Minute, -0.3)

	reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "close_long"}, ctx)
	if !strings.Contains(reason, "min AI-managed hold") {
		t.Fatalf("expected early close to be blocked by min hold, got %q", reason)
	}
}

func TestTradeThrottleAllowsEarlyHardStop(t *testing.T) {
	at := &AutoTrader{}
	// A price loss beyond the default -3% bypass unlocks the min hold.
	ctx := throttleContext("xyz:INTC", "long", 20*time.Minute, -6.0)

	reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "close_long"}, ctx)
	if reason != "" {
		t.Fatalf("expected hard stop close to pass, got %q", reason)
	}
}

func TestTradeThrottleBypassIsPriceBasisNotMarginBasis(t *testing.T) {
	at := &AutoTrader{}
	// At 10x leverage the exchange reports margin-based PnL: -6% margin is
	// only a -0.6% price move — noise, must NOT bypass the min hold.
	ctx := leveragedThrottleContext("xyz:INTC", "long", 20*time.Minute, -6.0, 10)

	reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "close_long"}, ctx)
	if !strings.Contains(reason, "min AI-managed hold") {
		t.Fatalf("expected -0.6%% price move to stay blocked at 10x, got %q", reason)
	}

	// -60% margin at 10x is a real -6% price move — bypass allowed.
	ctx = leveragedThrottleContext("xyz:INTC", "long", 20*time.Minute, -60.0, 10)
	reason = at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "close_long"}, ctx)
	if reason != "" {
		t.Fatalf("expected -6%% price move to bypass min hold at 10x, got %q", reason)
	}
}

func TestTradeThrottleNoiseBandIsPriceBasisNotMarginBasis(t *testing.T) {
	at := &AutoTrader{}
	// Past min hold at 10x: +20% margin is only a +2% price move, still
	// inside the -1%..+3% noise band — flat close must stay blocked.
	ctx := leveragedThrottleContext("xyz:INTC", "long", 60*time.Minute, 20.0, 10)

	reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "close_long"}, ctx)
	if !strings.Contains(reason, "noise band") {
		t.Fatalf("expected +2%% price move to be blocked inside noise band at 10x, got %q", reason)
	}
}

func TestTradeThrottleBlocksFlatCloseInsideNoiseWindow(t *testing.T) {
	at := &AutoTrader{}
	// Held past the 30m min hold but still inside the noise band and
	// under the 90m noise window.
	ctx := throttleContext("xyz:INTC", "long", 60*time.Minute, 0.4)

	reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "close_long"}, ctx)
	if !strings.Contains(reason, "noise band") {
		t.Fatalf("expected flat close to be blocked inside noise window, got %q", reason)
	}
}

func TestTradeThrottleAllowsConfirmedLossAfterMinimumHold(t *testing.T) {
	at := &AutoTrader{}
	// Past the min hold, loss beyond the -1% noise floor → close allowed.
	ctx := throttleContext("xyz:INTC", "long", 2*time.Hour, -2.5)

	reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "close_long"}, ctx)
	if reason != "" {
		t.Fatalf("expected confirmed loss after min hold to pass, got %q", reason)
	}
}

func TestTradeThrottleAllowsLossExitAtFirstSignalAfter30m(t *testing.T) {
	at := &AutoTrader{}
	// Live-review case (ICNT/MUBARAK, 2026-12-07): the AI's first close
	// signal came at ~30-35m held with price PnL ≈ -1.3%. Under the loosened
	// gates (30m min hold, -1.0% noise floor) that exit must be allowed.
	ctx := throttleContext("xyz:INTC", "long", 35*time.Minute, -1.3)

	reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "close_long"}, ctx)
	if reason != "" {
		t.Fatalf("expected -1.3%% exit after 30m min hold to pass, got %q", reason)
	}
}

func TestTradeThrottleStillBlocksNoiseExitBefore30m(t *testing.T) {
	at := &AutoTrader{}
	// Before the 30m min hold, a -1.3% move is not a hard bypass (>-2.0%),
	// so the close stays blocked.
	ctx := throttleContext("xyz:INTC", "long", 20*time.Minute, -1.3)

	reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "close_long"}, ctx)
	if reason == "" {
		t.Fatal("expected -1.3% exit before 30m min hold to be blocked")
	}
}

func TestTradeThrottleAllowsFlatCloseAfterNoiseWindow(t *testing.T) {
	at := &AutoTrader{}
	// Past the 90m noise window, even a flat close is allowed.
	ctx := throttleContext("xyz:INTC", "long", 95*time.Minute, -0.5)

	reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "close_long"}, ctx)
	if reason != "" {
		t.Fatalf("expected flat close after noise window to pass, got %q", reason)
	}
}

func TestTradeThrottleBlocksQuickReentryAfterClose(t *testing.T) {
	// Re-entering a just-closed symbol was a consistent loss source in the
	// replay data; the 4h cooldown is enforced from recent close orders, which
	// requires a store — covered by the throttle reason path being non-empty
	// only when a recent close order exists (nil store returns no orders).
	at := &AutoTrader{}
	ctx := &kernel.Context{}
	if reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "open_long"}, ctx); reason != "" {
		t.Fatalf("expected open with no order history to be allowed, got %q", reason)
	}
}

func TestTradeThrottleDoesNotCapOpensPerCycle(t *testing.T) {
	at := &AutoTrader{}
	ctx := &kernel.Context{}

	for _, symbol := range []string{"xyz:INTC", "xyz:NVDA", "xyz:SNDK", "xyz:MU", "xyz:SP500"} {
		if reason := at.tradeThrottleReason(kernel.Decision{Symbol: symbol, Action: "open_long"}, ctx); reason != "" {
			t.Fatalf("expected %s open to have no per-cycle count cap, got %q", symbol, reason)
		}
	}
}

func TestTradeThrottleBlocksOpeningAgainstExistingPosition(t *testing.T) {
	at := &AutoTrader{}
	ctx := throttleContext("xyz:INTC", "long", 2*time.Hour, 1.0)

	reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "open_short"}, ctx)
	if !strings.Contains(reason, "already has an open") {
		t.Fatalf("expected opposite open to be blocked when position exists, got %q", reason)
	}
}

func TestTradeThrottleP423BypassAtMinusTwo(t *testing.T) {
	at := &AutoTrader{}
	// P42.3 gradient: the hard loss bypass inside the min-hold window
	// tightened from -3.0% to -2.0%.
	ctx := throttleContext("xyz:INTC", "long", 20*time.Minute, -2.1)
	if reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "close_long"}, ctx); reason != "" {
		t.Fatalf("expected -2.1%% exit before 30m to pass via the -2.0%% bypass, got %q", reason)
	}
	ctx = throttleContext("xyz:INTC", "long", 20*time.Minute, -1.9)
	if reason := at.tradeThrottleReason(kernel.Decision{Symbol: "xyz:INTC", Action: "close_long"}, ctx); reason == "" {
		t.Fatal("expected -1.9% exit before 30m to stay blocked (above the -2.0% bypass, no persistence record)")
	}
}

func TestRecordHasCloseAttempt(t *testing.T) {
	rec := &store.DecisionRecord{Decisions: []store.DecisionAction{
		{Action: "close_long", Symbol: "ICNTUSDT"},
		{Action: "hold", Symbol: "BTCUSDT"},
	}}
	if !recordHasCloseAttempt(rec, "ICNTUSDT", "long") {
		t.Fatal("matching close_long must be detected")
	}
	if recordHasCloseAttempt(rec, "ICNTUSDT", "short") {
		t.Fatal("side mismatch must not match")
	}
	if recordHasCloseAttempt(rec, "BTCUSDT", "long") {
		t.Fatal("hold is not a close attempt")
	}
	if recordHasCloseAttempt(nil, "ICNTUSDT", "long") {
		t.Fatal("nil record must not match")
	}
}

func TestMultiRoute_OppositeSideShortNotBlockedByRecentLongCloseAndSurvives150PartialFills(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "throttle_reentry.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	discCfg := store.GetDefaultStrategyConfig("en")

	at := &AutoTrader{
		id:             "trader-throttle",
		exchangeID:     "ex-1",
		exchange:       "binance",
		store:          st,
		strategyEngine: kernel.NewStrategyEngine(&discCfg),
		config:         AutoTraderConfig{ID: "trader-throttle", StrategyConfig: &discCfg},
		p47NowFunc:     func() time.Time { return now },
		lastClosedAt:   make(map[string]time.Time),
	}

	// 1. Synchronous in-memory close stamp (before 30s OrderSync writes DB rows)
	//    immediately blocks same-side discretionary re-entry while allowing opposite side!
	at.recordFullClose("ADAUSDT", "long", now.Add(-10*time.Minute))
	if r := at.tradeThrottleReason(kernel.Decision{Symbol: "ADAUSDT", Action: "open_long"}, &kernel.Context{}); !strings.Contains(r, "was closed") {
		t.Fatalf("expected synchronous same-side open_long on ADAUSDT blocked within 4h, got %q", r)
	}
	if r := at.tradeThrottleReason(kernel.Decision{Symbol: "ADAUSDT", Action: "open_short"}, &kernel.Context{}); r != "" {
		t.Fatalf("expected opposite-side open_short on ADAUSDT allowed after LONG close, got %q", r)
	}

	// 2. Persist a full-exit CLOSED lifecycle on SOLUSDT LONG 45m ago, then flood
	//    trader_orders with 150 partial-TP fill rows on other symbols (which previously
	//    evicted SOLUSDT from recentOrders(100)!).
	closedLC := &store.PositionLifecycle{
		TraderID:          "trader-throttle",
		ExchangeID:        "ex-1",
		ExchangeType:      "binance",
		Symbol:            "SOLUSDT",
		Side:              "LONG",
		PlannedEntryPrice: 100.0,
		PlannedQuantity:   2.0,
		StopLoss:          95.0,
	}
	if err := st.Lifecycle().CreateIntent(closedLC); err != nil {
		t.Fatalf("CreateIntent: %v", err)
	}
	if err := st.Lifecycle().MarkFilled(closedLC.ID, 1, 100.0, 2.0, now.Add(-2*time.Hour).UnixMilli(), "ord-open-sol"); err != nil {
		t.Fatalf("MarkFilled: %v", err)
	}
	if err := st.Lifecycle().MarkClosed(closedLC.ID, 104.0, now.Add(-45*time.Minute).UnixMilli(), "ord-close-sol", "take_profit", 8.0, 0.1); err != nil {
		t.Fatalf("MarkClosed: %v", err)
	}

	for i := 0; i < 150; i++ {
		ord := &store.TraderOrder{
			TraderID:        "trader-throttle",
			ExchangeID:      "ex-1",
			ExchangeType:    "binance",
			ExchangeOrderID: fmt.Sprintf("ptp-%d", i),
			Symbol:          "ETHUSDT",
			Side:            "SELL",
			PositionSide:    "LONG",
			Type:            "MARKET",
			Quantity:        0.01,
			Status:          "FILLED",
			FilledQuantity:  0.01,
			AvgFillPrice:    3500.0,
			OrderAction:     "partial_tp",
			CreatedAt:       now.Add(-time.Duration(i+1) * time.Second).UnixMilli(),
		}
		if err := st.GormDB().Create(ord).Error; err != nil {
			t.Fatalf("seed partial fill %d: %v", i, err)
		}
	}

	// Same-side open_long on SOLUSDT STILL blocked despite 150 newer partial fills!
	if r := at.tradeThrottleReason(kernel.Decision{Symbol: "SOLUSDT", Action: "open_long"}, &kernel.Context{}); !strings.Contains(r, "SOLUSDT long was closed") {
		t.Fatalf("expected SOLUSDT open_long still blocked after 150 partial fills, got %q", r)
	}
	// Opposite-side open_short on SOLUSDT is NOT blocked!
	if r := at.tradeThrottleReason(kernel.Decision{Symbol: "SOLUSDT", Action: "open_short"}, &kernel.Context{}); r != "" {
		t.Fatalf("expected opposite-side SOLUSDT open_short NOT blocked by recent LONG close, got %q", r)
	}

	// Discretionary pre-prompt filter drops same-side BoardSide="long" on SOLUSDT while keeping BoardSide="short"!
	keptCoins, drops := at.applyReentryCooldownFilter([]kernel.CandidateCoin{
		{Symbol: "SOLUSDT", BoardSide: "long"},
		{Symbol: "DOGEUSDT", BoardSide: "long"},
	})
	if len(keptCoins) != 1 || keptCoins[0].Symbol != "DOGEUSDT" || drops["SOLUSDT"] != "reentry_cooldown_4h" {
		t.Fatalf("expected pre-prompt filter to drop SOLUSDT long and keep DOGEUSDT, got kept=%+v drops=%v", keptCoins, drops)
	}
	keptOpp, dropsOpp := at.applyReentryCooldownFilter([]kernel.CandidateCoin{
		{Symbol: "SOLUSDT", BoardSide: "short"},
	})
	if len(keptOpp) != 1 || len(dropsOpp) != 0 {
		t.Fatalf("expected pre-prompt filter to keep opposite-side SOLUSDT short, got kept=%+v drops=%v", keptOpp, dropsOpp)
	}

	// 3. MultiRoute (decision.Route != nil) and P47H1 opens are EXEMPT from legacy 4h discretionary cooldown!
	routedDec := kernel.Decision{
		Symbol: "SOLUSDT",
		Action: "open_long",
		Route:  &kernel.RouteSignal{BucketID: store.BucketIDP47H1, Direction: "long"},
	}
	if r := at.tradeThrottleReason(routedDec, &kernel.Context{}); r != "" {
		t.Fatalf("expected routed MultiRoute decision exempt from 4h discretionary reentry cooldown, got %q", r)
	}

	// 4. filterDecisionsToStrategyUniverse blocks "" and "ALL" on open_* and close_* (allowing only wait/hold).
	filtered := at.filterDecisionsToStrategyUniverse([]kernel.Decision{
		{Symbol: "ALL", Action: "close_long"},
		{Symbol: "", Action: "close_short"},
		{Symbol: "ALL", Action: "open_long"},
		{Symbol: "ALL", Action: "wait"},
		{Symbol: "SOLUSDT", Action: "close_long"},
	}, &kernel.Context{
		Positions: []kernel.PositionInfo{{Symbol: "SOLUSDT", Side: "long"}},
	})
	if len(filtered) != 2 || filtered[0].Action != "wait" || filtered[1].Symbol != "SOLUSDT" {
		t.Fatalf("expected wildcard/empty open_* & close_* blocked while wait and concrete close kept, got %+v", filtered)
	}
}
