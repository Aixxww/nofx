package localdata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Trade-size tiers for the aggTrade bucket flow (USDT quote value of a
// single aggregated trade). These mirror the size-tier heuristic the
// research documented (retail < $10k, mid $10k–$100k, whale > $100k):
// they are a SIZE proxy only. A large trade is not evidence of any
// particular account class, so everything derived from these buckets is
// provenance "estimate" wherever it surfaces.
const (
	SizeTierMidMin   = 10_000.0
	SizeTierLargeMin = 100_000.0
)

// bucketKey identifies one symbol's 5-minute bucket.
type bucketKey struct {
	symbol string
	start  time.Time // bucket start, 5m aligned
}

type bucketAcc struct {
	quoteVolume   float64
	takerBuyQuote float64
	netSmall      float64
	netMid        float64
	netLarge      float64
	trades        int
}

// BucketResult is one finalized 5-minute bucket of aggTrade flow.
type BucketResult struct {
	Symbol        string
	Start         time.Time
	QuoteVolume   float64
	TakerBuyQuote float64
	NetSmall      float64 // taker net flow, trades < $10k
	NetMid        float64 // taker net flow, trades $10k-$100k
	NetLarge      float64 // taker net flow, trades > $100k
	Trades        int
}

// BucketAggregator accumulates aggTrades into per-symbol 5-minute size
// buckets. Pure and independently testable: the WebSocket collector is a
// thin shell feeding it parsed trades.
type BucketAggregator struct {
	mu      sync.Mutex
	buckets map[bucketKey]*bucketAcc
}

func NewBucketAggregator() *BucketAggregator {
	return &BucketAggregator{buckets: make(map[bucketKey]*bucketAcc)}
}

// Add folds one aggregated trade into its bucket. takerBuy is true when
// the taker side was the buyer (Binance aggTrade field m == false).
func (a *BucketAggregator) Add(symbol string, price, qty float64, takerBuy bool, ts time.Time) {
	quote := price * qty
	if quote <= 0 {
		return
	}
	start := ts.UTC().Truncate(5 * time.Minute)
	key := bucketKey{symbol: symbol, start: start}
	a.mu.Lock()
	defer a.mu.Unlock()
	acc, ok := a.buckets[key]
	if !ok {
		acc = &bucketAcc{}
		a.buckets[key] = acc
	}
	acc.quoteVolume += quote
	signed := quote
	if takerBuy {
		acc.takerBuyQuote += quote
	} else {
		signed = -quote
	}
	switch {
	case quote < SizeTierMidMin:
		acc.netSmall += signed
	case quote < SizeTierLargeMin:
		acc.netMid += signed
	default:
		acc.netLarge += signed
	}
	acc.trades++
}

// Drain removes and returns every bucket that ended at or before
// `before`, sorted by (symbol, start). Buckets still open stay buffered.
func (a *BucketAggregator) Drain(before time.Time) []BucketResult {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []BucketResult
	for key, acc := range a.buckets {
		if key.start.Add(5 * time.Minute).After(before) {
			continue
		}
		out = append(out, BucketResult{
			Symbol:        key.symbol,
			Start:         key.start,
			QuoteVolume:   acc.quoteVolume,
			TakerBuyQuote: acc.takerBuyQuote,
			NetSmall:      acc.netSmall,
			NetMid:        acc.netMid,
			NetLarge:      acc.netLarge,
			Trades:        acc.trades,
		})
		delete(a.buckets, key)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Symbol != out[j].Symbol {
			return out[i].Symbol < out[j].Symbol
		}
		return out[i].Start.Before(out[j].Start)
	})
	return out
}

// CoverageTracker records when the aggTrade stream was connected, so a
// flushed bucket can be honestly labeled complete (stream up for the
// whole bucket) or partial (any gap). Tracking starts at construction;
// buckets predating it are never "complete".
type CoverageTracker struct {
	mu        sync.Mutex
	since     time.Time
	downSince *time.Time
	gaps      [][2]time.Time // closed disconnect intervals
}

func NewCoverageTracker(start time.Time) *CoverageTracker {
	down := start // considered down until the first successful connect
	return &CoverageTracker{since: start, downSince: &down}
}

func (c *CoverageTracker) MarkConnected(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.downSince != nil {
		c.gaps = append(c.gaps, [2]time.Time{*c.downSince, at})
		c.downSince = nil
	}
}

func (c *CoverageTracker) MarkDisconnected(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.downSince == nil {
		d := at
		c.downSince = &d
	}
}

// Covers reports whether the stream was connected for the entire
// [start, end) interval.
func (c *CoverageTracker) Covers(start, end time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if start.Before(c.since) {
		return false
	}
	if c.downSince != nil && c.downSince.Before(end) {
		return false
	}
	for _, g := range c.gaps {
		if g[0].Before(end) && start.Before(g[1]) {
			return false
		}
	}
	return true
}

