import {
  CandlestickSeries,
  HistogramSeries,
  LineStyle,
  createChart,
  type IChartApi,
  type IChartApiBase,
  type IPriceLine,
  type IPrimitivePaneRenderer,
  type IPrimitivePaneView,
  type ISeriesApi,
  type ISeriesPrimitive,
  type SeriesAttachedParameter,
  type SeriesType,
  type Time,
  type UTCTimestamp,
} from 'lightweight-charts'
import type {
  ChartContext,
  Drawing,
  Plan,
  PlanningChart,
} from './planning'
import { chartThemeColors, onThemeChange } from './chartTheme'

// Planning chart rendered with the open-source lightweight-charts library.
// This module replaces the former TradingView charting_library integration
// (web/public/planning/chart.js + the private vendor submodule) while keeping
// the WorkspaceChart surface that TradingPlanningPage consumes through
// lib/planning.ts: same callbacks, same REST/SSE market-data flow, same plan
// overlay semantics. Features the proprietary widget provided that have no
// equivalent here (freehand drawing toolbar, built-in studies, savable chart
// layouts) are intentionally absent rather than silently blank: the chart
// always renders candles, volume and the plan/AI overlays the app draws.

export const resolutions: Record<string, string> = {
  '1': '1m',
  '5': '5m',
  '15': '15m',
  '60': '1h',
  '240': '4h',
  '1D': '1d',
}

export interface CandleRow {
  time: number
  open: string | number
  high: string | number
  low: string | number
  close: string | number
  volume: string | number
}

interface CandlePage {
  candles?: CandleRow[]
  stale?: boolean
  mode?: string
  [key: string]: unknown
}

const toBar = (c: CandleRow) => ({
  time: c.time as UTCTimestamp,
  open: Number(c.open),
  high: Number(c.high),
  low: Number(c.low),
  close: Number(c.close),
  volume: Number(c.volume),
})

export const ticker = (v: string, s: string) => v.toUpperCase() + ':' + s

export function instrument(name: string): { venue: string; symbol: string } {
  const at = name.indexOf(':')
  const venue = name.slice(0, at)
  const symbol = name.slice(at + 1)
  if (
    !venue ||
    !symbol ||
    !/^(?:[a-z0-9]{1,16}:)?[A-Z0-9\p{Script=Han}-]{1,40}$/u.test(symbol) ||
    !['binance', 'okx', 'hyperliquid'].includes(venue.toLowerCase())
  )
    throw new Error('Invalid symbol format')
  return { venue: venue.toLowerCase(), symbol }
}

export function candleQuery(
  info: { ticker?: string; name?: string },
  resolution: string,
  extra: Record<string, string> = {}
): string {
  const { venue, symbol } = instrument(info.ticker || info.name || '')
  return new URLSearchParams({
    venue,
    symbol,
    interval: resolutions[resolution],
    ...extra,
  }).toString()
}

// --- Overlay shapes drawn through a series primitive -------------------------

type Shape =
  | {
      type: 'rect'
      t1: number
      p1: number
      t2: number
      p2: number
      color: string
      fill: string
      lineWidth: number
    }
  | {
      type: 'line'
      t1: number
      p1: number
      t2: number
      p2: number
      color: string
      lineWidth: number
      dashed: boolean
    }
  | {
      type: 'hline'
      price: number
      color: string
      lineWidth: number
      dashed: boolean
    }
  | {
      type: 'text'
      t: number
      p: number
      text: string
      color: string
      bold: boolean
      fontSize: number
    }

class ShapeRenderer implements IPrimitivePaneRenderer {
  constructor(private owner: ShapePrimitive) {}
  draw(target: Parameters<IPrimitivePaneRenderer['draw']>[0]): void {
    const owner = this.owner
    const chart = owner.chartApi
    const series = owner.seriesApi
    if (!chart || !series) return
    target.useMediaCoordinateSpace(({ context: ctx, mediaSize }) => {
      const timeScale = chart.timeScale()
      const x = (t: number) => timeScale.timeToCoordinate(t as UTCTimestamp)
      const y = (p: number) => series.priceToCoordinate(p)
      for (const shape of owner.shapes) {
        ctx.save()
        if (shape.type === 'rect') {
          const x1 = x(shape.t1)
          const x2 = x(shape.t2)
          const y1 = y(shape.p1)
          const y2 = y(shape.p2)
          if (x1 === null || x2 === null || y1 === null || y2 === null) {
            ctx.restore()
            continue
          }
          const left = Math.min(x1, x2)
          const top = Math.min(y1, y2)
          const w = Math.abs(x2 - x1)
          const h = Math.abs(y2 - y1)
          ctx.fillStyle = shape.fill
          ctx.fillRect(left, top, w, h)
          ctx.strokeStyle = shape.color
          ctx.lineWidth = shape.lineWidth
          ctx.strokeRect(left, top, w, h)
        } else if (shape.type === 'line') {
          const x1 = x(shape.t1)
          const x2 = x(shape.t2)
          const y1 = y(shape.p1)
          const y2 = y(shape.p2)
          if (x1 === null || x2 === null || y1 === null || y2 === null) {
            ctx.restore()
            continue
          }
          ctx.strokeStyle = shape.color
          ctx.lineWidth = shape.lineWidth
          ctx.setLineDash(shape.dashed ? [6, 4] : [])
          ctx.beginPath()
          ctx.moveTo(x1, y1)
          ctx.lineTo(x2, y2)
          ctx.stroke()
        } else if (shape.type === 'hline') {
          const yv = y(shape.price)
          if (yv === null) {
            ctx.restore()
            continue
          }
          ctx.strokeStyle = shape.color
          ctx.lineWidth = shape.lineWidth
          ctx.setLineDash(shape.dashed ? [6, 4] : [])
          ctx.beginPath()
          ctx.moveTo(0, yv)
          ctx.lineTo(mediaSize.width, yv)
          ctx.stroke()
        } else {
          const xv = x(shape.t)
          const yv = y(shape.p)
          if (xv === null || yv === null) {
            ctx.restore()
            continue
          }
          ctx.fillStyle = shape.color
          ctx.font = `${shape.bold ? '600 ' : ''}${shape.fontSize}px -apple-system, 'Segoe UI', Roboto, sans-serif`
          ctx.textBaseline = 'bottom'
          ctx.fillText(shape.text, xv + 2, yv - 2)
        }
        ctx.restore()
      }
    })
  }
}

