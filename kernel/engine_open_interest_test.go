package kernel

import (
	"strings"
	"testing"

	"nofx/market"
	"nofx/store"
)

func TestOpenInterestLiquidityFilter(t *testing.T) {
	for _, tt := range []struct {
		name     string
		symbol   string
		oi       *market.OIData
		price    float64
		position bool
		floor    float64
		skip     bool
	}{
		{"missing data keeps BTC", "BTCUSDT", nil, 50000, false, 15_000_000, false},
		{"missing data keeps ETH", "ETHUSDT", nil, 2000, false, 15_000_000, false},
		{"real zero is filtered", "BTCUSDT", &market.OIData{Latest: 0}, 50000, false, 15_000_000, true},
		{"low liquidity is filtered", "BTCUSDT", &market.OIData{Latest: 299}, 50000, false, 15_000_000, true},
		{"threshold is included", "BTCUSDT", &market.OIData{Latest: 300}, 50000, false, 15_000_000, false},
		{"healthy liquidity is included", "BTCUSDT", &market.OIData{Latest: 1000}, 50000, false, 15_000_000, false},
		{"position is retained", "BTCUSDT", &market.OIData{Latest: 1}, 50000, true, 15_000_000, false},
		{"xyz exemption is retained", "xyz:TSLA", &market.OIData{Latest: 0}, 200, false, 15_000_000, false},
		{"missing price cannot determine OI value", "BTCUSDT", &market.OIData{Latest: 1000}, 0, false, 15_000_000, false},
		// P39: the floor is the caller's configured value now.
		{"default 5M floor filters 4.95M", "BTCUSDT", &market.OIData{Latest: 99}, 50000, false, 5_000_000, true},
		{"default 5M floor includes exactly 5M", "BTCUSDT", &market.OIData{Latest: 100}, 50000, false, 5_000_000, false},
		{"disabled floor keeps even zero OI", "BTCUSDT", &market.OIData{Latest: 0}, 50000, false, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := &market.Data{Symbol: tt.symbol, CurrentPrice: tt.price, OpenInterest: tt.oi}
			if got := skipLowOpenInterest(tt.symbol, data, tt.position, tt.floor); got != tt.skip {
				t.Fatalf("skip = %v, want %v", got, tt.skip)
			}
		})
	}
}

func TestMarketPromptDistinguishesMissingAndZeroOpenInterest(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.EnableOI = true
	engine := NewStrategyEngine(&cfg)
	data := &market.Data{Symbol: "BTCUSDT", CurrentPrice: 50000}
	missing := engine.formatMarketData(data)
	if !strings.Contains(missing, "Open Interest: unavailable") || strings.Contains(missing, "Latest: 0.00") {
		t.Fatalf("unknown OI must not be presented as a real zero: %s", missing)
	}
	data.OpenInterest = &market.OIData{Latest: 0}
	zero := engine.formatMarketData(data)
	if !strings.Contains(zero, "Open Interest: Latest: 0.00") || strings.Contains(zero, "unavailable") {
		t.Fatalf("measured zero must remain distinguishable: %s", zero)
	}
	cfg.Indicators.EnableOI = false
	if prompt := engine.formatMarketData(data); strings.Contains(prompt, "Open Interest:") {
		t.Fatalf("disabled OI should stay out of the prompt: %s", prompt)
	}
}
