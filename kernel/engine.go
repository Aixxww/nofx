package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"nofx/logger"
	"nofx/market"
	"nofx/provider/hyperliquid"
	"nofx/provider/localdata"
	"nofx/security"
	"nofx/store"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// ============================================================================
// Type Definitions
// ============================================================================

// PositionInfo position information
type PositionInfo struct {
	Symbol           string  `json:"symbol"`
	Side             string  `json:"side"` // "long" or "short"
	EntryPrice       float64 `json:"entry_price"`
	MarkPrice        float64 `json:"mark_price"`
	Quantity         float64 `json:"quantity"`
	Leverage         int     `json:"leverage"`
	UnrealizedPnL    float64 `json:"unrealized_pnl"`
	UnrealizedPnLPct float64 `json:"unrealized_pnl_pct"`
	PeakPnLPct       float64 `json:"peak_pnl_pct"` // Historical peak profit percentage
	Stalled          bool    `json:"stalled"`      // P45/P1-2: held past the stagnation window without progress (set trader-side from the lifecycle)
	LiquidationPrice float64 `json:"liquidation_price"`
	MarginUsed       float64 `json:"margin_used"`
	UpdateTime       int64   `json:"update_time"` // Position update timestamp (milliseconds)
	StopLoss         float64 `json:"-"`
	BucketID         string  `json:"-"`
	UnrealizedR      float64 `json:"-"`
	HasUnrealizedR   bool    `json:"-"`
}

// AccountInfo account information
type AccountInfo struct {
	TotalEquity      float64 `json:"total_equity"`      // Account equity
	AvailableBalance float64 `json:"available_balance"` // Available balance
	UnrealizedPnL    float64 `json:"unrealized_pnl"`    // Unrealized profit/loss
	TotalPnL         float64 `json:"total_pnl"`         // Total profit/loss
	TotalPnLPct      float64 `json:"total_pnl_pct"`     // Total profit/loss percentage
	MarginUsed       float64 `json:"margin_used"`       // Used margin
	MarginUsedPct    float64 `json:"margin_used_pct"`   // Margin usage rate
	PositionCount    int     `json:"position_count"`    // Number of positions
}

// CandidateCoin candidate coin (from coin pool)
type CandidateCoin struct {
	Symbol  string   `json:"symbol"`
	Sources []string `json:"sources"` // Sources: "ai500" and/or "oi_top"
	// P30: pattern tags matched by an ai500 read-time selection, and
	// which board side the candidate came from ("long"/"short"). Empty
	// for non-ai500 sources and for the stored-board fallback path.
	PatternTags []string        `json:"pattern_tags,omitempty"`
	BoardSide   string          `json:"board_side,omitempty"`
	P47H1       *P47H1Candidate `json:"p47_h1,omitempty"`
	Route       *RouteSignal    `json:"route,omitempty"`
	// PendingRoutes (P2-T2 / MF-29) carries the pre-arbitration route
	// signals from the Multi-Route candidate builder to ArbitrateRoutes
	// in-process. Replaces the former "__route_sig__:" JSON smuggling
	// through PatternTags, which leaked into candidate_meta.tags.
	PendingRoutes []RouteSignal `json:"-"`
	// ShadowOrigin (Scheme C*) carries internal supplement attribution and
	// hourly reference geometry. Never serialized or rendered into prompts.
	ShadowOrigin *ShadowSupplementOrigin `json:"-"`
	// FunnelOrigin carries Stage 0/1/2 attribution for revised AI500 funnel
	// candidates (selection_mode="funnel"). Never serialized into prompts.
	FunnelOrigin *FunnelCandidateMeta `json:"-"`
}

// OITopData open interest growth top data (for AI decision reference)
type OITopData struct {
	Rank              int     // OI Top ranking
	OIDeltaPercent    float64 // Open interest change percentage (1 hour)
	OIDeltaValue      float64 // Open interest change value
	PriceDeltaPercent float64 // Price change percentage
}

// TradingStats trading statistics (for AI input)
type TradingStats struct {
	TotalTrades    int     `json:"total_trades"`     // Total number of trades (closed)
	WinRate        float64 `json:"win_rate"`         // Win rate (%)
	ProfitFactor   float64 `json:"profit_factor"`    // Profit factor
	SharpeRatio    float64 `json:"sharpe_ratio"`     // Sharpe ratio
	TotalPnL       float64 `json:"total_pnl"`        // Total profit/loss
	AvgWin         float64 `json:"avg_win"`          // Average win
	AvgLoss        float64 `json:"avg_loss"`         // Average loss
	MaxDrawdownPct float64 `json:"max_drawdown_pct"` // Maximum drawdown (%)
}

// RecentOrder recently completed order (for AI input)
type RecentOrder struct {
	Symbol       string  `json:"symbol"`        // Trading pair
	Side         string  `json:"side"`          // long/short
	EntryPrice   float64 `json:"entry_price"`   // Entry price
	ExitPrice    float64 `json:"exit_price"`    // Exit price
	RealizedPnL  float64 `json:"realized_pnl"`  // Realized profit/loss
	PnLPct       float64 `json:"pnl_pct"`       // Profit/loss percentage
	EntryTime    string  `json:"entry_time"`    // Entry time
	ExitTime     string  `json:"exit_time"`     // Exit time
	HoldDuration string  `json:"hold_duration"` // Hold duration, e.g. "2h30m"
}