class ShapeView implements IPrimitivePaneView {
  private inner: ShapeRenderer
  constructor(
    owner: ShapePrimitive,
    private order: 'bottom' | 'top'
  ) {
    this.inner = new ShapeRenderer(owner)
  }
  zOrder(): 'bottom' | 'top' {
    return this.order
  }
  renderer(): IPrimitivePaneRenderer {
    return this.inner
  }
}

class ShapePrimitive implements ISeriesPrimitive {
  shapes: Shape[] = []
  chartApi: IChartApiBase<Time> | null = null
  seriesApi: ISeriesApi<SeriesType, Time> | null = null
  private requestUpdate: (() => void) | null = null
  private view: ShapeView
  constructor(order: 'bottom' | 'top') {
    this.view = new ShapeView(this, order)
  }
  attached(param: SeriesAttachedParameter): void {
    this.chartApi = param.chart
    this.seriesApi = param.series
    this.requestUpdate = param.requestUpdate
  }
  detached(): void {
    this.chartApi = null
    this.seriesApi = null
    this.requestUpdate = null
  }
  paneViews(): IPrimitivePaneView[] {
    return [this.view]
  }
  setShapes(shapes: Shape[]): void {
    this.shapes = shapes
    this.requestUpdate?.()
  }
}

const hexToRgba = (hex: string, alpha: number): string => {
  const n = parseInt(hex.slice(1), 16)
  return `rgba(${(n >> 16) & 255},${(n >> 8) & 255},${n & 255},${alpha})`
}

// --- WorkspaceChart ----------------------------------------------------------

export interface WorkspaceChartOptions {
  venue: string
  symbol: string
  resolution?: string
  onStatus?: (message: string, isError: boolean) => void
  onPrice?: (candle: CandleRow, data: CandlePage) => void
  onContext?: (context: ChartContext) => void
  onError?: (message: string) => void
  onAvailability?: (available: boolean, message?: string) => void
  onAnnotations?: (state: AnnotationState) => void
}

export interface AnnotationState {
  total: number
  visible: number
  expanded: boolean
  shown: boolean
  comparing: boolean
  items: Drawing[]
}

interface FeedStreamHandle {
  close(): void
}

function planningAuthHeaders(): Record<string, string> {
  const headers: Record<string, string> = {}
  try {
    const token =
      typeof localStorage !== 'undefined'
        ? localStorage.getItem('auth_token')
        : null
    if (token) {
      headers['Authorization'] = `Bearer ${token}`
    }
  } catch {
    /* ignore storage access errors in non-browser test runners */
  }
  return headers
}

interface FeedConnection {
  key: string
  venue: string
  symbol: string
  resolution: string
  source: FeedStreamHandle | null
  last: number
  gap: boolean
}

export class WorkspaceChart implements PlanningChart {
  venue: string
  symbol: string
  resolution: string
  private onStatus: (message: string, isError: boolean) => void
  private onPrice: (candle: CandleRow, data: CandlePage) => void
  private onContext: (context: ChartContext) => void
  private onError: (message: string) => void
  private onAvailability: (available: boolean, message?: string) => void
  private onAnnotations: (state: AnnotationState) => void

  private chart: IChartApi | null = null
  private candleSeries: ISeriesApi<'Candlestick'> | null = null
  private volumeSeries: ISeriesApi<'Histogram'> | null = null
  private planBg = new ShapePrimitive('bottom')
  private planFg = new ShapePrimitive('top')
  private aiFg = new ShapePrimitive('top')
  private priceLines: IPriceLine[] = []

  private connection: FeedConnection | null = null
  private lastTimes = new Map<string, number>()
  private barTimes = new Map<string, number[]>()
  private priceData = new Map<string, CandlePage>()
  private candleData = new Map<string, CandleRow[]>()
  private dataLoaded = false
  private dataReadyWaiters: Array<() => void> = []
  private plan: Plan | null = null
  private planPhase = 'draft'
  private planKey = ''
  private plotVersion = 0
  private comparisonPlans: Plan[] = []
  private aiDrawings: Drawing[] = []
  private aiCandidates: Drawing[] = []
  private aiVersion = 0
  private aiRequest = 0
  private expandedAI = false
  private showAI = true
  private paused = false
  private disposed = false
  private switching = false
  private lastReceived = 0
  private loadError = ''
  private ready: Promise<void>
  private readyResolve: () => void = () => {}
  private readyTimer: ReturnType<typeof setTimeout> | undefined
  private ageTimer: ReturnType<typeof setInterval> | undefined
  private comparisonViewportTimer: ReturnType<typeof setTimeout> | undefined
  private unsubscribeTheme: (() => void) | null = null

  /** Re-apply layout/grid/candle colors after a theme switch. */
  private applyThemeColors() {
    if (!this.chart || this.disposed) return
    const theme = chartThemeColors()
    this.chart.applyOptions({
      layout: {
        background: { color: theme.background },
        textColor: theme.textColor,
      },
      grid: {
        vertLines: { color: theme.gridColor },
        horzLines: { color: theme.gridColor },
      },
    })
    this.candleSeries?.applyOptions({
      upColor: theme.upColor,
      downColor: theme.downColor,
      borderUpColor: theme.upColor,
      borderDownColor: theme.downColor,
      wickUpColor: theme.upColor,
      wickDownColor: theme.downColor,
    })
  }
  private comparisonViewportKey = ''
  private loadGeneration = 0

