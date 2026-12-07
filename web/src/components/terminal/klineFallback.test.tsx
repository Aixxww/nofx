import { cleanup, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { SWRConfig } from 'swr'
import { KlineChart } from './KlineChart'
import { LanguageProvider } from '../../contexts/LanguageContext'

// P37: coins listed on Binance but not on Hyperliquid (e.g. BULLA) must
// fall back to Binance klines instead of showing "unavailable".
const mocks = vi.hoisted(() => ({ klines: vi.fn() }))
vi.mock('../../lib/api', () => ({ api: { getKlines: mocks.klines } }))
vi.mock('./Candles', () => ({
  Candles: ({ data }: { data: { close: number }[] }) => (
    <div data-testid="candles">{data.map((d) => d.close).join(',')}</div>
  ),
}))
class Socket {
  static all: Socket[] = []
  onopen: null | (() => void) = null
  onmessage: null | ((event: { data: string }) => void) = null
  onclose: null | (() => void) = null
  onerror: null | (() => void) = null
  send = vi.fn()
  close = vi.fn()
  constructor() {
    Socket.all.push(this)
  }
}
beforeEach(() => {
  vi.clearAllMocks()
  Socket.all = []
  vi.stubGlobal('WebSocket', Socket)
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

const bar = { openTime: 60_000, closeTime: 120_000, open: 0.0074, high: 0.0075, low: 0.0073, close: 0.00745, volume: 1000 }

function view(symbol: string) {
  const cache = new Map()
  return (
    <LanguageProvider>
      <SWRConfig value={{ provider: () => cache }}>
        <KlineChart symbol={symbol} />
      </SWRConfig>
    </LanguageProvider>
  )
}

it('falls back to Binance klines when Hyperliquid has no such coin', async () => {
  mocks.klines.mockImplementation((_symbol: string, _interval: string, exchange: string) =>
    exchange === 'binance' ? Promise.resolve([bar]) : Promise.reject(new Error('unavailable')),
  )
  render(view('BULLAUSDT'))
  await waitFor(() => expect(screen.getByTestId('candles')).toHaveTextContent('0.00745'))
  expect(mocks.klines).toHaveBeenCalledWith('BULLAUSDT', '1m', 'binance', 90, true)
  // the status dot must honestly say this is the Binance 1m-refresh feed
  expect(screen.getByText(/Binance · 1m refresh/)).toBeInTheDocument()
  expect(screen.queryByText(/unavailable/)).not.toBeInTheDocument()
})

it('falls back also when Hyperliquid returns an empty history', async () => {
  mocks.klines.mockImplementation((_symbol: string, _interval: string, exchange: string) =>
    exchange === 'binance' ? Promise.resolve([bar]) : Promise.resolve([]),
  )
  render(view('BULLAUSDT'))
  await waitFor(() => expect(screen.getByTestId('candles')).toHaveTextContent('0.00745'))
  expect(mocks.klines).toHaveBeenCalledWith('BULLAUSDT', '1m', 'binance', 90, true)
})

it('does not call Binance when Hyperliquid serves the coin', async () => {
  mocks.klines.mockImplementation((_symbol: string, _interval: string, exchange: string) =>
    exchange === 'hyperliquid' ? Promise.resolve([bar]) : Promise.reject(new Error('should not be called')),
  )
  render(view('SOLUSDT'))
  await waitFor(() => expect(screen.getByTestId('candles')).toHaveTextContent('0.00745'))
  expect(mocks.klines).not.toHaveBeenCalledWith(expect.anything(), '1m', 'binance', 90, true)
  expect(screen.queryByText(/Binance · 1m refresh/)).not.toBeInTheDocument()
})

it('shows unavailable when neither exchange has the coin', async () => {
  mocks.klines.mockRejectedValue(new Error('unavailable'))
  render(view('NOPEUSDT'))
  await waitFor(() => expect(screen.getByText(/Candle history unavailable/)).toBeInTheDocument())
  expect(screen.queryByTestId('candles')).not.toBeInTheDocument()
})