// Context trading context (complete information passed to AI)
type Context struct {
	CurrentTime    string                  `json:"current_time"`
	RuntimeMinutes int                     `json:"runtime_minutes"`
	CallCount      int                     `json:"call_count"`
	Account        AccountInfo             `json:"account"`
	Positions      []PositionInfo          `json:"positions"`
	CandidateCoins []CandidateCoin         `json:"candidate_coins"`
	PromptVariant  string                  `json:"prompt_variant,omitempty"`
	TradingStats   *TradingStats           `json:"trading_stats,omitempty"`
	RecentOrders   []RecentOrder           `json:"recent_orders,omitempty"`
	MarketDataMap  map[string]*market.Data `json:"-"`
	// P38: why each screener candidate was dropped before the prompt
	// (oi_below_threshold | market_data_fetch_failed | no_market_data),
	// recorded by the market-data fetch so the trader loop can persist
	// it on the decision record next to the pre-filter candidate list.
	CandidateDrops          map[string]string                  `json:"-"`
	FunnelReport            *localdata.FunnelRoundReport       `json:"-"`
	FunnelStage2Meta        map[string]FunnelCandidateMeta     `json:"-"`
	FunnelExemptMinCodeConf int                                `json:"-"`
	MultiTFMarket      map[string]map[string]*market.Data `json:"-"`
	OITopDataMap       map[string]*OITopData              `json:"-"`
	QuantDataMap       map[string]*QuantData              `json:"-"`
	OIRankingData      *localdata.OIRankingData           `json:"-"` // Market-wide OI ranking data
	NetFlowRankingData *localdata.NetFlowRankingData      `json:"-"` // Market-wide fund flow ranking data
	PriceRankingData   *localdata.PriceRankingData        `json:"-"` // Market-wide price gainers/losers
	BTCETHLeverage     int                                `json:"-"`
	AltcoinLeverage    int                                `json:"-"`
	Timeframes         []string                           `json:"-"`
	// Exchange is the trader's own exchange (binance/okx/hyperliquid),
	// used to source exchange-specific market data such as the funding
	// rate from the matching venue instead of always Binance (P34).
	Exchange string `json:"-"`
}

// Decision AI trading decision
type Decision struct {
	Symbol string `json:"symbol"`
	Action string `json:"action"` // Standard: "open_long", "open_short", "close_long", "close_short", "hold", "wait"
	// Grid actions: "place_buy_limit", "place_sell_limit", "cancel_order", "cancel_all_orders", "pause_grid", "resume_grid", "adjust_grid"

	// Opening position parameters
	Leverage        int     `json:"leverage,omitempty"`
	PositionSizeUSD float64 `json:"position_size_usd,omitempty"`
	StopLoss        float64 `json:"stop_loss,omitempty"`
	TakeProfit      float64 `json:"take_profit,omitempty"`

	// Grid trading parameters
	Price      float64 `json:"price,omitempty"`       // Limit order price (for grid)
	Quantity   float64 `json:"quantity,omitempty"`    // Order quantity (for grid)
	LevelIndex int     `json:"level_index,omitempty"` // Grid level index
	OrderID    string  `json:"order_id,omitempty"`    // Order ID (for cancel)

	// Common parameters
	Confidence int `json:"confidence,omitempty"` // Confidence level (0-100)
	// CodeConfidence is the kernel's deterministic P45 rubric score
	// for scored long and short opens, computed from the Computed
	// checks at validation time and recorded next to the model's
	// self-reported Confidence. nil = not scored (no checks or no
	// playbook pattern context). Gated opt-in via min_code_confidence.
	CodeConfidence *int `json:"code_confidence,omitempty"`
	RiskUSD        float64 `json:"risk_usd,omitempty"` // Maximum USD risk
	Reasoning      string  `json:"reasoning"`

	// PricingNotes collects kernel audit notes for opens admitted
	// under guard pricing mode (P42.3); harvested into the cycle
	// record's ValidationNotes. Never serialized.
	PricingNotes []string `json:"-"`
	// P46-1: snapshot price & primary-TF ATR14 captured at validation time
	// so execution can enforce the price-drift guard against live fills.
	DecisionRefPrice float64 `json:"-"`
	DecisionATR14    float64 `json:"-"`
	// P47: locked 1R stop distance (2.0 * ATR14(1h)) captured at validation
	// time so right-tail exit mode anchors exchange SL at actualFill ∓ 1R.
	DecisionStopDist float64 `json:"-"`
	// Multi-route: locked RouteSignal attached at validation time when routed
	// via CoinSource.MultiRouteEnabled (nil under all default-off paths).
	Route *RouteSignal `json:"-"`
	// Standalone P47 H1: locked P47H1Candidate attached at validation time when
	// CoinSource.P47H1Enabled is true (nil under all default-off paths).
	P47H1 *P47H1Candidate `json:"-"`
}

// FullDecision AI's complete decision (including chain of thought)
type FullDecision struct {
	SystemPrompt        string     `json:"system_prompt"`
	UserPrompt          string     `json:"user_prompt"`
	CoTTrace            string     `json:"cot_trace"`
	Decisions           []Decision `json:"decisions"`
	RawResponse         string     `json:"raw_response"`
	Timestamp           time.Time  `json:"timestamp"`
	AIRequestDurationMs int64      `json:"ai_request_duration_ms,omitempty"`
	// Token usage of the AI call that produced this decision, as reported by
	// the provider. Zero means the provider reported no usage for the call.
	InputTokens  int `json:"input_tokens,omitempty"`
	OutputTokens int `json:"output_tokens,omitempty"`
	TotalTokens  int `json:"total_tokens,omitempty"`
	// P38: set when the cycle was short-circuited before the AI call
	// because no candidates survived the market-data/OI filters and
	// there were no open positions to manage. Decisions is empty and
	// the cycle counts as a success.
	Skipped    bool   `json:"-"`
	SkipReason string `json:"-"`
	// P42: decisions dropped by kernel validation, with reasons. The
	// trader loop copies them into the cycle's execution log so a
	// rejection (confidence gate, structural stop, ...) is visible
	// in the record instead of only in the container log.
	DroppedDecisions []DroppedDecision `json:"-"`
	// P42.1: notes for KEPT decisions that validation mutated
	// (leverage clamp, risk-budget size trim). Without these the
	// trim existed only in the container log while the cycle record
	// silently showed the adjusted size (Gemini audit item D).
	ValidationNotes []string `json:"-"`
	// P47: per-candidate LLM anomaly vetoes logged in H1 mode.
	VetoedDecisions []DroppedDecision `json:"-"`
}

// DroppedDecision records one AI decision the kernel validation
// rejected, with the gate's reason (P42).
type DroppedDecision struct {
	Action string `json:"action"`
	Symbol string `json:"symbol"`
	Reason string `json:"reason"`
	// P2-T2 (MF-27): the model's full pre-mutation proposal (nil when
	// the drop/veto has no originating decision, e.g. an implicit
	// omission veto). Persisted in decision_records.dropped_decisions_json.
	Proposal *Decision `json:"proposal,omitempty"`
}

