import { describe, expect, it } from 'vitest'
import {
  evaluateRiskWarnings,
  riskWarningText,
  worstRiskWarningLevel,
  type RiskWarningConfigLike,
} from './riskWarnings'

function cfg(partial: RiskWarningConfigLike): RiskWarningConfigLike {
  return partial
}

function riskCfg(risk: NonNullable<RiskWarningConfigLike['risk_control']>) {
  return cfg({ ai_config: { risk_control: risk } })
}

function keys(warnings: ReturnType<typeof evaluateRiskWarnings>): string[] {
  return warnings.map((w) => `${w.field}:${w.level}:${w.messageKey}`)
}

describe('evaluateRiskWarnings — empty and normal configs', () => {
  it('produces no warnings for null / empty / unset configs', () => {
    expect(evaluateRiskWarnings(null)).toEqual([])
    expect(evaluateRiskWarnings(undefined)).toEqual([])
    expect(evaluateRiskWarnings({})).toEqual([])
    expect(evaluateRiskWarnings({ ai_config: {} })).toEqual([])
    expect(evaluateRiskWarnings({ ai_config: { risk_control: {} } })).toEqual([])
  })

  it('produces no warnings inside normal ranges', () => {
    const warnings = evaluateRiskWarnings(
      riskCfg({
        btc_eth_max_leverage: 10,
        altcoin_max_leverage: 10,
        max_margin_usage: 0.5,
        min_risk_reward_ratio: 3,
        min_confidence: 78,
      })
    )
    expect(warnings).toEqual([])
  })

  it('reads the legacy flat config shape too', () => {
    const warnings = evaluateRiskWarnings(
      cfg({ risk_control: { btc_eth_max_leverage: 50 } })
    )
    expect(keys(warnings)).toEqual([
      'risk_control.btc_eth_max_leverage:red:leverageBtcEthRed',
    ])
  })
})

describe('evaluateRiskWarnings — leverage boundaries', () => {
  it('is silent at 20, amber at 21 and 30, red at 31', () => {
    expect(evaluateRiskWarnings(riskCfg({ btc_eth_max_leverage: 20 }))).toEqual([])
    expect(keys(evaluateRiskWarnings(riskCfg({ btc_eth_max_leverage: 21 })))).toEqual([
      'risk_control.btc_eth_max_leverage:amber:leverageBtcEthAmber',
    ])
    expect(keys(evaluateRiskWarnings(riskCfg({ btc_eth_max_leverage: 30 })))).toEqual([
      'risk_control.btc_eth_max_leverage:amber:leverageBtcEthAmber',
    ])
    expect(keys(evaluateRiskWarnings(riskCfg({ btc_eth_max_leverage: 31 })))).toEqual([
      'risk_control.btc_eth_max_leverage:red:leverageBtcEthRed',
    ])
  })

  it('applies the same bands to altcoin leverage with its own messages', () => {
    expect(keys(evaluateRiskWarnings(riskCfg({ altcoin_max_leverage: 25 })))).toEqual([
      'risk_control.altcoin_max_leverage:amber:leverageAltAmber',
    ])
    expect(keys(evaluateRiskWarnings(riskCfg({ altcoin_max_leverage: 125 })))).toEqual([
      'risk_control.altcoin_max_leverage:red:leverageAltRed',
    ])
  })
})

describe('evaluateRiskWarnings — margin usage boundaries', () => {
  it('is silent below 0.75, amber at 0.75 and 0.89, red at 0.90 and 1.0', () => {
    expect(evaluateRiskWarnings(riskCfg({ max_margin_usage: 0.74 }))).toEqual([])
    expect(keys(evaluateRiskWarnings(riskCfg({ max_margin_usage: 0.75 })))).toEqual([
      'risk_control.max_margin_usage:amber:marginUsageAmber',
    ])
    expect(keys(evaluateRiskWarnings(riskCfg({ max_margin_usage: 0.89 })))).toEqual([
      'risk_control.max_margin_usage:amber:marginUsageAmber',
    ])
    expect(keys(evaluateRiskWarnings(riskCfg({ max_margin_usage: 0.9 })))).toEqual([
      'risk_control.max_margin_usage:red:marginUsageRed',
    ])
    // BX's production config sits at 1.0 — the user's own 90% rule
    // legitimately flags it red; no special-casing.
    expect(keys(evaluateRiskWarnings(riskCfg({ max_margin_usage: 1.0 })))).toEqual([
      'risk_control.max_margin_usage:red:marginUsageRed',
    ])
  })
})

