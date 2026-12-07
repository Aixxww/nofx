package binance

import "testing"

// P42.2: algo-order trigger prices are formatted with the symbol's own
// price precision; the chooser falls back to the legacy 8-decimal format
// whenever the precision-formatted text is unusable.
func TestChooseTriggerPriceText(t *testing.T) {
	cases := []struct {
		name      string
		formatted string
		price     float64
		want      string
	}{
		{"precision text kept", "0.0267", 0.0267, "0.0267"},
		{"high price kept", "3451.20", 3451.2, "3451.20"},
		{"empty falls back", "", 0.0267, "0.02670000"},
		{"zero-collapsed falls back", "0.00", 0.0267, "0.02670000"},
		{"garbage falls back", "n/a", 1.5, "1.50000000"},
	}
	for _, tc := range cases {
		if got := chooseTriggerPriceText(tc.formatted, tc.price); got != tc.want {
			t.Errorf("%s: chooseTriggerPriceText(%q, %v) = %q, want %q", tc.name, tc.formatted, tc.price, got, tc.want)
		}
	}
}