// proposalOf returns a heap copy of d for DroppedDecision.Proposal so
// later mutation of the loop variable cannot alter the recorded proposal.
func proposalOf(d Decision) *Decision {
	cp := d
	return &cp
}

// QuantData quantitative data structure (fund flow, position changes, price changes)
type QuantData struct {
	Symbol      string             `json:"symbol"`
	Price       float64            `json:"price"`
	Netflow     *NetflowData       `json:"netflow,omitempty"`
	OI          map[string]*OIData `json:"oi,omitempty"`
	PriceChange map[string]float64 `json:"price_change,omitempty"`
}

type NetflowData struct {
	Institution *FlowTypeData `json:"institution,omitempty"`
	Personal    *FlowTypeData `json:"personal,omitempty"`
}

type FlowTypeData struct {
	Future map[string]float64 `json:"future,omitempty"`
	Spot   map[string]float64 `json:"spot,omitempty"`
}

type OIData struct {
	CurrentOI float64                 `json:"current_oi"`
	Delta     map[string]*OIDeltaData `json:"delta,omitempty"`
}

type OIDeltaData struct {
	OIDelta        float64 `json:"oi_delta"`
	OIDeltaValue   float64 `json:"oi_delta_value"`
	OIDeltaPercent float64 `json:"oi_delta_percent"`
}

// ============================================================================
// StrategyEngine - Core Strategy Execution Engine
// ============================================================================

// StrategyEngine strategy execution engine
type StrategyEngine struct {
	config *store.StrategyConfig
	board  *localdata.Provider

	// Trader-level prompt override, pushed in by the owning AutoTrader via
	// SetTraderPrompt. Empty means "no override" and BuildSystemPrompt is
	// byte-identical to the strategy-only prompt. Engines created ad hoc
	// (strategy preview / test-run API) never have this set: those tools are
	// strategy-scoped by design.
	traderPrompt         string
	traderPromptOverride bool
	p47State             *P47H1RuntimeState
	routeState           *MultiRouteRuntimeState
	shadowReader         ShadowSignalReader
	shadowNowFunc        func() time.Time
	// cadenceSuppressed (P2-T2 / B2-OPT03) reports whether the most recent
	// GetCandidateCoins call returned no candidates solely because the
	// hourly P47-H1 / Multi-Route cadence gate suppressed selection
	// (outside [HH:00, HH:window) or the hour was already evaluated).
	cadenceSuppressed atomic.Bool
	lastFunnelReport  atomic.Pointer[localdata.FunnelRoundReport]
}

// GetLastFunnelReport returns the latest Stage 0/1 funnel round report
// recorded by getAI500Coins when selection_mode == "funnel" (nil in legacy mode).
func (e *StrategyEngine) GetLastFunnelReport() *localdata.FunnelRoundReport {
	if e == nil {
		return nil
	}
	return e.lastFunnelReport.Load()
}

// RecordFunnelStopCooldown persists a 3h post-stop (symbol, side) freeze into
// the Stage 1 funnel state when selection_mode == "funnel".
func (e *StrategyEngine) RecordFunnelStopCooldown(symbol, side string, stoppedAt time.Time) {
	if e == nil || e.board == nil || e.config == nil || !e.config.CoinSource.IsAI500FunnelMode() {
		return
	}
	e.board.RecordFunnelStopCooldown(symbol, side, stoppedAt)
}

// CadenceSuppressedLastSelect reports whether the last GetCandidateCoins
// call was an off-hour (cadence-suppressed) scan. The trader skips writing
// an empty decision_records row for such scans (B2-OPT03).
func (e *StrategyEngine) CadenceSuppressedLastSelect() bool {
	if e == nil {
		return false
	}
	return e.cadenceSuppressed.Load()
}

// hourlyCadenceSuppressedNow evaluates the same hourly gate that
// selectMultiRouteCandidates / selectP47H1Candidates apply, from a state
// snapshot taken BEFORE selection (selection advances lastEvaluatedHour).
func hourlyCadenceSuppressedNow(now time.Time, enforce bool, window time.Duration, lastHour time.Time) bool {
	if !enforce {
		return false
	}
	if !IsOnUTCHourWindow(now, window) {
		return true
	}
	return !lastHour.IsZero() && lastHour.UTC().Truncate(time.Hour).Equal(now.UTC().Truncate(time.Hour))
}

// cadenceSuppressedBeforeSelect snapshots the active hourly runtime state.
func (e *StrategyEngine) cadenceSuppressedBeforeSelect(multiRoute bool) bool {
	if multiRoute {
		if !HasActiveLiveRouteBuckets(e.config.CoinSource) || e.board == nil {
			return false
		}
		rs := e.ensureRouteState()
		rs.mu.Lock()
		defer rs.mu.Unlock()
		return hourlyCadenceSuppressedNow(rs.nowFunc().UTC(), rs.enforceHourlyCadence, rs.onHourWindow, rs.lastEvaluatedHour)
	}
	if e.board == nil {
		return false
	}
	st := e.ensureP47State()
	st.mu.Lock()
	defer st.mu.Unlock()
	return hourlyCadenceSuppressedNow(st.nowFunc().UTC(), st.enforceHourlyCadence, st.onHourWindow, st.lastEvaluatedHour)
}

// NewStrategyEngine creates a strategy execution engine. Market-wide data
// (AI500 board, OI/price rankings, per-coin quant data) comes from the
// local snapshot provider (Binance public data, see provider/localdata);
// there is no upstream data API and no paid gateway routing.
func NewStrategyEngine(config *store.StrategyConfig) *StrategyEngine {
	return &StrategyEngine{
		config: config,
		board:  localdata.Default(),
	}
}

// SetTraderPrompt records the trader-level prompt override for this engine.
// Semantics (restored from the original custom-prompt decision flow):
//   - override=false: the trader text is appended after every strategy-level
//     section of the system prompt, so it is the final word on conflicts.
//   - override=true with non-empty text: the trader text replaces the
//     generated system prompt entirely.
func (e *StrategyEngine) SetTraderPrompt(prompt string, override bool) {
	e.traderPrompt = prompt
	e.traderPromptOverride = override
}

