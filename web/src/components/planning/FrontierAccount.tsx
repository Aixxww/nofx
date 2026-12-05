import { apiKeyVenues, venueName } from '../../lib/frontierAccounts'
import { useCallback, useEffect, useRef, useState } from 'react'
import { api } from '../../lib/api'
import { getAuthHeaders, handleJSONResponse } from '../../lib/api/helpers'
import {
  planningAPI,
  CloseNotSubmittedError,
  type LiveRun,
  type PlanningState,
} from '../../lib/planning'
import {
  accountPositions,
  closeAccountPosition,
  positionDecimal,
  nativeMarket,
  type AccountPosition,
} from '../../lib/frontierAccount'
import { accountLabel } from '../../lib/frontierAccounts'
import type { Exchange } from '../../types'
import type { AccountObservation } from '../../lib/frontierWorkspace'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'

interface OpenOrder {
  order_id: string
  symbol: string
  side: string
  type: string
  price: number
  stop_price: number
  quantity: number
  status: string
}
const format = (value: number | string) =>
  Number(value).toLocaleString('en-US', { maximumFractionDigits: 8 })
const amount = (value: number, unavailable = 'Unavailable') =>
  Number.isFinite(value)
    ? value.toLocaleString('en-US', {
        minimumFractionDigits: 2,
        maximumFractionDigits:
          Math.abs(value) > 0 && Math.abs(value) < 0.01 ? 4 : 2,
      })
    : unavailable
const exchangeURL = (venue: string) =>
  venue === 'hyperliquid'
    ? 'https://app.hyperliquid.xyz/'
    : venue === 'okx'
      ? 'https://www.okx.com/trade-swap/btc-usdt-swap'
      : 'https://www.binance.com/en/futures' 
const liveStates = new Set([
  'starting',
  'running',
  'position_open',
  'stopping',
  'needs_attention',
  'approved',
])

