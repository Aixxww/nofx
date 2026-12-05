import type { ReactNode } from 'react'
import type { CostMapLean, CostMapPayload } from '../../lib/api/data'
import { fmtPx, fmtSignedUsd, fmtUsd } from './LiquidationMap'

/**
 * CostMapSignals is the right-hand structure column of the cost/liq map
 * (P10): the five derived signals over the same estimated bins the
 * ladder draws, each with its own lean so contradictions stay visible
 * (trapped-long overhang can lean bearish while short-liquidation fuel
 * above leans bullish — they describe different groups and are never
 * blended into one score). All values are model estimates; the column
 * header carries the 「估算模型」 badge.
 */

const LEAN_COLOR: Record<CostMapLean, string> = {
  bullish: 'var(--tm-up)',
  bearish: 'var(--tm-dn)',
  neutral: 'var(--tm-muted)',
}

function LeanChip({ lean }: { lean: CostMapLean }) {
  return (
    <span style={{ color: LEAN_COLOR[lean], fontSize: 9, fontWeight: 700, whiteSpace: 'nowrap' }}>
      ● {lean}
    </span>
  )
}

function SignalBlock({ title, lean, children }: { title: string; lean: CostMapLean; children: ReactNode }) {
  return (
    <div style={{ padding: '4px 0', borderBottom: '1px solid var(--tm-border, rgba(127,140,160,0.18))' }}>
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'baseline', gap: 6 }}>
        <span className="tm-sc" style={{ fontSize: 9, letterSpacing: 0.4 }}>{title}</span>
        <LeanChip lean={lean} />
      </div>
      <div style={{ fontSize: 10, color: 'var(--tm-ink-2)', lineHeight: 1.45, marginTop: 1 }}>{children}</div>
    </div>
  )
}

function dist(d: number): string {
  return `${d >= 0 ? '+' : ''}${d.toFixed(1)}%`
}

export function EstimateBadge() {
  return (
    <span
      title="Model estimate: derived from a 30d volume-at-price profile and an assumed leverage mix, calibrated to open interest. Not measured positions."
      style={{
        fontSize: 9,
        fontWeight: 700,
        color: 'var(--tm-amber, #b97d10)',
        border: '1px solid var(--tm-amber, #b97d10)',
        borderRadius: 3,
        padding: '0 4px',
        whiteSpace: 'nowrap',
      }}
    >
      估算模型
    </span>
  )
}

export function CostMapSignals({ data }: { data: CostMapPayload }) {
  const s = data.signals
  const kl = data.keyLevels
  const tp = s.trappedPressure
  const lf = s.liquidationFuel
  const nt = s.nearestTrapped
  const sr = s.supportResistance

  return (
    <div style={{ fontFamily: 'var(--tm-mono)', minWidth: 0 }}>
      <div style={{ display: 'flex', alignItems: 'center', gap: 6, marginBottom: 2 }}>
        <span className="tm-px" style={{ fontSize: 11 }}>Structure signals</span>
        <EstimateBadge />
      </div>

      <SignalBlock title="TRAPPED PRESSURE" lean={tp.lean}>
        net overhang PnL <b>{fmtSignedUsd(tp.netPnl)}</b>
        <br />
        trapped longs above <span style={{ color: 'var(--tm-dn)' }}>{fmtUsd(tp.trappedLong)}</span>
        <br />
        trapped shorts below <span style={{ color: 'var(--tm-up)' }}>{fmtUsd(tp.trappedShort)}</span>
      </SignalBlock>

      <SignalBlock title="DENSEST COST · FAIR VALUE" lean={s.densestCost.lean}>
        <b>{fmtPx(s.densestCost.price)}</b> ({dist(s.densestCost.distancePct)})
        <br />
        zone {fmtPx(s.densestCost.zoneLow)} – {fmtPx(s.densestCost.zoneHigh)}
      </SignalBlock>

      <SignalBlock title="NEAREST TRAPPED CLUSTER" lean={nt.lean}>
        {nt.above ? <>above <b>{fmtPx(nt.above.price)}</b> ({dist(nt.above.distancePct)}, {fmtUsd(nt.above.notional)})</> : 'above —'}
        <br />
        {nt.below ? <>below <b>{fmtPx(nt.below.price)}</b> ({dist(nt.below.distancePct)}, {fmtUsd(nt.below.notional)})</> : 'below —'}
      </SignalBlock>

      <SignalBlock title="LIQUIDATION FUEL" lean={lf.lean}>
        short-liq above <b>{fmtUsd(lf.fuelUp)}</b> (fuels rallies)
        <br />
        long-liq below <b>{fmtUsd(lf.fuelDown)}</b> (fuels drops)
        <br />
        ratio {lf.ratio >= 999 ? '∞' : lf.ratio.toFixed(2)}
      </SignalBlock>

      <SignalBlock title="SUPPORT / RESISTANCE" lean={sr.lean}>
        {sr.support ? <>support <b>{fmtPx(sr.support.price)}</b> ({dist(sr.support.distancePct)}) trapped-short buyback</> : 'support —'}
        <br />
        {sr.resistance ? <>resistance <b>{fmtPx(sr.resistance.price)}</b> ({dist(sr.resistance.distancePct)}) trapped-long exit</> : 'resistance —'}
      </SignalBlock>

      <div style={{ paddingTop: 4 }}>
        <span className="tm-sc" style={{ fontSize: 9, letterSpacing: 0.4 }}>KEY LEVELS</span>
        <div style={{ fontSize: 10, color: 'var(--tm-ink-2)', lineHeight: 1.45, marginTop: 1 }}>
          densest cost <b>{kl.densestCostPrice ? fmtPx(kl.densestCostPrice) : '—'}</b>
          <br />
          heaviest liq cluster{' '}
          <b>{kl.maxLiquidationPrice ? fmtPx(kl.maxLiquidationPrice) : '—'}</b>
          {kl.maxLiquidationPrice ? ` (${dist(kl.maxLiquidationDistancePct)})` : ''}
        </div>
        <div className="tm-sc" style={{ fontSize: 8.5, marginTop: 5, lineHeight: 1.5 }}>
          estimate · {data.meta.model} · {data.meta.assumptionsVersion} ·{' '}
          {data.meta.oiCalibrated ? 'calibrated to current OI' : 'scaled to avg daily volume (no OI coverage)'}
        </div>
      </div>
    </div>
  )
}

export default CostMapSignals