func (e *StrategyEngine) usesHyperliquidNativeUniverse() bool {
	if e == nil || e.config == nil {
		return false
	}
	source := e.config.CoinSource
	if source.SourceType == "hyper_all" || source.SourceType == "hyper_main" || source.SourceType == "hyper_rank" || source.UseHyperAll || source.UseHyperMain {
		return true
	}
	for _, symbol := range source.StaticCoins {
		if market.IsXyzDexAsset(symbol) {
			return true
		}
	}
	return false
}

// GetRiskControlConfig gets risk control configuration
func (e *StrategyEngine) GetRiskControlConfig() store.RiskControlConfig {
	return e.config.RiskControl
}

// GetLanguage returns the language from config or falls back to auto-detection
func (e *StrategyEngine) GetLanguage() Language {
	switch e.config.Language {
	case "zh":
		return LangChinese
	case "en":
		return LangEnglish
	default:
		// Fall back to auto-detection from prompt content for backward compatibility
		return detectLanguage(e.config.PromptSections.RoleDefinition)
	}
}

// GetConfig gets complete strategy configuration
func (e *StrategyEngine) GetConfig() *store.StrategyConfig {
	return e.config
}

// ============================================================================
// Candidate Coins
// ============================================================================

// GetCandidateCoins gets candidate coins based on strategy configuration
func (e *StrategyEngine) GetCandidateCoins() ([]CandidateCoin, error) {
	var candidates []CandidateCoin

	coinSource := e.config.CoinSource
	e.cadenceSuppressed.Store(false)
	if coinSource.MultiRouteEnabled {
		suppressed := e.cadenceSuppressedBeforeSelect(true)
		coins, err := e.selectMultiRouteCandidates()
		e.cadenceSuppressed.Store(suppressed && err == nil && len(coins) == 0)
		return coins, err
	}
	if coinSource.P47H1Enabled {
		suppressed := e.cadenceSuppressedBeforeSelect(false)
		coins, err := e.selectP47H1Candidates()
		e.cadenceSuppressed.Store(suppressed && err == nil && len(coins) == 0)
		return coins, err
	}

	switch coinSource.SourceType {
	case "static":
		for _, symbol := range coinSource.StaticCoins {
			symbol = market.Normalize(symbol)
			candidates = append(candidates, CandidateCoin{
				Symbol:  symbol,
				Sources: []string{"static"},
			})
		}

		return e.filterExcludedCoins(candidates), nil

	case "ai500":
		// Check use_ai500 flag; if false, fall back to static coins
		if !coinSource.UseAI500 {
			logger.Infof("⚠️  source_type is 'ai500' but use_ai500 is false, falling back to static coins")
			for _, symbol := range coinSource.StaticCoins {
				symbol = market.Normalize(symbol)
				candidates = append(candidates, CandidateCoin{
					Symbol:  symbol,
					Sources: []string{"static"},
				})
			}
			return e.filterExcludedCoins(candidates), nil
		}
		coins, err := e.getAI500Coins(coinSource.AI500Limit)
		if err != nil {
			return nil, err
		}
		// Empty list is a normal condition, return directly (with Scheme C*
		// shadow supplement appended when explicitly enabled and reader wired).
		filtered := e.filterExcludedCoins(coins)
		if coinSource.ShadowSupplementEnabled && e.shadowReader != nil {
			filtered = e.appendShadowSupplementCandidates(filtered)
		}
		return filtered, nil

	case "oi_top":
		// Check use_oi_top flag; if false, fall back to static coins
		if !coinSource.UseOITop {
			logger.Infof("⚠️  source_type is 'oi_top' but use_oi_top is false, falling back to static coins")
			for _, symbol := range coinSource.StaticCoins {
				symbol = market.Normalize(symbol)
				candidates = append(candidates, CandidateCoin{
					Symbol:  symbol,
					Sources: []string{"static"},
				})
			}
			return e.filterExcludedCoins(candidates), nil
		}
		coins, err := e.getOITopCoins(coinSource.OITopLimit)
		if err != nil {
			return nil, err
		}
		// Empty list is a normal condition, return directly
		return e.filterExcludedCoins(coins), nil

	case "oi_low":
		// OI decrease ranking, suitable for short positions
		if !coinSource.UseOILow {
			logger.Infof("⚠️  source_type is 'oi_low' but use_oi_low is false, falling back to static coins")
			for _, symbol := range coinSource.StaticCoins {
				symbol = market.Normalize(symbol)
				candidates = append(candidates, CandidateCoin{
					Symbol:  symbol,
					Sources: []string{"static"},
				})
			}
			return e.filterExcludedCoins(candidates), nil
		}
		coins, err := e.getOILowCoins(coinSource.OILowLimit)
		if err != nil {
			return nil, err
		}
		// Empty list is a normal condition, return directly
		return e.filterExcludedCoins(coins), nil

	case "hyper_all":
		// All Hyperliquid perp coins
		if !coinSource.UseHyperAll {
			logger.Infof("⚠️  source_type is 'hyper_all' but use_hyper_all is false, falling back to static coins")
			for _, symbol := range coinSource.StaticCoins {
				symbol = market.Normalize(symbol)
				candidates = append(candidates, CandidateCoin{
					Symbol:  symbol,
					Sources: []string{"static"},
				})
			}
			return e.filterExcludedCoins(candidates), nil
		}
		coins, err := e.getHyperAllCoins()
		if err != nil {
			return nil, err
		}
		return e.filterExcludedCoins(coins), nil

	case "hyper_main":
		// Top N Hyperliquid coins by 24h volume
		if !coinSource.UseHyperMain {
			logger.Infof("⚠️  source_type is 'hyper_main' but use_hyper_main is false, falling back to static coins")
			for _, symbol := range coinSource.StaticCoins {
				symbol = market.Normalize(symbol)
				candidates = append(candidates, CandidateCoin{
					Symbol:  symbol,
					Sources: []string{"static"},
				})
			}
			return e.filterExcludedCoins(candidates), nil
		}
		coins, err := e.getHyperMainCoins(coinSource.HyperMainLimit)
		if err != nil {
			return nil, err
		}
		return e.filterExcludedCoins(coins), nil

	case "hyper_rank":
		coins, err := e.getHyperRankCoins(coinSource.HyperRankCategory, coinSource.HyperRankDirection, coinSource.HyperRankLimit)
		if err != nil {
			return nil, err
		}
		return e.filterExcludedCoins(coins), nil

	case "vergex_signal":
		// Legacy strategies may still carry this source type in stored
		// configs. The Vergex/Claw402 signal service was removed in P2, so
		// fail with a clear error instead of silently trading on no data.
		return nil, fmt.Errorf("coin source type %q is no longer supported: the Vergex signal service was removed; switch the strategy to another coin source", coinSource.SourceType)

	case "mixed":
		// Preserve deterministic insertion order, PatternTags, and BoardSide
		// across combined coin sources (P46 F-05, F-09).
		var symbolOrder []string
		bySymbol := make(map[string]*CandidateCoin)
		addMixed := func(coin CandidateCoin, src string) {
			sym := market.Normalize(coin.Symbol)
			existing, ok := bySymbol[sym]
			if !ok {
				cp := CandidateCoin{
					Symbol:       sym,
					Sources:      []string{src},
					PatternTags:  append([]string(nil), coin.PatternTags...),
					BoardSide:    coin.BoardSide,
					FunnelOrigin: coin.FunnelOrigin,
				}
				bySymbol[sym] = &cp
				symbolOrder = append(symbolOrder, sym)
				return
			}
			hasSrc := false
			for _, s := range existing.Sources {
				if s == src {
					hasSrc = true
					break
				}
			}
			if !hasSrc {
				existing.Sources = append(existing.Sources, src)
			}
			if existing.BoardSide == "" && coin.BoardSide != "" {
				existing.BoardSide = coin.BoardSide
			}
			if len(existing.PatternTags) == 0 && len(coin.PatternTags) > 0 {
				existing.PatternTags = append([]string(nil), coin.PatternTags...)
			}
		}

		if coinSource.UseAI500 {
			poolCoins, err := e.getAI500Coins(coinSource.AI500Limit)
			if err != nil {
				logger.Infof("⚠️  Failed to get AI500 coins: %v", err)
			} else {
				for _, coin := range poolCoins {
					addMixed(coin, "ai500")
				}
			}
		}

		if coinSource.UseOITop {
			oiCoins, err := e.getOITopCoins(coinSource.OITopLimit)
			if err != nil {
				logger.Infof("⚠️  Failed to get OI Top: %v", err)
			} else {
				for _, coin := range oiCoins {
					addMixed(coin, "oi_top")
				}
			}
		}

		if coinSource.UseOILow {
			oiLowCoins, err := e.getOILowCoins(coinSource.OILowLimit)
			if err != nil {
				logger.Infof("⚠️  Failed to get OI Low: %v", err)
			} else {
				for _, coin := range oiLowCoins {
					addMixed(coin, "oi_low")
				}
			}
		}

		if coinSource.UseHyperAll {
			hyperCoins, err := e.getHyperAllCoins()
			if err != nil {
				logger.Infof("⚠️  Failed to get Hyperliquid All coins: %v", err)
			} else {
				for _, coin := range hyperCoins {
					addMixed(coin, "hyper_all")
				}
			}
		}

		if coinSource.UseHyperMain {
			hyperMainCoins, err := e.getHyperMainCoins(coinSource.HyperMainLimit)
			if err != nil {
				logger.Infof("⚠️  Failed to get Hyperliquid Main coins: %v", err)
			} else {
				for _, coin := range hyperMainCoins {
					addMixed(coin, "hyper_main")
				}
			}
		}

		for _, symbol := range coinSource.StaticCoins {
			addMixed(CandidateCoin{Symbol: market.Normalize(symbol)}, "static")
		}

		for _, sym := range symbolOrder {
			candidates = append(candidates, *bySymbol[sym])
		}
		return e.filterExcludedCoins(candidates), nil

	default:
		return nil, fmt.Errorf("unknown coin source type: %s", coinSource.SourceType)
	}
}

