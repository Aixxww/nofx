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
	firstTrade    time.Time
	lastTrade     time.Time
	outOfOrder    bool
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
	FirstTrade    time.Time
	InOrder       bool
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
	t := ts.UTC()
	if acc.firstTrade.IsZero() {
		acc.firstTrade = t
	} else if t.Before(acc.lastTrade) {
		acc.outOfOrder = true
	}
	if t.After(acc.lastTrade) {
		acc.lastTrade = t
	}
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
			FirstTrade:    acc.firstTrade,
			InOrder:       !acc.outOfOrder,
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

// CoverageTracker (aliased as SymbolCoverageTracker) records both WebSocket
// connection uptime and per-symbol subscription intervals, so a flushed 5m
// bucket can be honestly labeled complete (stream connected AND symbol
// subscribed across the entire [start, end) bucket) or partial (mid-bucket
// subscribe/unsubscribe or disconnect gap). Tracking starts at construction;
// buckets predating it are never "complete".
type CoverageTracker struct {
	mu          sync.Mutex
	since       time.Time
	downSince   *time.Time
	connUpSince *time.Time
	gaps        [][2]time.Time            // closed connection-down intervals
	symUpSince  map[string]time.Time      // active per-symbol subscription start on live conn
	symSpans    map[string][][2]time.Time // closed [subAt, unsubOrDiscAt) intervals
}

// SymbolCoverageTracker aliases CoverageTracker (design §6.2).
type SymbolCoverageTracker = CoverageTracker

func NewCoverageTracker(start time.Time) *CoverageTracker {
	down := start.UTC() // considered down until the first successful connect
	return &CoverageTracker{
		since:      down,
		downSince:  &down,
		symUpSince: make(map[string]time.Time),
		symSpans:   make(map[string][][2]time.Time),
	}
}

func NewSymbolCoverageTracker(start time.Time) *SymbolCoverageTracker {
	return NewCoverageTracker(start)
}

func normalizeTrackSymbol(sym string) string {
	return strings.ToUpper(strings.TrimSpace(sym))
}

func (c *CoverageTracker) MarkConnected(at time.Time) {
	c.MarkConnectedSymbols(at, nil)
}

// MarkConnectedSymbols records a live WS dial completion at `at` with initial
// URL-subscribed `symbols`.
func (c *CoverageTracker) MarkConnectedSymbols(at time.Time, symbols []string) {
	at = at.UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.downSince != nil {
		c.gaps = append(c.gaps, [2]time.Time{*c.downSince, at})
		c.downSince = nil
	}
	for sym, subAt := range c.symUpSince {
		if at.After(subAt) {
			c.appendSymSpanLocked(sym, subAt, at)
		}
		delete(c.symUpSince, sym)
	}
	up := at
	c.connUpSince = &up
	for _, raw := range symbols {
		if sym := normalizeTrackSymbol(raw); sym != "" {
			c.symUpSince[sym] = at
		}
	}
}

// MarkSubscribed records live SUBSCRIBE completion at `at` for added symbols.
// No-op if the connection is currently disconnected.
func (c *CoverageTracker) MarkSubscribed(at time.Time, symbols []string) {
	at = at.UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.connUpSince == nil {
		return
	}
	for _, raw := range symbols {
		sym := normalizeTrackSymbol(raw)
		if sym == "" {
			continue
		}
		if _, exists := c.symUpSince[sym]; !exists {
			c.symUpSince[sym] = at
		}
	}
}

// MarkUnsubscribed closes the active subscription span at `at` for removed
// symbols prior to sending UNSUBSCRIBE frames.
func (c *CoverageTracker) MarkUnsubscribed(at time.Time, symbols []string) {
	at = at.UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, raw := range symbols {
		sym := normalizeTrackSymbol(raw)
		if subAt, ok := c.symUpSince[sym]; ok {
			if at.After(subAt) {
				c.appendSymSpanLocked(sym, subAt, at)
			}
			delete(c.symUpSince, sym)
		}
	}
}

