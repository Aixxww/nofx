import type {
  SystemStatus,
  AccountInfo,
  Position,
  DecisionRecord,
  Statistics,
  TraderFullStats,
  SignalScoresResponse,
  DecisionCostStats,
  CompetitionData,
  PositionHistoryResponse,
} from '../../types'
import { API_BASE, httpClient } from './helpers'

export interface Kline {
  openTime: number
  open: number
  high: number
  low: number
  close: number
  volume: number
  closeTime: number
}

export interface MarketSymbol {
  symbol: string
  display?: string
  name: string
  category: 'crypto' | 'stock' | 'forex' | 'commodity' | 'index' | string
  exchange?: string
  volume_24h?: number
  mark_price?: number
  change_24h_pct?: number
  prev_day_price?: number
  maxLeverage?: number
  sz_decimals?: number
}

export interface SymbolListResponse {
  exchange: string
  symbols: MarketSymbol[]
  count: number
}

// ── Local cost/liquidation map (GET /api/market/costmap, P10) ──────
// Model-estimated structure computed in-process from Binance klines and
// the local snapshot tables: per-bucket long/short cost basis and
// liquidation fuel, five derived structure signals with leans, and key
// levels. Every payload is an estimate (estimate=true) — there is no
// measured-position feed behind it.
export type CostMapLean = 'bullish' | 'bearish' | 'neutral'

export interface CostMapBin {
  px: number
  bucketStartPrice: number
  bucketEndPrice: number
  longCost: number
  shortCost: number
  longLiq: number
  shortLiq: number
}

export interface CostMapCluster {
  price: number
  distancePct: number
  notional: number
}

export interface CostMapSignals {
  trappedPressure: {
    longPnl: number
    shortPnl: number
    netPnl: number
    trappedLong: number
    trappedShort: number
    lean: CostMapLean
  }
  densestCost: {
    price: number
    distancePct: number
    zoneLow: number
    zoneHigh: number
    lean: CostMapLean
  }
  nearestTrapped: {
    above?: CostMapCluster | null
    below?: CostMapCluster | null
    lean: CostMapLean
  }
  liquidationFuel: {
    fuelUp: number
    fuelDown: number
    ratio: number
    lean: CostMapLean
  }
  supportResistance: {
    support?: CostMapCluster | null
    resistance?: CostMapCluster | null
    lean: CostMapLean
  }
}

export interface CostMapPayload {
  symbol: string
  markPrice: number
  estimate: true
  /** true when the symbol has no Binance USDT perpetual market (P14):
   * a typed not-supported result, rendered as a neutral note. */
  notSupported?: boolean
  meta: {
    model: string
    assumptionsVersion: string
    lookbackDays: number
    timeframe: string
    binCount: number
    binStep: number
    rangePct: number
    oiCalibrated: boolean
    oiUsed?: number
    cached: boolean
    computedAt: string
  }
  bins: CostMapBin[]
  signals: CostMapSignals
  keyLevels: {
    densestCostPrice: number
    maxLiquidationPrice: number
    maxLiquidationDistancePct: number
  }
}

