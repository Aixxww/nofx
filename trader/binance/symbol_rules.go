package binance

// P2-T1 (MF-34 / MF-35 / C-OPT1 / C-OPT4): per-trader 1-hour exchangeInfo
// symbol-filter cache, leverage cache seeded from the /fapi/v2/account
// snapshot, and a binancegate weight-tracking RoundTripper so signed
// order/account bursts coordinate with localdata's 1m IP weight ceiling.

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"nofx/market/binancegate"

	"github.com/adshao/go-binance/v2/futures"
)

// symbolRulesTTL is how long a parsed exchangeInfo snapshot is trusted.
const symbolRulesTTL = 1 * time.Hour

// symbolRules holds the trading filters parsed once per exchangeInfo fetch.
type symbolRules struct {
	tickSize     float64
	tickText     string
	pricePrec    int
	stepSize     float64
	stepText     string
	qtyPrec      int
	minNotional  float64 // 0 when the MIN_NOTIONAL filter is absent
	hasTick      bool
	hasStep      bool
	hasNotional  bool
	priceTickErr string // non-empty when PRICE_FILTER exists but is invalid
	stepErr      string // non-empty when LOT_SIZE exists but is invalid
}

// symbolRulesCache is a mutex-guarded snapshot of all symbols' filters.
// The zero value is ready to use.
type symbolRulesCache struct {
	mu        sync.Mutex
	rules     map[string]symbolRules
	fetchedAt time.Time
	// now is injectable for tests; nil means time.Now.
	now func() time.Time
}

