package store

import (
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// FlowStatsSnapshot is one exchange's flow-statistics row for one symbol at
// one 5-minute bucket timestamp (P11). Three field groups share the row,
// written by three independent writers that never touch each other's
// columns (upserts name their column set explicitly):
//
//   - Official statistics (Binance /futures/data five-pack, OKX Rubik):
//     exchange-published ratios and open interest. NOT estimates.
//   - Computed order flow (Binance futures klines): taker net flow and its
//     cumulative sum (CVD), derived arithmetically from official kline
//     fields (quote volume and taker-buy quote volume).
//   - Estimated size-bucket flow (Binance aggTrade WebSocket): taker net
//     flow split by single-trade size tiers. The tiers are a size proxy
//     only — they carry no account identity and must be presented as
//     estimates wherever they are shown.
//
// The upstream statistics endpoints only retain ~30 days, so this table is
// the long-memory archive: rows accumulate from first run onward and are
// pruned with the same retention as market_snapshots. Every field is a
// pointer: nil means "this source did not report it", never zero.
type FlowStatsSnapshot struct {
	ID       int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	Exchange string `gorm:"not null;uniqueIndex:idx_flow_stats_unique,priority:1;index:idx_flow_stats_symbol_time,priority:1" json:"exchange"` // "binance" | "okx"
	Symbol   string `gorm:"not null;uniqueIndex:idx_flow_stats_unique,priority:2;index:idx_flow_stats_symbol_time,priority:2" json:"symbol"`   // e.g. BTCUSDT
	Ts       int64  `gorm:"not null;uniqueIndex:idx_flow_stats_unique,priority:3;index:idx_flow_stats_symbol_time,priority:3" json:"ts"`       // bucket start, Unix seconds (5m aligned)

	// Official statistics (exchange-published).
	OpenInterest      *float64 `gorm:"column:open_interest" json:"open_interest,omitempty"`             // base units
	OpenInterestValue *float64 `gorm:"column:open_interest_value" json:"open_interest_value,omitempty"` // USDT
	GlobalLSAccount   *float64 `gorm:"column:global_ls_account" json:"global_ls_account,omitempty"`     // long/short account ratio, all accounts
	TopLSAccount      *float64 `gorm:"column:top_ls_account" json:"top_ls_account,omitempty"`           // long/short account ratio, top traders
	TopLSPosition     *float64 `gorm:"column:top_ls_position" json:"top_ls_position,omitempty"`         // long/short position ratio, top traders
	TakerLSRatio      *float64 `gorm:"column:taker_ls_ratio" json:"taker_ls_ratio,omitempty"`           // taker buy/sell volume ratio
	TakerBuyVol       *float64 `gorm:"column:taker_buy_vol" json:"taker_buy_vol,omitempty"`             // base units
	TakerSellVol      *float64 `gorm:"column:taker_sell_vol" json:"taker_sell_vol,omitempty"`           // base units

	// Computed from futures klines (Binance only).
	NetFlowQuote *float64 `gorm:"column:net_flow_quote" json:"net_flow_quote,omitempty"` // 2*takerBuyQuote - quoteVolume, USDT, this bucket
	CVDQuote     *float64 `gorm:"column:cvd_quote" json:"cvd_quote,omitempty"`           // cumulative NetFlowQuote since the first archived bucket

	// Estimated size-bucket flow from the aggTrade stream (Binance only).
	BucketQuoteVolume    *float64 `gorm:"column:bucket_quote_volume" json:"bucket_quote_volume,omitempty"`
	BucketTakerBuyQuote  *float64 `gorm:"column:bucket_taker_buy_quote" json:"bucket_taker_buy_quote,omitempty"`
	BucketNetSmall       *float64 `gorm:"column:bucket_net_small" json:"bucket_net_small,omitempty"` // trades < $10k quote
	BucketNetMid         *float64 `gorm:"column:bucket_net_mid" json:"bucket_net_mid,omitempty"`     // trades $10k-$100k quote
	BucketNetLarge       *float64 `gorm:"column:bucket_net_large" json:"bucket_net_large,omitempty"` // trades > $100k quote
	BucketComplete       *bool    `gorm:"column:bucket_complete" json:"bucket_complete,omitempty"`   // stream covered the whole bucket
	BucketSource         string   `gorm:"column:bucket_source" json:"bucket_source,omitempty"`       // "aggtrade_ws" when bucket fields are set
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
}

func (FlowStatsSnapshot) TableName() string { return "flow_stats_snapshots" }

// FlowStatsOfficialColumns are the columns the REST statistics writers own.
var FlowStatsOfficialColumns = []string{
	"open_interest", "open_interest_value", "global_ls_account",
	"top_ls_account", "top_ls_position", "taker_ls_ratio",
	"taker_buy_vol", "taker_sell_vol",
}

// FlowStatsComputedColumns are the columns the kline order-flow writer owns.
var FlowStatsComputedColumns = []string{"net_flow_quote", "cvd_quote"}

// FlowStatsBucketColumns are the columns the aggTrade bucket writer owns.
var FlowStatsBucketColumns = []string{
	"bucket_quote_volume", "bucket_taker_buy_quote", "bucket_net_small",
	"bucket_net_mid", "bucket_net_large", "bucket_complete", "bucket_source",
}

// SaveFlowStats upserts rows keyed by (exchange, symbol, ts). On conflict
// only the named columns are updated, so the three writers (official REST,
// computed kline flow, estimated WS buckets) merge into shared rows without
// erasing each other's fields. Re-saving an identical batch is a no-op in
// effect: the operation is idempotent.
func (s *MarketDataStore) SaveFlowStats(rows []FlowStatsSnapshot, updateColumns []string) error {
	if len(rows) == 0 {
		return nil
	}
	cols := make([]clause.Column, 0, 3)
	for _, name := range []string{"exchange", "symbol", "ts"} {
		cols = append(cols, clause.Column{Name: name})
	}
	err := s.db.Clauses(clause.OnConflict{
		Columns:   cols,
		DoUpdates: clause.AssignmentColumns(updateColumns),
	}).CreateInBatches(rows, 200).Error
	if err != nil {
		return fmt.Errorf("failed to save flow stats: %w", err)
	}
	return nil
}

// FlowStatsSince returns one (exchange, symbol)'s flow rows with Ts at or
// after since, oldest first.
func (s *MarketDataStore) FlowStatsSince(exchange, symbol string, since time.Time) ([]FlowStatsSnapshot, error) {
	var rows []FlowStatsSnapshot
	err := s.db.Where("exchange = ? AND symbol = ? AND ts >= ?", exchange, symbol, since.Unix()).
		Order("ts ASC").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to load flow stats for %s/%s: %w", exchange, symbol, err)
	}
	return rows, nil
}