// filterExcludedCoins removes excluded coins from the candidates list
func (e *StrategyEngine) filterExcludedCoins(candidates []CandidateCoin) []CandidateCoin {
	if len(e.config.CoinSource.ExcludedCoins) == 0 {
		return candidates
	}

	// Build excluded set for O(1) lookup
	excluded := make(map[string]bool)
	for _, coin := range e.config.CoinSource.ExcludedCoins {
		normalized := market.Normalize(coin)
		excluded[normalized] = true
	}

	// Filter out excluded coins
	filtered := make([]CandidateCoin, 0, len(candidates))
	for _, c := range candidates {
		if !excluded[c.Symbol] {
			filtered = append(filtered, c)
		} else {
			logger.Infof("🚫 Excluded coin: %s", c.Symbol)
		}
	}

	return filtered
}

// ai500SelectionParams translates the strategy's coin-source config
// into localdata read-time selection params (P30). Absent config fields
// map to the zero SelectionParams, which is the global default behavior.
func ai500SelectionParams(cs store.CoinSourceConfig) localdata.SelectionParams {
	params := localdata.SelectionParams{
		Direction:          cs.AI500Direction,
		IncludePatterns:    cs.AI500Patterns,
		ExcludeOverheated:  cs.AI500ExcludeOverheated,
		ExcludeTopGainer:   cs.AI500ExcludeTopGainer,
		Tiered:             cs.AI500Tiered,
		FunnelMode:         cs.AI500FunnelEnabled && !cs.IsAI500FunnelMode(),
		FunnelV2Mode:       cs.IsAI500FunnelMode(),
		FunnelLongEnabled:  cs.EffectiveFunnelLongEnabled(),
		FunnelShortEnabled: cs.EffectiveFunnelShortEnabled(),
		FunnelRegimeGate:   cs.EffectiveFunnelRegimeGate(),
		FunnelPoolDepth:    cs.EffectiveFunnelPoolDepth(),
		FunnelSendQuota:    cs.EffectiveFunnelSendQuota(),
		ExcludedSymbols:    append([]string(nil), cs.ExcludedCoins...),
	}
	// P39: nil config = leave the params zero value (selection resolves
	// it to the $5M default); an explicit 0 in config means "disabled",
	// which the params layer expresses as a negative value.
	if cs.AI500MinOIValueUSD != nil {
		if *cs.AI500MinOIValueUSD <= 0 {
			params.MinOIValueUSD = -1
		} else {
			params.MinOIValueUSD = *cs.AI500MinOIValueUSD
		}
	}
	if w := cs.AI500Weights; w != nil {
		weights := localdata.DefaultScoreWeights
		if w.Liquidity != nil {
			weights.Liquidity = *w.Liquidity
		}
		if w.Momentum24h != nil {
			weights.Momentum24h = *w.Momentum24h
		}
		if w.Momentum1h != nil {
			weights.Momentum1h = *w.Momentum1h
		}
		if w.OIDelta1h != nil {
			weights.OIDelta1h = *w.OIDelta1h
		}
		if w.Volatility != nil {
			weights.Volatility = *w.Volatility
		}
		params.Weights = &weights
	}
	return params
}

