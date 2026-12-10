package trader

import (
	"fmt"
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
			name: "disabled when both thresholds zero",
			ev: priceDriftEval{
				Action: "open_long", Symbol: "SOLUSDT",
				RefPrice: 100, LivePrice: 105, ATR14: 2, StopLoss: 98, TakeProfit: 106,
			},
			cfg:         priceDriftParams{},
			wantBlocked: false,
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
			name: "long better pullback price not blocked by drift ATR",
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

func TestIsPriceDriftBlockedErrorWrapping(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", &PriceDriftBlockedError{Reason: "drift"})
	if !IsPriceDriftBlocked(err) {
		t.Fatal("expected wrapped PriceDriftBlockedError to match IsPriceDriftBlocked")
	}
	if IsPriceDriftBlocked(fmt.Errorf("other error")) {
		t.Fatal("expected unrelated error not to match IsPriceDriftBlocked")
	}
}
