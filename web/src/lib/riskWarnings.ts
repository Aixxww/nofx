/**
 * P31 — abnormal-value warnings for strategy configurations.
 *
 * One shared, pure evaluator consumed by the Strategy Studio (inline
 * field highlights + summary bar), the terminal dashboard and the
 * trader list (warning badge). Warnings are ADVISORY ONLY: they never
 * block saving or starting a trader. They exist to catch values that
 * are legal to save but dangerous or almost certainly a typo — 50×
 * leverage, a 95% margin cap, a risk/reward gate of 0.8, an ai500
 * weight of 2 where 0.2 was meant.
 *
 * The evaluator is language-agnostic: each warning carries an i18n
 * message key (under p31.riskWarnings in i18n/translations) plus
 * params; consumers render text via riskWarningText().
 */
import { t, type Language } from '../i18n/translations'

export type RiskWarningLevel = 'amber' | 'red'

export interface RiskWarning {
  /** Config path of the offending field, e.g. 'risk_control.max_margin_usage'
   * or 'coin_source.ai500_weights.liquidity'. */
  field: string
  level: RiskWarningLevel
  /** Key under p31.riskWarnings in the translations table. */
  messageKey: string
  params?: Record<string, string | number>
}

/** Warning thresholds (v1). Named constants so the rules are auditable
 * and the unit tests can pin the boundaries. */
export const RISK_WARNING_THRESHOLDS = {
  /** Leverage above this is amber… */
  leverageAmberAbove: 20,
  /** …and above this is red. */
  leverageRedAbove: 30,
  /** Margin-usage cap (0–1 ratio) at or above this is amber… */
  marginAmberAt: 0.75,
  /** …and at or above this is red. */
  marginRedAt: 0.9,
  /** Risk/reward gate: a value in (0, 1) is red — every accepted trade
   * risks more than it can make. Exactly 0 is NOT warned: since P29,
   * 0 is the explicit "gate off" value, a deliberate choice. */
  riskRewardRedBelow: 1,
  /** Risk/reward in [1, 1.5] is amber (thin reward for the risk). */
  riskRewardAmberUpTo: 1.5,
  /** Risk/reward above this is amber (gate so strict it rarely opens).
   * P32/#87: lowered from 5 to 4 — the (4,5] band previously drew no
   * warning at all, yet a gate that strict rejects nearly every
   * realistic geometry. */
  riskRewardAmberAbove: 4,
  /** Entry confidence below this is amber. */
  confidenceAmberBelow: 50,
  /** A single ai500 weight above this is red — weights are ratios
   * around 0–1 (defaults 0.05–0.35), so >1 is almost surely a
   * decimal slip (2 instead of 0.2). */
  weightRedAbove: 1,
  /** A component whose share of the effective total weight reaches
   * this is amber (single-component dominance). */
  weightDominantShareAt: 0.7,
} as const

/** Global default ai500 weights (P28), used to compute the EFFECTIVE
 * weights of a strategy: components the strategy does not override
 * fall back to these, exactly like the kernel does. */
export const AI500_DEFAULT_WEIGHTS: Record<string, number> = {
  liquidity: 0.1,
  momentum_24h: 0.35,
  oi_delta_1h: 0.3,
  volatility: 0.05,
  momentum_1h: 0.1,
}

export const AI500_WEIGHT_COMPONENTS = [
  'liquidity',
  'momentum_24h',
  'oi_delta_1h',
  'volatility',
  'momentum_1h',
] as const

interface RiskControlLike {
  btc_eth_max_leverage?: number
  altcoin_max_leverage?: number
  max_margin_usage?: number
  min_risk_reward_ratio?: number
  min_confidence?: number
}

interface AI500WeightsLike {
  liquidity?: number
  momentum_24h?: number
  momentum_1h?: number
  oi_delta_1h?: number
  volatility?: number
}

interface CoinSourceLike {
  ai500_weights?: AI500WeightsLike | null
}

/** Structural subset of a strategy config — both the nested
 * (config.ai_config.*) and the legacy flat shapes are accepted. */
export interface RiskWarningConfigLike {
  ai_config?: {
    risk_control?: RiskControlLike | null
    coin_source?: CoinSourceLike | null
  } | null
  risk_control?: RiskControlLike | null
  coin_source?: CoinSourceLike | null
}

function finite(value: number | undefined): value is number {
  return typeof value === 'number' && Number.isFinite(value)
}

function fmtRatio(value: number): string {
  // Trim float noise for display: 0.30000000004 → "0.3".
  return String(Math.round(value * 1000) / 1000)
}

/**
 * Evaluate a strategy config and return every abnormal-value warning,
 * in a stable order (leverage, margin, risk/reward, confidence, then
 * ai500 weights). Absent fields are not evaluated: an unset config
 * produces no warnings.
 */
