import { frontierVenues, defaultMarket } from '../lib/frontierAccounts'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Link } from 'react-router-dom'
import { api } from '../lib/api'
import { getAuthHeaders, handleJSONResponse } from '../lib/api/helpers'
import { type AIModel, type Exchange } from '../types'
import { ROUTES } from '../router/paths'
import {
  type Plan,
  type LiveRun,
  type PlanningState,
  type Constraints,
  type Drawing,
  type Idea,
  type PlanningChart,
  type ChartContext,
  defaultLimits,
  expired,
  loadPlanningChart,
  planningAPI,
  streamPlanning,
} from '../lib/planning'
import { formatRequestError } from '../lib/requestErrors'
import { preservePlanningPlans } from '../lib/planningPresentation'
import { PlanningDataPanel } from '../components/planning/PlanningDataPanel'
import { PlanningCoinFlow } from '../components/planning/PlanningCoinFlow'
import { FrontierMarkets } from '../components/planning/FrontierMarkets'
import { ExecutionSchedule } from '../components/planning/ExecutionSchedule'
import {
  PlanningActivity,
  recordActivity,
  type ActivityItem,
} from '../components/planning/PlanningActivity'
import {
  PlanStructures,
  type PlanCheck,
} from '../components/planning/PlanStructures'
import { FrontierOrderBlocker } from '../components/planning/FrontierOrderBlocker'
import { PlanFunding } from '../components/planning/PlanFunding'
import { FrontierAccount } from '../components/planning/FrontierAccount'
import { FrontierSetup } from '../components/planning/FrontierSetup'
import {
  accountLabel,
  preferredAccount as preferredTradingAccount,
  rememberAccount,
} from '../lib/frontierAccounts'
import { nativeMarket } from '../lib/frontierAccount'
import {
  batchPlans,
  comparablePlans,
  readBatch,
  saveBatch,
  workspaceKey,
  type PlanBatch,
  type AccountObservation,
} from '../lib/frontierWorkspace'
import './TradingPlanningPage.css'
import { useLanguage } from '../contexts/LanguageContext'
import { t } from '../i18n/translations'
const format = (n: string | number) =>
  Number(n).toLocaleString('en-US', { maximumFractionDigits: 8 })
