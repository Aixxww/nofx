import { cleanup, render as rtlRender, screen } from '@testing-library/react'
import { LanguageProvider } from '../../contexts/LanguageContext'

const render = (ui: Parameters<typeof rtlRender>[0]) =>
  rtlRender(<LanguageProvider>{ui}</LanguageProvider>)
import { afterEach, describe, it, expect, vi } from 'vitest'
import { PlanningCoinFlow } from './PlanningCoinFlow'
const mocks = vi.hoisted(() => ({ api: vi.fn() }))
vi.mock('../../lib/planning', () => ({ planningAPI: mocks.api }))
afterEach(() => {
  cleanup()
  mocks.api.mockReset()
  localStorage.removeItem('language')
})

const fullFlow = {
  symbol: 'BTCUSDT',
  official: [
    {
      exchange: 'binance',
      provenance: 'official',
      ts: 1767225600,
      open_interest_value: 5000000000,
      global_ls_account: 1.25,
      top_ls_account: 0.95,
      top_ls_position: 1.05,
      taker_ls_ratio: 1.1,
    },
    {
      exchange: 'okx',
      provenance: 'official',
      ts: 1767225600,
      global_ls_account: 1.4,
      taker_ls_ratio: 1.5,
    },
  ],
  order_flow: {
    provenance: 'computed',
    net_flow_quote: { '5m': 12000, '1h': -45000, '4h': 90000 },
    cvd_quote: 320000,
    cvd_slope_per_hour: 15000,
    ts: 1767225600,
  },
  size_buckets: {
    provenance: 'estimate',
    ts: 1767225300,
    complete: false,
    quote_volume: 2000000,
    net_small: 30000,
    net_mid: -10000,
    net_large: 80000,
  },
}

describe('PlanningCoinFlow', () => {
  it('renders the three provenance layers with honest labels', async () => {
    localStorage.setItem('language', 'zh')
    mocks.api.mockResolvedValue(fullFlow)
    render(<PlanningCoinFlow venue="binance" symbol="BTCUSDT" />)
    expect(await screen.findByText('官方统计')).toBeVisible()
    expect(screen.getByText('计算值')).toBeVisible()
    expect(screen.getByText('估算')).toBeVisible()
    // Both exchanges appear in the official layer.
    expect(screen.getByText(/OKX 多空账户比/)).toBeVisible()
    // Size tiers use neutral size wording — never account classes.
    expect(screen.getByText(/大单净流/)).toBeVisible()
    expect(screen.getByText(/小单净流/)).toBeVisible()
    expect(screen.queryByText(/机构/)).toBeNull()
    expect(screen.queryByText(/散户/)).toBeNull()
    // A partial bucket is flagged, not hidden.
    expect(screen.getByText(/部分桶/)).toBeVisible()
    expect(mocks.api).toHaveBeenCalledWith('coin-flow?symbol=BTCUSDT')
  })

  it('shows the accumulating empty state when no source has data', async () => {
    localStorage.setItem('language', 'zh')
    mocks.api.mockResolvedValue({ symbol: 'BTCUSDT' })
    render(<PlanningCoinFlow venue="binance" symbol="BTCUSDT" />)
    expect(await screen.findByText(/暂无资金流数据/)).toBeVisible()
  })

  it('does not render or fetch for non-Binance venues', () => {
    render(<PlanningCoinFlow venue="hyperliquid" symbol="BTCUSDT" />)
    expect(mocks.api).not.toHaveBeenCalled()
    expect(screen.queryByText(/资金流/)).toBeNull()
  })
})
