import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { StrategyStudioPage } from './StrategyStudioPage'
import type { Strategy } from '../types'

const mocks = vi.hoisted(() => ({
  language: 'en' as 'en' | 'zh',
  getStrategies: vi.fn(),
  getStrategy: vi.fn(),
  createStrategy: vi.fn(),
  activateStrategy: vi.fn(),
  getSymbols: vi.fn(),
  notifySuccess: vi.fn(),
  notifyError: vi.fn(),
}))

vi.mock('../contexts/AuthContext', () => ({
  useAuth: () => ({
    token: 'test-token',
    user: { id: 'user-1', email: 'owner@example.test' },
  }),
}))

vi.mock('../contexts/LanguageContext', () => ({
  useLanguage: () => ({ language: mocks.language }),
}))

vi.mock('../lib/notify', () => ({
  notify: {
    success: mocks.notifySuccess,
    error: mocks.notifyError,
    warning: vi.fn(),
  },
  confirmToast: vi.fn(),
}))

vi.mock('../components/strategy/StrategyValidationPanel', () => ({
  StrategyValidationPanel: () => <div data-testid="validation-panel" />,
}))

vi.mock('../lib/api', () => ({
  api: {
    getStrategies: (...args: unknown[]) => mocks.getStrategies(...args),
    getStrategy: (...args: unknown[]) => mocks.getStrategy(...args),
    createStrategy: (...args: unknown[]) => mocks.createStrategy(...args),
    activateStrategy: (...args: unknown[]) => mocks.activateStrategy(...args),
    getSymbols: (...args: unknown[]) => mocks.getSymbols(...args),
  },
}))

function makeAIStrategy(overrides: Partial<Strategy> = {}): Strategy {
  return {
    id: 'strat-ai-1',
    name: 'Active Starter',
    description: 'Primary AI trend strategy',
    is_active: true,
    is_default: true,
    is_public: true,
    config_visible: true,
    created_at: '2027-01-01T00:00:00Z',
    updated_at: '2027-01-01T00:00:00Z',
    config: {
      strategy_type: 'ai_trading',
      language: 'en',
      ai_config: {
        coin_source: {
          source_type: 'ai500',
          use_ai500: true,
          ai500_limit: 8,
          selection_mode: 'funnel',
          funnel_long_enabled: true,
          funnel_short_enabled: false,
          funnel_regime_gate: true,
          funnel_pool_depth: 9,
          use_oi_top: false,
          use_oi_low: false,
        },
        indicators: {
          klines: {
            primary_timeframe: '1h',
            primary_count: 30,
            enable_multi_timeframe: false,
            selected_timeframes: ['1h'],
          },
          enable_raw_klines: true,
          enable_ema: true,
          enable_macd: false,
          enable_rsi: true,
          enable_atr: false,
          enable_boll: false,
          enable_volume: true,
          enable_oi: false,
          enable_funding_rate: false,
        },
        risk_control: {
          max_positions: 3,
          btc_eth_max_leverage: 10,
          altcoin_max_leverage: 5,
          max_margin_usage: 0.85,
          min_position_size: 20,
          min_risk_reward_ratio: 3,
          min_confidence: 78,
        },
        custom_prompt: 'Trade clean 1h breakouts only.',
      },
      publish_config: {
        is_public: true,
        config_visible: true,
      },
    },
    ...overrides,
  }
}

function makeGridStrategy(overrides: Partial<Strategy> = {}): Strategy {
  return {
    id: 'strat-grid-2',
    name: 'ETH Range Grid',
    description: 'Neutral ETH box grid',
    is_active: false,
    is_default: false,
    is_public: false,
    config_visible: false,
    created_at: '2027-01-01T01:00:00Z',
    updated_at: '2027-01-01T01:00:00Z',
    config: {
      strategy_type: 'grid_trading',
      language: 'en',
      grid_config: {
        symbol: 'ETHUSDT',
        grid_count: 15,
        total_investment: 500,
        leverage: 3,
        upper_price: 4000,
        lower_price: 3000,
        use_atr_bounds: false,
        atr_multiplier: 2,
        distribution: 'uniform',
        max_drawdown_pct: 12,
        stop_loss_pct: 6,
        daily_loss_limit_pct: 4,
        use_maker_only: true,
      },
    },
    ...overrides,
  }
}

