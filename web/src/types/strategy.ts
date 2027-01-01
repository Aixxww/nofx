// Strategy Studio Types
export interface Strategy {
  id: string;
  name: string;
  description: string;
  is_active: boolean;
  is_default: boolean;
  is_public: boolean;           // Whether published in the strategy marketplace
  config_visible: boolean;      // Whether the config parameters are publicly visible
  config: StrategyConfig;
  created_at: string;
  updated_at: string;
}

// Strategy usage statistics
export interface StrategyStats {
  clone_count: number;          // Number of times cloned
  active_users: number;         // Current number of users
  top_performers?: StrategyPerformer[];  // Performance ranking
}

// Strategy user performance ranking
export interface StrategyPerformer {
  user_id: string;
  user_name: string;            // Masked user name
  total_pnl_pct: number;        // Total return percentage
  total_pnl: number;            // Total PnL amount
  win_rate: number;             // Win rate
  trade_count: number;          // Number of trades
  using_since: string;          // Start time of usage
  rank: number;                 // Rank
}

export interface PromptSectionsConfig {
  role_definition?: string;
  trading_frequency?: string;
  entry_standards?: string;
  decision_process?: string;
}

export interface StrategyConfig {
  // Strategy type: "ai_trading" (default) or "grid_trading"
  strategy_type?: 'ai_trading' | 'grid_trading';
  // Language setting: "zh" for Chinese, "en" for English
  // Determines the language used for data formatting and prompt generation
  language?: 'zh' | 'en';
  // AI trading configuration. Legacy flat fields below are accepted only for
  // old data returned before the schema was split by strategy type.
  ai_config?: AIStrategyConfig;
  coin_source?: CoinSourceConfig;
  indicators?: IndicatorConfig;
  custom_prompt?: string;
  risk_control?: RiskControlConfig;
  prompt_sections?: PromptSectionsConfig;
  // Grid trading configuration (only used when strategy_type is 'grid_trading')
  grid_config?: GridStrategyConfig | null;
  publish_config?: PublishStrategyConfig;
}

export interface AIStrategyConfig {
  coin_source: CoinSourceConfig;
  indicators: IndicatorConfig;
  custom_prompt?: string;
  risk_control: RiskControlConfig;
  prompt_sections?: PromptSectionsConfig;
}

export interface PublishStrategyConfig {
  is_public: boolean;
  config_visible: boolean;
}

// Grid trading specific configuration
export interface GridStrategyConfig {
  // Trading pair (e.g., "BTCUSDT")
  symbol: string;
  // Number of grid levels (5-50)
  grid_count: number;
  // Total investment in USDT
  total_investment: number;
  // Leverage (1-20)
  leverage: number;
  // Upper price boundary (0 = auto-calculate from ATR)
  upper_price: number;
  // Lower price boundary (0 = auto-calculate from ATR)
  lower_price: number;
  // Use ATR to auto-calculate bounds
  use_atr_bounds: boolean;
  // ATR multiplier for bound calculation (default 2.0)
  atr_multiplier: number;
  // Position distribution: "uniform" | "gaussian" | "pyramid"
  distribution: 'uniform' | 'gaussian' | 'pyramid';
  // Maximum drawdown percentage before emergency exit
  max_drawdown_pct: number;
  // Stop loss percentage per position
  stop_loss_pct: number;
  // Daily loss limit percentage
  daily_loss_limit_pct: number;
  // Use maker-only orders for lower fees
  use_maker_only: boolean;
  // Enable automatic grid direction adjustment based on box breakouts
  enable_direction_adjust?: boolean;
  // Direction bias ratio for long_bias/short_bias modes (default 0.7 = 70%/30%)
  direction_bias_ratio?: number;
}

/** P30: per-component ai500 scoring weights. An absent component falls
 * back to the global default (P28) for that component; an absent object
 * means the full global defaults. */
export interface AI500ScoreWeights {
  liquidity?: number;
  momentum_24h?: number;
  momentum_1h?: number;
  oi_delta_1h?: number;
  volatility?: number;
}

