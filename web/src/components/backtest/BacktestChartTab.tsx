import { useEffect, useMemo, useState, useRef } from 'react'
import { motion } from 'framer-motion'
import {
  createChart,
  ColorType,
  CrosshairMode,
  CandlestickSeries,
  createSeriesMarkers,
  type IChartApi,
  type ISeriesApi,
  type CandlestickData,
  type UTCTimestamp,
  type SeriesMarker,
} from 'lightweight-charts'
import {
  ResponsiveContainer,
  AreaChart,
  Area,
  XAxis,
  YAxis,
  CartesianGrid,
  Tooltip,
  ReferenceDot,
} from 'recharts'
import {
  Clock,
  AlertTriangle,
  RefreshCw,
  CandlestickChart as CandlestickIcon,
} from 'lucide-react'
import { api } from '../../lib/api'
import { t, type Language } from '../../i18n/translations'

// Chart libraries (lightweight-charts / recharts) need concrete color
// strings and cannot consume CSS var() references, so resolve the current
// theme tokens at runtime. Colors are read when the chart is (re)created;
// toggling the app theme recreates the page's charts on next mount.
function chartColor(varName: string, fallback: string): string {
  if (typeof window === 'undefined') return fallback
  const v = getComputedStyle(document.documentElement)
    .getPropertyValue(varName)
    .trim()
  return v || fallback
}

export function themeChartColors() {
  return {
    accent: chartColor('--color-nofx-gold', '#295be8'),
    text: chartColor('--color-nofx-text', '#192434'),
    muted: chartColor('--color-nofx-text-muted', '#475569'),
    border: chartColor('--panel-border', 'rgba(25,36,52,0.14)'),
    surface: chartColor('--color-nofx-bg-lighter', '#ffffff'),
    deeper: chartColor('--color-nofx-bg-deeper', '#e0e7ef'),
  }
}
import type {
  BacktestEquityPoint,
  BacktestTradeEvent,
  BacktestKlinesResponse,
} from '../../types'

// ============ Equity Chart (Recharts) ============

interface EquityChartProps {
  equity: BacktestEquityPoint[]
  trades: BacktestTradeEvent[]
}

export function EquityChart({ equity, trades }: EquityChartProps) {
  const colors = themeChartColors()
  const chartData = useMemo(() => {
    return equity.map((point) => ({
      time: new Date(point.ts).toLocaleString(),
      ts: point.ts,
      equity: point.equity,
      pnl_pct: point.pnl_pct,
    }))
  }, [equity])

  const tradeMarkers = useMemo(() => {
    if (!trades.length || !equity.length) return []
    return trades
      .filter((t) => t.action.includes('open') || t.action.includes('close'))
      .map((trade) => {
        const closest = equity.reduce((prev, curr) =>
          Math.abs(curr.ts - trade.ts) < Math.abs(prev.ts - trade.ts) ? curr : prev
        )
        return {
          ts: closest.ts,
          equity: closest.equity,
          action: trade.action,
          symbol: trade.symbol,
          isOpen: trade.action.includes('open'),
        }
      })
      .slice(-30)
  }, [trades, equity])

  return (
    <div className="w-full h-[300px]">
      <ResponsiveContainer width="100%" height="100%">
        <AreaChart data={chartData} margin={{ top: 10, right: 10, left: 0, bottom: 0 }}>
          <defs>
            <linearGradient id="equityGradient" x1="0" y1="0" x2="0" y2="1">
              <stop offset="5%" stopColor={colors.accent} stopOpacity={0.4} />
              <stop offset="95%" stopColor={colors.accent} stopOpacity={0} />
            </linearGradient>
          </defs>
          <CartesianGrid stroke="rgba(43, 49, 57, 0.5)" strokeDasharray="3 3" />
          <XAxis
            dataKey="time"
            tick={{ fill: colors.muted, fontSize: 10 }}
            axisLine={{ stroke: colors.border }}
            tickLine={{ stroke: colors.border }}
            hide
          />
          <YAxis
            tick={{ fill: colors.muted, fontSize: 10 }}
            axisLine={{ stroke: colors.border }}
            tickLine={{ stroke: colors.border }}
            width={60}
            domain={['auto', 'auto']}
          />
          <Tooltip
            contentStyle={{
              background: colors.surface,
              border: `1px solid ${colors.border}`,
              borderRadius: 8,
              color: colors.text,
            }}
            labelStyle={{ color: colors.muted }}
            formatter={(value: number) => [`$${value.toFixed(2)}`, 'Equity']}
          />
          <Area
            type="monotone"
            dataKey="equity"
            stroke={colors.accent}
            strokeWidth={2}
            fill="url(#equityGradient)"
            dot={false}
            activeDot={{ r: 4, fill: colors.accent }}
          />
          {tradeMarkers.map((marker, idx) => (
            <ReferenceDot
              key={`${marker.ts}-${idx}`}
              x={chartData.findIndex((d) => d.ts === marker.ts)}
              y={marker.equity}
              r={4}
              fill={marker.isOpen ? '#0ECB81' : '#F6465D'}
              stroke={marker.isOpen ? '#0ECB81' : '#F6465D'}
            />
          ))}
        </AreaChart>
      </ResponsiveContainer>
    </div>
  )
}