describe('StrategyStudioPage: copy strategy in My Strategies list', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    mocks.language = 'en'
    mocks.getSymbols.mockResolvedValue({ symbols: [] })
  })

  afterEach(() => {
    cleanup()
    vi.unstubAllGlobals()
  })

  it('renders a Copy action on each strategy in My Strategies, duplicates config as non-active/non-default/private, and selects the copy for editing', async () => {
    const starter = makeAIStrategy()
    const grid = makeGridStrategy()
    let currentList: Strategy[] = [starter, grid]

    mocks.getStrategies.mockImplementation(async () => currentList)
    mocks.getStrategy.mockImplementation(async (id: string) => {
      const found = currentList.find((s) => s.id === id)
      if (!found) throw new Error('Strategy not found')
      return found
    })
    mocks.createStrategy.mockImplementation(
      async (payload: {
        name: string
        description: string
        config: Strategy['config']
      }) => {
        const created: Strategy = {
          id: 'strat-grid-copy-1',
          name: payload.name,
          description: payload.description,
          is_active: false,
          is_default: false,
          is_public: false,
          config_visible: false,
          config: payload.config,
          created_at: '2027-01-01T02:00:00Z',
          updated_at: '2027-01-01T02:00:00Z',
        }
        currentList = [starter, created, grid]
        return { id: created.id }
      }
    )

    render(
      <MemoryRouter>
        <StrategyStudioPage />
      </MemoryRouter>
    )

    // Both strategies in the My Strategies list expose their own Copy action.
    const copyStarterBtn = await screen.findByRole('button', {
      name: 'Copy strategy Active Starter',
    })
    const copyGridBtn = screen.getByRole('button', {
      name: 'Copy strategy ETH Range Grid',
    })
    expect(copyStarterBtn).toBeInTheDocument()
    expect(copyGridBtn).toBeInTheDocument()

    // Copy the non-selected Grid strategy directly from the sidebar list.
    fireEvent.click(copyGridBtn)

    await waitFor(() => {
      expect(mocks.getStrategy).toHaveBeenCalledWith('strat-grid-2')
      expect(mocks.createStrategy).toHaveBeenCalledOnce()
    })

    expect(mocks.createStrategy).toHaveBeenCalledWith({
      name: 'ETH Range Grid (copy)',
      description: 'Neutral ETH box grid',
      config: {
        ...grid.config,
        publish_config: { is_public: false, config_visible: false },
      },
    })
    // Copying must never change the active strategy.
    expect(mocks.activateStrategy).not.toHaveBeenCalled()
    expect(mocks.notifySuccess).toHaveBeenCalledWith(
      'Copied as "ETH Range Grid (copy)" — ready to edit'
    )

    // The new copy is selected in the editor so the user can edit & save it immediately.
    const nameInput = await screen.findByDisplayValue('ETH Range Grid (copy)')
    expect(nameInput).toBeInTheDocument()

    // Edit the copied strategy's name and save via PUT /api/strategies/:newId.
    const fetcher = vi
      .fn()
      .mockResolvedValue({ ok: true, json: async () => ({}) })
    vi.stubGlobal('fetch', fetcher)

    fireEvent.change(nameInput, {
      target: { value: 'ETH Range Grid v2' },
    })
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))

    await waitFor(() => {
      expect(fetcher).toHaveBeenCalledWith(
        '/api/strategies/strat-grid-copy-1',
        expect.objectContaining({
          method: 'PUT',
        })
      )
    })
    const putBody = JSON.parse(fetcher.mock.calls[0][1].body as string)
    expect(putBody.name).toBe('ETH Range Grid v2')
    expect(putBody.config.grid_config.symbol).toBe('ETHUSDT')
  })

  it('uses Chinese （副本） suffix and deduplicates when a copy already exists', async () => {
    mocks.language = 'zh'
    const base = makeAIStrategy({
      id: 'strat-zh-1',
      name: '趋势主策略',
      description: '顺势波段',
    })
    const existingCopy = makeAIStrategy({
      id: 'strat-zh-2',
      name: '趋势主策略（副本）',
      is_active: false,
      is_default: false,
    })
    let currentList: Strategy[] = [base, existingCopy]

    mocks.getStrategies.mockImplementation(async () => currentList)
    mocks.getStrategy.mockResolvedValue(base)
    mocks.createStrategy.mockImplementation(async (payload) => {
      const created = makeAIStrategy({
        id: 'strat-zh-3',
        name: payload.name,
        description: payload.description,
        is_active: false,
        is_default: false,
        is_public: false,
        config_visible: false,
        config: payload.config,
      })
      currentList = [base, created, existingCopy]
      return { id: created.id }
    })

    render(
      <MemoryRouter>
        <StrategyStudioPage />
      </MemoryRouter>
    )

    const copyBaseBtn = await screen.findByRole('button', {
      name: '复制策略 趋势主策略',
    })
    fireEvent.click(copyBaseBtn)

    await waitFor(() => {
      expect(mocks.createStrategy).toHaveBeenCalledOnce()
    })
    const payload = mocks.createStrategy.mock.calls[0][0]
    expect(payload.name).toBe('趋势主策略（副本） 2')
    // Published source's copy starts private & hidden.
    expect(payload.config.publish_config).toEqual({
      is_public: false,
      config_visible: false,
    })
    expect(
      await screen.findByDisplayValue('趋势主策略（副本） 2')
    ).toBeInTheDocument()
  })

  it('copies an active default AI strategy via toolbar Copy as inactive/editable and keeps AI config intact', async () => {
    const starter = makeAIStrategy()
    let currentList: Strategy[] = [starter]

    mocks.getStrategies.mockImplementation(async () => currentList)
    mocks.getStrategy.mockResolvedValue(starter)
    mocks.createStrategy.mockImplementation(async (payload) => {
      const created: Strategy = {
        id: 'strat-ai-copy-1',
        name: payload.name,
        description: payload.description,
        is_active: false,
        is_default: false,
        is_public: false,
        config_visible: false,
        config: payload.config,
        created_at: '2027-01-01T03:00:00Z',
        updated_at: '2027-01-01T03:00:00Z',
      }
      currentList = [starter, created]
      return { id: created.id }
    })

    render(
      <MemoryRouter>
        <StrategyStudioPage />
      </MemoryRouter>
    )

    await screen.findByDisplayValue('Active Starter')
    // Active strategy hides "Activate only" and "Delete" before copying.
    expect(
      screen.queryByRole('button', { name: 'Activate only' })
    ).not.toBeInTheDocument()

    // Trigger copy from the editor header toolbar Copy button.
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }))

    await waitFor(() => {
      expect(mocks.createStrategy).toHaveBeenCalledOnce()
    })
    const payload = mocks.createStrategy.mock.calls[0][0]
    expect(payload.name).toBe('Active Starter (copy)')
    expect(payload.config.ai_config?.custom_prompt).toBe(
      'Trade clean 1h breakouts only.'
    )
    expect(payload.config.ai_config?.coin_source.selection_mode).toBe('funnel')
    expect(payload.config.ai_config?.coin_source.funnel_pool_depth).toBe(9)

    // Newly selected copy is inactive (so Activate only & Delete are now available).
    expect(
      await screen.findByDisplayValue('Active Starter (copy)')
    ).toBeInTheDocument()
    expect(
      screen.getByRole('button', { name: 'Activate only' })
    ).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Delete' })).toBeInTheDocument()
  })

  it('surfaces errors cleanly and preserves selection when copy fails', async () => {
    const starter = makeAIStrategy()
    mocks.getStrategies.mockResolvedValue([starter])
    mocks.getStrategy.mockRejectedValue(new Error('Strategy not found'))

    render(
      <MemoryRouter>
        <StrategyStudioPage />
      </MemoryRouter>
    )

    const copyBtn = await screen.findByRole('button', {
      name: 'Copy strategy Active Starter',
    })
    fireEvent.click(copyBtn)

    await waitFor(() => {
      expect(mocks.notifyError).toHaveBeenCalledWith('Strategy not found')
    })
    expect(mocks.createStrategy).not.toHaveBeenCalled()
    expect(screen.getByDisplayValue('Active Starter')).toBeInTheDocument()
  })
})
