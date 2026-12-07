package market

import "testing"

// P41: binance requests route Binance-direct first (execution-venue
// data for entry/exit/liquidation pricing); every other venue keeps
// the CoinAnk path.
func TestP41PreferBinanceDirect(t *testing.T) {
	cases := map[string]bool{
		"binance":     true,
		"Binance":     true,
		" binance ":   true,
		"okx":         false,
		"hyperliquid": false,
		"":            true, // defaults to binance, like Get / getKlinesFromCoinAnk
	}
	for in, want := range cases {
		if got := preferBinanceDirect(in); got != want {
			t.Errorf("preferBinanceDirect(%q) = %v, want %v", in, got, want)
		}
	}
}
