/**
 * AI500 funnel (Stage0 regime + Stage1 long/short pools + Stage2 gates)
 * frontend helpers. Pure functions only so the Studio wiring is testable.
 *
 * Config keys live on `coin_source` next to the legacy `ai500_*` keys:
 *   selection_mode        'legacy' | 'funnel'   (absent = legacy)
 *   funnel_long_enabled   boolean               (absent = true)
 *   funnel_short_enabled  boolean               (absent = true)
 *   funnel_regime_gate    boolean               (absent = true)
 *   funnel_pool_depth     number                (absent / 0 = auto by regime)
 *   funnel_send_quota     number                (absent / 0 = auto: UP 2L, DOWN 2S, CHOP 1L+1S; 1..8 = UP NL, DOWN NS, CHOP ceil(N/2)L+ceil(N/2)S capped by pool)
 *
 * Persistence note: the strategy update API deep-merges the PUT body over
 * the stored config, so an omitted key keeps its stored value. Every
 * funnel control therefore writes an EXPLICIT value (false / 0 / 'legacy')
 * instead of deleting the key — otherwise switching a side off, or going
 * back to legacy, would silently not persist.
 *
 * All thresholds behind these switches are [UNVALIDATED] (see
 * AI500-FUNNEL-OPUS-REVIEW-0101 §5).
 */
import type { CoinSourceConfig } from '../types/strategy'

export type AI500SelectionMode = 'legacy' | 'funnel'
export type FunnelSideMode = 'mixed' | 'long_only' | 'short_only'

/** Auto = 0: depth follows the regime quota table (UP 12L/0S,
 * DOWN 0L/12S, CHOP 6 per side). Explicit depths are per-side caps. */
export const FUNNEL_POOL_DEPTH_AUTO = 0
export const FUNNEL_POOL_DEPTH_OPTIONS = [3, 6, 9, 12, 15, 20] as const
export const FUNNEL_POOL_DEPTH_MAX = 30

/** Auto = 0: Stage 2 send-to-LLM quota follows the regime default
 * (UP 2L/0S, DOWN 0L/2S, CHOP 1L/1S). Explicit N in 1..8 sets UP NL,
 * DOWN NS, CHOP ceil(N/2)L + ceil(N/2)S, capped by Stage 1 pool depth. */
export const FUNNEL_SEND_QUOTA_AUTO = 0
export const FUNNEL_SEND_QUOTA_MAX = 8

type FunnelFields = Pick<
  CoinSourceConfig,
  | 'selection_mode'
  | 'funnel_long_enabled'
  | 'funnel_short_enabled'
  | 'funnel_regime_gate'
  | 'funnel_pool_depth'
  | 'funnel_send_quota'
>

export interface ResolvedFunnelSettings {
  mode: AI500SelectionMode
  longEnabled: boolean
  shortEnabled: boolean
  sideMode: FunnelSideMode
  regimeGate: boolean
  poolDepth: number
  sendQuota: number
}

export function resolveSelectionMode(
  source?: Partial<FunnelFields> | null
): AI500SelectionMode {
  return source?.selection_mode === 'funnel' ? 'funnel' : 'legacy'
}

export function normalizePoolDepth(raw: unknown): number {
  const n = typeof raw === 'number' ? raw : Number(raw)
  if (!Number.isFinite(n) || n <= 0) return FUNNEL_POOL_DEPTH_AUTO
  return Math.min(Math.round(n), FUNNEL_POOL_DEPTH_MAX)
}

export function normalizeSendQuota(raw: unknown): number {
  if (raw === '' || raw === null || raw === undefined) {
    return FUNNEL_SEND_QUOTA_AUTO
  }
  const n = typeof raw === 'number' ? raw : Number(raw)
  if (!Number.isFinite(n) || n <= 0) return FUNNEL_SEND_QUOTA_AUTO
  return Math.min(Math.round(n), FUNNEL_SEND_QUOTA_MAX)
}

export function sideModeOf(
  longEnabled: boolean,
  shortEnabled: boolean
): FunnelSideMode {
  if (longEnabled && !shortEnabled) return 'long_only'
  if (!longEnabled && shortEnabled) return 'short_only'
  // both on = mixed; both off is an invalid stored state — the UI shows
  // it as mixed so the user can re-pick a side mode explicitly.
  return 'mixed'
}

/** Effective values shown by the UI, applying the absent-key defaults. */
export function resolveFunnelSettings(
  source?: Partial<FunnelFields> | null
): ResolvedFunnelSettings {
  const longEnabled = source?.funnel_long_enabled !== false
  const shortEnabled = source?.funnel_short_enabled !== false
  return {
    mode: resolveSelectionMode(source),
    longEnabled,
    shortEnabled,
    sideMode: sideModeOf(longEnabled, shortEnabled),
    regimeGate: source?.funnel_regime_gate !== false,
    poolDepth: normalizePoolDepth(source?.funnel_pool_depth),
    sendQuota: normalizeSendQuota(source?.funnel_send_quota),
  }
}

/** True when the stored config has both sides explicitly disabled. */
export function hasNoFunnelSide(
  source?: Partial<FunnelFields> | null
): boolean {
  return (
    source?.funnel_long_enabled === false &&
    source?.funnel_short_enabled === false
  )
}

/** Patch for a side-mode pick: always both booleans, explicit. */
export function sideModePatch(mode: FunnelSideMode): Partial<CoinSourceConfig> {
  return {
    funnel_long_enabled: mode !== 'short_only',
    funnel_short_enabled: mode !== 'long_only',
  }
}

/** Patch for a selection-mode pick. Switching to funnel also materialises
 * the current effective funnel settings as explicit keys, so the stored
 * config never depends on the backend's absent-key defaults. Switching to
 * legacy writes an explicit 'legacy' and leaves the funnel keys stored
 * (inert) so flipping back restores them. */
export function selectionModePatch(
  mode: AI500SelectionMode,
  source?: Partial<FunnelFields> | null
): Partial<CoinSourceConfig> {
  if (mode === 'legacy') return { selection_mode: 'legacy' }
  const resolved = resolveFunnelSettings(source)
  const sides = hasNoFunnelSide(source)
    ? sideModePatch('mixed')
    : {
        funnel_long_enabled: resolved.longEnabled,
        funnel_short_enabled: resolved.shortEnabled,
      }
  return {
    selection_mode: 'funnel',
    ...sides,
    funnel_regime_gate: resolved.regimeGate,
    funnel_pool_depth: resolved.poolDepth,
    funnel_send_quota: resolved.sendQuota,
  }
}

export function regimeGatePatch(on: boolean): Partial<CoinSourceConfig> {
  return { funnel_regime_gate: on }
}

export function poolDepthPatch(raw: unknown): Partial<CoinSourceConfig> {
  return { funnel_pool_depth: normalizePoolDepth(raw) }
}

export function sendQuotaPatch(raw: unknown): Partial<CoinSourceConfig> {
  return { funnel_send_quota: normalizeSendQuota(raw) }
}

/** Pass-through used by the Studio's defaultCoinSource (no-data-loss
 * rule): copy the funnel keys exactly as stored, never invent defaults. */
export function passThroughFunnelFields(
  source?: Partial<CoinSourceConfig> | null
): FunnelFields {
  return {
    selection_mode: source?.selection_mode,
    funnel_long_enabled: source?.funnel_long_enabled,
    funnel_short_enabled: source?.funnel_short_enabled,
    funnel_regime_gate: source?.funnel_regime_gate,
    funnel_pool_depth: source?.funnel_pool_depth,
    funnel_send_quota: source?.funnel_send_quota,
  }
}