  constructor(options: WorkspaceChartOptions) {
    const {
      venue,
      symbol,
      resolution = '60',
      onStatus,
      onPrice,
      onContext,
      onError,
      onAvailability,
      onAnnotations,
    } = options
    this.venue = venue
    this.symbol = symbol
    this.resolution = resolutions[resolution] ? resolution : '60'
    this.onStatus = onStatus || (() => {})
    this.onPrice = onPrice || (() => {})
    this.onContext = onContext || (() => {})
    this.onError = onError || (() => {})
    this.onAvailability = onAvailability || (() => {})
    this.onAnnotations = onAnnotations || (() => {})
    this.ready = new Promise((resolve) => {
      this.readyResolve = resolve
    })

    const container =
      typeof document !== 'undefined'
        ? document.getElementById('chart-container')
        : null
    if (!container) {
      this.loadError =
        'Chart container did not load. Restart the updated terminal and try again.'
      this.onAvailability(false, this.loadError)
      this.readyResolve()
      this.onError(this.loadError)
      return
    }
    this.readyTimer = setTimeout(() => {
      if (this.dataLoaded || this.disposed) return
      this.loadError =
        'Chart timed out. Check the market connection and restart the updated terminal.'
      this.onAvailability(false, this.loadError)
      this.readyResolve()
    }, 20000)

    const theme = chartThemeColors()
    this.chart = createChart(container, {
      autoSize: true,
      layout: {
        background: { color: theme.background },
        textColor: theme.textColor,
      },
      grid: {
        vertLines: { color: theme.gridColor },
        horzLines: { color: theme.gridColor },
      },
      timeScale: { timeVisible: true, secondsVisible: false },
    })
    this.unsubscribeTheme = onThemeChange(() => this.applyThemeColors())
    this.candleSeries = this.chart.addSeries(CandlestickSeries, {
      upColor: theme.upColor,
      downColor: theme.downColor,
      borderUpColor: theme.upColor,
      borderDownColor: theme.downColor,
      wickUpColor: theme.upColor,
      wickDownColor: theme.downColor,
    })
    this.volumeSeries = this.chart.addSeries(HistogramSeries, {
      priceFormat: { type: 'volume' },
      priceScaleId: '',
      lastValueVisible: false,
      priceLineVisible: false,
    })
    this.chart.priceScale('').applyOptions({
      scaleMargins: { top: 0.84, bottom: 0 },
    })
    this.candleSeries.priceScale().applyOptions({
      scaleMargins: { top: 0.06, bottom: 0.18 },
    })
    this.candleSeries.attachPrimitive(this.planBg)
    this.candleSeries.attachPrimitive(this.planFg)
    this.candleSeries.attachPrimitive(this.aiFg)
    this.chart
      .timeScale()
      .subscribeVisibleLogicalRangeChange(() => this.queueComparisonViewport())
    this.ageTimer = setInterval(() => {
      if (
        !this.paused &&
        this.lastReceived &&
        Date.now() - this.lastReceived > 15000
      )
        this.onStatus('Market updates interrupted · stale data', true)
    }, 1000)
    void this.loadMarket()
  }

  // Kept prototype-pure (no `this` state) so tests can exercise the venue
  // routing/validation without constructing a chart.
  query(
    info: { ticker?: string; name?: string },
    resolution: string,
    extra: Record<string, string> = {}
  ): string {
    return candleQuery(info, resolution, extra)
  }

  context(): ChartContext {
    let visible: { from: number; to: number } | undefined
    try {
      if (!this.disposed && this.chart && this.dataLoaded) {
        const range = this.chart.timeScale().getVisibleRange()
        if (
          range &&
          Number.isFinite(range.from) &&
          Number.isFinite(range.to) &&
          Number(range.to) > Number(range.from)
        ) {
          const from = Math.max(0, Math.floor(Number(range.from)))
          const to = Math.min(
            Math.floor(Number(range.to)),
            Math.floor(Date.now() / 1000) + 1
          )
          if (to > from) visible = { from, to }
        }
      }
    } catch {
      /* time scale is not ready yet */
    }
    return {
      venue: this.venue,
      symbol: this.symbol,
      interval: resolutions[this.resolution],
      resolution: this.resolution,
      ...(visible
        ? { visible_from: visible.from, visible_to: visible.to }
        : {}),
    }
  }

  async whenReady(): Promise<void> {
    await this.ready
    if (!this.chart || this.disposed)
      throw new Error(this.loadError || 'Chart is not ready yet. Try again.')
  }

  private whenDataReady(): Promise<void> {
    if (this.dataLoaded) return Promise.resolve()
    return new Promise((resolve) => this.dataReadyWaiters.push(resolve))
  }

  private markDataLoaded(): void {
    this.dataLoaded = true
    clearTimeout(this.readyTimer)
    this.readyResolve()
    const waiters = this.dataReadyWaiters
    this.dataReadyWaiters = []
    for (const resolve of waiters) resolve()
  }

  private async json(path: string): Promise<CandlePage> {
    const response = await fetch(path, {
      credentials: 'same-origin',
      headers: planningAuthHeaders(),
    })
    const data = (await response.json()) as CandlePage & { error?: string }
    if (!response.ok)
      throw new Error(data.error || 'Market data request failed')
    return data
  }

  // Native endpoints cap pages at 300; countBack may span multiple pages.
  private async history(
    info: { ticker?: string; name?: string },
    resolution: string,
    to: number,
    count: number
  ): Promise<CandlePage & { exhausted: boolean }> {
    const rows = new Map<number, CandleRow>()
    let cursor = Math.min(to, Math.floor(Date.now() / 1000) + 1)
    let exhausted = false
    let metadata: CandlePage = {}
    for (let page = 0; page < 16 && rows.size < count; page++) {
      const data = await this.json(
        '/api/planning/candles?' +
          this.query(info, resolution, {
            limit: String(Math.min(300, count - rows.size)),
            to: String(cursor),
          })
      )
      if (!page) metadata = data
      const batch = (data.candles || [])
        .filter((r) => r.time < cursor)
        .sort((a, b) => a.time - b.time)
      if (!batch.length) {
        exhausted = true
        break
      }
      for (const row of batch) rows.set(row.time, row)
      cursor = batch[0].time
    }
    return {
      ...metadata,
      candles: [...rows.values()].sort((a, b) => a.time - b.time),
      exhausted,
    }
  }