// ============ Candlestick Chart with Trade Markers ============

interface CandlestickChartProps {
  runId: string
  trades: BacktestTradeEvent[]
  language: Language
}

export function CandlestickChartComponent({ runId, trades, language }: CandlestickChartProps) {
  const chartContainerRef = useRef<HTMLDivElement>(null)
  const chartRef = useRef<IChartApi | null>(null)
  const candleSeriesRef = useRef<ISeriesApi<'Candlestick'> | null>(null)

  const symbols = useMemo(() => {
    const symbolSet = new Set(trades.map((t) => t.symbol))
    return Array.from(symbolSet).sort()
  }, [trades])

  const [selectedSymbol, setSelectedSymbol] = useState<string>(symbols[0] || '')
  const [selectedTimeframe, setSelectedTimeframe] = useState<string>('15m')
  const [isLoading, setIsLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const CHART_TIMEFRAMES = ['1m', '3m', '5m', '15m', '30m', '1h', '4h', '1d']

  useEffect(() => {
    if (symbols.length > 0 && !symbols.includes(selectedSymbol)) {
      setSelectedSymbol(symbols[0])
    }
  }, [symbols, selectedSymbol])

  const symbolTrades = useMemo(() => {
    return trades.filter((t) => t.symbol === selectedSymbol)
  }, [trades, selectedSymbol])

  useEffect(() => {
    if (!chartContainerRef.current || !selectedSymbol || !runId) return

    const container = chartContainerRef.current
    const colors = themeChartColors()

    const chart = createChart(container, {
      layout: {
        background: { type: ColorType.Solid, color: colors.surface },
        textColor: colors.muted,
      },
      grid: {
        vertLines: { color: colors.border },
        horzLines: { color: colors.border },
      },
      crosshair: {
        mode: CrosshairMode.Normal,
      },
      rightPriceScale: {
        borderColor: colors.border,
      },
      timeScale: {
        borderColor: colors.border,
        timeVisible: true,
        secondsVisible: false,
      },
      width: container.clientWidth,
      height: 400,
    })

    chartRef.current = chart

    const candleSeries = chart.addSeries(CandlestickSeries, {
      upColor: '#0ECB81',
      downColor: '#F6465D',
      borderUpColor: '#0ECB81',
      borderDownColor: '#F6465D',
      wickUpColor: '#0ECB81',
      wickDownColor: '#F6465D',
    })
    candleSeriesRef.current = candleSeries

    setIsLoading(true)
    setError(null)

    api
      .getBacktestKlines(runId, selectedSymbol, selectedTimeframe)
      .then((data: BacktestKlinesResponse) => {
        const klineData: CandlestickData<UTCTimestamp>[] = data.klines.map((k) => ({
          time: k.time as UTCTimestamp,
          open: k.open,
          high: k.high,
          low: k.low,
          close: k.close,
        }))
        candleSeries.setData(klineData)

        const markers: SeriesMarker<UTCTimestamp>[] = symbolTrades
          .map((trade) => {
            const tradeTime = Math.floor(trade.ts / 1000)
            const closestKline = data.klines.reduce((prev, curr) =>
              Math.abs(curr.time - tradeTime) < Math.abs(prev.time - tradeTime) ? curr : prev
            )
            const isOpen = trade.action.includes('open')
            const isLong = trade.side === 'long' || trade.action.includes('long')
            const pnl = trade.realized_pnl

            let text = ''
            let color = '#0ECB81'

            if (isOpen) {
              if (isLong) {
                text = `▲ Long @${trade.price.toFixed(2)}`
                color = '#0ECB81'
              } else {
                text = `▼ Short @${trade.price.toFixed(2)}`
                color = '#F6465D'
              }
            } else {
              const pnlStr = pnl >= 0 ? `+$${pnl.toFixed(2)}` : `-$${Math.abs(pnl).toFixed(2)}`
              text = `✕ ${pnlStr}`
              color = pnl >= 0 ? '#0ECB81' : '#F6465D'
            }

            return {
              time: closestKline.time as UTCTimestamp,
              position: isOpen
                ? (isLong ? 'belowBar' as const : 'aboveBar' as const)
                : (isLong ? 'aboveBar' as const : 'belowBar' as const),
              color,
              shape: 'circle' as const,
              size: 2,
              text,
            }
          })
          .sort((a, b) => (a.time as number) - (b.time as number))

        createSeriesMarkers(candleSeries, markers)
        chart.timeScale().fitContent()
        setIsLoading(false)
      })
      .catch((err) => {
        setError(err.message || 'Failed to load klines')
        setIsLoading(false)
      })

    const handleResize = () => {
      if (chartContainerRef.current) {
        chart.applyOptions({ width: chartContainerRef.current.clientWidth })
      }
    }
    window.addEventListener('resize', handleResize)

    return () => {
      window.removeEventListener('resize', handleResize)
      chart.remove()
      chartRef.current = null
      candleSeriesRef.current = null
    }
  }, [runId, selectedSymbol, selectedTimeframe, symbolTrades])

  if (symbols.length === 0) {
    return (
      <div className="py-12 text-center" style={{ color: 'var(--color-nofx-text-muted)' }}>
        {t('backtestChart.noTrades', language)}
      </div>
    )
  }

  return (
    <div className="space-y-3">
      <div className="flex items-center gap-4 flex-wrap">
        <div className="flex items-center gap-2">
          <CandlestickIcon size={16} style={{ color: 'var(--color-nofx-gold)' }} />
          <span className="text-sm" style={{ color: 'var(--color-nofx-text-muted)' }}>
            {t('backtestChart.symbol', language)}
          </span>
          <select
            value={selectedSymbol}
            onChange={(e) => setSelectedSymbol(e.target.value)}
            className="px-3 py-1.5 rounded text-sm"
            style={{ background: 'var(--color-nofx-bg-lighter)', border: '1px solid var(--panel-border)', color: 'var(--color-nofx-text)' }}
          >
            {symbols.map((sym) => (
              <option key={sym} value={sym}>
                {sym}
              </option>
            ))}
          </select>
        </div>

        <div className="flex items-center gap-2">
          <Clock size={14} style={{ color: 'var(--color-nofx-text-muted)' }} />
          <span className="text-sm" style={{ color: 'var(--color-nofx-text-muted)' }}>
            {t('backtestChart.interval', language)}
          </span>
          <div className="flex rounded overflow-hidden" style={{ border: '1px solid var(--panel-border)' }}>
            {CHART_TIMEFRAMES.map((tf) => (
              <button
                key={tf}
                onClick={() => setSelectedTimeframe(tf)}
                className="px-2.5 py-1 text-xs font-medium transition-colors"
                style={{
                  background: selectedTimeframe === tf ? 'var(--color-nofx-gold)' : 'var(--color-nofx-bg-lighter)',
                  color: selectedTimeframe === tf ? '#FFFFFF' : 'var(--color-nofx-text-muted)',
                }}
              >
                {tf}
              </button>
            ))}
          </div>
        </div>

        <span className="text-xs" style={{ color: 'var(--color-nofx-text-muted)' }}>
          ({symbolTrades.length} {t('backtestChart.trades', language)})
        </span>
      </div>

      <div
        ref={chartContainerRef}
        className="w-full rounded-lg overflow-hidden"
        style={{ background: 'var(--color-nofx-bg-lighter)', minHeight: 400 }}
      >
        {isLoading && (
          <div className="flex items-center justify-center h-[400px]" style={{ color: 'var(--color-nofx-text-muted)' }}>
            <RefreshCw className="animate-spin mr-2" size={16} />
            {t('backtestChart.loadingKline', language)}
          </div>
        )}
        {error && (
          <div className="flex items-center justify-center h-[400px]" style={{ color: '#F6465D' }}>
            <AlertTriangle className="mr-2" size={16} />
            {error}
          </div>
        )}
      </div>

      <div className="flex items-center gap-4 text-xs" style={{ color: 'var(--color-nofx-text-muted)' }}>
        <div className="flex items-center gap-1.5">
          <div className="w-2.5 h-2.5 rounded-full" style={{ background: '#0ECB81' }} />
          <span>{t('backtestChart.openProfit', language)}</span>
        </div>
        <div className="flex items-center gap-1.5">
          <div className="w-2.5 h-2.5 rounded-full" style={{ background: '#F6465D' }} />
          <span>{t('backtestChart.lossClose', language)}</span>
        </div>
        <span style={{ color: 'var(--color-nofx-text-muted)' }}>|</span>
        <span>▲ Long · ▼ Short · ✕ {t('backtestChart.close', language)}</span>
      </div>
    </div>
  )
}

// ============ Chart Tab Content ============

interface BacktestChartTabProps {
  equity: BacktestEquityPoint[] | undefined
  trades: BacktestTradeEvent[] | undefined
  selectedRunId: string
  language: Language
  tr: (key: string) => string
}

export function BacktestChartTab({
  equity,
  trades,
  selectedRunId,
  language,
  tr,
}: BacktestChartTabProps) {
  return (
    <motion.div
      key="chart"
      initial={{ opacity: 0 }}
      animate={{ opacity: 1 }}
      exit={{ opacity: 0 }}
      className="space-y-6"
    >
      <div>
        <h4 className="text-sm font-medium mb-3" style={{ color: 'var(--color-nofx-text)' }}>
          {t('backtestChart.equityCurve', language)}
        </h4>
        {equity && equity.length > 0 ? (
          <EquityChart equity={equity} trades={trades ?? []} />
        ) : (
          <div className="py-12 text-center" style={{ color: 'var(--color-nofx-text-muted)' }}>
            {tr('charts.equityEmpty')}
          </div>
        )}
      </div>

      {selectedRunId && trades && trades.length > 0 && (
        <div>
          <h4 className="text-sm font-medium mb-3" style={{ color: 'var(--color-nofx-text)' }}>
            {t('backtestChart.candlestickTradeMarkers', language)}
          </h4>
          <CandlestickChartComponent
            runId={selectedRunId}
            trades={trades}
            language={language}
          />
        </div>
      )}
    </motion.div>
  )
}
