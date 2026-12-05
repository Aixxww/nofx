// Package costmap implements a LOCAL, model-estimated cost-basis and
// liquidation structure map for Binance USDT perpetuals (P10).
//
// It re-implements, from public data only, the shape of the cost /
// liquidation ladder that used to be proxied from a paid upstream feed
// (removed in P2): per-price-bucket long/short position-cost concentration
// plus the liquidation notional that would trigger at each level, and a
// set of derived structure signals (trapped-position pressure, densest
// cost zone, liquidation fuel asymmetry, trapped support/resistance).
//
// FIDELITY: unlike the upstream (which aggregated real on-chain position
// entry prices), Binance publishes no position cost data. Everything here
// is a MODEL ESTIMATE built from a volume-at-price profile and an assumed
// leverage mix. Every payload carries Estimate=true and the model
// metadata; the UI labels it 估算模型 and the LLM prompt digest labels
// itself a model estimate. Nothing in this package gates or alters trade
// execution — it is display/context only.
package costmap

import "time"

// LeverageBucket is one assumed slice of the open-interest leverage mix.
// The mix is an explicit, versioned assumption (see DefaultConfig): the
// true leverage distribution is unobservable from public data, and it is
// the dominant source of estimation error in the liquidation map.
type LeverageBucket struct {
	Leverage float64 `json:"leverage"`
	Share    float64 `json:"share"` // fraction of open interest, sums to 1
}

// Config controls the estimation model. All knobs live here so the
// assumptions are auditable in one place.
type Config struct {
	// LookbackDays of hourly candles feed the volume-at-price profile.
	// 30d is long enough to cover the standing cost basis of swing
	// positions while the decay term fades older churn.
	LookbackDays int
	// Timeframe of the profile candles ("1h": one fetch = one request
	// for the whole lookback at Binance's 1500-candle page size).
	Timeframe string
	// BinCount price buckets across ±RangePct around the mark price.
	BinCount int
	// RangePct is the half-width of the mapped range, in percent of mark.
	RangePct float64
	// DecayHalfLifeDays: profile weight halves every this many days so
	// recent positioning dominates stale volume.
	DecayHalfLifeDays float64
	// MaintenanceMarginRate used by the liquidation-price formula
	// (0.5% approximates the low tiers of Binance USDT-perp schedules).
	MaintenanceMarginRate float64
	// LeverageMix is the assumed leverage distribution of open interest.
	LeverageMix []LeverageBucket
	// AssumptionsVersion labels the leverage mix + MMR combination so
	// cached payloads and screenshots stay interpretable later.
	AssumptionsVersion string
	// CacheTTL is how long a computed map stays fresh.
	CacheTTL time.Duration
	// RefreshInterval is the background refresher cadence (aligned with
	// the localdata snapshot cadence).
	RefreshInterval time.Duration
}

// DefaultConfig is the shipped model configuration.
var DefaultConfig = Config{
	LookbackDays:          30,
	Timeframe:             "1h",
	BinCount:              64,
	RangePct:              40,
	DecayHalfLifeDays:     14,
	MaintenanceMarginRate: 0.005,
	LeverageMix: []LeverageBucket{
		{Leverage: 5, Share: 0.30},
		{Leverage: 10, Share: 0.35},
		{Leverage: 20, Share: 0.25},
		{Leverage: 50, Share: 0.10},
	},
	AssumptionsVersion: "levmix-v1",
	CacheTTL:           5 * time.Minute,
	RefreshInterval:    5 * time.Minute,
}

// Bin is one price bucket of the map. Field names keep the legacy ladder
// shape the terminal panel already renders.
type Bin struct {
	Px               float64 `json:"px"` // bucket centre price
	BucketStartPrice float64 `json:"bucketStartPrice"`
	BucketEndPrice   float64 `json:"bucketEndPrice"`
	LongCost         float64 `json:"longCost"`  // USD notional of long cost basis in this bucket (estimate)
	ShortCost        float64 `json:"shortCost"` // USD notional of short cost basis in this bucket (estimate)
	LongLiq          float64 `json:"longLiq"`   // USD notional liquidated if price falls to this bucket (estimate)
	ShortLiq         float64 `json:"shortLiq"`  // USD notional liquidated if price rises to this bucket (estimate)
}

// Lean is a derived signal's directional bias.
type Lean string

const (
	LeanBullish Lean = "bullish"
	LeanBearish Lean = "bearish"
	LeanNeutral Lean = "neutral"
)