export interface CoinSourceConfig {
  source_type: 'static' | 'ai500' | 'oi_top' | 'oi_low' | 'hyper_all' | 'hyper_main' | 'hyper_rank' | 'vergex_signal';
  static_coins?: string[];
  excluded_coins?: string[];   // List of excluded coins
  use_ai500: boolean;
  ai500_limit?: number;
  // P30 ai500 advanced settings (all optional; absent = global defaults:
  // P28 weights, pooled percentiles, both directions, no pattern screens)
  ai500_weights?: AI500ScoreWeights;
  ai500_direction?: 'both' | 'long_only' | 'long_short_split';
  ai500_patterns?: string[];   // include screens: strong_breakout | trend_continuation | oversold_bounce | squeeze_setup | top_gainer
  ai500_exclude_overheated?: boolean;
  ai500_exclude_top_gainer?: boolean;  // P31: exclusion for the top_gainer tag; wins over the include screen when both are set
  ai500_tiered?: boolean;
  ai500_min_oi_value_usd?: number;  // P39: OI value floor in USDT; absent = default $5M, 0 = disabled
  // AI500 funnel (Stage0 regime + Stage1 long/short pools + Stage2 gates).
  // All optional; absent = legacy AI500 selection. Thresholds [UNVALIDATED].
  // See web/src/lib/ai500Funnel.ts for defaults and write semantics.
  selection_mode?: 'legacy' | 'funnel';  // absent = legacy
  funnel_long_enabled?: boolean;   // absent = true
  funnel_short_enabled?: boolean;  // absent = true; both true = mixed mode (merged by score)
  funnel_regime_gate?: boolean;    // absent = true; false = regime recorded but does not close a side
  funnel_pool_depth?: number;      // per-side Stage1 depth; absent/0 = auto by regime (trend 12, CHOP 6)
  funnel_send_quota?: number;      // Stage2 send-to-LLM quota; absent/0 = auto (UP 2L, DOWN 2S, CHOP 1L+1S), 1..8 = UP NL, DOWN NS, CHOP ceil(N/2)L+ceil(N/2)S capped by pool
  use_oi_top: boolean;
  oi_top_limit?: number;
  use_oi_low: boolean;
  oi_low_limit?: number;
  use_hyper_all?: boolean;
  use_hyper_main?: boolean;
  hyper_main_limit?: number;
  hyper_rank_category?: 'stock' | 'commodity' | 'index' | 'forex' | 'pre_ipo' | 'crypto' | 'all';
  hyper_rank_direction?: 'gainers' | 'losers' | 'volume';
  hyper_rank_limit?: number;
  // P24a: vergex_* fields removed — the backend dropped them (nothing read
  // them since the Vergex service removal); stored values are ignored.
}

export interface IndicatorConfig {
  klines: KlineConfig;
  // Raw OHLCV kline data - required for AI analysis
  enable_raw_klines: boolean;
  // Technical indicators (optional)
  enable_ema: boolean;
  enable_macd: boolean;
  enable_rsi: boolean;
  enable_atr: boolean;
  enable_boll: boolean;
  enable_volume: boolean;
  enable_oi: boolean;
  enable_funding_rate: boolean;
  /** P10: append the local model-estimated cost/liquidation structure
   * digest to the decision prompt (default false). */
  enable_cost_map?: boolean;
  ema_periods?: number[];
  rsi_periods?: number[];
  atr_periods?: number[];
  boll_periods?: number[];
  external_data_sources?: ExternalDataSource[];

  // Quant data sources (fund flow, open interest changes, price changes)
  enable_quant_data?: boolean;
  enable_quant_oi?: boolean;
  enable_quant_netflow?: boolean;

  // OI ranking data (market open interest increase/decrease ranking)
  enable_oi_ranking?: boolean;
  oi_ranking_duration?: string;  // "1h", "4h", "24h"
  oi_ranking_limit?: number;

  // NetFlow ranking data (institutional/retail fund flow ranking)
  enable_netflow_ranking?: boolean;
  netflow_ranking_duration?: string;  // "1h", "4h", "24h"
  netflow_ranking_limit?: number;

  // Price ranking data (gainers/losers ranking)
  enable_price_ranking?: boolean;
  price_ranking_duration?: string;  // "1h", "4h", "24h" or "1h,4h,24h"
  price_ranking_limit?: number;
}

export interface KlineConfig {
  primary_timeframe: string;
  primary_count: number;
  longer_timeframe?: string;
  longer_count?: number;
  enable_multi_timeframe: boolean;
  // Added: support selecting multiple timeframes
  selected_timeframes?: string[];
  // Optional per-timeframe bar count overrides (e.g. { "15m": 12, "1h": 6, "4h": 4 })
  timeframe_counts?: Record<string, number>;
}

