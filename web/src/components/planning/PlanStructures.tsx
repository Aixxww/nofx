import type { Plan } from '../../lib/planning'
import { validationSummary } from '../../lib/planningPresentation'
import { structureName } from './PlanningActivity'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'
import { PlanFunding } from './PlanFunding'
export interface PlanCheck {
  id: string
  kind: string
  name: string
  status: string
  reason?: string
  plan_id?: string
}
export function PlanStructures({
  checks,
  plans,
  busy,
  selected,
  onSelect,
  onReview,
  reviewDisabled = false,
  connected = true,
  now = 0,
  showAllTypes = true,
}: {
  checks: PlanCheck[]
  plans: Plan[]
  busy: boolean
  selected: string
  onSelect: (plan: Plan) => void
  onReview?: (plan: Plan) => void
  reviewDisabled?: boolean
  connected?: boolean
  showAllTypes?: boolean
  now?: number
}) {
  const { language } = useLanguage()
  const tp = (key: string, params?: Record<string, string | number>) =>
    t('p14.plan.' + key, language, params)
  const price = (value: string) =>
    Number(value).toLocaleString('en-US', { maximumFractionDigits: 8 })
  const money = (value: string) =>
    Number(value).toLocaleString('en-US', {
      maximumFractionDigits: Math.abs(Number(value)) < 0.01 ? 4 : 2,
    })
  if (!checks.length && !plans.length && !busy) return null
  return (
    <section
      className="planning-structures"
      aria-label={tp('stAria')}
    >
      {['market', 'limit', 'ladder', 'twap']
        .filter(
          (kind) =>
            showAllTypes ||
            checks.some((check) => check.kind === kind) ||
            plans.some((plan) => plan.idea.execution.kind === kind)
        )
        .map((kind) => {
          const plan = plans.find((p) => p.idea.execution.kind === kind)
          const stale = plan ? Date.parse(plan.expires) <= now : false
          const check = checks.filter((row) => row.kind === kind).slice(-1)[0]
          return (
            <article
              key={kind}
              data-empty={!plan}
              className={plan?.id === selected ? 'selected' : ''}
            >
              <header>
                <strong>{structureName(kind, language)}</strong>
                <span
                  className={
                    plan
                      ? stale
                        ? 'frontier-draft-stale'
                        : 'target-text'
                      : check?.status === 'rejected'
                        ? 'stop-text'
                        : ''
                  }
                >
                  {plan
                    ? stale
                      ? tp('stRefreshBefore')
                      : tp('stValidated')
                    : check?.status === 'deferred'
                      ? tp('stWaitEntry')
                      : check?.status === 'rejected'
                        ? tp('stNotFeasible')
                        : busy
                          ? tp('stEvaluating')
                          : tp('stNotProposed')}
                </span>
              </header>
              {plan ? (
                <>
                  <b>{plan.idea.name}</b>
                  <span
                    className={`frontier-plan-side ${plan.idea.side === 'long' ? 'target-text' : 'stop-text'}`}
                  >
                    {plan.idea.side === 'long'
                      ? t('p14.term.longWord', language)
                      : t('p14.term.shortWord', language)}{' '}
                    ·{' '}
                    {plan.snapshot.symbol}
                  </span>
                  <p>
                    {plan.orders.length}{' '}
                    {kind === 'twap'
                      ? tp('stTimedSlices')
                      : kind === 'ladder'
                        ? tp('stPriceLevels')
                        : tp('stEntryWord')}{' '}
                    · {tp('stNetRR', { rr: Number(plan.reward_risk).toFixed(2) })}
                  </p>
                  <dl className="frontier-plan-levels">
                    <div>
                      <dt>{kind === 'market' ? tp('stEstEntry') : tp('stEntry')}</dt>
                      <dd>{price(plan.idea.entry)}</dd>
                    </div>
                    <div>
                      <dt>{tp('stStop')}</dt>
                      <dd className="stop-text">{price(plan.idea.stop)}</dd>
                    </div>
                    <div>
                      <dt>{tp('stTarget')}</dt>
                      <dd className="target-text">{price(plan.idea.target)}</dd>
                    </div>
                  </dl>
                  <p>
                    {kind === 'market'
                      ? tp('stMarketBody')
                      : kind === 'twap'
                        ? tp('stTwapBody', {
                            count: plan.orders.length,
                            seconds: plan.idea.execution.interval_seconds || 0,
                          })
                        : kind === 'ladder'
                          ? tp('stLadderBody')
                          : tp('stLimitBody')}
                  </p>
                  {!connected && (
                    <div className="frontier-illustrative">
                      {tp('stIllustrative')}
                    </div>
                  )}
                  <PlanFunding plan={plan} compact />
                  <div className="frontier-plan-outcomes">
                    <span>
                      {tp('stPlannedLoss')}{' '}
                      <b className="stop-text">−{money(plan.risk)}</b>
                    </span>
                    <span>
                      {tp('stTargetReturn')}{' '}
                      <b className="target-text">+{money(plan.reward)}</b>
                    </span>
                    <small>{tp('stCostsIncluded', { quote: plan.snapshot.quote_asset })}</small>
                  </div>
                  <div className="frontier-plan-actions">
                    <button
                      onClick={() => onSelect(plan)}
                      aria-label={tp('stViewAria', { name: plan.idea.name })}
                    >
                      {plan.id === selected ? tp('stOnChart') : tp('stViewChart')}
                    </button>
                    {onReview && (
                      <button
                        className="planning-primary"
                        disabled={reviewDisabled}
                        onClick={() => onReview(plan)}
                        aria-label={tp('stReviewAria', { name: structureName(kind, language) || '' })}
                      >
                        {!connected
                          ? tp('stConnectTrade')
                          : stale
                            ? tp('stRefreshReview')
                            : tp('stReviewOrder')}
                      </button>
                    )}
                  </div>
                </>
              ) : (
                <p>
                  {(check?.reason ? validationSummary(check.reason, language) : '') ||
                    (busy ? tp('stReading') : tp('stNoCandidate'))}
                </p>
              )}
            </article>
          )
        })}
    </section>
  )
}
