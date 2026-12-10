package trader

import (
	"fmt"
	"nofx/kernel"
	"nofx/market"
	"nofx/store"
	tradertypes "nofx/trader/types"
	"strings"
	"testing"
)

func TestEvaluatePriceDrift(t *testing.T) {
	tests := []struct {
		name        string
		ev          priceDriftEval
		cfg         priceDriftParams
		wantBlocked bool
		wantSubstr  string
	}{
		{
			name: "disabled when both thresholds zero (even with RefPrice=0)",
			ev: priceDriftEval{
				Action: "open_long", Symbol: "SOLUSDT",
				RefPrice: 0, LivePrice: 105, ATR14: 0, StopLoss: 98, TakeProfit: 106,
			},
			cfg:         priceDriftParams{},
			wantBlocked: false,
		},
		{
			name: "RefPrice=0 with guard enabled fails closed (F-07)",
			ev: priceDriftEval{
				Action: "open_long", Symbol: "SOLUSDT",
				RefPrice: 0, LivePrice: 100.2, ATR14: 2.0, StopLoss: 98.0, TakeProfit: 106.0,
			},
			cfg:         priceDriftParams{MaxDriftATR: 0.35},
			wantBlocked: true,
			wantSubstr:  "missing decision reference inputs",
		},
		{
			name: "ATR14=0 with MinLiveRR enabled fails closed (F-07)",
			ev: priceDriftEval{
				Action: "open_long", Symbol: "SOLUSDT",
				RefPrice: 100.0, LivePrice: 100.1, ATR14: 0, StopLoss: 98.0, TakeProfit: 106.0,
			},
			cfg:         priceDriftParams{MinLiveRR: 1.35},
			wantBlocked: true,
			wantSubstr:  "missing decision reference inputs",
		},
		{
			name: "long adverse crash to SL+epsilon blocks collapsed-R entry (F-07)",
			ev: priceDriftEval{
				Action: "open_long", Symbol: "SOLUSDT",
				RefPrice: 100.0, LivePrice: 98.10, ATR14: 2.0, StopLoss: 98.0, TakeProfit: 104.0,
			},
			cfg:         priceDriftParams{MaxDriftATR: 0.35, MinLiveRR: 1.35},
			wantBlocked: true,
			wantSubstr:  "adverse drift collapsed stop distance",
		},
		{
			name: "short adverse spike to SL-epsilon blocks collapsed-R entry (F-07)",
			ev: priceDriftEval{
				Action: "open_short", Symbol: "DOGEUSDT",
				RefPrice: 0.2000, LivePrice: 0.2038, ATR14: 0.004, StopLoss: 0.2040, TakeProfit: 0.1900,
			},
			cfg:         priceDriftParams{MaxDriftATR: 0.35, MinLiveRR: 1.35},
			wantBlocked: true,
			wantSubstr:  "adverse drift collapsed stop distance",
		},
		{
			name: "long favorable drift past max ATR blocks chase",
			ev: priceDriftEval{
				Action: "open_long", Symbol: "SOLUSDT",
				RefPrice: 100.0, LivePrice: 100.9, ATR14: 2.0, StopLoss: 98.0, TakeProfit: 106.0,
			},
			cfg:         priceDriftParams{MaxDriftATR: 0.35, MinLiveRR: 1.35},
			wantBlocked: true,
			wantSubstr:  "drifted +0.45 ATR",
		},
		{
			name: "long slight favorable drift within ATR and good RR passes",
			ev: priceDriftEval{
				Action: "open_long", Symbol: "SOLUSDT",
				RefPrice: 100.0, LivePrice: 100.4, ATR14: 2.0, StopLoss: 98.0, TakeProfit: 106.0,
			},
			cfg:         priceDriftParams{MaxDriftATR: 0.35, MinLiveRR: 1.35},
			wantBlocked: false,
		},
		{
			name: "long moderate pullback preserving >=50% stop distance passes",
			ev: priceDriftEval{
				Action: "open_long", Symbol: "SOLUSDT",
				RefPrice: 100.0, LivePrice: 99.1, ATR14: 2.0, StopLoss: 98.0, TakeProfit: 104.0,
			},
			cfg:         priceDriftParams{MaxDriftATR: 0.35, MinLiveRR: 1.35},
			wantBlocked: false,
		},
		{
			name: "long live RR degraded below floor blocks",
			ev: priceDriftEval{
				Action: "open_long", Symbol: "SOLUSDT",
				RefPrice: 100.0, LivePrice: 100.6, ATR14: 2.0, StopLoss: 98.0, TakeProfit: 103.5,
			},
			cfg:         priceDriftParams{MaxDriftATR: 0.35, MinLiveRR: 1.35},
			wantBlocked: true,
			wantSubstr:  "live R:R 1.12",
		},
		{
			name: "short favorable drop past max ATR blocks chase",
			ev: priceDriftEval{
				Action: "open_short", Symbol: "DOGEUSDT",
				RefPrice: 0.2000, LivePrice: 0.1980, ATR14: 0.004, StopLoss: 0.204, TakeProfit: 0.190,
			},
			cfg:         priceDriftParams{MaxDriftATR: 0.35, MinLiveRR: 1.35},
			wantBlocked: true,
			wantSubstr:  "drifted +0.50 ATR",
		},
		{
			name: "short within drift and good RR passes",
			ev: priceDriftEval{
				Action: "open_short", Symbol: "DOGEUSDT",
				RefPrice: 0.2000, LivePrice: 0.1992, ATR14: 0.004, StopLoss: 0.204, TakeProfit: 0.190,
			},
			cfg:         priceDriftParams{MaxDriftATR: 0.35, MinLiveRR: 1.35},
			wantBlocked: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			blocked, reason := evaluatePriceDrift(tc.ev, tc.cfg)
			if blocked != tc.wantBlocked {
				t.Fatalf("blocked = %v, want %v (reason: %q)", blocked, tc.wantBlocked, reason)
			}
			if tc.wantSubstr != "" && !strings.Contains(reason, tc.wantSubstr) {
				t.Fatalf("reason %q does not contain %q", reason, tc.wantSubstr)
			}
		})
	}
}

