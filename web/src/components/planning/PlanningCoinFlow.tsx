import { useEffect, useState } from 'react'
import { planningAPI } from '../../lib/planning'
import { formatRequestError } from '../../lib/requestErrors'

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
        if (current) setError(formatRequestError(e, 'en'))
      })
      .finally(() => {
        if (current) setLoading(false)
      })
    return () => {
      current = false
    }
  }, [venue, symbol])
  if (venue !== 'binance' || !symbol) return null
  const hasData =
    flow &&
    ((flow.official && flow.official.length > 0) ||
      flow.order_flow ||
      flow.size_buckets)
  return (
    <section className="planning-coin-flow" aria-label="Coin flow data">
      <div>
        <b>资金流 · {symbol.replace(/USDT$/, '')}</b>
        <small>
          Local flow stack · official statistics, computed order flow and
          size-bucket estimates are labeled separately
        </small>
      </div>
      {loading && <p role="status">Loading flow data…</p>}
      {error && <p role="alert">{error}</p>}
      {!loading && !error && !hasData && (
        <p>
          <small>
            暂无资金流数据 — 快照积累中（官方统计每 5 分钟归档一轮）。
          </small>
        </p>
      )}
      {!loading && !error && flow && hasData && (
        <div className="planning-coin-flow-grid">
          {flow.official && flow.official.length > 0 && (
            <div className="planning-coin-flow-block">
              <h4>
                官方统计 <span>official · 交易所发布</span>
              </h4>
              {flow.official.map((o) => (
                <dl key={o.exchange}>
                  <div>
                    <dt>{o.exchange === 'okx' ? 'OKX' : 'Binance'} 多空账户比（全员）</dt>
                    <dd>{ratio(o.global_ls_account)}</dd>
                  </div>
                  <div>
                    <dt>多空账户比（大户）</dt>
                    <dd>{ratio(o.top_ls_account)}</dd>
                  </div>
                  <div>
                    <dt>大户持仓多空比</dt>
                    <dd>{ratio(o.top_ls_position)}</dd>
                  </div>
                  <div>
                    <dt>主动买卖比</dt>
                    <dd>{ratio(o.taker_ls_ratio)}</dd>
                  </div>
                  <div>
                    <dt>未平仓量（USDT)</dt>
                    <dd>{plain(o.open_interest_value)}</dd>
                  </div>
                  <small>as of {clock(o.ts)}</small>
                </dl>
              ))}
            </div>
          )}
          {flow.order_flow && (
            <div className="planning-coin-flow-block">
              <h4>
                计算值 <span>computed · 由官方 K 线字段推导</span>
              </h4>
              <dl>
                <div>
                  <dt>主动净流 5m</dt>
                  <dd>{money(flow.order_flow.net_flow_quote?.['5m'])}</dd>
                </div>
                <div>
                  <dt>主动净流 1h</dt>
                  <dd>{money(flow.order_flow.net_flow_quote?.['1h'])}</dd>
                </div>
                <div>
                  <dt>主动净流 4h</dt>
                  <dd>{money(flow.order_flow.net_flow_quote?.['4h'])}</dd>
                </div>
                <div>
                  <dt>CVD（累计净流）</dt>
                  <dd>{money(flow.order_flow.cvd_quote)}</dd>
                </div>
                <div>
                  <dt>CVD 斜率（/小时）</dt>
                  <dd>{money(flow.order_flow.cvd_slope_per_hour)}</dd>
                </div>
                <small>as of {clock(flow.order_flow.ts)}</small>
              </dl>
            </div>
          )}
          {flow.size_buckets && (
            <div className="planning-coin-flow-block">
              <h4>
                估算 <span>estimate · 按单笔成交额分档</span>
              </h4>
              <dl>
                <div>
                  <dt>小单净流（&lt;$10k）</dt>
                  <dd>{money(flow.size_buckets.net_small)}</dd>
                </div>
                <div>
                  <dt>中单净流（$10k–$100k）</dt>
                  <dd>{money(flow.size_buckets.net_mid)}</dd>
                </div>
                <div>
                  <dt>大单净流（&gt;$100k）</dt>
                  <dd>{money(flow.size_buckets.net_large)}</dd>
                </div>
                <div>
                  <dt>该 5 分钟成交额</dt>
                  <dd>{plain(flow.size_buckets.quote_volume)}</dd>
                </div>
                <small>
                  bucket {clock(flow.size_buckets.ts)} ·{' '}
                  {flow.size_buckets.complete
                    ? 'stream covered the full bucket'
                    : 'partial bucket — stream gap inside the window'}
                </small>
              </dl>
            </div>
          )}
        </div>
      )}
    </section>
  )
}
