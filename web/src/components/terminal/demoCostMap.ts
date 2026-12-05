import type { CostMapBin, CostMapLean, CostMapPayload } from '../../lib/api/data'
import { demoSeedPrice } from '../../lib/demo/demoUniverse'

/**
 * Demo-mode cost map synthesis (P10). DEMO ONLY — this module fabricates
 * a plausible CostMapPayload for the showcase terminal and derives the
 * structure signals locally with the same lean thresholds as the Go
 * engine (ratios 1.25×/1.5×, fair-value band ±1%, cluster = ≥25% of the
 * side's largest trapped bucket). It never feeds the live panel: live
 * mode always renders the backend payload from /api/market/costmap.
 * The payload is flagged meta.model='demo-synthetic' so screenshots and
 * debugging can tell it apart at a glance.
 */

const BIN_COUNT = 64
const RANGE_PCT = 40

// deterministic per-symbol jitter (stable across frames)
function jitter(seed: number, i: number): number {
  const x = Math.sin(seed * 127.1 + i * 311.7) * 43758.5453
  return 0.75 + (x - Math.floor(x)) * 0.5
}

function gauss(px: number, centre: number, width: number): number {
  const d = (px - centre) / width
  return Math.exp(-d * d)
}

function leanFromRatio(r: number, up: CostMapLean, down: CostMapLean): CostMapLean {
  if (r > 1.25) return up
  if (r < 1 / 1.25) return down
  return 'neutral'
}

export function synthesizeDemoCostMap(symbol: string, frame: number): CostMapPayload {
  const base = (symbol || 'SP500').toUpperCase().replace(/^XYZ:/, '')
  const mark = demoSeedPrice(base)
  const seed = base.split('').reduce((a, c) => a + c.charCodeAt(0), 0)
  const step = (mark * (RANGE_PCT / 100) * 2) / BIN_COUNT
  const start = mark * (1 - RANGE_PCT / 100)
  const scale = mark * 900 // notional scale so figures look terminal-sized
  const breathe = (i: number, amp: number) => 1 + amp * Math.sin(frame * 0.5 + i * 0.7)

  const bins: CostMapBin[] = []
  for (let i = 0; i < BIN_COUNT; i++) {
    const lo = start + i * step
    const px = lo + step / 2
    const j = jitter(seed, i)
    bins.push({
      px,
      bucketStartPrice: lo,
      bucketEndPrice: lo + step,
      longCost: scale * gauss(px, mark * 0.97, mark * 0.09) * j * breathe(i, 0.08),
      shortCost: scale * 0.8 * gauss(px, mark * 1.04, mark * 0.09) * jitter(seed + 7, i) * breathe(i + 3, 0.08),
      longLiq: scale * 0.35 * gauss(px, mark * 0.88, mark * 0.07) * jitter(seed + 13, i),
      shortLiq: scale * 0.3 * gauss(px, mark * 1.13, mark * 0.07) * jitter(seed + 29, i),
    })
  }

  // ── signal derivation (mirrors provider/costmap thresholds) ──
  let longPnl = 0
  let shortPnl = 0
  let trappedLong = 0
  let trappedShort = 0
  let fuelUp = 0
  let fuelDown = 0
  let totalCost = 0
  let densest = bins[0]
  let maxLiq = bins[0]
  let maxLiqVal = 0
  for (const b of bins) {
    totalCost += b.longCost + b.shortCost
    if (b.px > mark) {
      longPnl += b.longCost * ((mark - b.px) / b.px)
      trappedLong += b.longCost
      fuelUp += b.shortLiq
    } else if (b.px < mark) {
      shortPnl += b.shortCost * ((b.px - mark) / b.px)
      trappedShort += b.shortCost
      fuelDown += b.longLiq
    }
    if (b.longCost + b.shortCost > densest.longCost + densest.shortCost) densest = b
    if (b.longLiq + b.shortLiq > maxLiqVal) {
      maxLiqVal = b.longLiq + b.shortLiq
      maxLiq = b
    }
  }
  const pct = (px: number) => ((px - mark) / mark) * 100
  // dense zone: contiguous ≥50%-of-peak buckets around the peak
  const peak = densest.longCost + densest.shortCost
  let zlo = bins.indexOf(densest)
  let zhi = zlo
  while (zlo > 0 && bins[zlo - 1].longCost + bins[zlo - 1].shortCost >= peak / 2) zlo--
  while (zhi < bins.length - 1 && bins[zhi + 1].longCost + bins[zhi + 1].shortCost >= peak / 2) zhi++

  const net = longPnl + shortPnl
  const tpLean: CostMapLean =
    trappedLong + trappedShort <= 0 || totalCost <= 0 || Math.abs(net) / totalCost < 0.005
      ? 'neutral'
      : net < 0
        ? 'bearish'
        : 'bullish'
  const densestDist = pct(densest.px)
  const densestLean: CostMapLean = Math.abs(densestDist) <= 1 ? 'neutral' : densestDist > 0 ? 'bearish' : 'bullish'
  const fuelRatio = fuelDown > 0 ? fuelUp / fuelDown : fuelUp > 0 ? 999 : 0
  const fuelLean = leanFromRatio(fuelRatio, 'bullish', 'bearish')

  const cluster = (side: 'above' | 'below', trapped: (b: CostMapBin) => number) => {
    let max = 0
    for (const b of bins) {
      const above = b.px > mark
      if ((side === 'above') === above && trapped(b) > max) max = trapped(b)
    }
    if (max <= 0) return null
    const ordered = side === 'above' ? bins : [...bins].reverse()
    for (const b of ordered) {
      const above = b.px > mark
      if ((side === 'above') === above && trapped(b) >= max * 0.25) {
        return { price: b.px, distancePct: pct(b.px), notional: trapped(b) }
      }
    }
    return null
  }
  const above = cluster('above', (b) => b.longCost)
  const below = cluster('below', (b) => b.shortCost)
  let nearestLean: CostMapLean = 'neutral'
  if (above && below) {
    const r = Math.abs(below.distancePct) / Math.max(Math.abs(above.distancePct), 1e-9)
    nearestLean = r > 1.5 ? 'bearish' : r < 1 / 1.5 ? 'bullish' : 'neutral'
  } else if (below) nearestLean = 'bullish'
  else if (above) nearestLean = 'bearish'

  return {
    symbol: base,
    markPrice: mark,
    estimate: true,
    meta: {
      model: 'demo-synthetic',
      assumptionsVersion: 'demo',
      lookbackDays: 30,
      timeframe: '1h',
      binCount: BIN_COUNT,
      binStep: step,
      rangePct: RANGE_PCT,
      oiCalibrated: false,
      cached: false,
      computedAt: new Date().toISOString(),
    },
    bins,
    signals: {
      trappedPressure: { longPnl, shortPnl, netPnl: net, trappedLong, trappedShort, lean: tpLean },
      densestCost: {
        price: densest.px,
        distancePct: densestDist,
        zoneLow: bins[zlo].bucketStartPrice,
        zoneHigh: bins[zhi].bucketEndPrice,
        lean: densestLean,
      },
      nearestTrapped: { above, below, lean: nearestLean },
      liquidationFuel: { fuelUp, fuelDown, ratio: fuelRatio, lean: fuelLean },
      supportResistance: { support: below, resistance: above, lean: nearestLean },
    },
    keyLevels: {
      densestCostPrice: densest.px,
      maxLiquidationPrice: maxLiq.px,
      maxLiquidationDistancePct: pct(maxLiq.px),
    },
  }
}