  private rememberCandles(key: string, rows: CandleRow[]): void {
    if (!this.candleData.has(key) && this.candleData.size >= 24)
      this.candleData.delete(this.candleData.keys().next().value as string)
    const merged = new Map(
      (this.candleData.get(key) || []).map((r) => [r.time, r] as const)
    )
    for (const row of rows) merged.set(row.time, row)
    this.candleData.set(
      key,
      [...merged.values()].sort((a, b) => a.time - b.time).slice(-4800)
    )
  }

  private currentKey(): string {
    return this.query(
      { ticker: ticker(this.venue, this.symbol) },
      this.resolution
    )
  }

  private applyCandles(rows: CandleRow[]): void {
    if (!this.candleSeries || !this.volumeSeries) return
    const bars = rows.map(toBar)
    this.candleSeries.setData(bars)
    this.volumeSeries.setData(
      bars.map((b) => ({
        time: b.time,
        value: b.volume,
        color:
          b.close >= b.open ? 'rgba(46,139,87,0.45)' : 'rgba(214,67,58,0.45)',
      }))
    )
  }

  private async loadMarket(): Promise<void> {
    const generation = ++this.loadGeneration
    const info = { ticker: ticker(this.venue, this.symbol) }
    const key = this.currentKey()
    try {
      const data = await this.history(
        info,
        this.resolution,
        Math.floor(Date.now() / 1000) + 1,
        300
      )
      if (this.disposed || generation !== this.loadGeneration) return
      const rows = data.candles || []
      this.rememberCandles(key, rows)
      this.applyCandles(rows)
      if (rows.length) {
        this.priceData.set(key, data)
        this.barTimes.set(
          key,
          rows.slice(-20).map((r) => r.time)
        )
        this.lastTimes.set(key, rows[rows.length - 1].time)
        this.onAvailability(true)
        this.onPrice(rows[rows.length - 1], data)
        this.markDataLoaded()
        setTimeout(() => this.redrawPlan(), 0)
      } else {
        this.onAvailability(
          false,
          'The exchange returned no candles for this market. Check the symbol and try again.'
        )
        this.markDataLoaded()
      }
    } catch (e) {
      if (this.disposed || generation !== this.loadGeneration) return
      this.onAvailability(
        false,
        'Could not load candles for this market:' + (e as Error).message
      )
      this.onStatus('Market data read failed', true)
      this.onError((e as Error).message)
      this.markDataLoaded()
    }
    if (!this.disposed && generation === this.loadGeneration) this.connect()
  }

  private connect(): void {
    if (this.disposed || this.paused) return
    this.disconnect()
    const connection: FeedConnection = {
      key: this.currentKey(),
      venue: this.venue,
      symbol: this.symbol,
      resolution: this.resolution,
      source: null,
      last: this.lastTimes.get(this.currentKey()) || 0,
      gap: false,
    }
    this.connection = connection
    let closed = false
    let controller: AbortController | null = null
    let reconnectTimer: ReturnType<typeof setTimeout> | null = null
    const source: FeedStreamHandle = {
      close: () => {
        closed = true
        if (reconnectTimer !== null) {
          clearTimeout(reconnectTimer)
          reconnectTimer = null
        }
        controller?.abort()
      },
    }
    connection.source = source
    let pending = Promise.resolve()

    const pump = async () => {
      while (
        !closed &&
        !this.disposed &&
        !this.paused &&
        this.connection === connection &&
        connection.source === source
      ) {
        controller = new AbortController()
        try {
          const response = await fetch('/api/planning/feed?' + connection.key, {
            credentials: 'same-origin',
            headers: planningAuthHeaders(),
            signal: controller.signal,
          })
          if (!response.ok || !response.body) {
            if (response.status === 401 || response.status === 403) {
              this.onStatus('Market feed authentication required', true)
              return
            }
            throw new Error(`HTTP ${response.status}`)
          }
          const reader = response.body.getReader()
          const decoder = new TextDecoder()
          let buffer = ''
          try {
            for (;;) {
              const { done, value } = await reader.read()
              buffer += decoder.decode(value, { stream: !done })
              buffer = buffer.replace(/\r\n/g, '\n')
              let at: number
              while ((at = buffer.indexOf('\n\n')) >= 0) {
                const frame = buffer.slice(0, at)
                buffer = buffer.slice(at + 2)
                for (const line of frame.split('\n')) {
                  if (line.startsWith('data: ')) {
                    const payload = line.slice(6)
                    pending = pending.then(() =>
                      this.receive(connection, source, payload)
                    )
                  }
                }
              }
              if (done) break
            }
          } finally {
            await reader.cancel().catch(() => {})
          }
        } catch {
          if (closed || this.disposed || this.paused) return
        }
        if (
          !closed &&
          !this.disposed &&
          !this.paused &&
          this.connection === connection &&
          connection.source === source &&
          connection.venue === this.venue &&
          connection.symbol === this.symbol &&
          connection.resolution === this.resolution
        ) {
          this.onStatus('Market feed disconnected · reconnecting', true)
          await new Promise<void>((resolve) => {
            reconnectTimer = setTimeout(() => {
              reconnectTimer = null
              resolve()
            }, 3000)
          })
        }
      }
    }
    void pump()
  }

  private disconnect(): void {
    this.connection?.source?.close()
    this.connection = null
  }

