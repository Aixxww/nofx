import { useEffect, useState } from 'react'
import { planningAPI } from '../../lib/planning'
import { formatRequestError } from '../../lib/requestErrors'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'

// Per-coin flow section (P11). Mirrors the backend CoinFlowData shape:
// three provenance layers that must stay visually distinct — official
// exchange statistics, order flow computed from official kline fields,
// and size-bucket flow estimated from the trade stream. Size tiers are
// labeled by trade size only （小单/中单/大单）; they carry no account
// identity and are never presented as institution/retail flow.
export interface CoinFlow {
  symbol: string
  official?: {
    exchange: string
    provenance: string
    ts: number
    open_interest?: number
    open_interest_value?: number
    global_ls_account?: number
    top_ls_account?: number
    top_ls_position?: number
    taker_ls_ratio?: number
  }[]
  order_flow?: {
    provenance: string
    net_flow_quote?: Record<string, number>
    cvd_quote?: number
    cvd_slope_per_hour?: number
    ts: number
  }
  size_buckets?: {
    provenance: string
    ts: number
    complete: boolean
    quote_volume?: number
    taker_buy_quote?: number
    net_small?: number
    net_mid?: number
    net_large?: number
  }
}

const money = (v?: number) =>
  v === undefined
    ? '—'
    : (v < 0 ? '−' : '+') +
      Math.abs(v).toLocaleString('en-US', { maximumFractionDigits: 0 }) +
      ' USDT'
const ratio = (v?: number) => (v === undefined ? '—' : v.toFixed(3))
const plain = (v?: number) =>
  v === undefined
    ? '—'
    : v.toLocaleString('en-US', { maximumFractionDigits: 2 })
const clock = (ts: number) =>
  new Date(ts * 1000).toLocaleTimeString('en-US', { hour12: false })

export function PlanningCoinFlow({
  venue,
  symbol,
}: {
  venue: string
  symbol: string
}) {
  const { language } = useLanguage()
  const tp = (key: string, params?: Record<string, string | number>) =>
    t('p14.plan.' + key, language, params)
  const [flow, setFlow] = useState<CoinFlow | null>(null)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(false)
  useEffect(() => {
    if (venue !== 'binance' || !symbol) {
      setFlow(null)
      return
    }
    let current = true
    setLoading(true)
    setError('')
    planningAPI<CoinFlow>('coin-flow?symbol=' + encodeURIComponent(symbol))
      .then((v) => {
        if (current) setFlow(v)
      })
      .catch((e) => {
        if (current) setError(formatRequestError(e, language))
      })
      .finally(() => {
        if (current) setLoading(false)
      })
    return () => {
      current = false
    }
  }, [venue, symbol, language])
  if (venue !== 'binance' || !symbol) return null
  const hasData =
    flow &&
    ((flow.official && flow.official.length > 0) ||
      flow.order_flow ||
      flow.size_buckets)
  return (
    <section className="planning-coin-flow" aria-label={tp('flowAria')}>
      <div>
        <b>{tp('flowTitle', { base: symbol.replace(/USDT$/, '') })}</b>
        <small>{tp('flowSubtitle')}</small>
      </div>
      {loading && <p role="status">{tp('flowLoading')}</p>}
      {error && <p role="alert">{error}</p>}
      {!loading && !error && !hasData && (
        <p>
          <small>{tp('flowEmpty')}</small>
        </p>
      )}
      {!loading && !error && flow && hasData && (
        <div className="planning-coin-flow-grid">
          {flow.official && flow.official.length > 0 && (
            <div className="planning-coin-flow-block">
              <h4>
                {tp('flowOfficial')} <span>{tp('flowOfficialTag')}</span>
              </h4>
              {flow.official.map((o) => (
                <dl key={o.exchange}>
                  <div>
                    <dt>
                      {tp('flowLsAccount', {
                        venue: o.exchange === 'okx' ? 'OKX' : 'Binance',
                      })}
                    </dt>
                    <dd>{ratio(o.global_ls_account)}</dd>
                  </div>
                  <div>
                    <dt>{tp('flowLsTop')}</dt>
                    <dd>{ratio(o.top_ls_account)}</dd>
                  </div>
                  <div>
                    <dt>{tp('flowLsPos')}</dt>
                    <dd>{ratio(o.top_ls_position)}</dd>
                  </div>
                  <div>
                    <dt>{tp('flowTaker')}</dt>
                    <dd>{ratio(o.taker_ls_ratio)}</dd>
                  </div>
                  <div>
                    <dt>{tp('flowOi')}</dt>
                    <dd>{plain(o.open_interest_value)}</dd>
                  </div>
                  <small>{tp('flowAsOf', { time: clock(o.ts) })}</small>
                </dl>
              ))}
            </div>
          )}
          {flow.order_flow && (
            <div className="planning-coin-flow-block">
              <h4>
                {tp('flowComputed')} <span>{tp('flowComputedTag')}</span>
              </h4>
              <dl>
                <div>
                  <dt>{tp('flowNet5m')}</dt>
                  <dd>{money(flow.order_flow.net_flow_quote?.['5m'])}</dd>
                </div>
                <div>
                  <dt>{tp('flowNet1h')}</dt>
                  <dd>{money(flow.order_flow.net_flow_quote?.['1h'])}</dd>
                </div>
                <div>
                  <dt>{tp('flowNet4h')}</dt>
                  <dd>{money(flow.order_flow.net_flow_quote?.['4h'])}</dd>
                </div>
                <div>
                  <dt>{tp('flowCvd')}</dt>
                  <dd>{money(flow.order_flow.cvd_quote)}</dd>
                </div>
                <div>
                  <dt>{tp('flowCvdSlope')}</dt>
                  <dd>{money(flow.order_flow.cvd_slope_per_hour)}</dd>
                </div>
                <small>{tp('flowAsOf', { time: clock(flow.order_flow.ts) })}</small>
              </dl>
            </div>
          )}
          {flow.size_buckets && (
            <div className="planning-coin-flow-block">
              <h4>
                {tp('flowEstimate')} <span>{tp('flowEstimateTag')}</span>
              </h4>
              <dl>
                <div>
                  <dt>{tp('flowNetSmall')}</dt>
                  <dd>{money(flow.size_buckets.net_small)}</dd>
                </div>
                <div>
                  <dt>{tp('flowNetMid')}</dt>
                  <dd>{money(flow.size_buckets.net_mid)}</dd>
                </div>
                <div>
                  <dt>{tp('flowNetLarge')}</dt>
                  <dd>{money(flow.size_buckets.net_large)}</dd>
                </div>
                <div>
                  <dt>{tp('flowBucketVolume')}</dt>
                  <dd>{plain(flow.size_buckets.quote_volume)}</dd>
                </div>
                <small>
                  {tp('flowBucketLine', {
                    time: clock(flow.size_buckets.ts),
                    state: flow.size_buckets.complete
                      ? tp('flowBucketFull')
                      : tp('flowBucketPartial'),
                  })}
                </small>
              </dl>
            </div>
          )}
        </div>
      )}
    </section>
  )
}
