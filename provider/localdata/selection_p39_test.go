package localdata

import "testing"

// P39: the OI value floor is a selection-time screen. Default params
// apply $5M; unsampled OI is exempt; a negative params value disables
// the screen; slots refill from passing coins (the screen runs before
// the limit).

func p39Snap(symbol string, price, changePct, quoteVol float64, oiVal *float64) SymbolSnapshot {
	return SymbolSnapshot{
		Symbol:          symbol,
		LastPrice:       price,
		PriceChangePct:  changePct,
		QuoteVolume:     quoteVol,
		HighPrice:       price * 1.02,
		LowPrice:        price * 0.98,
		MarkPrice:       price,
		OpenInterestVal: oiVal,
	}
}

func p39Universe() []SymbolSnapshot {
	f := func(v float64) *float64 { return &v }
	return []SymbolSnapshot{
		p39Snap("BIGUSDT", 100, 10, 900_000_000, f(50_000_000)),
		p39Snap("MIDUSDT", 50, 8, 500_000_000, f(8_000_000)),
		p39Snap("SMALLUSDT", 10, 30, 300_000_000, f(2_000_000)),
		p39Snap("NOSAMPLEUSDT", 20, 5, 200_000_000, nil),
	}
}

func hasSymbol(coins []SelectedCoin, symbol string) bool {
	for _, c := range coins {
		if c.Symbol == symbol {
			return true
		}
	}
	return false
}

func TestP39OIValueScreenDefaultFloor(t *testing.T) {
	got := SelectFromSnapshots(p39Universe(), nil, nil, SelectionParams{}, 10)
	if hasSymbol(got, "SMALLUSDT") {
		t.Fatalf("default $5M floor must screen out SMALLUSDT ($2M OI value): %v", symbolsOf(got))
	}
	for _, want := range []string{"BIGUSDT", "MIDUSDT", "NOSAMPLEUSDT"} {
		if !hasSymbol(got, want) {
			t.Fatalf("default floor must keep %s: %v", want, symbolsOf(got))
		}
	}
}

func TestP39OIValueScreenRefillsSlots(t *testing.T) {
	// SMALLUSDT has the strongest 24h momentum; without the screen it
	// would contend for the top slots. With limit 2 the result must
	// still be full, filled from passing coins.
	got := SelectFromSnapshots(p39Universe(), nil, nil, SelectionParams{}, 2)
	if len(got) != 2 {
		t.Fatalf("limit 2 must refill from passing coins, got %d: %v", len(got), symbolsOf(got))
	}
	if hasSymbol(got, "SMALLUSDT") {
		t.Fatalf("screened coin must not occupy a slot: %v", symbolsOf(got))
	}
}

func TestP39OIValueScreenDisabledAndCustom(t *testing.T) {
	off := SelectFromSnapshots(p39Universe(), nil, nil, SelectionParams{MinOIValueUSD: -1}, 10)
	if !hasSymbol(off, "SMALLUSDT") {
		t.Fatalf("disabled screen must keep SMALLUSDT: %v", symbolsOf(off))
	}
	strict := SelectFromSnapshots(p39Universe(), nil, nil, SelectionParams{MinOIValueUSD: 20_000_000}, 10)
	if hasSymbol(strict, "MIDUSDT") || hasSymbol(strict, "SMALLUSDT") {
		t.Fatalf("$20M floor must keep only BIG + unsampled: %v", symbolsOf(strict))
	}
	if !hasSymbol(strict, "BIGUSDT") || !hasSymbol(strict, "NOSAMPLEUSDT") {
		t.Fatalf("$20M floor must keep BIGUSDT and NOSAMPLEUSDT: %v", symbolsOf(strict))
	}
}

func TestP39ResolveMinOIValueUSD(t *testing.T) {
	if got := ResolveMinOIValueUSD(0); got != DefaultMinOIValueUSD {
		t.Fatalf("0 must resolve to the default, got %v", got)
	}
	if got := ResolveMinOIValueUSD(-1); got != 0 {
		t.Fatalf("negative must disable (0), got %v", got)
	}
	if got := ResolveMinOIValueUSD(12_000_000); got != 12_000_000 {
		t.Fatalf("positive must pass through, got %v", got)
	}
	if !(SelectionParams{}).IsDefault() {
		t.Fatal("zero params must remain the default")
	}
	if (SelectionParams{MinOIValueUSD: -1}).IsDefault() {
		t.Fatal("an explicitly disabled floor is not the default behavior")
	}
}