func (e *StrategyEngine) getAI500Coins(limit int) ([]CandidateCoin, error) {
	if e.config.CoinSource.IsAI500FunnelMode() {
		params := ai500SelectionParams(e.config.CoinSource)
		rep, err := e.board.SelectAI500Funnel(params)
		if err != nil {
			e.lastFunnelReport.Store(nil)
			return nil, err
		}
		e.lastFunnelReport.Store(rep)
		if rep == nil || len(rep.LiveCoins) == 0 {
			return []CandidateCoin{}, nil
		}
		candidates := make([]CandidateCoin, 0, len(rep.LiveCoins))
		for _, coin := range rep.LiveCoins {
			candidates = append(candidates, CandidateCoin{
				Symbol:       market.Normalize(coin.Symbol),
				Sources:      []string{"ai500"},
				PatternTags:  coin.Tags,
				BoardSide:    coin.Side,
				FunnelOrigin: funnelMetaFromSelectedCoin(coin),
			})
		}
		return candidates, nil
	}
	e.lastFunnelReport.Store(nil)

	if e.config.CoinSource.AI500FunnelEnabled {
		stage1Limit, _, _ := resolveP46FunnelLimits(e.config.CoinSource)
		limit = stage1Limit
	} else if limit <= 0 {
		limit = 30
	}

	// P30: selection is computed at read time from the latest stored
	// snapshot round under this strategy's own parameters. With default
	// parameters the result reproduces the stored official board (the
	// localdata replay gate pins this against production rounds).
	selected, err := e.board.SelectAI500Coins(ai500SelectionParams(e.config.CoinSource), limit)
	if err != nil {
		return nil, err
	}

	var candidates []CandidateCoin
	for _, coin := range selected {
		candidates = append(candidates, CandidateCoin{
			Symbol:      market.Normalize(coin.Symbol),
			Sources:     []string{"ai500"},
			PatternTags: coin.Tags,
			BoardSide:   coin.Side,
		})
	}
	return candidates, nil
}

func (e *StrategyEngine) getOITopCoins(limit int) ([]CandidateCoin, error) {
	if limit <= 0 {
		limit = 10
	}

	positions, err := e.board.GetOITopPositions()
	if err != nil {
		return nil, err
	}

	var candidates []CandidateCoin
	for i, pos := range positions {
		if i >= limit {
			break
		}
		symbol := market.Normalize(pos.Symbol)
		candidates = append(candidates, CandidateCoin{
			Symbol:  symbol,
			Sources: []string{"oi_top"},
		})
	}
	return candidates, nil
}

func (e *StrategyEngine) getOILowCoins(limit int) ([]CandidateCoin, error) {
	if limit <= 0 {
		limit = 10
	}

	positions, err := e.board.GetOILowPositions()
	if err != nil {
		return nil, err
	}

	var candidates []CandidateCoin
	for i, pos := range positions {
		if i >= limit {
			break
		}
		symbol := market.Normalize(pos.Symbol)
		candidates = append(candidates, CandidateCoin{
			Symbol:  symbol,
			Sources: []string{"oi_low"},
		})
	}
	return candidates, nil
}

// getHyperAllCoins returns all available Hyperliquid perpetual coins,
// capped at store.MaxCandidateCoins when used without a stage-1 filter.
func (e *StrategyEngine) getHyperAllCoins() ([]CandidateCoin, error) {
	ctx := context.Background()
	symbols, err := hyperliquid.GetAllCoinSymbols(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get Hyperliquid coins: %w", err)
	}

	var candidates []CandidateCoin
	for _, symbol := range symbols {
		// Add USDT suffix for compatibility
		normalizedSymbol := market.Normalize(symbol + "USDT")
		candidates = append(candidates, CandidateCoin{
			Symbol:  normalizedSymbol,
			Sources: []string{"hyper_all"},
		})
	}
	if (e == nil || e.config == nil || !e.config.CoinSource.AI500FunnelEnabled) && len(candidates) > store.MaxCandidateCoins {
		candidates = candidates[:store.MaxCandidateCoins]
	}
	logger.Infof("✅ Loaded %d Hyperliquid coins (hyper_all)", len(candidates))
	return candidates, nil
}

// getHyperMainCoins returns top N Hyperliquid coins by 24h volume
func (e *StrategyEngine) getHyperMainCoins(limit int) ([]CandidateCoin, error) {
	if limit <= 0 || limit > store.MaxCandidateCoins {
		limit = store.MaxCandidateCoins
	}

	ctx := context.Background()
	symbols, err := hyperliquid.GetMainCoinSymbols(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to get Hyperliquid main coins: %w", err)
	}

	var candidates []CandidateCoin
	for _, symbol := range symbols {
		// Add USDT suffix for compatibility
		normalizedSymbol := market.Normalize(symbol + "USDT")
		candidates = append(candidates, CandidateCoin{
			Symbol:  normalizedSymbol,
			Sources: []string{"hyper_main"},
		})
	}
	logger.Infof("✅ Loaded %d Hyperliquid main coins (hyper_main) by 24h volume", len(candidates))
	return candidates, nil
}

