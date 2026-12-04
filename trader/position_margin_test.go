package trader

import "testing"

// TestPositionMarginUsedPrefersExchangeValue verifies the margin chain:
// an exchange-reported initialMargin on the raw position map wins over
// the derived estimate; without it the historical value/leverage
// estimate is used; non-positive leverage falls back to the default 10.
func TestPositionMarginUsedPrefersExchangeValue(t *testing.T) {
	// Exchange-reported: 0.5 BTC @ 60000 with 10x would derive 3000, but
	// the exchange says the position occupies 1234.5 — that must win.
	pos := map[string]interface{}{"initialMargin": 1234.5}
	if got := positionMarginUsed(pos, 0.5, 60000, 10); got != 1234.5 {
		t.Fatalf("expected exchange-reported margin 1234.5, got %.4f", got)
	}

	// No exchange value: derived estimate 0.5*60000/10 = 3000.
	pos = map[string]interface{}{}
	if got := positionMarginUsed(pos, 0.5, 60000, 10); got != 3000 {
		t.Fatalf("expected derived margin 3000, got %.4f", got)
	}

	// Zero exchange value is treated as "not reported", not as zero margin.
	pos = map[string]interface{}{"initialMargin": 0.0}
	if got := positionMarginUsed(pos, 0.5, 60000, 10); got != 3000 {
		t.Fatalf("expected derived margin 3000 for zero initialMargin, got %.4f", got)
	}

	// Non-positive leverage: default 10 applies to the derivation.
	pos = map[string]interface{}{}
	if got := positionMarginUsed(pos, 1, 100, 0); got != 10 {
		t.Fatalf("expected fallback-leverage margin 10, got %.4f", got)
	}
}