  private async receive(
    connection: FeedConnection,
    source: FeedStreamHandle,
    rawData: string
  ): Promise<void> {
    if (this.connection !== connection || connection.source !== source || this.paused)
      return
    try {
      const message = JSON.parse(rawData) as {
        type: string
        data?: CandlePage & { message?: string }
      }
      if (message.type === 'feed_error') {
        this.onStatus('Market feed unavailable · reconnecting', true)
        if (!this.barTimes.has(connection.key))
          this.onAvailability(
            false,
            'Could not load candles for this market:' +
              (message.data?.message || 'Market feed connection failed')
          )
        return
      }
      if (message.type !== 'candles' || !message.data) return
      const data = message.data
      const rows = data.candles || []
      this.rememberCandles(connection.key, rows)
      const step =
        connection.resolution === '1D'
          ? 86400
          : Number(connection.resolution) * 60
      let batch = rows.map(toBar).sort((a, b) => a.time - b.time)
      const first = batch.find((b) => b.time > connection.last)
      if (connection.last && first && first.time > connection.last + step) {
        this.onStatus('Backfilling missing candles…', true)
        const missing = await this.history(
          { ticker: ticker(connection.venue, connection.symbol) },
          connection.resolution,
          first.time,
          Math.min(
            4800,
            Math.ceil((first.time - connection.last) / step)
          )
        )
        batch = [...(missing.candles || []).map(toBar), ...batch].sort(
          (a, b) => a.time - b.time
        )
      }
      // A late response from a closed/replaced stream must never mutate the chart.
      if (
        this.connection !== connection ||
        connection.source !== source ||
        this.paused ||
        this.disposed
      )
        return
      const forward = batch.filter((b) => b.time >= connection.last)
      let cursor = connection.last
      const gap = forward.some((b) => {
        if (cursor && b.time > cursor + step) return true
        cursor = b.time
        return false
      })
      if (gap) {
        this.onStatus('Candle gap detected · reload the chart', true)
        if (!connection.gap) {
          connection.gap = true
          // Equivalent of the old datafeed reset: reload the visible history.
          void this.loadMarket()
        }
        return // Never fabricate OHLC or append across a missing interval.
      }
      connection.gap = false
      for (const bar of forward) {
        this.candleSeries?.update(bar)
        this.volumeSeries?.update({
          time: bar.time,
          value: bar.volume,
          color:
            bar.close >= bar.open
              ? 'rgba(46,139,87,0.45)'
              : 'rgba(214,67,58,0.45)',
        })
        connection.last = bar.time
      }
      if (
        connection.venue === this.venue &&
        connection.symbol === this.symbol &&
        connection.resolution === this.resolution
      ) {
        const previous = this.barTimes.get(connection.key) || []
        if (!rows.length) {
          this.onStatus('No candles available for this market', true)
          if (!previous.length)
            this.onAvailability(
              false,
              'The exchange returned no candles for this market. Check the symbol and try again.'
            )
          return
        }
        if (previous.length && rows[rows.length - 1].time < previous[previous.length - 1])
          return
        this.lastReceived = Date.now()
        this.onAvailability(true)
        const next = [
          ...new Set([
            ...previous,
            ...rows
              .filter((r) => !previous.length || r.time >= previous[previous.length - 1])
              .map((r) => r.time),
          ]),
        ]
          .sort((a, b) => a - b)
          .slice(-20)
        this.barTimes.set(connection.key, next)
        this.lastTimes.set(connection.key, next[next.length - 1])
        this.onStatus(
          data.stale
            ? 'Market data is stale'
            : data.mode === 'demo'
              ? 'Demo data · not live prices'
              : 'Market feed active · updates every 3 seconds',
          Boolean(data.stale)
        )
        if (rows.length) this.onPrice(rows[rows.length - 1], data)
        this.priceData.set(connection.key, data)
      }
    } catch {
      this.onStatus('Invalid market data', true)
    }
  }

  pause(value: boolean): void {
    this.paused = value
    if (value) {
      this.connection?.source?.close()
      if (this.connection) this.connection.source = null
    } else if (this.connection && !this.connection.source) {
      this.connect()
    }
    this.onStatus(
      value ? 'Market feed paused' : 'Reconnecting market feed…',
      value
    )
  }

  async setContext(
    venue: string,
    symbol: string,
    resolution: string = this.resolution
  ): Promise<void> {
    instrument(ticker(venue, symbol))
    await this.whenReady()
    this.plotVersion++
    this.removeOverlays()
    this.clearAI()
    this.planKey = ''
    this.plan = null
    this.comparisonPlans = []
    const changed =
      venue !== this.venue ||
      symbol !== this.symbol ||
      resolution !== this.resolution
    this.venue = venue
    this.symbol = symbol
    this.resolution = resolution
    this.lastReceived = 0
    this.onContext(this.context())
    if (!changed && this.dataLoaded) return
    this.dataLoaded = false
    this.onAvailability(false, 'Loading ' + symbol + ' candles…')
    this.onStatus('Connecting market feed…', false)
    this.disconnect()
    const load = this.loadMarket()
    let timer: ReturnType<typeof setTimeout> | undefined
    try {
      await Promise.race([
        load,
        new Promise<never>((_resolve, reject) => {
          timer = setTimeout(
            () =>
              reject(
                new Error(
                  'Market chart timed out. Check the connection and try again.'
                )
              ),
            20000
          )
        }),
      ])
    } finally {
      clearTimeout(timer)
    }
  }

  async setResolution(r: string): Promise<void> {
    if (!resolutions[r]) return
    await this.whenReady()
    if (this.resolution === r) return
    this.clearAI()
    this.resolution = r
    this.onContext(this.context())
    this.switching = true
    this.plotVersion++
    this.removeOverlays()
    this.planKey = ''
    this.dataLoaded = false
    this.disconnect()
    try {
      await this.loadMarket()
    } finally {
      this.switching = false
      this.redrawPlan()
      this.restorePrice()
    }
  }

  private removeOverlays(): void {
    if (this.candleSeries)
      for (const line of this.priceLines) {
        try {
          this.candleSeries.removePriceLine(line)
        } catch {
          /* already detached */
        }
      }
    this.priceLines = []
    this.planBg.setShapes([])
    this.planFg.setShapes([])
  }

  private restorePrice(): void {
    const data = this.priceData.get(this.currentKey())
    if (data?.candles?.length)
      this.onPrice(data.candles[data.candles.length - 1], data)
  }

  private redrawPlan(): void {
    if (this.switching) return
    if (!this.plan) return
    this.planKey = ''
    void this.plot(this.plan, this.planPhase, this.comparisonPlans)
  }