func clampHyperRankLimit(limit int) int {
	if limit <= 0 {
		return 5
	}
	if limit > 10 {
		return 10
	}
	return limit
}

func (e *StrategyEngine) getHyperRankCoins(category, direction string, limit int) ([]CandidateCoin, error) {
	category = strings.ToLower(strings.TrimSpace(category))
	if category == "" {
		category = "stock"
	}
	direction = strings.ToLower(strings.TrimSpace(direction))
	if direction == "" {
		direction = "gainers"
	}
	limit = clampHyperRankLimit(limit)

	ctx := context.Background()
	var ranked []struct {
		symbol string
		info   hyperliquid.CoinInfo
		cat    string
	}

	if category == "crypto" || category == "all" {
		coins, err := hyperliquid.GetPerpDexCoins(ctx, "")
		if err != nil {
			return nil, fmt.Errorf("failed to get Hyperliquid crypto ranking: %w", err)
		}
		for _, coin := range coins {
			ranked = append(ranked, struct {
				symbol string
				info   hyperliquid.CoinInfo
				cat    string
			}{symbol: market.Normalize(coin.Symbol + "USDT"), info: coin, cat: "crypto"})
		}
	}

	if category != "crypto" {
		coins, err := hyperliquid.GetPerpDexCoins(ctx, "xyz")
		if err != nil {
			return nil, fmt.Errorf("failed to get Hyperliquid XYZ ranking: %w", err)
		}
		for _, coin := range coins {
			base := strings.TrimPrefix(coin.Symbol, "xyz:")
			cat := hyperliquid.XYZCategory(base)
			if category != "all" && cat != category {
				continue
			}
			ranked = append(ranked, struct {
				symbol string
				info   hyperliquid.CoinInfo
				cat    string
			}{symbol: hyperliquid.FormatCoinForAPI("xyz:" + base), info: coin, cat: cat})
		}
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		switch direction {
		case "losers":
			return ranked[i].info.Change24hPct < ranked[j].info.Change24hPct
		case "volume":
			return ranked[i].info.Volume24h > ranked[j].info.Volume24h
		default:
			return ranked[i].info.Change24hPct > ranked[j].info.Change24hPct
		}
	})

	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	candidates := make([]CandidateCoin, 0, len(ranked))
	source := fmt.Sprintf("hyper_rank_%s_%s", category, direction)
	for _, item := range ranked {
		candidates = append(candidates, CandidateCoin{Symbol: item.symbol, Sources: []string{source}})
	}
	logger.Infof("✅ Loaded %d Hyperliquid rank coins (%s/%s, capped at %d)", len(candidates), category, direction, limit)
	return candidates, nil
}

// ============================================================================
// External & Quant Data
// ============================================================================

// FetchMarketData fetches market data based on strategy configuration
func (e *StrategyEngine) FetchMarketData(symbol string) (*market.Data, error) {
	return market.Get(symbol)
}

// FetchExternalData fetches external data sources
func (e *StrategyEngine) FetchExternalData() (map[string]interface{}, error) {
	externalData := make(map[string]interface{})

	for _, source := range e.config.Indicators.ExternalDataSources {
		if source.Disabled {
			continue
		}
		data, err := e.fetchSingleExternalSource(source)
		if err != nil {
			logger.Infof("⚠️  Failed to fetch external data source [%s]: %v", source.Name, err)
			continue
		}
		externalData[source.Name] = data
	}

	return externalData, nil
}

func (e *StrategyEngine) fetchSingleExternalSource(source store.ExternalDataSource) (interface{}, error) {
	// SSRF Protection: Validate URL before making request
	if err := security.ValidateURL(source.URL); err != nil {
		return nil, fmt.Errorf("external source URL validation failed: %w", err)
	}

	// P32/#106: RefreshSecs is a cache-refresh interval, not a sane
	// request timeout (3600 used to allow a one-hour hang). The fetch
	// timeout is fixed; RefreshSecs no longer influences it.
	const externalFetchTimeout = 15 * time.Second
	// Response bodies are capped: these feeds are small JSON payloads,
	// and an unbounded read lets a hostile/broken endpoint exhaust
	// memory.
	const externalFetchMaxBody = 1 << 20 // 1 MiB

	// Use SSRF-safe HTTP client
	client := security.SafeHTTPClient(externalFetchTimeout)

	req, err := http.NewRequest(source.Method, source.URL, nil)
	if err != nil {
		return nil, err
	}

	for k, v := range source.Headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("external source %s returned HTTP %d", source.Name, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, externalFetchMaxBody))
	if err != nil {
		return nil, err
	}

	var result interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, err
	}

	if source.DataPath != "" {
		result = extractJSONPath(result, source.DataPath)
	}

	return result, nil
}

func extractJSONPath(data interface{}, path string) interface{} {
	parts := strings.Split(path, ".")
	current := data

	for _, part := range parts {
		if m, ok := current.(map[string]interface{}); ok {
			current = m[part]
		} else {
			return nil
		}
	}

	return current
}