// TrappedPressure aggregates the unrealized PnL implied by the cost
// distribution (the disposition-effect overhang): trapped longs above
// the mark are latent sell pressure, trapped shorts below it are latent
// buyback support.
type TrappedPressure struct {
	Lean              Lean    `json:"lean"`
	LongPnL           float64 `json:"long_pnl"`           // aggregate unrealized PnL of longs (USD, estimate)
	ShortPnL          float64 `json:"short_pnl"`          // aggregate unrealized PnL of shorts (USD, estimate)
	NetPnL            float64 `json:"net_pnl"`            // long + short
	TrappedLong       float64 `json:"trapped_long"`  // long cost notional above mark
	TrappedShort      float64 `json:"trapped_short"` // short cost notional below mark
}

// DensestCost is the heaviest cost bucket ("fair value" anchor) and the
// contiguous heavy zone around it.
type DensestCost struct {
	Lean        Lean    `json:"lean"`
	Price       float64 `json:"price"`
	DistancePct float64 `json:"distance_pct"` // (price/mark − 1) × 100
	ZoneLow     float64 `json:"zone_low"`
	ZoneHigh    float64 `json:"zone_high"`
}

// ClusterRef points at one trapped-cost cluster.
type ClusterRef struct {
	Price       float64 `json:"price"`
	Notional    float64 `json:"notional"`
	DistancePct float64 `json:"distance_pct"` // signed: + above mark, − below mark
}

// NearestTrapped compares the nearest significant trapped cluster above
// (longs waiting to breakeven-sell) with the one below (shorts waiting
// to breakeven-buy); the nearer side is expected to trigger first.
type NearestTrapped struct {
	Lean  Lean        `json:"lean"`
	Above *ClusterRef `json:"above,omitempty"` // trapped longs above mark
	Below *ClusterRef `json:"below,omitempty"` // trapped shorts below mark
}

// LiquidationFuel compares forced-exit fuel on both sides of the mark:
// short liquidations above fuel a rally (forced buying), long
// liquidations below fuel a drop (forced selling).
type LiquidationFuel struct {
	Lean     Lean    `json:"lean"`
	FuelUp   float64 `json:"fuel_up"`   // Σ shortLiq above mark (USD, estimate)
	FuelDown float64 `json:"fuel_down"` // Σ longLiq below mark (USD, estimate)
	Ratio    float64 `json:"ratio"`     // fuelUp / fuelDown (0 when fuelDown is 0 and fuelUp is 0; +Inf avoided)
}

// SupportResistance restates the nearest trapped clusters as tradeable
// levels: trapped-short buyback below = support, trapped-long
// breakeven-sell above = resistance. Lean follows relative size.
type SupportResistance struct {
	Lean       Lean        `json:"lean"`
	Support    *ClusterRef `json:"support,omitempty"`    // below mark
	Resistance *ClusterRef `json:"resistance,omitempty"` // above mark
}

// Signals is the full derived-signal set over one map. Each signal
// carries its own lean on purpose: the panel juxtaposes contradictions
// instead of collapsing them into one verdict.
type Signals struct {
	TrappedPressure   TrappedPressure   `json:"trapped_pressure"`
	DensestCost       DensestCost       `json:"densest_cost"`
	NearestTrapped    NearestTrapped    `json:"nearest_trapped"`
	LiquidationFuel   LiquidationFuel   `json:"liquidation_fuel"`
	SupportResistance SupportResistance `json:"support_resistance"`
}

// KeyLevels are the two headline prices of the map.
type KeyLevels struct {
	DensestCostPrice         float64 `json:"densest_cost_price"`
	DensestCostDistancePct   float64 `json:"densest_cost_distance_pct"`
	MaxLiquidationPrice      float64 `json:"max_liquidation_price"`
	MaxLiquidationDistancePct float64 `json:"max_liquidation_distance_pct"`
}

// Meta describes the model run that produced a payload.
type Meta struct {
	Model             string    `json:"model"` // "vap-costmap"
	AssumptionsVersion string   `json:"assumptions_version"`
	LookbackDays      int       `json:"lookback_days"`
	Timeframe         string    `json:"timeframe"`
	BinCount          int       `json:"bin_count"`
	BinStep           float64   `json:"bin_step"`
	RangePct          float64   `json:"range_pct"`
	OICalibrated      bool      `json:"oi_calibrated"` // totals scaled to measured OI notional
	OIUsed            float64   `json:"oi_used,omitempty"`
	ComputedAt        time.Time `json:"computed_at"`
	Cached            bool      `json:"cached"`
}

// Payload is the full cost-map response for one symbol.
type Payload struct {
	Symbol    string    `json:"symbol"`
	MarkPrice float64   `json:"mark_price"`
	Estimate  bool      `json:"estimate"` // always true — modelled, never measured
	Meta      Meta      `json:"meta"`
	Bins      []Bin     `json:"bins"`
	Signals   Signals   `json:"signals"`
	KeyLevels KeyLevels `json:"key_levels"`
}
