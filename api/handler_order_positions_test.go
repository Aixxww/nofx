package api

import (
	"math"
	"testing"
)

func TestNormalizePositionsForDashboardBinanceCamelCase(t *testing.T) {
	positions := []map[string]interface{}{
		{
			"symbol":           "WIFUSDT",
			"side":             "long",
			"positionAmt":      1850.4,
			"entryPrice":       0.1198,
			"markPrice":        0.11975,
			"unRealizedProfit": -0.093,
			"leverage":         float64(5),
			"liquidationPrice": 0.098,
		},
		{
			"symbol":           "XYZUSDT",
			"side":             "short",
			"positionAmt":      -100.0,
			"entryPrice":       2.0,
			"markPrice":        1.9,
			"unRealizedProfit": 10.0,
			"leverage":         float64(10),
			"liquidationPrice": 2.2,
			"initialMargin":    19.0,
		},
	}
	normalizePositionsForDashboard(positions)

	p := positions[0]
	if p["quantity"] != 1850.4 || p["entry_price"] != 0.1198 || p["mark_price"] != 0.11975 {
		t.Fatalf("aliases missing: %+v", p)
	}
	if p["unrealized_pnl"] != -0.093 || p["liquidation_price"] != 0.098 {
		t.Fatalf("pnl/liq aliases missing: %+v", p)
	}
	wantMargin := 1850.4 * 0.11975 / 5
	if got := p["margin_used"].(float64); math.Abs(got-wantMargin) > 1e-9 {
		t.Fatalf("margin_used=%v want %v", got, wantMargin)
	}
	wantPct := -0.093 / wantMargin * 100
	if got := p["unrealized_pnl_pct"].(float64); math.Abs(got-wantPct) > 1e-9 {
		t.Fatalf("unrealized_pnl_pct=%v want %v", got, wantPct)
	}
	// Original camelCase keys preserved for existing consumers.
	if p["positionAmt"] != 1850.4 || p["entryPrice"] != 0.1198 {
		t.Fatalf("original keys dropped: %+v", p)
	}

	s := positions[1]
	if s["quantity"] != 100.0 {
		t.Fatalf("short quantity should be abs: %+v", s)
	}
	if s["margin_used"] != 19.0 {
		t.Fatalf("exchange initialMargin should win: %+v", s)
	}
	if got := s["unrealized_pnl_pct"].(float64); math.Abs(got-10.0/19.0*100) > 1e-9 {
		t.Fatalf("short pct=%v", got)
	}
}