  private queueComparisonViewport(): void {
    if (this.disposed || this.comparisonPlans.length < 2) return
    let range: { from: number; to: number } | null = null
    try {
      const r = this.chart?.timeScale().getVisibleRange()
      if (r) range = { from: Number(r.from), to: Number(r.to) }
    } catch {
      return
    }
    if (
      !range ||
      !Number.isFinite(range.from) ||
      !Number.isFinite(range.to) ||
      range.to <= range.from
    )
      return
    const key = [
      this.venue,
      this.symbol,
      this.resolution,
      Math.round(range.from),
      Math.round(range.to),
    ].join(':')
    // Shape updates and price ticks can emit an unchanged viewport.
    // Rebuilding its shapes again would create a redraw feedback loop.
    if (key === this.comparisonViewportKey) return
    this.comparisonViewportKey = key
    clearTimeout(this.comparisonViewportTimer)
    this.comparisonViewportTimer = setTimeout(() => {
      if (!this.disposed && this.comparisonPlans.length >= 2) this.redrawPlan()
    }, 180)
  }

  async plot(
    plan: Plan | null,
    phase: string = 'draft',
    comparisons: Plan[] = []
  ): Promise<void> {
    const comparisonPlans = comparisons
      .filter(
        (p) =>
          p.snapshot.kind === 'perpetual' &&
          p.snapshot.venue === this.venue &&
          p.snapshot.symbol === this.symbol
      )
      .slice(0, 4)
    const key =
      (plan ? plan.hash + phase : '') +
      comparisonPlans.map((p) => p.hash).join(':')
    this.comparisonPlans = comparisonPlans
    if (key === this.planKey && (plan ? this.plan?.hash === plan.hash : !this.plan))
      return
    this.planKey = key
    this.plan = plan
    this.planPhase = phase
    const version = ++this.plotVersion
    await this.ready
    if (!this.chart || this.disposed) return
    if (this.switching) {
      this.planKey = ''
      return
    }
    await this.whenDataReady()
    if (version !== this.plotVersion) return
    this.removeOverlays()
    if (
      !plan ||
      (plan.snapshot.kind && plan.snapshot.kind !== 'perpetual') ||
      plan.snapshot.venue !== this.venue ||
      plan.snapshot.symbol !== this.symbol
    )
      return
    const times = this.barTimes.get(this.currentKey()) || []
    if (times.length < 2) {
      this.planKey = ''
      return
    }
    // Anchor both edges on available candles. Future-only points can snap to
    // the same last candle and collapse a rectangle into an invisible line.
    const start = times[Math.max(0, times.length - 12)]
    const end = times[times.length - 1]
    try {
      if (comparisonPlans.length >= 2) {
        const cached = this.candleData.get(this.currentKey()) || []
        let visible = cached
        try {
          const range = this.chart.timeScale().getVisibleRange()
          if (range && Number(range.to) > Number(range.from))
            visible = cached.filter(
              (r) => r.time >= Number(range.from) && r.time <= Number(range.to)
            )
        } catch {
          /* fall back to all cached candles */
        }
        const comparisonTimes =
          visible.length >= 6 ? visible.map((r) => r.time) : times
        this.paintComparisons(comparisonPlans, plan.id, comparisonTimes)
        if (version === this.plotVersion && this.aiCandidates.length)
          await this.draw(this.aiCandidates.slice(), 'ai')
        return
      }
      const entries: Array<[string, string, string]> = []
      if (plan.idea.execution?.kind === 'ladder') {
        for (const o of plan.orders)
          entries.push([
            'Limit order ' +
              o.index +
              ' · ' +
              Number(o.quantity).toLocaleString('en-US', {
                maximumFractionDigits: 8,
              }),
            o.price,
            '#9b6a14',
          ])
      } else {
        entries.push([
          plan.idea.execution?.kind === 'twap'
            ? 'TWAP · ' +
              plan.orders.length +
              ' slices · T+0s to T+' +
              Math.max(...plan.orders.map((o) => o.offset_seconds)) +
              's'
            : plan.idea.execution?.kind === 'market'
              ? 'Est. market entry'
              : 'Entry',
          plan.idea.entry,
          '#9b6a14',
        ])
      }
      for (const [label, price, color] of [
        ...entries,
        ['Stop loss', plan.idea.stop, '#D6433A'] as [string, string, string],
        ['Take profit', plan.idea.target, '#2E8B57'] as [string, string, string],
      ]) {
        if (!this.candleSeries) continue
        const line = this.candleSeries.createPriceLine({
          price: Number(price),
          color,
          lineWidth: 2,
          lineStyle: LineStyle.Solid,
          axisLabelVisible: true,
          title:
            label +
            (label === 'Stop loss'
              ? ' −' + Number(plan.risk).toFixed(2)
              : label === 'Take profit'
                ? ' +' + Number(plan.reward).toFixed(2)
                : '') +
            ' · ' +
            Number(price).toLocaleString(),
        })
        if (version === this.plotVersion) this.priceLines.push(line)
        else
          try {
            this.candleSeries.removePriceLine(line)
          } catch {
            /* already detached */
          }
      }
      const rects: Shape[] = []
      for (const [p, color] of [
        [plan.idea.stop, '#D6433A'],
        [plan.idea.target, '#2E8B57'],
      ] as Array<[string, string]>) {
        rects.push({
          type: 'rect',
          t1: start,
          p1: Number(plan.idea.entry),
          t2: end,
          p2: Number(p),
          color,
          fill: hexToRgba(color, 0.14),
          lineWidth: 1,
        })
      }
      if (version === this.plotVersion) this.planBg.setShapes(rects)
      // Automatic painting must preserve the user's time/price viewport.
      if (version === this.plotVersion && this.aiCandidates.length)
        await this.draw(this.aiCandidates.slice(), 'ai')
    } catch (e) {
      if (version === this.plotVersion) this.planKey = ''
      this.onError('Could not draw the plan overlay:' + (e as Error).message)
    }
  }