func (c *CoverageTracker) MarkDisconnected(at time.Time) {
	at = at.UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.downSince == nil {
		d := at
		c.downSince = &d
	}
	c.connUpSince = nil
	for sym, subAt := range c.symUpSince {
		if at.After(subAt) {
			c.appendSymSpanLocked(sym, subAt, at)
		}
		delete(c.symUpSince, sym)
	}
}

func (c *CoverageTracker) appendSymSpanLocked(sym string, start, end time.Time) {
	if !end.After(start) {
		return
	}
	spans := c.symSpans[sym]
	if n := len(spans); n > 0 && !start.After(spans[n-1][1]) {
		if end.After(spans[n-1][1]) {
			spans[n-1][1] = end
		}
		c.symSpans[sym] = spans
		return
	}
	c.symSpans[sym] = append(spans, [2]time.Time{start, end})
}

// Covers reports whether the WebSocket connection was up for the entire
// [start, end) interval (connection-level check preserved for pool mode).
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

const boundarySubscribeGrace = 500 * time.Millisecond

// CoversSymbol reports whether `symbol` was continuously subscribed on an
// open WebSocket connection across the entire [start, end) interval (§6.2).
func (c *CoverageTracker) CoversSymbol(symbol string, start, end time.Time) bool {
	return c.coversSymbol(symbol, start, end, time.Time{}, true)
}

// CoversSymbolInOrder is CoversSymbol with an additional in-order check on the
// first trade when the 500ms post-boundary subscribe grace is used.
func (c *CoverageTracker) CoversSymbolInOrder(symbol string, start, end, firstTrade time.Time, inOrder bool) bool {
	return c.coversSymbol(symbol, start, end, firstTrade, inOrder)
}

func (c *CoverageTracker) coversSymbol(symbol string, start, end, firstTrade time.Time, inOrder bool) bool {
	start, end = start.UTC(), end.UTC()
	if !end.After(start) {
		return false
	}
	sym := normalizeTrackSymbol(symbol)
	c.mu.Lock()
	defer c.mu.Unlock()
	if start.Before(c.since) {
		return false
	}
	subStartAllowed := func(subAt time.Time) bool {
		if !subAt.After(start) {
			return true
		}
		if subAt.Sub(start) > boundarySubscribeGrace {
			return false
		}
		if !inOrder {
			return false
		}
		if !firstTrade.IsZero() && firstTrade.UTC().Before(subAt) {
			return false
		}
		return true
	}
	if c.connUpSince != nil && subStartAllowed(*c.connUpSince) {
		if subAt, ok := c.symUpSince[sym]; ok && subStartAllowed(subAt) {
			return true
		}
	}
	for _, sp := range c.symSpans[sym] {
		if subStartAllowed(sp[0]) && !end.After(sp[1]) {
			return true
		}
	}
	return false
}

// TouchedSymbol reports whether `symbol` was subscribed on an open WebSocket
// connection for any positive duration overlapping [start, end). Used to
// distinguish Scenario B (partial observation -> bucket_complete=false) from
// Scenario C (never subscribed / WS down entire bucket -> NULL).
func (c *CoverageTracker) TouchedSymbol(symbol string, start, end time.Time) bool {
	start, end = start.UTC(), end.UTC()
	if !end.After(start) {
		return false
	}
	sym := normalizeTrackSymbol(symbol)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.connUpSince != nil && c.connUpSince.Before(end) {
		if subAt, ok := c.symUpSince[sym]; ok && subAt.Before(end) {
			return true
		}
	}
	for _, sp := range c.symSpans[sym] {
		if sp[0].Before(end) && start.Before(sp[1]) {
			return true
		}
	}
	return false
}

