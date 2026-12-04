import { expect, it } from 'vitest'
import { WorkspaceChart } from './planningChart'

// query() is prototype-pure (no chart instance state), so the venue routing
// and symbol validation can be exercised without constructing a chart — the
// same assertions the former public/planning/chart.js test made.
const query = WorkspaceChart.prototype.query

it.each([
  ['OKX:BTC-USDT-SWAP', 'okx', 'BTC-USDT-SWAP'],
  ['BINANCE:BTCUSDT', 'binance', 'BTCUSDT'],
  ['HYPERLIQUID:xyz:GOOGL', 'hyperliquid', 'xyz:GOOGL'],
])('routes %s chart history to its own venue', (ticker, venue, symbol) => {
  const params = new URLSearchParams(query({ ticker }, '60'))
  expect(params.get('venue')).toBe(venue)
  expect(params.get('symbol')).toBe(symbol)
  expect(params.get('interval')).toBe('1h')
})

it('rejects unsupported venues and path-like symbols before fetching', () => {
  for (const ticker of ['UNSUPPORTED:BTCUSDT', 'BITGET:BTCUSDT', 'BITGET:../secret']) {
    expect(() => query({ ticker }, '60')).toThrow('Invalid symbol format')
  }
})
