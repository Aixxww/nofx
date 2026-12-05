import type { VergexWinrateMapData } from './api/data'
import { t, type Language } from '../i18n/translations'

// A conservative display warning, not a claim about the upstream SLA. The
// matrix polls every 5 minutes; positions/snapshots older than 15m are not live.
export const WINRATE_FRESHNESS_MS = 15 * 60 * 1000

export function winrateQualityWarnings(
  data?: VergexWinrateMapData,
  now = Date.now(),
  language: Language = 'en'
): string[] {
  if (!data) return []
  const tw = (key: string, params?: Record<string, string | number>) =>
    t(`p14.win.${key}`, language, params)
  const warnings: string[] = []
  if (data.coverage !== 'complete')
    warnings.push(tw('warnCoverage', { v: data.coverage ?? tw('unknown') }))
  for (const [labelKey, value] of [
    ['labelSnapshot', data.asOf],
    ['labelPositions', data.positionsAsOf],
  ] as const) {
    const label = tw(labelKey)
    const time = value ? Date.parse(value) : NaN
    if (!Number.isFinite(time)) warnings.push(tw('warnTimeUnknown', { label }))
    else if (now - time > WINRATE_FRESHNESS_MS)
      warnings.push(tw('warnOlder', { label }))
    else if (time - now > 60000) warnings.push(tw('warnFuture', { label }))
  }
  if (data.staleHistoryCount == null) warnings.push(tw('warnHistoryUnknown'))
  else if (data.staleHistoryCount > 0)
    warnings.push(tw('warnStaleN', { n: data.staleHistoryCount }))
  return warnings
}