// TrackedSymbols returns all symbols (sorted ascending) that had any active
// subscription overlap with [start, end).
func (c *CoverageTracker) TrackedSymbols(start, end time.Time) []string {
	start, end = start.UTC(), end.UTC()
	if !end.After(start) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := make(map[string]bool)
	if c.connUpSince != nil && c.connUpSince.Before(end) {
		for sym, subAt := range c.symUpSince {
			if subAt.Before(end) {
				seen[sym] = true
			}
		}
	}
	for sym, spans := range c.symSpans {
		if seen[sym] {
			continue
		}
		for _, sp := range spans {
			if sp[0].Before(end) && start.Before(sp[1]) {
				seen[sym] = true
				break
			}
		}
	}
	out := make([]string, 0, len(seen))
	for sym := range seen {
		out = append(out, sym)
	}
	sort.Strings(out)
	return out
}

// Prune discards closed connection gaps and per-symbol subscription spans
// ending at or before `cutoff`, bounding memory across multi-month uptime.
func (c *CoverageTracker) Prune(cutoff time.Time) {
	cutoff = cutoff.UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	keptGaps := c.gaps[:0]
	for _, g := range c.gaps {
		if g[1].After(cutoff) {
			keptGaps = append(keptGaps, g)
		}
	}
	c.gaps = keptGaps

	for sym, spans := range c.symSpans {
		var kept [][2]time.Time
		for _, sp := range spans {
			if sp[1].After(cutoff) {
				kept = append(kept, sp)
			}
		}
		if len(kept) == 0 {
			delete(c.symSpans, sym)
		} else {
			c.symSpans[sym] = kept
		}
	}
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
const (
	// wsLargeUniverseThreshold triggers chunked post-dial SUBSCRIBE batching
	// so URL query strings never exceed proxy limits (§6.2).
	wsLargeUniverseThreshold  = 150
	wsSubscribeChunkSize      = 100
	defaultWSControlBatchPace = 110 * time.Millisecond // <= 9 msg/s < Binance 10 msg/s cap
)

type AggTradeCollector struct {
	agg               *BucketAggregator
	coverage          *CoverageTracker
	baseURL           string
	dialer            *websocket.Dialer
	controlBatchDelay time.Duration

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
		agg:               NewBucketAggregator(),
		coverage:          NewCoverageTracker(time.Now().UTC()),
		baseURL:           DefaultAggTradeWSURL,
		dialer:            websocket.DefaultDialer,
		controlBatchDelay: defaultWSControlBatchPace,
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

func streamToSymbol(stream string) string {
	s := strings.TrimSuffix(stream, "@aggTrade")
	return strings.ToUpper(strings.TrimSpace(s))
}

func streamsToSymbols(streams []string) []string {
	out := make([]string, 0, len(streams))
	for _, st := range streams {
		if sym := streamToSymbol(st); sym != "" {
			out = append(out, sym)
		}
	}
	return out
}

// sendControl writes SUBSCRIBE / UNSUBSCRIBE requests for a symbol delta on the
// live connection in chunks of <= 100 streams spaced by controlBatchDelay
// (<= 5 control msgs/s << Binance's 10 msgs/s limit), updating per-symbol
// coverage timestamps before UNSUBSCRIBE and after each SUBSCRIBE chunk succeeds.
// Responses ({"result":null,"id":...}) are consumed and ignored by the read loop.
func (c *AggTradeCollector) sendControl(conn *websocket.Conn, added, removed []string) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	sentMsgs := 0
	pace := func() {
		if sentMsgs > 0 && c.controlBatchDelay > 0 {
			time.Sleep(c.controlBatchDelay)
		}
	}

	// Close per-symbol coverage BEFORE sending UNSUBSCRIBE frames (§6.2).
	for start := 0; start < len(removed); start += wsSubscribeChunkSize {
		end := min(start+wsSubscribeChunkSize, len(removed))
		chunk := removed[start:end]
		c.coverage.MarkUnsubscribed(time.Now().UTC(), streamsToSymbols(chunk))
		pace()
		c.mu.Lock()
		c.streamID++
		id := c.streamID
		c.mu.Unlock()
		if err := conn.WriteJSON(wsControlMessage{Method: "UNSUBSCRIBE", Params: chunk, ID: id}); err != nil {
			return fmt.Errorf("UNSUBSCRIBE %v: %w", chunk, err)
		}
		sentMsgs++
	}

	// Open per-symbol coverage AFTER each SUBSCRIBE chunk write returns nil (§6.2).
	for start := 0; start < len(added); start += wsSubscribeChunkSize {
		end := min(start+wsSubscribeChunkSize, len(added))
		chunk := added[start:end]
		pace()
		c.mu.Lock()
		c.streamID++
		id := c.streamID
		c.mu.Unlock()
		if err := conn.WriteJSON(wsControlMessage{Method: "SUBSCRIBE", Params: chunk, ID: id}); err != nil {
			return fmt.Errorf("SUBSCRIBE %v: %w", chunk, err)
		}
		c.coverage.MarkSubscribed(time.Now().UTC(), streamsToSymbols(chunk))
		sentMsgs++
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

// nextMidBucketRedial schedules a proactive pre-24h redial at a mid-bucket
// HH:MM:30 UTC instant (2.5m away from surrounding :00 5m boundaries) so
// Binance's 24h forced WebSocket disconnect never hits a bucket boundary.
func nextMidBucketRedial(connectedAt time.Time) time.Time {
	target := connectedAt.UTC().Add(23*time.Hour + 50*time.Minute)
	mid := target.Truncate(5*time.Minute).Add(2*time.Minute + 30*time.Second)
	if !mid.After(target) {
		mid = mid.Add(5 * time.Minute)
	}
	return mid
}

// runOnce dials the combined stream and reads until the connection fails
// or ctx is cancelled. For large universes (>150 symbols), dials the first
// 100 streams in the URL and subscribes the remainder in 100-stream chunks
// immediately on connect (§6.2), scheduling a proactive mid-bucket 24h redial.
// Returns the connect time (zero when dial failed).
func (c *AggTradeCollector) runOnce(ctx context.Context, symbols []string) (time.Time, error) {
	initialSyms := symbols
	if len(initialSyms) > wsLargeUniverseThreshold {
		initialSyms = symbols[:wsSubscribeChunkSize]
	}
	streams := make([]string, len(initialSyms))
	for i, s := range initialSyms {
		streams[i] = strings.ToLower(s) + "@aggTrade"
	}
	url := c.baseURL + "?streams=" + strings.Join(streams, "/")
	conn, _, err := c.dialer.DialContext(ctx, url, nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("dial: %w", err)
	}
	connectedAt := time.Now().UTC()
	c.coverage.MarkConnectedSymbols(connectedAt, initialSyms)
	c.mu.Lock()
	c.conn = conn
	genAtDial := c.gen
	targetSyms := make([]string, len(c.symbols))
	copy(targetSyms, c.symbols)
	c.mu.Unlock()
	if len(targetSyms) == 0 {
		// Direct runOnce callers in tests may pass symbols without SetSymbols.
		targetSyms = symbols
	}
	defer func() {
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		c.mu.Unlock()
		_ = conn.Close()
	}()

	// Reconcile remaining >150 chunks (or any concurrent SetSymbols delta during dial).
	if added, removed := streamDelta(initialSyms, targetSyms); len(added) > 0 || len(removed) > 0 {
		if err := c.sendControl(conn, added, removed); err != nil {
			return connectedAt, fmt.Errorf("initial chunked subscribe: %w", err)
		}
	}

	// Close the connection on context cancellation or proactive mid-bucket 24h redial.
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	redialTimer := time.NewTimer(time.Until(nextMidBucketRedial(connectedAt)))
	defer redialTimer.Stop()
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-redialTimer.C:
			c.closeForRedial(conn)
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