func TestAdverseAndFavorableDriftReasonsAreDistinct(t *testing.T) {
	cfg := priceDriftParams{MaxDriftATR: 0.35, MinLiveRR: 1.35}
	_, favReason := evaluatePriceDrift(priceDriftEval{
		Action: "open_long", Symbol: "SOLUSDT",
		RefPrice: 100.0, LivePrice: 101.0, ATR14: 2.0, StopLoss: 98.0, TakeProfit: 106.0,
	}, cfg)
	_, advReason := evaluatePriceDrift(priceDriftEval{
		Action: "open_long", Symbol: "SOLUSDT",
		RefPrice: 100.0, LivePrice: 98.1, ATR14: 2.0, StopLoss: 98.0, TakeProfit: 104.0,
	}, cfg)
	if favReason == "" || advReason == "" || favReason == advReason {
		t.Fatalf("expected distinct reasons: fav=%q adv=%q", favReason, advReason)
	}
	if strings.Contains(advReason, "skipping stale chase") || !strings.Contains(advReason, "skipping collapsed-R entry") {
		t.Fatalf("unexpected adverse reason wording: %q", advReason)
	}
}

func TestIsPriceDriftBlockedErrorWrapping(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", &PriceDriftBlockedError{Reason: "drift"})
	if !IsPriceDriftBlocked(err) {
		t.Fatal("expected wrapped PriceDriftBlockedError to match IsPriceDriftBlocked")
	}
	if IsPriceDriftBlocked(fmt.Errorf("other error")) {
		t.Fatal("expected unrelated error not to match IsPriceDriftBlocked")
	}
}