// P14: run/order state labels live in p14.page (state*/os* keys).
const stateKeys: Record<string, string> = {
  draft: 'stateDraft',
  approved: 'stateApproved',
  running: 'stateRunning',
  position_open: 'statePositionOpen',
  stopping: 'stateStopping',
  needs_attention: 'stateNeedsAttention',
  completed: 'stateCompleted',
  cancelled: 'stateCancelled',
  expired: 'stateExpired',
}
const orderStateKeys: Record<string, string> = {
  scheduled: 'osScheduled',
  submitting: 'osSubmitting',
  UNKNOWN: 'osUnknown',
  NEW: 'osNew',
  PARTIALLY_FILLED: 'osPartial',
  FILLED: 'osFilled',
  CANCELED: 'osCanceled',
  REJECTED: 'osRejected',
  EXPIRED: 'osExpired',
  TRIGGERED: 'osTriggered',
}
interface ChatMessage {
  role: 'user' | 'assistant' | 'error'
  content: string
}
export function TradingPlanningPage() {
  const { language } = useLanguage()
  const tp = (key: string, params?: Record<string, string | number>) =>
    t('p14.page.' + key, language, params)
  const stateLabel = (state: string) =>
    stateKeys[state] ? tp(stateKeys[state]) : state
  const orderStateLabel = (state: string) =>
    orderStateKeys[state] ? tp(orderStateKeys[state]) : state
  const sideWord = (side: string) =>
    side === 'long'
      ? t('p14.term.longWord', language)
      : t('p14.term.shortWord', language)
  const [observation, setObservation] = useState<AccountObservation | null>(
    null
  )
  const pendingIntent = useRef<{
    venue: string
    symbol: string
    text?: string
    compare?: boolean
    plan?: Plan
  } | null>(null)
  const [setupOpen, setSetupOpen] = useState<'ai' | 'exchange' | null>(null)
  const [configsLoaded, setConfigsLoaded] = useState(false)
  const [accounts, setAccounts] = useState<Exchange[]>([]),
    [models, setModels] = useState<AIModel[]>([]),
    [exchangeID, setExchangeID] = useState(''),
    [modelID, setModelID] = useState('')
  const [venue, setVenue] = useState('binance')
  const [ai500Symbols, setAI500Symbols] = useState<string[]>([])
  const requestedVenue = useRef('binance')
  const marketChosen = useRef(false)
  const [symbol, setSymbol] = useState('BTCUSDT'),
    [symbolInput, setSymbolInput] = useState('BTCUSDT'),
    [limits, setLimits] = useState<Constraints>(defaultLimits)
  const marketGroup =
    venue === 'binance' && ai500Symbols.includes(symbol) ? 'ai500' : undefined
  const entryPolicy = marketGroup ? 'ai500_trend_long' : undefined
  const [data, setData] = useState<PlanningState>({
      records: {},
      accounts: {},
      runs: [],
      mode: 'live',
      now: '',
    }),
    [selected, setSelected] = useState(''),
    [compare, setCompare] = useState<string[]>([])
  const [messages, setMessages] = useState<ChatMessage[]>([]),
    [instruction, setInstruction] = useState(''),
    [busy, setBusy] = useState(false),
    [planningBusy, setPlanningBusy] = useState(false),
    [status, setStatus] = useState(''),
    [error, setError] = useState(''),
    [orderNotice, setOrderNotice] = useState(''),
    [price, setPrice] = useState('—'),
    [interval, setInterval] = useState('1h')
  const [tradeCheckError, setTradeCheckError] = useState<{
    runID: string
    message: string
  } | null>(null)
  const [reviewReplacement, setReviewReplacement] = useState<LiveRun | null>(
    null
  )
  const [trace, setTrace] = useState<ActivityItem[]>([]),
    [review, setReview] = useState<Plan | null>(null),
    [leverage, setLeverage] = useState(5),
    [extrasOpen, setExtrasOpen] = useState(false),
    [builder, setBuilder] = useState(false),
    [builderIdea, setBuilderIdea] = useState<Idea>({
      name: tp('customPlan'),
      side: 'long',
      entry: '',
      stop: '',
      target: '',
      rationale: tp('customRationale'),
      execution: { kind: 'limit' },
    }),
    [levels, setLevels] = useState('')
  const [pluginWindow, setPluginWindow] = useState('7d')
  const [preferences, setPreferences] = useState(''),
    [history, setHistory] = useState<
      {
        id: string
        symbol: string
        exchange_id: string
        model_id: string
        messages: string
      }[]
    >([]),
    [tools, setTools] = useState<unknown[]>([])
  const chart = useRef<PlanningChart | null>(null),
    abort = useRef<AbortController | null>(null),
    session = useRef<string>(crypto.randomUUID()),
    chatBox = useRef<HTMLDivElement | null>(null),
    chatFollow = useRef(true),
    active = useRef(true)
  const account = accounts.find((a) => a.id === exchangeID)
  const records = useMemo(
    () =>
      Object.values(data.records)
        .filter(
          (r) =>
            data.accounts[r.plan.id] === exchangeID &&
            r.plan.snapshot.symbol === symbol &&
            r.plan.snapshot.venue === venue
        )
        .sort(
          (a, b) =>
            Date.parse(b.plan.created) - Date.parse(a.plan.created) ||
            ['market', 'limit', 'ladder', 'twap'].indexOf(
              a.plan.idea.execution.kind
            ) -
              ['market', 'limit', 'ladder', 'twap'].indexOf(
                b.plan.idea.execution.kind
              )
        ),
    [data, exchangeID, symbol, venue]
  )
  const [checks, setChecks] = useState<PlanCheck[]>([])
  const [turnPlanIDs, setTurnPlanIDs] = useState<string[]>([])
  const batchKey = workspaceKey(exchangeID, venue, symbol)
  const [batch, setBatch] = useState<{ key: string; value: PlanBatch | null }>(
    () => ({ key: batchKey, value: readBatch(batchKey) })
  )
  const currentBatch =
    batch.key === batchKey ? batch.value : readBatch(batchKey)
  function rememberBatch(value: PlanBatch, key = batchKey) {
    saveBatch(key, value)
    setBatch({ key, value })
  }
  function showSection(section: 'chart' | 'plans' | 'assistant' | 'account') {
    requestAnimationFrame(() =>
      document
        .getElementById('frontier-' + section)
        ?.scrollIntoView({ behavior: 'smooth', block: 'start' })
    )
  }
  function requestReview(plan: Plan) {
    if (!exchangeID) {
      pendingIntent.current = { venue, symbol, plan }
      setSetupOpen('exchange')
    } else void reviewWithAccount(plan)
  }
  const openSetup = useCallback((step: 'ai' | 'exchange' | null) => {
    if (!step) pendingIntent.current = null
    setSetupOpen(step)
  }, [])
  function completeSetup(step: 'ai' | 'exchange') {
    const intent = pendingIntent.current
    pendingIntent.current = null
    if (!intent) return
    if (intent.venue !== venue || intent.symbol !== symbol) {
      setOrderNotice(tp('connectionSaved'))
      return
    }
    if (step === 'ai' && intent.text) void send(intent.text, intent.compare)
    if (step === 'exchange' && intent.plan && exchangeID)
      void reviewWithAccount(intent.plan)
  }
  function resetTurn() {
    setChecks([])
    setTurnPlanIDs([])
    setTrace([])
  }
  const selectedRun = data.runs.find(
    (r) => r.plan_id === selected && r.exchange_id === exchangeID
  )
  const current = useMemo(
    () =>
      data.records[selected] ||
      (selectedRun
        ? { plan: selectedRun.plan, state: selectedRun.state }
        : undefined),
    [data.records, selected, selectedRun?.plan, selectedRun?.state]
  )
  const run = selectedRun
  const clock = Date.parse(data.now) || Date.now()
  const blockingRun = data.runs.find(
    (r) =>
      r.exchange_id === exchangeID &&
      [
        'approved',
        'starting',
        'running',
        'position_open',
        'stopping',
        'needs_attention',
      ].includes(r.state) &&
      !(r.state === 'approved' && expired(r.plan, clock))
  )
  useEffect(() => {
    setOrderNotice('')
    setTradeCheckError(null)
  }, [exchangeID])
  const reload = useCallback(async () => {
    const next = await planningAPI<PlanningState>('state')
    if (active.current)
      setData((old) =>
        JSON.stringify({ ...old, now: '' }) ===
        JSON.stringify({ ...next, now: '' })
          ? { ...old, now: next.now }
          : preservePlanningPlans(old, next)
      )
  }, [])
  const refreshHistory = useCallback(async () => {
    const rows = await planningAPI<typeof history>('conversations')
    if (active.current) setHistory(rows)
  }, [])
  useEffect(() => {
    active.current = true
    Promise.all([api.getExchangeConfigs(), api.getModelConfigs()])
      .then(([ex, ai]) => {
        if (!active.current) return
        const supported = ex.filter(
          (a) =>
            a.enabled &&
            !a.testnet &&
            frontierVenues.includes(a.exchange_type || '')
        )
        const enabled = ai.filter((m) => m.enabled && m.has_api_key)
        setAccounts(supported)
        setModels(enabled)
        const preferred =
          supported.find(
            (a) =>
              a.id ===
              preferredTradingAccount(supported, requestedVenue.current)
          ) ||
          (!marketChosen.current &&
          supported.length === 1 &&
          supported[0].exchange_type !== requestedVenue.current
            ? supported[0]
            : undefined)
        setExchangeID(preferred?.id || '')
        if (
          preferred &&
          !marketChosen.current &&
          preferred.exchange_type !== requestedVenue.current
        ) {
          requestedVenue.current = preferred.exchange_type
          setVenue(preferred.exchange_type)
          const native = defaultMarket(preferred.exchange_type || '')
          setSymbol(native)
          setSymbolInput(native)
        }
        setModelID(enabled[0]?.id || '')
        setConfigsLoaded(true)
      })
      .catch((e) => setError(String(e.message)))
    reload().catch((e) => setError(e.message))
    refreshHistory().catch(() => {})
    planningAPI<{ text: string }>('preferences')
      .then((p) => setPreferences(p.text))
      .catch(() => {})
    const timer = window.setInterval(() => reload().catch(() => {}), 4000)
    return () => {
      active.current = false
      clearInterval(timer)
      abort.current?.abort()
      chart.current?.dispose()
      chart.current = null
    }
  }, [reload, refreshHistory])
  useEffect(() => {
    let cancelled = false
    let chartFailure = ''
    const reportChartFailure = (message: string) => {
      if (cancelled) return
      chartFailure = message
      setError(message)
    }
    loadPlanningChart()
      .then(() => {
        if (cancelled) return
        chart.current?.dispose()
        chart.current = new window.WorkspaceChart({
          venue,
          symbol,
          onStatus: () => {},
          onPrice: (c: { close: string }) => !cancelled && setPrice(c.close),
          onContext: (c: ChartContext) => !cancelled && setInterval(c.interval),
          onError: reportChartFailure,
          onAvailability: (available: boolean) => {
            if (cancelled) return
            if (available && chartFailure)
              setError((message) => (message === chartFailure ? '' : message))
          },
        })
        chart.current
          .setContext(venue, symbol, '60')
          .catch((e) => reportChartFailure(e.message))
      })
      .catch((e) => reportChartFailure(e.message))
    return () => {
      cancelled = true
      chart.current?.dispose()
      chart.current = null
    }
  }, [venue, symbol])
  useEffect(() => {
    if (!chart.current) return
    const list = compare
      .map((id) => data.records[id]?.plan)
      .filter(
        (p): p is Plan =>
          !!p && p.snapshot.symbol === symbol && p.snapshot.venue === venue
      )
    chart.current
      .plot(
        current?.plan || null,
        run?.state || current?.state || 'draft',
        list.length >= 2 ? list : []
      )
      .catch((e) => setError(e.message))
  }, [current, compare, data.records, symbol, venue, run?.state])
  useEffect(() => {
    const box = chatBox.current
    if (box && chatFollow.current)
      box.scrollTop = messages.length || trace.length ? box.scrollHeight : 0
  }, [messages, trace])
  async function refreshSetup(
    preferredModel?: string,
    preferredVenue?: string,
    preferredAccount?: string
  ) {
    const [ex, ai] = await Promise.all([
      api.getExchangeConfigs(),
      api.getModelConfigs(),
    ])
    if (!active.current) return
    const supported = ex.filter(
      (a) =>
        a.enabled &&
        !a.testnet &&
        frontierVenues.includes(a.exchange_type || '')
    )
    const enabled = ai.filter((m) => m.enabled && m.has_api_key)
    setAccounts(supported)
    setModels(enabled)
    setModelID((old) =>
      preferredModel && enabled.some((m) => m.id === preferredModel)
        ? preferredModel
        : enabled.some((m) => m.id === old)
          ? old
          : enabled[0]?.id || ''
    )
    const nextVenue = preferredVenue || venue
    const matching = supported.filter((a) => a.exchange_type === nextVenue)
    const nextAccountID = matching.some((a) => a.id === preferredAccount)
      ? preferredAccount!
      : matching.some((a) => a.id === exchangeID)
        ? exchangeID
        : preferredTradingAccount(supported, nextVenue)
    setExchangeID(nextAccountID)
    rememberAccount(nextVenue, nextAccountID)
    if (nextAccountID !== exchangeID) {
      setReview(null)
      setBuilder(false)
      setObservation(null)
      setLimits(defaultLimits)
      setError('')
      setOrderNotice('')
      setSelected('')
      setCompare([])
      resetTurn()
    }
    if (preferredVenue && preferredVenue !== venue) {
      requestedVenue.current = preferredVenue
      setVenue(preferredVenue)
      const native = defaultMarket(preferredVenue)
      setSymbol(native)
      setSymbolInput(native)
      setSelected('')
      setCompare([])
    }
    setConfigsLoaded(true)
  }
  function openMarket(next: string) {
    marketChosen.current = true
    requestedVenue.current = venue
    setPrice('—')
    setSymbol(next)
    setSymbolInput(next)
    setSelected('')
    resetTurn()
    setCompare([])
    setMessages([])
    setTrace([])
    setError('')
    setOrderNotice('')
    session.current = crypto.randomUUID()
  }
  async function choose(p: Plan) {
    setSelected(p.id)
    setCompare([])
    setError('')
    showSection('chart')
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()))
    await chart.current?.plot(p, data.records[p.id]?.state || 'draft', [])
    await chart.current?.focusPlan()
  }
  function changeAccount(
    id: string,
    nextVenue = accounts.find((a) => a.id === id)?.exchange_type || venue
  ) {
    marketChosen.current = true
    abort.current?.abort()
    pendingIntent.current = null
    setExchangeID(id)
    if (configsLoaded) rememberAccount(nextVenue, id)
    setLimits(defaultLimits)
    setObservation(null)
    setReview(null)
    setBuilder(false)
    setError('')
    setOrderNotice('')
    requestedVenue.current = nextVenue
    setVenue(nextVenue)
    if (nextVenue !== venue) {
      const native = defaultMarket(nextVenue)
      setSymbol(native)
      setSymbolInput(native)
      setPrice('—')
    }
    setSelected('')
    resetTurn()
    setCompare([])
    setMessages([])
    session.current = crypto.randomUUID()
  }
  function viewTrade(trade: LiveRun) {
    marketChosen.current = true
    requestedVenue.current = trade.plan.snapshot.venue
    setVenue(trade.plan.snapshot.venue)
    setExchangeID(trade.exchange_id)
    setSymbol(
      nativeMarket(trade.plan.snapshot.symbol, trade.plan.snapshot.venue)
    )
    setSymbolInput(
      nativeMarket(trade.plan.snapshot.symbol, trade.plan.snapshot.venue)
    )
    setSelected(trade.plan_id)
    setCompare([])
    resetTurn()
    setMessages([])
  }
  function manualEntry(side: 'long' | 'short') {
    setBuilderIdea({
      name: tp('manualName', { symbol, side }),
      rationale: tp('manualRationale'),
      side,
      entry: price === '—' ? '' : price,
      stop: '',
      target: '',
      execution: { kind: 'limit' },
    })
    setBuilder(true)
  }
  async function send(text = instruction, compareStructures = false) {
    if (busy || !text.trim()) return
    if (!modelID) {
      setInstruction(text)
      pendingIntent.current = {
        venue,
        symbol,
        text,
        compare: compareStructures,
      }
      setSetupOpen('ai')
      return
    }
    const context = chart.current?.context()
    if (!context || context.venue !== venue || context.symbol !== symbol) {
      setError(tp('chartSwitching'))
      return
    }
    // A locked trade is immutable, but it must not lock the whole workspace.
    const separateDraft = Boolean(current && current.state !== 'draft')
    const revisionID =
      !compareStructures && current?.state === 'draft' ? selected : undefined
    const historyMessages = separateDraft
      ? []
      : messages.filter((m) => m.role !== 'error').slice(-16)
    if (separateDraft) {
      session.current = crypto.randomUUID()
      setSelected('')
      setCompare([])
      setMessages([])
    }
    setBusy(true)
    setPlanningBusy(true)
    const generation: PlanBatch = {
      id: crypto.randomUUID(),
      ids: [],
      created: new Date().toISOString(),
    }
    setError('')
    setOrderNotice('')
    setInstruction('')
    resetTurn()
    chatFollow.current = true
    setStatus(tp('readingContext'))
    setMessages((m) => [
      ...(separateDraft ? [] : m),
      { role: 'user', content: text },
    ])
    const controller = new AbortController()
    abort.current = controller
    let streamStarted = false
    let waiting = false
    let preferredPlan: Plan | undefined
    try {
      await streamPlanning(
        {
          exchange_id: exchangeID,
          model_id: modelID,
          symbol,
          venue,
          interval: context.interval,
          visible_from: context.visible_from,
          visible_to: context.visible_to,
          message: text,
          market_group: marketGroup,
          plan_id: revisionID,
          execution_kind: 'auto',
          compare_structures: compareStructures,
          plugin_window: pluginWindow,
          session_id: session.current,
          turn_id: generation.id,
          history: historyMessages,
          constraints: { ...limits, leverage, entry_policy: entryPolicy },
          auto_size: Boolean(exchangeID),
        },
        controller.signal,
        (event) => {
          streamStarted = true
          setTrace((items) => recordActivity(items, event, undefined, language))
          if (event.type === 'planning_sizing')
            setOrderNotice(String(event.data.message))
          if (event.type === 'assistant')
            setMessages((m) => [
              ...m,
              { role: 'assistant', content: String(event.data.message) },
            ])
          if (event.type === 'error') {
            const message = formatRequestError(String(event.data.message), language)
            setError(message)
          }
          if (event.type === 'status') setStatus(String(event.data.message))
          if (event.type === 'iteration')
            setStatus(
              tp('roundStatus', {
                round: String(event.data.round),
                max: String(event.data.max_rounds),
              })
            )
          if (event.type === 'outcome' && Number(event.data.drafts) === 0) {
            setStatus(tp('noDraftStatus'))
            if (waiting && event.data.stop_reason === 'completed') {
              rememberBatch({ ...generation, waiting: true }, batchKey)
              setSelected('')
              setCompare([])
            }
          }
          const mergeChecks = (incoming: PlanCheck[]) =>
            setChecks((previous) => {
              const merged = new Map(previous.map((check) => [check.id, check]))
              incoming.forEach((check) => merged.set(check.id, check))
              return [...merged.values()]
            })
          if (event.type === 'candidate_result')
            mergeChecks([event.data as unknown as PlanCheck])
          if (event.type === 'plans') {
            waiting = event.data.waiting === true
            if (Array.isArray(event.data.checks)) {
              mergeChecks(event.data.checks as PlanCheck[])
              const deferred = new Map(
                (generation.deferred || []).map((entry) => [entry.kind, entry])
              )
              for (const check of event.data.checks as PlanCheck[]) {
                if (check.status === 'deferred' && check.reason)
                  deferred.set(check.kind, {
                    kind: check.kind,
                    reason: check.reason,
                  })
                else if (check.status === 'saved' || check.status === 'reused')
                  deferred.delete(check.kind)
              }
              generation.deferred = [...deferred.values()]
            }
            const plans = (event.data.plans as Plan[])
              ?.slice()
              .sort(
                (a, b) =>
                  ['market', 'limit', 'ladder', 'twap'].indexOf(
                    a.idea.execution.kind
                  ) -
                  ['market', 'limit', 'ladder', 'twap'].indexOf(
                    b.idea.execution.kind
                  )
              )
            if (plans?.length) {
              generation.ids = [
                ...new Set([...generation.ids, ...plans.map((p) => p.id)]),
              ]
              rememberBatch({ ...generation }, batchKey)
              setLimits(plans[0].constraints)
              setTurnPlanIDs((ids) => [
                ...new Set([...ids, ...plans.map((plan) => plan.id)]),
              ])
              const rank = (p: Plan) =>
                ['market', 'limit', 'ladder', 'twap'].indexOf(
                  p.idea.execution.kind
                )
              if (!preferredPlan || rank(plans[0]) <= rank(preferredPlan))
                preferredPlan = plans[0]
              setSelected(preferredPlan.id)

              setCompare([])
            } else if (generation.ids.length) {
              rememberBatch({ ...generation }, batchKey)
            }
            reload().catch(() => {})
          }
          if (event.type === 'drawings') {
            const drawings = event.data.drawings as Drawing[]
            chart.current
              ?.draw(drawings, 'ai', context.interval)
              .catch((e) => setError(e.message))
          }
        }
      )
    } catch (e) {
      if (!controller.signal.aborted) {
        if (!streamStarted) setMessages(separateDraft ? [] : messages)
        const message = formatRequestError(e, language)
        setError(message)
        setTrace((items) =>
          recordActivity(items, { type: 'error', data: { message } }, undefined, language)
        )
      }
    } finally {
      if (controller.signal.aborted)
        setTrace((items) =>
          recordActivity(items, { type: 'cancelled', data: {} }, undefined, language)
        )
      setBusy(false)
      setPlanningBusy(false)
      setStatus(
        controller.signal.aborted ? tp('planningStopped') : tp('planningFinished')
      )
      await reload().catch(() => {})
      await refreshHistory().catch(() => {})
    }
  }
  async function reviewWithAccount(plan: Plan) {
    if (busy) return
    setBusy(true)
    setError('')
    setOrderNotice('')
    setTradeCheckError(null)
    setReviewReplacement(null)
    let checkingPreviousTrade = false
    let replacement: LiveRun | null = null
    try {
      const existingPosition =
        observation?.accountID === exchangeID &&
        Math.abs(clock - observation.checkedAt) < 30000
          ? observation.positions.find(
              (p) =>
                nativeMarket(p.symbol, venue) ===
                nativeMarket(blockingRun?.plan.snapshot.symbol || symbol, venue)
            )
          : undefined
      if (blockingRun && existingPosition) {
        showSection('account')
        return
      }
      if (blockingRun?.state === 'approved') {
        replacement = blockingRun
      } else if (blockingRun) {
        checkingPreviousTrade = true
        const checked = await planningAPI<LiveRun>('check-status', {
          id: blockingRun.id,
        })
        await reload()
        if (checked.state === 'approved') {
          replacement = checked
        } else if (
          !['completed', 'cancelled', 'expired'].includes(checked.state)
        ) {
          throw new Error(tp('previousActive'))
        }
        checkingPreviousTrade = false
      }
      const sized = await planningAPI<Plan>('compile', {
        exchange_id: exchangeID,
        venue,
        symbol,
        idea: plan.idea,
        market_group: marketGroup,
        constraints: {
          ...plan.constraints,
          leverage,
          min_reward_risk: limits.min_reward_risk,
          entry_policy: plan.constraints.entry_policy || entryPolicy,
        },
        auto_size: true,
      })
      await reload()
      // A refreshed account size is a new review, never a replacement in an older comparison set.
      setSelected(sized.id)
      setCompare([])
      setLimits(sized.constraints)
      setReviewReplacement(replacement)
      setReview(sized)
    } catch (e) {
      const message = e instanceof Error ? e.message : String(e)
      if (checkingPreviousTrade && blockingRun) {
        setTradeCheckError({ runID: blockingRun.id, message })
        await reload().catch(() => {})
      } else setError(message)
    } finally {
      setBusy(false)
    }
  }
  async function approveAndExecute() {
    if (!review || busy) return
    const locked = review
    setBusy(true)
    setError('')
    setOrderNotice('')
    try {
      const approved = await planningAPI<LiveRun>('approve', {
        plan_id: locked.id,
        hash: locked.hash,
        confirmed: true,
        ...(reviewReplacement
          ? {
              replace_approval_id: reviewReplacement.id,
              replace_approval_hash: reviewReplacement.approval_hash,
            }
          : {}),
      })
      setReview(null)
      await planningAPI('execute', {
        id: approved.id,
        hash: approved.approval_hash,
      })
      await reload()
    } catch (e) {
      setReview(null)
      setError(e instanceof Error ? e.message : String(e))
      await reload().catch(() => {})
    } finally {
      setBusy(false)
    }
  }
  async function checkPreviousTrade(r: LiveRun) {
    setBusy(true)
    setError('')
    setOrderNotice('')
    setTradeCheckError(null)
    try {
      const checked = await planningAPI<LiveRun>('check-status', { id: r.id })
      await reload()
      setOrderNotice(
        checked.state === 'completed' ? tp('previousClosed') : ''
      )
    } catch (e) {
      setTradeCheckError({
        runID: r.id,
        message: e instanceof Error ? e.message : String(e),
      })
      await reload().catch(() => {})
    } finally {
      setBusy(false)
    }
  }
  async function runAction(
    action: 'execute' | 'stop' | 'reconcile',
    r: LiveRun
  ) {
    setBusy(true)
    setError('')
    setOrderNotice('')
    try {
      await planningAPI(action, { id: r.id, hash: r.approval_hash })
      await reload()
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setBusy(false)
    }
  }
  async function saveBuilder() {
    setBusy(true)
    setError('')
    setReviewReplacement(blockingRun?.state === 'approved' ? blockingRun : null)
    try {
      const idea = { ...builderIdea, execution: { ...builderIdea.execution } }
      if (idea.execution.kind === 'ladder') {
        idea.execution.levels = levels
          .split('\n')
          .filter(Boolean)
          .map((line) => {
            const [p, w] = line.trim().split(/\s+/)
            return { price: p, weight: w }
          })
      }
      const p = await planningAPI<Plan>('compile', {
        exchange_id: exchangeID,
        venue,
        symbol,
        idea,
        market_group: marketGroup,
        constraints: { ...limits, leverage, entry_policy: entryPolicy },
        auto_size: Boolean(exchangeID),
      })
      setBuilder(false)
      await reload()
      setSelected(p.id)
      setCompare([])
      setReview(p)
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setBusy(false)
    }
  }
  function newSession() {
    abort.current?.abort()
    session.current = crypto.randomUUID()
    setMessages([])
    setSelected('')
    resetTurn()
    setCompare([])
    setTrace([])
    setError('')
    setOrderNotice('')
  }
  const outsideEntryPolicy = (plan: Plan) =>
    (entryPolicy === 'ai500_trend_long' ||
      plan.constraints.entry_policy === 'ai500_trend_long') &&
    plan.idea.side !== 'long'
  const deckPlans = batchPlans(records, currentBatch).filter(
    (plan) => !outsideEntryPolicy(plan)
  )
  const waitingForEntry = currentBatch?.waiting && !planningBusy
  const entryChecks =
    checks.length || planningBusy
      ? checks
      : (currentBatch?.deferred || []).map((entry) => ({
          id: `deferred_${entry.kind}`,
          kind: entry.kind,
          name: tp('waitEntryConditions'),
          status: 'deferred',
          reason: entry.reason,
        }))
  const comparisonPlans = comparablePlans(deckPlans, clock)
  const archivedRecords = records.filter(
    (r) => !deckPlans.some((p) => p.id === r.plan.id)
  )
  const renderPlanCard = (r: PlanningState['records'][string]) => (
    <button
      key={r.plan.id}
      className={'planning-card ' + (selected === r.plan.id ? 'selected' : '')}
      onClick={() => choose(r.plan)}
      disabled={r.state === 'draft' && outsideEntryPolicy(r.plan)}
    >
      <span
        className={r.plan.idea.side === 'long' ? 'target-text' : 'stop-text'}
      >
        {compare.includes(r.plan.id)
          ? String.fromCharCode(65 + compare.indexOf(r.plan.id)) + ' · '
          : ''}
        {r.plan.idea.side === 'long' ? tp('cardLong') : tp('cardShort')} ·{' '}
        {r.plan.idea.execution.kind === 'market'
          ? tp('kindMarket')
          : r.plan.idea.execution.kind === 'ladder'
            ? tp('kindLadder')
            : r.plan.idea.execution.kind === 'twap'
              ? tp('kindTwap')
              : tp('kindLimit')}
      </span>
      <strong>{r.plan.idea.name}</strong>
      <span>{tp('cardEntry', { price: format(r.plan.idea.entry) })}</span>
      <div>
        <span>
          {tp('cardPlannedLoss')} <b>{format(r.plan.risk)}</b>
        </span>
        <span>
          {tp('cardNetRR')} <b>{Number(r.plan.reward_risk).toFixed(2)} : 1</b>
        </span>
      </div>
      <small>
        {r.state === 'draft' && outsideEntryPolicy(r.plan)
          ? tp('outsidePolicy')
          : expired(r.plan, clock) && r.state === 'draft'
            ? tp('expiredReplan')
            : stateLabel(r.state)}
      </small>
    </button>
  )
  return (
    <div className="planning-page">
      <div className="planning-heading">
        <div>
          <h1>Frontier</h1>
          <p>{tp('tagline')}</p>
        </div>
        <nav className="frontier-workflow" aria-label={tp('workflowAria')}>
          <span data-active={!current && !turnPlanIDs.length}>
            <b>1</b> {tp('stepExplore')}
          </span>
          <span data-active={!current && turnPlanIDs.length > 0}>
            <b>2</b> {tp('stepCompare')}
          </span>
          <span data-active={Boolean(current)}>
            <b>3</b> {tp('stepReview')}
          </span>
        </nav>
        <a
          className="frontier-account-link"
          href="#frontier-account"
          onClick={(event) => {
            event.preventDefault()
            showSection('account')
          }}
        >
          {tp('positionsLink')}
        </a>
        <Link to={ROUTES.settings}>{tp('settingsLink')}</Link>
      </div>
      <div className="planning-toolbar">
        <div className="frontier-toolbar-field">
          <span>{tp('exchangeLabel')}</span>
          <select
            aria-label={tp('venueAria')}
            value={venue}
            disabled={busy}
            onChange={(e) =>
              changeAccount(
                preferredTradingAccount(accounts, e.target.value),
                e.target.value
              )
            }
          >
            <option value="binance">{tp('venueBinance')}</option>
            <option value="hyperliquid">{tp('venueHl')}</option>
            <option value="okx">{tp('venueOkx')}</option>
          </select>
        </div>
        <div className="frontier-toolbar-field">
          <span>{tp('accountLabel')}</span>
          <select
            aria-label={tp('accountAria')}
            value={exchangeID}
            onChange={(e) => {
              if (e.target.value === '__add_account__') {
                setSetupOpen('exchange')
                return
              }
              changeAccount(e.target.value)
            }}
            disabled={busy}
          >
            <option value="">{tp('exploreNoAccount')}</option>
            {accounts
              .filter((a) => a.exchange_type === venue)
              .map((a) => (
                <option key={a.id} value={a.id}>
                  {accountLabel(a, accounts)} · {a.exchange_type}
                </option>
              ))}
            <option value="__add_account__">{tp('addAccount')}</option>
          </select>
        </div>
        <div className="frontier-toolbar-field">
          <span>{tp('marketLabel')}</span>
          <form
            onSubmit={(e) => {
              e.preventDefault()
              openMarket(
                symbolInput.trim().includes(':')
                  ? symbolInput.trim()
                  : symbolInput.trim().toUpperCase()
              )
            }}
          >
            <input
              aria-label={tp('symbolAria')}
              value={symbolInput}
              onChange={(e) => setSymbolInput(e.target.value)}
              disabled={busy}
            />
            <button disabled={busy}>{tp('openMarket')}</button>
          </form>
        </div>
        <span className="planning-live">
          <i /> {tp('liveTradingControl')}
        </span>
      </div>
      <FrontierSetup
        models={models}
        modelID={modelID}
        accounts={accounts}
        accountID={exchangeID}
        venue={venue}
        loaded={configsLoaded}
        open={setupOpen}
        onOpen={openSetup}
        onRefresh={refreshSetup}
        onComplete={completeSetup}
      />
      {
        <FrontierMarkets
          venue={venue}
          disabled={busy}
          selected={symbol}
          onSelect={openMarket}
          onAI500Markets={setAI500Symbols}
        />
      }
      <PlanningCoinFlow venue={venue} symbol={symbol} />
      {blockingRun && (
        <FrontierOrderBlocker
          run={blockingRun}
          now={clock}
          observation={observation}
          checkError={
            tradeCheckError?.runID === blockingRun.id
              ? tradeCheckError.message
              : undefined
          }
          onAccount={() => showSection('account')}
          busy={busy}
          onCheck={() => void checkPreviousTrade(blockingRun)}
          onView={() => {
            viewTrade(blockingRun)
            showSection('account')
          }}
          onRevoke={() => void runAction('stop', blockingRun)}
        />
      )}
      {orderNotice && !blockingRun && !error && (
        <p className="frontier-order-notice" role="status">
          {orderNotice}
        </p>
      )}
      {error &&
        !(
          blockingRun &&
          (error.includes('already has an approved or unresolved plan') ||
            error.includes('An earlier trade is reserving this account'))
        ) &&
        !trace.some(
          (item) => item.state === 'failed' && item.detail === error
        ) && (
          <div className="planning-error" role="alert">
            {formatRequestError(error, language)}
            <button onClick={() => setError('')} aria-label={tp('dismiss')}>
              ×
            </button>
          </div>
        )}
      <div className="planning-workspace">
        <section className="planning-chart-pane" id="frontier-chart">
          <div className="planning-market">
            <div>
              <b>{symbol}</b>
              <strong>{price === '—' ? price : format(price)}</strong>
              <small>
                <i className="frontier-live-dot" />{' '}
                {tp('liveMarket', { interval })}
              </small>
            </div>
            <div>
              {(
                [
                  ['1', '1m'],
                  ['5', '5m'],
                  ['15', '15m'],
                  ['60', '1h'],
                  ['240', '4h'],
                  ['1D', '1d'],
                ] as Array<[string, string]>
              ).map(([resolution, label]) => (
                <button
                  key={resolution}
                  aria-pressed={interval === label}
                  className={interval === label ? 'active' : undefined}
                  onClick={() =>
                    chart.current
                      ?.setResolution(resolution)
                      .catch((e) => setError(e.message))
                  }
                >
                  {label}
                </button>
              ))}
              <button
                disabled={!current}
                onClick={() => chart.current?.focusPlan()}
              >
                {tp('fitPlan')}
              </button>
              <button
                disabled={busy || comparisonPlans.length < 2}
                onClick={() => {
                  setCompare(comparisonPlans.slice(0, 4).map((p) => p.id))
                }}
              >
                {tp('comparePlansBtn')}
              </button>
            </div>
          </div>
          <div className="frontier-sizing">
            <label>
              {tp('leverageLabel')}{' '}
              <select
                aria-label={tp('leverageAria')}
                value={leverage}
                disabled={busy}
                onChange={(e) => setLeverage(Number(e.target.value))}
              >
                {[1, 2, 3, 5, 10, 20].map((value) => (
                  <option key={value} value={value}>
                    {value}x
                  </option>
                ))}
              </select>
            </label>
            <span>
              {exchangeID
                ? tp('sizingAvailable', { lev: leverage })
                : tp('sizingConnect')}
            </span>
          </div>
          <div className="planning-chart-frame">
            <div className="planning-chart" id="chart-container" />
            {current && compare.length < 2 && (
              <ExecutionSchedule plan={current.plan} />
            )}
          </div>
          <div className="planning-legend">
            {tp('legendEntry')} <i className="entry" /> {tp('legendStop')}{' '}
            <i className="stop" /> {tp('legendTarget')} <i className="target" />
            {compare.length > 1 && (
              <button onClick={() => setCompare([])}>
                {tp('exitComparison')}
              </button>
            )}
          </div>
          <section
            className="frontier-plan-deck"
            id="frontier-plans"
            aria-label={tp('deckAria')}
          >
            <div className="frontier-deck-heading">
              <div>
                <h2>
                  {waitingForEntry
                    ? tp('deckWaiting')
                    : currentBatch
                      ? tp('deckLatest')
                      : deckPlans.length
                        ? tp('deckSaved')
                        : tp('deckChoose')}
                </h2>
                <p>
                  {waitingForEntry ? (
                    tp('deckWaitingBody')
                  ) : (
                    <>
                      {currentBatch
                        ? tp('deckGenerated', {
                            date: new Date(currentBatch.created).toLocaleString(
                              'en-US',
                              {
                                month: 'short',
                                day: 'numeric',
                                hour: '2-digit',
                                minute: '2-digit',
                              }
                            ),
                          })
                        : tp('deckOlder')}
                      {tp('deckReviewNote')}
                    </>
                  )}
                </p>
              </div>
              <span>
                {deckPlans.length}{' '}
                {deckPlans.length === 1 ? tp('planSingular') : tp('planPlural')}
              </span>
            </div>
            <PlanStructures
              checks={entryChecks}
              showAllTypes={Boolean(currentBatch)}
              plans={deckPlans}
              busy={planningBusy}
              selected={selected}
              onSelect={choose}
              onReview={requestReview}
              reviewDisabled={busy}
              connected={Boolean(exchangeID)}
              now={clock}
            />
            {!deckPlans.length &&
              !planningBusy &&
              !entryChecks.length &&
              !waitingForEntry && (
                <p className="frontier-deck-empty">
                  {tp('deckEmpty')}
                </p>
              )}
            {archivedRecords.length > 0 && (
              <details className="planning-all-plans">
                <summary>{tp('planHistory', { count: archivedRecords.length })}</summary>
                <div className="planning-card-list">
                  {archivedRecords.map(renderPlanCard)}
                </div>
              </details>
            )}
          </section>
          {current && (
            <div className="planning-selected">
              <b>
                {current.state === 'draft' ? tp('draftPrefix') : tp('tradePrefix')}
                {current.plan.idea.name} · {sideWord(current.plan.idea.side)}
              </b>
              <div className="planning-price-row">
                <span>
                  {current.plan.idea.execution.kind === 'market'
                    ? tp('estMarketEntry')
                    : tp('entryWord')}{' '}
                  <strong>{format(current.plan.idea.entry)}</strong>
                </span>
                <span>
                  {tp('stopLossWord')}{' '}
                  <strong className="stop-text">
                    {format(current.plan.idea.stop)}
                  </strong>
                </span>
                <span>
                  {tp('targetWord')}{' '}
                  <strong className="target-text">
                    {format(current.plan.idea.target)}
                  </strong>
                </span>
                <span>
                  {tp('plannedLossWord')}{' '}
                  <strong>
                    {format(current.plan.risk)}{' '}
                    {current.plan.snapshot.quote_asset}
                  </strong>
                </span>
              </div>
              <PlanFunding plan={current.plan} />
              <details>
                <summary>
                  {tp('childOrdersSummary', {
                    count: current.plan.orders.length || 1,
                  })}
                </summary>
                <table>
                  <thead>
                    <tr>
                      <th>{tp('colChildOrder')}</th>
                      <th>
                        {current?.plan.idea.execution.kind === 'market'
                          ? tp('colExecEstimate')
                          : tp('colLimitPrice')}
                      </th>
                      <th>{tp('colQuantity')}</th>
                      <th>{tp('colRelease')}</th>
                    </tr>
                  </thead>
                  <tbody>
                    {current.plan.orders.map((o) => (
                      <tr key={o.index}>
                        <td>{o.index}</td>
                        <td>{format(o.price)}</td>
                        <td>
                          {format(o.quantity)}{' '}
                          {current.plan.snapshot.base_asset}
                        </td>
                        <td>
                          {o.offset_seconds === 0
                            ? tp('atStart')
                            : tp('secondsLater', { seconds: o.offset_seconds })}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
                <p>{current.plan.idea.rationale}</p>
              </details>
            </div>
          )}
          <details className="frontier-advanced">
            <summary>{tp('advancedSummary')}</summary>
            <div>
              <details
                className="planning-tools"
                onToggle={(e) => setExtrasOpen(e.currentTarget.open)}
              >
                <summary>{tp('marketDataSummary')}</summary>
                {extrasOpen && (
                  <PlanningDataPanel
                    exchangeID={exchangeID}
                    symbol={symbol}
                    venue={venue}
                    onWindowChange={setPluginWindow}
                  />
                )}
              </details>
              <details className="planning-tools">
                <summary>{tp('riskSummary')}</summary>
                <div className="planning-limit-grid">
                  {(
                    Object.keys(defaultLimits) as Exclude<
                      keyof Constraints,
                      | 'leverage'
                      | 'available_margin'
                      | 'sizing_policy'
                      | 'planning_only'
                      | 'entry_policy'
                    >[]
                  )
                    .filter(
                      (key) =>
                        !exchangeID ||
                        !['equity', 'max_risk', 'max_notional'].includes(key)
                    )
                    .map((key) => (
                      <label key={key}>
                        {
                          {
                            equity: tp('limitEquity'),
                            max_risk: tp('limitMaxRisk'),
                            max_notional: tp('limitMaxNotional'),
                            min_reward_risk: tp('limitMinRR'),
                            fee_bps: tp('limitFee'),
                            slippage_bps: tp('limitSlippage'),
                          }[key]
                        }
                        <input
                          value={limits[key]}
                          inputMode="decimal"
                          disabled={
                            busy ||
                            (Boolean(exchangeID) &&
                              ['equity', 'max_risk', 'max_notional'].includes(
                                key
                              ))
                          }
                          onChange={(e) =>
                            setLimits({ ...limits, [key]: e.target.value })
                          }
                        />
                      </label>
                    ))}
                </div>
                <p>{tp('sizingNote')}</p>
                <button disabled={busy} onClick={() => setBuilder(true)}>
                  {tp('customBuilderBtn')}
                </button>
                <label>
                  {tp('discussionPrefs')}
                  <textarea
                    value={preferences}
                    onChange={(e) => setPreferences(e.target.value)}
                    maxLength={1600}
                  />
                </label>
                <button
                  onClick={async () => {
                    try {
                      const r = await fetch('/api/planning/preferences', {
                        method: 'PUT',
                        headers: getAuthHeaders(),
                        body: JSON.stringify({ text: preferences }),
                      })
                      await handleJSONResponse(r)
                      setStatus(tp('prefsSaved'))
                    } catch (e) {
                      setError(String(e))
                    }
                  }}
                >
                  {tp('savePrefs')}
                </button>
                <button
                  onClick={async () => {
                    try {
                      setTools(
                        await planningAPI<unknown[]>(
                          'entry-plugins?session_id=' + session.current
                        )
                      )
                    } catch (e) {
                      setError(String(e))
                    }
                  }}
                >
                  {tp('inspectCalculators')}
                </button>
                {tools.length > 0 && (
                  <pre>{JSON.stringify(tools, null, 2)}</pre>
                )}
              </details>
            </div>
          </details>
        </section>
        <aside className="planning-assistant" id="frontier-assistant">
          <div className="planning-assistant-title">
            <div>
              <span className="frontier-eyebrow">{tp('copilot')}</span>
              <b>{tp('assistantTitle')}</b>
            </div>
            <button onClick={newSession} disabled={busy}>
              {tp('newIdea')}
            </button>
          </div>
          <details className="frontier-model-settings">
            <summary>
              {models.find((m) => m.id === modelID)?.customModelName ||
                models.find((m) => m.id === modelID)?.name ||
                tp('chooseAI')}{' '}
              <span>{tp('changeModel')}</span>
            </summary>
            <select
              aria-label={tp('modelAria')}
              value={modelID}
              onChange={(e) => setModelID(e.target.value)}
              disabled={busy}
            >
              {models.length === 0 && (
                <option>{tp('enableAI')}</option>
              )}
              {models.map((m) => (
                <option value={m.id} key={m.id}>
                  {m.name} · {m.customModelName || m.provider}
                </option>
              ))}
            </select>
          </details>
          <div className="frontier-assistant-action">
            <button
              className="planning-primary"
              disabled={busy}
              onClick={() =>
                send(instruction.trim() || tp('comparePrompt'), true)
              }
            >
              {tp('generatePlans')}
            </button>
          </div>
          <a
            className="frontier-plans-link"
            href="#frontier-plans"
            onClick={(event) => {
              event.preventDefault()
              showSection('plans')
            }}
          >
            {waitingForEntry ? tp('viewConditions') : tp('viewPlans')}{' '}
            <span>{waitingForEntry ? '→' : `${deckPlans.length} →`}</span>
          </a>
          {busy && (
            <div className="planning-progress" role="status" aria-live="polite">
              <span className="planning-spinner" />
              {planningBusy
                ? status || tp('preparingPlans')
                : tp('validatingAccount')}
              {planningBusy && (
                <button onClick={() => abort.current?.abort()}>
                  {tp('stopWord')}
                </button>
              )}
            </div>
          )}
          <div
            className="planning-thread"
            ref={chatBox}
            onScroll={() => {
              const box = chatBox.current
              if (box)
                chatFollow.current =
                  box.scrollHeight - box.scrollTop - box.clientHeight < 80
            }}
          >
            <div className="planning-messages" id="frontier-chat-panel">
              {messages.length === 0 && !current && (
                <div className="frontier-welcome">
                  <span className="frontier-welcome-icon" aria-hidden="true">
                    <img src="/icons/nofx-flow.svg" alt="" />
                  </span>
                  <h2>
                    {tp('welcomeL1')}
                    <br />
                    {tp('welcomeL2')}
                  </h2>
                  <p>{tp('welcomeBody')}</p>
                  <div className="frontier-welcome-note">
                    <span>{tp('noteExplore')}</span>
                    <span>{tp('noteCompare')}</span>
                    <span>{tp('noteReview')}</span>
                  </div>
                  <div
                    className="frontier-starters"
                    aria-label={tp('suggestionsAria')}
                  >
                    <button
                      onClick={() =>
                        setInstruction(tp('starter1Prompt'))
                      }
                    >
                      {tp('starter1Label')} <span>↗</span>
                    </button>
                    <button
                      onClick={() =>
                        setInstruction(tp('starter2Prompt'))
                      }
                    >
                      {tp('starter2Label')} <span>↗</span>
                    </button>
                    <button
                      onClick={() =>
                        setInstruction(tp('starter3Prompt'))
                      }
                    >
                      {tp('starter3Label')} <span>↗</span>
                    </button>
                  </div>
                </div>
              )}
              {messages.length === 0 && current && (
                <p className="frontier-plan-hint">{tp('planHint')}</p>
              )}
              {messages
                .filter(
                  (m, i) =>
                    m.role !== 'user' ||
                    i === 0 ||
                    messages[i - 1].role !== 'user' ||
                    messages[i - 1].content !== m.content
                )
                .map((m, i) => (
                  <div key={i} className={'planning-message ' + m.role}>
                    {m.content}
                  </div>
                ))}
            </div>
            <div>
              <PlanningActivity items={trace} busy={planningBusy} />
            </div>
          </div>

          <form
            className="planning-composer"
            onSubmit={(e) => {
              e.preventDefault()
              send()
            }}
          >
            <textarea
              aria-label={tp('ideaAria')}
              value={instruction}
              onChange={(e) => setInstruction(e.target.value)}
              placeholder={tp('composerPlaceholder')}
              maxLength={8000}
              disabled={busy}
            />
            <div>
              <button
                type="button"
                disabled={busy}
                onClick={() =>
                  send(tp('srPrompt'))
                }
              >
                {tp('srBtn')}
              </button>
              {planningBusy ? (
                <button type="button" onClick={() => abort.current?.abort()}>
                  {tp('stopPlanning')}
                </button>
              ) : (
                <button type="submit" disabled={busy || !instruction.trim()}>
                  {tp('sendBtn')}
                </button>
              )}
            </div>
          </form>
          <div className="planning-review">
            {current ? (
              <>
                <b>{current.plan.idea.name}</b>
                <p>
                  {stateLabel(run?.state || current.state)} ·{' '}
                  {tp('liveTradingWord')} ·{' '}
                  {accounts.find((a) => a.id === data.accounts[selected])?.name}
                </p>
                {run?.error && <p className="stop-text">{run.error}</p>}
                {current.state === 'draft' ? (
                  <button
                    className="planning-primary"
                    disabled={
                      busy ||
                      (!!exchangeID && data.accounts[selected] !== exchangeID)
                    }
                    onClick={() => {
                      if (!exchangeID) requestReview(current.plan)
                      else void reviewWithAccount(current.plan)
                    }}
                  >
                    {!exchangeID
                      ? tp('connectToTradeBtn')
                      : expired(current.plan, clock)
                        ? tp('refreshReviewBtn')
                        : tp('reviewOrderBtn')}
                  </button>
                ) : run?.state === 'approved' ? (
                  <>
                    <button
                      disabled={busy}
                      onClick={() => runAction('execute', run)}
                    >
                      {tp('placeApproved')}
                    </button>
                    <button
                      disabled={busy}
                      onClick={() => runAction('stop', run)}
                    >
                      {tp('revokeApproval')}
                    </button>
                  </>
                ) : (
                  run &&
                  !['completed', 'cancelled', 'expired'].includes(
                    run.state
                  ) && (
                    <button
                      disabled={busy}
                      onClick={() => runAction('stop', run)}
                    >
                      {tp('stopRemaining')}
                    </button>
                  )
                )}
                <small>{tp('revisionsNote')}</small>
              </>
            ) : (
              <p className="frontier-no-orders">
                <span aria-hidden="true">○</span> {tp('noOrdersNote')}
              </p>
            )}
          </div>
          <details className="planning-history">
            <summary>{tp('historySummary', { count: history.length })}</summary>
            {history.map((h) => (
              <button
                key={h.id}
                disabled={busy}
                onClick={() => {
                  session.current = h.id
                  changeAccount(h.exchange_id)
                  session.current = h.id
                  setSymbol(h.symbol)
                  setSymbolInput(h.symbol)
                  setModelID(h.model_id)
                  setMessages(JSON.parse(h.messages))
                  setSelected('')
                  resetTurn()
                }}
              >
                {h.symbol} · {h.id.slice(0, 8)}
              </button>
            ))}
          </details>
        </aside>
      </div>
      <div className="frontier-portfolio" id="frontier-account">
        <FrontierAccount
          account={account}
          accounts={accounts}
          venue={venue}
          symbol={symbol}
          runs={data.runs}
          busy={busy}
          onView={viewTrade}
          onManual={manualEntry}
          onBusy={setBusy}
          onRefresh={reload}
          onObserve={setObservation}
          onCheck={checkPreviousTrade}
        />
        <details className="planning-tools">
          <summary>
            {tp('prevExecutions', {
              count: data.runs.filter(
                (r) =>
                  r.exchange_id === exchangeID &&
                  ['completed', 'cancelled', 'expired'].includes(r.state)
              ).length,
            })}
          </summary>
          {data.runs
            .filter(
              (r) =>
                r.exchange_id === exchangeID &&
                ['completed', 'cancelled', 'expired'].includes(r.state)
            )
            .map((r) => (
              <div className="planning-run" key={r.id}>
                <b>
                  {r.plan.idea.name} · {stateLabel(r.state)}
                </b>
                {r.error && <p className="stop-text">{r.error}</p>}
                <table>
                  <thead>
                    <tr>
                      <th>{tp('colType')}</th>
                      <th>{tp('colNativeId')}</th>
                      <th>{tp('colState')}</th>
                      <th>{tp('colFilledQty')}</th>
                    </tr>
                  </thead>
                  <tbody>
                    {r.orders.map((o) => (
                      <tr key={o.client_id}>
                        <td>{o.role}</td>
                        <td>{o.order_id || tp('unconfirmed')}</td>
                        <td>{orderStateLabel(o.status)}</td>
                        <td>{format(o.filled)}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            ))}
        </details>{' '}
      </div>
      {review && (
        <div className="planning-modal-backdrop">
          <section
            role="dialog"
            aria-modal="true"
            aria-labelledby="planning-approval-title"
            className="planning-modal"
          >
            <h2 id="planning-approval-title">
              {tp('placeTitle', {
                side: sideWord(review.idea.side),
                symbol: review.snapshot.symbol,
              })}
            </h2>
            <p>
              {account?.name} · {review.snapshot.venue} ·{' '}
              {review.snapshot.symbol} · {sideWord(review.idea.side)}
            </p>
            <div className="planning-price-row">
              <span>
                {review.idea.execution.kind === 'market'
                  ? tp('estMarketEntry')
                  : tp('entryWord')}{' '}
                {format(review.idea.entry)}
              </span>
              <span>
                {tp('stopLossWord')} {format(review.idea.stop)}
              </span>
              <span>
                {tp('targetWord')} {format(review.idea.target)}
              </span>
            </div>
            <p>
              {tp('totalQtyLine', {
                qty: format(review.quantity),
                risk: format(review.risk),
                quote: review.snapshot.quote_asset,
                count: review.orders.length || 1,
                lev: review.constraints.leverage || 1,
              })}
            </p>
            <PlanFunding plan={review} />
            {reviewReplacement && (
              <p role="note">
                {tp('replaceNote', {
                  symbol: reviewReplacement.plan.snapshot.symbol,
                })}
              </p>
            )}
            <p>{tp('qtyLocked')}</p>
            <details>
              <summary>{tp('execDetailsSummary')}</summary>
              <p>
                {review.idea.execution.kind === 'market'
                  ? tp('marketExecBody')
                  : tp('limitExecBody')}
                {tp('execBodyTail')}
              </p>
            </details>
            <table>
              <thead>
                <tr>
                  <th>
                    {review.idea.execution.kind === 'market'
                      ? tp('colExecEstimate')
                      : tp('colLimitPrice')}
                  </th>
                  <th>{tp('colQuantity')}</th>
                  <th>{tp('colRelease')}</th>
                </tr>
              </thead>
              <tbody>
                {review.orders.map((o) => (
                  <tr key={o.index}>
                    <td>{format(o.price)}</td>
                    <td>{format(o.quantity)}</td>
                    <td>{tp('secondsCell', { seconds: o.offset_seconds })}</td>
                  </tr>
                ))}
              </tbody>
            </table>
            <details>
              <summary>{tp('lockedRef')}</summary>
              <code>{review.hash}</code>
            </details>
            <div>
              <button disabled={busy} onClick={() => setReview(null)}>
                {tp('backToReview')}
              </button>
              <button
                className="planning-primary"
                disabled={busy || expired(review, clock)}
                onClick={approveAndExecute}
              >
                {tp('confirmPlace')}
              </button>
            </div>
          </section>
        </div>
      )}
      {builder && (
        <div className="planning-modal-backdrop">
          <section role="dialog" aria-modal="true" className="planning-modal">
            <h2>{tp('manualTitle', { symbol })}</h2>
            <p>
              {tp('manualMeta', {
                account: account?.name || '',
                venue,
                lev: leverage,
              })}
            </p>
            <label>
              {tp('leverageLabel')}
              <select
                aria-label={tp('manualLevAria')}
                value={leverage}
                onChange={(e) => setLeverage(Number(e.target.value))}
              >
                {[1, 2, 3, 5, 10, 20].map((value) => (
                  <option key={value} value={value}>
                    {value}x
                  </option>
                ))}
              </select>
            </label>
            <select
              aria-label={tp('methodAria')}
              value={builderIdea.execution.kind}
              onChange={(e) =>
                setBuilderIdea({
                  ...builderIdea,
                  execution: {
                    kind: e.target.value as Idea['execution']['kind'],
                    ...(e.target.value === 'twap'
                      ? { slices: 4, interval_seconds: 30 }
                      : {}),
                  },
                })
              }
            >
              <option value="market">{tp('optMarket')}</option>
              <option value="limit">{tp('optLimit')}</option>
              <option value="ladder">{tp('optLadder')}</option>
              <option value="twap">{tp('optTwap')}</option>
            </select>
            <select
              aria-label={tp('directionAria')}
              value={builderIdea.side}
              onChange={(e) =>
                setBuilderIdea({
                  ...builderIdea,
                  side: e.target.value as Idea['side'],
                })
              }
            >
              <option value="long">{tp('optLong')}</option>
              <option value="short">{tp('optShort')}</option>
            </select>
            {builderIdea.execution.kind === 'market' && (
              <p>{tp('marketDraftNote')}</p>
            )}
            {(['entry', 'stop', 'target'] as const)
              .filter(
                (k) => k !== 'entry' || builderIdea.execution.kind !== 'market'
              )
              .map((k) => (
                <label key={k}>
                  {
                    {
                      name: tp('fieldName'),
                      entry: tp('fieldLimitPrice'),
                      stop: tp('fieldStop'),
                      target: tp('fieldTarget'),
                    }[k]
                  }
                  <input
                    value={builderIdea[k]}
                    onChange={(e) =>
                      setBuilderIdea({ ...builderIdea, [k]: e.target.value })
                    }
                  />
                </label>
              ))}
            {builderIdea.execution.kind === 'ladder' && (
              <label>
                {tp('ladderLabel')}
                <textarea
                  placeholder={'82000 0.3\n81500 0.3\n81000 0.4'}
                  value={levels}
                  onChange={(e) => setLevels(e.target.value)}
                />
              </label>
            )}
            {builderIdea.execution.kind === 'twap' && (
              <>
                <label>
                  {tp('slicesLabel')}
                  <input
                    value={builderIdea.execution.slices}
                    onChange={(e) =>
                      setBuilderIdea({
                        ...builderIdea,
                        execution: {
                          ...builderIdea.execution,
                          slices: Number(e.target.value),
                        },
                      })
                    }
                  />
                </label>
                <label>
                  {tp('intervalLabel')}
                  <input
                    value={builderIdea.execution.interval_seconds}
                    onChange={(e) =>
                      setBuilderIdea({
                        ...builderIdea,
                        execution: {
                          ...builderIdea.execution,
                          interval_seconds: Number(e.target.value),
                        },
                      })
                    }
                  />
                </label>
              </>
            )}
            <p>{tp('draftOnlyNote')}</p>
            <button disabled={busy} onClick={() => setBuilder(false)}>
              {t('cancel', language)}
            </button>
            <button disabled={busy} onClick={saveBuilder}>
              {tp('reviewOrderBtn')}
            </button>
          </section>
        </div>
      )}
    </div>
  )
}
