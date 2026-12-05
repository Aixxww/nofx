import { useEffect, useMemo, useRef, useState } from 'react'
import type { CostMapPayload } from '../../lib/api/data'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'

/**
 * LiquidationMap renders the local cost/liquidation map (P10) as a
 * vertical price ladder — estimated position-cost concentration plus
 * liquidation fuel by price level. Long metrics diverge right, short
 * metrics diverge left from the mark price.
 *
 * Pure renderer: data comes from CostMapPanel (the local
 * /api/market/costmap endpoint, or the demo synthesizer). The values are
 * MODEL ESTIMATES from a volume-at-price profile — not measured
 * positions; the panel header and the signals column carry the
 * 「估算模型」 badge.
 */

const C_LONG_COST = 'var(--tm-up)' // forest green
const C_SHORT_COST = 'var(--tm-dn)' // crimson
const C_LONG_LIQ = '#c8860b' // amber — long-liquidation fuel (price falls)
const C_SHORT_LIQ = '#2c7a9e' // teal  — short-liquidation fuel (price rises)

export function fmtUsd(n: number): string {
  const a = Math.abs(n)
  if (a >= 1e9) return `$${(n / 1e9).toFixed(2)}B`
  if (a >= 1e6) return `$${(n / 1e6).toFixed(2)}M`
  if (a >= 1e3) return `$${(n / 1e3).toFixed(1)}K`
  return `$${n.toFixed(0)}`
}
export function fmtPx(n: number): string {
  if (n >= 1000) return n.toLocaleString('en-US', { maximumFractionDigits: 0 })
  if (n >= 1) return n.toLocaleString('en-US', { maximumFractionDigits: 2 })
  return n.toLocaleString('en-US', { maximumFractionDigits: 4 })
}
export function fmtSignedUsd(n: number): string {
  return `${n < 0 ? '−' : '+'}${fmtUsd(Math.abs(n))}`
}

interface LiquidationMapProps {
  data: CostMapPayload | null
  /** fixed height of the scrollable ladder (px); auto-centres on the mark */
  height?: number
}