// aggTradeEvent is the subset of the Binance aggTrade payload we consume.
type aggTradeEvent struct {
	Symbol     string `json:"s"`
	Price      string `json:"p"`
	Quantity   string `json:"q"`
	TradeTime  int64  `json:"T"` // milliseconds
	BuyerMaker bool   `json:"m"` // true when the buyer was the maker (taker sold)
}

// parseAggTrade decodes one WebSocket message — either a combined-stream
// envelope ({"stream": ..., "data": {...}}) or a bare aggTrade object —
// into aggregator inputs. ok=false for anything else (heartbeats, other
// event types, malformed payloads).
func parseAggTrade(raw []byte) (symbol string, price, qty float64, takerBuy bool, ts time.Time, ok bool) {
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	payload := raw
	if err := json.Unmarshal(raw, &envelope); err == nil && len(envelope.Data) > 0 {
		payload = envelope.Data
	}
	var ev aggTradeEvent
	if err := json.Unmarshal(payload, &ev); err != nil || ev.Symbol == "" {
		return "", 0, 0, false, time.Time{}, false
	}
	price = parseFloat(ev.Price)
	qty = parseFloat(ev.Quantity)
	if price <= 0 || qty <= 0 || ev.TradeTime <= 0 {
		return "", 0, 0, false, time.Time{}, false
	}
	return ev.Symbol, price, qty, !ev.BuyerMaker, time.UnixMilli(ev.TradeTime).UTC(), true
}

// DefaultAggTradeWSURL is the Binance USD-M futures combined-stream
// endpoint for MARKET streams. Binance split the fstream base URL into
// routed paths (/public, /market, /private — "Important WebSocket Change
// Notice: Base URL Split & Migration"): aggTrade is a market stream, and
// on the legacy root endpoint (wss://fstream.binance.com/stream) only
// /public streams (bookTicker, depth) are delivered — market streams are
// silently never pushed, with no error at handshake or subscribe time.
// That is exactly how the P11 deployment failed: the connection stayed
// up, only server pings arrived, every read hit the 3-minute deadline,
// and zero buckets ever landed. Verified live from LightVela on
// 2026-12-05 with a raw WebSocket probe: legacy URL → 0 data frames for
// btcusdt@aggTrade and ethusdt@aggTrade (bookTicker flooded on the same
// connection style); this /market URL → ~100 aggTrade msgs/s for two
// symbols. Legacy URLs are scheduled for decommission on 2026-04-23.
const DefaultAggTradeWSURL = "wss://fstream.binance.com/market/stream"

// AggTradeCollector maintains one combined aggTrade WebSocket connection
// for the current pool symbols and feeds the BucketAggregator. It is a
// best-effort auxiliary source: when the stream is unreachable (e.g.
// restricted egress) it backs off and retries quietly, and the flow table
// simply has no bucket fields — readers see nulls, never fabricated zeros.
type AggTradeCollector struct {
	agg      *BucketAggregator
	coverage *CoverageTracker
	baseURL  string
	dialer   *websocket.Dialer

	mu      sync.Mutex
	symbols []string
	conn    *websocket.Conn
	// gen increments every time the live connection is deliberately
	// closed for a redial (the SetSymbols fallback when a dynamic
	// subscribe write fails), so runOnce can tell an intentional close
	// apart from a genuine stream failure.
	gen int
	// writeMu serializes our control-message writes (SUBSCRIBE /
	// UNSUBSCRIBE). The read loop never writes application frames;
	// gorilla's pong replies go through WriteControl, which is safe to
	// call concurrently with writes.
	writeMu  sync.Mutex
	streamID int
}

// errStreamResubscribed marks a connection ended by SetSymbols closing
// it on purpose (pool membership changed). It is a control-flow signal,
// not a failure: Run neither logs it as a stream warning nor backs off
// for it.
var errStreamResubscribed = errors.New("aggTrade stream closed for resubscribe")

// NewAggTradeCollector builds a collector over a fresh aggregator and
// coverage tracker.
func NewAggTradeCollector() *AggTradeCollector {
	return &AggTradeCollector{
		agg:      NewBucketAggregator(),
		coverage: NewCoverageTracker(time.Now().UTC()),
		baseURL:  DefaultAggTradeWSURL,
		dialer:   websocket.DefaultDialer,
	}
}

// Aggregator exposes the bucket accumulator (service flush path).
func (c *AggTradeCollector) Aggregator() *BucketAggregator { return c.agg }

// Coverage exposes the connection coverage tracker (completeness flags).
func (c *AggTradeCollector) Coverage() *CoverageTracker { return c.coverage }

// SetSymbols updates the subscribed symbol set. When the set changes
// while connected, the delta is applied to the live connection with
// SUBSCRIBE / UNSUBSCRIBE control messages — the connection (and thus
// the coverage record) survives a pool reshuffle, so buckets spanning
// the change can still be complete. Only if a control write fails does
// it fall back to closing the connection for a full redial.
func (c *AggTradeCollector) SetSymbols(symbols []string) {
	sorted := make([]string, len(symbols))
	copy(sorted, symbols)
	sort.Strings(sorted)
	c.mu.Lock()
	old := c.symbols
	c.symbols = sorted
	conn := c.conn
	c.mu.Unlock()
	if conn == nil || strings.Join(sorted, ",") == strings.Join(old, ",") {
		return
	}
	added, removed := streamDelta(old, sorted)
	if err := c.sendControl(conn, added, removed); err != nil {
		log.Printf("⚠️ local flow stats: aggTrade resubscribe: %v (falling back to redial)", err)
		c.closeForRedial(conn)
	}
}