export interface ExternalDataSource {
  name: string;
  type: 'api' | 'webhook';
  url: string;
  method: string;
  headers?: Record<string, string>;
  data_path?: string;
  refresh_secs?: number;
  /** P24a: when true the engine skips this source at fetch time. */
  disabled?: boolean;
}

export interface RiskControlConfig {
  // Max number of coins held simultaneously (CODE ENFORCED)
  max_positions: number;

  // Trading Leverage - exchange leverage for opening positions (AI guided)
  btc_eth_max_leverage: number;    // BTC/ETH max exchange leverage
  altcoin_max_leverage: number;    // Altcoin max exchange leverage

  // Position Value Ratio - single position notional value / account equity (CODE ENFORCED)
  // Max position value = equity × this ratio
  btc_eth_max_position_value_ratio?: number;     // default: 5 (hard per-position cap)
  altcoin_max_position_value_ratio?: number;     // default: 5 (hard per-position cap)

  // Risk Parameters
  max_margin_usage: number;        // Max margin utilization, e.g. 0.9 = 90% (CODE ENFORCED)
  min_position_size: number;       // Min position size in USDT (CODE ENFORCED)
  min_risk_reward_ratio: number;   // Min take_profit / stop_loss ratio (AI guided)
  min_confidence: number;          // Min AI confidence to open position (AI guided)

  // P42 execution guards (CODE ENFORCED, opt-in: 0/false = off)
  max_risk_per_trade_pct?: number;    // Cap one open's stop-loss risk at this % of equity (size is trimmed)
  min_stop_atr_multiple?: number;     // Reject stops closer than this × primary-timeframe ATR14
  require_structural_stop?: boolean;  // Reject stops not beyond the computed swing point
  guard_pricing_mode?: boolean;       // P42.3: price structural/R:R breaches by size instead of rejecting
  p43_hard_gates?: boolean;           // P43: kernel-enforce the H1-H8 entry rules for long opens

  // P44 profit protector (CODE ENFORCED, opt-in via mode)
  protector_mode?: string;            // "" / "off" = disabled, "shadow" = log-only, "live" = execute
  protector_trigger_r?: number;       // Peak R that arms the partial + breakeven (0 = default 1.0)
  protector_partial_ratio?: number;   // Fraction banked at the trigger (0 = breakeven-only)
  protector_be_buffer_r?: number;     // Breakeven stop offset in R (0 = default 0.05)
  protector_trail_start_r?: number;   // Peak R where trailing starts (0 = default 1.2)
  protector_trail_offset_r?: number;  // Trail distance behind the peak in R (0 = default 0.5)
  // P45/P1-2 stagnation exit (CODE ENFORCED, opt-in via mode)
  stagnation_mode?: string;           // "" = disabled, "shadow" = log-only, "live" = execute
  stagnation_hold_minutes?: number;   // Hold time before the guard can fire (0 = default 90)
  stagnation_peak_max_r?: number;     // Peak R ceiling for "never developed" (0 = default 0.8)
  stagnation_cur_max_r?: number;      // Current R ceiling at fire time (0 = default 0.25)
  stagnation_floor_r?: number;        // Stop floor in R once stagnated (0 = default -0.4)
}

// --- Strategy validation tools (preview-prompt / test-run / estimate-tokens) ---

export interface PreviewPromptResult {
  system_prompt: string
  prompt_variant: string
  config_summary: {
    coin_source: string
    primary_tf: string
    btc_eth_leverage: number
    altcoin_leverage: number
    max_positions: number
  }
}

export interface TestRunCandidate {
  symbol: string
  sources?: string[]
}

export interface StrategyTestRunResult {
  system_prompt: string
  user_prompt: string
  candidate_count: number
  candidates: TestRunCandidate[]
  prompt_variant: string
  ai_response: string
  ai_error?: string
  note?: string
}

export interface TokenEstimateBreakdown {
  system_prompt: number
  market_data: number
  ranking_data: number
  quant_data: number
  fixed_overhead: number
}

export interface TokenEstimateModelLimit {
  name: string
  context_limit: number
  usage_pct: number
  level: string
}

export interface TokenEstimate {
  total: number
  breakdown: TokenEstimateBreakdown
  model_limits: TokenEstimateModelLimit[]
  suggestions?: string[]
}

/** One decision parsed out of a test-run AI response (kernel.Decision shape). */
export interface TestRunDecision {
  symbol: string
  action: string
  leverage?: number
  position_size_usd?: number
  stop_loss?: number
  take_profit?: number
  confidence?: number
  risk_usd?: number
  reasoning?: string
}
