package kernel

import (
	"strings"
	"testing"

	"nofx/market"
	"nofx/store"
)

// P35: per-timeframe bar counts, pattern-tag prompt injection, compact
// timeframe formatting. Adapted from the externally supplied patch with
// the price-precision fix: candle/indicator values must never fall back
// to %.4g-style scientific notation or 4-significant-digit truncation.

func TestP35TimeframeCountsAndClamp(t *testing.T) {
	cfg := store.StrategyConfig{}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.Indicators.Klines.PrimaryCount = 12
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.TimeframeCounts = map[string]int{"15m": 12, "1h": 6, "4h": 4, "3m": 9}

	if got := cfg.Indicators.Klines.CountFor("4h"); got != 4 {
		t.Fatalf("CountFor(4h) = %d, want 4", got)
	}
	if got := cfg.Indicators.Klines.CountFor("5m"); got != 12 {
		t.Fatalf("CountFor(5m) fallback = %d, want 12 (PrimaryCount)", got)
	}

	cfg.ClampLimits()
	if _, ok := cfg.Indicators.Klines.TimeframeCounts["3m"]; ok {
		t.Fatalf("ClampLimits must prune counts for unselected timeframes, got %v", cfg.Indicators.Klines.TimeframeCounts)
	}
	if got := cfg.Indicators.Klines.TimeframeCounts["4h"]; got != 4 {
		t.Fatalf("ClampLimits changed 4h override to %d, want 4", got)
	}

	cfg.Indicators.Klines.TimeframeCounts["1h"] = 500
	cfg.ClampLimits()
	if got := cfg.Indicators.Klines.TimeframeCounts["1h"]; got != 50 {
		t.Fatalf("ClampLimits must cap overrides at 50, got %d", got)
	}
}

func TestP35CompactTimeframeFormat(t *testing.T) {
	cfg := store.StrategyConfig{}
	cfg.Indicators.EnableEMA = true
	cfg.Indicators.EnableMACD = true
	cfg.Indicators.EnableRSI = true
	cfg.Indicators.EnableATR = true
	cfg.Indicators.EnableBOLL = true
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.Indicators.Klines.PrimaryCount = 12

	engine := &StrategyEngine{config: &cfg}
	series := &market.TimeframeSeriesData{
		Timeframe: "15m",
		Klines: []market.KlineBar{
			{Time: 1700000000000, Open: 97100.5, High: 97200.25, Low: 97050.75, Close: 97123.45, Volume: 2500000},
			{Time: 1700000900000, Open: 97123.45, High: 97300.0, Low: 97080.0, Close: 97250.5, Volume: 3200000},
		},
		EMA20Values: []float64{96980.1, 96990.2, 97000.3, 97010.4, 97020.5},
		EMA50Values: []float64{96800.1, 96810.2, 96820.3, 96830.4, 96840.5},
		MACDValues:  []float64{0.01, 0.02, 0.03, 0.04},
		RSI14Values: []float64{50, 55, 60, 62},
		ATR14:       145.5,
		BOLLUpper:   []float64{97500.1, 97600.2},
		BOLLMiddle:  []float64{97100.1, 97150.2},
		BOLLLower:   []float64{96700.1, 96700.2},
	}

	var sb strings.Builder
	engine.formatTimeframeSeriesData(&sb, series, cfg.Indicators)
	out := sb.String()

	if !strings.Contains(out, "OHLCV(UTC,O,H,L,C,V):") {
		t.Fatalf("expected compact CSV header, got: %s", out)
	}
	if !strings.Contains(out, "97123.45") {
		t.Fatalf("BTC-scale price must print at full precision (no scientific notation), got: %s", out)
	}
	if strings.Contains(out, "e+04") || strings.Contains(out, "BOLL Upper:") {
		t.Fatalf("unexpected scientific notation or legacy BOLL dump, got: %s", out)
	}
	if !strings.Contains(out, "BOLL: U=") || !strings.Contains(out, "width=") {
		t.Fatalf("expected single-line BOLL summary, got: %s", out)
	}
	if !strings.Contains(out, "EMA20(last3)=") || !strings.Contains(out, "RSI14(last3)=") || !strings.Contains(out, "MACD(last3):") {
		t.Fatalf("expected tail-windowed indicators, got: %s", out)
	}
	if !strings.Contains(out, "dist ") {
		t.Fatalf("expected EMA20 distance ratio, got: %s", out)
	}
}

func TestP35CompactPricePrecision(t *testing.T) {
	cases := map[float64]string{
		97123.45:    "97123.45",
		0.000012345: "0.000012345",
		1.05:        "1.05",
		0:           "0",
	}
	for in, want := range cases {
		if got := formatCompactPrice(in); got != want {
			t.Fatalf("formatCompactPrice(%v) = %q, want %q", in, got, want)
		}
	}
	if got := formatCompactVol(2_500_000); got != "2.50M" {
		t.Fatalf("formatCompactVol = %q, want 2.50M", got)
	}
}