  private paintComparisons(
    plans: Plan[],
    selected: string,
    times: number[]
  ): void {
    const colors = ['#9b6a14', '#3575a8', '#8050a1', '#237a69']
    const letters = ['A', 'B', 'C', 'D']
    const span = Math.min(
      times.length - 1,
      Math.max(2, Math.floor((times.length - 1) * 0.72))
    )
    const base = times.length - 1 - span
    const lane = Math.max(2, Math.floor(span / plans.length))
    const rects: Shape[] = []
    const fg: Shape[] = []
    for (let i = 0; i < plans.length; i++) {
      const p = plans[i]
      const orders = p.orders?.length
        ? p.orders
        : [{ price: p.idea.entry, quantity: p.quantity }]
      const total = orders.reduce((n, o) => n + Number(o.quantity), 0)
      const entry = total
        ? orders.reduce(
            (n, o) => n + Number(o.price) * Number(o.quantity),
            0
          ) / total
        : Number(p.idea.entry)
      const start = times[Math.min(times.length - 2, base + i * lane)]
      const end = times[Math.min(times.length - 1, base + (i + 1) * lane - 1)]
      const active = p.id === selected
      const color = colors[i]
      const tag = letters[i]
      for (const [price, c] of [
        [p.idea.stop, '#D6433A'],
        [p.idea.target, '#2E8B57'],
      ] as Array<[string, string]>) {
        rects.push({
          type: 'rect',
          t1: start,
          p1: entry,
          t2: end,
          p2: Number(price),
          color: c,
          fill: hexToRgba(c, active ? 0.16 : 0.07),
          lineWidth: active ? 1 : 0,
        })
      }
      const levels: Array<[number, string]> = active
        ? orders.map(
            (o) => [Number(o.price), color] as [number, string]
          )
        : [[entry, color]]
      levels.push([Number(p.idea.stop), '#D6433A'])
      levels.push([Number(p.idea.target), '#2E8B57'])
      for (const [price, c] of levels) {
        fg.push({
          type: 'line',
          t1: start,
          p1: price,
          t2: end,
          p2: price,
          color: c,
          lineWidth: active ? 2 : 1,
          dashed: !active,
        })
      }
      const fmt = (x: number) =>
        Number(x).toLocaleString('en-US', { maximumFractionDigits: 4 })
      const labels: Array<[number, string, string]> = [
        [
          Number(p.idea.target),
          tag +
            ' · ' +
            (p.idea.side === 'long' ? 'Long' : 'Short') +
            ' Target ' +
            fmt(Number(p.idea.target)),
          '#2E8B57',
        ],
        [
          entry,
          (orders.length > 1 && p.idea.execution?.kind === 'ladder'
            ? 'Average entry ≈ '
            : p.idea.execution?.kind === 'market'
              ? 'Est. market entry '
              : 'Entry ') + fmt(entry),
          color,
        ],
        [Number(p.idea.stop), 'Stop loss ' + fmt(Number(p.idea.stop)), '#D6433A'],
      ]
      for (const [price, text, c] of labels) {
        fg.push({
          type: 'text',
          t: text.startsWith('Stop loss')
            ? times[
                Math.min(
                  times.length - 1,
                  base + i * lane + Math.floor(lane * 0.45)
                )
              ]
            : start,
          p: price,
          text,
          color: c,
          bold: active,
          fontSize: text.startsWith('Stop loss') ? 12 : 14,
        })
      }
    }
    this.planBg.setShapes(rects)
    this.planFg.setShapes(fg)
  }

  async focusPlan(): Promise<void> {
    await this.whenReady()
    if (!this.plan) return
    await this.whenDataReady()
    const last = this.lastTimes.get(this.currentKey())
    const seconds: Record<string, number> = {
      '1': 60,
      '5': 300,
      '15': 900,
      '60': 3600,
      '240': 14400,
      '1D': 86400,
    }
    const step = seconds[this.resolution]
    // Future timestamps have no time-scale index. Leave right-side space by
    // extending the range end instead of relying on a native margin option.
    if (last && step && this.chart)
      this.chart.timeScale().setVisibleRange({
        from: (last - 64 * step) as UTCTimestamp,
        to: (last + Math.round(64 * step * 0.12)) as UTCTimestamp,
      })
    this.fitPlan()
  }

  private fitPlan(): void {
    if (!this.chart || !this.plan || this.disposed || this.switching) return
    if (!this.dataLoaded) return
    const key = this.currentKey()
    const context = this.context()
    const cached = this.candleData.get(key) || []
    const visible = cached.filter(
      (r) =>
        (!context.visible_from || r.time >= context.visible_from) &&
        (!context.visible_to || r.time <= context.visible_to)
    )
    if (!visible.length) {
      this.restoreAutoScale()
      return
    }
    const values = [
      ...visible.flatMap((r) => [Number(r.high), Number(r.low)]),
      Number(this.plan.idea.entry),
      Number(this.plan.idea.stop),
      Number(this.plan.idea.target),
      ...(this.plan.orders || []).map((o) => Number(o.price)),
      ...(this.comparisonPlans || []).flatMap((p) => [
        Number(p.idea.entry),
        Number(p.idea.stop),
        Number(p.idea.target),
        ...(p.orders || []).map((o) => Number(o.price)),
      ]),
    ].filter((n) => Number.isFinite(n) && n > 0)
    const lo = Math.min(...values)
    const hi = Math.max(...values)
    const pad = (hi - lo) * 0.15 || hi * 0.01
    const scale = this.candleSeries?.priceScale()
    if (scale) {
      scale.setAutoScale(false)
      scale.setVisibleRange({ from: lo - pad, to: hi + pad })
    }
  }

  private restoreAutoScale(): void {
    this.candleSeries?.priceScale().setAutoScale(true)
  }

  private annotationKind(d: Drawing): 'support' | 'resistance' | 'other' {
    if (/support|\bS[1-9]\b/i.test(d.label)) return 'support'
    if (/resistance|\bR[1-9]\b/i.test(d.label)) return 'resistance'
    return 'other'
  }