// F-09 regression: finalizeRecordCandidates restricts record.CandidateCoins to
// post-Stage-2 prompt survivors when funnelEnabled is true while keeping
// drop reasons in record.CandidateMeta (and preserves full list when funnel is off).
func TestFinalizeRecordCandidatesFunnelVsDefaultOff(t *testing.T) {
	initial := []kernel.CandidateCoin{
		{Symbol: "SURV1USDT", Sources: []string{"ai500"}, BoardSide: "long"},
		{Symbol: "DROP1USDT", Sources: []string{"ai500"}, BoardSide: "long"},
		{Symbol: "DROP2USDT", Sources: []string{"ai500"}, BoardSide: "short"},
		{Symbol: "SURV2USDT", Sources: []string{"ai500"}, BoardSide: "short"},
	}
	ctx := &kernel.Context{
		CandidateCoins: []kernel.CandidateCoin{
			{Symbol: "SURV1USDT", Sources: []string{"ai500"}, BoardSide: "long"},
			{Symbol: "SURV2USDT", Sources: []string{"ai500"}, BoardSide: "short"},
		},
		CandidateDrops: map[string]string{
			"DROP1USDT": "p46_low_room_atr",
			"DROP2USDT": "p46_rank_cutoff",
		},
		MarketDataMap: map[string]*market.Data{
			"SURV1USDT": {Symbol: "SURV1USDT", CurrentPrice: 100},
			"SURV2USDT": {Symbol: "SURV2USDT", CurrentPrice: 50},
		},
	}

	rec := &store.DecisionRecord{
		CandidateCoins: []string{"SURV1USDT", "DROP1USDT", "DROP2USDT", "SURV2USDT"},
		CandidateSources: map[string][]string{
			"SURV1USDT": {"ai500"}, "DROP1USDT": {"ai500"}, "DROP2USDT": {"ai500"}, "SURV2USDT": {"ai500"},
		},
		CandidateMeta: map[string]store.CandidateMeta{
			"SURV1USDT": {Side: "long"},
			"DROP1USDT": {Side: "long"},
			"DROP2USDT": {Side: "short"},
			"SURV2USDT": {Side: "short"},
		},
	}

	finalizeRecordCandidates(rec, initial, ctx, true)

	if len(rec.CandidateCoins) != 2 || rec.CandidateCoins[0] != "SURV1USDT" || rec.CandidateCoins[1] != "SURV2USDT" {
		t.Fatalf("funnel-on record.CandidateCoins = %v, want [SURV1USDT SURV2USDT]", rec.CandidateCoins)
	}
	if len(rec.CandidateSources) != 2 {
		t.Fatalf("funnel-on record.CandidateSources len = %d, want 2", len(rec.CandidateSources))
	}
	if !rec.CandidateMeta["SURV1USDT"].Prompt || !rec.CandidateMeta["SURV2USDT"].Prompt {
		t.Fatalf("expected surviving candidates marked Prompt=true: %+v", rec.CandidateMeta)
	}
	if rec.CandidateMeta["DROP1USDT"].DropReason != "p46_low_room_atr" || rec.CandidateMeta["DROP2USDT"].DropReason != "p46_rank_cutoff" {
		t.Fatalf("expected Stage-2 drop reasons retained in CandidateMeta: %+v", rec.CandidateMeta)
	}
}

type driftExecMockTrader struct {
	tradertypes.Trader
	openLongCalls  int
	openShortCalls int
	balanceCalls   int
}

func (m *driftExecMockTrader) GetPositions() ([]map[string]interface{}, error) { return nil, nil }
func (m *driftExecMockTrader) GetBalance() (map[string]interface{}, error) {
	m.balanceCalls++
	return map[string]interface{}{"availableBalance": 1000.0, "totalEquity": 1000.0}, nil
}
func (m *driftExecMockTrader) SetMarginMode(string, bool) error                         { return nil }
func (m *driftExecMockTrader) SetStopLoss(string, string, float64, float64) error       { return nil }
func (m *driftExecMockTrader) SetTakeProfit(string, string, float64, float64) error     { return nil }
func (m *driftExecMockTrader) InvalidatePositionCache()                                 {}
func (m *driftExecMockTrader) OpenLong(string, float64, int) (map[string]interface{}, error) {
	m.openLongCalls++
	return map[string]interface{}{"orderId": int64(42)}, nil
}
func (m *driftExecMockTrader) OpenShort(string, float64, int) (map[string]interface{}, error) {
	m.openShortCalls++
	return map[string]interface{}{"orderId": int64(43)}, nil
}

