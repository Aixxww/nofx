package localdata

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestBucketAggregatorSizeTiersAndDrain(t *testing.T) {
	agg := NewBucketAggregator()
	base := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC) // inside bucket 00:00-00:05

	// Small taker buy: $5k quote.
	agg.Add("BTCUSDT", 100, 50, true, base)
	// Mid taker sell: $50k quote (m=true on the wire -> takerBuy=false).
	agg.Add("BTCUSDT", 100, 500, false, base.Add(time.Minute))
	// Large taker buy: $250k quote.
	agg.Add("BTCUSDT", 100, 2500, true, base.Add(2*time.Minute))
	// Next bucket: must not drain yet.
	agg.Add("BTCUSDT", 100, 10, true, base.Add(5*time.Minute))

	out := agg.Drain(base.Add(5 * time.Minute))
	if len(out) != 1 {
		t.Fatalf("drained %d buckets, want 1", len(out))
	}
	b := out[0]
	if b.QuoteVolume != 305_000 || b.TakerBuyQuote != 255_000 {
		t.Fatalf("volumes wrong: %+v", b)
	}
	if b.NetSmall != 5_000 || b.NetMid != -50_000 || b.NetLarge != 250_000 {
		t.Fatalf("tier nets wrong: %+v", b)
	}
	if b.Trades != 3 {
		t.Fatalf("trades = %d, want 3", b.Trades)
	}
	// Drained buckets are gone; the open bucket remains buffered.
	if again := agg.Drain(base.Add(5 * time.Minute)); len(again) != 0 {
		t.Fatalf("second drain returned %d buckets", len(again))
	}
	if rest := agg.Drain(base.Add(10 * time.Minute)); len(rest) != 1 || rest[0].Trades != 1 {
		t.Fatalf("open bucket drain wrong: %+v", rest)
	}
}

func TestCoverageTrackerPartialAndFull(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cov := NewCoverageTracker(t0)
	bucketStart, bucketEnd := t0.Add(10*time.Minute), t0.Add(15*time.Minute)

	// Before the first connect the tracker counts as down from t0.
	if cov.Covers(bucketStart, bucketEnd) {
		t.Fatal("bucket must be partial before first connect")
	}
	cov.MarkConnected(t0.Add(5 * time.Minute))
	if !cov.Covers(bucketStart, bucketEnd) {
		t.Fatal("bucket fully after connect must be complete")
	}
	// A 1-minute outage inside the bucket makes it partial.
	cov.MarkDisconnected(t0.Add(12 * time.Minute))
	cov.MarkConnected(t0.Add(13 * time.Minute))
	if cov.Covers(bucketStart, bucketEnd) {
		t.Fatal("bucket with an outage must be partial")
	}
	// A bucket entirely before tracking started is never complete.
	if cov.Covers(t0.Add(-10*time.Minute), t0.Add(-5*time.Minute)) {
		t.Fatal("pre-tracking bucket must be partial")
	}
	// Still down at flush time: a bucket overlapping the outage is partial.
	cov.MarkDisconnected(t0.Add(20 * time.Minute))
	if cov.Covers(t0.Add(15*time.Minute), t0.Add(25*time.Minute)) {
		t.Fatal("bucket overlapping current outage must be partial")
	}
	if !cov.Covers(t0.Add(15*time.Minute), t0.Add(20*time.Minute)) {
		t.Fatal("bucket ending exactly at disconnect must be complete")
	}
}

func TestParseAggTradeCombinedAndBare(t *testing.T) {
	combined := []byte(`{"stream":"btcusdt@aggTrade","data":{"e":"aggTrade","E":1767225600000,"s":"BTCUSDT","a":123,"p":"100.5","q":"2","f":1,"l":2,"T":1767225600000,"m":true}}`)
	symbol, price, qty, takerBuy, ts, ok := parseAggTrade(combined)
	if !ok || symbol != "BTCUSDT" || price != 100.5 || qty != 2 {
		t.Fatalf("combined parse: %s %v %v ok=%v", symbol, price, qty, ok)
	}
	if takerBuy {
		t.Fatal("m=true means the buyer was maker: taker sold, takerBuy must be false")
	}
	if ts.Unix() != 1767225600 {
		t.Fatalf("ts = %v", ts)
	}
	bare := []byte(`{"e":"aggTrade","s":"ETHUSDT","p":"3000","q":"1.5","T":1767225600000,"m":false}`)
	if _, _, _, tb, _, ok := parseAggTrade(bare); !ok || !tb {
		t.Fatalf("bare parse: ok=%v takerBuy=%v, want ok and taker buy", ok, tb)
	}
	if _, _, _, _, _, ok := parseAggTrade([]byte(`{"e":"kline","s":"BTCUSDT"}`)); ok {
		t.Fatal("non-aggTrade payload must not parse")
	}
	if _, _, _, _, _, ok := parseAggTrade([]byte(`not json`)); ok {
		t.Fatal("malformed payload must not parse")
	}
	// Post CM-migration payloads append "st" (symbol type) and "ps"
	// (pair symbol); the parser must tolerate the extra fields.
	migrated := []byte(`{"stream":"btcusdt@aggTrade","data":{"e":"aggTrade","E":1767225600000,"s":"BTCUSDT","a":124,"p":"101","q":"1","f":3,"l":4,"T":1767225600000,"m":false,"st":1,"ps":"BTCUSDT"}}`)
	if sym, _, _, tb, _, ok := parseAggTrade(migrated); !ok || sym != "BTCUSDT" || !tb {
		t.Fatalf("migrated payload parse: sym=%s takerBuy=%v ok=%v", sym, tb, ok)
	}
}

// The default stream URL must be the /market route: Binance's base-URL
// split means aggTrade on the legacy root endpoint connects fine but
// silently never delivers (the P13 live defect — zero buckets landed).
// Pinning the constant here turns that silent failure into a build-time
// one if anyone ever "simplifies" the URL back.
func TestDefaultAggTradeURLUsesMarketRoute(t *testing.T) {
	if DefaultAggTradeWSURL != "wss://fstream.binance.com/market/stream" {
		t.Fatalf("DefaultAggTradeWSURL = %q, want the /market combined-stream route", DefaultAggTradeWSURL)
	}
}

// A SetSymbols change deliberately closes the live connection; runOnce
// must report that as errStreamResubscribed (quiet control flow), not as
// a read failure — otherwise every pool reshuffle logs a scary
// "use of closed network connection" stream warning.
func TestCollectorResubscribeCloseIsSentinel(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	c := NewAggTradeCollector()
	c.baseURL = "ws://" + strings.TrimPrefix(srv.URL, "http://")
	c.SetSymbols([]string{"BTCUSDT"})

	type result struct {
		connectedAt time.Time
		err         error
	}
	done := make(chan result, 1)
	go func() {
		connectedAt, err := c.runOnce(context.Background(), []string{"BTCUSDT"})
		done <- result{connectedAt, err}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		connected := c.conn != nil
		c.mu.Unlock()
		if connected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("collector never connected to the test server")
		}
		time.Sleep(10 * time.Millisecond)
	}

	c.SetSymbols([]string{"ETHUSDT"}) // pool changed -> deliberate close

	select {
	case res := <-done:
		if res.connectedAt.IsZero() {
			t.Fatal("runOnce reported no connection")
		}
		if !errors.Is(res.err, errStreamResubscribed) {
			t.Fatalf("runOnce err = %v, want errStreamResubscribed", res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runOnce did not return after the deliberate close")
	}
}