export function LiquidationMap({ data, height = 460 }: LiquidationMapProps) {
  const { language } = useLanguage()
  const tc = (key: string, params?: Record<string, string | number>) =>
    t(`p14.cost.${key}`, language, params)
  const [hover, setHover] = useState<number | null>(null)
  const scrollRef = useRef<HTMLDivElement>(null)
  const markRef = useRef<HTMLDivElement>(null)

  const view = useMemo(() => {
    const raw = data?.bins ?? []
    const rows = raw
      .filter((r) => r.px > 0 && (r.longCost || r.shortCost || r.longLiq || r.shortLiq))
      .slice()
      .sort((a, b) => b.px - a.px)
    const maxSide = rows.reduce(
      (m, r) => Math.max(m, r.longCost + r.longLiq, r.shortCost + r.shortLiq),
      1,
    )
    const totals = rows.reduce(
      (t, r) => ({
        lc: t.lc + r.longCost,
        sc: t.sc + r.shortCost,
        ll: t.ll + r.longLiq,
        sl: t.sl + r.shortLiq,
      }),
      { lc: 0, sc: 0, ll: 0, sl: 0 },
    )
    return { rows, maxSide, mark: data?.markPrice ?? 0, totals }
  }, [data])

  const markRowIdx = useMemo(() => {
    if (!view.mark || !view.rows.length) return -1
    let best = 0
    let bd = Infinity
    view.rows.forEach((r, i) => {
      const dd = Math.abs(r.px - view.mark)
      if (dd < bd) {
        bd = dd
        best = i
      }
    })
    return best
  }, [view])

  // centre the scroll ladder on the mark (current) price once data arrives.
  useEffect(() => {
    const sc = scrollRef.current
    const mk = markRef.current
    if (!sc || !mk) return
    const apply = () => {
      const rel = mk.getBoundingClientRect().top - sc.getBoundingClientRect().top + sc.scrollTop
      sc.scrollTop = rel - sc.clientHeight / 2 + mk.offsetHeight / 2
    }
    apply()
    const id = requestAnimationFrame(apply)
    return () => cancelAnimationFrame(id)
  }, [markRowIdx, view.rows.length, height, data?.symbol])

  const rowH = view.rows.length > 44 ? 8 : view.rows.length > 28 ? 11 : 15
  const hv = hover != null ? view.rows[hover] : null
  const meta = data?.meta

  return (
    <div style={{ fontFamily: 'var(--tm-mono)' }}>
      {/* legend */}
      <div className="tm-sc" style={{ display: 'flex', flexWrap: 'wrap', gap: 10, marginBottom: 4, fontSize: 9 }}>
        <Swatch c={C_LONG_COST} label={tc('longCost')} />
        <Swatch c={C_SHORT_COST} label={tc('shortCost')} />
        <Swatch c={C_LONG_LIQ} label={tc('longLiq')} />
        <Swatch c={C_SHORT_LIQ} label={tc('shortLiq')} />
      </div>

      {/* hover readout / mark line */}
      <div className="tm-mono" style={{ fontSize: 10, color: 'var(--tm-ink-2)', minHeight: 14, marginBottom: 2 }}>
        {hv ? (
          <span>
            <b>{fmtPx(hv.px)}</b> · {tc('costWord')} <span style={{ color: C_LONG_COST }}>{fmtUsd(hv.longCost)}</span>/<span style={{ color: C_SHORT_COST }}>{fmtUsd(hv.shortCost)}</span>
            {' · '}{tc('liqWord')} <span style={{ color: C_LONG_LIQ }}>{fmtUsd(hv.longLiq)}</span>/<span style={{ color: C_SHORT_LIQ }}>{fmtUsd(hv.shortLiq)}</span>
          </span>
        ) : (
          <span className="tm-sc">
            {tc('mark')} <b style={{ color: 'var(--tm-red)' }}>{view.mark ? fmtPx(view.mark) : '—'}</b>
            {meta
              ? ' · ' +
                tc('metaLine', {
                  days: meta.lookbackDays,
                  tf: meta.timeframe,
                  bins: meta.binCount,
                  calibration: meta.oiCalibrated
                    ? tc('oiCalibrated')
                    : tc('volumeScaled'),
                })
              : ''}
          </span>
        )}
      </div>

      {!view.rows.length ? (
        <div className="tm-sc" style={{ padding: '16px 0' }}>{tc('noDataInRange')}</div>
      ) : (
        <div>
          <div ref={scrollRef} style={{ maxHeight: height, overflowY: 'auto' }}>
            {view.rows.map((r, i) => {
              const isMark = i === markRowIdx
              const lcW = (r.longCost / view.maxSide) * 100
              const llW = (r.longLiq / view.maxSide) * 100
              const scW = (r.shortCost / view.maxSide) * 100
              const slW = (r.shortLiq / view.maxSide) * 100
              const showLabel = i % 4 === 0 || isMark
              return (
                <div
                  key={i}
                  ref={isMark ? markRef : undefined}
                  onMouseEnter={() => setHover(i)}
                  onMouseLeave={() => setHover(null)}
                  style={{
                    display: 'grid',
                    gridTemplateColumns: '52px 1fr 1fr',
                    alignItems: 'center',
                    height: rowH,
                    background: hover === i ? 'rgba(25,36,52,0.05)' : 'transparent',
                    borderTop: isMark ? '1px solid var(--tm-red)' : 'none',
                  }}
                >
                  <span style={{ fontSize: 9, textAlign: 'right', paddingRight: 6, color: isMark ? 'var(--tm-red)' : 'var(--tm-muted)', fontWeight: isMark ? 700 : 400 }}>
                    {showLabel ? fmtPx(r.px) : ''}
                  </span>
                  {/* short side — bars anchored at center, extend left (cost nearest center) */}
                  <div style={{ position: 'relative', height: '100%', display: 'flex', justifyContent: 'flex-end' }}>
                    <div style={{ width: `${slW}%`, background: C_SHORT_LIQ, opacity: 0.85 }} />
                    <div style={{ width: `${scW}%`, background: C_SHORT_COST }} />
                  </div>
                  {/* long side — bars from center, extend right (cost nearest center) */}
                  <div style={{ position: 'relative', height: '100%', display: 'flex', justifyContent: 'flex-start' }}>
                    <div style={{ width: `${lcW}%`, background: C_LONG_COST }} />
                    <div style={{ width: `${llW}%`, background: C_LONG_LIQ, opacity: 0.85 }} />
                  </div>
                </div>
              )
            })}
          </div>
          {/* totals footer */}
          <div className="tm-sc" style={{ display: 'flex', gap: 10, marginTop: 4, fontSize: 9, flexWrap: 'wrap' }}>
            <span>{tc('costWord')} <span style={{ color: C_LONG_COST }}>{fmtUsd(view.totals.lc)}</span>/<span style={{ color: C_SHORT_COST }}>{fmtUsd(view.totals.sc)}</span></span>
            <span>{tc('liqWord')} <span style={{ color: C_LONG_LIQ }}>{fmtUsd(view.totals.ll)}</span>/<span style={{ color: C_SHORT_LIQ }}>{fmtUsd(view.totals.sl)}</span></span>
          </div>
        </div>
      )}
    </div>
  )
}

function Swatch({ c, label }: { c: string; label: string }) {
  return (
    <span style={{ display: 'inline-flex', alignItems: 'center', gap: 3 }}>
      <span style={{ width: 8, height: 8, background: c, display: 'inline-block' }} />
      {label}
    </span>
  )
}

export default LiquidationMap
