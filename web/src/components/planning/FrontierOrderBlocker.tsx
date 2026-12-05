import type { LiveRun } from '../../lib/planning'
import type { AccountObservation } from '../../lib/frontierWorkspace'
import { nativeMarket } from '../../lib/frontierAccount'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'

export function FrontierOrderBlocker({
  run,
  now,
  observation,
  checkError,
  busy,
  onCheck,
  onView,
  onRevoke,
  onAccount,
}: {
  run: LiveRun
  now: number
  observation?: AccountObservation | null
  checkError?: string
  busy: boolean
  onCheck: () => void
  onView: () => void
  onRevoke: () => void
  onAccount?: () => void
}) {
  const { language } = useLanguage()
  const tp = (key: string, params?: Record<string, string | number>) =>
    t('p14.plan.' + key, language, params)
  const venue = run.plan.snapshot.venue
  const symbol = run.plan.snapshot.symbol
  const fresh =
    observation?.accountID === run.exchange_id &&
    Math.abs(now - observation.checkedAt) < 30000
  const position = fresh
    ? observation.positions.find(
        (p) => nativeMarket(p.symbol, venue) === nativeMarket(symbol, venue)
      )
    : undefined
  const approved = run.state === 'approved'
  const active = ['starting', 'running', 'stopping'].includes(run.state)
  const needsCheck = !active && !approved
  const title = position
    ? tp('blPositionOpen', {
        symbol,
        side:
          position.side === 'long'
            ? t('p14.term.longWord', language)
            : t('p14.term.shortWord', language),
        lev: position.leverage,
      })
    : approved
      ? tp('blNotSubmitted', { symbol })
      : active
        ? run.state === 'stopping'
          ? tp('blStopping')
          : tp('blInProgress')
        : fresh
          ? tp('blNoPosition', { symbol })
          : tp('blNeedsVerify', { symbol })
  const detail = position
    ? tp('blPositionDetail', {
        amount: (position.quantity * position.mark).toLocaleString('en-US', {
          maximumFractionDigits: 2,
        }),
        quote: run.plan.snapshot.quote_asset,
      })
    : approved
      ? tp('blApprovedDetail')
      : active
        ? tp('blActiveDetail')
        : fresh
          ? tp('blFreshDetail')
          : tp('blUnverifiedDetail')
  return (
    <section
      className={`frontier-order-blocker ${(position && run.state !== 'needs_attention') || active ? 'is-active' : ''}`}
      aria-label={tp('blAria')}
    >
      <div>
        <strong>{title}</strong>
        <p>{detail}</p>
        {position && run.state === 'needs_attention' && (
          <small>{tp('blExitNote')}</small>
        )}
        {checkError && <p role="alert">{checkError}</p>}
      </div>
      <div className="frontier-blocker-actions">
        {position ? (
          <button onClick={onAccount}>{tp('blViewPosition')}</button>
        ) : (
          <button disabled={busy} onClick={onView}>
            {tp('blViewTrade')}
          </button>
        )}
        {needsCheck && (
          <button disabled={busy} onClick={onCheck}>
            {tp('blVerify')}
          </button>
        )}
        {approved && (
          <button disabled={busy} onClick={onRevoke}>
            {tp('blCancelApproval')}
          </button>
        )}
      </div>
    </section>
  )
}
