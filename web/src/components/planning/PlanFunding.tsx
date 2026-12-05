import type { Plan } from '../../lib/planning'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'

const money = (value: number) =>
  value.toLocaleString('en-US', {
    minimumFractionDigits: 2,
    maximumFractionDigits: 2,
  })

export function planNotional(plan: Plan) {
  return plan.orders?.length
    ? plan.orders.reduce(
        (sum, order) => sum + Number(order.price) * Number(order.quantity),
        0
      )
    : Number(plan.idea.entry) * Number(plan.quantity)
}

export function PlanFunding({
  plan,
  compact = false,
}: {
  plan: Plan
  compact?: boolean
}) {
  const { language } = useLanguage()
  const tp = (key: string, params?: Record<string, string | number>) =>
    t('p14.plan.' + key, language, params)
  const notional = planNotional(plan)
  const leverage = plan.constraints.leverage || 1
  const margin = notional / leverage
  const quote = plan.snapshot.quote_asset
  const available = Number(plan.constraints.available_margin)
  if (compact)
    return (
      <div className="frontier-funding-compact">
        <span>
          {tp('fundPositionValue')} <b>{leverage}x</b>
        </span>
        <strong>
          {money(notional)} <small>{quote}</small>
        </strong>
        <small>
          {tp('fundEstMargin')} {money(margin)} {quote}
        </small>
        {plan.constraints.planning_only && (
          <small>{tp('fundEquityPreview')}</small>
        )}
        {plan.constraints.entry_policy === 'ai500_trend_long' && (
          <small>{tp('fundAiLongOnly')}</small>
        )}
      </div>
    )
  return (
    <section className="frontier-funding" aria-label={tp('fundAria')}>
      <div className="frontier-funding-equation">
        <div>
          <span>{tp('fundEstMargin')}</span>
          <strong>
            {money(margin)} <small>{quote}</small>
          </strong>
        </div>
        <span aria-hidden="true">×</span>
        <div>
          <span>{tp('fundLeverage')}</span>
          <strong>{leverage}x</strong>
        </div>
        <span aria-hidden="true">=</span>
        <div>
          <span>{tp('fundPositionValue')}</span>
          <strong>
            {money(notional)} <small>{quote}</small>
          </strong>
        </div>
      </div>
      {plan.constraints.entry_policy === 'ai500_trend_long' && (
        <p>{tp('fundAiLongBody')}</p>
      )}
      {plan.constraints.planning_only ? (
        <p>{tp('fundPreviewBody')}</p>
      ) : Number.isFinite(available) && available > 0 ? (
        <p>
          {tp('fundAvailableBody', {
            amount: money(available),
            quote,
            pct: money((margin / available) * 100),
          })}
        </p>
      ) : (
        <p>{tp('fundSavedBody')}</p>
      )}
      {plan.sizing_limit === 'liquidity' && (
        <p className="stop-text">{tp('fundLiquidityNote')}</p>
      )}
      {plan.sizing_limit === 'risk' && (
        <p>{tp('fundRiskNote')}</p>
      )}
    </section>
  )
}
