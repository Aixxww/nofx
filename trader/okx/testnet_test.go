package okx

import "testing"

// OKX demo trading is selected per request via x-simulated-trading. The
// exchange testnet flag must reach that header: testnet=true → "1" (demo),
// unset/false → "0" (live, the pre-existing behavior).
func TestSimulatedTradingHeader(t *testing.T) {
	live := NewAccountTrader("k", "s", "p")
	if got := live.simulatedTradingHeader(); got != "0" {
		t.Fatalf("default trader header = %q, want \"0\" (live)", got)
	}

	demo := NewAccountTraderWithTestnet("k", "s", "p", true)
	if got := demo.simulatedTradingHeader(); got != "1" {
		t.Fatalf("testnet trader header = %q, want \"1\" (demo)", got)
	}

	explicitLive := NewAccountTraderWithTestnet("k", "s", "p", false)
	if got := explicitLive.simulatedTradingHeader(); got != "0" {
		t.Fatalf("explicit-live trader header = %q, want \"0\"", got)
	}
}