// FetchQuantData fetches quantitative data for a single coin
func (e *StrategyEngine) FetchQuantData(symbol string) (*QuantData, error) {
	if !e.config.Indicators.EnableQuantData {
		return nil, nil
	}
	if e.usesHyperliquidNativeUniverse() || market.IsXyzDexAsset(symbol) {
		logger.Infof("⏭️  Skipping local quant data for Hyperliquid symbol %s; using native Hyperliquid klines/mark data only", symbol)
		return nil, nil
	}

	// Local snapshot provider (Binance public data). Netflow is requested
	// for shape compatibility but is never populated locally: Binance does
	// not publish institution/personal flow (see provider/localdata).
	include := "oi,price"
	if e.config.Indicators.EnableQuantNetflow {
		include = "netflow,oi,price"
	}

	boardData, err := e.board.GetCoinData(symbol, include)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch quant data: %w", err)
	}

	if boardData == nil {
		return nil, nil
	}

	// Convert localdata.QuantData to kernel.QuantData
	quantData := &QuantData{
		Symbol:      boardData.Symbol,
		Price:       boardData.Price,
		PriceChange: boardData.PriceChange,
	}

	// Convert OI data
	if boardData.OI != nil {
		quantData.OI = make(map[string]*OIData)
		for exchange, oiData := range boardData.OI {
			if oiData != nil {
				kData := &OIData{
					CurrentOI: oiData.CurrentOI,
				}
				if oiData.Delta != nil {
					kData.Delta = make(map[string]*OIDeltaData)
					for dur, delta := range oiData.Delta {
						if delta != nil {
							kData.Delta[dur] = &OIDeltaData{
								OIDelta:        delta.OIDelta,
								OIDeltaValue:   delta.OIDeltaValue,
								OIDeltaPercent: delta.OIDeltaPercent,
							}
						}
					}
				}
				quantData.OI[exchange] = kData
			}
		}
	}

	// Convert Netflow data (always nil from the local provider)
	if boardData.Netflow != nil {
		quantData.Netflow = &NetflowData{}
		if boardData.Netflow.Institution != nil {
			quantData.Netflow.Institution = &FlowTypeData{
				Future: boardData.Netflow.Institution.Future,
				Spot:   boardData.Netflow.Institution.Spot,
			}
		}
		if boardData.Netflow.Personal != nil {
			quantData.Netflow.Personal = &FlowTypeData{
				Future: boardData.Netflow.Personal.Future,
				Spot:   boardData.Netflow.Personal.Spot,
			}
		}
	}

	return quantData, nil
}

// FetchQuantDataBatch batch fetches quantitative data
func (e *StrategyEngine) FetchQuantDataBatch(symbols []string) map[string]*QuantData {
	result := make(map[string]*QuantData)

	if !e.config.Indicators.EnableQuantData {
		return result
	}

	for _, symbol := range symbols {
		data, err := e.FetchQuantData(symbol)
		if err != nil {
			logger.Infof("⚠️  Failed to fetch quantitative data for %s: %v", symbol, err)
			continue
		}
		if data != nil {
			result[symbol] = data
		}
	}

	return result
}

// FetchOIRankingData fetches market-wide OI ranking data
func (e *StrategyEngine) FetchOIRankingData() *localdata.OIRankingData {
	indicators := e.config.Indicators
	if !indicators.EnableOIRanking {
		return nil
	}
	if e.usesHyperliquidNativeUniverse() {
		logger.Infof("⏭️  Skipping local OI ranking for Hyperliquid strategy; native Hyperliquid universe is the source of truth")
		return nil
	}

	duration := indicators.OIRankingDuration
	if duration == "" {
		duration = "1h"
	}

	limit := indicators.OIRankingLimit
	if limit <= 0 {
		limit = 10
	}

	logger.Infof("📊 Fetching OI ranking data (duration: %s, limit: %d)", duration, limit)

	data, err := e.board.GetOIRanking(duration, limit)
	if err != nil {
		logger.Warnf("⚠️  Failed to fetch OI ranking data: %v", err)
		return nil
	}

	logger.Infof("✓ OI ranking data ready: %d top, %d low positions",
		len(data.TopPositions), len(data.LowPositions))

	return data
}

// FetchNetFlowRankingData fetches market-wide NetFlow ranking data. The
// local provider has no NetFlow source (Binance publishes no
// institution/personal flow split), so this currently always returns nil
// and the prompt section is skipped — the same degradation as when the
// upstream transport was removed in P2.
func (e *StrategyEngine) FetchNetFlowRankingData() *localdata.NetFlowRankingData {
	indicators := e.config.Indicators
	if !indicators.EnableNetFlowRanking {
		return nil
	}
	if e.usesHyperliquidNativeUniverse() {
		logger.Infof("⏭️  Skipping local netflow ranking for Hyperliquid strategy; native Hyperliquid universe is the source of truth")
		return nil
	}

	duration := indicators.NetFlowRankingDuration
	if duration == "" {
		duration = "1h"
	}

	limit := indicators.NetFlowRankingLimit
	if limit <= 0 {
		limit = 10
	}

	logger.Infof("💰 Fetching NetFlow ranking data (duration: %s, limit: %d)", duration, limit)

	data, err := e.board.GetNetFlowRanking(duration, limit)
	if err != nil {
		logger.Warnf("⚠️  Failed to fetch NetFlow ranking data: %v", err)
		return nil
	}

	logger.Infof("✓ NetFlow ranking data ready: inst_in=%d, inst_out=%d, retail_in=%d, retail_out=%d",
		len(data.InstitutionFutureTop), len(data.InstitutionFutureLow),
		len(data.PersonalFutureTop), len(data.PersonalFutureLow))

	return data
}

// FetchPriceRankingData fetches market-wide price ranking data (gainers/losers)
func (e *StrategyEngine) FetchPriceRankingData() *localdata.PriceRankingData {
	indicators := e.config.Indicators
	if !indicators.EnablePriceRanking {
		return nil
	}
	if e.usesHyperliquidNativeUniverse() {
		logger.Infof("⏭️  Skipping local price ranking for Hyperliquid strategy; native Hyperliquid universe is the source of truth")
		return nil
	}

	durations := indicators.PriceRankingDuration
	if durations == "" {
		durations = "1h"
	}

	limit := indicators.PriceRankingLimit
	if limit <= 0 {
		limit = 10
	}

	logger.Infof("📈 Fetching Price ranking data (durations: %s, limit: %d)", durations, limit)

	data, err := e.board.GetPriceRanking(durations, limit)
	if err != nil {
		logger.Warnf("⚠️  Failed to fetch Price ranking data: %v", err)
		return nil
	}

	logger.Infof("✓ Price ranking data ready for %d durations", len(data.Durations))

	return data
}

// ============================================================================
// Helper Functions
// ============================================================================

// detectLanguage detects language from text content
// Returns LangChinese if text contains Chinese characters, otherwise LangEnglish
func detectLanguage(text string) Language {
	for _, r := range text {
		if r >= 0x4E00 && r <= 0x9FFF {
			return LangChinese
		}
	}
	return LangEnglish
}
