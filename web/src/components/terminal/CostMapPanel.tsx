import { useEffect, useMemo, useState } from 'react'
import useSWR from 'swr'
import { api } from '../../lib/api'
import { formatRequestError } from '../../lib/requestErrors'
import { CostMapSignals, EstimateBadge } from './CostMapSignals'
import { LiquidationMap } from './LiquidationMap'
import { synthesizeDemoCostMap } from './demoCostMap'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'

/**
 * CostMapPanel owns the data for the terminal cost/liquidation map
 * (P10): the local backend estimate from GET /api/market/costmap
 * (5-minute SWR cadence aligned with the server cache, no error retry),
 * or — in showcase mode — the clearly separated demo synthesizer. It
 * lays out the price ladder (LiquidationMap) beside the derived
 * structure signals (CostMapSignals).
 *
 * Display only: nothing here feeds execution. All values are model
 * estimates, badged 「估算模型」.
 */

interface CostMapPanelProps {
  symbol: string
  /** selectable symbols (base labels); when more than one is given the
   * header symbol becomes a dropdown. The dashboard-derived symbol stays
   * the default until the user picks another (P34). */
  symbolOptions?: string[]
  /** fixed height of the scrollable ladder (px) */
  height?: number
  /** showcase mode — synthetic payload, no backend call */
  demo?: boolean
}

export function CostMapPanel({ symbol, symbolOptions, height = 370, demo = false }: CostMapPanelProps) {
  const { language } = useLanguage()
  const tc = (key: string, params?: Record<string, string | number>) =>
    t(`p14.cost.${key}`, language, params)
  // The panel used to be a prisoner of the dashboard's derived symbol
  // (first position → first candidate → SP500 fallback) with no way to
  // look at any other coin. An explicit user pick wins over the derived
  // default; without a pick the derived symbol rules as before.
  const [picked, setPicked] = useState<string | null>(null)
  const effectiveSymbol = picked ?? symbol
  const { data, error, isLoading } = useSWR(
    effectiveSymbol && !demo ? ['costmap', effectiveSymbol] : null,
    () => api.getCostMap(effectiveSymbol),
    {
      refreshInterval: 300000,
      revalidateOnFocus: false,
      revalidateOnReconnect: false,
      shouldRetryOnError: false,
      keepPreviousData: false,
    },
  )

  // demo mode: slow ticker so the synthetic map gently breathes
  const [demoFrame, setDemoFrame] = useState(0)
  useEffect(() => {
    if (!demo) return
    const id = setInterval(() => setDemoFrame((f) => f + 1), 420)
    return () => clearInterval(id)
  }, [demo])
  const demoData = useMemo(
    () => (demo ? synthesizeDemoCostMap(effectiveSymbol, demoFrame) : null),
    [demo, effectiveSymbol, demoFrame],
  )

  const payload = demo ? demoData : data
  const notSupported = !demo && !!data?.notSupported
  const hasBins = !!payload && payload.bins.length > 0
  const dispSymbol = payload?.symbol || effectiveSymbol

  return (
    <div style={{ fontFamily: 'var(--tm-mono)' }}>
      <div style={{ display: 'flex', alignItems: 'baseline', gap: 8, marginBottom: 3 }}>
        <span className="tm-px" style={{ fontSize: 11 }}>{tc('title')}</span>
        {symbolOptions && symbolOptions.length > 1 ? (
          <select
            aria-label={tc('title')}
            value={effectiveSymbol}
            onChange={(e) => setPicked(e.target.value)}
            className="tm-sc"
            style={{
              background: 'transparent',
              border: '1px solid rgba(127,140,160,0.35)',
              borderRadius: 4,
              padding: '1px 4px',
              color: 'var(--tm-ink)',
              font: 'inherit',
              cursor: 'pointer',
            }}
          >
            {symbolOptions.map((s) => (
              <option key={s} value={s}>{s}</option>
            ))}
          </select>
        ) : (
          <span className="tm-sc">{dispSymbol}</span>
        )}
        {demo ? (
          <span className="tm-sc" style={{ fontWeight: 700 }}>{tc('demo')}</span>
        ) : hasBins ? (
          <EstimateBadge />
        ) : null}
        <span
          className="tm-sc"
          style={{ marginLeft: 'auto', color: hasBins ? 'var(--tm-up)' : 'var(--tm-muted)' }}
        >
          {demo ? tc('demoDot') : error ? tc('unavailableDot') : hasBins ? tc('liveDot') : isLoading ? tc('syncDot') : '○ —'}
        </span>
      </div>

      {error && !demo ? (
        <div role="alert" className="tm-error" style={{ padding: '16px 0' }}>
          {tc('unavailableFor', {
            symbol: effectiveSymbol,
            error: formatRequestError(error, language),
          })}
        </div>
      ) : notSupported ? (
        <div className="tm-sc" style={{ padding: '16px 0', lineHeight: 1.6 }}>
          {tc('noDerivatives', { symbol: dispSymbol })}
        </div>
      ) : !payload ? (
        <div className="tm-sc" style={{ padding: '16px 0' }}>{tc('loading')}</div>
      ) : (
        <div style={{ display: 'flex', gap: 10, flexWrap: 'wrap' }}>
          <div style={{ flex: '1 1 210px', minWidth: 0 }}>
            <LiquidationMap data={payload} height={height} />
          </div>
          {hasBins && (
            <div
              style={{
                flex: '0 1 235px',
                minWidth: 200,
                borderLeft: '1px solid var(--tm-border, rgba(127,140,160,0.18))',
                paddingLeft: 10,
              }}
            >
              <CostMapSignals data={payload} />
            </div>
          )}
        </div>
      )}
    </div>
  )
}

export default CostMapPanel
