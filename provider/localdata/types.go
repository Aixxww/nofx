// Package localdata is the local, self-hosted replacement for the deleted
// NofxOS upstream data API (provider/nofxos, removed in P6).
//
// A background service periodically snapshots Binance USD-M futures PUBLIC
// endpoints (no API key, no payment) into the main database, scores every
// USDT perpetual locally, and this package serves the resulting AI500 pool
// plus OI / price rankings and per-coin quant data in exactly the shapes
// the strategy engine and planning API consumed from the upstream client.
//
// One upstream dataset has no public-API equivalent: institution/personal
// fund flow (NetFlow). Binance does not publish flow split by trader class,
// so NetFlow reads return ErrNetFlowUnavailable instead of fabricated data;
// callers already degrade to "no data" on error.
//
// P11 adds the free substitute stack for that gap (see
// NETFLOW-ALTERNATIVES.md) under a separate, provenance-labeled surface —
// QuantData.Flow / CoinFlowData: exchange-published statistics (official),
// kline-derived taker order flow (computed), and aggTrade size-bucket flow
// (estimate). The institution/personal NetFlow shapes above remain
// unpopulated; nothing in the flow stack claims account identity.
package localdata

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNetFlowUnavailable reports that institution/personal fund-flow data
// cannot be derived from public Binance endpoints.
var ErrNetFlowUnavailable = errors.New("netflow data is not available from public Binance endpoints (no institution/personal flow split is published)")

// ErrNoSnapshot reports that no local snapshot exists yet for a request.
var ErrNoSnapshot = errors.New("no local market snapshot available yet")

// Language represents the language for formatting output
type Language string

const (
	LangChinese Language = "zh-CN"
	LangEnglish Language = "en-US"
)

// NormalizeSymbol normalizes coin symbol to XXXUSDT format
func NormalizeSymbol(symbol string) string {
	symbol = strings.TrimSpace(symbol)
	symbol = strings.ToUpper(symbol)
	if !strings.HasSuffix(symbol, "USDT") {
		symbol = symbol + "USDT"
	}
	return symbol
}

// formatValue formats a numeric value with sign and appropriate suffix
func formatValue(v float64) string {
	sign := "+"
	if v < 0 {
		sign = ""
	}
	absV := v
	if absV < 0 {
		absV = -absV
	}
	if absV >= 1e9 {
		return fmt.Sprintf("%s%.2fB", sign, v/1e9)
	} else if absV >= 1e6 {
		return fmt.Sprintf("%s%.2fM", sign, v/1e6)
	} else if absV >= 1e3 {
		return fmt.Sprintf("%s%.2fK", sign, v/1e3)
	}
	return fmt.Sprintf("%s%.2f", sign, v)
}

// ---------------------------------------------------------------------------
// AI500 board
// ---------------------------------------------------------------------------

// CoinData represents one AI500 board entry. Field semantics mirror the
// deleted upstream feed: Score is the current composite score (0-100,
// computed locally — see scoring.go), StartTime/StartPrice mark when the
// coin joined the board, MaxScore/MaxPrice are tenure highs, and
// IncreasePercent is the price change since StartTime (already x100).
type CoinData struct {
	Pair            string  `json:"pair"`             // Trading pair symbol (e.g.: BTCUSDT)
	Score           float64 `json:"score"`            // Current score (0-100)
	StartTime       int64   `json:"start_time"`       // Start time (Unix timestamp)
	StartPrice      float64 `json:"start_price"`      // Start price
	LastScore       float64 `json:"last_score"`       // Previous computation's score
	MaxScore        float64 `json:"max_score"`        // Highest score during board tenure
	MaxPrice        float64 `json:"max_price"`        // Highest price during board tenure
	IncreasePercent float64 `json:"increase_percent"` // Increase percentage (already x100)
	IsAvailable     bool    `json:"-"`                // Whether tradable (internal use)
}

// AI500Response is the board envelope the planning API marshals.
type AI500Response struct {
	Success bool `json:"success"`
	Data    struct {
		Coins []CoinData `json:"coins"`
		Count int        `json:"count"`
	} `json:"data"`
}

// ---------------------------------------------------------------------------
// Open interest ranking
// ---------------------------------------------------------------------------