export const dataApi = {
  async getSymbols(exchange = 'hyperliquid-xyz'): Promise<SymbolListResponse> {
    const result = await httpClient.get<SymbolListResponse>(
      `${API_BASE}/symbols?exchange=${encodeURIComponent(exchange)}`
    )
    if (!result.success) throw new Error('Failed to fetch symbol list')
    return result.data || { exchange, symbols: [], count: 0 }
  },

  // Local model-estimated cost/liquidation map (P10). Computed
  // server-side from klines + snapshot OI; see CostMapPayload.
  async getCostMap(symbol: string): Promise<CostMapPayload> {
    const result = await httpClient.get<CostMapPayload>(
      `${API_BASE}/market/costmap?symbol=${encodeURIComponent(symbol)}`
    )
    if (!result.success)
      throw new Error(result.message || 'Failed to fetch cost map')
    return result.data!
  },

  async getStatus(traderId?: string, silent?: boolean): Promise<SystemStatus> {
    const url = traderId
      ? `${API_BASE}/status?trader_id=${traderId}`
      : `${API_BASE}/status`
    const result = await httpClient.request<SystemStatus>(url, { silent })
    if (!result.success) throw new Error('Failed to fetch system status')
    return result.data!
  },

  async getAccount(traderId?: string, silent?: boolean): Promise<AccountInfo> {
    const url = traderId
      ? `${API_BASE}/account?trader_id=${traderId}`
      : `${API_BASE}/account`
    const result = await httpClient.request<AccountInfo>(url, { silent })
    if (!result.success) throw new Error('Failed to fetch account info')
    return result.data!
  },

  async getPositions(
    traderId?: string,
    silent?: boolean,
    exchangeId?: string
  ): Promise<Position[]> {
    const url = exchangeId
      ? `${API_BASE}/positions?exchange_id=${encodeURIComponent(exchangeId)}`
      : traderId
        ? `${API_BASE}/positions?trader_id=${encodeURIComponent(traderId)}`
        : `${API_BASE}/positions`
    const result = await httpClient.request<Position[]>(url, { silent })
    if (!result.success) throw new Error('Failed to fetch positions')
    return result.data!
  },

  async getDecisions(traderId?: string): Promise<DecisionRecord[]> {
    const url = traderId
      ? `${API_BASE}/decisions?trader_id=${traderId}`
      : `${API_BASE}/decisions`
    const result = await httpClient.get<DecisionRecord[]>(url)
    if (!result.success) throw new Error('Failed to fetch decision logs')
    return result.data!
  },

  async getLatestDecisions(
    traderId?: string,
    limit: number = 5,
    silent?: boolean
  ): Promise<DecisionRecord[]> {
    const params = new URLSearchParams()
    if (traderId) {
      params.append('trader_id', traderId)
    }
    params.append('limit', limit.toString())

    const result = await httpClient.request<DecisionRecord[]>(
      `${API_BASE}/decisions/latest?${params}`,
      { silent }
    )
    if (!result.success) throw new Error('Failed to fetch latest decisions')
    return result.data!
  },

  async getStatistics(
    traderId?: string,
    silent?: boolean
  ): Promise<Statistics> {
    const url = traderId
      ? `${API_BASE}/statistics?trader_id=${traderId}`
      : `${API_BASE}/statistics`
    const result = await httpClient.request<Statistics>(url, { silent })
    if (!result.success) throw new Error('Failed to fetch statistics')
    return result.data!
  },

  async getFullStats(
    traderId?: string,
    silent?: boolean
  ): Promise<TraderFullStats> {
    const url = traderId
      ? `${API_BASE}/statistics/full?trader_id=${traderId}`
      : `${API_BASE}/statistics/full`
    const result = await httpClient.request<TraderFullStats>(url, { silent })
    if (!result.success) throw new Error('Failed to fetch full statistics')
    return result.data!
  },

  // Post-hoc candidate scoreboard (P9b): per-source / per-symbol plan
  // win rate + avg fee-net R and 24h forward metrics.
  async getSignalScores(
    traderId: string,
    days = 30,
    silent?: boolean
  ): Promise<SignalScoresResponse> {
    const url = `${API_BASE}/signals/scores?trader_id=${traderId}&days=${days}`
    const result = await httpClient.request<SignalScoresResponse>(url, { silent })
    if (!result.success) throw new Error('Failed to fetch signal scores')
    return result.data!
  },

  // AI token burn-rate (P9c): today / last 7d usage and averages.
  async getDecisionCost(
    traderId: string,
    silent?: boolean
  ): Promise<DecisionCostStats> {
    const url = `${API_BASE}/decisions/cost?trader_id=${traderId}`
    const result = await httpClient.request<DecisionCostStats>(url, { silent })
    if (!result.success) throw new Error('Failed to fetch decision cost')
    return result.data!
  },

  async getKlines(
    symbol: string,
    interval = '5m',
    exchange = 'hyperliquid',
    limit = 60,
    silent?: boolean
  ): Promise<Kline[]> {
    const params = new URLSearchParams({
      symbol,
      interval,
      exchange,
      limit: String(limit),
    })
    const result = await httpClient.request<Kline[]>(
      `${API_BASE}/klines?${params}`,
      { silent }
    )
    if (!result.success) throw new Error('Failed to fetch klines')
    return result.data!
  },

  async getEquityHistory(traderId?: string, silent?: boolean): Promise<any[]> {
    const url = traderId
      ? `${API_BASE}/equity-history?trader_id=${traderId}`
      : `${API_BASE}/equity-history`
    const result = await httpClient.request<any[]>(url, { silent })
    if (!result.success) throw new Error('Failed to fetch equity history')
    return result.data!
  },

  async getEquityHistoryBatch(
    traderIds: string[],
    hours?: number
  ): Promise<any> {
    const result = await httpClient.post<any>(
      `${API_BASE}/equity-history-batch`,
      { trader_ids: traderIds, hours: hours || 0 }
    )
    if (!result.success) throw new Error('Failed to fetch batch equity history')
    return result.data!
  },

  async getTopTraders(): Promise<any[]> {
    const result = await httpClient.get<any[]>(`${API_BASE}/top-traders`)
    if (!result.success) throw new Error('Failed to fetch top traders')
    return result.data!
  },

  async getPublicTraderConfig(traderId: string): Promise<any> {
    const result = await httpClient.get<any>(
      `${API_BASE}/traders/${traderId}/public-config`
    )
    if (!result.success) throw new Error('Failed to fetch public trader config')
    return result.data!
  },

  async getCompetition(): Promise<CompetitionData> {
    const result = await httpClient.get<CompetitionData>(
      `${API_BASE}/competition`
    )
    if (!result.success) throw new Error('Failed to fetch competition data')
    return result.data!
  },

  async getPositionHistory(
    traderId: string,
    limit: number = 100,
    silent?: boolean
  ): Promise<PositionHistoryResponse> {
    const result = await httpClient.request<PositionHistoryResponse>(
      `${API_BASE}/positions/history?trader_id=${traderId}&limit=${limit}`,
      { silent }
    )
    if (!result.success) throw new Error('Failed to fetch position history')
    return result.data!
  },
}
