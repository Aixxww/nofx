import { describe, expect, it } from 'vitest'
import {
  FUNNEL_POOL_DEPTH_AUTO,
  FUNNEL_POOL_DEPTH_MAX,
  hasNoFunnelSide,
  normalizePoolDepth,
  passThroughFunnelFields,
  poolDepthPatch,
  regimeGatePatch,
  resolveFunnelSettings,
  resolveSelectionMode,
  selectionModePatch,
  sideModeOf,
  sideModePatch,
} from './ai500Funnel'

describe('ai500Funnel: defaults (backward compatibility)', () => {
  it('absent keys resolve to legacy + mixed + regime gate on + auto depth', () => {
    expect(resolveFunnelSettings(undefined)).toEqual({
      mode: 'legacy',
      longEnabled: true,
      shortEnabled: true,
      sideMode: 'mixed',
      regimeGate: true,
      poolDepth: FUNNEL_POOL_DEPTH_AUTO,
    })
    expect(resolveFunnelSettings({})).toEqual(resolveFunnelSettings(null))
  })

  it('unknown selection_mode values degrade to legacy', () => {
    expect(resolveSelectionMode({ selection_mode: 'funnel' })).toBe('funnel')
    expect(resolveSelectionMode({ selection_mode: 'legacy' })).toBe('legacy')
    expect(
      resolveSelectionMode({ selection_mode: 'bogus' as unknown as 'legacy' })
    ).toBe('legacy')
  })
})

describe('ai500Funnel: long/short/mixed mode', () => {
  it('maps booleans to side modes', () => {
    expect(sideModeOf(true, true)).toBe('mixed')
    expect(sideModeOf(true, false)).toBe('long_only')
    expect(sideModeOf(false, true)).toBe('short_only')
    expect(sideModeOf(false, false)).toBe('mixed')
  })

  it('side-mode patches always write BOTH booleans explicitly', () => {
    expect(sideModePatch('mixed')).toEqual({
      funnel_long_enabled: true,
      funnel_short_enabled: true,
    })
    expect(sideModePatch('long_only')).toEqual({
      funnel_long_enabled: true,
      funnel_short_enabled: false,
    })
    expect(sideModePatch('short_only')).toEqual({
      funnel_long_enabled: false,
      funnel_short_enabled: true,
    })
  })

  it('round-trips side mode through the stored booleans', () => {
    for (const mode of ['mixed', 'long_only', 'short_only'] as const) {
      expect(resolveFunnelSettings(sideModePatch(mode)).sideMode).toBe(mode)
    }
  })

  it('flags the invalid both-off stored state', () => {
    expect(
      hasNoFunnelSide({
        funnel_long_enabled: false,
        funnel_short_enabled: false,
      })
    ).toBe(true)
    expect(hasNoFunnelSide({ funnel_long_enabled: false })).toBe(false)
    expect(hasNoFunnelSide({})).toBe(false)
  })
})

describe('ai500Funnel: explicit writes survive the deep-merge PUT', () => {
  // The update API deep-merges the body over the stored config and
  // JSON.stringify drops undefined, so "off" must be an explicit value.
  const mergeLikeBackend = (
    stored: Record<string, unknown>,
    patch: Record<string, unknown>
  ) => ({ ...stored, ...JSON.parse(JSON.stringify(patch)) })

  it('switching back to legacy persists over a stored funnel mode', () => {
    const stored = { selection_mode: 'funnel', funnel_long_enabled: true }
    const merged = mergeLikeBackend(
      stored,
      selectionModePatch('legacy', stored)
    )
    expect(merged.selection_mode).toBe('legacy')
    // funnel keys stay stored (inert) so flipping back restores them
    expect(merged.funnel_long_enabled).toBe(true)
  })

  it('turning the regime gate off persists over a stored true', () => {
    const merged = mergeLikeBackend(
      { funnel_regime_gate: true },
      regimeGatePatch(false)
    )
    expect(merged.funnel_regime_gate).toBe(false)
  })

  it('going back to auto depth persists over a stored explicit depth', () => {
    const merged = mergeLikeBackend(
      { funnel_pool_depth: 12 },
      poolDepthPatch('')
    )
    expect(merged.funnel_pool_depth).toBe(0)
  })

  it('long-only persists over a stored mixed config', () => {
    const merged = mergeLikeBackend(
      { funnel_long_enabled: true, funnel_short_enabled: true },
      sideModePatch('long_only')
    )
    expect(resolveFunnelSettings(merged).sideMode).toBe('long_only')
  })
})

describe('ai500Funnel: selection mode patch', () => {
  it('switching to funnel materialises effective settings explicitly', () => {
    expect(selectionModePatch('funnel', {})).toEqual({
      selection_mode: 'funnel',
      funnel_long_enabled: true,
      funnel_short_enabled: true,
      funnel_regime_gate: true,
      funnel_pool_depth: 0,
    })
  })

  it('keeps previously stored funnel choices when re-entering funnel', () => {
    expect(
      selectionModePatch('funnel', {
        selection_mode: 'legacy',
        funnel_long_enabled: false,
        funnel_short_enabled: true,
        funnel_regime_gate: false,
        funnel_pool_depth: 9,
      })
    ).toEqual({
      selection_mode: 'funnel',
      funnel_long_enabled: false,
      funnel_short_enabled: true,
      funnel_regime_gate: false,
      funnel_pool_depth: 9,
    })
  })

  it('repairs a stored both-sides-off state to mixed when entering funnel', () => {
    const patch = selectionModePatch('funnel', {
      funnel_long_enabled: false,
      funnel_short_enabled: false,
    })
    expect(patch.funnel_long_enabled).toBe(true)
    expect(patch.funnel_short_enabled).toBe(true)
  })
})

describe('ai500Funnel: pool depth', () => {
  it('normalises depth values', () => {
    expect(normalizePoolDepth(undefined)).toBe(0)
    expect(normalizePoolDepth('')).toBe(0)
    expect(normalizePoolDepth('abc')).toBe(0)
    expect(normalizePoolDepth(-3)).toBe(0)
    expect(normalizePoolDepth('6')).toBe(6)
    expect(normalizePoolDepth(7.6)).toBe(8)
    expect(normalizePoolDepth(999)).toBe(FUNNEL_POOL_DEPTH_MAX)
  })
})

describe('ai500Funnel: passthrough', () => {
  it('copies stored keys verbatim and invents nothing', () => {
    expect(
      passThroughFunnelFields({
        source_type: 'ai500',
        use_ai500: true,
      } as never)
    ).toEqual({
      selection_mode: undefined,
      funnel_long_enabled: undefined,
      funnel_short_enabled: undefined,
      funnel_regime_gate: undefined,
      funnel_pool_depth: undefined,
    })
    expect(
      passThroughFunnelFields({
        selection_mode: 'funnel',
        funnel_long_enabled: false,
        funnel_short_enabled: true,
        funnel_regime_gate: false,
        funnel_pool_depth: 6,
      } as never)
    ).toEqual({
      selection_mode: 'funnel',
      funnel_long_enabled: false,
      funnel_short_enabled: true,
      funnel_regime_gate: false,
      funnel_pool_depth: 6,
    })
  })
})