// FlowStatsWindow returns one (exchange, symbol)'s flow rows within the closed
// timestamp interval [since, until] (since <= ts <= until), oldest first (P46 F-06).
func (s *MarketDataStore) FlowStatsWindow(exchange, symbol string, since, until time.Time) ([]FlowStatsSnapshot, error) {
	var rows []FlowStatsSnapshot
	err := s.db.Where("exchange = ? AND symbol = ? AND ts >= ? AND ts <= ?", exchange, symbol, since.Unix(), until.Unix()).
		Order("ts ASC").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to load bounded flow stats for %s/%s: %w", exchange, symbol, err)
	}
	return rows, nil
}

// FlowStatsWindowBatch returns flow rows across multiple symbols on one
// exchange within the closed timestamp interval [since, until], grouped by
// symbol with rows ordered oldest-first (P46 F-06).
func (s *MarketDataStore) FlowStatsWindowBatch(exchange string, symbols []string, since, until time.Time) (map[string][]FlowStatsSnapshot, error) {
	out := make(map[string][]FlowStatsSnapshot, len(symbols))
	if len(symbols) == 0 {
		return out, nil
	}
	const chunkSize = 200
	sinceUnix, untilUnix := since.Unix(), until.Unix()
	for start := 0; start < len(symbols); start += chunkSize {
		end := start + chunkSize
		if end > len(symbols) {
			end = len(symbols)
		}
		var rows []FlowStatsSnapshot
		err := s.db.Where("exchange = ? AND symbol IN ? AND ts >= ? AND ts <= ?",
			exchange, symbols[start:end], sinceUnix, untilUnix).
			Order("symbol ASC, ts ASC").Find(&rows).Error
		if err != nil {
			return nil, fmt.Errorf("failed to batch-load flow stats for %s: %w", exchange, err)
		}
		for _, r := range rows {
			out[r.Symbol] = append(out[r.Symbol], r)
		}
	}
	return out, nil
}

// FlowCVDAnchor returns the CVDQuote of the newest row for (exchange,
// symbol) strictly before t that carries a CVD value — the continuation
// point the kline-flow writer resumes its cumulative sum from. ok=false
// when no such row exists (CVD then starts at zero from the new series).
func (s *MarketDataStore) FlowCVDAnchor(exchange, symbol string, before time.Time) (float64, bool, error) {
	var row FlowStatsSnapshot
	err := s.db.Where("exchange = ? AND symbol = ? AND ts < ? AND cvd_quote IS NOT NULL", exchange, symbol, before.Unix()).
		Order("ts DESC").Limit(1).First(&row).Error
	if err == gorm.ErrRecordNotFound {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("failed to load CVD anchor for %s/%s: %w", exchange, symbol, err)
	}
	return *row.CVDQuote, true, nil
}