// streamDelta returns the stream names to subscribe and to unsubscribe
// when moving from oldSymbols to newSymbols (both sorted, uppercase
// symbols; stream names are lowercase "<symbol>@aggTrade").
func streamDelta(oldSymbols, newSymbols []string) (added, removed []string) {
	inNew := make(map[string]bool, len(newSymbols))
	for _, s := range newSymbols {
		inNew[s] = true
	}
	inOld := make(map[string]bool, len(oldSymbols))
	for _, s := range oldSymbols {
		inOld[s] = true
	}
	for _, s := range newSymbols {
		if !inOld[s] {
			added = append(added, strings.ToLower(s)+"@aggTrade")
		}
	}
	for _, s := range oldSymbols {
		if !inNew[s] {
			removed = append(removed, strings.ToLower(s)+"@aggTrade")
		}
	}
	return added, removed
}

// wsControlMessage is a Binance combined-stream control request.
type wsControlMessage struct {
	Method string   `json:"method"`
	Params []string `json:"params"`
	ID     int      `json:"id"`
}

// sendControl writes the SUBSCRIBE / UNSUBSCRIBE requests for a symbol
// delta on the live connection. Responses ({"result":null,"id":...})
// are consumed and ignored by the read loop's parser.
func (c *AggTradeCollector) sendControl(conn *websocket.Conn, added, removed []string) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	for _, req := range []struct {
		method string
		params []string
	}{
		{"SUBSCRIBE", added},
		{"UNSUBSCRIBE", removed},
	} {
		if len(req.params) == 0 {
			continue
		}
		c.mu.Lock()
		c.streamID++
		id := c.streamID
		c.mu.Unlock()
		if err := conn.WriteJSON(wsControlMessage{Method: req.method, Params: req.params, ID: id}); err != nil {
			return fmt.Errorf("%s %v: %w", req.method, req.params, err)
		}
	}
	return nil
}

// closeForRedial deliberately closes conn (if it is still the live one)
// and bumps the generation so runOnce reports errStreamResubscribed
// instead of a read failure.
func (c *AggTradeCollector) closeForRedial(conn *websocket.Conn) {
	c.mu.Lock()
	if c.conn == conn {
		c.gen++
	}
	c.mu.Unlock()
	_ = conn.Close()
}

func (c *AggTradeCollector) currentSymbols() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.symbols))
	copy(out, c.symbols)
	return out
}

// Run maintains the stream until ctx is cancelled: dial, read until
// failure, mark the coverage gap, back off (1s doubling to 60s), repeat.
// With no symbols configured it idles, checking periodically.
func (c *AggTradeCollector) Run(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		symbols := c.currentSymbols()
		if len(symbols) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		connectedAt, err := c.runOnce(ctx, symbols)
		if !connectedAt.IsZero() {
			c.coverage.MarkDisconnected(time.Now().UTC())
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil && !errors.Is(err, errStreamResubscribed) {
			log.Printf("⚠️ local flow stats: aggTrade stream: %v (retry in %s)", err, backoff)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if connectedAt.IsZero() {
			// Never got up: keep backing off. A healthy session resets it.
			backoff = min(backoff*2, 60*time.Second)
		} else {
			backoff = time.Second
		}
	}
}

// runOnce dials the combined stream and reads until the connection fails
// or ctx is cancelled. Returns the connect time (zero when dial failed).
func (c *AggTradeCollector) runOnce(ctx context.Context, symbols []string) (time.Time, error) {
	streams := make([]string, len(symbols))
	for i, s := range symbols {
		streams[i] = strings.ToLower(s) + "@aggTrade"
	}
	url := c.baseURL + "?streams=" + strings.Join(streams, "/")
	conn, _, err := c.dialer.DialContext(ctx, url, nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("dial: %w", err)
	}
	connectedAt := time.Now().UTC()
	c.coverage.MarkConnected(connectedAt)
	c.mu.Lock()
	c.conn = conn
	genAtDial := c.gen
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		c.mu.Unlock()
		_ = conn.Close()
	}()

	// Close the connection when the context ends so ReadMessage unblocks.
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopWatch:
		}
	}()

	for {
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Minute))
		_, raw, err := conn.ReadMessage()
		if err != nil {
			c.mu.Lock()
			resubscribed := c.gen != genAtDial
			c.mu.Unlock()
			if resubscribed {
				return connectedAt, errStreamResubscribed
			}
			return connectedAt, fmt.Errorf("read: %w", err)
		}
		if symbol, price, qty, takerBuy, ts, ok := parseAggTrade(raw); ok {
			c.agg.Add(symbol, price, qty, takerBuy, ts)
		}
	}
}
