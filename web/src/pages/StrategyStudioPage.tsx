import { useCallback, useEffect, useMemo, useState } from 'react'
import { useNavigate } from 'react-router-dom'
import {
  Bot,
  Check,
  Copy,
  Download,
  LayoutGrid,
  Loader2,
  Plus,
  RefreshCw,
  Save,
  Search,
  Shield,
  Sparkles,
  Trash2,
  TriangleAlert,
  Upload,
  X,
} from 'lucide-react'
import { useAuth } from '../contexts/AuthContext'
import { useLanguage } from '../contexts/LanguageContext'
import { DeepVoidBackground } from '../components/common/DeepVoidBackground'
import { StrategyValidationPanel } from '../components/strategy/StrategyValidationPanel'
import { PromptSectionsEditor } from '../components/strategy/PromptSectionsEditor'
import { ExternalDataSourcesEditor } from '../components/strategy/ExternalDataSourcesEditor'
import {
  GridConfigEditor,
  defaultGridConfig,
} from '../components/strategy/GridConfigEditor'
import { api } from '../lib/api'
import { confirmToast, notify } from '../lib/notify'
import type {
  AI500ScoreWeights,
  AIStrategyConfig,
  CoinSourceConfig,
  GridStrategyConfig,
  IndicatorConfig,
  KlineConfig,
  RiskControlConfig,
  Strategy,
  StrategyConfig,
} from '../types'
import { launchAutopilot } from '../lib/launch/launchAutopilot'
import {
  evaluateRiskWarnings,
  riskWarningText,
  worstRiskWarningLevel,
  type RiskWarning,
} from '../lib/riskWarnings'
import { t as translate, type Language } from '../i18n/translations'
import {
  FUNNEL_POOL_DEPTH_AUTO,
  FUNNEL_POOL_DEPTH_OPTIONS,
  FUNNEL_SEND_QUOTA_AUTO,
  FUNNEL_SEND_QUOTA_MAX,
  hasNoFunnelSide,
  passThroughFunnelFields,
  poolDepthPatch,
  regimeGatePatch,
  resolveFunnelSettings,
  selectionModePatch,
  sendQuotaPatch,
  sideModePatch,
} from '../lib/ai500Funnel'
import { buildCopyStrategyPayload } from '../lib/copyStrategy'
import type { MarketSymbol } from '../lib/api/data'
import { buildDashboardPath, ROUTES } from '../router/paths'

const API_BASE = import.meta.env.VITE_API_BASE || ''

type Scope =
  'all' | 'crypto' | 'stock' | 'commodity' | 'index' | 'forex' | 'pre_ipo'

const scopeOptions: Array<{ value: Scope; zh: string; en: string }> = [
  { value: 'all', zh: '全部市场', en: 'All Markets' },
  { value: 'stock', zh: '美股', en: 'US Stocks' },
  { value: 'crypto', zh: '加密货币', en: 'Crypto' },
  { value: 'commodity', zh: '大宗商品', en: 'Commodities' },
  { value: 'index', zh: '指数', en: 'Indices' },
  { value: 'forex', zh: '外汇', en: 'FX' },
  { value: 'pre_ipo', zh: 'Pre-IPO', en: 'Pre-IPO' },
]

const timeframeOptions = ['5m', '15m', '30m', '1h', '4h', '1d']
// Engine cap for selected_timeframes (store.MaxTimeframes).
const MAX_TIMEFRAMES = 4
const barCountOptions = [20, 30, 50]
const topNOptions = [10, 20, 30, 50]

const text = (language: string, zh: string, en: string) =>
  language === 'zh' ? zh : en

type Profile = 'careful' | 'balanced' | 'active'

const profileOptions: Array<{
  value: Profile
  zh: string
  en: string
  zhNote: string
  enNote: string
  maxPositions: number
  leverage: number
  confidence: number
  topN: number
  timeframe: string
  bars: number
  margin: number
  promptZh: string
  promptEn: string
}> = [
  {
    value: 'careful',
    zh: '稳健',
    en: 'Careful',
    zhNote: '交易更少，只做信号一致的机会',
    enNote: 'Fewer trades, only aligned signals',
    maxPositions: 1,
    leverage: 10,
    confidence: 82,
    topN: 5,
    timeframe: '1h',
    bars: 30,
    margin: 1.0,
    promptZh:
      '稳健模式：只交易已配置的标的池；要求多周期信号一致确认，并以原始 K 线为主要上下文。',
    promptEn:
      'Careful mode: trade only the configured universe; require aligned multi-timeframe confirmation and treat raw candles as the primary context.',
  },
  {
    value: 'balanced',
    zh: '平衡',
    en: 'Balanced',
    zhNote: '机会与风险的推荐平衡',
    enNote: 'Recommended balance of opportunity and risk',
    maxPositions: 2,
    leverage: 10,
    confidence: 75,
    topN: 5,
    timeframe: '15m',
    bars: 30,
    margin: 1.0,
    promptZh:
      '平衡模式：优先已配置标的池中最强的标的，趋势完好时持有。',
    promptEn:
      'Balanced mode: prioritize the strongest symbols in the configured universe and hold while their trend remains intact.',
  },
  {
    value: 'active',
    zh: '积极',
    en: 'Active',
    zhNote: '更快的趋势捕捉与更多持仓',
    enNote: 'Faster trend capture with more positions',
    maxPositions: 3,
    leverage: 10,
    confidence: 68,
    topN: 8,
    timeframe: '5m',
    bars: 50,
    margin: 1.0,
    promptZh:
      '积极模式：快速跟随强趋势变化，持有至趋势反转、转中性或标的离开标的池。',
    promptEn:
      'Active mode: follow strong trend changes quickly and keep positions until the trend turns, becomes neutral, or the symbol leaves the universe.',
  },
]

const coinSourceOptions: Array<{
  value: CoinSourceType
  zh: string
  en: string
  zhDesc: string
  enDesc: string
}> = [
  {
    value: 'static',
    zh: '固定标的池',
    en: 'Pinned universe',
    zhDesc: '只交易你手动固定的标的（最多 10 个）。',
    enDesc: 'Trade only the symbols you pin manually (up to 10).',
  },
  {
    value: 'hyper_main',
    zh: 'Hyperliquid 主板',
    en: 'Hyperliquid main board',
    zhDesc: '按 24h 成交量跟随 Hyperliquid 主板 Top N，每个周期刷新。数据来自 Hyperliquid。',
    enDesc:
      'Follow the Hyperliquid main board Top N by 24h volume, refreshed every cycle. Data from Hyperliquid.',
  },
  {
    value: 'hyper_all',
    zh: 'Hyperliquid 全部永续',
    en: 'All Hyperliquid perps',
    zhDesc: 'Hyperliquid 全部永续合约。数据来自 Hyperliquid。',
    enDesc: 'Every Hyperliquid perpetual contract. Data from Hyperliquid.',
  },
  {
    value: 'hyper_rank',
    zh: 'Hyperliquid 动态榜',
    en: 'Hyperliquid rank board',
    zhDesc: '按分类（股票/商品/指数/外汇/加密等）与方向（涨幅/跌幅/成交量）动态排名。数据来自 Hyperliquid。',
    enDesc:
      'Dynamic ranking by category (stocks, commodities, indices, FX, crypto…) and direction (gainers, losers, volume). Data from Hyperliquid.',
  },
  {
    value: 'ai500',
    zh: 'AI500 本地评分榜',
    en: 'AI500 local score board',
    zhDesc: '每 5 分钟扫描币安 USD-M 全市场，按流动性、动量与 OI 增量打分取 Top N。数据来自币安（本地快照）。',
    enDesc:
      'Scans the full Binance USD-M market every 5 minutes and ranks by liquidity, momentum and OI change. Data from Binance (local snapshot).',
  },
  {
    value: 'oi_top',
    zh: 'OI 增幅榜',
    en: 'OI increase board',
    zhDesc: '币安合约持仓量增幅最大的 Top N，适合关注做多动能。数据来自币安（本地快照）。',
    enDesc:
      'Top N by open-interest growth on Binance futures. Data from Binance (local snapshot).',
  },
  {
    value: 'oi_low',
    zh: 'OI 降幅榜',
    en: 'OI decrease board',
    zhDesc: '币安合约持仓量降幅最大的 Top N，适合关注做空动能。数据来自币安（本地快照）。',
    enDesc:
      'Top N by open-interest decline on Binance futures. Data from Binance (local snapshot).',
  },
]

const hyperRankCategories: Array<{ value: string; zh: string; en: string }> = [
  { value: 'all', zh: '全部', en: 'All' },
  { value: 'stock', zh: '股票', en: 'Stocks' },
  { value: 'commodity', zh: '商品', en: 'Commodities' },
  { value: 'index', zh: '指数', en: 'Indices' },
  { value: 'forex', zh: '外汇', en: 'FX' },
  { value: 'pre_ipo', zh: 'Pre-IPO', en: 'Pre-IPO' },
  { value: 'crypto', zh: '加密', en: 'Crypto' },
]

const hyperRankDirections: Array<{ value: string; zh: string; en: string }> = [
  { value: 'gainers', zh: '涨幅', en: 'Gainers' },
  { value: 'losers', zh: '跌幅', en: 'Losers' },
  { value: 'volume', zh: '成交量', en: 'Volume' },
]

// Candidate-count options for board sources, aligned with the real
// backend caps: store.ClampLimits clamps ai500/oi board limits to
// store.MaxCandidateCoins (10) on save, and the engine clamps the
// hyper_rank limit to 10 as well (clampHyperRankLimit). Offering more
// than 10 would silently round-trip as 10, so 10 is the maximum here.
const boardLimitOptions = [3, 5, 8, 10]

// Merge the currently stored value into an option list so a select never
// silently jumps to a different value when the stored number is custom.
function withCurrentValue(options: number[], current?: number): number[] {
  if (current && current > 0 && !options.includes(current)) {
    return [...options, current].sort((a, b) => a - b)
  }
  return options
}

// Comma-separated indicator periods editor ("20, 50"). Commits on blur;
// an empty or invalid draft keeps the stored value.
function PeriodsInput({
  value,
  placeholder,
  onCommit,
}: {
  value?: number[]
  placeholder: string
  onCommit: (periods: number[]) => void
}) {
  const [draft, setDraft] = useState<string | null>(null)
  const shown = draft ?? (value && value.length > 0 ? value.join(', ') : '')
  return (
    <input
      value={shown}
      placeholder={placeholder}
      onChange={(event) => setDraft(event.target.value)}
      onBlur={() => {
        if (draft === null) return
        const parsed = draft
          .split(/[,\s]+/)
          .map((part) => parseInt(part, 10))
          .filter((n) => Number.isFinite(n) && n > 0)
        setDraft(null)
        if (parsed.length > 0) {
          onCommit(Array.from(new Set(parsed)))
        }
      }}
      className="w-28 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-2 py-1.5 text-xs text-nofx-text outline-hidden placeholder:text-nofx-text-muted/50"
    />
  )
}

// Comma-separated excluded-symbols editor. Keeps a local draft (remounted
// per strategy via key) and commits on blur / Enter; the backend filters
// excluded symbols out of every coin source. Preset chips for mainstream
// symbols sit above the input so common exclusions are one tap instead of
// typing full symbols by hand (P34).
const EXCLUDED_COIN_PRESETS = [
  'BTCUSDT',
  'ETHUSDT',
  'SOLUSDT',
  'BNBUSDT',
  'XRPUSDT',
  'DOGEUSDT',
  'ADAUSDT',
  'LINKUSDT',
  'AVAXUSDT',
  'LTCUSDT',
]

function parseExcludedCoins(raw: string): string[] {
  const parsed = raw
    .split(/[,\s]+/)
    .map((part) => part.trim().toUpperCase())
    .filter((part) => part.length > 0)
  return Array.from(new Set(parsed))
}

function ExcludedCoinsInput({
  value,
  placeholder,
  onCommit,
}: {
  value?: string[]
  placeholder: string
  onCommit: (coins: string[]) => void
}) {
  const [draft, setDraft] = useState<string | null>(null)
  const shown = draft ?? (value && value.length > 0 ? value.join(', ') : '')
  const commit = (raw: string) => {
    onCommit(parseExcludedCoins(raw))
  }
  // The chip row reflects the effective list: the in-progress draft while
  // typing, otherwise the committed value.
  const current = draft !== null ? parseExcludedCoins(draft) : (value ?? [])
  const togglePreset = (coin: string) => {
    const next = current.includes(coin)
      ? current.filter((c) => c !== coin)
      : [...current, coin]
    setDraft(next.join(', '))
    onCommit(next)
  }
  return (
    <div>
      <div className="mb-2 flex flex-wrap gap-1.5">
        {EXCLUDED_COIN_PRESETS.map((coin) => {
          const activeChip = current.includes(coin)
          return (
            <button
              key={coin}
              type="button"
              onClick={() => togglePreset(coin)}
              className={`rounded-full border px-2.5 py-1 text-xs transition ${
                activeChip
                  ? 'border-nofx-gold bg-nofx-gold/10 font-medium text-nofx-gold'
                  : 'border-[rgba(25,36,52,0.14)] text-nofx-text-muted hover:text-nofx-text'
              }`}
            >
              {coin}
            </button>
          )
        })}
      </div>
      <input
        value={shown}
        placeholder={placeholder}
        onChange={(event) => setDraft(event.target.value)}
        onBlur={() => {
          if (draft === null) return
          commit(draft)
          setDraft(null)
        }}
        onKeyDown={(event) => {
          if (event.key === 'Enter') {
            event.preventDefault()
            ;(event.target as HTMLInputElement).blur()
          }
        }}
        className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text outline-hidden placeholder:text-nofx-text-muted/50"
      />
    </div>
  )
}

function getAIConfig(config: StrategyConfig): AIStrategyConfig | null {
  if (config.ai_config) return config.ai_config
  if (config.coin_source && config.indicators && config.risk_control) {
    return {
      coin_source: config.coin_source,
      indicators: config.indicators,
      risk_control: config.risk_control,
      prompt_sections: config.prompt_sections,
      custom_prompt: config.custom_prompt,
    }
  }
  return null
}

// All coin source types the backend supports (store.NormalizeProductSchema
// + kernel.GetCandidateCoins). The Studio exposes every one of them; the
// legacy "vergex_signal" type is not selectable — the backend degrades it
// to "static", and so does the fallback logic in defaultCoinSource below.
const coinSourceTypes = [
  'static',
  'hyper_main',
  'hyper_all',
  'hyper_rank',
  'ai500',
  'oi_top',
  'oi_low',
] as const
type CoinSourceType = (typeof coinSourceTypes)[number]

// Build a complete coin-source config WITHOUT destroying stored values.
// The backend's NormalizeProductSchema treats source_type as authoritative
// and re-derives the use_* flags from it; mirror that derivation here and
// pass every other stored field (per-source limits, excluded coins, rank
// category/direction) through untouched. (The previous version zeroed the
// limits and the excluded list on every load/save, and silently rewrote
// hyper_rank strategies to hyper_main.)
function defaultCoinSource(
  source?: Partial<CoinSourceConfig>
): CoinSourceConfig {
  const staticCoins = source?.static_coins || []
  const rawType = source?.source_type as string | undefined
  const sourceType: CoinSourceType = (
    coinSourceTypes as readonly string[]
  ).includes(rawType || '')
    ? (rawType as CoinSourceType)
    : rawType === 'vergex_signal'
      ? 'static'
      : staticCoins.length > 0
        ? 'static'
        : 'hyper_main'
  return {
    source_type: sourceType,
    static_coins: staticCoins,
    excluded_coins: source?.excluded_coins || [],
    use_ai500: sourceType === 'ai500',
    ai500_limit: source?.ai500_limit ?? 0,
    // P30 advanced settings pass through untouched (same no-data-loss
    // rule as the limits above): dropping them here would silently
    // reset a strategy's custom weights/patterns on any Studio save.
    ai500_weights: source?.ai500_weights,
    ai500_direction: source?.ai500_direction,
    ai500_patterns: source?.ai500_patterns,
    ai500_exclude_overheated: source?.ai500_exclude_overheated,
    ai500_exclude_top_gainer: source?.ai500_exclude_top_gainer,
    ai500_tiered: source?.ai500_tiered,
    ai500_min_oi_value_usd: source?.ai500_min_oi_value_usd,
    // AI500 funnel keys pass through untouched (same no-data-loss rule).
    ...passThroughFunnelFields(source),
    use_oi_top: sourceType === 'oi_top',
    oi_top_limit: source?.oi_top_limit ?? 0,
    use_oi_low: sourceType === 'oi_low',
    oi_low_limit: source?.oi_low_limit ?? 0,
    use_hyper_all: sourceType === 'hyper_all',
    use_hyper_main: sourceType === 'hyper_main',
    hyper_main_limit: source?.hyper_main_limit ?? 0,
    hyper_rank_category: source?.hyper_rank_category || 'all',
    hyper_rank_direction: source?.hyper_rank_direction || 'gainers',
    hyper_rank_limit: source?.hyper_rank_limit ?? 0,
  }
}

// Build a complete indicator config WITHOUT destroying stored values.
// Every stored flag, period array and ranking parameter is passed through;
// defaults only fill fields that are absent entirely. (The previous version
// rebuilt the config from the primary timeframe alone: it switched every
// indicator off, flattened selected_timeframes to a single entry, and
// dropped the period arrays, ranking params and external data sources —
// so opening a strategy in the Studio and saving it silently wiped any
// indicator setup made via the API.)
function defaultIndicators(
  indicators?: Partial<IndicatorConfig>
): IndicatorConfig {
  const klines = indicators?.klines
  const primaryTimeframe = klines?.primary_timeframe || '15m'
  const storedTimeframes = (klines?.selected_timeframes || []).filter(
    (tf): tf is string => typeof tf === 'string' && tf.length > 0
  )
  const selectedTimeframes =
    storedTimeframes.length > 0 ? storedTimeframes : [primaryTimeframe]

  return {
    klines: {
      primary_timeframe: primaryTimeframe,
      primary_count: klines?.primary_count || 30,
      longer_timeframe: klines?.longer_timeframe || '',
      longer_count: klines?.longer_count || 0,
      enable_multi_timeframe:
        klines?.enable_multi_timeframe ?? selectedTimeframes.length > 1,
      selected_timeframes: selectedTimeframes,
      timeframe_counts: klines?.timeframe_counts
        ? { ...klines.timeframe_counts }
        : undefined,
    },
    enable_raw_klines: indicators?.enable_raw_klines ?? true,
    enable_ema: indicators?.enable_ema ?? false,
    enable_macd: indicators?.enable_macd ?? false,
    enable_rsi: indicators?.enable_rsi ?? false,
    enable_atr: indicators?.enable_atr ?? false,
    enable_boll: indicators?.enable_boll ?? false,
    enable_volume: indicators?.enable_volume ?? false,
    enable_oi: indicators?.enable_oi ?? false,
    enable_funding_rate: indicators?.enable_funding_rate ?? false,
    enable_cost_map: indicators?.enable_cost_map ?? false,
    ema_periods: indicators?.ema_periods,
    rsi_periods: indicators?.rsi_periods,
    atr_periods: indicators?.atr_periods,
    boll_periods: indicators?.boll_periods,
    external_data_sources: indicators?.external_data_sources,
    enable_quant_data: indicators?.enable_quant_data ?? false,
    enable_quant_oi: indicators?.enable_quant_oi ?? false,
    enable_quant_netflow: indicators?.enable_quant_netflow ?? false,
    enable_oi_ranking: indicators?.enable_oi_ranking ?? false,
    oi_ranking_duration: indicators?.oi_ranking_duration,
    oi_ranking_limit: indicators?.oi_ranking_limit,
    enable_netflow_ranking: indicators?.enable_netflow_ranking ?? false,
    netflow_ranking_duration: indicators?.netflow_ranking_duration,
    netflow_ranking_limit: indicators?.netflow_ranking_limit,
    enable_price_ranking: indicators?.enable_price_ranking ?? false,
    price_ranking_duration: indicators?.price_ranking_duration,
    price_ranking_limit: indicators?.price_ranking_limit,
  }
}

