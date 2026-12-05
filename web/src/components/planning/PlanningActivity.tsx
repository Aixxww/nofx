import { useEffect, useRef, useState } from 'react'
import type { PlanningEvent } from '../../lib/planning'
import { validationSummary } from '../../lib/planningPresentation'
import { useLanguage } from '../../contexts/LanguageContext'
import { t, type Language } from '../../i18n/translations'

export interface ActivityItem {
  id: string
  label: string
  detail: string
  calculation?: string
  state: 'running' | 'done' | 'failed'
  started: number
  ended?: number
}
const titleKeys: Record<string, string> = {
  get_candles: 'actTCandles',
  get_market: 'actTMarket',
  propose_plans: 'actTPropose',
  draw_chart: 'actTDraw',
  get_data_plugin: 'actTData',
  get_entry_plugins: 'actTEntryPlugins',
  develop_entry_plugin: 'actTDevelop',
  run_entry_plugin: 'actTRun',
}
const structureKeys: Record<string, string> = {
  market: 'actStructMarket',
  limit: 'actStructLimit',
  ladder: 'actStructLadder',
  twap: 'actStructTwap',
}
export function structureName(
  kind: string,
  lang: Language = 'en'
): string | undefined {
  const key = structureKeys[kind]
  return key ? t('p14.plan.' + key, lang) : undefined
}
export function recordActivity(
  items: ActivityItem[],
  event: PlanningEvent,
  now = Date.now(),
  lang: Language = 'en'
): ActivityItem[] {
  const L = (key: string, params?: Record<string, string | number>) =>
    t('p14.plan.' + key, lang, params)
  const toolTitle = (name: string) =>
    titleKeys[name] ? L(titleKeys[name]) : L('actTFallback')
  const d = event.data
  if (event.type === 'entry_policy')
    return [
      ...items.filter((item) => item.id !== 'entry_policy'),
      {
        id: 'entry_policy',
        label: L('actEntryPolicy'),
        detail: String(d.message),
        state: 'done' as const,
        started: now,
        ended: now,
      },
    ]
  if (event.type === 'planning_sizing')
    return [
      ...items.filter((item) => item.id !== 'planning_sizing'),
      {
        id: 'planning_sizing',
        label: L('actSizing'),
        detail: String(d.message),
        state: 'done' as const,
        started: now,
        ended: now,
      },
    ]
  if (event.type === 'model_transport')
    return [
      ...items,
      {
        id: 'model_transport',
        label: L('actModelInterface'),
        detail:
          d.transport === 'text_tools' ? L('actTextTools') : L('actNativeTools'),
        state: 'done' as const,
        started: now,
        ended: now,
      },
    ]
  if (event.type === 'plugin_data') {
    const nameKeys: Record<string, string> = {
      funding: 'actPluginFunding',
      open_interest: 'actPluginOi',
      hyperdata_cost: 'actPluginCost',
      hyperdata_profit: 'actPluginProfit',
      hyperdata_winrate: 'actPluginWinrate',
    }
    const metrics = Array.isArray(d.metrics)
      ? (d.metrics as { label: string; value: string; unit: string }[])
      : []
    const id = `plugin_${String(d.plugin)}`
    const previous = items.find((row) => row.id === id)
    const row: ActivityItem = {
      id,
      label: nameKeys[String(d.plugin)]
        ? L(nameKeys[String(d.plugin)])
        : L('actPluginFallback'),
      state: d.error ? 'failed' : 'done',
      started: previous?.started || now,
      ended: now,
      detail: d.error
        ? String(d.error)
        : metrics
            .slice(0, 3)
            .map((metric) => {
              const value = Number(metric.value)
              const display = Number.isFinite(value)
                ? metric.unit === 'fraction'
                  ? `${(value * 100).toFixed(5)}%`
                  : `${value.toLocaleString('en-US', { maximumFractionDigits: 6 })} ${metric.unit}`
                : metric.value
              return `${metric.label}: ${display}`
            })
            .join(' · '),
    }
    return previous
      ? items.map((item) => (item.id === id ? row : item))
      : [...items, row].slice(-100)
  }
  const endModels = (rows: ActivityItem[]) =>
    rows.map((row) =>
      row.id.startsWith('model_') && row.state === 'running'
        ? {
            ...row,
            state: 'done' as const,
            ended: now,
            detail: L('actModelResponse'),
          }
        : row
    )
  const upsert = (
    rows: ActivityItem[],
    item: Partial<ActivityItem> & {
      id: string
      label: string
      state: ActivityItem['state']
    }
  ) => {
    const index = rows.findIndex((row) => row.id === item.id)
    if (index < 0)
      return [...rows, { started: now, detail: '', ...item }].slice(-100)
    return rows.map((row, i) => (i === index ? { ...row, ...item } : row))
  }
  if (event.type === 'iteration')
    return upsert(endModels(items), {
      id: `model_${d.round}`,
      label: L('actRound', { round: String(d.round) }),
      detail: L('actEvaluating'),
      state: 'running',
    })
  if (event.type === 'status') {
    if (typeof d.elapsed_seconds !== 'number') return items
    return items.map((row) =>
      row.id.startsWith('model_') && row.state === 'running'
        ? {
            ...row,
            detail: L('actWaitingModel', { seconds: Number(d.elapsed_seconds) }),
          }
        : row
    )
  }
  if (event.type === 'tool_start')
    return upsert(endModels(items), {
      id: String(d.id),
      label: toolTitle(String(d.name)),
      detail: L('actInProgress'),
      state: 'running',
    })
  if (event.type === 'tool_progress')
    return upsert(items, {
      id: String(d.id),
      label: toolTitle(String(d.name)),
      detail: L('actProgress', {
        interval: String(d.interval),
        count: String(d.count),
        target: String(d.target_count),
        scope: String(d.scope),
      }),
      state: 'running',
    })
  if (event.type === 'tool_result') {
    const detail = [
      d.interval,
      typeof d.count === 'number'
        ? L('actCountCandles', {
            count: `${d.count}${typeof d.target_count === 'number' ? ` / ${d.target_count}` : ''}`,
          })
        : undefined,
      d.truncated ? L('actLimitedHistory') : undefined,
      d.scope,
    ]
      .filter(Boolean)
      .join(' · ')
    return upsert(items, {
      id: String(d.id),
      label: toolTitle(String(d.name)),
      state: d.ok ? 'done' : 'failed',
      ended: now,
      detail: d.reason
        ? validationSummary(String(d.reason), lang)
        : detail || (d.ok ? L('actCompleted') : L('actCouldNot')),
      calculation: d.reason ? String(d.reason) : undefined,
    })
  }
  if (event.type === 'candidate_start' || event.type === 'candidate_result')
    return upsert(endModels(items), {
      id: String(d.id),
      label:
        d.status === 'deferred'
          ? `${structureName(String(d.kind), lang) || L('actEntryWord')} · ${L('actWaitWord')}`
          : `${structureName(String(d.kind), lang) || L('actCandidateWord')} · ${String(d.name)}`,
      state:
        event.type === 'candidate_start'
          ? 'running'
          : d.status === 'rejected'
            ? 'failed'
            : 'done',
      ...(event.type === 'candidate_result' ? { ended: now } : {}),
      calculation: d.reason ? String(d.reason) : undefined,
      detail: d.reason
        ? validationSummary(String(d.reason), lang)
        : event.type === 'candidate_start'
          ? L('actChecking')
          : d.status === 'reused'
            ? L('actDuplicate')
            : L('actPassed'),
    })
  if (event.type === 'plans') {
    const count = Array.isArray(d.plans) ? d.plans.length : 0
    const deferred = Array.isArray(d.checks)
      ? d.checks.filter((check) => check.status === 'deferred').length
      : 0
    return upsert(items, {
      id: `save_${items.filter((row) => row.id.startsWith('save_')).length}`,
      label: d.waiting
        ? L('actWaitingLabel')
        : count
          ? L('actSaveDrafts')
          : L('actNoDrafts'),
      state: 'done',
      ended: now,
      detail: d.waiting
        ? L('actWaitingDetail', { count: deferred })
        : L('actPlansDetail', {
            count,
            waiting: deferred ? L('actPlansWaiting', { count: deferred }) : '',
            rejected: Array.isArray(d.rejected) ? d.rejected.length : 0,
          }),
    })
  }
  if (
    event.type === 'outcome' ||
    event.type === 'error' ||
    event.type === 'cancelled'
  ) {
    const ended = (event.type === 'outcome' ? endModels(items) : items).map(
      (row) =>
        row.state === 'running'
          ? {
              ...row,
              state: 'failed' as const,
              ended: now,
              detail:
                event.type === 'cancelled'
                  ? L('actStoppedByYou')
                  : L('actStoppedEarly'),
            }
          : row
    )
    return upsert(ended, {
      id: 'outcome',
      label:
        event.type === 'error'
          ? L('actInterrupted')
          : event.type === 'cancelled'
            ? L('actPlanningStopped')
            : d.waiting && d.stop_reason === 'completed'
              ? L('actWaitingEntry')
              : L('actComplete'),
      state: event.type === 'error' ? 'failed' : 'done',
      ended: now,
      detail:
        event.type === 'error'
          ? String(d.message)
          : event.type === 'cancelled'
            ? L('actCancelledDetail')
            : Number(d.drafts) > 0
              ? L('actDraftsSaved', { count: Number(d.drafts) })
              : d.waiting
                ? L('actWaitingOutcome')
                : L('actNoDraftsDetail'),
    })
  }
  return items
}
export function PlanningActivity({
  items,
  busy,
}: {
  items: ActivityItem[]
  busy: boolean
}) {
  const { language } = useLanguage()
  const L = (key: string, params?: Record<string, string | number>) =>
    t('p14.plan.' + key, language, params)
  const [now, setNow] = useState(Date.now)
  const [expanded, setExpanded] = useState(false)
  const box = useRef<HTMLDivElement>(null)
  const follow = useRef(true)
  useEffect(() => {
    if (!busy) return
    const timer = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(timer)
  }, [busy])
  useEffect(() => {
    if (follow.current && box.current)
      box.current.scrollTop = box.current.scrollHeight
  }, [items, now])
  if (!busy && !items.length) return null
  const rows = busy || expanded ? items : items.slice(-4)
  return (
    <section className="planning-live-activity" aria-label={L('actAria')}>
      <header>
        <strong>
          <i className={busy ? 'activity-live-dot' : ''} />
          {busy ? L('actLive') : L('actActivity')}
        </strong>
        <span>
          {L('actCompletedCount', {
            count: items.filter((row) => row.state === 'done').length,
          })}
          {busy ? L('actStreaming') : ''}
        </span>
        {!busy && items.length > 4 && (
          <button onClick={() => setExpanded(!expanded)}>
            {expanded ? L('actShowLess') : L('actAllSteps')}
          </button>
        )}
      </header>
      <div
        className="planning-activity-list"
        ref={box}
        onScroll={() => {
          const node = box.current
          if (node)
            follow.current =
              node.scrollHeight - node.scrollTop - node.clientHeight < 40
        }}
        role="log"
        aria-live="polite"
        aria-relevant="additions text"
      >
        {rows.map((row) => (
          <article
            key={row.id}
            className={`planning-activity-item ${row.state}`}
          >
            <span className="activity-state" aria-label={row.state}>
              {row.state === 'running' ? (
                <i className="planning-spinner" />
              ) : row.state === 'done' ? (
                '✓'
              ) : (
                '!'
              )}
            </span>
            <div>
              <b>{row.label}</b>
              <p title={row.calculation}>{row.detail}</p>
            </div>
            <time>
              {Math.max(
                0,
                Math.floor(((row.ended || now) - row.started) / 1000)
              )}
              s
            </time>
          </article>
        ))}
      </div>
    </section>
  )
}
