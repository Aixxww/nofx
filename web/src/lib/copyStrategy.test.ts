import { describe, expect, it } from 'vitest'
import {
  buildCopyStrategyName,
  buildCopyStrategyPayload,
  cloneStrategyConfigForCopy,
  copyNameSuffix,
} from './copyStrategy'
import type { StrategyConfig } from '../types/strategy'

describe('copyStrategy: naming and deduplication', () => {
  it('uses localized copy suffix for zh vs en/other locales', () => {
    expect(copyNameSuffix('zh')).toBe('（副本）')
    expect(copyNameSuffix('en')).toBe(' (copy)')
    expect(copyNameSuffix('id')).toBe(' (copy)')
  })

  it('appends (copy) in English and deduplicates sequential copies', () => {
    expect(buildCopyStrategyName('NOFX Auto Strategy', [], 'en')).toBe(
      'NOFX Auto Strategy (copy)'
    )
    expect(
      buildCopyStrategyName(
        'NOFX Auto Strategy',
        ['NOFX Auto Strategy', 'NOFX Auto Strategy (copy)'],
        'en'
      )
    ).toBe('NOFX Auto Strategy (copy) 2')
    expect(
      buildCopyStrategyName(
        'NOFX Auto Strategy',
        [
          'NOFX Auto Strategy',
          'NOFX Auto Strategy (copy)',
          'NOFX Auto Strategy (copy) 2',
        ],
        'en'
      )
    ).toBe('NOFX Auto Strategy (copy) 3')
  })

  it('appends （副本） in Chinese and deduplicates sequential copies', () => {
    expect(buildCopyStrategyName('趋势一号', ['趋势一号'], 'zh')).toBe(
      '趋势一号（副本）'
    )
    expect(
      buildCopyStrategyName('趋势一号', ['趋势一号', '趋势一号（副本）'], 'zh')
    ).toBe('趋势一号（副本） 2')
  })

  it('falls back gracefully when source name is empty or whitespace', () => {
    expect(buildCopyStrategyName('   ', [], 'en')).toBe(
      'Untitled strategy (copy)'
    )
    expect(buildCopyStrategyName('', [], 'zh')).toBe('未命名策略（副本）')
  })
})

describe('copyStrategy: config fidelity and privacy reset', () => {
  it('deep-clones AI config including backend-only keys and resets publish_config to private', () => {
    const rawSourceConfig = {
      strategy_type: 'ai_trading',
      language: 'zh',
      ai_config: {
        coin_source: {
          source_type: 'ai500',
          use_ai500: true,
          ai500_limit: 8,
          selection_mode: 'funnel',
          funnel_long_enabled: true,
          funnel_short_enabled: false,
          funnel_regime_gate: true,
          funnel_pool_depth: 12,
          // Backend-only keys that must survive copy untouched:
          p47_h1_enabled: true,
          routes: { p47_h1: { mode: 'shadow' } },
        },
        indicators: {
          klines: {
            primary_timeframe: '15m',
            primary_count: 30,
            enable_multi_timeframe: true,
            selected_timeframes: ['15m', '1h'],
          },
          enable_raw_klines: true,
          enable_ema: true,
          ema_periods: [20, 50],
          enable_macd: false,
          enable_rsi: true,
          enable_atr: true,
          enable_boll: false,
          enable_volume: true,
          enable_oi: true,
          enable_funding_rate: true,
          external_data_sources: [
            {
              name: 'Custom Feed',
              type: 'api',
              url: 'https://feed.example.test/v1',
              method: 'GET',
              headers: { Authorization: 'Bearer owner-secret' },
            },
          ],
        },
        risk_control: {
          max_positions: 4,
          btc_eth_max_leverage: 10,
          altcoin_max_leverage: 5,
          max_margin_usage: 0.8,
          min_position_size: 20,
          min_risk_reward_ratio: 2.5,
          min_confidence: 76,
          min_code_confidence: 65,
        },
        custom_prompt: 'Follow 1h trend alignment strictly.',
        prompt_sections: {
          role_definition: 'Disciplined swing trader',
        },
      },
      publish_config: {
        is_public: true,
        config_visible: true,
      },
    } as unknown as StrategyConfig

    const payload = buildCopyStrategyPayload(
      {
        name: 'Published Funnel Alpha',
        description: 'Funnel + P47 shadow',
        config: rawSourceConfig,
      },
      ['Published Funnel Alpha'],
      'en'
    )

    expect(payload.name).toBe('Published Funnel Alpha (copy)')
    expect(payload.description).toBe('Funnel + P47 shadow')
    expect(payload.config.publish_config).toEqual({
      is_public: false,
      config_visible: false,
    })

    // Original publish_config and nested objects are not mutated.
    expect(rawSourceConfig.publish_config).toEqual({
      is_public: true,
      config_visible: true,
    })
    expect(payload.config.ai_config).not.toBe(rawSourceConfig.ai_config)

    // Backend-only fields and owner credentials survive verbatim.
    const copiedCoinSource = payload.config.ai_config
      ?.coin_source as unknown as Record<string, unknown>
    expect(copiedCoinSource.p47_h1_enabled).toBe(true)
    expect(copiedCoinSource.routes).toEqual({ p47_h1: { mode: 'shadow' } })
    expect(copiedCoinSource.selection_mode).toBe('funnel')
    expect(copiedCoinSource.funnel_short_enabled).toBe(false)

    const copiedRisk = payload.config.ai_config
      ?.risk_control as unknown as Record<string, unknown>
    expect(copiedRisk.min_code_confidence).toBe(65)
    expect(
      payload.config.ai_config?.indicators.external_data_sources?.[0]?.headers
    ).toEqual({ Authorization: 'Bearer owner-secret' })
  })

  it('deep-clones grid_trading configs untouched', () => {
    const gridSource: StrategyConfig = {
      strategy_type: 'grid_trading',
      language: 'en',
      grid_config: {
        symbol: 'ETHUSDT',
        grid_count: 20,
        total_investment: 1000,
        leverage: 5,
        upper_price: 4200,
        lower_price: 3200,
        use_atr_bounds: false,
        atr_multiplier: 2,
        distribution: 'gaussian',
        max_drawdown_pct: 15,
        stop_loss_pct: 8,
        daily_loss_limit_pct: 5,
        use_maker_only: true,
      },
      publish_config: { is_public: false, config_visible: true },
    }

    const cloned = cloneStrategyConfigForCopy(gridSource)
    expect(cloned.strategy_type).toBe('grid_trading')
    expect(cloned.grid_config).toEqual(gridSource.grid_config)
    expect(cloned.grid_config).not.toBe(gridSource.grid_config)
    expect(cloned.publish_config).toEqual({
      is_public: false,
      config_visible: false,
    })
  })
})
