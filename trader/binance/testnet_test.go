package binance

import (
	"testing"

	"github.com/adshao/go-binance/v2/futures"
)

// The exchange testnet flag must actually move the REST endpoint: with
// testnet=true every request (orders included) goes to the USD-M futures
// testnet; with false the client keeps the production endpoint.
func TestExecutionTraderTestnetEndpoint(t *testing.T) {
	live := NewExecutionTraderWithTestnet("k", "s", "user", false)
	if live.client.BaseURL == futures.BaseApiTestnetUrl {
		t.Fatalf("live trader must not point at the testnet endpoint, got %s", live.client.BaseURL)
	}

	testnet := NewExecutionTraderWithTestnet("k", "s", "user", true)
	if testnet.client.BaseURL != futures.BaseApiTestnetUrl {
		t.Fatalf("testnet trader endpoint = %s, want %s", testnet.client.BaseURL, futures.BaseApiTestnetUrl)
	}

	// The legacy constructor stays on mainnet.
	legacy := NewExecutionTrader("k", "s", "user")
	if legacy.client.BaseURL == futures.BaseApiTestnetUrl {
		t.Fatal("NewExecutionTrader must stay on mainnet")
	}
}