// OIPosition represents open interest data for a single coin
type OIPosition struct {
	Symbol            string  `json:"symbol"`
	Rank              int     `json:"rank"`
	Price             float64 `json:"price"`
	CurrentOI         float64 `json:"current_oi"`
	OIDelta           float64 `json:"oi_delta"`
	OIDeltaPercent    float64 `json:"oi_delta_percent"`    // Already x100 (5.0 = 5%)
	OIDeltaValue      float64 `json:"oi_delta_value"`      // USDT value
	PriceDeltaPercent float64 `json:"price_delta_percent"` // Already x100 (5.0 = 5%)
	NetLong           float64 `json:"net_long"`            // Not published per-coin by Binance public API; always 0 locally
	NetShort          float64 `json:"net_short"`           // Not published per-coin by Binance public API; always 0 locally
}

// OIRankingData contains both top and low OI rankings
type OIRankingData struct {
	TimeRange    string       `json:"time_range"`
	Duration     string       `json:"duration"`
	TopPositions []OIPosition `json:"top_positions"`
	LowPositions []OIPosition `json:"low_positions"`
	FetchedAt    time.Time    `json:"fetched_at"`
}

// ---------------------------------------------------------------------------
// NetFlow ranking (shape retained; no public data source — see package doc)
// ---------------------------------------------------------------------------

// NetFlowPosition represents fund flow data for a single coin
type NetFlowPosition struct {
	Rank   int     `json:"rank"`
	Symbol string  `json:"symbol"`
	Amount float64 `json:"amount"` // Fund flow amount in USDT (positive=inflow, negative=outflow)
	Price  float64 `json:"price"`
}

// NetFlowRankingData contains institution and personal fund flow rankings
type NetFlowRankingData struct {
	Duration             string            `json:"duration"`
	TimeRange            string            `json:"time_range"`
	InstitutionFutureTop []NetFlowPosition `json:"institution_future_top"`
	InstitutionFutureLow []NetFlowPosition `json:"institution_future_low"`
	PersonalFutureTop    []NetFlowPosition `json:"personal_future_top"`
	PersonalFutureLow    []NetFlowPosition `json:"personal_future_low"`
	FetchedAt            time.Time         `json:"fetched_at"`
}

// ---------------------------------------------------------------------------
// Price ranking
// ---------------------------------------------------------------------------

// PriceRankingItem represents single coin price ranking data
type PriceRankingItem struct {
	Pair         string  `json:"pair"`
	Symbol       string  `json:"symbol"`
	PriceDelta   float64 `json:"price_delta"` // Decimal format: 0.0723 = 7.23%
	Price        float64 `json:"price"`
	FutureFlow   float64 `json:"future_flow"` // Not published by Binance public API; always 0 locally
	SpotFlow     float64 `json:"spot_flow"`   // Not published by Binance public API; always 0 locally
	OI           float64 `json:"oi"`
	OIDelta      float64 `json:"oi_delta"`
	OIDeltaValue float64 `json:"oi_delta_value"`
}

// PriceRankingDuration contains top gainers and losers for a single duration
type PriceRankingDuration struct {
	Top []PriceRankingItem `json:"top"`
	Low []PriceRankingItem `json:"low"`
}

// PriceRankingData contains price ranking data for multiple durations
type PriceRankingData struct {
	Durations map[string]*PriceRankingDuration `json:"durations"`
	FetchedAt time.Time                        `json:"fetched_at"`
}

// ---------------------------------------------------------------------------
// Per-coin quant data
// ---------------------------------------------------------------------------

// QuantData represents quantitative data for a single coin
type QuantData struct {
	Symbol      string             `json:"symbol"`
	Price       float64            `json:"price"`
	Netflow     *NetflowData       `json:"netflow,omitempty"`
	OI          map[string]*OIData `json:"oi,omitempty"`           // keyed by exchange: "binance"
	PriceChange map[string]float64 `json:"price_change,omitempty"` // keyed by duration: "1h", "4h", "24h" (decimal fractions)
	Flow        *CoinFlowData      `json:"flow,omitempty"`         // P11 provenance-labeled flow stack; nil until flow snapshots exist
}

// NetflowData contains fund flow data
type NetflowData struct {
	Institution *FlowTypeData `json:"institution,omitempty"`
	Personal    *FlowTypeData `json:"personal,omitempty"`
}

// FlowTypeData contains flow data by trade type
type FlowTypeData struct {
	Future map[string]float64 `json:"future,omitempty"` // keyed by duration
	Spot   map[string]float64 `json:"spot,omitempty"`   // keyed by duration
}

