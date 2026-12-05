import type { Plan } from '../../lib/planning'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'

const number = (value: string) =>
  Number(value).toLocaleString('en-US', { maximumFractionDigits: 8 })
export function ExecutionSchedule({ plan }: { plan: Plan }) {
  const { language } = useLanguage()
  const tp = (key: string, params?: Record<string, string | number>) =>
    t('p14.plan.' + key, language, params)
  const kind = plan.idea.execution.kind
  if (kind === 'market' || kind === 'limit' || !plan.orders.length) return null
  const timed = kind === 'twap'
  const total = Number(plan.quantity)
  return (
    <section
      className="planning-execution-band"
      aria-label={timed ? tp('scTwapAria') : tp('scLadderAria')}
    >
      <header>
        <div>
          <strong>
            {timed ? tp('scTwapTitle') : tp('scLadderTitle')}
          </strong>
          <span>
            {tp('scChildOrders', {
              count: plan.orders.length,
              shared: timed ? tp('scSharedLimit') : tp('scSharedRisk'),
            })}
          </span>
        </div>
        <small>{tp('scPreviewNote')}</small>
      </header>
      <ol className="planning-execution-steps">
        {plan.orders.map((order) => (
          <li key={order.index}>
            <span className="planning-step-dot">{order.index}</span>
            <div>
              <b>
                {timed
                  ? `T+${order.offset_seconds}s`
                  : tp('scLimitWord', { price: number(order.price) })}
              </b>
              <span>
                {number(order.quantity)} {plan.snapshot.base_asset}{' '}
                <small>
                  ·{' '}
                  {total > 0
                    ? ((Number(order.quantity) / total) * 100).toFixed(0)
                    : '0'}
                  %
                </small>
              </span>
              <small>
                {timed
                  ? tp('scLimitWord', { price: number(order.price) })
                  : tp('scPlacedTogether')}
              </small>
            </div>
          </li>
        ))}
      </ol>
      <p>
        {timed ? tp('scTwapBody') : tp('scLadderBody')}
      </p>
    </section>
  )
}