describe('evaluateRiskWarnings — risk/reward boundaries', () => {
  it('treats 0 as the deliberate gate-off value (no warning)', () => {
    expect(evaluateRiskWarnings(riskCfg({ min_risk_reward_ratio: 0 }))).toEqual([])
  })

  it('is red in (0, 1), amber in [1, 1.5], silent in (1.5, 4], amber above 4', () => {
    expect(keys(evaluateRiskWarnings(riskCfg({ min_risk_reward_ratio: 0.8 })))).toEqual([
      'risk_control.min_risk_reward_ratio:red:riskRewardBelowOneRed',
    ])
    expect(keys(evaluateRiskWarnings(riskCfg({ min_risk_reward_ratio: 1 })))).toEqual([
      'risk_control.min_risk_reward_ratio:amber:riskRewardLowAmber',
    ])
    expect(keys(evaluateRiskWarnings(riskCfg({ min_risk_reward_ratio: 1.5 })))).toEqual([
      'risk_control.min_risk_reward_ratio:amber:riskRewardLowAmber',
    ])
    expect(evaluateRiskWarnings(riskCfg({ min_risk_reward_ratio: 3 }))).toEqual([])
    expect(evaluateRiskWarnings(riskCfg({ min_risk_reward_ratio: 4 }))).toEqual([])
    // P32/#87: the (4, 5] band used to be silent; it now warns like >5.
    expect(keys(evaluateRiskWarnings(riskCfg({ min_risk_reward_ratio: 4.5 })))).toEqual([
      'risk_control.min_risk_reward_ratio:amber:riskRewardHighAmber',
    ])
    expect(keys(evaluateRiskWarnings(riskCfg({ min_risk_reward_ratio: 5.1 })))).toEqual([
      'risk_control.min_risk_reward_ratio:amber:riskRewardHighAmber',
    ])
  })
})

describe('evaluateRiskWarnings — confidence', () => {
  it('is amber below 50 and silent at 50', () => {
    expect(keys(evaluateRiskWarnings(riskCfg({ min_confidence: 49 })))).toEqual([
      'risk_control.min_confidence:amber:confidenceLowAmber',
    ])
    expect(evaluateRiskWarnings(riskCfg({ min_confidence: 50 }))).toEqual([])
  })
})

describe('evaluateRiskWarnings — ai500 weights', () => {
  const weightsCfg = (weights: Record<string, number>) =>
    cfg({ ai_config: { coin_source: { ai500_weights: weights } } })

  it('produces no warnings when weights are unset or near the defaults', () => {
    expect(evaluateRiskWarnings(cfg({ ai_config: { coin_source: {} } }))).toEqual([])
    expect(evaluateRiskWarnings(weightsCfg({}))).toEqual([])
    expect(evaluateRiskWarnings(weightsCfg({ liquidity: 0.2 }))).toEqual([])
    expect(evaluateRiskWarnings(weightsCfg({ momentum_24h: 1 }))).toEqual([])
  })

  it('flags a single weight above 1 as a probable decimal slip (red)', () => {
    const warnings = evaluateRiskWarnings(weightsCfg({ liquidity: 2 }))
    expect(keys(warnings)).toContain(
      'coin_source.ai500_weights.liquidity:red:weightTooLargeRed'
    )
    const text = riskWarningText(warnings[0], 'en')
    expect(text).toContain('liquidity')
    expect(text).toContain('2 instead of 0.2')
    const zhText = riskWarningText(warnings[0], 'zh')
    expect(zhText).toContain('流动性')
    expect(zhText).toContain('0.2 填成了 2')
  })

  it('flags single-component dominance at a 70% effective share (amber)', () => {
    // momentum_24h 0.9 alone: effective total = 0.1+0.9+0.3+0.05+0.1 =
    // 1.45, share = 62% — silent. Push it to 2.1 and the share crosses
    // 70% (and the >1 red fires too).
    expect(evaluateRiskWarnings(weightsCfg({ momentum_24h: 0.9 }))).toEqual([])
    const warnings = evaluateRiskWarnings(weightsCfg({ momentum_24h: 2.1 }))
    expect(keys(warnings)).toContain(
      'coin_source.ai500_weights.momentum_24h:amber:weightDominantAmber'
    )
    // A zeroed-out default-heavy mix can also dominate without any
    // single value above 1: keep only OI (0.3 default) plus a 0.75
    // custom momentum, zero the rest → share 0.75/1.05 = 71%.
    const mixed = evaluateRiskWarnings(
      weightsCfg({
        liquidity: 0,
        momentum_24h: 0.75,
        volatility: 0,
        momentum_1h: 0,
      })
    )
    expect(keys(mixed)).toEqual([
      'coin_source.ai500_weights.momentum_24h:amber:weightDominantAmber',
    ])
  })

  it('clamps negative weights to 0 like the backend before share checks (P32/#88)', () => {
    // Raw sum: -0.5 + 0.65 + 0.3 + 0.05 + 0.1 = 0.6 → momentum share
    // 108% would falsely warn dominant. Backend clamps liquidity to
    // 0 first: total 1.1, share 59% — silent.
    expect(
      evaluateRiskWarnings(weightsCfg({ liquidity: -0.5, momentum_24h: 0.65 }))
    ).toEqual([])
  })

  it('flags all-zero weights as invalid (red)', () => {
    const warnings = evaluateRiskWarnings(
      weightsCfg({
        liquidity: 0,
        momentum_24h: 0,
        oi_delta_1h: 0,
        volatility: 0,
        momentum_1h: 0,
      })
    )
    expect(keys(warnings)).toEqual(['coin_source.ai500_weights:red:weightsAllZeroRed'])
  })
})

describe('worstRiskWarningLevel', () => {
  it('escalates to red when any warning is red', () => {
    expect(worstRiskWarningLevel([])).toBeNull()
    expect(
      worstRiskWarningLevel(evaluateRiskWarnings(riskCfg({ min_confidence: 40 })))
    ).toBe('amber')
    expect(
      worstRiskWarningLevel(
        evaluateRiskWarnings(
          riskCfg({ min_confidence: 40, btc_eth_max_leverage: 50 })
        )
      )
    ).toBe('red')
  })
})
