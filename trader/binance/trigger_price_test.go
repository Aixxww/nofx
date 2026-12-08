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

// P42.4: trigger prices are quantized to the tick grid; a failed tick
// lookup falls back to the legacy 8-decimal format, never to a coarse
// "%.2f" rounding (the P42.2 regression the pre-launch audit caught).
func TestQuantizeTriggerPrice(t *testing.T) {
	cases := []struct {
		name      string
		price     float64
		tick      float64
		precision int
		want      string
	}{
		{"sub-dollar tick 0.0001", 0.02673, 0.0001, 4, "0.0267"},
		{"non-power tick 0.0005", 0.0267, 0.0005, 4, "0.0265"},
		{"tick 0.05 rounds to grid", 3.6544, 0.05, 2, "3.65"},
		{"tick 0.01 exact", 2.996, 0.01, 2, "3.00"},
		{"tick 1", 3451.2, 1, 0, "3451"},
		{"zero tick unusable", 0.0267, 0, 4, ""},
		{"rounds to zero unusable", 0.00001, 0.001, 3, ""},
	}
	for _, tc := range cases {
		if got := quantizeTriggerPrice(tc.price, tc.tick, tc.precision); got != tc.want {
			t.Errorf("%s: quantizeTriggerPrice(%v, %v, %d) = %q, want %q", tc.name, tc.price, tc.tick, tc.precision, got, tc.want)
		}
	}
}

func TestFormatTriggerPriceFallback(t *testing.T) {
	orig := triggerTickSize
	defer func() { triggerTickSize = orig }()
	tr := &FuturesTrader{}

	triggerTickSize = func(t *FuturesTrader, symbol string) (float64, int, error) {
		return 0, 0, errStubTick
	}
	if got := tr.formatTriggerPrice("MUBARAKUSDT", 0.0267); got != "0.02670000" {
		t.Errorf("lookup failure must fall back to %%.8f, got %q", got)
	}

	triggerTickSize = func(t *FuturesTrader, symbol string) (float64, int, error) {
		return 0.0001, 4, nil
	}
	if got := tr.formatTriggerPrice("MUBARAKUSDT", 0.02673); got != "0.0267" {
		t.Errorf("tick path: got %q, want 0.0267", got)
	}
}

var errStubTick = &stubTickError{}

type stubTickError struct{}

func (*stubTickError) Error() string { return "stub tick lookup failure" }