  private selectAI(drawings: Drawing[]): Drawing[] {
    if (this.comparisonPlans.length >= 2) return []
    const levels =
      this.plan?.snapshot.venue === this.venue &&
      this.plan?.snapshot.symbol === this.symbol
        ? [
            this.plan.idea.entry,
            this.plan.idea.stop,
            this.plan.idea.target,
            ...(this.plan.orders || []).map((o) => o.price),
          ].map(Number)
        : []
    const picked: Drawing[] = []
    for (const d of drawings) {
      const price = Number(d.points[0]?.price)
      if (
        d.kind === 'horizontal_line' &&
        (levels.some(
          (p) => Math.abs(p - price) <= Math.max(p, price) * 0.00015
        ) ||
          picked.some(
            (other) =>
              other.kind === 'horizontal_line' &&
              Math.abs(Number(other.points[0]?.price) - price) <=
                price * 0.00015
          ))
      )
        continue
      picked.push(d)
    }
    drawings = picked
    if (this.expandedAI || drawings.length <= 4) return drawings.slice()
    // Preserve representation on both sides, independent of model ordering.
    const support = drawings.filter((d) => this.annotationKind(d) === 'support')
    const resistance = drawings.filter(
      (d) => this.annotationKind(d) === 'resistance'
    )
    const balanced = support.slice(0, 2).concat(resistance.slice(0, 2))
    for (const d of drawings)
      if (balanced.length < 4 && !balanced.includes(d)) balanced.push(d)
    return balanced
  }

  annotationState(): AnnotationState {
    return {
      total: this.aiCandidates.length,
      visible: this.aiShapeCount,
      expanded: this.expandedAI,
      shown: this.showAI && !(this.comparisonPlans.length >= 2),
      comparing: this.comparisonPlans.length >= 2,
      items: this.showAI ? this.aiDrawings.slice() : [],
    }
  }

  private aiShapeCount = 0

  private clearAI(reset: boolean = true): void {
    this.aiRequest++
    this.aiVersion++
    this.aiFg.setShapes([])
    this.aiShapeCount = 0
    this.aiDrawings = []
    if (reset) {
      this.aiCandidates = []
      this.expandedAI = false
    }
    this.onAnnotations(this.annotationState())
  }

  async draw(
    drawings: Drawing[],
    source: string = 'manual',
    interval: string = this.context().interval
  ): Promise<void> {
    const scene = this.venue + ':' + this.symbol + ':' + this.resolution
    const request = source === 'ai' ? ++this.aiRequest : 0
    await this.whenReady()
    await this.whenDataReady()
    if (
      this.disposed ||
      this.switching ||
      scene !== this.venue + ':' + this.symbol + ':' + this.resolution ||
      (source === 'ai' && request !== this.aiRequest)
    )
      return
    if (source === 'ai') {
      if (interval !== this.context().interval) return
      this.clearAI(false)
      this.aiCandidates = drawings.slice(0, 10)
      this.aiDrawings = this.selectAI(this.aiCandidates)
      this.onAnnotations(this.annotationState())
      if (!this.showAI) return
      drawings = this.aiDrawings
    }
    const version = this.aiVersion
    const shapes: Shape[] = []
    for (const d of drawings) {
      if (
        this.disposed ||
        this.switching ||
        scene !== this.venue + ':' + this.symbol + ':' + this.resolution ||
        (source === 'ai' && version !== this.aiVersion)
      )
        return
      const points = d.points.map((p) => ({
        time: p.time,
        price: Number(p.price),
      }))
      const color =
        source === 'ai'
          ? ({ support: '#2E8B57', resistance: '#D6433A', other: '#3575a8' })[
              this.annotationKind(d)
            ]
          : '#3575a8'
      if (d.kind === 'horizontal_line') {
        shapes.push({
          type: 'hline',
          price: points[0].price,
          color,
          lineWidth: 1,
          dashed: source === 'ai',
        })
        if (source !== 'ai' && d.label)
          shapes.push({
            type: 'text',
            t: points[0].time,
            p: points[0].price,
            text: d.label,
            color,
            bold: false,
            fontSize: 12,
          })
      } else if (d.kind === 'rectangle' && points.length >= 2) {
        shapes.push({
          type: 'rect',
          t1: points[0].time,
          p1: points[0].price,
          t2: points[1].time,
          p2: points[1].price,
          color,
          fill: hexToRgba(color, 0.08),
          lineWidth: 1,
        })
      } else if (points.length >= 2) {
        shapes.push({
          type: 'line',
          t1: points[0].time,
          p1: points[0].price,
          t2: points[1].time,
          p2: points[1].price,
          color,
          lineWidth: 1,
          dashed: source === 'ai',
        })
        if (source !== 'ai' && d.label)
          shapes.push({
            type: 'text',
            t: points[0].time,
            p: points[0].price,
            text: d.label,
            color,
            bold: false,
            fontSize: 12,
          })
      }
    }
    if (source === 'ai') {
      if (version === this.aiVersion) {
        this.aiFg.setShapes(shapes)
        this.aiShapeCount = shapes.filter((s) => s.type !== 'text').length
      }
      this.onAnnotations(this.annotationState())
    } else {
      this.planFg.setShapes([...this.planFg.shapes, ...shapes])
    }
    await this.saveLayout(false)
  }

  async toggleAI(): Promise<void> {
    this.showAI = !this.showAI
    if (!this.showAI) this.clearAI(false)
    else await this.draw(this.aiCandidates.slice(), 'ai')
  }

  async toggleAllAI(): Promise<void> {
    this.expandedAI = !this.expandedAI
    await this.draw(this.aiCandidates.slice(), 'ai')
  }

  // The open-source chart has no freehand drawing toolbar, so there are no
  // user drawings to read back. Kept for surface parity with the former
  // implementation; the planning page does not call it.
  drawings(): Drawing[] {
    return []
  }

  // Chart layouts were a TradingView-widget concept (saved studies/drawings).
  // Nothing persists across reloads now; kept as a resolved no-op for the
  // internal callers that awaited it after drawing.
  async saveLayout(_show: boolean = true): Promise<void> {}

  async screenshot(): Promise<void> {
    await this.whenReady()
    if (!this.chart) return
    const canvas = this.chart.takeScreenshot()
    canvas.toBlob((blob) => {
      if (!blob) return
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = 'vergex-' + this.symbol + '.png'
      a.click()
      setTimeout(() => URL.revokeObjectURL(url), 1000)
    })
  }

  dispose(): void {
    this.disposed = true
    this.unsubscribeTheme?.()
    this.unsubscribeTheme = null
    if (this.ageTimer) clearInterval(this.ageTimer)
    clearTimeout(this.readyTimer)
    clearTimeout(this.comparisonViewportTimer)
    this.readyResolve()
    this.disconnect()
    this.chart?.remove()
    this.chart = null
  }
}
