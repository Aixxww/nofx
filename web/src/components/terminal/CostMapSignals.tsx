import type { ReactNode } from 'react'
import type { CostMapLean, CostMapPayload } from '../../lib/api/data'
import { fmtPx, fmtSignedUsd, fmtUsd } from './LiquidationMap'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'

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
  const { language } = useLanguage()
  return (
    <span style={{ color: LEAN_COLOR[lean], fontSize: 9, fontWeight: 700, whiteSpace: 'nowrap' }}>
      ● {t(`p14.cost.${lean}`, language)}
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
  const { language } = useLanguage()
  return (
    <span
      title={t('p14.cost.estimateBadgeTitle', language)}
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
      {t('p14.cost.estimateBadge', language)}
    </span>
  )
}

export function CostMapSignals({ data }: { data: CostMapPayload }) {
  const { language } = useLanguage()
  const tc = (key: string, params?: Record<string, string | number>) =>
    t(`p14.cost.${key}`, language, params)
  const s = data.signals
  const kl = data.keyLevels
  const tp = s.trappedPressure
  const lf = s.liquidationFuel
  const nt = s.nearestTrapped
  const sr = s.supportResistance

  return (
    <div style={{ fontFamily: 'var(--tm-mono)', minWidth: 0 }}>
      <div style={{ display: 'flex', alignItems: 'center', gap: 6, marginBottom: 2 }}>
        <span className="tm-px" style={{ fontSize: 11 }}>{tc('structureSignals')}</span>
        <EstimateBadge />
      </div>

      <SignalBlock title={tc('trappedPressure')} lean={tp.lean}>
        {tc('netOverhangPnl')} <b>{fmtSignedUsd(tp.netPnl)}</b>
        <br />
        {tc('trappedLongsAbove')} <span style={{ color: 'var(--tm-dn)' }}>{fmtUsd(tp.trappedLong)}</span>
        <br />
        {tc('trappedShortsBelow')} <span style={{ color: 'var(--tm-up)' }}>{fmtUsd(tp.trappedShort)}</span>
      </SignalBlock>

      <SignalBlock title={tc('densestCost')} lean={s.densestCost.lean}>
        <b>{fmtPx(s.densestCost.price)}</b> ({dist(s.densestCost.distancePct)})
        <br />
        {tc('zone')} {fmtPx(s.densestCost.zoneLow)} – {fmtPx(s.densestCost.zoneHigh)}
      </SignalBlock>

      <SignalBlock title={tc('nearestTrapped')} lean={nt.lean}>
        {nt.above ? <>{tc('above')} <b>{fmtPx(nt.above.price)}</b> ({dist(nt.above.distancePct)}, {fmtUsd(nt.above.notional)})</> : `${tc('above')} —`}
        <br />
        {nt.below ? <>{tc('below')} <b>{fmtPx(nt.below.price)}</b> ({dist(nt.below.distancePct)}, {fmtUsd(nt.below.notional)})</> : `${tc('below')} —`}
      </SignalBlock>

      <SignalBlock title={tc('liquidationFuel')} lean={lf.lean}>
        {tc('shortLiqAbove')} <b>{fmtUsd(lf.fuelUp)}</b>
        <br />
        {tc('longLiqBelow')} <b>{fmtUsd(lf.fuelDown)}</b>
        <br />
        {tc('ratio')} {lf.ratio >= 999 ? '∞' : lf.ratio.toFixed(2)}
      </SignalBlock>

      <SignalBlock title={tc('supportResistance')} lean={sr.lean}>
        {sr.support ? <>{tc('support')} <b>{fmtPx(sr.support.price)}</b> ({dist(sr.support.distancePct)}) {tc('trappedShortBuyback')}</> : `${tc('support')} —`}
        <br />
        {sr.resistance ? <>{tc('resistance')} <b>{fmtPx(sr.resistance.price)}</b> ({dist(sr.resistance.distancePct)}) {tc('trappedLongExit')}</> : `${tc('resistance')} —`}
      </SignalBlock>

      <div style={{ paddingTop: 4 }}>
        <span className="tm-sc" style={{ fontSize: 9, letterSpacing: 0.4 }}>{tc('keyLevels')}</span>
        <div style={{ fontSize: 10, color: 'var(--tm-ink-2)', lineHeight: 1.45, marginTop: 1 }}>
          {tc('densestCostLabel')} <b>{kl.densestCostPrice ? fmtPx(kl.densestCostPrice) : '—'}</b>
          <br />
          {tc('heaviestLiqCluster')}{' '}
          <b>{kl.maxLiquidationPrice ? fmtPx(kl.maxLiquidationPrice) : '—'}</b>
          {kl.maxLiquidationPrice ? ` (${dist(kl.maxLiquidationDistancePct)})` : ''}
        </div>
        <div className="tm-sc" style={{ fontSize: 8.5, marginTop: 5, lineHeight: 1.5 }}>
          {tc('estimateFooter', {
            model: data.meta.model,
            version: data.meta.assumptionsVersion,
            days: data.meta.lookbackDays,
            tf: data.meta.timeframe,
          })}{' '}
          · {data.meta.oiCalibrated ? tc('calibratedOi') : tc('scaledVolume')}
        </div>
      </div>
    </div>
  )
}

export default CostMapSignals