export function FrontierAccount({
  account,
  accounts,
  venue,
  symbol,
  runs,
  busy,
  onView,
  onManual,
  onBusy,
  onRefresh,
  onCheck,
  onObserve,
}: {
  account?: Exchange
  accounts: Exchange[]
  venue: string
  symbol: string
  runs: LiveRun[]
  busy: boolean
  onView: (run: LiveRun) => void
  onManual: (side: 'long' | 'short') => void
  onBusy: (value: boolean) => void
  onRefresh: () => Promise<void>
  onCheck?: (run: LiveRun) => Promise<void>
  onObserve?: (snapshot: AccountObservation | null) => void
}) {
  const { language } = useLanguage()
  const ta = (key: string, params?: Record<string, string | number>) =>
    t('p14.acct.' + key, language, params)
  const sideWord = (side: string) =>
    side === 'long'
      ? t('p14.term.longWord', language)
      : t('p14.term.shortWord', language)
  const [snapshot, setSnapshot] = useState<{
    accountID: string
    positions: AccountPosition[]
    at: string
  } | null>(null)
  const [orders, setOrders] = useState<{
    accountID: string
    symbol: string
    rows: OpenOrder[]
  } | null>(null)
  const [loading, setLoading] = useState(false),
    [error, setError] = useState(''),
    [orderError, setOrderError] = useState('')
  const [binding, setBinding] = useState<{
    id: string
    accountID: string
    running: boolean
  } | null>(null)
  const [confirm, setConfirm] = useState<AccountPosition | null>(null),
    [notice, setNotice] = useState('')
  const [attempted, setAttempted] = useState<Set<string>>(new Set())
  const attemptLatch = useRef(new Set<string>())
  const generation = useRef(0),
    inFlight = useRef(false)
  const accountID = account?.id || ''
  const refresh = useCallback(async () => {
    if (!accountID || inFlight.current) return
    const version = generation.current
    inFlight.current = true
    setLoading(true)
    try {
      const traders = (await api.getTraders(true)).filter(
        (t) => t.exchange_id === accountID
      )
      const traderID = traders[0]?.trader_id
      if (version !== generation.current) return
      setBinding(
        traderID
          ? {
              id: traderID,
              accountID,
              running: traders.some((t) => t.is_running),
            }
          : null
      )
      const values = accountPositions(
        await api.getPositions(undefined, true, accountID)
      )
      if (version !== generation.current) return
      setSnapshot({
        accountID,
        positions: values,
        at: new Date().toISOString(),
      })
      for (const attempt of attemptLatch.current) {
        if (
          attempt.startsWith(accountID + '/') &&
          !values.some(
            (p) => attempt === accountID + '/' + p.symbol + '/' + p.side
          )
        )
          attemptLatch.current.delete(attempt)
      }
      setAttempted(new Set(attemptLatch.current))
      setError('')
      const orderRequest = new AbortController()
      const orderDeadline = setTimeout(() => orderRequest.abort(), 30000)
      try {
        const query = new URLSearchParams({ exchange_id: accountID, symbol })
        const response = await fetch('/api/open-orders?' + query, {
          headers: getAuthHeaders(),
          signal: orderRequest.signal,
        })
        const rows = await handleJSONResponse<OpenOrder[]>(response)
        if (
          !Array.isArray(rows) ||
          rows.some(
            (o) =>
              !o ||
              typeof o.order_id !== 'string' ||
              !o.order_id ||
              typeof o.type !== 'string' ||
              !Number.isFinite(Number(o.quantity))
          )
        )
          throw new Error('Incomplete order response')
        if (version !== generation.current) return
        setOrders({ accountID, symbol, rows })
        setOrderError('')
      } catch {
        if (version === generation.current) {
          setOrders(null)
          setOrderError(ta('ordersVerifyError'))
        }
      } finally {
        clearTimeout(orderDeadline)
      }
    } catch (e) {
      if (version === generation.current)
        setError(
          e instanceof Error && /^Failed to /i.test(e.message)
            ? ta('fetchFailedGeneric')
            : e instanceof Error
              ? e.message
              : String(e)
        )
    } finally {
      if (version === generation.current) {
        setLoading(false)
        inFlight.current = false
      }
    }
  }, [accountID, symbol, language])
  useEffect(() => {
    generation.current++
    inFlight.current = false
    setSnapshot((old) => (old?.accountID === accountID ? old : null))
    setOrders(null)
    setError('')
    setBinding((old) => (old?.accountID === accountID ? old : null))
    setConfirm(null)
    setNotice('')
    let cancelled = false
    let timer: ReturnType<typeof setTimeout>
    const poll = async () => {
      if (!document.hidden) await refresh()
      if (!cancelled) timer = setTimeout(poll, 10000)
    }
    void poll()
    return () => {
      cancelled = true
      clearTimeout(timer)
      generation.current++
    }
  }, [refresh])

  const positions = snapshot?.accountID === accountID ? snapshot.positions : []
  const currentBinding = binding?.accountID === accountID ? binding : null
  const hasPosition = positions.some(
    (p) => nativeMarket(p.symbol, venue) === nativeMarket(symbol, venue)
  )
  const open =
    orders?.accountID === accountID && orders.symbol === symbol
      ? orders.rows
      : []
  const importantRuns = runs
    .filter((run) => run.exchange_id === accountID && liveStates.has(run.state))
    .sort(
      (a, b) =>
        Number(b.state === 'needs_attention') -
        Number(a.state === 'needs_attention')
    )
  const key = (p: AccountPosition) => accountID + '/' + p.symbol + '/' + p.side
  useEffect(() => {
    onObserve?.(
      !error && snapshot?.accountID === accountID
        ? {
            accountID,
            symbol,
            positions: snapshot.positions,
            orders:
              !orderError &&
              orders?.accountID === accountID &&
              orders.symbol === symbol
                ? orders.rows
                : null,
            checkedAt: Date.parse(snapshot.at),
          }
        : null
    )
  }, [accountID, symbol, snapshot, orders, error, orderError, onObserve])

  async function closePosition() {
    if (
      !confirm ||
      !accountID ||
      (!apiKeyVenues.includes(venue) && !currentBinding) ||
      busy
    )
      return
    const position = confirm,
      traderID = currentBinding?.id,
      attempt = key(position)
    if (attemptLatch.current.has(attempt)) return
    attemptLatch.current.add(attempt)
    setAttempted(new Set(attemptLatch.current))
    setConfirm(null)
    onBusy(true)
    setNotice(ta('noticeStopping'))
    let closeSent = false
    let closeMessage = ''
    try {
      const traders = await api.getTraders(true)
      if (
        !apiKeyVenues.includes(venue) &&
        !traders.some(
          (t) => t.trader_id === traderID && t.exchange_id === accountID
        )
      )
        throw new Error(ta('bindingChanged'))
      if (traders.some((t) => t.exchange_id === accountID && t.is_running))
        throw new Error(ta('stopAutopilotFirst'))
      await closeAccountPosition(accountID, venue, position, runs, {
        stop: (run) =>
          planningAPI('stop', { id: run.id, hash: run.approval_hash }),
        read: async () => (await planningAPI<PlanningState>('state')).runs,
        wait: () => new Promise((resolve) => setTimeout(resolve, 500)),
        close: async () => {
          const fresh = accountPositions(
            await api.getPositions(undefined, true, accountID)
          ).find(
            (p) => p.symbol === position.symbol && p.side === position.side
          )
          if (!fresh)
            throw new Error(ta('noLongerOpen'))
          if (
            fresh.quantity > position.quantity ||
            fresh.entry !== position.entry
          )
            throw new Error(ta('positionChanged'))
          if (apiKeyVenues.includes(venue)) {
            const quantity = positionDecimal(fresh.quantity)
            const entryPrice = positionDecimal(fresh.entry)
            closeSent = true
            const result = await planningAPI<{ message: string }>(
              'close-position',
              {
                exchange_id: accountID,
                request_id: crypto.randomUUID(),
                symbol: position.symbol,
                side: position.side,
                quantity,
                entry_price: entryPrice,
              }
            )
            closeMessage = result.message
            return result
          }
          closeSent = true
          return api.closePosition(
            traderID!,
            position.symbol,
            position.side.toUpperCase()
          )
        },
      })
      setNotice(closeMessage || ta('closeAccepted'))
    } catch (e) {
      const notSubmitted = !closeSent || e instanceof CloseNotSubmittedError
      if (notSubmitted) {
        attemptLatch.current.delete(attempt)
        setAttempted(new Set(attemptLatch.current))
      }
      setNotice(
        (e instanceof Error ? e.message : String(e)) +
          (notSubmitted ? ta('noCloseSuffix') : ta('checkExchangeSuffix'))
      )
    } finally {
      onBusy(false)
      await Promise.allSettled([refresh(), onRefresh()])
    }
  }

  return (
    <section
      className="frontier-account"
      aria-label={ta('aria')}
    >
      <header>
        <div>
          <h2>
            {ta('title')}{' '}
            <span className="frontier-count">
              {snapshot?.accountID === accountID ? positions.length : '—'}
            </span>
          </h2>
          <p>
            {account
              ? `${accountLabel(account, accounts)} · ${venueName(venue)}${account.hyperliquidWalletAddr ? ' · ' + account.hyperliquidWalletAddr.slice(0, 8) + '…' + account.hyperliquidWalletAddr.slice(-4) : ''}`
              : ta('selectAccount')}
          </p>
        </div>
        <div className="frontier-account-actions">
          {accountID && (
            <a href={exchangeURL(venue)} target="_blank" rel="noreferrer">
              {ta('openExchange')}
            </a>
          )}
          <button
            disabled={!accountID || busy || loading}
            onClick={() => void refresh()}
          >
            {loading ? ta('checking') : ta('refreshAccount')}
          </button>
          <button
            className="frontier-long"
            disabled={
              !accountID || busy || !!currentBinding?.running || hasPosition
            }
            onClick={() => onManual('long')}
          >
            {ta('buyLong')}
          </button>
          <button
            className="frontier-short"
            disabled={
              !accountID || busy || !!currentBinding?.running || hasPosition
            }
            onClick={() => onManual('short')}
          >
            {ta('sellShort')}
          </button>
        </div>
      </header>
      {currentBinding?.running && (
        <p className="frontier-notice">
          {ta('autopilotNotice')}
        </p>
      )}
      {hasPosition && (
        <small>
          {ta('hasPositionNote', { symbol })}
        </small>
      )}
      {hasPosition &&
        !error &&
        !orderError &&
        orders?.accountID === accountID &&
        orders.symbol === symbol &&
        open.length === 0 && (
          <p role="alert" className="frontier-notice">
            {ta('protectionAlert', { symbol })}{' '}
            <a href={exchangeURL(venue)} target="_blank" rel="noreferrer">
              {ta('checkProtection')}
            </a>
          </p>
        )}
      {notice && (
        <p role="status" className="frontier-notice">
          {notice}
        </p>
      )}
      {error && (
        <p role="alert" className="frontier-notice">
          {ta('positionsUnavailable', {
            error,
            suffix: snapshot ? ta('staleSuffix') : ta('noAssumptionSuffix'),
          })}
        </p>
      )}
      {accountID && (
        <>
          <div className="frontier-account-subhead">
            <span>{ta('allMarkets')}</span>
            <span>
              {snapshot?.accountID === accountID
                ? (error
                    ? ta('lastReceived', {
                        time: new Date(snapshot.at).toLocaleTimeString(),
                      })
                    : ta('received', {
                        time: new Date(snapshot.at).toLocaleTimeString(),
                      }))
                : ta('waitingResponse')}
            </span>
          </div>
          {positions.length > 0 ? (
            <div className="frontier-table-scroll">
              <table>
                <thead>
                  <tr>
                    <th>{ta('colMarket')}</th>
                    <th>{ta('colValue')}</th>
                    <th title={ta('marginTitle1')}>{ta('colMargin')}</th>
                    <th>{ta('colQty')}</th>
                    <th>{ta('colEntry')}</th>
                    <th>{ta('colMark')}</th>
                    <th>{ta('colPnl')}</th>
                    <th />
                  </tr>
                </thead>
                <tbody>
                  {positions.map((p) => (
                    <tr key={p.symbol + p.side}>
                      <td>
                        <strong>{nativeMarket(p.symbol, venue)}</strong>
                        <span className={'frontier-position-badge ' + p.side}>
                          {sideWord(p.side)}{' '}
                          <b>{p.leverage}x</b>
                        </span>
                      </td>
                      <td className="frontier-position-value">
                        <strong>{amount(p.quantity * p.mark)}</strong>
                        <small>
                          {ta('notionalSuffix', {
                            unit: venue === 'hyperliquid' ? 'USDC' : 'USDT',
                          })}
                        </small>
                      </td>
                      <td
                        className="frontier-position-margin"
                        title={ta('marginTitle2')}
                      >
                        <strong>
                          ≈ {amount((p.quantity * p.mark) / p.leverage)}
                        </strong>
                        <small>
                          {ta('estimatedSuffix', {
                            unit: venue === 'hyperliquid' ? 'USDC' : 'USDT',
                          })}
                        </small>
                      </td>
                      <td>
                        {format(p.quantity)}{' '}
                        <small>
                          {nativeMarket(p.symbol, venue).replace(/USDT$/, '')}
                        </small>
                      </td>
                      <td>{format(p.entry)}</td>
                      <td>{format(p.mark)}</td>
                      <td className={p.pnl >= 0 ? 'target-text' : 'stop-text'}>
                        {p.pnl >= 0 ? '+' : ''}
                        {amount(p.pnl)}{' '}
                        {venue === 'hyperliquid' ? 'USDC' : 'USDT'}
                      </td>
                      <td>
                        {!currentBinding && !apiKeyVenues.includes(venue) ? (
                          <a
                            href={exchangeURL(venue)}
                            target="_blank"
                            rel="noreferrer"
                          >
                            {ta('closeOnExchange')}
                          </a>
                        ) : (
                          <button
                            disabled={
                              busy ||
                              !!error ||
                              !!currentBinding?.running ||
                              attempted.has(key(p))
                            }
                            onClick={() => setConfirm(p)}
                          >
                            {attempted.has(key(p))
                              ? ta('verifyClose')
                              : ta('closePositionBtn')}
                          </button>
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ) : snapshot?.accountID === accountID && !error ? (
            <p className="frontier-flat">
              {ta('noPositions')}
            </p>
          ) : loading ? (
            <p>{ta('readingPositions')}</p>
          ) : null}
          {positions.length > 0 && (
            <p className="frontier-margin-note">
              {ta('marginNote')}
            </p>
          )}
          {open.filter((o) => /STOP|TAKE_PROFIT/.test(o.type)).length > 0 && (
            <div className="frontier-protection">
              <strong>{ta('exitOrders', { symbol })}</strong>
              {open
                .filter((o) => /STOP|TAKE_PROFIT/.test(o.type))
                .map((o) => (
                  <span key={o.order_id}>
                    {o.type.includes('TAKE_PROFIT')
                      ? ta('takeProfit')
                      : ta('stopLoss')}{' '}
                    <b>{format(o.stop_price || o.price)}</b> · {ta('sizeWord')}{' '}
                    {format(o.quantity)}
                  </span>
                ))}
            </div>
          )}
          <details className="frontier-native-orders" open>
            <summary>
              {ta('ordersSummary', {
                symbol,
                suffix:
                  orders?.accountID === accountID && orders.symbol === symbol
                    ? ` · ${open.length}`
                    : ta('notVerifiedSuffix'),
              })}
            </summary>
            {orderError ? (
              <p>{orderError}</p>
            ) : orders?.accountID === accountID && orders.symbol === symbol ? (
              open.length ? (
                <div className="frontier-table-scroll">
                  <table>
                    <thead>
                      <tr>
                        <th>{ta('colType')}</th>
                        <th>{ta('colSide')}</th>
                        <th>{ta('colPriceTrigger')}</th>
                        <th>{ta('colSize')}</th>
                        <th>{ta('colStatus')}</th>
                        <th>{ta('colOrderId')}</th>
                      </tr>
                    </thead>
                    <tbody>
                      {open.map((o) => (
                        <tr key={o.order_id}>
                          <td>{o.type}</td>
                          <td>{o.side}</td>
                          <td>{format(o.stop_price || o.price)}</td>
                          <td>{format(o.quantity)}</td>
                          <td>{o.status}</td>
                          <td>{o.order_id}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              ) : (
                <p>{ta('noOpenOrders', { symbol })}</p>
              )
            ) : (
              <p>{ta('ordersNotVerified')}</p>
            )}
          </details>
        </>
      )}
      {importantRuns.map((run) => {
        const entries = run.orders.filter((o) => o.role === 'entry')
        const filled = entries.reduce((sum, o) => sum + Number(o.filled), 0)
        const accepted = entries.some(
          (o) => o.order_id && ['NEW', 'PARTIALLY_FILLED'].includes(o.status)
        )
        const unconfirmed = entries.some((o) =>
          ['UNKNOWN', 'submitting'].includes(o.status)
        )
        const name =
          accounts.find((a) => a.id === run.exchange_id)?.name ||
          ta('accountNotLoaded')
        const accountVerified =
          snapshot?.accountID === run.exchange_id && !error
        const nativePosition = accountVerified
          ? positions.find(
              (p) =>
                nativeMarket(p.symbol, run.plan.snapshot.venue) ===
                  nativeMarket(
                    run.plan.snapshot.symbol,
                    run.plan.snapshot.venue
                  ) && p.side === run.plan.idea.side
            )
          : undefined
        const label = unconfirmed
          ? ta('labelUnconfirmed')
          : filled > 0
            ? nativePosition
              ? ta('labelPositionOpen')
              : accountVerified
                ? ta('labelFilledNoPosition')
                : ta('labelFilledUnverified')
            : accepted
              ? ta('labelWorking')
              : run.state === 'approved' && !entries.length
                ? ta('labelApprovedOnly')
                : ta('labelNoFill')
        return (
          <details
            className={
              'frontier-trade-summary' +
              (run.state === 'needs_attention' || unconfirmed
                ? ' attention'
                : '')
            }
            key={run.id}
          >
            <summary className="frontier-record-toggle">
              <span>
                {run.plan.snapshot.symbol} ·{' '}
                {sideWord(run.plan.idea.side)}{' '}
                <span className="frontier-record-label">
                  {ta('execRecord', { name })}
                </span>
              </span>
              <span
                className={
                  run.state === 'needs_attention' || unconfirmed
                    ? 'frontier-review-badge'
                    : ''
                }
              >
                {unconfirmed
                  ? ta('badgeUnconfirmed')
                  : run.state === 'needs_attention'
                    ? ta('badgeReview')
                    : label}
              </span>
            </summary>
            <div>
              <strong>
                {run.plan.snapshot.symbol} ·{' '}
                {sideWord(run.plan.idea.side)}
              </strong>
              <p>
                {name} · {run.plan.snapshot.venue} · {label}
                {filled > 0
                  ? ` · ${format(filled)} ${run.plan.snapshot.base_asset}`
                  : ''}
              </p>
              {run.state === 'needs_attention' && (
                <p className="frontier-monitor-alert">
                  {run.error?.startsWith('Service restarted')
                    ? ta('restartedNote')
                    : run.error || ta('monitorFallback')}
                </p>
              )}
            </div>
            <div>
              {onCheck &&
                ['needs_attention', 'position_open', 'stopping'].includes(
                  run.state
                ) && (
                  <button disabled={busy} onClick={() => void onCheck(run)}>
                    {ta('checkStatus')}
                  </button>
                )}
              <button disabled={busy} onClick={() => onView(run)}>
                {ta('viewOnChart')}
              </button>
              <a
                href={exchangeURL(run.plan.snapshot.venue)}
                target="_blank"
                rel="noreferrer"
              >
                {ta('openExchange')}
              </a>
            </div>
            <details>
              <summary>
                {ta('recordedOrders')}
                {run.updated_at
                  ? ' · ' + new Date(run.updated_at).toLocaleTimeString()
                  : ''}
              </summary>
              <table>
                <thead>
                  <tr>
                    <th>{ta('colOrder')}</th>
                    <th>{ta('colPrice')}</th>
                    <th>{ta('colFilledSize')}</th>
                    <th>{ta('colLastState')}</th>
                    <th>{ta('colExchangeId')}</th>
                  </tr>
                </thead>
                <tbody>
                  {run.orders.map((o) => (
                    <tr key={o.client_id}>
                      <td>
                        {o.role === 'entry'
                          ? ta('roleEntry')
                          : o.role === 'sl'
                            ? ta('stopLoss')
                            : ta('takeProfit')}
                      </td>
                      <td>{format(o.average || o.price)}</td>
                      <td>
                        {format(o.filled)} / {format(o.quantity)}
                      </td>
                      <td>{o.status}</td>
                      <td>{o.order_id || ta('notConfirmed')}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
              <small>
                {ta('recordsNote')}
              </small>
            </details>
          </details>
        )
      })}
      {!importantRuns.length && <small>{ta('noActive')}</small>}
      {confirm && (
        <div className="planning-modal-backdrop">
          <section
            className="planning-modal"
            role="dialog"
            aria-modal="true"
            aria-label={ta('confirmAria')}
          >
            <h2>
              {ta('confirmTitle', {
                market: nativeMarket(confirm.symbol, venue),
                side: confirm.side,
              })}
            </h2>
            <p>
              {ta('confirmMeta', {
                account: account ? accountLabel(account, accounts) : '',
                venue,
                qty: format(confirm.quantity),
              })}
            </p>
            <p>{ta('confirmBody')}</p>
            <button onClick={() => setConfirm(null)}>{ta('keepPosition')}</button>
            <button
              className="planning-primary"
              disabled={busy}
              onClick={() => void closePosition()}
            >
              {ta('confirmClose')}
            </button>
          </section>
        </div>
      )}
    </section>
  )
}