// Preserve each stored risk field independently; fallbacks only fill
// fields that are absent. (The previous version collapsed the BTC/ETH and
// altcoin leverage into a single value whenever either was set.)
function defaultRisk(risk?: Partial<RiskControlConfig>): RiskControlConfig {
  return {
    max_positions: risk?.max_positions ?? 8,
    btc_eth_max_leverage:
      risk?.btc_eth_max_leverage ?? risk?.altcoin_max_leverage ?? 10,
    altcoin_max_leverage:
      risk?.altcoin_max_leverage ?? risk?.btc_eth_max_leverage ?? 10,
    btc_eth_max_position_value_ratio:
      risk?.btc_eth_max_position_value_ratio ?? 5,
    altcoin_max_position_value_ratio:
      risk?.altcoin_max_position_value_ratio ?? 5,
    max_margin_usage: risk?.max_margin_usage ?? 1.0,
    min_position_size: risk?.min_position_size ?? 12,
    min_risk_reward_ratio: risk?.min_risk_reward_ratio ?? 3,
    min_confidence: risk?.min_confidence ?? 78,
    // P42 execution guards: pass through untouched (0/false = off).
    // defaultRisk is the chokepoint every load/save path uses —
    // omitting a field here would silently drop it on any save.
    max_risk_per_trade_pct: risk?.max_risk_per_trade_pct ?? 0,
    min_stop_atr_multiple: risk?.min_stop_atr_multiple ?? 0,
    require_structural_stop: risk?.require_structural_stop ?? false,
    guard_pricing_mode: risk?.guard_pricing_mode ?? false,
    p43_hard_gates: risk?.p43_hard_gates ?? false,
    // P44 protector: pass through untouched (mode "" = off).
    protector_mode: risk?.protector_mode ?? '',
    protector_trigger_r: risk?.protector_trigger_r ?? 0,
    protector_partial_ratio: risk?.protector_partial_ratio ?? 0,
    protector_be_buffer_r: risk?.protector_be_buffer_r ?? 0,
    protector_trail_start_r: risk?.protector_trail_start_r ?? 0,
    protector_trail_offset_r: risk?.protector_trail_offset_r ?? 0,
    // P45/P1-2 stagnation guard: pass through untouched (mode "" = off).
    stagnation_mode: risk?.stagnation_mode ?? '',
    stagnation_hold_minutes: risk?.stagnation_hold_minutes ?? 0,
    stagnation_peak_max_r: risk?.stagnation_peak_max_r ?? 0,
    stagnation_cur_max_r: risk?.stagnation_cur_max_r ?? 0,
    stagnation_floor_r: risk?.stagnation_floor_r ?? 0,
  }
}

function simplifyConfig(
  config: StrategyConfig | null | undefined
): StrategyConfig {
  const ai = config ? getAIConfig(config) : null
  return {
    strategy_type: 'ai_trading',
    language: config?.language || 'zh',
    ai_config: {
      coin_source: defaultCoinSource(ai?.coin_source),
      indicators: defaultIndicators(ai?.indicators),
      risk_control: defaultRisk(ai?.risk_control),
      custom_prompt: ai?.custom_prompt || '',
      prompt_sections: ai?.prompt_sections,
    },
    grid_config: null,
    publish_config: config?.publish_config,
  }
}

type StrategyType = 'ai_trading' | 'grid_trading'

function strategyTypeOf(config: StrategyConfig | null | undefined): StrategyType {
  return config?.strategy_type === 'grid_trading'
    ? 'grid_trading'
    : 'ai_trading'
}

// Type-aware config normalization for loading/selecting/saving. AI
// strategies go through simplifyConfig as before; grid strategies keep
// their grid_config (merged over the backend defaults) and carry no
// ai_config — the backend drops ai_config for grid strategies anyway.
function normalizeConfig(
  config: StrategyConfig | null | undefined
): StrategyConfig {
  if (config?.strategy_type === 'grid_trading') {
    return {
      strategy_type: 'grid_trading',
      language: config.language || 'zh',
      grid_config: {
        ...defaultGridConfig,
        ...(config.grid_config || {}),
      },
      publish_config: config.publish_config,
    }
  }
  return simplifyConfig(config)
}

function normalizeSymbol(symbol: string) {
  return symbol
    .trim()
    .toUpperCase()
    .replace(/^XYZ:/, '')
    .replace(/-USDC$/, '')
}

function categoryLabel(category: string | undefined, language: string) {
  const option = scopeOptions.find((item) => item.value === category)
  if (!option) return category || 'TradeFi'
  return text(language, option.zh, option.en)
}

// The highlighted style is the preset whose parameters the current config
// matches EXACTLY, or null ("custom"). The previous heuristic reverse-
// inferred the style from two risk fields and contradicted the presets
// themselves: every preset writes altcoin leverage 10, which the heuristic
// read as "active", so "balanced" could never highlight after applying it
// (P34). Exact matching is honest: touch any covered parameter afterwards
// and the strategy is custom, which the UI says out loud.
function profileFromConfig(args: {
  risk: RiskControlConfig | null | undefined
  klines: KlineConfig | null | undefined
  customPrompt: string | null | undefined
  limit: number | undefined
}): Profile | null {
  const { risk, klines, customPrompt, limit } = args
  if (!risk || !klines) return null
  const prompt = (customPrompt || '').trim()
  for (const p of profileOptions) {
    if (
      risk.max_positions === p.maxPositions &&
      risk.min_confidence === p.confidence &&
      risk.btc_eth_max_leverage === p.leverage &&
      risk.altcoin_max_leverage === p.leverage &&
      risk.max_margin_usage === p.margin &&
      klines.primary_timeframe === p.timeframe &&
      klines.primary_count === p.bars &&
      klines.enable_multi_timeframe === false &&
      (klines.selected_timeframes?.length ?? 0) === 1 &&
      klines.selected_timeframes?.[0] === p.timeframe &&
      // Presets never set per-timeframe bar overrides; a config that
      // has them is by definition custom (P35).
      (klines.timeframe_counts === undefined ||
        Object.keys(klines.timeframe_counts).length === 0) &&
      (limit === undefined || limit === p.topN) &&
      (prompt === '' || prompt === p.promptZh.trim() || prompt === p.promptEn.trim())
    ) {
      return p.value
    }
  }
  return null
}

function formatChange(value?: number) {
  if (typeof value !== 'number' || Number.isNaN(value)) return ''
  const sign = value > 0 ? '+' : ''
  return `${sign}${value.toFixed(2)}%`
}

