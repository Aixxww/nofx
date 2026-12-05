import { act, cleanup, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { SWRConfig } from 'swr'
import { KlineChart } from './KlineChart'
import { CostMapPanel } from './CostMapPanel'
import { ExecutionLog } from './ExecutionLog'
import type { DecisionRecord } from '../../types'
import { LanguageProvider } from '../../contexts/LanguageContext'

const mocks = vi.hoisted(() => ({ klines: vi.fn(), costmap: vi.fn() }))
vi.mock('../../lib/api', () => ({ api: { getKlines: mocks.klines, getCostMap: mocks.costmap } }))
vi.mock('./Candles', () => ({ Candles: ({ data }: { data: {close:number}[] }) => <div data-testid="candles">{data.map((d) => d.close).join(',')}</div> }))
class Socket {
  static all: Socket[] = []
  onopen: null | (() => void) = null
  onmessage: null | ((event: { data: string }) => void) = null
  onclose: null | (() => void) = null
  onerror: null | (() => void) = null
  send = vi.fn()
  close = vi.fn()
  constructor() { Socket.all.push(this) }
}
beforeEach(() => { vi.clearAllMocks(); Socket.all = []; vi.stubGlobal('WebSocket', Socket) })
afterEach(() => { cleanup(); vi.unstubAllGlobals() })
const bar = { openTime: 60_000, closeTime: 120_000, open:120, high:121, low:119, close:120, volume:10 }

it('keeps the HIP-3 namespace and never merges previous-market candles on failure', async () => {
  mocks.klines.mockImplementation((symbol: string) => symbol === 'SOL' ? Promise.resolve([bar]) : Promise.reject(new Error('unavailable')))
  const cache = new Map()
  const view = (symbol: string) => <LanguageProvider><SWRConfig value={{provider: () => cache}}><KlineChart symbol={symbol} /></SWRConfig></LanguageProvider>
  const ui = render(view('SOL'))
  await waitFor(() => expect(screen.getByTestId('candles')).toHaveTextContent('120'))
  const previousSocket = Socket.all[0]
  ui.rerender(view('xyz:SKHY'))
  await waitFor(() => expect(screen.getByText(/Candle history unavailable/)).toBeInTheDocument())
  expect(mocks.klines).toHaveBeenLastCalledWith('xyz:SKHY', '1m', 'hyperliquid', 90, true)
  act(() => previousSocket.onmessage?.({data:JSON.stringify({channel:'candle',data:{s:'SOL',i:'1m',t:120_000,T:180_000,o:'120',h:'120',l:'120',c:'120',v:'1'}})}))
  expect(screen.queryByTestId('candles')).not.toBeInTheDocument()
  expect(screen.queryByText('● live')).not.toBeInTheDocument()
  expect(previousSocket.close).toHaveBeenCalled()
})

it('renders an empty local cost map honestly and fetches exactly once', async () => {
  mocks.costmap.mockResolvedValue({ symbol: 'SOLUSDT', markPrice: 0, estimate: true, meta: { model: 'vap-costmap', assumptionsVersion: 'levmix-v1', lookbackDays: 30, timeframe: '1h', binCount: 64, binStep: 0, rangePct: 40, oiCalibrated: false, cached: false, computedAt: '' }, bins: [], signals: {}, keyLevels: {} })
  render(<LanguageProvider><SWRConfig value={{provider: () => new Map()}}><CostMapPanel symbol="SOL" /></SWRConfig></LanguageProvider>)
  await screen.findByText('No cost map data in the selected range.')
  expect(mocks.costmap).toHaveBeenCalledOnce()
  expect(mocks.costmap).toHaveBeenCalledWith('SOL')
})

it('shows a real cost map failure without claiming live data', async () => {
  mocks.costmap.mockRejectedValue(new Error('cost map service unavailable (503)'))
  render(<LanguageProvider><SWRConfig value={{provider: () => new Map()}}><CostMapPanel symbol="SOL" /></SWRConfig></LanguageProvider>)
  await screen.findByText(/No automatic retry/)
  expect(screen.queryByText('● live')).not.toBeInTheDocument()
  expect(mocks.costmap).toHaveBeenCalledOnce()
})

it('marks legacy success=true cycles as faults when their orders failed and shows the date', () => {
  const record = {cycle_number:2581,timestamp:'2026-08-15T12:00:00Z',success:true,decisions:[{action:'open_long',symbol:'SOL',success:false,timestamp:'2026-08-15T12:00:00Z',error:'denied'}]} as DecisionRecord
  render(<LanguageProvider><ExecutionLog decisions={[record]} /></LanguageProvider>)
  expect(screen.getByText('FAULT · 1/1 trades failed/blocked')).toBeInTheDocument()
  expect(screen.getAllByText(/2026-08-15/).length).toBeGreaterThan(0)
})

const protocolError = 'paid request outcome unknown; refusing automatic replay: malformed HTTP response "\\x00\\x00\\x12\\x04"'

it('shows a readable cost map protocol error without a binary dump or a retry', async () => {
  mocks.costmap.mockRejectedValue(new Error(protocolError))
  render(<LanguageProvider><SWRConfig value={{provider: () => new Map()}}><CostMapPanel symbol="SOL" /></SWRConfig></LanguageProvider>)
  const alert = await screen.findByRole('alert')
  expect(alert).toHaveTextContent('network protocol error')
  expect(alert).not.toHaveTextContent('\\x00')
  expect(mocks.costmap).toHaveBeenCalledTimes(1)
  expect(screen.queryByText('● live')).not.toBeInTheDocument()
})

it('keeps historical decision faults visible but formats their protocol error', () => {
  const record = {cycle_number:2664,timestamp:'2026-10-14T03:41:23Z',success:false,decisions:[],error_message:protocolError,execution_log:[protocolError]} as DecisionRecord
  render(<LanguageProvider><ExecutionLog decisions={[record]} /></LanguageProvider>)
  expect(screen.getByText('FAULT')).toBeInTheDocument()
  expect(screen.getAllByText(/Payment result is unconfirmed/)).toHaveLength(2)
  expect(document.body.textContent).not.toContain('\\x00')
  expect(record.error_message).toBe(protocolError)
})
