import { useCallback, useEffect, useMemo, useState } from 'react'
import { useNavigate } from 'react-router-dom'
import {
  Bot,
  Check,
  LayoutGrid,
  Loader2,
  Plus,
  RefreshCw,
  Save,
  Search,
  Shield,
  Sparkles,
  Trash2,
  X,
} from 'lucide-react'
import { useAuth } from '../contexts/AuthContext'
import { useLanguage } from '../contexts/LanguageContext'
import { DeepVoidBackground } from '../components/common/DeepVoidBackground'
import { StrategyValidationPanel } from '../components/strategy/StrategyValidationPanel'
import {
  GridConfigEditor,
  defaultGridConfig,
} from '../components/strategy/GridConfigEditor'
import { api } from '../lib/api'
import { confirmToast, notify } from '../lib/notify'
import type {
  AIStrategyConfig,
  CoinSourceConfig,
  GridStrategyConfig,
  IndicatorConfig,
  RiskControlConfig,
  Strategy,
  StrategyConfig,
} from '../types'
import { launchAutopilot } from '../lib/launch/launchAutopilot'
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
const barCountOptions = [20, 30, 50]
const topNOptions = [10, 20, 30, 50]
const confidenceOptions = [65, 75, 82]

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

// Derive the coin source for a config saved from this page. The signal
// board this page used to follow no longer exists: pinned symbols make a
// static universe, otherwise the strategy follows the Hyperliquid main
// board (Top-N via hyper_main_limit). The backend's NormalizeProductSchema
// re-derives the use_* flags from source_type, so source_type,
// static_coins and hyper_main_limit are what matter here.
function defaultCoinSource(
  source?: Partial<CoinSourceConfig>
): CoinSourceConfig {
  const staticCoins = source?.static_coins || []
  const previousType = source?.source_type
  const dynamicType =
    previousType === 'hyper_all' ||
    previousType === 'ai500' ||
    previousType === 'oi_top' ||
    previousType === 'oi_low' ||
    previousType === 'hyper_main'
      ? previousType
      : 'hyper_main'
  return {
    source_type: staticCoins.length > 0 ? 'static' : dynamicType,
    static_coins: staticCoins,
    excluded_coins: [],
    use_ai500: false,
    ai500_limit: 0,
    use_oi_top: false,
    oi_top_limit: 0,
    use_oi_low: false,
    oi_low_limit: 0,
    use_hyper_all: false,
    use_hyper_main: false,
    hyper_main_limit: source?.hyper_main_limit || 30,
    hyper_rank_category: source?.hyper_rank_category || 'all',
    hyper_rank_direction: 'gainers',
    hyper_rank_limit: 0,
    vergex_limit: 0,
    vergex_market_type: 'all',
    vergex_chain: 'hyperliquid',
    vergex_liq_band: '',
  }
}

function defaultIndicators(
  indicators?: Partial<IndicatorConfig>
): IndicatorConfig {
  const klines = indicators?.klines || {
    primary_timeframe: '15m',
    primary_count: 30,
    enable_multi_timeframe: false,
  }

  return {
    klines: {
      primary_timeframe: klines.primary_timeframe || '15m',
      primary_count: klines.primary_count || 30,
      longer_timeframe: '',
      longer_count: 0,
      enable_multi_timeframe: false,
      selected_timeframes: [klines.primary_timeframe || '15m'],
    },
    enable_raw_klines: true,
    enable_ema: false,
    enable_macd: false,
    enable_rsi: false,
    enable_atr: false,
    enable_boll: false,
    enable_volume: false,
    enable_oi: false,
    enable_funding_rate: false,
    enable_cost_map: false,
    enable_quant_data: false,
    enable_quant_oi: false,
    enable_quant_netflow: false,
    enable_oi_ranking: false,
    enable_netflow_ranking: false,
    enable_price_ranking: false,
  }
}

