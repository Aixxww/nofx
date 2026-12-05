import type { TestRunDecision } from '../types'

/**
 * Extract the structured decisions from a raw AI test-run response.
 *
 * Mirrors the kernel's own extraction contract (kernel/engine_analysis.go):
 * the model is instructed to emit its decisions as a JSON array inside a
 * <decision>…</decision> block, preceded by free-form reasoning. We also
 * accept a bare JSON array (optionally fenced) for models that skip the tag.
 * Returns null when nothing parseable is found — callers then fall back to
 * showing the raw response text.
 */
export function parseTestRunDecisions(
  aiResponse: string | undefined | null
): TestRunDecision[] | null {
  if (!aiResponse) return null
  const s = aiResponse.trim()
  if (!s) return null

  const tagged = s.match(/<decision>([\s\S]*?)<\/decision>/i)
  const candidates: string[] = []
  if (tagged) candidates.push(tagged[1].trim())

  const unfenced = s.replace(/```(?:json)?/gi, '')
  const start = unfenced.indexOf('[')
  const end = unfenced.lastIndexOf(']')
  if (start >= 0 && end > start) {
    candidates.push(unfenced.slice(start, end + 1))
  }

  for (const candidate of candidates) {
    const parsed = tryParseDecisionArray(candidate)
    if (parsed) return parsed
  }
  return null
}

function tryParseDecisionArray(text: string): TestRunDecision[] | null {
  try {
    const value = JSON.parse(text)
    if (!Array.isArray(value)) return null
    const decisions: TestRunDecision[] = []
    for (const item of value) {
      if (!item || typeof item !== 'object') continue
      const symbol = typeof item.symbol === 'string' ? item.symbol : ''
      const action = typeof item.action === 'string' ? item.action : ''
      if (!symbol || !action) continue
      decisions.push({
        symbol,
        action,
        leverage: numOrUndef(item.leverage),
        position_size_usd: numOrUndef(item.position_size_usd),
        stop_loss: numOrUndef(item.stop_loss),
        take_profit: numOrUndef(item.take_profit),
        confidence: numOrUndef(item.confidence),
        risk_usd: numOrUndef(item.risk_usd),
        reasoning:
          typeof item.reasoning === 'string' ? item.reasoning : undefined,
      })
    }
    return decisions.length > 0 ? decisions : null
  } catch {
    return null
  }
}

function numOrUndef(value: unknown): number | undefined {
  return typeof value === 'number' && Number.isFinite(value)
    ? value
    : undefined
}
