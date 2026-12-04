package localdata

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestLiveBinanceSmoke is the ONE live check of the fetch layer against the
// real Binance public API. It is skipped unless LOCALDATA_LIVE_SMOKE=1, so
// the normal test suite never touches the network. It performs only the
// standard batch calls (exchangeInfo, ticker/24hr, premiumIndex) plus OI
// for the top 5 symbols — a handful of requests at the production rate
// limit, no loops.
func TestLiveBinanceSmoke(t *testing.T) {
	if os.Getenv("LOCALDATA_LIVE_SMOKE") != "1" {
		t.Skip("set LOCALDATA_LIVE_SMOKE=1 to run the live Binance smoke test")
	}
	f := NewFetcher()
	f.OICandidateLimit = 5
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	snaps, err := f.FetchUniverse(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("live FetchUniverse: %v", err)
	}
	if len(snaps) < 50 {
		t.Fatalf("live universe suspiciously small: %d symbols", len(snaps))
	}
	oiSampled := 0
	var btc *SymbolSnapshot
	for i := range snaps {
		if snaps[i].OpenInterest != nil {
			oiSampled++
		}
		if snaps[i].Symbol == "BTCUSDT" {
			btc = &snaps[i]
		}
	}
	if btc == nil || btc.LastPrice <= 0 {
		t.Fatalf("BTCUSDT missing or priceless in live universe")
	}
	if oiSampled == 0 {
		t.Fatalf("no OI samples in live universe")
	}
	scored := ScoreSnapshots(snaps, nil, nil, DefaultScoreConfig)
	if len(scored) == 0 {
		t.Fatalf("live scoring produced an empty board")
	}
	t.Logf("live universe: %d symbols, %d OI-sampled, BTC last=%v change24h=%v%%, board top: %s (%.1f)",
		len(snaps), oiSampled, btc.LastPrice, btc.PriceChangePct, scored[0].Symbol, scored[0].Score)
}