// Regression Test #6 execution path (F-07): executeDecisionWithRecord blocks
// before balance/lifecycle/order calls when RefPrice=0 or on adverse crash to
// SL+epsilon, and allows normal execution within drift bounds.
func TestExecuteOpenWithRecordPriceDriftFailClosedAdverseAndNormal(t *testing.T) {
	origFetch := fetchOrderMarketDataFunc
	defer func() { fetchOrderMarketDataFunc = origFetch }()

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.MaxPositions = 3
	cfg.RiskControl.MinPositionSize = 12
	cfg.RiskControl.PriceDriftMaxATR = 0.35
	cfg.RiskControl.PriceDriftMinRR = 1.35

	mock := &driftExecMockTrader{}
	at := &AutoTrader{
		id:                    "trader-drift-1",
		exchange:              "binance",
		trader:                mock,
		config:                AutoTraderConfig{Name: "DriftExecTest", StrategyConfig: &cfg},
		positionFirstSeenTime: make(map[string]int64),
	}

	// 1. RefPrice=0 with guard enabled => blocked before GetBalance / OpenLong!
	fetchOrderMarketDataFunc = func(symbol, exchange string) (*market.Data, error) {
		return &market.Data{Symbol: symbol, CurrentPrice: 100.1}, nil
	}
	err := at.executeDecisionWithRecord(&kernel.Decision{
		Action: "open_long", Symbol: "SOLUSDT", Leverage: 5, PositionSizeUSD: 100,
		StopLoss: 98.0, TakeProfit: 105.0, DecisionRefPrice: 0, DecisionATR14: 2.0,
	}, &store.DecisionAction{})
	if !IsPriceDriftBlocked(err) {
		t.Fatalf("expected PriceDriftBlockedError when RefPrice=0, got %v", err)
	}
	if mock.openLongCalls != 0 || mock.balanceCalls != 0 {
		t.Fatalf("expected 0 open/balance calls when blocked, got open=%d balance=%d", mock.openLongCalls, mock.balanceCalls)
	}

	// 2. Adverse crash to SL+epsilon (98.10 vs SL 98.00 from RefPrice 100.0) => blocked!
	fetchOrderMarketDataFunc = func(symbol, exchange string) (*market.Data, error) {
		return &market.Data{Symbol: symbol, CurrentPrice: 98.10}, nil
	}
	err = at.executeDecisionWithRecord(&kernel.Decision{
		Action: "open_long", Symbol: "SOLUSDT", Leverage: 5, PositionSizeUSD: 100,
		StopLoss: 98.0, TakeProfit: 105.0, DecisionRefPrice: 100.0, DecisionATR14: 2.0,
	}, &store.DecisionAction{})
	if !IsPriceDriftBlocked(err) || !strings.Contains(err.Error(), "adverse drift collapsed stop distance") {
		t.Fatalf("expected adverse stop-collapse PriceDriftBlockedError, got %v", err)
	}
	if mock.openLongCalls != 0 {
		t.Fatalf("expected 0 openLongCalls on adverse crash, got %d", mock.openLongCalls)
	}

	// 3. Normal case (100.20 vs RefPrice 100.0, ATR14=2.0 => +0.10 ATR <= 0.35, RR=4.80/2.20=2.18 >= 1.35) => passes!
	fetchOrderMarketDataFunc = func(symbol, exchange string) (*market.Data, error) {
		return &market.Data{Symbol: symbol, CurrentPrice: 100.20}, nil
	}
	actRec := &store.DecisionAction{}
	err = at.executeDecisionWithRecord(&kernel.Decision{
		Action: "open_long", Symbol: "SOLUSDT", Leverage: 5, PositionSizeUSD: 100,
		StopLoss: 98.0, TakeProfit: 105.0, DecisionRefPrice: 100.0, DecisionATR14: 2.0,
	}, actRec)
	if err != nil {
		t.Fatalf("expected normal open to pass drift guard, got %v", err)
	}
	if mock.openLongCalls != 1 || actRec.OrderID != 42 {
		t.Fatalf("expected OpenLong executed once (orderID=42), got calls=%d orderID=%d", mock.openLongCalls, actRec.OrderID)
	}
}