export function StrategyStudioPage() {
  const { token } = useAuth()
  const { language } = useLanguage()
  const navigate = useNavigate()
  const [strategies, setStrategies] = useState<Strategy[]>([])
  const [selectedStrategy, setSelectedStrategy] = useState<Strategy | null>(
    null
  )
  const [editingConfig, setEditingConfig] = useState<StrategyConfig | null>(
    null
  )
  const [symbols, setSymbols] = useState<MarketSymbol[]>([])
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  const [symbolsLoading, setSymbolsLoading] = useState(false)
  const [symbolsError, setSymbolsError] = useState('')
  const [hasChanges, setHasChanges] = useState(false)
  const [scope, setScopeState] = useState<Scope>('all')
  const [symbolQuery, setSymbolQuery] = useState('')
  const [listRefreshing, setListRefreshing] = useState(false)
  const [showCreate, setShowCreate] = useState(false)
  const [createType, setCreateType] = useState<StrategyType>('ai_trading')
  const [createName, setCreateName] = useState('')
  const [creating, setCreating] = useState(false)
  const [showImport, setShowImport] = useState(false)
  const [importText, setImportText] = useState('')
  const [importing, setImporting] = useState(false)
  const [copyingStrategyId, setCopyingStrategyId] = useState<string | null>(
    null
  )

  const editingType = strategyTypeOf(editingConfig)
  const isGrid = editingType === 'grid_trading'
  const gridConfig = editingConfig?.grid_config || null
  const aiConfig = editingConfig?.ai_config || null
  const coinSource = aiConfig?.coin_source
  const indicators = aiConfig?.indicators
  const risk = aiConfig?.risk_control
  const selectedSymbols = coinSource?.static_coins || []
  // The active coin source type. defaultCoinSource already guarantees a
  // valid stored type; the fallback only covers defensive edge cases.
  const sourceType: CoinSourceType = (
    coinSourceTypes as readonly string[]
  ).includes(coinSource?.source_type || '')
    ? (coinSource!.source_type as CoinSourceType)
    : selectedSymbols.length > 0
      ? 'static'
      : 'hyper_main'
  const isBoardSource =
    sourceType === 'ai500' || sourceType === 'oi_top' || sourceType === 'oi_low'
  // AI500 funnel: effective settings with absent-key defaults applied.
  const funnelSettings = resolveFunnelSettings(coinSource)
  const funnelMode = sourceType === 'ai500' && funnelSettings.mode === 'funnel'
  const boardLimitField =
    sourceType === 'ai500'
      ? 'ai500_limit'
      : sourceType === 'oi_top'
        ? 'oi_top_limit'
        : 'oi_low_limit'
  const boardLimitValue =
    sourceType === 'ai500'
      ? coinSource?.ai500_limit
      : sourceType === 'oi_top'
        ? coinSource?.oi_top_limit
        : coinSource?.oi_low_limit
  const activeProfile = profileFromConfig({
    risk,
    klines: indicators?.klines,
    customPrompt: aiConfig?.custom_prompt,
    limit:
      sourceType === 'hyper_main'
        ? coinSource?.hyper_main_limit
        : isBoardSource
          ? boardLimitValue
          : undefined,
  })

  // P31 abnormal-value warnings over the working config (shared
  // evaluator in lib/riskWarnings). Advisory only: they highlight the
  // offending fields and fill the summary bar — saving is never
  // disabled because of them.
  const riskWarnings = useMemo(
    () => evaluateRiskWarnings(editingConfig),
    [editingConfig]
  )
  const warningsByField = useMemo(() => {
    const map = new Map<string, RiskWarning[]>()
    for (const warning of riskWarnings) {
      const list = map.get(warning.field)
      if (list) list.push(warning)
      else map.set(warning.field, [warning])
    }
    return map
  }, [riskWarnings])
  // Full border-color class for an input: the neutral border normally,
  // the warning level's color when the field has warnings.
  const warnBorderClass = (field: string) => {
    const list = warningsByField.get(field)
    if (!list || list.length === 0) return 'border-[rgba(25,36,52,0.14)]'
    return list.some((w) => w.level === 'red')
      ? 'border-nofx-danger'
      : 'border-amber-500'
  }
  const renderFieldWarnings = (field: string) => {
    const list = warningsByField.get(field)
    if (!list || list.length === 0) return null
    return list.map((warning, i) => (
      <span
        key={`${warning.messageKey}-${i}`}
        className={`flex items-start gap-1 text-[11px] leading-snug ${
          warning.level === 'red' ? 'text-nofx-danger' : 'text-amber-600'
        }`}
      >
        <TriangleAlert className="mt-px h-3 w-3 shrink-0" />
        <span>{riskWarningText(warning, language as Language)}</span>
      </span>
    ))
  }

  const visibleSymbols = useMemo(() => {
    // 'all' keeps the page's historical default view (TradeFi board, crypto
    // excluded); a specific category shows exactly that category — including
    // crypto, which the previous filter-within-TradeFi logic could never
    // reach. The text query then narrows the scoped list by symbol name.
    const scoped =
      scope === 'all'
        ? symbols.filter((item) => item.category !== 'crypto')
        : symbols.filter((item) => item.category === scope)
    const query = symbolQuery.trim().toUpperCase()
    const matched = query
      ? scoped.filter((item) => normalizeSymbol(item.symbol).includes(query))
      : scoped
    return [...matched].sort(
      (a, b) => (b.volume_24h || 0) - (a.volume_24h || 0)
    )
  }, [scope, symbols, symbolQuery])

  const selectedSet = useMemo(
    () => new Set(selectedSymbols.map(normalizeSymbol)),
    [selectedSymbols]
  )

  const loadStrategies = useCallback(
    async (preferredStrategyId?: string, options?: { silent?: boolean }) => {
      if (!token) return
      // silent reloads (the list refresh buttons) must not blank the whole
      // page behind the full-screen spinner.
      if (!options?.silent) setLoading(true)
      try {
        const result = await api.getStrategies()
        setStrategies(result)
        const next =
          (preferredStrategyId
            ? result.find((item) => item.id === preferredStrategyId)
            : null) ||
          result.find((item) => item.is_active) ||
          result[0] ||
          null
        setSelectedStrategy(next)
        setEditingConfig(next ? normalizeConfig(next.config) : null)
        setHasChanges(false)
      } catch (err) {
        notify.error(
          err instanceof Error ? err.message : text(language, '加载策略失败', 'Failed to load strategies')
        )
      } finally {
        setLoading(false)
      }
    },
    [token]
  )

  // Manual list refresh (sidebar / mobile switcher buttons): picks up
  // strategies created or activated elsewhere without a page reload.
  const refreshStrategies = useCallback(async () => {
    setListRefreshing(true)
    try {
      await loadStrategies(selectedStrategy?.id, { silent: true })
    } finally {
      setListRefreshing(false)
    }
  }, [loadStrategies, selectedStrategy?.id])

  const loadSymbols = useCallback(async () => {
    setSymbolsLoading(true)
    setSymbolsError('')
    try {
      const result = await api.getSymbols('hyperliquid-xyz')
      setSymbols(result.symbols || [])
    } catch (err) {
      setSymbolsError(
        err instanceof Error ? err.message : 'Symbol list unavailable'
      )
    } finally {
      setSymbolsLoading(false)
    }
  }, [])

  useEffect(() => {
    void loadStrategies()
    void loadSymbols()
  }, [loadStrategies, loadSymbols])

  // Single selection path shared by the desktop sidebar and the mobile
  // strategy switcher.
  const handleSelectStrategy = (strategy: Strategy) => {
    setSelectedStrategy(strategy)
    setEditingConfig(normalizeConfig(strategy.config))
    setHasChanges(false)
  }

  const patchGrid = (next: GridStrategyConfig) => {
    setEditingConfig((prev) => ({
      ...(prev || {}),
      strategy_type: 'grid_trading',
      language: language as 'zh' | 'en',
      grid_config: next,
    }))
    setHasChanges(true)
  }

  // In-editor type switch: flips which editor is shown and what gets
  // saved. The other type's working config stays in local state so
  // switching back before saving loses nothing; on save only the active
  // type's payload is sent (see saveStrategy).
  const switchEditingType = (nextType: StrategyType) => {
    if (nextType === editingType) return
    setEditingConfig((prev) => {
      if (nextType === 'grid_trading') {
        return {
          ...(prev || {}),
          strategy_type: 'grid_trading',
          language: language as 'zh' | 'en',
          grid_config: prev?.grid_config || { ...defaultGridConfig },
        }
      }
      const ai = simplifyConfig(prev)
      return {
        ...ai,
        grid_config: prev?.grid_config || null,
      }
    })
    setHasChanges(true)
  }

  const patchAI = (patch: Partial<AIStrategyConfig>) => {
    setEditingConfig((prev) => {
      const base = simplifyConfig(prev)
      return {
        ...base,
        // Keep the loaded strategy language (see saveStrategy): any edit
        // used to stamp the UI language over it, silently flipping which
        // prompt sections the engine applies.
        language: (prev?.language as 'zh' | 'en') || (language as 'zh' | 'en'),
        ai_config: {
          ...base.ai_config!,
          ...patch,
        },
      }
    })
    setHasChanges(true)
  }

  const setPromptLanguage = (next: 'zh' | 'en') => {
    setEditingConfig((prev) => (prev ? { ...prev, language: next } : prev))
    setHasChanges(true)
  }

  const patchCoinSource = (patch: Partial<CoinSourceConfig>) => {
    patchAI({
      coin_source: defaultCoinSource({
        ...coinSource,
        ...patch,
      }),
    })
  }

  // P30 ai500 advanced settings helpers. An emptied weight input removes
  // that component's override (falls back to the P28 default); when no
  // component is overridden the whole object is dropped.
  const setAI500Weight = (key: keyof AI500ScoreWeights, raw: string) => {
    const next: AI500ScoreWeights = { ...coinSource?.ai500_weights }
    if (raw.trim() === '') {
      delete next[key]
    } else {
      const value = Number(raw)
      if (!Number.isFinite(value)) {
        return
      }
      next[key] = value
    }
    const hasAny = Object.values(next).some((v) => v !== undefined)
    patchCoinSource({ ai500_weights: hasAny ? next : undefined })
  }

  const toggleAI500Pattern = (tag: string, on: boolean) => {
    const current = coinSource?.ai500_patterns || []
    const next = on
      ? [...current, tag]
      : current.filter((item) => item !== tag)
    patchCoinSource({ ai500_patterns: next.length > 0 ? next : undefined })
  }

  const patchIndicators = (patch: Partial<IndicatorConfig>) => {
    patchAI({
      indicators: defaultIndicators({
        ...indicators,
        ...patch,
      }),
    })
  }

  const patchRisk = (patch: Partial<RiskControlConfig>) => {
    patchAI({
      risk_control: defaultRisk({
        ...risk,
        ...patch,
      }),
    })
  }

  const openCreate = (type: StrategyType = 'ai_trading') => {
    setCreateType(type)
    setCreateName('')
    setShowCreate(true)
  }

  const submitCreate = async () => {
    if (!token || creating) return
    setCreating(true)
    try {
      if (createType === 'grid_trading') {
        await createGridStrategy(
          createName.trim() ||
            text(language, '网格策略', 'Grid Strategy')
        )
      } else {
        await createAIStrategy(
          createName.trim() ||
            text(language, 'NOFX 自动策略', 'NOFX Auto Strategy')
        )
      }
      setShowCreate(false)
    } finally {
      setCreating(false)
    }
  }

  const createGridStrategy = async (name: string) => {
    try {
      const created = await api.createStrategy({
        name,
        description: text(
          language,
          '网格交易：在设定价格区间内分层挂单，低买高卖。',
          'Grid trading: layered orders inside a price range, buying low and selling high.'
        ),
        config: {
          strategy_type: 'grid_trading',
          language: language as 'zh' | 'en',
          grid_config: { ...defaultGridConfig },
        },
      })
      await loadStrategies(created.id)
      setHasChanges(false)
    } catch (err) {
      notify.error(
        err instanceof Error ? err.message : text(language, '创建策略失败', 'Failed to create strategy')
      )
    }
  }

  const createAIStrategy = async (name: string) => {
    if (!token) return
    try {
      const response = await fetch(
        `${API_BASE}/api/strategies/default-config?lang=${language}`,
        { headers: { Authorization: `Bearer ${token}` } }
      )
      const defaultConfig = response.ok
        ? simplifyConfig(await response.json())
        : simplifyConfig(null)
      defaultConfig.language = language as 'zh' | 'en'
      defaultConfig.ai_config = {
        ...defaultConfig.ai_config!,
        coin_source: defaultCoinSource({
          ...defaultConfig.ai_config?.coin_source,
          static_coins: [],
          hyper_rank_category: 'all',
          hyper_main_limit: 30,
        }),
        indicators: defaultIndicators({
          ...defaultConfig.ai_config?.indicators,
          klines: {
            primary_timeframe: '15m',
            primary_count: 30,
            enable_multi_timeframe: false,
            selected_timeframes: ['15m'],
          },
        }),
        risk_control: defaultRisk({
          ...defaultConfig.ai_config?.risk_control,
          max_positions: 8,
          btc_eth_max_leverage: 10,
          altcoin_max_leverage: 10,
          btc_eth_max_position_value_ratio: 5,
          altcoin_max_position_value_ratio: 5,
          max_margin_usage: 1.0,
          min_confidence: 78,
          min_risk_reward_ratio: 3,
        }),
        custom_prompt:
          'NOFX Autopilot trades the configured universe each cycle and holds each position while its trend remains intact.',
        prompt_sections: undefined,
      }
      const created = await api.createStrategy({
        name,
        description: text(
          language,
          '唯一的内置策略：用原始 K 线交易已配置的标的池。',
          'The single built-in strategy: trade the configured universe with raw candles.'
        ),
        config: defaultConfig,
      })
      await loadStrategies(created.id)
      setHasChanges(false)
    } catch (err) {
      notify.error(
        err instanceof Error ? err.message : text(language, '创建策略失败', 'Failed to create strategy')
      )
    }
  }

  const saveStrategy = async (
    activateAfter = false,
    overrideConfig?: StrategyConfig,
    successMessage?: string
  ) => {
    if (!token || !selectedStrategy || (!editingConfig && !overrideConfig))
      return
    setSaving(true)
    try {
      const config = normalizeConfig(overrideConfig || editingConfig)
      // Preserve the strategy's own prompt language: it decides whether
      // the engine composes the custom prompt sections, so saving from a
      // UI in another language must not silently rewrite it. The language
      // is changed explicitly via the prompt-sections editor.
      config.language =
        ((overrideConfig || editingConfig)?.language as 'zh' | 'en') ||
        (language as 'zh' | 'en')
      const response = await fetch(
        `${API_BASE}/api/strategies/${selectedStrategy.id}`,
        {
          method: 'PUT',
          headers: {
            'Content-Type': 'application/json',
            Authorization: `Bearer ${token}`,
          },
          body: JSON.stringify({
            name: selectedStrategy.name,
            description: selectedStrategy.description,
            config,
            is_public: selectedStrategy.is_public,
            config_visible: selectedStrategy.config_visible,
          }),
        }
      )
      if (!response.ok) throw new Error(text(language, '保存策略失败', 'Failed to save strategy'))
      if (activateAfter) {
        await api.activateStrategy(selectedStrategy.id)
      }
      setHasChanges(false)
      notify.success(
        successMessage ||
          (activateAfter
            ? text(
                language,
                '策略已保存并启用',
                'Strategy saved and activated'
              )
            : text(language, '策略已保存', 'Strategy saved'))
      )
      await loadStrategies(selectedStrategy.id)
    } catch (err) {
      notify.error(
        err instanceof Error ? err.message : text(language, '保存策略失败', 'Failed to save strategy')
      )
    } finally {
      setSaving(false)
    }
  }

  const buildAutopilotConfig = (): StrategyConfig => {
    const base = simplifyConfig(editingConfig)
    // Preserve the strategy's prompt language (see saveStrategy).
    base.language =
      (editingConfig?.language as 'zh' | 'en') || (language as 'zh' | 'en')
    base.ai_config = {
      ...base.ai_config!,
      // Keep the user's pinned symbols: launching must not silently reset
      // the universe the user picked in the Markets section.
      coin_source: defaultCoinSource({
        ...base.ai_config?.coin_source,
        hyper_rank_category: 'all',
      }),
      indicators: defaultIndicators({
        ...base.ai_config?.indicators,
        klines: {
          primary_timeframe: '15m',
          primary_count: 30,
          enable_multi_timeframe: false,
          selected_timeframes: ['15m'],
        },
      }),
      risk_control: defaultRisk({
        ...base.ai_config?.risk_control,
        max_positions: 8,
        btc_eth_max_leverage: 10,
        altcoin_max_leverage: 10,
        // Five times equity is the hard per-position cap; allocation is dynamic.
        btc_eth_max_position_value_ratio: 5,
        altcoin_max_position_value_ratio: 5,
        max_margin_usage: 1.0,
        min_confidence: 78,
        min_risk_reward_ratio: 3,
      }),
      custom_prompt:
        'Run NOFX Autopilot: trade the configured universe, open with the prevailing trend, and hold until the trend changes, becomes neutral, or the symbol leaves the universe.',
      // Keep the user's structured prompt sections: launching autopilot
      // replaces the free-form prompt by design, but must not silently
      // delete the sections the user composed.
      prompt_sections: base.ai_config?.prompt_sections,
    }
    return base
  }

  const startAutopilotAgent = async () => {
    if (!selectedStrategy) return

    setSaving(true)
    try {
      // The shared launcher runs the server-side preflight (fresh wallet and
      // exchange balances) BEFORE ensureStrategy, so a failed launch never
      // mutates or activates the strategy as a side effect.
      const outcome = await launchAutopilot({
        scanIntervalMinutes: 15,
        ensureStrategy: async () => {
          const config = buildAutopilotConfig()
          setEditingConfig(config)
          await api.updateStrategy(selectedStrategy.id, {
            name: selectedStrategy.name,
            description:
              selectedStrategy.description ||
              'Autonomous market selection over the configured universe.',
            config,
          })
          await api.activateStrategy(selectedStrategy.id)
          return selectedStrategy.id
        },
      })

      if (!outcome.ok) {
        notify.error(outcome.message)
        const setupTarget =
          outcome.kind === 'error' ? null : outcome.setupTarget
        if (setupTarget) {
          navigate(`${ROUTES.traders}?setup=${setupTarget}`)
        }
        return
      }

      if (outcome.warning) {
        notify.warning(outcome.warning)
      }
      notify.success(text(language, '自动交易已启动', 'Auto trading started'))
      setHasChanges(false)
      await loadStrategies(selectedStrategy.id)
      navigate(buildDashboardPath(outcome.traderId))
    } finally {
      setSaving(false)
    }
  }

  const activateStrategy = async () => {
    if (!selectedStrategy) return
    try {
      await api.activateStrategy(selectedStrategy.id)
      notify.success(text(language, '策略已启用', 'Strategy activated'))
      await loadStrategies(selectedStrategy.id)
    } catch (err) {
      notify.error(
        err instanceof Error ? err.message : text(language, '启用策略失败', 'Failed to activate strategy')
      )
    }
  }

  const deleteStrategy = async () => {
    if (!selectedStrategy || selectedStrategy.is_active) return
    const ok = await confirmToast(
      text(language, '删除这个策略？', 'Delete this strategy?'),
      {
        title: text(language, '确认删除', 'Confirm delete'),
        okText: text(language, '删除', 'Delete'),
        cancelText: text(language, '取消', 'Cancel'),
      }
    )
    if (!ok) return
    try {
      await api.deleteStrategy(selectedStrategy.id)
      notify.success(text(language, '策略已删除', 'Strategy deleted'))
      await loadStrategies()
    } catch (err) {
      notify.error(
        err instanceof Error ? err.message : text(language, '删除策略失败', 'Failed to delete strategy')
      )
    }
  }

  // Copy creates a new inactive, non-default, private strategy from the
  // SAVED source strategy (fresh owner GET preserves backend-only fields
  // and credentials verbatim) and selects it for immediate editing.
  const copyStrategy = async (source: Strategy) => {
    if (!token || copyingStrategyId) return
    setCopyingStrategyId(source.id)
    try {
      const fresh = await api.getStrategy(source.id)
      const payload = buildCopyStrategyPayload(
        fresh,
        strategies.map((s) => s.name),
        language
      )
      const created = await api.createStrategy(payload)
      await loadStrategies(created.id, { silent: true })
      notify.success(
        text(
          language,
          `已复制为「${payload.name}」，可直接编辑`,
          `Copied as "${payload.name}" — ready to edit`
        )
      )
    } catch (err) {
      notify.error(
        err instanceof Error
          ? err.message
          : text(language, '复制策略失败', 'Failed to copy strategy')
      )
    } finally {
      setCopyingStrategyId(null)
    }
  }

  // Export downloads the SAVED strategy (fresh owner GET) as a JSON
  // file. The payload intentionally includes credentials-bearing
  // fields (external data-source headers): it is the owner's own data
  // leaving through the owner's explicit action, so an imported copy
  // works without re-entering secrets. Treat the file as a secret.
  const exportStrategy = async () => {
    if (!selectedStrategy) return
    try {
      const fresh = await api.getStrategy(selectedStrategy.id)
      const payload = {
        format: 'nofx-strategy',
        version: 1,
        name: fresh.name,
        description: fresh.description || '',
        config: fresh.config,
      }
      const blob = new Blob([JSON.stringify(payload, null, 2)], {
        type: 'application/json',
      })
      const url = URL.createObjectURL(blob)
      const anchor = document.createElement('a')
      const safeName =
        (fresh.name || 'strategy').replace(/[^\w一-龥-]+/g, '_').slice(0, 60) ||
        'strategy'
      anchor.href = url
      anchor.download = `nofx-strategy-${safeName}.json`
      document.body.appendChild(anchor)
      anchor.click()
      anchor.remove()
      URL.revokeObjectURL(url)
      notify.success(
        text(language, '策略已导出为 JSON 文件', 'Strategy exported as JSON')
      )
    } catch (err) {
      notify.error(
        err instanceof Error
          ? err.message
          : text(language, '导出策略失败', 'Failed to export strategy')
      )
    }
  }

  // Import always creates a NEW strategy through the normal create
  // path (the server applies the same normalization/clamps as any
  // creation); it never overwrites an existing strategy. Name
  // conflicts get an "(imported)" suffix.
  const importStrategy = async () => {
    const raw = importText.trim()
    if (!raw) return
    let parsed: unknown
    try {
      parsed = JSON.parse(raw)
    } catch {
      notify.error(
        text(language, 'JSON 解析失败，请检查内容', 'Invalid JSON — check the content')
      )
      return
    }
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      notify.error(
        text(language, '文件内容不是策略对象', 'Content is not a strategy object')
      )
      return
    }
    const obj = parsed as Record<string, unknown>
    const envelopeConfig =
      obj.config && typeof obj.config === 'object' && !Array.isArray(obj.config)
        ? (obj.config as StrategyConfig)
        : null
    // Accept the export envelope, a raw strategy object, or a bare
    // config object (identified by its config-shaped keys).
    const config: StrategyConfig | null =
      envelopeConfig ||
      (obj.ai_config || obj.grid_config || obj.strategy_type
        ? (obj as unknown as StrategyConfig)
        : null)
    if (!config) {
      notify.error(
        text(
          language,
          '没有找到策略配置（config）',
          'No strategy config found in the content'
        )
      )
      return
    }
    let name =
      (typeof obj.name === 'string' && obj.name.trim()) ||
      text(language, '导入的策略', 'Imported strategy')
    const existingNames = new Set(strategies.map((s) => s.name))
    if (existingNames.has(name)) {
      const suffix = text(language, '（导入）', ' (imported)')
      let candidate = `${name}${suffix}`
      let counter = 2
      while (existingNames.has(candidate)) {
        candidate = `${name}${suffix} ${counter}`
        counter += 1
      }
      name = candidate
    }
    const description =
      typeof obj.description === 'string' ? obj.description : ''
    setImporting(true)
    try {
      const created = await api.createStrategy({ name, description, config })
      setShowImport(false)
      setImportText('')
      notify.success(
        text(language, '策略已导入为新策略', 'Strategy imported as a new strategy')
      )
      await loadStrategies(created.id)
    } catch (err) {
      notify.error(
        err instanceof Error
          ? err.message
          : text(language, '导入策略失败', 'Failed to import strategy')
      )
    } finally {
      setImporting(false)
    }
  }

  const toggleSymbol = (symbol: string) => {
    const normalized = normalizeSymbol(symbol)
    const next = selectedSet.has(normalized)
      ? selectedSymbols.filter((item) => normalizeSymbol(item) !== normalized)
      : [...selectedSymbols, symbol].slice(0, 10)
    patchCoinSource({
      static_coins: next,
    })
  }

  // Category chips are a pure browse filter over the already-loaded symbol
  // list. The gutted handler additionally rewrote the strategy config
  // (hyper_rank_category) and wiped the user's pinned symbols as a side
  // effect of merely browsing categories; the restored filter is view-only
  // state and never touches the config or the pins.
  const setScope = (nextScope: Scope) => {
    setScopeState(nextScope)
  }

  // The stored timeframe list, with the primary timeframe guaranteed to
  // be a member (the engine fetches exactly this list, capped at
  // MAX_TIMEFRAMES by the backend).
  const storedTimeframes = useMemo(() => {
    const primary = indicators?.klines.primary_timeframe || '15m'
    const list = (indicators?.klines.selected_timeframes || []).filter(
      (tf) => typeof tf === 'string' && tf.length > 0
    )
    return list.length > 0 ? list : [primary]
  }, [indicators])

  const patchKlines = (patch: Partial<KlineConfig>) => {
    const current = indicators?.klines
    patchIndicators({
      klines: {
        primary_timeframe: current?.primary_timeframe || '15m',
        primary_count: current?.primary_count || 30,
        longer_timeframe: current?.longer_timeframe || '',
        longer_count: current?.longer_count || 0,
        enable_multi_timeframe: current?.enable_multi_timeframe ?? false,
        selected_timeframes: storedTimeframes,
        timeframe_counts: current?.timeframe_counts,
        ...patch,
      },
    })
  }

  const setPrimaryTimeframe = (timeframe: string) => {
    const rest = storedTimeframes.filter((tf) => tf !== timeframe)
    const next = [timeframe, ...rest].slice(0, MAX_TIMEFRAMES)
    patchKlines({
      primary_timeframe: timeframe,
      selected_timeframes: next,
      enable_multi_timeframe: next.length > 1,
    })
  }

  // Toggle an additional timeframe in/out of selected_timeframes. The
  // primary timeframe always stays in the list; the list is capped at
  // MAX_TIMEFRAMES entries (extra clicks are ignored, the UI shows the
  // cap). Order follows timeframeOptions so the list reads coarse-to-fine
  // consistently regardless of click order.
  const toggleTimeframe = (timeframe: string) => {
    const primary = indicators?.klines.primary_timeframe || '15m'
    if (timeframe === primary) return
    if (storedTimeframes.includes(timeframe)) {
      const next = storedTimeframes.filter((tf) => tf !== timeframe)
      // Removing a timeframe also drops its per-timeframe bar override.
      const nextCounts = { ...(indicators?.klines.timeframe_counts || {}) }
      delete nextCounts[timeframe]
      patchKlines({
        selected_timeframes: next,
        enable_multi_timeframe: next.length > 1,
        timeframe_counts:
          Object.keys(nextCounts).length > 0 ? nextCounts : undefined,
      })
      return
    }
    if (storedTimeframes.length >= MAX_TIMEFRAMES) return
    const next = [...storedTimeframes, timeframe].sort((a, b) => {
      const ia = timeframeOptions.indexOf(a)
      const ib = timeframeOptions.indexOf(b)
      return (ia === -1 ? 99 : ia) - (ib === -1 ? 99 : ib)
    })
    patchKlines({
      selected_timeframes: next,
      enable_multi_timeframe: true,
    })
  }

  const setBarCount = (count: number) => {
    patchKlines({ primary_count: count })
  }

  // Per-timeframe bar count override; null/blank removes the override so
  // the timeframe falls back to the default (primary) count.
  const setTimeframeBarCount = (timeframe: string, count: number | null) => {
    const nextCounts = { ...(indicators?.klines.timeframe_counts || {}) }
    if (count === null || !Number.isFinite(count) || count <= 0) {
      delete nextCounts[timeframe]
    } else {
      nextCounts[timeframe] = Math.min(50, Math.max(1, Math.round(count)))
    }
    patchKlines({
      timeframe_counts:
        Object.keys(nextCounts).length > 0 ? nextCounts : undefined,
    })
  }

  const applyProfile = (profile: (typeof profileOptions)[number]) => {
    setEditingConfig((prev) => {
      const base = simplifyConfig(prev)
      const currentAI = base.ai_config!
      return {
        ...base,
        // Preserve the strategy language (see saveStrategy).
        language: (prev?.language as 'zh' | 'en') || (language as 'zh' | 'en'),
        ai_config: {
          ...currentAI,
          // The preset's board size goes to the limit field of the
          // strategy's ACTUAL source type; writing only hyper_main_limit
          // left ai500 / oi board strategies untouched (P34).
          coin_source: defaultCoinSource({
            ...currentAI.coin_source,
            ...(currentAI.coin_source.source_type === 'ai500'
              ? { ai500_limit: profile.topN }
              : currentAI.coin_source.source_type === 'oi_top'
                ? { oi_top_limit: profile.topN }
                : currentAI.coin_source.source_type === 'oi_low'
                  ? { oi_low_limit: profile.topN }
                  : { hyper_main_limit: profile.topN }),
          }),
          indicators: defaultIndicators({
            ...currentAI.indicators,
            klines: {
              primary_timeframe: profile.timeframe,
              primary_count: profile.bars,
              enable_multi_timeframe: false,
              selected_timeframes: [profile.timeframe],
            },
          }),
          risk_control: defaultRisk({
            ...currentAI.risk_control,
            max_positions: profile.maxPositions,
            btc_eth_max_leverage: profile.leverage,
            altcoin_max_leverage: profile.leverage,
            max_margin_usage: profile.margin,
            min_confidence: profile.confidence,
          }),
          custom_prompt: text(language, profile.promptZh, profile.promptEn),
          // A style preset replaces the free-form prompt and the risk /
          // universe parameters — that is its visible purpose — but it
          // must not silently delete the user's structured prompt
          // sections, so they are carried over untouched.
          prompt_sections: currentAI.prompt_sections,
        },
      }
    })
    setHasChanges(true)
  }

  if (loading) {
    return (
      <div className="flex min-h-[70vh] items-center justify-center">
        <Loader2 className="h-7 w-7 animate-spin text-nofx-gold" />
      </div>
    )
  }

  return (
    <DeepVoidBackground className="nofx-strategy min-h-[calc(100vh-72px)] bg-nofx-bg">
      <div className="nofx-strategy-heading border-b border-[rgba(25,36,52,0.14)] bg-nofx-bg px-5 py-4">
        <div className="flex flex-wrap items-center justify-between gap-4">
          <div>
            <h1 className="text-xl font-semibold text-nofx-text">
              {text(language, 'NOFX Autopilot', 'NOFX Autopilot')}
            </h1>
            <p className="mt-1 text-sm text-nofx-text-muted">
              {text(
                language,
                '在可选的标的来源上自主选币：固定池、Hyperliquid 榜单或币安本地榜单。',
                'Autonomous market selection over a configurable coin source: pinned universe, Hyperliquid boards, or Binance local boards.'
              )}
            </p>
          </div>
          {selectedStrategy &&
          strategyTypeOf(selectedStrategy.config) === 'grid_trading' ? (
            <span className="inline-flex items-center gap-2 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter px-4 py-2 text-sm text-nofx-text-muted">
              <LayoutGrid className="h-4 w-4" />
              {text(
                language,
                '网格策略在「交易员」页面绑定并启动',
                'Grid strategies are bound and started from the Traders page'
              )}
            </span>
          ) : (
            <div className="flex max-w-md flex-col items-start gap-1.5 sm:items-end">
              <button
                type="button"
                onClick={startAutopilotAgent}
                disabled={saving || !selectedStrategy}
                className="inline-flex items-center gap-2 rounded-lg bg-nofx-gold px-4 py-2 text-sm font-semibold text-nofx-bg hover:bg-nofx-gold-highlight"
              >
                {saving ? (
                  <Loader2 className="h-4 w-4 animate-spin" />
                ) : (
                  <Bot className="h-4 w-4" />
                )}
                {text(language, '启动自动交易', 'Start Auto Trading')}
              </button>
              <p className="text-xs leading-relaxed text-nofx-text-muted sm:text-right">
                {text(
                  language,
                  '点击后会把当前策略改写为自动交易预设（15 分钟周期、杠杆 10x、置信度 78 等，保留固定标的池与分段提示词），保存并启用，然后立即启动交易员开始实盘交易。',
                  'This rewrites the current strategy with the auto-trading preset (15m bars, 10x leverage, confidence 78; your pinned symbols and prompt sections are kept), saves and activates it, then immediately starts the trader live.'
                )}
              </p>
            </div>
          )}
        </div>
      </div>

      {/* Mobile strategy switcher (the sidebar below is desktop-only) */}
      <div className="border-b border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper px-5 py-3 md:hidden">
        <label
          htmlFor="strategy-switcher"
          className="mb-1.5 block text-xs font-medium uppercase tracking-wide text-nofx-text-muted"
        >
          {text(language, '我的策略', 'My strategies')}
        </label>
        <div className="flex items-center gap-2">
          <select
            id="strategy-switcher"
            value={selectedStrategy?.id ?? ''}
            onChange={(event) => {
              const next = strategies.find((s) => s.id === event.target.value)
              if (next) handleSelectStrategy(next)
            }}
            className="min-w-0 flex-1 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter px-3 py-2.5 text-sm font-medium text-nofx-text"
          >
            {strategies.map((strategy) => (
              <option key={strategy.id} value={strategy.id}>
                {strategy.name}
                {` · ${
                  strategyTypeOf(strategy.config) === 'grid_trading'
                    ? text(language, '网格', 'Grid')
                    : text(language, 'AI 交易', 'AI Trading')
                }`}
                {strategy.is_active
                  ? ` (${text(language, '启用中', 'Active')})`
                  : ''}
              </option>
            ))}
          </select>
          <button
            type="button"
            onClick={() => void refreshStrategies()}
            disabled={listRefreshing}
            aria-label={text(language, '刷新策略列表', 'Refresh strategy list')}
            title={text(language, '刷新策略列表', 'Refresh strategy list')}
            className="shrink-0 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-2.5 text-nofx-text-muted hover:text-nofx-text disabled:opacity-50"
          >
            <RefreshCw
              className={`h-4 w-4 ${listRefreshing ? 'animate-spin' : ''}`}
            />
          </button>
          <button
            type="button"
            onClick={() => openCreate()}
            aria-label={text(language, '新建策略', 'New strategy')}
            title={text(language, '新建策略', 'New strategy')}
            className="shrink-0 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-2.5 text-nofx-text-muted hover:text-nofx-text"
          >
            <Plus className="h-4 w-4" />
          </button>
          <button
            type="button"
            onClick={() =>
              selectedStrategy && void copyStrategy(selectedStrategy)
            }
            disabled={!selectedStrategy || copyingStrategyId !== null}
            aria-label={text(language, '复制当前策略', 'Copy current strategy')}
            title={text(language, '复制当前策略', 'Copy current strategy')}
            className="shrink-0 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-2.5 text-nofx-text-muted hover:text-nofx-text disabled:opacity-50"
          >
            {selectedStrategy && copyingStrategyId === selectedStrategy.id ? (
              <Loader2 className="h-4 w-4 animate-spin" />
            ) : (
              <Copy className="h-4 w-4" />
            )}
          </button>
          <button
            type="button"
            onClick={() => setShowImport(true)}
            aria-label={text(language, '导入策略', 'Import strategy')}
            title={text(language, '导入策略', 'Import strategy')}
            className="shrink-0 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-2.5 text-nofx-text-muted hover:text-nofx-text"
          >
            <Upload className="h-4 w-4" />
          </button>
        </div>
      </div>

      <div className="grid min-h-[calc(100vh-137px)] grid-cols-1 md:grid-cols-[260px_minmax(0,1fr)]">
        <aside className="hidden border-r border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper p-3 md:block">
          <div className="mb-2 flex items-center justify-between px-2">
            <span className="text-xs font-medium uppercase tracking-wide text-nofx-text-muted">
              {text(language, '我的策略', 'My strategies')}
            </span>
            <div className="flex items-center gap-1">
              <button
                type="button"
                onClick={() => void refreshStrategies()}
                disabled={listRefreshing}
                aria-label={text(
                  language,
                  '刷新策略列表',
                  'Refresh strategy list'
                )}
                title={text(language, '刷新策略列表', 'Refresh strategy list')}
                className="rounded-md p-1 text-nofx-text-muted hover:text-nofx-text disabled:opacity-50"
              >
                <RefreshCw
                  className={`h-3.5 w-3.5 ${listRefreshing ? 'animate-spin' : ''}`}
                />
              </button>
              <button
                type="button"
                onClick={() => openCreate()}
                aria-label={text(language, '新建策略', 'New strategy')}
                title={text(language, '新建策略', 'New strategy')}
                className="rounded-md p-1 text-nofx-text-muted hover:text-nofx-text"
              >
                <Plus className="h-3.5 w-3.5" />
              </button>
              <button
                type="button"
                onClick={() => setShowImport(true)}
                aria-label={text(language, '导入策略', 'Import strategy')}
                title={text(language, '导入策略', 'Import strategy')}
                className="rounded-md p-1 text-nofx-text-muted hover:text-nofx-text"
              >
                <Upload className="h-3.5 w-3.5" />
              </button>
            </div>
          </div>
          <div className="space-y-2">
            {strategies.map((strategy) => (
              <div
                key={strategy.id}
                className={`relative rounded-lg border px-3 py-3 transition ${
                  selectedStrategy?.id === strategy.id
                    ? 'border-nofx-gold bg-nofx-gold/10'
                    : 'border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter hover:border-[rgba(25,36,52,0.24)]'
                }`}
              >
                <div className="flex items-center justify-between gap-2">
                  <button
                    type="button"
                    onClick={() => handleSelectStrategy(strategy)}
                    className="min-w-0 flex-1 text-left after:absolute after:inset-0 after:rounded-lg after:content-['']"
                  >
                    <span className="line-clamp-2 text-sm font-medium text-nofx-text">
                      {strategy.name}
                    </span>
                  </button>
                  {strategy.is_active ? (
                    <span className="shrink-0 rounded-sm bg-nofx-success/15 px-1.5 py-0.5 text-xs text-nofx-success">
                      {text(language, '启用中', 'Active')}
                    </span>
                  ) : null}
                </div>
                <div className="mt-1.5 flex items-center justify-between gap-2">
                  {strategyTypeOf(strategy.config) === 'grid_trading' ? (
                    <span className="inline-flex items-center gap-1 rounded-sm bg-nofx-gold/15 px-1.5 py-0.5 text-xs text-nofx-gold">
                      <LayoutGrid className="h-3 w-3" />
                      {text(language, '网格交易', 'Grid Trading')}
                    </span>
                  ) : (
                    <span className="inline-flex items-center gap-1 rounded-sm bg-[rgba(25,36,52,0.08)] px-1.5 py-0.5 text-xs text-nofx-text-muted">
                      <Bot className="h-3 w-3" />
                      {text(language, 'AI 交易', 'AI Trading')}
                    </span>
                  )}
                  <button
                    type="button"
                    onClick={() => void copyStrategy(strategy)}
                    disabled={copyingStrategyId !== null}
                    aria-label={text(
                      language,
                      `复制策略 ${strategy.name}`,
                      `Copy strategy ${strategy.name}`
                    )}
                    title={text(
                      language,
                      '复制为新策略并编辑',
                      'Copy as a new strategy to edit'
                    )}
                    className="relative z-10 inline-flex items-center gap-1 rounded-md border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-2 py-0.5 text-xs text-nofx-text-muted transition hover:border-nofx-gold/50 hover:text-nofx-text disabled:cursor-not-allowed disabled:opacity-50"
                  >
                    {copyingStrategyId === strategy.id ? (
                      <Loader2 className="h-3 w-3 animate-spin" />
                    ) : (
                      <Copy className="h-3 w-3" />
                    )}
                    <span>{text(language, '复制', 'Copy')}</span>
                  </button>
                </div>
                {strategy.description ? (
                  <div className="mt-1 line-clamp-2 text-xs text-nofx-text-muted">
                    {strategy.description}
                  </div>
                ) : null}
              </div>
            ))}
          </div>
        </aside>

        <main className="overflow-y-auto p-5">
          {selectedStrategy && editingConfig ? (
            <div className="mx-auto max-w-7xl space-y-4">
              <section className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
                <div className="flex flex-wrap items-start justify-between gap-4">
                  <div className="min-w-0 flex-1">
                    <input
                      value={selectedStrategy.name}
                      onChange={(event) => {
                        setSelectedStrategy({
                          ...selectedStrategy,
                          name: event.target.value,
                        })
                        setHasChanges(true)
                      }}
                      className="w-full bg-transparent text-lg font-semibold text-nofx-text outline-hidden"
                    />
                    <input
                      value={selectedStrategy.description || ''}
                      onChange={(event) => {
                        setSelectedStrategy({
                          ...selectedStrategy,
                          description: event.target.value,
                        })
                        setHasChanges(true)
                      }}
                      placeholder={text(
                        language,
                        '一行策略备注',
                        'One-line strategy note'
                      )}
                      className="mt-1 w-full bg-transparent text-sm text-nofx-text-muted outline-hidden placeholder:text-nofx-text-muted/50"
                    />
                    {hasChanges ? (
                      <div className="mt-2 text-xs text-nofx-gold">
                        {text(language, '有未保存的更改', 'Unsaved changes')}
                      </div>
                    ) : null}
                    <div className="mt-3 flex flex-wrap items-center gap-2">
                      <span className="text-xs text-nofx-text-muted">
                        {text(language, '策略类型', 'Strategy type')}
                      </span>
                      <button
                        type="button"
                        onClick={() => switchEditingType('ai_trading')}
                        className={`inline-flex items-center gap-1.5 rounded-lg border px-3 py-1.5 text-xs transition ${
                          !isGrid
                            ? 'border-nofx-gold bg-nofx-gold/10 text-nofx-gold'
                            : 'border-[rgba(25,36,52,0.14)] text-nofx-text-muted hover:text-nofx-text'
                        }`}
                      >
                        <Bot className="h-3.5 w-3.5" />
                        {text(language, 'AI 交易', 'AI Trading')}
                      </button>
                      <button
                        type="button"
                        onClick={() => switchEditingType('grid_trading')}
                        className={`inline-flex items-center gap-1.5 rounded-lg border px-3 py-1.5 text-xs transition ${
                          isGrid
                            ? 'border-nofx-gold bg-nofx-gold/10 text-nofx-gold'
                            : 'border-[rgba(25,36,52,0.14)] text-nofx-text-muted hover:text-nofx-text'
                        }`}
                      >
                        <LayoutGrid className="h-3.5 w-3.5" />
                        {text(language, '网格交易', 'Grid Trading')}
                      </button>
                    </div>
                  </div>
                  <div className="flex w-full flex-wrap gap-2 sm:w-auto">
                    <button
                      type="button"
                      onClick={() => saveStrategy(true)}
                      disabled={saving}
                      className="inline-flex items-center gap-2 rounded-lg bg-nofx-success px-3 py-2 text-sm font-semibold text-nofx-bg disabled:cursor-not-allowed disabled:opacity-45"
                    >
                      {saving ? (
                        <Loader2 className="h-4 w-4 animate-spin" />
                      ) : (
                        <Check className="h-4 w-4" />
                      )}
                      {text(language, '保存并使用', 'Save and use')}
                    </button>
                    <button
                      type="button"
                      onClick={() => saveStrategy()}
                      disabled={saving || !hasChanges}
                      className="inline-flex items-center gap-2 rounded-lg bg-nofx-gold px-3 py-2 text-sm font-semibold text-nofx-bg disabled:cursor-not-allowed disabled:opacity-45"
                    >
                      {saving ? (
                        <Loader2 className="h-4 w-4 animate-spin" />
                      ) : (
                        <Save className="h-4 w-4" />
                      )}
                      {text(language, '保存', 'Save')}
                    </button>
                    {!selectedStrategy.is_active ? (
                      <button
                        type="button"
                        onClick={activateStrategy}
                        className="inline-flex items-center gap-2 rounded-lg border border-nofx-success/30 bg-nofx-success/10 px-3 py-2 text-sm text-nofx-success hover:bg-nofx-success/15"
                      >
                        <Check className="h-4 w-4" />
                        {text(language, '仅启用', 'Activate only')}
                      </button>
                    ) : null}
                    {!selectedStrategy.is_active ? (
                      <button
                        type="button"
                        onClick={deleteStrategy}
                        className="inline-flex items-center gap-2 rounded-lg border border-nofx-danger/25 bg-nofx-danger/10 px-3 py-2 text-sm text-nofx-danger hover:bg-nofx-danger/15"
                      >
                        <Trash2 className="h-4 w-4" />
                        {text(language, '删除', 'Delete')}
                      </button>
                    ) : null}
                    <button
                      type="button"
                      onClick={() => void copyStrategy(selectedStrategy)}
                      disabled={copyingStrategyId !== null}
                      title={text(
                        language,
                        '复制当前已保存的策略为新策略并编辑',
                        'Copy the saved strategy as a new strategy to edit'
                      )}
                      className="inline-flex items-center gap-2 rounded-lg border border-[rgba(25,36,52,0.14)] px-3 py-2 text-sm text-nofx-text-muted hover:text-nofx-text disabled:cursor-not-allowed disabled:opacity-50"
                    >
                      {copyingStrategyId === selectedStrategy.id ? (
                        <Loader2 className="h-4 w-4 animate-spin" />
                      ) : (
                        <Copy className="h-4 w-4" />
                      )}
                      {text(language, '复制', 'Copy')}
                    </button>
                    <button
                      type="button"
                      onClick={() => void exportStrategy()}
                      title={text(
                        language,
                        '导出已保存的策略配置（含数据源凭据，请妥善保管文件）',
                        'Export the saved strategy config (includes data-source credentials — keep the file safe)'
                      )}
                      className="inline-flex items-center gap-2 rounded-lg border border-[rgba(25,36,52,0.14)] px-3 py-2 text-sm text-nofx-text-muted hover:text-nofx-text"
                    >
                      <Download className="h-4 w-4" />
                      {text(language, '导出', 'Export')}
                    </button>
                  </div>
                </div>
              </section>

              {/* P31 abnormal-value warning summary. Advisory only —
                  it never disables the save buttons above. */}
              {!isGrid && riskWarnings.length > 0 ? (
                <section
                  className={`rounded-lg border p-4 ${
                    worstRiskWarningLevel(riskWarnings) === 'red'
                      ? 'border-nofx-danger/50 bg-nofx-danger/10'
                      : 'border-amber-500/50 bg-amber-500/10'
                  }`}
                >
                  <div
                    className={`mb-2 flex items-center gap-2 text-sm font-semibold ${
                      worstRiskWarningLevel(riskWarnings) === 'red'
                        ? 'text-nofx-danger'
                        : 'text-amber-600'
                    }`}
                  >
                    <TriangleAlert className="h-4 w-4 shrink-0" />
                    {translate('p31.riskWarnings.summaryTitle', language as Language, {
                      count: riskWarnings.length,
                    })}
                  </div>
                  <ul className="space-y-1">
                    {riskWarnings.map((warning, i) => (
                      <li
                        key={`${warning.field}-${warning.messageKey}-${i}`}
                        className={`text-xs leading-snug ${
                          warning.level === 'red'
                            ? 'text-nofx-danger'
                            : 'text-amber-600'
                        }`}
                      >
                        {riskWarningText(warning, language as Language)}
                      </li>
                    ))}
                  </ul>
                  <p className="mt-2 text-[11px] leading-snug text-nofx-text-muted">
                    {translate('p31.riskWarnings.summaryNote', language as Language)}
                  </p>
                </section>
              ) : null}

              {/* Publish to the strategy market (P24b). The flags ride the
                  normal save flow (PUT /strategies/:id carries is_public /
                  config_visible); the public payload is whitelist-serialized
                  server-side — prompt text and data-source credentials are
                  never exposed. */}
              <section className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
                <div className="mb-1 text-sm font-semibold text-nofx-text">
                  {text(language, '发布到策略市场', 'Publish to the strategy market')}
                </div>
                <p className="mb-4 text-xs text-nofx-text-muted">
                  {text(language, '发布后，其他登录用户可以在策略市场看到名称、说明与使用人数，并可克隆到自己的策略列表。公开载荷由服务端白名单序列化：提示词正文与外部数据源凭据永远不会公开。', 'Once published, other signed-in users can see the name, description and usage count in the strategy market and clone it into their own list. The public payload is whitelist-serialized on the server: prompt text and external data-source credentials are never exposed.')}
                </p>
                <div className="space-y-3">
                  <label className="flex items-center justify-between gap-4 cursor-pointer">
                    <span className="text-sm text-nofx-text">
                      {text(language, '在策略市场公开此策略', 'List this strategy in the market')}
                    </span>
                    <input
                      type="checkbox"
                      checked={!!selectedStrategy.is_public}
                      onChange={(event) => {
                        setSelectedStrategy({
                          ...selectedStrategy,
                          is_public: event.target.checked,
                        })
                        setHasChanges(true)
                      }}
                      className="h-4 w-4 accent-[#C9A227]"
                    />
                  </label>
                  <label className="flex items-center justify-between gap-4 cursor-pointer">
                    <span className="text-sm text-nofx-text">
                      {text(language, '公开配置摘要', 'Show the config summary')}
                      <span className="block text-xs text-nofx-text-muted mt-0.5">
                        {text(language, '仅含币源类型、周期、指标名与风控上限等结构信息，不含提示词与凭据。', 'Structural facts only — coin source, timeframes, indicator names and risk caps. No prompts, no credentials.')}
                      </span>
                    </span>
                    <input
                      type="checkbox"
                      checked={!!selectedStrategy.config_visible}
                      disabled={!selectedStrategy.is_public}
                      onChange={(event) => {
                        setSelectedStrategy({
                          ...selectedStrategy,
                          config_visible: event.target.checked,
                        })
                        setHasChanges(true)
                      }}
                      className="h-4 w-4 accent-[#C9A227] disabled:opacity-40"
                    />
                  </label>
                </div>
              </section>

              {isGrid && gridConfig ? (
                <GridConfigEditor
                  config={gridConfig}
                  onChange={patchGrid}
                  language={language}
                />
              ) : null}

              {!isGrid && aiConfig && coinSource && indicators && risk ? (
                <>
              <section className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
                <div className="mb-2 text-sm font-semibold text-nofx-text">
                  {text(
                    language,
                    '策略提示词（追加到 AI 决策提示词）',
                    'Strategy prompt (appended to the AI decision prompt)'
                  )}
                </div>
                <p className="mb-3 text-xs text-nofx-text-muted">
                  {text(
                    language,
                    '保存后，这段文字会附加在内置决策提示词之后，指导 AI 每个周期的选币与持仓判断。',
                    'Once saved, this text is appended after the built-in decision prompt and guides the AI\u2019s market selection and position calls every cycle.'
                  )}
                </p>
                <textarea
                  value={aiConfig.custom_prompt || ''}
                  onChange={(event) =>
                    patchAI({ custom_prompt: event.target.value })
                  }
                  placeholder={text(
                    language,
                    '例如：只交易干净的趋势；趋势与 K 线冲突时跳过入场。',
                    'Example: only trade clean trends; skip entries when the trend conflicts with candles.'
                  )}
                  className="h-28 w-full resize-none rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text outline-hidden placeholder:text-nofx-text-muted/50"
                />
              </section>

              <PromptSectionsEditor
                sections={aiConfig.prompt_sections}
                onChange={(sections) => patchAI({ prompt_sections: sections })}
                promptLanguage={editingConfig.language || 'en'}
                onPromptLanguageChange={setPromptLanguage}
                language={language}
              />

              <StrategyValidationPanel
                key={selectedStrategy.id}
                config={simplifyConfig(editingConfig)}
                language={language}
              />

              <section className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
                <div className="mb-4 flex flex-wrap items-center justify-between gap-3">
                  <div>
                    <div className="flex items-center gap-2 text-sm font-semibold text-nofx-text">
                      <Sparkles className="h-4 w-4 text-nofx-gold" />
                      {text(language, '标的池', 'Markets')}
                    </div>
                    <div className="mt-1 text-xs text-nofx-text-muted">
                      {text(
                        language,
                        '选择标的来源：固定标的池、Hyperliquid 榜单，或币安本地榜单（AI500 / OI 排行）。',
                        'Choose the coin source: a pinned universe, Hyperliquid boards, or Binance local boards (AI500 / OI rankings).'
                      )}
                    </div>
                  </div>
                  {sourceType === 'static' ? (
                    <div className="flex flex-wrap gap-2">
                      <button
                        type="button"
                        onClick={() => {
                          void loadSymbols()
                        }}
                        disabled={symbolsLoading}
                        className="inline-flex items-center gap-2 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper px-3 py-2 text-xs text-nofx-text-muted hover:text-nofx-text disabled:opacity-50"
                      >
                        <RefreshCw
                          className={`h-3.5 w-3.5 ${symbolsLoading ? 'animate-spin' : ''}`}
                        />
                        {text(language, '刷新', 'Refresh')}
                      </button>
                      {selectedSymbols.length > 0 ? (
                        <button
                          type="button"
                          onClick={() =>
                            patchCoinSource({
                              static_coins: [],
                            })
                          }
                          className="rounded-lg border border-[rgba(25,36,52,0.14)] px-3 py-2 text-xs text-nofx-text-muted hover:text-nofx-text"
                        >
                          {text(language, '清空已选', 'Clear selected')}
                        </button>
                      ) : null}
                    </div>
                  ) : null}
                </div>

                <div className="mb-2 text-xs text-nofx-text-muted">
                  {text(language, '选币来源', 'Coin source')}
                </div>
                <div className="mb-4 grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
                  {coinSourceOptions.map((option) => {
                    const active = sourceType === option.value
                    return (
                      <button
                        key={option.value}
                        type="button"
                        onClick={() =>
                          patchCoinSource({ source_type: option.value })
                        }
                        className={`rounded-lg border p-3 text-left transition ${
                          active
                            ? 'border-nofx-gold bg-nofx-gold/10'
                            : 'border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper hover:border-[rgba(25,36,52,0.24)]'
                        }`}
                      >
                        <div className="flex items-center justify-between gap-3">
                          <div className="text-sm font-semibold text-nofx-text">
                            {text(language, option.zh, option.en)}
                          </div>
                          {active ? (
                            <Check className="h-4 w-4 shrink-0 text-nofx-gold" />
                          ) : null}
                        </div>
                        <div className="mt-1.5 text-xs text-nofx-text-muted">
                          {text(language, option.zhDesc, option.enDesc)}
                        </div>
                      </button>
                    )
                  })}
                </div>

                {sourceType === 'hyper_main' ? (
                  <div className="mb-4 flex flex-wrap items-center gap-3">
                    <span className="text-sm text-nofx-text-muted">
                      {text(language, '主板条数', 'Board size')}
                    </span>
                    <select
                      value={coinSource.hyper_main_limit || 30}
                      onChange={(event) =>
                        patchCoinSource({
                          hyper_main_limit: Math.max(
                            Number(event.target.value),
                            1
                          ),
                        })
                      }
                      className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                    >
                      {withCurrentValue(
                        topNOptions,
                        coinSource.hyper_main_limit
                      ).map((value) => (
                        <option key={value} value={value}>
                          Top {value}
                        </option>
                      ))}
                    </select>
                    <span className="text-xs text-nofx-text-muted">
                      {text(
                        language,
                        '运行时交易主板 Top N；主板每个周期刷新。',
                        'Trade the main board Top N at runtime; the board refreshes each cycle.'
                      )}
                    </span>
                  </div>
                ) : null}

                {isBoardSource ? (
                  <div className="mb-4 flex flex-wrap items-center gap-3">
                    <span className="text-sm text-nofx-text-muted">
                      {text(language, '榜单条数', 'Board size')}
                    </span>
                    <select
                      value={
                        boardLimitValue ||
                        // Display fallback mirrors the backend default
                        // resolution (store.NormalizeProductSchema): ai500
                        // defaults to Top 10 since P28, oi boards to Top 3.
                        (sourceType === 'ai500' ? 10 : 3)
                      }
                      onChange={(event) =>
                        patchCoinSource({
                          [boardLimitField]: Math.max(
                            Number(event.target.value),
                            1
                          ),
                        })
                      }
                      className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                    >
                      {withCurrentValue(boardLimitOptions, boardLimitValue).map(
                        (value) => (
                          <option key={value} value={value}>
                            Top {value}
                          </option>
                        )
                      )}
                    </select>
                    <span className="text-xs text-nofx-text-muted">
                      {text(
                        language,
                        '本地榜单每 5 分钟由币安市场快照重算；候选上限 10 个。',
                        'The local board is recomputed from Binance market snapshots every 5 minutes; capped at 10 candidates.'
                      )}
                    </span>
                  </div>
                ) : null}

                {sourceType === 'ai500' ? (
                  <div className="mb-4 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper p-4">
                    <div className="mb-1 text-sm font-semibold text-nofx-text">
                      {text(language, 'AI500 高级设置', 'AI500 advanced settings')}
                    </div>
                    <p className="mb-4 text-xs leading-snug text-nofx-text-muted">
                      {text(
                        language,
                        '以下设置只作用于本策略，在每轮选币时按最新快照现算。不设置 = 全局默认（默认权重、综合分位、双向）。',
                        'These settings apply to this strategy only and are evaluated per cycle against the latest snapshot. Unset = global defaults (default weights, pooled percentiles, both directions).'
                      )}
                    </p>

                    <div className="mb-2 text-xs font-medium text-nofx-text-muted">
                      {text(language, '选币方式', 'Selection mode')}
                    </div>
                    <div
                      className="mb-4 grid gap-3 sm:grid-cols-2"
                      data-testid="ai500-selection-mode"
                    >
                      {(
                        [
                          {
                            value: 'legacy',
                            zh: '旧版 AI500 评分榜（默认）',
                            en: 'Legacy AI500 score board (default)',
                            zhDesc: '按加权综合分取 Top-N，支持下方的权重、方向与形态筛选。',
                            enDesc: 'Top-N by weighted composite score, with the weight, direction and pattern settings below.',
                          },
                          {
                            value: 'funnel',
                            zh: 'Regime 漏斗（Stage 0/1/2）',
                            en: 'Regime funnel (Stage 0/1/2)',
                            zhDesc: 'Stage 0 按市场宽度判定 UP / DOWN / CHOP；Stage 1 多空走廊分池；Stage 2 确定性结构与量能门控；存活者按分数送入 LLM。',
                            enDesc: 'Stage 0 classifies the regime (UP / DOWN / CHOP) from market breadth; Stage 1 builds long/short corridor pools; Stage 2 applies deterministic structure & participation gates; survivors go to the LLM by score.',
                          },
                        ] as const
                      ).map((option) => {
                        const active = funnelSettings.mode === option.value
                        return (
                          <button
                            key={option.value}
                            type="button"
                            aria-pressed={active}
                            onClick={() =>
                              patchCoinSource(
                                selectionModePatch(option.value, coinSource)
                              )
                            }
                            className={`rounded-lg border p-3 text-left transition ${
                              active
                                ? 'border-nofx-gold bg-nofx-gold/10'
                                : 'border-[rgba(25,36,52,0.14)] bg-nofx-bg hover:border-[rgba(25,36,52,0.24)]'
                            }`}
                          >
                            <div className="flex items-center justify-between gap-3">
                              <div className="text-sm font-semibold text-nofx-text">
                                {text(language, option.zh, option.en)}
                              </div>
                              {active ? (
                                <Check className="h-4 w-4 shrink-0 text-nofx-gold" />
                              ) : null}
                            </div>
                            <div className="mt-1.5 text-xs text-nofx-text-muted">
                              {text(language, option.zhDesc, option.enDesc)}
                            </div>
                          </button>
                        )
                      })}
                    </div>

                    {funnelMode ? (
                      <div
                        className="mb-4 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg p-4"
                        data-testid="ai500-funnel-settings"
                      >
                        <div className="mb-1 text-sm font-semibold text-nofx-text">
                          {text(language, '漏斗设置', 'Funnel settings')}
                        </div>
                        <div className="mb-4 flex items-start gap-2 text-xs leading-snug text-amber-600">
                          <TriangleAlert className="mt-px h-3.5 w-3.5 shrink-0" />
                          <span>
                            {text(
                              language,
                              '所有走廊与硬门阈值均未经验证（UNVALIDATED），需回放校准与影子期样本外检验后才能作为实盘依据。',
                              'All corridor and gate thresholds are UNVALIDATED: they need replay calibration and out-of-sample shadow validation before being relied on live.'
                            )}
                          </span>
                        </div>

                        <div className="mb-2 text-xs font-medium text-nofx-text-muted">
                          {text(language, '多空方向', 'Long / short sides')}
                        </div>
                        <div
                          className="mb-2 grid gap-3 sm:grid-cols-3"
                          data-testid="ai500-funnel-sides"
                        >
                          {(
                            [
                              {
                                value: 'mixed',
                                zh: '多空混合（默认）',
                                en: 'Long + short mixed (default)',
                                zhDesc: '两侧各自建池、各自过门，送审时按分数合并排序。',
                                enDesc: 'Each side builds its own pool and runs its own gates; survivors are merged by score for the LLM.',
                              },
                              {
                                value: 'long_only',
                                zh: '仅多头',
                                en: 'Long only',
                                zhDesc: '只运行多头走廊与多头门控，空头侧不送审。',
                                enDesc: 'Only the long corridor and long gates run; the short side is never sent to the LLM.',
                              },
                              {
                                value: 'short_only',
                                zh: '仅空头',
                                en: 'Short only',
                                zhDesc: '只运行空头走廊与空头门控，多头侧不送审。',
                                enDesc: 'Only the short corridor and short gates run; the long side is never sent to the LLM.',
                              },
                            ] as const
                          ).map((option) => {
                            const active =
                              !hasNoFunnelSide(coinSource) &&
                              funnelSettings.sideMode === option.value
                            return (
                              <button
                                key={option.value}
                                type="button"
                                aria-pressed={active}
                                onClick={() =>
                                  patchCoinSource(sideModePatch(option.value))
                                }
                                className={`rounded-lg border p-3 text-left transition ${
                                  active
                                    ? 'border-nofx-gold bg-nofx-gold/10'
                                    : 'border-[rgba(25,36,52,0.14)] bg-nofx-bg hover:border-[rgba(25,36,52,0.24)]'
                                }`}
                              >
                                <div className="flex items-center justify-between gap-3">
                                  <div className="text-sm font-semibold text-nofx-text">
                                    {text(language, option.zh, option.en)}
                                  </div>
                                  {active ? (
                                    <Check className="h-4 w-4 shrink-0 text-nofx-gold" />
                                  ) : null}
                                </div>
                                <div className="mt-1.5 text-xs text-nofx-text-muted">
                                  {text(language, option.zhDesc, option.enDesc)}
                                </div>
                              </button>
                            )
                          })}
                        </div>
                        {hasNoFunnelSide(coinSource) ? (
                          <div className="mb-2 flex items-start gap-2 text-xs leading-snug text-nofx-danger">
                            <TriangleAlert className="mt-px h-3.5 w-3.5 shrink-0" />
                            <span>
                              {text(
                                language,
                                '已保存的配置把多头与空头都关闭了，漏斗不会产出任何候选。请选择一种方向。',
                                'The stored config disables both the long and the short side, so the funnel yields no candidates. Pick a side mode.'
                              )}
                            </span>
                          </div>
                        ) : null}
                        <div className="mb-4" />

                        <label className="mb-4 flex cursor-pointer items-center justify-between gap-4">
                          <span>
                            <span className="block text-sm text-nofx-text">
                              {text(language, '市场状态门控（Regime gate）', 'Regime gating')}
                            </span>
                            <span className="mt-0.5 block text-xs text-nofx-text-muted">
                              {text(
                                language,
                                '开启（默认）：UP 只送审多头（2L/0S，空头仅影子记账）；DOWN 只送审空头（0L/2S，多头仅影子记账）；CHOP 双向减半保留（1L/1S，两侧需相对强弱）。关闭：regime 仍计算并写入日志，但不再关闭任何一侧。',
                                'On (default): UP sends only longs (2L/0S, shorts shadow-logged only); DOWN sends only shorts (0L/2S, longs shadow-logged only); CHOP keeps both sides open at half quota (1L/1S, relative strength on both sides). Off: the regime is still computed and logged but never closes a side.'
                              )}
                            </span>
                          </span>
                          <input
                            type="checkbox"
                            data-testid="ai500-funnel-regime-gate"
                            checked={funnelSettings.regimeGate}
                            onChange={(event) =>
                              patchCoinSource(regimeGatePatch(event.target.checked))
                            }
                            className="shrink-0"
                          />
                        </label>

                        <div className="mb-4 grid gap-4 sm:grid-cols-2">
                          <div className="flex items-center justify-between gap-4">
                            <span>
                              <span className="block text-sm text-nofx-text">
                                {text(language, '每侧入池深度', 'Pool depth per side')}
                              </span>
                              <span className="mt-0.5 block text-xs text-nofx-text-muted">
                                {text(
                                  language,
                                  'Stage 1 每侧入池上限。自动 = 按 regime 额度：UP 多 12 / 空 0（仅影子），DOWN 多 0（仅影子）/ 空 12，CHOP 每侧 6。',
                                  'Stage 1 pool cap per side. Auto = regime quota: UP 12L / 0S (shorts shadow only), DOWN 0L (longs shadow only) / 12S, CHOP 6 per side.'
                                )}
                              </span>
                            </span>
                            <select
                              data-testid="ai500-funnel-pool-depth"
                              value={funnelSettings.poolDepth}
                              onChange={(event) =>
                                patchCoinSource(poolDepthPatch(event.target.value))
                              }
                              className="shrink-0 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                            >
                              <option value={FUNNEL_POOL_DEPTH_AUTO}>
                                {text(language, '自动（按 regime）', 'Auto (by regime)')}
                              </option>
                              {withCurrentValue(
                                [...FUNNEL_POOL_DEPTH_OPTIONS],
                                funnelSettings.poolDepth || undefined
                              ).map((value) => (
                                <option key={value} value={value}>
                                  {value}
                                </option>
                              ))}
                            </select>
                          </div>

                          <label className="flex items-center justify-between gap-4">
                            <span>
                              <span className="block text-sm text-nofx-text">
                                {text(language, '送审配额', 'Send quota')}
                              </span>
                              <span className="mt-0.5 block text-xs text-nofx-text-muted">
                                {text(
                                  language,
                                  'Stage 2 送入 LLM 配额（0–8）。0 = 自动（UP 2L / DOWN 2S / CHOP 1L+1S）；填 N 则 UP NL、DOWN NS、CHOP ⌈N/2⌉L+⌈N/2⌉S（不超过入池深度）。',
                                  'Stage 2 send-to-LLM quota (0–8). 0 = auto (UP 2L / DOWN 2S / CHOP 1L+1S); N sets UP NL, DOWN NS, CHOP ⌈N/2⌉L+⌈N/2⌉S, capped by pool depth.'
                                )}
                              </span>
                            </span>
                            <input
                              type="number"
                              data-testid="ai500-funnel-send-quota"
                              min={FUNNEL_SEND_QUOTA_AUTO}
                              max={FUNNEL_SEND_QUOTA_MAX}
                              step={1}
                              value={funnelSettings.sendQuota}
                              onChange={(event) =>
                                patchCoinSource(sendQuotaPatch(event.target.value))
                              }
                              className="w-24 shrink-0 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                            />
                          </label>
                        </div>

                        <p className="text-[11px] leading-snug text-nofx-text-muted">
                          {text(
                            language,
                            '影子记账：每轮的 regime、两侧入池名单与各硬门否决原因都会写入决策日志（包括被 regime 关掉的一侧），供回放与影子期验证。送审数为 0 时本轮跳过 LLM。',
                            'Shadow logging: every cycle records the regime, both sides’ pool picks and each gate rejection reason in the decision log (including the side closed by the regime) for replay and shadow validation. Zero survivors skips the LLM for that cycle.'
                          )}
                        </p>
                      </div>
                    ) : null}

                    {funnelMode ? (
                      <p className="mb-4 text-[11px] leading-snug text-nofx-text-muted">
                        {text(
                          language,
                          '漏斗模式下，旧版的评分权重、方向信号、形态筛选与分层分位不参与选币；已保存的值保留，切回旧版即恢复。',
                          'In funnel mode the legacy scoring weights, direction, pattern screens and tiered percentiles are not used; stored values are kept and come back when you switch to legacy.'
                        )}
                      </p>
                    ) : (
                    <>
                    <div className="mb-2 text-xs font-medium text-nofx-text-muted">
                      {text(language, '评分权重（留空 = 默认）', 'Scoring weights (blank = default)')}
                    </div>
                    <div className="mb-2 grid gap-3 sm:grid-cols-2 xl:grid-cols-5">
                      {(
                        [
                          { key: 'liquidity', zh: '流动性', en: 'Liquidity', def: 0.1 },
                          { key: 'momentum_24h', zh: '24h 动量', en: '24h momentum', def: 0.35 },
                          { key: 'oi_delta_1h', zh: 'OI 变化', en: 'OI change', def: 0.3 },
                          { key: 'volatility', zh: '波动率', en: 'Volatility', def: 0.05 },
                          { key: 'momentum_1h', zh: '1h 动量', en: '1h momentum', def: 0.1 },
                        ] as Array<{ key: keyof AI500ScoreWeights; zh: string; en: string; def: number }>
                      ).map((field) => (
                        <label key={field.key} className="space-y-1">
                          <span className="text-xs text-nofx-text-muted">
                            {text(language, field.zh, field.en)}
                          </span>
                          <input
                            type="number"
                            min={0}
                            step={0.05}
                            value={coinSource.ai500_weights?.[field.key] ?? ''}
                            placeholder={String(field.def)}
                            onChange={(event) =>
                              setAI500Weight(field.key, event.target.value)
                            }
                            className={`w-full rounded-lg border bg-nofx-bg px-3 py-2 text-sm text-nofx-text ${warnBorderClass(`coin_source.ai500_weights.${field.key}`)}`}
                          />
                          {renderFieldWarnings(`coin_source.ai500_weights.${field.key}`)}
                        </label>
                      ))}
                    </div>
                    {renderFieldWarnings('coin_source.ai500_weights')}
                    <div className="mb-4 flex items-center gap-3">
                      <span className="text-[11px] leading-snug text-nofx-text-muted">
                        {text(
                          language,
                          '引擎按可用成分自动归一，只看比例；填 0 表示禁用该成分。',
                          'The engine renormalizes over available components — only ratios matter; 0 disables a component.'
                        )}
                      </span>
                      <button
                        type="button"
                        onClick={() =>
                          patchCoinSource({ ai500_weights: undefined })
                        }
                        className="shrink-0 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-1.5 text-xs text-nofx-text transition hover:border-[rgba(25,36,52,0.24)]"
                      >
                        {text(language, '还原默认', 'Restore defaults')}
                      </button>
                    </div>

                    <div className="mb-2 text-xs font-medium text-nofx-text-muted">
                      {text(language, '方向信号', 'Direction')}
                    </div>
                    <div className="mb-4 grid gap-3 sm:grid-cols-3">
                      {(
                        [
                          {
                            value: 'both',
                            zh: '双向（默认）',
                            en: 'Both (default)',
                            zhDesc: '按综合分取 Top-N，本质是多头榜。',
                            enDesc: 'Top-N by score — effectively a long board.',
                          },
                          {
                            value: 'long_only',
                            zh: '仅多头',
                            en: 'Long only',
                            zhDesc: '在双向基础上加一道过滤：24h 动量必须为正。',
                            enDesc: 'Adds one filter on top of Both: 24h momentum must be positive.',
                          },
                          {
                            value: 'long_short_split',
                            zh: '多空分榜',
                            en: 'Long/short split',
                            zhDesc: 'Top 端取多头候选、排名末端取空头候选，条数均分（奇数时多头多 1）。',
                            enDesc: 'Top end = long candidates, bottom end = short candidates; split evenly, odd remainder to longs.',
                          },
                        ] as const
                      ).map((option) => {
                        const active =
                          (coinSource.ai500_direction || 'both') === option.value
                        return (
                          <button
                            key={option.value}
                            type="button"
                            onClick={() =>
                              patchCoinSource({
                                ai500_direction:
                                  option.value === 'both'
                                    ? undefined
                                    : option.value,
                              })
                            }
                            className={`rounded-lg border p-3 text-left transition ${
                              active
                                ? 'border-nofx-gold bg-nofx-gold/10'
                                : 'border-[rgba(25,36,52,0.14)] bg-nofx-bg hover:border-[rgba(25,36,52,0.24)]'
                            }`}
                          >
                            <div className="flex items-center justify-between gap-3">
                              <div className="text-sm font-semibold text-nofx-text">
                                {text(language, option.zh, option.en)}
                              </div>
                              {active ? (
                                <Check className="h-4 w-4 shrink-0 text-nofx-gold" />
                              ) : null}
                            </div>
                            <div className="mt-1.5 text-xs text-nofx-text-muted">
                              {text(language, option.zhDesc, option.enDesc)}
                            </div>
                          </button>
                        )
                      })}
                    </div>

                    <div className="mb-2 text-xs font-medium text-nofx-text-muted">
                      {text(language, '形态筛选（勾选后候选须至少命中一个）', 'Pattern screens (candidates must match at least one checked)')}
                    </div>
                    <div className="mb-2 grid gap-3 sm:grid-cols-2">
                      {(
                        [
                          {
                            tag: 'strong_breakout',
                            zh: '强势突破',
                            en: 'Strong breakout',
                            zhDesc: '24h 动量分位 ≥80% 且 OI 变化分位 ≥70%（OI 共振防单根拉盘）。',
                            enDesc: '24h momentum percentile ≥80% and OI change percentile ≥70% (OI resonance guards against single-candle pumps).',
                          },
                          {
                            tag: 'trend_continuation',
                            zh: '趋势延续',
                            en: 'Trend continuation',
                            zhDesc: '1h 与 24h 动量原始值均为正，且两者分位均 ≥60%。',
                            enDesc: 'Raw 1h and 24h momentum both positive, both percentiles ≥60%.',
                          },
                          {
                            tag: 'oversold_bounce',
                            zh: '超跌反弹',
                            en: 'Oversold bounce',
                            zhDesc: '24h 动量分位 ≤15% 且波动分位 ≥60%。',
                            enDesc: '24h momentum percentile ≤15% and volatility percentile ≥60%.',
                          },
                          {
                            tag: 'squeeze_setup',
                            zh: '挤压待发',
                            en: 'Squeeze setup',
                            zhDesc: '波动分位 ≤20% 且 OI 变化分位 ≥70%。',
                            enDesc: 'Volatility percentile ≤20% and OI change percentile ≥70%.',
                          },
                          {
                            tag: 'top_gainer',
                            zh: '涨幅榜前三',
                            en: 'Top-3 gainers',
                            zhDesc: '本轮全池按 24h 涨幅排名的前三名（涨幅须为正）。这类币常伴随逼空、死猫跳或到顶派发等形态机会。',
                            enDesc: 'The round’s pool-wide top 3 by 24h gain (gain must be positive). These often carry squeeze, dead-cat or distribution setups.',
                          },
                        ] as const
                      ).map((option) => {
                        const checked = (
                          coinSource.ai500_patterns || []
                        ).includes(option.tag)
                        return (
                          <label
                            key={option.tag}
                            className="flex cursor-pointer items-start gap-3 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg p-3"
                          >
                            <input
                              type="checkbox"
                              checked={checked}
                              onChange={(event) =>
                                toggleAI500Pattern(option.tag, event.target.checked)
                              }
                              className="mt-0.5 shrink-0"
                            />
                            <span>
                              <span className="block text-sm font-semibold text-nofx-text">
                                {text(language, option.zh, option.en)}
                              </span>
                              <span className="mt-0.5 block text-xs text-nofx-text-muted">
                                {text(language, option.zhDesc, option.enDesc)}
                              </span>
                            </span>
                          </label>
                        )
                      })}
                    </div>
                    <label className="mb-3 flex cursor-pointer items-start gap-3 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg p-3">
                      <input
                        type="checkbox"
                        checked={!!coinSource.ai500_exclude_overheated}
                        onChange={(event) =>
                          patchCoinSource({
                            ai500_exclude_overheated: event.target.checked
                              ? true
                              : undefined,
                          })
                        }
                        className="mt-0.5 shrink-0"
                      />
                      <span>
                        <span className="block text-sm font-semibold text-nofx-text">
                          {text(language, '过热风险（排除项）', 'Overheated (exclusion)')}
                        </span>
                        <span className="mt-0.5 block text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '24h 动量分位 ≥90% 且资金费分位 ≥90% 的候选命中即剔除，不参与上面的入选筛选。',
                            'Candidates with 24h momentum percentile ≥90% and funding percentile ≥90% are removed outright; this is an exclusion, not one of the include screens above.'
                          )}
                        </span>
                      </span>
                    </label>
                    <label className="mb-3 flex cursor-pointer items-start gap-3 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg p-3">
                      <input
                        type="checkbox"
                        checked={!!coinSource.ai500_exclude_top_gainer}
                        onChange={(event) =>
                          patchCoinSource({
                            ai500_exclude_top_gainer: event.target.checked
                              ? true
                              : undefined,
                          })
                        }
                        className="mt-0.5 shrink-0"
                      />
                      <span>
                        <span className="block text-sm font-semibold text-nofx-text">
                          {text(language, '涨幅榜前三（排除项）', 'Top-3 gainers (exclusion)')}
                        </span>
                        <span className="mt-0.5 block text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '本轮 24h 涨幅前三的候选命中即剔除。若同时在上方勾选了「涨幅榜前三」入选筛选，排除优先（先剔除、后筛选）。',
                            'Candidates in the round’s top 3 by 24h gain are removed outright. If “Top-3 gainers” is also checked as an include screen above, the exclusion wins (exclusions run first).'
                          )}
                        </span>
                      </span>
                    </label>
                    <p className="mb-4 text-[11px] leading-snug text-nofx-text-muted">
                      {text(
                        language,
                        '命中数不足榜单条数时只给命中数，不自动放宽（缺口会记入日志）。每个入选候选命中的形态标签都会被记录，数周后按标签分组验证前向收益。',
                        'If fewer candidates match than the board size, only the matches are used — never auto-relaxed (the shortfall is logged). Every selected candidate’s matched pattern tags are recorded so forward returns can be grouped by tag after a few weeks.'
                      )}
                    </p>

                    <label className="flex cursor-pointer items-center justify-between gap-4">
                      <span>
                        <span className="block text-sm text-nofx-text">
                          {text(language, '分层分位（主流 / 山寨）', 'Tiered percentiles (majors / alts)')}
                        </span>
                        <span className="mt-0.5 block text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '开启后按流动性分层（主流层 = 前 30，其余为山寨层），分位在层内计算，同时作用于打分与形态判定。注意：主流层仅 30 个样本，分位为粗格（一格约 3.3 个百分点）。',
                            'When on, the pool splits by liquidity (majors = top 30, the rest are alts) and percentiles are computed within each tier, for both scoring and pattern checks. Note: the majors tier has only 30 samples, so its percentile grid is coarse (one step ≈ 3.3 points).'
                          )}
                        </span>
                      </span>
                      <input
                        type="checkbox"
                        checked={!!coinSource.ai500_tiered}
                        onChange={(event) =>
                          patchCoinSource({
                            ai500_tiered: event.target.checked
                              ? true
                              : undefined,
                          })
                        }
                        className="shrink-0"
                      />
                    </label>
                    </>
                    )}

                    <div className="mt-4 flex items-center justify-between gap-4">
                      <span>
                        <span className="block text-sm text-nofx-text">
                          {text(language, '最低 OI 价值（百万美元）', 'Min OI value ($M)')}
                        </span>
                        <span className="mt-0.5 block text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '候选的持仓价值（OI × 价格）低于此值时在选币阶段即剔除，名额由达标币补上；未取到 OI 的币不剔除。留空 = 默认 5，填 0 = 关闭此门。',
                            'Candidates whose open-interest value (OI × price) is below this are screened out at selection time and slots refill from passing coins; coins with no OI sample are kept. Empty = default 5, 0 = gate off.'
                          )}
                        </span>
                      </span>
                      <input
                        type="number"
                        min={0}
                        step={0.5}
                        placeholder="5"
                        value={
                          coinSource.ai500_min_oi_value_usd != null
                            ? coinSource.ai500_min_oi_value_usd / 1_000_000
                            : ''
                        }
                        onChange={(event) => {
                          const raw = event.target.value
                          if (raw === '') {
                            patchCoinSource({ ai500_min_oi_value_usd: undefined })
                            return
                          }
                          const v = Number(raw)
                          if (Number.isFinite(v) && v >= 0) {
                            patchCoinSource({
                              ai500_min_oi_value_usd: Math.round(v * 1_000_000),
                            })
                          }
                        }}
                        className="w-24 shrink-0 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                      />
                    </div>
                  </div>
                ) : null}

                {sourceType === 'hyper_rank' ? (
                  <div className="mb-4 flex flex-wrap items-center gap-3">
                    <label className="flex items-center gap-2">
                      <span className="text-sm text-nofx-text-muted">
                        {text(language, '分类', 'Category')}
                      </span>
                      <select
                        value={coinSource.hyper_rank_category || 'all'}
                        onChange={(event) =>
                          patchCoinSource({
                            hyper_rank_category: event.target
                              .value as CoinSourceConfig['hyper_rank_category'],
                          })
                        }
                        className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                      >
                        {hyperRankCategories.map((item) => (
                          <option key={item.value} value={item.value}>
                            {text(language, item.zh, item.en)}
                          </option>
                        ))}
                      </select>
                    </label>
                    <label className="flex items-center gap-2">
                      <span className="text-sm text-nofx-text-muted">
                        {text(language, '方向', 'Direction')}
                      </span>
                      <select
                        value={coinSource.hyper_rank_direction || 'gainers'}
                        onChange={(event) =>
                          patchCoinSource({
                            hyper_rank_direction: event.target
                              .value as CoinSourceConfig['hyper_rank_direction'],
                          })
                        }
                        className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                      >
                        {hyperRankDirections.map((item) => (
                          <option key={item.value} value={item.value}>
                            {text(language, item.zh, item.en)}
                          </option>
                        ))}
                      </select>
                    </label>
                    <label className="flex items-center gap-2">
                      <span className="text-sm text-nofx-text-muted">
                        {text(language, '条数', 'Size')}
                      </span>
                      <select
                        value={coinSource.hyper_rank_limit || 5}
                        onChange={(event) =>
                          patchCoinSource({
                            hyper_rank_limit: Math.max(
                              Number(event.target.value),
                              1
                            ),
                          })
                        }
                        className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                      >
                        {withCurrentValue(
                          boardLimitOptions,
                          coinSource.hyper_rank_limit
                        ).map((value) => (
                          <option key={value} value={value}>
                            Top {value}
                          </option>
                        ))}
                      </select>
                    </label>
                    <span className="text-xs text-nofx-text-muted">
                      {text(
                        language,
                        '引擎硬上限 10 个候选。',
                        'The engine hard-caps this at 10 candidates.'
                      )}
                    </span>
                  </div>
                ) : null}

                {sourceType === 'hyper_all' ? (
                  <div className="mb-4 text-xs text-nofx-text-muted">
                    {text(
                      language,
                      '运行时扫描 Hyperliquid 全部永续合约，无条数参数。',
                      'Scans every Hyperliquid perpetual at runtime; no size parameter.'
                    )}
                  </div>
                ) : null}

                {sourceType === 'static' ? (
                  <>
                <div className="mb-3 text-sm text-nofx-text-muted">
                  {text(
                    language,
                    `已选 ${selectedSymbols.length} 个标的（最多 10 个）；点击下方卡片固定或取消。`,
                    `${selectedSymbols.length} symbols pinned (up to 10); tap a card below to pin or unpin.`
                  )}
                </div>

                <div className="relative mb-4">
                  <Search className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-nofx-text-muted" />
                  <input
                    value={symbolQuery}
                    onChange={(event) => setSymbolQuery(event.target.value)}
                    placeholder={text(
                      language,
                      '搜索标的（如 BTC、SP500）',
                      'Search symbols (e.g. BTC, SP500)'
                    )}
                    className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg py-2 pl-9 pr-3 text-sm text-nofx-text outline-hidden placeholder:text-nofx-text-muted/50"
                  />
                </div>

                <div className="mb-4 flex flex-wrap gap-2">
                  {scopeOptions.map((option) => {
                    const count =
                      option.value === 'all'
                        ? symbols.filter((item) => item.category !== 'crypto')
                            .length
                        : symbols.filter(
                            (item) => item.category === option.value
                          ).length
                    return (
                      <button
                        key={option.value}
                        type="button"
                        onClick={() => setScope(option.value)}
                        className={`rounded-lg border px-3 py-2 text-xs transition ${
                          scope === option.value
                            ? 'border-nofx-gold bg-nofx-gold/10 text-nofx-gold'
                            : 'border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper text-nofx-text-muted hover:text-nofx-text'
                        }`}
                      >
                        {text(language, option.zh, option.en)}
                        {count > 0 ? (
                          <span className="ml-2 opacity-70">{count}</span>
                        ) : null}
                      </button>
                    )
                  })}
                </div>

                {symbolsError ? (
                  <div className="mb-4 rounded-lg border border-nofx-gold/20 bg-nofx-gold/10 px-3 py-2 text-xs text-nofx-gold">
                    {symbolsError}
                  </div>
                ) : null}

                <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
                  {visibleSymbols.map((item) => {
                    const symbol = normalizeSymbol(item.symbol)
                    const selected = selectedSet.has(symbol)
                    return (
                      <button
                        key={`${item.exchange}-${symbol}`}
                        type="button"
                        onClick={() => toggleSymbol(symbol)}
                        className={`rounded-lg border p-3 text-left transition ${
                          selected
                            ? 'border-nofx-gold bg-nofx-gold/10'
                            : 'border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper hover:border-[rgba(25,36,52,0.24)]'
                        }`}
                      >
                        <div className="flex items-center justify-between gap-2">
                          <span className="font-mono text-sm font-semibold text-nofx-text">
                            {symbol}
                          </span>
                          <span className="text-xs text-nofx-text-muted">
                            {formatChange(item.change_24h_pct)}
                          </span>
                        </div>
                        <div className="mt-2 flex items-center justify-between gap-2 text-[11px] text-nofx-text-muted">
                          <span>{categoryLabel(item.category, language)}</span>
                          <span>
                            {item.mark_price
                              ? `$${item.mark_price.toFixed(2)}`
                              : text(language, '就绪', 'ready')}
                          </span>
                        </div>
                      </button>
                    )
                  })}
                </div>

                {visibleSymbols.length === 0 && !symbolsLoading ? (
                  <div className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper px-3 py-3 text-sm text-nofx-text-muted">
                    {symbolQuery.trim()
                      ? text(
                          language,
                          '没有匹配的标的。',
                          'No markets match your search.'
                        )
                      : text(language, '暂无可用市场。', 'No markets available.')}
                  </div>
                ) : null}
                  </>
                ) : null}

                <div className="mt-4 border-t border-[rgba(25,36,52,0.14)] pt-4">
                  <div className="mb-1 text-sm font-semibold text-nofx-text">
                    {text(language, '排除标的', 'Excluded symbols')}
                  </div>
                  <div className="mb-2 text-xs text-nofx-text-muted">
                    {text(
                      language,
                      '这些标的会从任何选币来源中剔除。逗号分隔，输入后失焦生效。',
                      'These symbols are filtered out of every coin source. Comma-separated; applies on blur.'
                    )}
                  </div>
                  <ExcludedCoinsInput
                    key={selectedStrategy.id}
                    value={coinSource.excluded_coins}
                    placeholder={text(
                      language,
                      '如 DOGEUSDT, XRPUSDT',
                      'e.g. DOGEUSDT, XRPUSDT'
                    )}
                    onCommit={(coins) =>
                      patchCoinSource({ excluded_coins: coins })
                    }
                  />
                </div>
              </section>

              <details className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper p-4">
                <summary className="cursor-pointer text-sm font-semibold text-nofx-text">
                  {text(language, '高级设置', 'Advanced settings')}
                </summary>
                <div className="mt-4 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
                  <div className="mb-3 text-sm font-semibold text-nofx-text">
                    {text(language, '交易风格', 'Trading style')}
                  </div>
                  <p className="mb-3 text-xs text-nofx-text-muted">
                    {text(
                      language,
                      '应用风格会替换策略提示词、主板条数、周期与风控参数；你在上方编辑的结构化提示词分段会保留、不受影响。',
                      'Applying a style replaces the strategy prompt, board size, timeframe and risk parameters. Your structured prompt sections above are preserved and unaffected.'
                    )}
                  </p>
                  <div className="flex flex-wrap gap-2">
                    {profileOptions.map((profile) => {
                      const isActive = activeProfile === profile.value
                      return (
                        <button
                          key={profile.value}
                          type="button"
                          onClick={() => applyProfile(profile)}
                          className={`min-w-44 flex-1 rounded-lg border px-3 py-2 text-left transition ${
                            isActive
                              ? 'border-nofx-gold bg-nofx-gold/10'
                              : 'border-[rgba(25,36,52,0.14)] hover:border-[rgba(25,36,52,0.28)]'
                          }`}
                        >
                          <span
                            className={`block text-sm font-medium ${
                              isActive ? 'text-nofx-gold' : 'text-nofx-text'
                            }`}
                          >
                            {text(language, profile.zh, profile.en)}
                          </span>
                          <span className="mt-0.5 block text-xs text-nofx-text-muted">
                            {text(language, profile.zhNote, profile.enNote)}
                          </span>
                          <span className="mt-1 block text-[11px] leading-snug text-nofx-text-muted/80">
                            {text(
                              language,
                              `持仓 ≤${profile.maxPositions} · 杠杆 ${profile.leverage}x · 置信度 ≥${profile.confidence} · 条数 ${profile.topN} · ${profile.timeframe} × ${profile.bars} 根`,
                              `Positions ≤${profile.maxPositions} · Leverage ${profile.leverage}x · Confidence ≥${profile.confidence} · Board ${profile.topN} · ${profile.timeframe} × ${profile.bars} bars`
                            )}
                          </span>
                        </button>
                      )
                    })}
                  </div>
                  {activeProfile === null && (
                    <p className="mt-2 text-xs text-nofx-text-muted">
                      {text(
                        language,
                        '当前参数不完全匹配任何预设（自定义）。点任一风格即按该预设覆盖上方参数。',
                        'Current parameters do not fully match any preset (custom). Pick a style to overwrite the parameters above with that preset.'
                      )}
                    </p>
                  )}
                </div>
                <div className="mt-4 grid gap-4 lg:grid-cols-2">
                  <div className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
                    <div className="mb-4 flex items-center gap-2 text-sm font-semibold text-nofx-text">
                      <Sparkles className="h-4 w-4 text-nofx-gold" />
                      {text(language, '原始 K 线', 'Raw candles')}
                    </div>
                    <div className="space-y-4">
                      <div>
                        <div className="mb-2 text-xs text-nofx-text-muted">
                          {text(language, '主周期', 'Primary timeframe')}
                        </div>
                        <div className="flex flex-wrap gap-2">
                          {timeframeOptions.map((timeframe) => (
                            <button
                              key={timeframe}
                              type="button"
                              onClick={() => setPrimaryTimeframe(timeframe)}
                              className={`rounded-lg border px-3 py-2 text-sm ${
                                indicators.klines.primary_timeframe ===
                                timeframe
                                  ? 'border-nofx-gold bg-nofx-gold/10 text-nofx-gold'
                                  : 'border-[rgba(25,36,52,0.14)] text-nofx-text-muted hover:text-nofx-text'
                              }`}
                            >
                              {timeframe}
                            </button>
                          ))}
                        </div>
                      </div>
                      <div>
                        <div className="mb-2 text-xs text-nofx-text-muted">
                          {text(
                            language,
                            `附加周期（多选，最多共 ${MAX_TIMEFRAMES} 个）`,
                            `Additional timeframes (multi-select, up to ${MAX_TIMEFRAMES} total)`
                          )}
                          <span className="ml-2">
                            {text(
                              language,
                              `已选 ${storedTimeframes.length}/${MAX_TIMEFRAMES}`,
                              `${storedTimeframes.length}/${MAX_TIMEFRAMES} selected`
                            )}
                          </span>
                        </div>
                        <div className="flex flex-wrap gap-2">
                          {timeframeOptions.map((timeframe) => {
                            const isPrimary =
                              indicators.klines.primary_timeframe === timeframe
                            const selected =
                              storedTimeframes.includes(timeframe)
                            const capped =
                              !selected &&
                              storedTimeframes.length >= MAX_TIMEFRAMES
                            return (
                              <button
                                key={timeframe}
                                type="button"
                                disabled={isPrimary || capped}
                                onClick={() => toggleTimeframe(timeframe)}
                                title={
                                  isPrimary
                                    ? text(
                                        language,
                                        '主周期始终包含在内',
                                        'The primary timeframe is always included'
                                      )
                                    : capped
                                      ? text(
                                          language,
                                          `最多选择 ${MAX_TIMEFRAMES} 个周期`,
                                          `At most ${MAX_TIMEFRAMES} timeframes`
                                        )
                                      : undefined
                                }
                                className={`rounded-lg border px-3 py-2 text-sm ${
                                  selected
                                    ? 'border-nofx-gold bg-nofx-gold/10 text-nofx-gold'
                                    : 'border-[rgba(25,36,52,0.14)] text-nofx-text-muted hover:text-nofx-text'
                                } ${isPrimary || capped ? 'cursor-not-allowed opacity-60' : ''}`}
                              >
                                {timeframe}
                                {isPrimary ? (
                                  <span className="ml-1 text-[10px] opacity-70">
                                    {text(language, '主', 'main')}
                                  </span>
                                ) : null}
                              </button>
                            )
                          })}
                        </div>
                        <div className="mt-2 text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '引擎会把每个所选周期的 K 线表与指标序列并排写入决策提示，供 AI 多周期对照判断。',
                            'The engine writes each selected timeframe\u2019s candle table and indicator series side by side into the decision prompt for multi-timeframe analysis.'
                          )}
                        </div>
                      </div>
                      <div>
                        <div className="mb-2 text-xs text-nofx-text-muted">
                          {text(language, 'K 线数量', 'Bars')}
                        </div>
                        <div className="flex flex-wrap items-center gap-2">
                          {barCountOptions.map((count) => (
                            <button
                              key={count}
                              type="button"
                              onClick={() => setBarCount(count)}
                              className={`rounded-lg border px-3 py-2 text-sm ${
                                indicators.klines.primary_count === count
                                  ? 'border-nofx-gold bg-nofx-gold/10 text-nofx-gold'
                                  : 'border-[rgba(25,36,52,0.14)] text-nofx-text-muted hover:text-nofx-text'
                              }`}
                            >
                              {count}
                            </button>
                          ))}
                          <input
                            type="number"
                            min={10}
                            max={50}
                            step={1}
                            value={indicators.klines.primary_count}
                            onChange={(event) => {
                              const value = Number(event.target.value)
                              if (Number.isFinite(value)) setBarCount(value)
                            }}
                            onBlur={(event) => {
                              const value = Number(event.target.value)
                              if (Number.isFinite(value)) {
                                setBarCount(
                                  Math.min(50, Math.max(10, Math.round(value)))
                                )
                              }
                            }}
                            aria-label={text(
                              language,
                              '自定义 K 线数量（10–50）',
                              'Custom bar count (10–50)'
                            )}
                            className="w-20 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                          />
                        </div>
                        <div className="mt-2 text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '默认全局 K 线根数（10–50）。下方可按单个周期独立覆盖，建议小周期多留、大周期精简以节省 token。',
                            'Default bar count (10–50). Override individual timeframes below (keep fewer bars on higher timeframes to save tokens).'
                          )}
                        </div>
                        {storedTimeframes.length > 0 ? (
                          <div className="mt-4 border-t border-[rgba(25,36,52,0.10)] pt-3">
                            <div className="mb-2 flex items-center justify-between gap-2">
                              <span className="text-xs text-nofx-text-muted">
                                {text(
                                  language,
                                  '分周期 K 线根数（1–50，留空则跟随默认值）',
                                  'Per-timeframe bars (1–50, blank uses default)'
                                )}
                              </span>
                              {indicators.klines.timeframe_counts &&
                              Object.keys(indicators.klines.timeframe_counts)
                                .length > 0 ? (
                                <button
                                  type="button"
                                  onClick={() =>
                                    patchKlines({ timeframe_counts: undefined })
                                  }
                                  className="text-xs text-nofx-gold hover:underline"
                                >
                                  {text(language, '全部恢复默认', 'Reset all')}
                                </button>
                              ) : null}
                            </div>
                            <div className="flex flex-wrap items-center gap-2">
                              {storedTimeframes.map((tf) => {
                                const override =
                                  indicators.klines.timeframe_counts?.[tf]
                                return (
                                  <label
                                    key={tf}
                                    className="flex items-center gap-1.5 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-2.5 py-1.5 text-xs text-nofx-text"
                                  >
                                    <span className="font-mono font-semibold text-nofx-gold">
                                      {tf}
                                    </span>
                                    <input
                                      type="number"
                                      min={1}
                                      max={50}
                                      step={1}
                                      placeholder={String(
                                        indicators.klines.primary_count
                                      )}
                                      value={override ?? ''}
                                      onChange={(event) => {
                                        const raw = event.target.value.trim()
                                        if (raw === '') {
                                          setTimeframeBarCount(tf, null)
                                          return
                                        }
                                        const value = Number(raw)
                                        if (Number.isFinite(value)) {
                                          setTimeframeBarCount(tf, value)
                                        }
                                      }}
                                      aria-label={text(
                                        language,
                                        `${tf} 周期 K 线根数`,
                                        `${tf} timeframe bar count`
                                      )}
                                      className="w-14 bg-transparent text-right font-mono text-sm text-nofx-text focus:outline-none"
                                    />
                                  </label>
                                )
                              })}
                            </div>
                          </div>
                        ) : null}
                      </div>
                    </div>
                  </div>

                  <div className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
                    <div className="mb-4 flex items-center gap-2 text-sm font-semibold text-nofx-text">
                      <Sparkles className="h-4 w-4 text-nofx-gold" />
                      {text(language, '决策上下文', 'Decision context')}
                    </div>
                    <label className="flex cursor-pointer items-start gap-2 text-sm text-nofx-text">
                      <input
                        type="checkbox"
                        className="mt-0.5"
                        checked={!!indicators.enable_cost_map}
                        onChange={(e) =>
                          patchIndicators({ enable_cost_map: e.target.checked })
                        }
                      />
                      <span>
                        {text(
                          language,
                          '成本/爆仓结构摘要（模型估算）',
                          'Cost/liquidation structure digest (model estimate)'
                        )}
                        <span className="mt-1 block text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '把本地成本图摘要（最密集成本、套牢压力、爆仓燃料）附加到每个候选与持仓币种的 AI 决策提示中。仅为估算 — 从不拦截执行。默认关闭。',
                            'Appends the local cost-map summary (densest cost, trapped pressure, liquidation fuel) to the AI decision prompt for each candidate and position coin. Estimates only — never gates execution. Default off.'
                          )}
                        </span>
                      </span>
                    </label>
                  </div>


                  <div className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
                    <div className="mb-2 flex items-center gap-2 text-sm font-semibold text-nofx-text">
                      <Sparkles className="h-4 w-4 text-nofx-gold" />
                      {text(language, '技术指标', 'Technical indicators')}
                    </div>
                    <div className="mb-2 text-xs text-nofx-text-muted">
                      {text(
                        language,
                        '开启的指标会按每个所选周期计算序列并写入决策提示；关闭则不喂给 AI。',
                        'Enabled indicators are computed per selected timeframe and written into the decision prompt; disabled ones are not fed to the AI.'
                      )}
                    </div>
                    <div className="divide-y divide-[rgba(25,36,52,0.08)]">
                      <div className="flex flex-wrap items-center justify-between gap-2 py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_ema}
                            onChange={(e) =>
                              patchIndicators({
                                enable_ema: e.target.checked,
                              })
                            }
                          />
                          EMA
                        </label>
                        {indicators.enable_ema ? (
                          <span className="flex items-center gap-2 text-xs text-nofx-text-muted">
                            {text(language, '周期', 'Periods')}
                            <PeriodsInput
                              value={indicators.ema_periods}
                              placeholder="20, 50"
                              onCommit={(periods) =>
                                patchIndicators({ ema_periods: periods })
                              }
                            />
                          </span>
                        ) : null}
                      </div>
                      <div className="flex flex-wrap items-center justify-between gap-2 py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_macd}
                            onChange={(e) =>
                              patchIndicators({
                                enable_macd: e.target.checked,
                              })
                            }
                          />
                          MACD
                        </label>
                      </div>
                      <div className="flex flex-wrap items-center justify-between gap-2 py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_rsi}
                            onChange={(e) =>
                              patchIndicators({
                                enable_rsi: e.target.checked,
                              })
                            }
                          />
                          RSI
                        </label>
                        {indicators.enable_rsi ? (
                          <span className="flex items-center gap-2 text-xs text-nofx-text-muted">
                            {text(language, '周期', 'Periods')}
                            <PeriodsInput
                              value={indicators.rsi_periods}
                              placeholder="7, 14"
                              onCommit={(periods) =>
                                patchIndicators({ rsi_periods: periods })
                              }
                            />
                          </span>
                        ) : null}
                      </div>
                      <div className="flex flex-wrap items-center justify-between gap-2 py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_atr}
                            onChange={(e) =>
                              patchIndicators({
                                enable_atr: e.target.checked,
                              })
                            }
                          />
                          ATR
                        </label>
                        {indicators.enable_atr ? (
                          <span className="flex items-center gap-2 text-xs text-nofx-text-muted">
                            {text(language, '周期', 'Periods')}
                            <PeriodsInput
                              value={indicators.atr_periods}
                              placeholder="14"
                              onCommit={(periods) =>
                                patchIndicators({ atr_periods: periods })
                              }
                            />
                          </span>
                        ) : null}
                      </div>
                      <div className="flex flex-wrap items-center justify-between gap-2 py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_boll}
                            onChange={(e) =>
                              patchIndicators({
                                enable_boll: e.target.checked,
                              })
                            }
                          />
                          BOLL
                        </label>
                        {indicators.enable_boll ? (
                          <span className="flex items-center gap-2 text-xs text-nofx-text-muted">
                            {text(language, '周期', 'Periods')}
                            <PeriodsInput
                              value={indicators.boll_periods}
                              placeholder="20"
                              onCommit={(periods) =>
                                patchIndicators({ boll_periods: periods })
                              }
                            />
                          </span>
                        ) : null}
                      </div>
                      <div className="flex flex-wrap items-center justify-between gap-2 py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_volume}
                            onChange={(e) =>
                              patchIndicators({
                                enable_volume: e.target.checked,
                              })
                            }
                          />
                          {text(language, '成交量', 'Volume')}
                        </label>
                      </div>
                      <div className="flex flex-wrap items-center justify-between gap-2 py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_oi}
                            onChange={(e) =>
                              patchIndicators({ enable_oi: e.target.checked })
                            }
                          />
                          {text(language, '持仓量（OI）', 'Open interest (OI)')}
                        </label>
                      </div>
                      <div className="flex flex-wrap items-center justify-between gap-2 py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_funding_rate}
                            onChange={(e) =>
                              patchIndicators({
                                enable_funding_rate: e.target.checked,
                              })
                            }
                          />
                          {text(language, '资金费率', 'Funding rate')}
                        </label>
                      </div>
                    </div>
                  </div>

                  <div className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
                    <div className="mb-2 flex items-center gap-2 text-sm font-semibold text-nofx-text">
                      <Sparkles className="h-4 w-4 text-nofx-gold" />
                      {text(language, '量化与市场排行', 'Quant & market rankings')}
                    </div>
                    <div className="mb-2 text-xs text-nofx-text-muted">
                      {text(
                        language,
                        '量化数据来自币安本地快照（OI 变化等）；排行榜为全市场截面数据，开启后整段写入决策提示。',
                        'Quant data comes from the local Binance snapshot (OI changes and more); rankings are market-wide cross-sections appended to the decision prompt when enabled.'
                      )}
                    </div>
                    <div className="divide-y divide-[rgba(25,36,52,0.08)]">
                      <div className="py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_quant_data}
                            onChange={(e) =>
                              patchIndicators({
                                enable_quant_data: e.target.checked,
                              })
                            }
                          />
                          {text(language, '量化数据（总开关）', 'Quant data (master switch)')}
                        </label>
                        <div className="mt-1 pl-6 text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '关闭时下面的单币量化项都不会抓取。',
                            'When off, none of the per-coin quant items below are fetched.'
                          )}
                        </div>
                      </div>
                      <div className="flex flex-wrap items-center justify-between gap-2 py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_quant_oi}
                            onChange={(e) =>
                              patchIndicators({
                                enable_quant_oi: e.target.checked,
                              })
                            }
                          />
                          {text(language, '单币 OI 变化', 'Per-coin OI change')}
                        </label>
                      </div>
                      <div className="py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_quant_netflow}
                            onChange={(e) =>
                              patchIndicators({
                                enable_quant_netflow: e.target.checked,
                              })
                            }
                          />
                          {text(language, '单币净流', 'Per-coin net flow')}
                          <span className="rounded-sm bg-nofx-gold/15 px-1.5 py-0.5 text-[11px] font-medium text-nofx-gold">
                            {text(language, '暂无数据', 'No data source')}
                          </span>
                        </label>
                        <div className="mt-1 pl-6 text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '币安不公布机构/个人资金流拆分，本地数据源无法提供此数据；开启也不会在提示中产生内容。',
                            'Binance does not publish institution/retail flow splits, so the local data source cannot provide this; enabling it adds nothing to the prompt.'
                          )}
                        </div>
                      </div>
                      <div className="flex flex-wrap items-center justify-between gap-2 py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_oi_ranking}
                            onChange={(e) =>
                              patchIndicators({
                                enable_oi_ranking: e.target.checked,
                              })
                            }
                          />
                          {text(language, 'OI 增减幅榜', 'OI change ranking')}
                        </label>
                        {indicators.enable_oi_ranking ? (
                          <span className="flex flex-wrap items-center gap-2 text-xs text-nofx-text-muted">
                            <select
                              value={indicators.oi_ranking_duration || '1h'}
                              onChange={(e) =>
                                patchIndicators({
                                  oi_ranking_duration: e.target.value,
                                })
                              }
                              className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-2 py-1.5 text-xs text-nofx-text"
                            >
                              {['1h', '4h', '24h'].map((d) => (
                                <option key={d} value={d}>
                                  {d}
                                </option>
                              ))}
                            </select>
                            <select
                              value={indicators.oi_ranking_limit || 10}
                              onChange={(e) =>
                                patchIndicators({
                                  oi_ranking_limit: Number(e.target.value),
                                })
                              }
                              className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-2 py-1.5 text-xs text-nofx-text"
                            >
                              {withCurrentValue(
                                [5, 10, 20],
                                indicators.oi_ranking_limit
                              ).map((n) => (
                                <option key={n} value={n}>
                                  Top {n}
                                </option>
                              ))}
                            </select>
                          </span>
                        ) : null}
                      </div>
                      <div className="py-2">
                        <div className="flex flex-wrap items-center justify-between gap-2">
                          <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                            <input
                              type="checkbox"
                              checked={!!indicators.enable_netflow_ranking}
                              onChange={(e) =>
                                patchIndicators({
                                  enable_netflow_ranking: e.target.checked,
                                })
                              }
                            />
                            {text(language, '全市场净流榜', 'Market net-flow ranking')}
                            <span className="rounded-sm bg-nofx-gold/15 px-1.5 py-0.5 text-[11px] font-medium text-nofx-gold">
                              {text(language, '暂无数据', 'No data source')}
                            </span>
                          </label>
                          {indicators.enable_netflow_ranking ? (
                            <span className="flex flex-wrap items-center gap-2 text-xs text-nofx-text-muted">
                              <select
                                value={indicators.netflow_ranking_duration || '1h'}
                                onChange={(e) =>
                                  patchIndicators({
                                    netflow_ranking_duration: e.target.value,
                                  })
                                }
                                className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-2 py-1.5 text-xs text-nofx-text"
                              >
                                {['1h', '4h', '24h'].map((d) => (
                                  <option key={d} value={d}>
                                    {d}
                                  </option>
                                ))}
                              </select>
                              <select
                                value={indicators.netflow_ranking_limit || 10}
                                onChange={(e) =>
                                  patchIndicators({
                                    netflow_ranking_limit: Number(e.target.value),
                                  })
                                }
                                className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-2 py-1.5 text-xs text-nofx-text"
                              >
                                {withCurrentValue(
                                  [5, 10, 20],
                                  indicators.netflow_ranking_limit
                                ).map((n) => (
                                  <option key={n} value={n}>
                                    Top {n}
                                  </option>
                                ))}
                              </select>
                            </span>
                          ) : null}
                        </div>
                        <div className="mt-1 pl-6 text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '与单币净流同一数据源限制：本地数据源返回不可用，开启后提示中不会出现该榜单。',
                            'Same data-source limit as per-coin net flow: the local source reports it unavailable, so the ranking never appears in the prompt.'
                          )}
                        </div>
                      </div>
                      <div className="flex flex-wrap items-center justify-between gap-2 py-2">
                        <label className="flex cursor-pointer items-center gap-2 text-sm text-nofx-text">
                          <input
                            type="checkbox"
                            checked={!!indicators.enable_price_ranking}
                            onChange={(e) =>
                              patchIndicators({
                                enable_price_ranking: e.target.checked,
                              })
                            }
                          />
                          {text(language, '涨跌幅榜', 'Price change ranking')}
                        </label>
                        {indicators.enable_price_ranking ? (
                          <span className="flex flex-wrap items-center gap-2 text-xs text-nofx-text-muted">
                            <select
                              value={indicators.price_ranking_duration || '1h,4h,24h'}
                              onChange={(e) =>
                                patchIndicators({
                                  price_ranking_duration: e.target.value,
                                })
                              }
                              className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-2 py-1.5 text-xs text-nofx-text"
                            >
                              {['1h', '4h', '24h', '1h,4h,24h'].map((d) => (
                                <option key={d} value={d}>
                                  {d}
                                </option>
                              ))}
                            </select>
                            <select
                              value={indicators.price_ranking_limit || 10}
                              onChange={(e) =>
                                patchIndicators({
                                  price_ranking_limit: Number(e.target.value),
                                })
                              }
                              className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-2 py-1.5 text-xs text-nofx-text"
                            >
                              {withCurrentValue(
                                [5, 10, 20],
                                indicators.price_ranking_limit
                              ).map((n) => (
                                <option key={n} value={n}>
                                  Top {n}
                                </option>
                              ))}
                            </select>
                          </span>
                        ) : null}
                      </div>
                    </div>
                  </div>

                  <div className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
                    <div className="mb-4 flex items-center gap-2 text-sm font-semibold text-nofx-text">
                      <Shield className="h-4 w-4 text-nofx-success" />
                      {text(
                        language,
                        '交易参数',
                        'Trading parameters'
                      )}
                    </div>
                    <div className="grid gap-4 sm:grid-cols-3">
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {text(language, '最大持仓数', 'Max positions')}
                        </span>
                        <select
                          value={risk.max_positions}
                          onChange={(event) =>
                            patchRisk({
                              max_positions: Number(event.target.value),
                            })
                          }
                          className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                        >
                          {[1, 2, 3, 4, 5, 6, 7, 8].map((value) => (
                            <option key={value} value={value}>
                              {value}
                            </option>
                          ))}
                        </select>
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            'BTC/ETH 最大杠杆（1–125x）',
                            'BTC/ETH max leverage (1–125x)'
                          )}
                        </span>
                        <input
                          type="number"
                          min={1}
                          max={125}
                          step={1}
                          value={risk.btc_eth_max_leverage}
                          onChange={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({ btc_eth_max_leverage: value })
                            }
                          }}
                          onBlur={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({
                                btc_eth_max_leverage: Math.min(
                                  125,
                                  Math.max(1, Math.round(value))
                                ),
                              })
                            }
                          }}
                          className={`w-full rounded-lg border bg-nofx-bg px-3 py-2 text-sm text-nofx-text ${warnBorderClass('risk_control.btc_eth_max_leverage')}`}
                        />
                        {renderFieldWarnings('risk_control.btc_eth_max_leverage')}
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '山寨币最大杠杆（1–125x）',
                            'Altcoin max leverage (1–125x)'
                          )}
                        </span>
                        <input
                          type="number"
                          min={1}
                          max={125}
                          step={1}
                          value={risk.altcoin_max_leverage}
                          onChange={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({ altcoin_max_leverage: value })
                            }
                          }}
                          onBlur={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({
                                altcoin_max_leverage: Math.min(
                                  125,
                                  Math.max(1, Math.round(value))
                                ),
                              })
                            }
                          }}
                          className={`w-full rounded-lg border bg-nofx-bg px-3 py-2 text-sm text-nofx-text ${warnBorderClass('risk_control.altcoin_max_leverage')}`}
                        />
                        {renderFieldWarnings('risk_control.altcoin_max_leverage')}
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '保证金使用上限（占权益 %）',
                            'Max margin usage (% of equity)'
                          )}
                        </span>
                        <input
                          type="number"
                          min={10}
                          max={100}
                          step={1}
                          value={Math.round(risk.max_margin_usage * 100)}
                          onChange={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({ max_margin_usage: value / 100 })
                            }
                          }}
                          onBlur={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({
                                max_margin_usage:
                                  Math.min(100, Math.max(10, Math.round(value))) /
                                  100,
                              })
                            }
                          }}
                          className={`w-full rounded-lg border bg-nofx-bg px-3 py-2 text-sm text-nofx-text ${warnBorderClass('risk_control.max_margin_usage')}`}
                        />
                        {renderFieldWarnings('risk_control.max_margin_usage')}
                        <span className="block text-[11px] leading-snug text-nofx-text-muted">
                          {text(
                            language,
                            '全部持仓占用的保证金不超过账户权益的这个比例（10–100%），会写入 AI 决策约束。',
                            'Total position margin must stay within this share of equity (10–100%); it is written into the AI decision constraints.'
                          )}
                        </span>
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '最小盈亏比（0 = 不启用）',
                            'Min risk/reward ratio (0 = off)'
                          )}
                        </span>
                        <input
                          type="number"
                          min={0}
                          max={10}
                          step={0.1}
                          value={risk.min_risk_reward_ratio}
                          onChange={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({ min_risk_reward_ratio: value })
                            }
                          }}
                          onBlur={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({
                                min_risk_reward_ratio: Math.min(
                                  10,
                                  Math.max(0, value)
                                ),
                              })
                            }
                          }}
                          className={`w-full rounded-lg border bg-nofx-bg px-3 py-2 text-sm text-nofx-text ${warnBorderClass('risk_control.min_risk_reward_ratio')}`}
                        />
                        {renderFieldWarnings('risk_control.min_risk_reward_ratio')}
                        <span className="block text-[11px] leading-snug text-nofx-text-muted">
                          {text(
                            language,
                            '止盈空间 ÷ 止损空间 低于此值的开仓会被内核直接拒绝。',
                            'Opens whose take-profit / stop-loss ratio falls below this are rejected by the kernel.'
                          )}
                        </span>
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '最小单笔仓位（USDT）',
                            'Min position size (USDT)'
                          )}
                        </span>
                        <input
                          type="number"
                          min={10}
                          max={1000}
                          step={1}
                          value={risk.min_position_size}
                          onChange={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({ min_position_size: value })
                            }
                          }}
                          onBlur={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({
                                min_position_size: Math.min(
                                  1000,
                                  Math.max(10, value)
                                ),
                              })
                            }
                          }}
                          className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                        />
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            'BTC/ETH 单仓价值上限（×权益）',
                            'BTC/ETH max position value (× equity)'
                          )}
                        </span>
                        <input
                          type="number"
                          min={0.5}
                          max={5}
                          step={0.1}
                          value={risk.btc_eth_max_position_value_ratio}
                          onChange={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({
                                btc_eth_max_position_value_ratio: value,
                              })
                            }
                          }}
                          onBlur={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({
                                btc_eth_max_position_value_ratio: Math.min(
                                  5,
                                  Math.max(0.5, value)
                                ),
                              })
                            }
                          }}
                          className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                        />
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '山寨币单仓价值上限（×权益）',
                            'Altcoin max position value (× equity)'
                          )}
                        </span>
                        <input
                          type="number"
                          min={0.5}
                          max={5}
                          step={0.1}
                          value={risk.altcoin_max_position_value_ratio}
                          onChange={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({
                                altcoin_max_position_value_ratio: value,
                              })
                            }
                          }}
                          onBlur={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({
                                altcoin_max_position_value_ratio: Math.min(
                                  5,
                                  Math.max(0.5, value)
                                ),
                              })
                            }
                          }}
                          className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                        />
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '入场置信度（50–100）',
                            'Entry confidence (50–100)'
                          )}
                        </span>
                        <input
                          type="number"
                          min={50}
                          max={100}
                          step={1}
                          value={risk.min_confidence}
                          onChange={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({ min_confidence: value })
                            }
                          }}
                          onBlur={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({
                                min_confidence: Math.min(
                                  100,
                                  Math.max(50, Math.round(value))
                                ),
                              })
                            }
                          }}
                          className={`w-full rounded-lg border bg-nofx-bg px-3 py-2 text-sm text-nofx-text ${warnBorderClass('risk_control.min_confidence')}`}
                        />
                        {renderFieldWarnings('risk_control.min_confidence')}
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '单笔风险预算 %（0=关）',
                            'Risk budget % per trade (0=off)'
                          )}
                        </span>
                        <input
                          type="number"
                          min={0}
                          max={10}
                          step={0.1}
                          value={risk.max_risk_per_trade_pct ?? 0}
                          onChange={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({ max_risk_per_trade_pct: value })
                            }
                          }}
                          onBlur={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({
                                max_risk_per_trade_pct: Math.min(
                                  10,
                                  Math.max(0, value)
                                ),
                              })
                            }
                          }}
                          className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                        />
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '最小止损距离 ×ATR（0=关）',
                            'Min stop distance ×ATR (0=off)'
                          )}
                        </span>
                        <input
                          type="number"
                          min={0}
                          max={5}
                          step={0.1}
                          value={risk.min_stop_atr_multiple ?? 0}
                          onChange={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({ min_stop_atr_multiple: value })
                            }
                          }}
                          onBlur={(event) => {
                            const value = Number(event.target.value)
                            if (Number.isFinite(value)) {
                              patchRisk({
                                min_stop_atr_multiple: Math.min(
                                  5,
                                  Math.max(0, value)
                                ),
                              })
                            }
                          }}
                          className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                        />
                      </label>
                      <label className="flex items-center gap-2">
                        <input
                          type="checkbox"
                          checked={risk.require_structural_stop ?? false}
                          onChange={(event) => {
                            patchRisk({
                              require_structural_stop: event.target.checked,
                            })
                          }}
                        />
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '结构止损（止损须越过摆动点）',
                            'Structural stop (beyond swing point)'
                          )}
                        </span>
                      </label>
                      <label className="flex items-center gap-2">
                        <input
                          type="checkbox"
                          checked={risk.guard_pricing_mode ?? false}
                          onChange={(event) => {
                            patchRisk({
                              guard_pricing_mode: event.target.checked,
                            })
                          }}
                        />
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '计价模式（结构/RR 不达标时按结构风险距离压仓位，不拒单）',
                            'Pricing mode (size by structural risk distance instead of rejecting)'
                          )}
                        </span>
                      </label>
                      <label className="flex items-center gap-2">
                        <input
                          type="checkbox"
                          checked={risk.p43_hard_gates ?? false}
                          onChange={(event) => {
                            patchRisk({
                              p43_hard_gates: event.target.checked,
                            })
                          }}
                        />
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            'P43 硬门（H1-H8 入场规则由内核强制校验，多头开仓）',
                            'P43 hard gates (kernel enforces the H1-H8 entry rules, long opens)'
                          )}
                        </span>
                      </label>
                    </div>
                    <div className="mt-4 space-y-3">
                      <span className="text-xs font-medium text-nofx-text-muted">
                        {text(
                          language,
                          'P44 利润保护器（R 口径：到触发 R 平一部分仓位并把止损移到保本，之后移动止损跟随峰值）',
                          'P44 profit protector (R-based: bank a partial and move the stop to breakeven at the trigger, then trail the peak)'
                        )}
                      </span>
                      <label className="space-y-2 block">
                        <span className="text-xs text-nofx-text-muted">
                          {text(language, '模式', 'Mode')}
                        </span>
                        <select
                          value={risk.protector_mode ?? ''}
                          onChange={(event) => {
                            const mode = event.target.value
                            // Audit F-10: switching the protector on
                            // with all five numeric fields still 0
                            // would silently mean breakeven-only
                            // (partial_ratio 0 is a real choice, not
                            // "default"). Pre-fill the shipped
                            // defaults so the panel does what its
                            // heading says; the user can edit after.
                            if (
                              mode !== '' &&
                              !risk.protector_trigger_r &&
                              !risk.protector_partial_ratio &&
                              !risk.protector_be_buffer_r &&
                              !risk.protector_trail_start_r &&
                              !risk.protector_trail_offset_r
                            ) {
                              patchRisk({
                                protector_mode: mode,
                                protector_trigger_r: 1.0,
                                protector_partial_ratio: 0.5,
                                protector_be_buffer_r: 0.05,
                                protector_trail_start_r: 1.2,
                                protector_trail_offset_r: 0.5,
                              })
                            } else {
                              patchRisk({ protector_mode: mode })
                            }
                          }}
                          className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                        >
                          <option value="">
                            {text(language, '关闭', 'Off')}
                          </option>
                          <option value="shadow">
                            {text(language, '影子（只记录不执行）', 'Shadow (log only)')}
                          </option>
                          <option value="live">
                            {text(language, '实盘执行', 'Live')}
                          </option>
                        </select>
                      </label>
                      <div className="grid grid-cols-2 gap-3">
                        <label className="space-y-2">
                          <span className="text-xs text-nofx-text-muted">
                            {text(language, '触发 R（0=默认 1.0）', 'Trigger R (0 = default 1.0)')}
                          </span>
                          <input
                            type="number"
                            min={0}
                            max={3}
                            step={0.1}
                            value={risk.protector_trigger_r ?? 0}
                            onChange={(event) => {
                              const value = Number(event.target.value)
                              if (Number.isFinite(value)) {
                                patchRisk({ protector_trigger_r: value })
                              }
                            }}
                            className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                          />
                        </label>
                        <label className="space-y-2">
                          <span className="text-xs text-nofx-text-muted">
                            {text(language, '触发时平仓比例（0=只移保本）', 'Partial ratio at trigger (0 = breakeven only)')}
                          </span>
                          <input
                            type="number"
                            min={0}
                            max={0.9}
                            step={0.05}
                            value={risk.protector_partial_ratio ?? 0}
                            onChange={(event) => {
                              const value = Number(event.target.value)
                              if (Number.isFinite(value)) {
                                patchRisk({ protector_partial_ratio: value })
                              }
                            }}
                            className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                          />
                        </label>
                        <label className="space-y-2">
                          <span className="text-xs text-nofx-text-muted">
                            {text(language, '保本偏移 R（0=默认 0.05）', 'Breakeven offset R (0 = default 0.05)')}
                          </span>
                          <input
                            type="number"
                            min={0}
                            max={0.5}
                            step={0.01}
                            value={risk.protector_be_buffer_r ?? 0}
                            onChange={(event) => {
                              const value = Number(event.target.value)
                              if (Number.isFinite(value)) {
                                patchRisk({ protector_be_buffer_r: value })
                              }
                            }}
                            className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                          />
                        </label>
                        <label className="space-y-2">
                          <span className="text-xs text-nofx-text-muted">
                            {text(language, '移动止损起始 R（0=默认 1.2）', 'Trail start R (0 = default 1.2)')}
                          </span>
                          <input
                            type="number"
                            min={0}
                            max={5}
                            step={0.1}
                            value={risk.protector_trail_start_r ?? 0}
                            onChange={(event) => {
                              const value = Number(event.target.value)
                              if (Number.isFinite(value)) {
                                patchRisk({ protector_trail_start_r: value })
                              }
                            }}
                            className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                          />
                        </label>
                        <label className="space-y-2">
                          <span className="text-xs text-nofx-text-muted">
                            {text(language, '移动止损回撤 R（0=默认 0.5）', 'Trail offset R (0 = default 0.5)')}
                          </span>
                          <input
                            type="number"
                            min={0}
                            max={2}
                            step={0.1}
                            value={risk.protector_trail_offset_r ?? 0}
                            onChange={(event) => {
                              const value = Number(event.target.value)
                              if (Number.isFinite(value)) {
                                patchRisk({ protector_trail_offset_r: value })
                              }
                            }}
                            className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                          />
                        </label>
                      </div>
                    </div>

                    <div className="mt-4 rounded-xl border border-[rgba(25,36,52,0.10)] p-3">
                      <div className="text-xs font-semibold text-nofx-text">
                        {text(
                          language,
                          'P45 停滞退出（持仓超时且从未走出行情时，把止损收紧到地板 R；已穿地板则市价退出）',
                          'P45 stagnation exit (a position held too long that never developed gets its stop tightened to a floor R; market exit when already through the floor)',
                        )}
                      </div>
                      <div className="mt-3 grid gap-3 md:grid-cols-2">
                        <label className="block">
                          <span className="mb-1 block text-xs text-nofx-muted">
                            {text(language, '停滞退出模式', 'Stagnation mode')}
                          </span>
                          <select
                            value={risk.stagnation_mode ?? ''}
                            onChange={(event) => {
                              const mode = event.target.value
                              if (
                                mode !== '' &&
                                !risk.stagnation_hold_minutes &&
                                !risk.stagnation_peak_max_r &&
                                !risk.stagnation_cur_max_r &&
                                !risk.stagnation_floor_r
                              ) {
                                patchRisk({
                                  stagnation_mode: mode,
                                  stagnation_hold_minutes: 90,
                                  stagnation_peak_max_r: 0.8,
                                  stagnation_cur_max_r: 0.25,
                                  stagnation_floor_r: -0.4,
                                })
                              } else {
                                patchRisk({ stagnation_mode: mode })
                              }
                            }}
                            className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                          >
                            <option value="">{text(language, '关闭', 'Off')}</option>
                            <option value="shadow">{text(language, '影子（只记日志）', 'Shadow (log only)')}</option>
                            <option value="live">{text(language, '实盘执行', 'Live')}</option>
                          </select>
                        </label>
                        <label className="block">
                          <span className="mb-1 block text-xs text-nofx-muted">
                            {text(language, '最短持仓（分钟，0=默认 90）', 'Min hold minutes (0 = default 90)')}
                          </span>
                          <input
                            type="number"
                            min={0}
                            max={1440}
                            step={5}
                            value={risk.stagnation_hold_minutes ?? 0}
                            onChange={(event) => {
                              const value = Number(event.target.value)
                              if (Number.isFinite(value)) {
                                patchRisk({ stagnation_hold_minutes: value })
                              }
                            }}
                            className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                          />
                        </label>
                        <label className="block">
                          <span className="mb-1 block text-xs text-nofx-muted">
                            {text(language, '峰值上限 R（0=默认 0.8）', 'Peak max R (0 = default 0.8)')}
                          </span>
                          <input
                            type="number"
                            min={0}
                            max={3}
                            step={0.1}
                            value={risk.stagnation_peak_max_r ?? 0}
                            onChange={(event) => {
                              const value = Number(event.target.value)
                              if (Number.isFinite(value)) {
                                patchRisk({ stagnation_peak_max_r: value })
                              }
                            }}
                            className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                          />
                        </label>
                        <label className="block">
                          <span className="mb-1 block text-xs text-nofx-muted">
                            {text(language, '当前 R 上限（0=默认 0.25）', 'Current max R (0 = default 0.25)')}
                          </span>
                          <input
                            type="number"
                            min={0}
                            max={3}
                            step={0.05}
                            value={risk.stagnation_cur_max_r ?? 0}
                            onChange={(event) => {
                              const value = Number(event.target.value)
                              if (Number.isFinite(value)) {
                                patchRisk({ stagnation_cur_max_r: value })
                              }
                            }}
                            className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                          />
                        </label>
                        <label className="block">
                          <span className="mb-1 block text-xs text-nofx-muted">
                            {text(language, '止损地板 R（0=默认 -0.4）', 'Stop floor R (0 = default -0.4)')}
                          </span>
                          <input
                            type="number"
                            min={-2}
                            max={0}
                            step={0.1}
                            value={risk.stagnation_floor_r ?? 0}
                            onChange={(event) => {
                              const value = Number(event.target.value)
                              if (Number.isFinite(value)) {
                                patchRisk({ stagnation_floor_r: value })
                              }
                            }}
                            className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                          />
                        </label>
                      </div>
                    </div>
                  </div>
                </div>

                <div className="mt-4">
                  <ExternalDataSourcesEditor
                    key={selectedStrategy.id}
                    initialSources={indicators.external_data_sources}
                    onChange={(sources) =>
                      patchIndicators({ external_data_sources: sources })
                    }
                    language={language}
                  />
                </div>

              </details>
                </>
              ) : null}
            </div>
          ) : (
            <div className="flex h-full items-center justify-center">
              <button
                type="button"
                onClick={() => openCreate()}
                className="inline-flex items-center gap-2 rounded-lg bg-nofx-gold px-4 py-2 text-sm font-semibold text-nofx-bg hover:bg-nofx-gold-highlight"
              >
                <Plus className="h-4 w-4" />
                {text(language, '新建策略', 'New strategy')}
              </button>
            </div>
          )}
        </main>
      </div>

      {showCreate ? (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4">
          <div className="w-full max-w-md rounded-xl border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-5 shadow-xl">
            <div className="mb-4 flex items-center justify-between">
              <h2 className="text-base font-semibold text-nofx-text">
                {text(language, '新建策略', 'New strategy')}
              </h2>
              <button
                type="button"
                onClick={() => setShowCreate(false)}
                aria-label={text(language, '关闭', 'Close')}
                className="rounded-md p-1 text-nofx-text-muted hover:text-nofx-text"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
            <label className="mb-1 block text-xs text-nofx-text-muted">
              {text(language, '策略名称', 'Strategy name')}
            </label>
            <input
              value={createName}
              onChange={(event) => setCreateName(event.target.value)}
              placeholder={
                createType === 'grid_trading'
                  ? text(language, '网格策略', 'Grid Strategy')
                  : text(language, 'NOFX 自动策略', 'NOFX Auto Strategy')
              }
              className="mb-4 w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text outline-hidden placeholder:text-nofx-text-muted/50"
            />
            <label className="mb-1 block text-xs text-nofx-text-muted">
              {text(language, '策略类型', 'Strategy type')}
            </label>
            <div className="mb-5 grid grid-cols-2 gap-3">
              <button
                type="button"
                onClick={() => setCreateType('ai_trading')}
                className={`rounded-lg border p-3 text-left transition ${
                  createType === 'ai_trading'
                    ? 'border-nofx-gold bg-nofx-gold/10'
                    : 'border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper hover:border-[rgba(25,36,52,0.24)]'
                }`}
              >
                <div className="flex items-center gap-2 text-sm font-semibold text-nofx-text">
                  <Bot className="h-4 w-4 text-nofx-gold" />
                  {text(language, 'AI 交易', 'AI Trading')}
                </div>
                <div className="mt-1 text-xs text-nofx-text-muted">
                  {text(
                    language,
                    'AI 按标的池与提示词自主决策开平仓。',
                    'The AI decides entries and exits from the universe and prompt.'
                  )}
                </div>
              </button>
              <button
                type="button"
                onClick={() => setCreateType('grid_trading')}
                className={`rounded-lg border p-3 text-left transition ${
                  createType === 'grid_trading'
                    ? 'border-nofx-gold bg-nofx-gold/10'
                    : 'border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper hover:border-[rgba(25,36,52,0.24)]'
                }`}
              >
                <div className="flex items-center gap-2 text-sm font-semibold text-nofx-text">
                  <LayoutGrid className="h-4 w-4 text-nofx-gold" />
                  {text(language, '网格交易', 'Grid Trading')}
                </div>
                <div className="mt-1 text-xs text-nofx-text-muted">
                  {text(
                    language,
                    '在价格区间内分层挂单，低买高卖，适合震荡行情。',
                    'Layered orders inside a price range — buy low, sell high, built for ranging markets.'
                  )}
                </div>
              </button>
            </div>
            <div className="flex justify-end gap-2">
              <button
                type="button"
                onClick={() => setShowCreate(false)}
                className="rounded-lg border border-[rgba(25,36,52,0.14)] px-4 py-2 text-sm text-nofx-text-muted hover:text-nofx-text"
              >
                {text(language, '取消', 'Cancel')}
              </button>
              <button
                type="button"
                onClick={() => void submitCreate()}
                disabled={creating}
                className="inline-flex items-center gap-2 rounded-lg bg-nofx-gold px-4 py-2 text-sm font-semibold text-nofx-bg hover:bg-nofx-gold-highlight disabled:opacity-50"
              >
                {creating ? (
                  <Loader2 className="h-4 w-4 animate-spin" />
                ) : (
                  <Plus className="h-4 w-4" />
                )}
                {text(language, '创建', 'Create')}
              </button>
            </div>
          </div>
        </div>
      ) : null}

      {showImport ? (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4">
          <div className="w-full max-w-lg rounded-xl border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-5 shadow-xl">
            <div className="mb-4 flex items-center justify-between">
              <h2 className="text-base font-semibold text-nofx-text">
                {text(language, '导入策略', 'Import strategy')}
              </h2>
              <button
                type="button"
                onClick={() => setShowImport(false)}
                aria-label={text(language, '关闭', 'Close')}
                className="rounded-md p-1 text-nofx-text-muted hover:text-nofx-text"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
            <p className="mb-3 text-xs leading-relaxed text-nofx-text-muted">
              {text(
                language,
                '导入会按与新建相同的校验与钳制新建一个策略，永远不会覆盖已有策略；重名时自动加「（导入）」后缀。导出的文件包含数据源凭据，请勿外传。',
                'Import creates a NEW strategy through the same validation and clamping as normal creation — it never overwrites an existing strategy. Name conflicts get an " (imported)" suffix. Exported files contain data-source credentials; do not share them.'
              )}
            </p>
            <label className="mb-3 inline-flex cursor-pointer items-center gap-2 rounded-lg border border-[rgba(25,36,52,0.14)] px-3 py-2 text-sm text-nofx-text-muted hover:text-nofx-text">
              <Upload className="h-4 w-4" />
              {text(language, '选择 JSON 文件', 'Choose a JSON file')}
              <input
                type="file"
                accept=".json,application/json"
                className="hidden"
                onChange={(event) => {
                  const file = event.target.files?.[0]
                  if (!file) return
                  void file
                    .text()
                    .then((content) => setImportText(content))
                    .catch(() =>
                      notify.error(
                        text(
                          language,
                          '读取文件失败',
                          'Failed to read the file'
                        )
                      )
                    )
                  event.target.value = ''
                }}
              />
            </label>
            <textarea
              value={importText}
              onChange={(event) => setImportText(event.target.value)}
              placeholder={text(
                language,
                '或把导出的策略 JSON 粘贴到这里',
                'Or paste the exported strategy JSON here'
              )}
              rows={10}
              className="mb-4 w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 font-mono text-xs text-nofx-text outline-hidden placeholder:text-nofx-text-muted/50"
            />
            <div className="flex justify-end gap-2">
              <button
                type="button"
                onClick={() => setShowImport(false)}
                className="rounded-lg border border-[rgba(25,36,52,0.14)] px-4 py-2 text-sm text-nofx-text-muted hover:text-nofx-text"
              >
                {text(language, '取消', 'Cancel')}
              </button>
              <button
                type="button"
                onClick={() => void importStrategy()}
                disabled={importing || !importText.trim()}
                className="inline-flex items-center gap-2 rounded-lg bg-nofx-gold px-4 py-2 text-sm font-semibold text-nofx-bg hover:bg-nofx-gold-highlight disabled:opacity-50"
              >
                {importing ? (
                  <Loader2 className="h-4 w-4 animate-spin" />
                ) : (
                  <Upload className="h-4 w-4" />
                )}
                {text(language, '导入为新策略', 'Import as new strategy')}
              </button>
            </div>
          </div>
        </div>
      ) : null}
    </DeepVoidBackground>
  )
}

export default StrategyStudioPage
