import { describe, expect, it } from 'vitest'
import { parseTestRunDecisions } from './testRunDecisions'

describe('parseTestRunDecisions', () => {
  it('extracts decisions from a <decision> block after reasoning text', () => {
    const response = `Some chain of thought first.
<decision>
[
  {"symbol": "BTCUSDT", "action": "open_long", "leverage": 5, "position_size_usd": 120, "stop_loss": 90000, "take_profit": 99000, "confidence": 82, "reasoning": "Trend aligned"},
  {"symbol": "ETHUSDT", "action": "wait", "confidence": 40, "reasoning": "No signal"}
]
</decision>`
    const decisions = parseTestRunDecisions(response)
    expect(decisions).toHaveLength(2)
    expect(decisions?.[0]).toMatchObject({
      symbol: 'BTCUSDT',
      action: 'open_long',
      leverage: 5,
      confidence: 82,
    })
    expect(decisions?.[1].action).toBe('wait')
  })

  it('accepts a bare fenced JSON array', () => {
    const response =
      '```json\n[{"symbol":"SOLUSDT","action":"hold","reasoning":"flat"}]\n```'
    const decisions = parseTestRunDecisions(response)
    expect(decisions).toHaveLength(1)
    expect(decisions?.[0].symbol).toBe('SOLUSDT')
  })

  it('returns null for unparseable text', () => {
    expect(parseTestRunDecisions('the AI rambled without structure')).toBeNull()
    expect(parseTestRunDecisions('')).toBeNull()
    expect(parseTestRunDecisions(undefined)).toBeNull()
  })

  it('skips malformed entries but keeps valid ones', () => {
    const response =
      '[{"symbol":"BTCUSDT","action":"hold"}, {"nope": true}, {"symbol":"ETHUSDT","action":"wait"}]'
    const decisions = parseTestRunDecisions(response)
    expect(decisions).toHaveLength(2)
  })
})