function defaultRisk(risk?: Partial<RiskControlConfig>): RiskControlConfig {
  const leverage =
    risk?.altcoin_max_leverage || risk?.btc_eth_max_leverage || 10
  return {
    max_positions: risk?.max_positions || 8,
    btc_eth_max_leverage: leverage,
    altcoin_max_leverage: leverage,
    btc_eth_max_position_value_ratio:
      risk?.btc_eth_max_position_value_ratio || 5,
    altcoin_max_position_value_ratio:
      risk?.altcoin_max_position_value_ratio || 5,
    max_margin_usage: risk?.max_margin_usage || 1.0,
    min_position_size: risk?.min_position_size || 12,
    min_risk_reward_ratio: risk?.min_risk_reward_ratio || 3,
    min_confidence: risk?.min_confidence || 78,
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

function profileFromRisk(risk: RiskControlConfig | null | undefined): Profile {
  if (!risk) return 'balanced'
  if (risk.min_confidence >= 80 || risk.max_positions <= 1) return 'careful'
  if (risk.altcoin_max_leverage >= 5 || risk.max_positions >= 3) return 'active'
  return 'balanced'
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

  const editingType = strategyTypeOf(editingConfig)
  const isGrid = editingType === 'grid_trading'
  const gridConfig = editingConfig?.grid_config || null
  const aiConfig = editingConfig?.ai_config || null
  const coinSource = aiConfig?.coin_source
  const indicators = aiConfig?.indicators
  const risk = aiConfig?.risk_control
  const selectedSymbols = coinSource?.static_coins || []
  const activeProfile = profileFromRisk(risk)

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
        language: language as 'zh' | 'en',
        ai_config: {
          ...base.ai_config!,
          ...patch,
        },
      }
    })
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
      config.language = language as 'zh' | 'en'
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
    base.language = language as 'zh' | 'en'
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
      prompt_sections: undefined,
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
      notify.success(text(language, 'NOFX Autopilot 已启动', 'NOFX Autopilot started'))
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

  const setTimeframe = (timeframe: string) => {
    patchIndicators({
      klines: {
        primary_timeframe: timeframe,
        primary_count: indicators?.klines.primary_count || 30,
        enable_multi_timeframe: false,
        selected_timeframes: [timeframe],
      },
    })
  }

  const setBarCount = (count: number) => {
    patchIndicators({
      klines: {
        primary_timeframe: indicators?.klines.primary_timeframe || '15m',
        primary_count: count,
        enable_multi_timeframe: false,
        selected_timeframes: [indicators?.klines.primary_timeframe || '15m'],
      },
    })
  }

  const setLeverage = (leverage: number) => {
    patchRisk({
      btc_eth_max_leverage: leverage,
      altcoin_max_leverage: leverage,
    })
  }

  const applyProfile = (profile: (typeof profileOptions)[number]) => {
    setEditingConfig((prev) => {
      const base = simplifyConfig(prev)
      const currentAI = base.ai_config!
      return {
        ...base,
        language: language as 'zh' | 'en',
        ai_config: {
          ...currentAI,
          coin_source: defaultCoinSource({
            ...currentAI.coin_source,
            hyper_main_limit: profile.topN,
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
          prompt_sections: undefined,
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
                '在固定标的池或 Hyperliquid 主板上自主选币。',
                'Autonomous market selection over a pinned universe or the Hyperliquid main board.'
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
              {text(language, '启动 Autopilot', 'Launch Autopilot')}
            </button>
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
            </div>
          </div>
          <div className="space-y-2">
            {strategies.map((strategy) => (
              <button
                key={strategy.id}
                type="button"
                onClick={() => handleSelectStrategy(strategy)}
                className={`w-full rounded-lg border px-3 py-3 text-left transition ${
                  selectedStrategy?.id === strategy.id
                    ? 'border-nofx-gold bg-nofx-gold/10'
                    : 'border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter hover:border-[rgba(25,36,52,0.24)]'
                }`}
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="line-clamp-2 text-sm font-medium text-nofx-text">
                    {strategy.name}
                  </span>
                  {strategy.is_active ? (
                    <span className="rounded-sm bg-nofx-success/15 px-1.5 py-0.5 text-xs text-nofx-success">
                      {text(language, '启用中', 'Active')}
                    </span>
                  ) : null}
                </div>
                <div className="mt-1.5">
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
                </div>
                {strategy.description ? (
                  <div className="mt-1 line-clamp-2 text-xs text-nofx-text-muted">
                    {strategy.description}
                  </div>
                ) : null}
              </button>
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
                  </div>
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
                        '固定最多 10 个标的组成固定标的池——或不固定，跟随 Hyperliquid 主板',
                        'Pin up to 10 symbols for a fixed universe — or leave unpinned to follow the Hyperliquid main board'
                      )}
                    </div>
                  </div>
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

                <div className="mb-4 grid gap-3 md:grid-cols-2">
                  <button
                    type="button"
                    onClick={() => {
                      patchCoinSource({
                        static_coins: [],
                      })
                    }}
                    className={`rounded-lg border p-4 text-left transition ${
                      selectedSymbols.length === 0
                        ? 'border-nofx-success bg-nofx-success/10'
                        : 'border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper hover:border-[rgba(25,36,52,0.24)]'
                    }`}
                  >
                    <div className="flex items-center justify-between gap-3">
                      <div className="text-sm font-semibold text-nofx-text">
                        {text(
                          language,
                          '动态跟随 Hyperliquid 主板',
                          'Follow the Hyperliquid main board dynamically'
                        )}
                      </div>
                      {selectedSymbols.length === 0 ? (
                        <Check className="h-4 w-4 text-nofx-success" />
                      ) : null}
                    </div>
                    <div className="mt-2 text-xs text-nofx-text-muted">
                      {text(
                        language,
                        `运行时交易主板 Top ${coinSource.hyper_main_limit || 30}；主板每个周期刷新。`,
                        `At runtime, trade the main board Top ${coinSource.hyper_main_limit || 30}; the board refreshes each cycle.`
                      )}
                    </div>
                  </button>

                  <button
                    type="button"
                    className={`rounded-lg border p-4 text-left transition ${
                      selectedSymbols.length > 0
                        ? 'border-nofx-gold bg-nofx-gold/10'
                        : 'border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper hover:border-[rgba(25,36,52,0.24)]'
                    }`}
                  >
                    <div className="flex items-center justify-between gap-3">
                      <div className="text-sm font-semibold text-nofx-text">
                        {text(language, '固定标的池', 'Pinned universe')}
                      </div>
                      {selectedSymbols.length > 0 ? (
                        <Check className="h-4 w-4 text-nofx-gold" />
                      ) : null}
                    </div>
                    <div className="mt-2 text-xs text-nofx-text-muted">
                      {selectedSymbols.length > 0
                        ? text(
                            language,
                            `已固定 ${selectedSymbols.length} 个标的；只交易这些。`,
                            `${selectedSymbols.length} symbols fixed; trade only these.`
                          )
                        : text(
                            language,
                            '默认由 Autopilot 跟随主板。',
                            'Autopilot follows the main board by default.'
                          )}
                    </div>
                  </button>
                </div>

                <div className="mb-4 flex flex-wrap items-center gap-3">
                  <span className="text-sm text-nofx-text-muted">
                    {selectedSymbols.length > 0
                      ? text(
                          language,
                          `已选 ${selectedSymbols.length} 个`,
                          `${selectedSymbols.length} selected`
                        )
                      : text(
                          language,
                          `未手动选择时，运行时使用 Hyperliquid 主板 Top ${coinSource.hyper_main_limit || 30}`,
                          `Without manual picks, runtime uses the Hyperliquid main board Top ${coinSource.hyper_main_limit || 30}`
                        )}
                  </span>
                  {selectedSymbols.length === 0 ? (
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
                      {topNOptions.map((value) => (
                        <option key={value} value={value}>
                          Top {value}
                        </option>
                      ))}
                    </select>
                  ) : null}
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
              </section>

              <details className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper p-4">
                <summary className="cursor-pointer text-sm font-semibold text-nofx-text">
                  {text(language, '高级设置', 'Advanced settings')}
                </summary>
                <div className="mt-4 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
                  <div className="mb-3 text-sm font-semibold text-nofx-text">
                    {text(language, '交易风格', 'Trading style')}
                  </div>
                  <div className="flex flex-wrap gap-2">
                    {profileOptions.map((profile) => (
                      <button
                        key={profile.value}
                        type="button"
                        onClick={() => applyProfile(profile)}
                        className={`rounded-lg border px-3 py-2 text-sm transition ${
                          activeProfile === profile.value
                            ? 'border-nofx-gold bg-nofx-gold/10 text-nofx-gold'
                            : 'border-[rgba(25,36,52,0.14)] text-nofx-text-muted hover:text-nofx-text'
                        }`}
                      >
                        {text(language, profile.zh, profile.en)}
                      </button>
                    ))}
                  </div>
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
                          {text(language, '时间周期', 'Timeframe')}
                        </div>
                        <div className="flex flex-wrap gap-2">
                          {timeframeOptions.map((timeframe) => (
                            <button
                              key={timeframe}
                              type="button"
                              onClick={() => setTimeframe(timeframe)}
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
                          {text(language, 'K 线数量', 'Bars')}
                        </div>
                        <div className="flex flex-wrap gap-2">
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
                        </div>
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
                          {text(language, '杠杆', 'Leverage')}
                        </span>
                        <select
                          value={risk.altcoin_max_leverage}
                          onChange={(event) =>
                            setLeverage(Number(event.target.value))
                          }
                          className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                        >
                          {[1, 2, 3, 5, 8, 10].map((value) => (
                            <option key={value} value={value}>
                              {value}x
                            </option>
                          ))}
                        </select>
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {text(
                            language,
                            '入场置信度',
                            'Entry confidence'
                          )}
                        </span>
                        <select
                          value={risk.min_confidence}
                          onChange={(event) =>
                            patchRisk({
                              min_confidence: Number(event.target.value),
                            })
                          }
                          className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                        >
                          {confidenceOptions.map((value) => (
                            <option key={value} value={value}>
                              {value}%
                            </option>
                          ))}
                        </select>
                      </label>
                    </div>
                  </div>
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
    </DeepVoidBackground>
  )
}

export default StrategyStudioPage