export function evaluateRiskWarnings(
  config: RiskWarningConfigLike | null | undefined
): RiskWarning[] {
  if (!config) return []
  const warnings: RiskWarning[] = []
  const th = RISK_WARNING_THRESHOLDS
  const risk = config.ai_config?.risk_control ?? config.risk_control ?? undefined
  const coinSource = config.ai_config?.coin_source ?? config.coin_source ?? undefined

  if (risk) {
    const btcLev = risk.btc_eth_max_leverage
    if (finite(btcLev) && btcLev > th.leverageAmberAbove) {
      warnings.push({
        field: 'risk_control.btc_eth_max_leverage',
        level: btcLev > th.leverageRedAbove ? 'red' : 'amber',
        messageKey: btcLev > th.leverageRedAbove ? 'leverageBtcEthRed' : 'leverageBtcEthAmber',
        params: { value: btcLev },
      })
    }
    const altLev = risk.altcoin_max_leverage
    if (finite(altLev) && altLev > th.leverageAmberAbove) {
      warnings.push({
        field: 'risk_control.altcoin_max_leverage',
        level: altLev > th.leverageRedAbove ? 'red' : 'amber',
        messageKey: altLev > th.leverageRedAbove ? 'leverageAltRed' : 'leverageAltAmber',
        params: { value: altLev },
      })
    }
    const margin = risk.max_margin_usage
    if (finite(margin) && margin >= th.marginAmberAt) {
      const pct = Math.round(margin * 100)
      warnings.push({
        field: 'risk_control.max_margin_usage',
        level: margin >= th.marginRedAt ? 'red' : 'amber',
        messageKey: margin >= th.marginRedAt ? 'marginUsageRed' : 'marginUsageAmber',
        params: { value: pct },
      })
    }
    const rr = risk.min_risk_reward_ratio
    if (finite(rr)) {
      if (rr > 0 && rr < th.riskRewardRedBelow) {
        warnings.push({
          field: 'risk_control.min_risk_reward_ratio',
          level: 'red',
          messageKey: 'riskRewardBelowOneRed',
          params: { value: fmtRatio(rr) },
        })
      } else if (rr >= th.riskRewardRedBelow && rr <= th.riskRewardAmberUpTo) {
        warnings.push({
          field: 'risk_control.min_risk_reward_ratio',
          level: 'amber',
          messageKey: 'riskRewardLowAmber',
          params: { value: fmtRatio(rr) },
        })
      } else if (rr > th.riskRewardAmberAbove) {
        warnings.push({
          field: 'risk_control.min_risk_reward_ratio',
          level: 'amber',
          messageKey: 'riskRewardHighAmber',
          params: { value: fmtRatio(rr) },
        })
      }
    }
    const confidence = risk.min_confidence
    if (finite(confidence) && confidence < th.confidenceAmberBelow) {
      warnings.push({
        field: 'risk_control.min_confidence',
        level: 'amber',
        messageKey: 'confidenceLowAmber',
        params: { value: confidence },
      })
    }
  }

  const weights = coinSource?.ai500_weights
  if (weights) {
    // Per-component typo check on the values actually entered.
    for (const component of AI500_WEIGHT_COMPONENTS) {
      const value = weights[component]
      if (finite(value) && value > th.weightRedAbove) {
        warnings.push({
          field: `coin_source.ai500_weights.${component}`,
          level: 'red',
          messageKey: 'weightTooLargeRed',
          params: { component, value: fmtRatio(value) },
        })
      }
    }
    // Dominance / all-zero checks run on the EFFECTIVE weights (custom
    // values merged over the P28 defaults), matching the kernel.
    const effective = AI500_WEIGHT_COMPONENTS.map((component) => {
      const value = weights[component]
      // P32/#88: mirror the backend normalization — negative weights
      // are clamped to 0 there, so they must not distort the all-zero
      // and dominance checks here.
      return finite(value) ? Math.max(0, value) : AI500_DEFAULT_WEIGHTS[component]
    })
    const total = effective.reduce((sum, v) => sum + v, 0)
    if (total <= 0) {
      warnings.push({
        field: 'coin_source.ai500_weights',
        level: 'red',
        messageKey: 'weightsAllZeroRed',
      })
    } else {
      AI500_WEIGHT_COMPONENTS.forEach((component, i) => {
        const share = effective[i] / total
        if (share >= th.weightDominantShareAt) {
          warnings.push({
            field: `coin_source.ai500_weights.${component}`,
            level: 'amber',
            messageKey: 'weightDominantAmber',
            params: { component, share: Math.round(share * 100) },
          })
        }
      })
    }
  }

  return warnings
}

/** The worst level present, or null for an empty list. */
export function worstRiskWarningLevel(
  warnings: RiskWarning[]
): RiskWarningLevel | null {
  if (warnings.some((w) => w.level === 'red')) return 'red'
  if (warnings.length > 0) return 'amber'
  return null
}

/** Render one warning as localized text. The {component} param of the
 * weight messages is a raw component key and is localized here. */
export function riskWarningText(warning: RiskWarning, language: Language): string {
  const params = { ...(warning.params ?? {}) }
  if (typeof params.component === 'string') {
    params.component = t(
      `p31.riskWarnings.component.${params.component}`,
      language
    )
  }
  return t(`p31.riskWarnings.${warning.messageKey}`, language, params)
}
