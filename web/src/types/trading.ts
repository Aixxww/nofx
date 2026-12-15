export interface SystemStatus {
  trader_id: string
  trader_name: string
  ai_model: string
  is_running: boolean
  start_time: string
  runtime_minutes: number
  call_count: number
  initial_balance: number
  scan_interval: string
  // stop_until / last_reset_time removed (P1-T9): dead backend fields
  stop_until?: string
  last_reset_time?: string
  ai_provider: string
  strategy_type?: 'ai_trading' | 'grid_trading'
  grid_symbol?: string
  /** Runtime health: true when AI failed repeatedly and no new positions open. */
  safe_mode?: boolean
  safe_mode_reason?: string
  trading_blocked?: boolean
  trading_error?: string
  trading_checked_at?: string
  /** Claw402 AI fee wallet health, observed by the run loop. */
  ai_wallet_status?: 'ok' | 'low' | 'empty' | 'unknown'
  ai_wallet_balance_usdc?: number
  ai_wallet_checked_at?: string
}

export interface AccountInfo {
  total_equity: number
  wallet_balance: number
  unrealized_profit: number // Unrealized PnL (official value from the exchange API)
  available_balance: number
  total_pnl: number
  total_pnl_pct: number
  initial_balance: number
  daily_pnl: number
  position_count: number
  margin_used: number
  margin_used_pct: number
}

export interface Position {
  symbol: string
  side: string
  entry_price: number
  mark_price: number
  quantity: number
  leverage: number
  unrealized_pnl: number
  unrealized_pnl_pct: number
  liquidation_price: number
  margin_used: number
  /** Position lifecycle row (P9a), present when the position is tracked. */
  lifecycle_id?: number
  lifecycle_state?: string
}

export interface DecisionAction {
  action: string
  symbol: string
  quantity: number
  leverage: number
  price: number
  stop_loss?: number      // Stop loss price
  take_profit?: number    // Take profit price
  confidence?: number     // AI confidence (0-100)
  reasoning?: string      // Brief reasoning
  order_id: number
  timestamp: string
  success: boolean
  blocked?: boolean // P44: gate-blocked (throttle/daily-loss) — not an execution failure
  error?: string
}

export interface AccountSnapshot {
  total_balance: number
  available_balance: number
  total_unrealized_profit: number
  position_count: number
  margin_used_pct: number
}

export interface DecisionRecord {
  timestamp: string
  cycle_number: number
  system_prompt: string
  input_prompt: string
  cot_trace: string
  decision_json: string
  account_state: AccountSnapshot
  positions: any[]
  candidate_coins: string[]
  decisions: DecisionAction[]
  execution_log: string[]
  success: boolean
  error_message?: string
  /** AI call duration in ms. 0/absent when the cycle made no AI call. */
  ai_request_duration_ms?: number
  /**
   * Token usage of the AI call that produced this record. All zero/absent
   * means "not measured" (historical records, or a provider that returned
   * no usage) — never render zeros as if they were measured values.
   */
  input_tokens?: number
  output_tokens?: number
  total_tokens?: number
}

export interface Statistics {
  total_cycles: number
  successful_cycles: number
  failed_cycles: number
  total_open_positions: number
  total_close_positions: number
}

// Full trade-quality metrics from GET /api/statistics/full (store.TraderStats).
// Derived from CLOSED positions — the same numbers the AI sees each cycle.
export interface TraderFullStats {
  total_trades: number
  win_trades: number
  loss_trades: number
  win_rate: number // percentage, 0-100
  profit_factor: number
  sharpe_ratio: number
  total_pnl: number
  total_fee: number
  avg_win: number
  avg_loss: number
  /** Percent, not a fraction: 18.5 means -18.5% peak drawdown. */
  max_drawdown_pct: number
}

// Post-hoc candidate scores from GET /api/signals/scores (P9b). Plan
// aggregates grade candidates the LLM acted on (first-hit TP/SL, fee-net
// R); horizon aggregates grade watch-only candidates at 24h. avg_fee_net_r
// is absent when the group has no finalized plan rows — render as "—",
// never as 0.
export interface SignalScoreGroup {
  key: string
  plan_n: number
  plan_wins: number
  plan_win_rate: number // percentage, 0-100
  avg_fee_net_r?: number
  horizon_n: number // finalized 24h horizon rows
  avg_fwd_pct?: number
  avg_mfe_pct?: number
  avg_mae_pct?: number
}

export interface SignalScoresResponse {
  trader_id: string
  days: number
  tracking: number // rows still being tracked
  by_source: SignalScoreGroup[]
  by_symbol: SignalScoreGroup[]
}