// OIData contains open interest data for an exchange
type OIData struct {
	CurrentOI float64                 `json:"current_oi"`
	NetLong   float64                 `json:"net_long"`        // Not published per-coin by Binance public API; always 0 locally
	NetShort  float64                 `json:"net_short"`       // Not published per-coin by Binance public API; always 0 locally
	Delta     map[string]*OIDeltaData `json:"delta,omitempty"` // keyed by duration
}

// OIDeltaData contains OI change data
type OIDeltaData struct {
	OIDelta        float64 `json:"oi_delta"`
	OIDeltaValue   float64 `json:"oi_delta_value"`
	OIDeltaPercent float64 `json:"oi_delta_percent"` // Already x100
}

// ---------------------------------------------------------------------------
// Flow stack (P11): provenance-labeled substitutes for the NetFlow gap
// ---------------------------------------------------------------------------

// Flow provenance values. Every section of CoinFlowData carries one, and
// renderers must show it: the three layers are NOT interchangeable in
// fidelity (official statistics > computed order flow > size estimates).
const (
	ProvenanceOfficial = "official" // exchange-published statistics
	ProvenanceComputed = "computed" // arithmetic over official kline fields
	ProvenanceEstimate = "estimate" // size-tier heuristic over the trade stream
)

// ExchangeFlowStats is one exchange's latest official flow statistics for
// a coin: the Binance /futures/data five-pack or the OKX Rubik
// equivalents. Fields are nil when that exchange did not report them.
type ExchangeFlowStats struct {
	Exchange        string   `json:"exchange"` // "binance" | "okx"
	Provenance      string   `json:"provenance"`
	Ts              int64    `json:"ts"` // bucket start, Unix seconds
	OpenInterest    *float64 `json:"open_interest,omitempty"`
	OIValue         *float64 `json:"open_interest_value,omitempty"`
	GlobalLSAccount *float64 `json:"global_ls_account,omitempty"`
	TopLSAccount    *float64 `json:"top_ls_account,omitempty"`
	TopLSPosition   *float64 `json:"top_ls_position,omitempty"`
	TakerLSRatio    *float64 `json:"taker_ls_ratio,omitempty"`
	TakerBuyVol     *float64 `json:"taker_buy_vol,omitempty"`
	TakerSellVol    *float64 `json:"taker_sell_vol,omitempty"`
}

// OrderFlowData is the kline-derived taker order flow for a coin
// (provenance "computed"): per-window net flow sums, the cumulative CVD
// level, and its slope over the recent window.
type OrderFlowData struct {
	Provenance      string             `json:"provenance"`
	NetFlowQuote    map[string]float64 `json:"net_flow_quote,omitempty"` // keyed by window: "5m" (latest bucket), "1h", "4h" — USDT
	CVDQuote        *float64           `json:"cvd_quote,omitempty"`      // cumulative net flow since the first archived bucket, USDT
	CVDSlopePerHour *float64           `json:"cvd_slope_per_hour,omitempty"`
	Ts              int64              `json:"ts"` // newest bucket included, Unix seconds
}

// SizeBucketFlow is the aggTrade size-tier flow for the newest finalized
// bucket (provenance "estimate"). The tiers split taker net flow by
// single-trade quote size — a size proxy with no account identity. UI copy
// must use neutral size wording （小单/中单/大单）, never account classes.
type SizeBucketFlow struct {
	Provenance    string   `json:"provenance"`
	Ts            int64    `json:"ts"` // bucket start, Unix seconds
	Complete      bool     `json:"complete"`
	QuoteVolume   *float64 `json:"quote_volume,omitempty"`
	TakerBuyQuote *float64 `json:"taker_buy_quote,omitempty"`
	NetSmall      *float64 `json:"net_small,omitempty"` // trades < $10k
	NetMid        *float64 `json:"net_mid,omitempty"`   // trades $10k-$100k
	NetLarge      *float64 `json:"net_large,omitempty"` // trades > $100k
}

// CoinFlowData is one coin's flow section: official statistics per
// exchange, computed order flow, and the estimated size-bucket flow.
// Sections are omitted when their source has no data yet.
type CoinFlowData struct {
	Symbol      string              `json:"symbol"`
	Official    []ExchangeFlowStats `json:"official,omitempty"`
	OrderFlow   *OrderFlowData      `json:"order_flow,omitempty"`
	SizeBuckets *SizeBucketFlow     `json:"size_buckets,omitempty"`
}
