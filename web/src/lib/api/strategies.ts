import type {
  PreviewPromptResult,
  Strategy,
  StrategyConfig,
  StrategyTestRunResult,
  TokenEstimate,
} from '../../types'
import { API_BASE, httpClient } from './helpers'

export const strategyApi = {
  async getStrategies(): Promise<Strategy[]> {
    const result = await httpClient.get<{ strategies: Strategy[] }>(`${API_BASE}/strategies`)
    if (!result.success) throw new Error('Failed to fetch strategy list')
    const strategies = result.data?.strategies
    return Array.isArray(strategies) ? strategies : []
  },

  async getStrategy(strategyId: string): Promise<Strategy> {
    const result = await httpClient.get<Strategy>(`${API_BASE}/strategies/${strategyId}`)
    if (!result.success) throw new Error(result.message || 'Failed to fetch strategy')
    return result.data!
  },

  async getActiveStrategy(): Promise<Strategy> {
    const result = await httpClient.get<Strategy>(`${API_BASE}/strategies/active`)
    if (!result.success) throw new Error('Failed to fetch active strategy')
    return result.data!
  },

  async getDefaultStrategyConfig(): Promise<StrategyConfig> {
    const result = await httpClient.get<StrategyConfig>(`${API_BASE}/strategies/default-config`)
    if (!result.success) throw new Error('Failed to fetch default strategy config')
    return result.data!
  },

  async createStrategy(data: {
    name: string
    description: string
    config: StrategyConfig
  }): Promise<Strategy> {
    const result = await httpClient.post<Strategy>(`${API_BASE}/strategies`, data)
    if (!result.success) throw new Error(result.message || 'Failed to create strategy')
    return result.data!
  },

  async updateStrategy(
    strategyId: string,
    data: {
      name?: string
      description?: string
      config?: StrategyConfig
    }
  ): Promise<Strategy> {
    const result = await httpClient.put<Strategy>(`${API_BASE}/strategies/${strategyId}`, data)
    if (!result.success) throw new Error('Failed to update strategy')
    return result.data!
  },

  async deleteStrategy(strategyId: string): Promise<void> {
    const result = await httpClient.delete(`${API_BASE}/strategies/${strategyId}`)
    if (!result.success) throw new Error('Failed to delete strategy')
  },

  async activateStrategy(strategyId: string): Promise<Strategy> {
    const result = await httpClient.post<Strategy>(`${API_BASE}/strategies/${strategyId}/activate`)
    if (!result.success) throw new Error('Failed to activate strategy')
    return result.data!
  },

  async duplicateStrategy(strategyId: string): Promise<Strategy> {
    const result = await httpClient.post<Strategy>(`${API_BASE}/strategies/${strategyId}/duplicate`)
    if (!result.success) throw new Error('Failed to duplicate strategy')
    return result.data!
  },

  /**
   * Preview the full system prompt the given (working) config would
   * generate. Pure computation on the server — no AI call, no trading.
   */
  async previewPrompt(config: StrategyConfig): Promise<PreviewPromptResult> {
    const result = await httpClient.request<PreviewPromptResult>(
      `${API_BASE}/strategies/preview-prompt`,
      { method: 'POST', data: { config }, silent: true }
    )
    if (!result.success) throw new Error('Failed to preview prompt')
    return result.data!
  },

  /**
   * Run one analysis cycle for the given config WITHOUT executing anything:
   * the server builds the real prompts from live market data and, when a
   * model is selected, asks the AI for its decisions. The endpoint has no
   * order-execution path — it only returns the AI's response text.
   */
  async testRunStrategy(
    config: StrategyConfig,
    aiModelId?: string
  ): Promise<StrategyTestRunResult> {
    const result = await httpClient.request<StrategyTestRunResult>(
      `${API_BASE}/strategies/test-run`,
      {
        method: 'POST',
        data: {
          config,
          ai_model_id: aiModelId || '',
          run_real_ai: !!aiModelId,
        },
        timeout: 180_000,
        silent: true,
      }
    )
    if (!result.success) throw new Error('Failed to run strategy test run')
    return result.data!
  },

  /**
   * Estimate the per-cycle prompt token usage of a config (pure
   * computation, input side only).
   */
  async estimateTokens(config: StrategyConfig): Promise<TokenEstimate> {
    const result = await httpClient.request<TokenEstimate>(
      `${API_BASE}/strategies/estimate-tokens`,
      { method: 'POST', data: { config }, silent: true }
    )
    if (!result.success) throw new Error('Failed to estimate tokens')
    return result.data!
  },

  /**
   * Strategy market (P24b): list published strategies. Payloads are
   * whitelist-serialized server-side — no raw config ever crosses here.
   */
  async getMarketStrategies(): Promise<PublicStrategyView[]> {
    const result = await httpClient.get<{ strategies: PublicStrategyView[] }>(
      `${API_BASE}/strategies/market`,
      { silent: true }
    )
    if (!result.success) throw new Error('Failed to fetch strategy market')
    const strategies = result.data?.strategies
    return Array.isArray(strategies) ? strategies : []
  },

  async getMarketStrategy(id: string): Promise<PublicStrategyView> {
    const result = await httpClient.get<PublicStrategyView>(
      `${API_BASE}/strategies/market/${id}`,
      { silent: true }
    )
    if (!result.success) throw new Error('Failed to fetch strategy detail')
    return result.data!
  },

  async cloneMarketStrategy(id: string): Promise<{ id: string }> {
    const result = await httpClient.request<{ id: string }>(
      `${API_BASE}/strategies/market/${id}/clone`,
      { method: 'POST', silent: true }
    )
    if (!result.success) throw new Error('Failed to clone strategy')
    return result.data!
  },
}

/** Structural digest of a published strategy's config (detail view only,
 * and only when the author enabled config visibility). Never contains
 * prompt text, data-source URLs, or credentials. */
export interface PublicConfigSummary {
  strategy_type: string
  language?: string
  coin_source_type?: string
  timeframes?: string[]
  enabled_indicators?: string[]
  max_positions?: number
  btc_eth_max_leverage?: number
  altcoin_max_leverage?: number
  min_confidence?: number
  grid_symbol?: string
  grid_count?: number
}

/** Whitelist-serialized public view of a published strategy. */
export interface PublicStrategyView {
  id: string
  name: string
  description: string
  author: string
  strategy_type: string
  config_visible: boolean
  used_by: number
  created_at: string
  updated_at: string
  config_summary?: PublicConfigSummary
}