// AI token burn-rate from GET /api/decisions/cost (P9c). Burn-rate only:
// no provider balance is fetchable in this codebase, so no money runway
// is shown. Averages are over measured cycles only (total_tokens > 0).
export interface DecisionCostWindow {
  decisions: number
  measured_decisions: number
  total_tokens: number
  input_tokens: number
  output_tokens: number
  avg_tokens_per_decision: number
  avg_latency_ms: number
}

export interface DecisionCostStats {
  trader_id: string
  today: DecisionCostWindow
  last_7_days: DecisionCostWindow
  decisions_per_day: number
  tokens_per_day: number
}

// AI Trading related types
export interface TraderInfo {
  trader_id: string
  trader_name: string
  ai_model: string
  exchange_id?: string
  is_running?: boolean
  startup_warning?: string
  show_in_competition?: boolean
  strategy_id?: string
  strategy_name?: string
  custom_prompt?: string
  use_ai500?: boolean
  use_oi_top?: boolean
  system_prompt_template?: string
}

// Competition related types
export interface CompetitionTraderData {
  trader_id: string
  trader_name: string
  ai_model: string
  exchange: string
  total_equity: number
  total_pnl: number
  total_pnl_pct: number
  position_count: number
  margin_used_pct: number
  is_running: boolean
}

export interface CompetitionData {
  traders: CompetitionTraderData[]
  count: number
}

// Trader Configuration Data for View Modal
export interface TraderConfigData {
  trader_id?: string
  trader_name: string
  ai_model: string
  exchange_id: string
  strategy_id?: string  // Strategy ID
  strategy_name?: string  // Strategy name
  is_cross_margin: boolean
  show_in_competition: boolean  // Whether to show in the competition arena
  scan_interval_minutes: number
  initial_balance: number
  is_running: boolean
  /** Daily-loss circuit-breaker limit (% of UTC day-start equity); 0 = off. */
  max_daily_loss?: number
  // DEPRECATED legacy fields: the engine ignores them (real leverage caps
  // live in the strategy's risk_control). Still returned by the API only
  // because the terminal RiskRadar reads them; do not add new consumers.
  btc_eth_leverage?: number
  altcoin_leverage?: number
  custom_prompt?: string
  override_base_prompt?: boolean
  // P24a: trading_symbols / system_prompt_template / use_ai500 / use_oi_top
  // removed together with the dead backend surface.
}

// Position History Types
export interface HistoricalPosition {
  id: number
  trader_id: string
  exchange_id: string
  exchange_type: string
  symbol: string
  side: string
  quantity: number
  entry_quantity: number
  entry_price: number
  entry_order_id: string
  /** Epoch milliseconds. */
  entry_time: number
  exit_price: number
  exit_order_id: string
  /** Epoch milliseconds. */
  exit_time: number
  realized_pnl: number
  fee: number
  leverage: number
  status: string
  close_reason: string
  created_at: string
  updated_at: string
}

// Matches Go TraderStats struct exactly
export interface TraderStats {
  total_trades: number
  win_trades: number
  loss_trades: number
  win_rate: number
  profit_factor: number
  sharpe_ratio: number
  total_pnl: number
  total_fee: number
  avg_win: number
  avg_loss: number
  max_drawdown_pct: number
}

// Matches Go SymbolStats struct exactly
export interface SymbolStats {
  symbol: string
  total_trades: number
  win_trades: number
  win_rate: number
  /** Gross realized PnL (price PnL; commissions are in total_fee). */
  total_pnl: number
  /** Summed commission accumulated on the symbol's closed positions. */
  total_fee: number
  /** Net PnL after fees: total_pnl - total_fee. */
  net_pnl: number
  avg_pnl: number
  avg_hold_mins: number
}

// Matches Go DirectionStats struct exactly
export interface DirectionStats {
  side: string
  trade_count: number
  win_rate: number
  total_pnl: number
  avg_pnl: number
}

export interface PositionHistoryResponse {
  positions: HistoricalPosition[]
  stats: TraderStats | null
  symbol_stats: SymbolStats[]
  direction_stats: DirectionStats[]
}

// Grid Risk Information for frontend display
export interface GridRiskInfo {
  // Leverage info
  current_leverage: number
  effective_leverage: number
  recommended_leverage: number

  // Position info
  current_position: number
  max_position: number
  position_percent: number

  // Liquidation info
  liquidation_price: number
  liquidation_distance: number

  // Market state
  regime_level: string

  // Box state
  short_box_upper: number
  short_box_lower: number
  mid_box_upper: number
  mid_box_lower: number
  long_box_upper: number
  long_box_lower: number
  current_price: number

  // Breakout state
  breakout_level: string
  breakout_direction: string
}