func (c *symbolRulesCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// invalidate forces the next lookup to re-fetch exchangeInfo.
func (c *symbolRulesCache) invalidate() {
	c.mu.Lock()
	c.rules = nil
	c.fetchedAt = time.Time{}
	c.mu.Unlock()
}

// symbolRulesFor returns the cached filters for symbol, fetching
// exchangeInfo at most once per TTL (and once more on a cache miss for an
// unknown symbol so newly listed contracts resolve without waiting an hour).
func (t *FuturesTrader) symbolRulesFor(symbol string) (symbolRules, error) {
	c := &t.rulesCache
	c.mu.Lock()
	defer c.mu.Unlock()
	fresh := c.rules != nil && c.clock().Sub(c.fetchedAt) < symbolRulesTTL
	if fresh {
		if r, ok := c.rules[symbol]; ok {
			return r, nil
		}
		// Unknown symbol in a fresh snapshot: allow one refresh at most
		// once per minute so a typo cannot hammer exchangeInfo (weight 1).
		if c.clock().Sub(c.fetchedAt) < time.Minute {
			return symbolRules{}, fmt.Errorf("trading rules not found for symbol %s", symbol)
		}
	}
	if err := t.refreshSymbolRulesLocked(); err != nil {
		return symbolRules{}, err
	}
	if r, ok := c.rules[symbol]; ok {
		return r, nil
	}
	return symbolRules{}, fmt.Errorf("trading rules not found for symbol %s", symbol)
}

// refreshSymbolRulesLocked fetches exchangeInfo and rebuilds the snapshot.
// Caller holds t.rulesCache.mu.
func (t *FuturesTrader) refreshSymbolRulesLocked() error {
	if t == nil || t.client == nil {
		return fmt.Errorf("binance futures client is not initialized")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	info, err := t.client.NewExchangeInfoService().Do(ctx)
	if err != nil {
		return fmt.Errorf("failed to get trading rules: %w", err)
	}
	rules := make(map[string]symbolRules, len(info.Symbols))
	for _, s := range info.Symbols {
		rules[s.Symbol] = parseSymbolFilters(s.Filters)
	}
	c := &t.rulesCache
	c.rules = rules
	c.fetchedAt = c.clock()
	return nil
}

// RefreshSymbolRules drops the cached exchangeInfo snapshot so the next
// lookup re-fetches it (used before a protective-order retry).
func (t *FuturesTrader) RefreshSymbolRules() {
	if t == nil {
		return
	}
	t.rulesCache.invalidate()
}

func filterString(f map[string]interface{}, key string) string {
	switch v := f[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return ""
	}
}

func parseSymbolFilters(filters []map[string]interface{}) symbolRules {
	var r symbolRules
	for _, f := range filters {
		switch filterString(f, "filterType") {
		case "PRICE_FILTER":
			txt := filterString(f, "tickSize")
			v, err := strconv.ParseFloat(txt, 64)
			if err != nil || v <= 0 {
				r.priceTickErr = fmt.Sprintf("invalid tick size %q", txt)
				continue
			}
			r.tickSize, r.tickText, r.pricePrec, r.hasTick = v, txt, calculatePrecision(txt), true
		case "LOT_SIZE":
			txt := filterString(f, "stepSize")
			v, err := strconv.ParseFloat(txt, 64)
			if err != nil || v <= 0 {
				r.stepErr = fmt.Sprintf("invalid step size %q", txt)
				continue
			}
			r.stepSize, r.stepText, r.qtyPrec, r.hasStep = v, txt, calculatePrecision(txt), true
		case "MIN_NOTIONAL":
			// USD-M futures uses "notional"; spot-style payloads use "minNotional".
			txt := filterString(f, "notional")
			if txt == "" {
				txt = filterString(f, "minNotional")
			}
			if v, err := strconv.ParseFloat(txt, 64); err == nil && v > 0 {
				r.minNotional, r.hasNotional = v, true
			}
		}
	}
	return r
}

// floorToStep floors quantity onto an exact multiple of stepText using
// exact rational arithmetic (so non-power-of-10 steps such as "0.5" or
// "0.25" floor correctly: 1.89 / 0.5 -> "1.5"). The result is formatted
// with the step's decimal precision.
func floorToStep(quantity float64, stepText string, prec int) (string, float64, error) {
	step, ok := new(big.Rat).SetString(stepText)
	if !ok || step.Sign() <= 0 {
		return "", 0, fmt.Errorf("invalid step size %q", stepText)
	}
	// Absorb float noise (e.g. 0.30000000000000004 / 0.1) before flooring,
	// using 12 significant decimal places of the input.
	qText := strconv.FormatFloat(quantity, 'f', 12, 64)
	q, ok := new(big.Rat).SetString(qText)
	if !ok {
		return "", 0, fmt.Errorf("invalid quantity %v", quantity)
	}
	ratio := new(big.Rat).Quo(q, step)
	n := new(big.Int).Quo(ratio.Num(), ratio.Denom()) // floor for positive values
	floored := new(big.Rat).Mul(new(big.Rat).SetInt(n), step)
	formatted := floored.FloatString(prec)
	parsed, err := strconv.ParseFloat(formatted, 64)
	if err != nil || math.IsNaN(parsed) {
		return "", 0, fmt.Errorf("invalid quantized quantity %q", formatted)
	}
	return formatted, parsed, nil
}

// --- leverage cache (C-OPT4) ---

// leverageCacheGet returns the cached leverage for symbol (0 if unknown).
func (t *FuturesTrader) leverageCacheGet(symbol string) int {
	t.leverageMu.Lock()
	defer t.leverageMu.Unlock()
	return t.leverageCache[symbol]
}

func (t *FuturesTrader) leverageCacheSet(symbol string, leverage int) {
	if leverage <= 0 {
		return
	}
	t.leverageMu.Lock()
	if t.leverageCache == nil {
		t.leverageCache = make(map[string]int)
	}
	t.leverageCache[symbol] = leverage
	t.leverageMu.Unlock()
}

// seedLeverageCache records every symbol's leverage from an account
// snapshot, including flat (positionAmt == 0) symbols.
func (t *FuturesTrader) seedLeverageCache(levels map[string]int) {
	if len(levels) == 0 {
		return
	}
	t.leverageMu.Lock()
	if t.leverageCache == nil {
		t.leverageCache = make(map[string]int, len(levels))
	}
	for s, l := range levels {
		if l > 0 {
			t.leverageCache[s] = l
		}
	}
	t.leverageMu.Unlock()
}

// seedLeverageFromAccount extracts every symbol's leverage (including
// flat positionAmt == 0 symbols) from a /fapi/v2/account payload so the
// next SetLeverage for an unchanged symbol costs zero REST calls (C-OPT4).
func (t *FuturesTrader) seedLeverageFromAccount(positions []*futures.AccountPosition) {
	levels := make(map[string]int, len(positions))
	for _, p := range positions {
		if p == nil || p.Symbol == "" {
			continue
		}
		l, err := strconv.Atoi(strings.TrimSpace(p.Leverage))
		if err != nil || l <= 0 {
			continue
		}
		levels[p.Symbol] = l
	}
	t.seedLeverageCache(levels)
}

// --- binancegate weight-tracking transport (C-OPT1) ---

// gateRoundTripper feeds X-MBX-USED-WEIGHT-1M headers and 418/429
// responses from signed futures calls into the shared binancegate so the
// localdata scheduler throttles before the IP weight ceiling. It never
// blocks or rejects order traffic itself: protective orders must still be
// able to reach the exchange during a market-data soft throttle.
type gateRoundTripper struct {
	base http.RoundTripper
	gate *binancegate.Gate
}

func (g *gateRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := g.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil || resp == nil || g.gate == nil {
		return resp, err
	}
	now := time.Now()
	path := ""
	if req.URL != nil {
		path = req.URL.Path
	}
	switch {
	case resp.StatusCode == http.StatusTeapot:
		// IP ban is IP-wide: localdata must stop too.
		g.gate.Record418(now, path, resp.Header, "")
	case resp.StatusCode == http.StatusTooManyRequests && !isOrderRatePath(path):
		// Request-weight 429 (not the per-account order-count limit).
		g.gate.Record429(now, path, resp.Header, "")
	default:
		g.gate.ObserveHeaders(now, resp.Header)
	}
	return resp, nil
}

// isOrderRatePath reports order-placement endpoints whose 429s reflect the
// per-account order-count limit rather than the shared IP weight budget.
func isOrderRatePath(path string) bool {
	return strings.HasSuffix(path, "/order") || strings.HasSuffix(path, "/batchOrders") ||
		strings.HasSuffix(path, "/algoOrder")
}

// newGatedHTTPClient builds the FuturesTrader HTTP client with the shared
// binancegate transport attached.
func newGatedHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: &gateRoundTripper{base: http.DefaultTransport, gate: binancegate.Shared()},
	}
}
