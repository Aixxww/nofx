import { useMemo } from 'react'
import type { DecisionRecord } from '../../types'
import { formatRequestError } from '../../lib/requestErrors'
import { useLanguage } from '../../contexts/LanguageContext'
import { t, type Language } from '../../i18n/translations'

/**
 * ExecutionLog renders the AI trading agent's real decisions and order results
 * as a high-density, newest-first terminal stream — Bloomberg-style log on the
 * cream paper theme. Each cycle is a clearly-delimited block: a header bar
 * (cycle no · time · action count), one badge line per AI action, and one
 * indented sub-line per execution-log entry, color-coded by
 * success / throttle / risk.
 *
 * Real data only — renders each DecisionRecord without changing stored history;
 * verbose throttle and transport errors are summarized without inventing results.
 */

const C_AMBER = '#c8860b' // throttle / block warnings

// Strip dex prefix + quote suffix to the bare base ticker.
function baseSymbol(raw: string): string {
  return raw
    .toUpperCase()
    .replace(/^XYZ:/, '')
    .replace(/(USDT|USDC|USD)$/, '')
}

// Thousands-separated count for the token-usage segment (28,012 style).
function fmtCount(n?: number): string {
  return (n ?? 0).toLocaleString('en-US')
}

// Include the local date: old sessions must not appear to be today's trades.
function fmtTime(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return '--:--:--'
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

type Side = 'long' | 'short' | 'flat'

// Trade side of an action token — drives badge color.
function actionSide(action: string): Side {
  const a = action.toLowerCase()
  if (a === 'open_long' || a === 'close_short') return 'long'
  if (a === 'open_short' || a === 'close_long') return 'short'
  return 'flat'
}

function sideColor(side: Side): string {
  if (side === 'long') return 'var(--tm-up)'
  if (side === 'short') return 'var(--tm-dn)'
  return 'var(--tm-muted)'
}

type LogTone = 'ok' | 'warn' | 'risk' | 'info'

// Classify an execution-log line into a tone for color-coding.
function logTone(line: string): LogTone {
  const s = line.toLowerCase()
  if (s.includes('succeed') || s.includes('success') || line.includes('✓')) return 'ok'
  if (s.includes('throttle') || s.includes('re-entry') || s.includes('cooldown') || s.includes('blocked'))
    return 'warn'
  if (
    s.includes('risk') ||
    s.includes('fail') ||
    s.includes('reject') ||
    s.includes('error') ||
    s.includes('denied') ||
    line.includes('✗') ||
    line.includes('❌')
  )
    return 'risk'
  return 'info'
}

const TONE_COLOR: Record<LogTone, string> = {
  ok: 'var(--tm-up)',
  warn: C_AMBER,
  risk: 'var(--tm-dn)',
  info: 'var(--tm-ink-2)',
}
const TONE_GLYPH: Record<LogTone, string> = { ok: '✓', warn: '⚠', risk: '❌', info: '·' }

/**
 * Tidy a verbose execution-log string to its gist without fabricating data.
 * Strips a leading "└"/glyph the backend may already include (we render our
 * own), the symbol (already shown), and collapses the wordy throttle phrasing
 * to "throttle · closed 28m ago, wait 2m". Falls back to the original line.
 */
function cleanLog(raw: string, language: Language = 'en'): string {
  let s = raw.replace(/^[\s└>•·]*[✓✗⚠❌]?\s*/, '').trim()

  const throttle = s.match(/closed\s+([0-9smhd.]+)\s+ago;\s*wait\s+([0-9smhd.]+)/i)
  if (throttle) {
    const ago = throttle[1].replace(/(\d)0s$/, '$1').replace(/0s$/, '')
    const wait = throttle[2].replace(/(\d)0s$/, '$1').replace(/0s$/, '')
    return t('p14.exec.throttleLine', language, { ago, wait })
  }
  // drop a redundant leading "SYMBOL action" prefix when present
  s = s.replace(/^[A-Z0-9:_-]{2,12}\s+(open_long|open_short|close_long|close_short)\s+/i, '')
  return formatRequestError(s, language)
}

interface ExecutionLogProps {
  decisions?: DecisionRecord[]
  height?: number
}

export function ExecutionLog({ decisions, height = 440 }: ExecutionLogProps) {
  const { language } = useLanguage()
  const te = (key: string, params?: Record<string, string | number>) =>
    t(`p14.exec.${key}`, language, params)
  // Newest cycle first.
  const cycles = useMemo(() => {
    const list = decisions ?? []
    return [...list].sort((a, b) => b.cycle_number - a.cycle_number)
  }, [decisions])

  return (
    <div style={{ fontFamily: 'var(--tm-mono)' }}>
      {/* header */}
      <div style={{ display: 'flex', alignItems: 'baseline', gap: 8, marginBottom: 2 }}>
        <span className="tm-px" style={{ fontSize: 11 }}>{te('title')}</span>
        <span
          className="tm-sc"
          style={{ marginLeft: 'auto', color: cycles.length ? 'var(--tm-up)' : 'var(--tm-muted)' }}
        >
          {cycles.length ? te('cycCount', { n: cycles.length }) : '—'}
        </span>
      </div>
      <div className="tm-sc" style={{ fontSize: 9, marginBottom: 5 }}>
        {te('sub')}
      </div>

      {/* legend */}
      <div
        className="tm-sc"
        style={{ display: 'flex', flexWrap: 'wrap', gap: 12, marginBottom: 6, fontSize: 9 }}
      >
        <Legend glyph="✓" c="var(--tm-up)" label={te('ok')} />
        <Legend glyph="⚠" c={C_AMBER} label={te('throttle')} />
        <Legend glyph="❌" c="var(--tm-dn)" label={te('risk')} />
      </div>

      <div className="tm-hair" style={{ marginBottom: 0 }} />

      {!cycles.length ? (
        <div className="tm-sc" style={{ padding: '16px 0' }}>{te('none')}</div>
      ) : (
        <div
          style={{
            height,
            overflowY: 'auto',
            fontSize: 10,
            lineHeight: 1.5,
            fontVariantNumeric: 'tabular-nums',
          }}
        >
          {cycles.map((c) => (
            <Cycle key={`${c.cycle_number}-${c.timestamp}`} record={c} />
          ))}
        </div>
      )}
    </div>
  )
}

function Legend({ glyph, c, label }: { glyph: string; c: string; label: string }) {
  return (
    <span style={{ display: 'inline-flex', alignItems: 'center', gap: 4 }}>
      <span style={{ color: c, fontSize: 10 }}>{glyph}</span>
      <span>{label}</span>
    </span>
  )
}

interface CycleProps {
  record: DecisionRecord
}

function Cycle({ record }: CycleProps) {
  const { language } = useLanguage()
  const te = (key: string, params?: Record<string, string | number>) =>
    t(`p14.exec.${key}`, language, params)
  const time = fmtTime(record.timestamp)
  const actions = record.decisions ?? []
  const logs = record.execution_log ?? []
  const count = actions.length
  const trades = actions.filter((a) => a.action !== 'hold' && a.action !== 'wait')
  // P44 audit F-13: gate-blocked actions are policy outcomes, not
  // execution failures — don't paint the cycle FAULT for them.
  const failed = trades.filter((a) => !a.success && !a.blocked).length
  // Also correct the display of older records whose aggregate flag was wrong.
  const fault = !record.success || failed > 0
  // AI call cost segment (AiT-style): duration like 2.7s, then token usage.
  // Both render only when actually measured — a zero duration means the
  // cycle never called the AI, and zero total tokens means the provider
  // reported no usage (or the record predates token persistence); neither
  // may be presented as a measured value.
  const durationMs = record.ai_request_duration_ms ?? 0
  const durationLabel = durationMs > 0 ? `${(durationMs / 1000).toFixed(1)}s` : null
  const totalTokens = record.total_tokens ?? 0
  const tokenLabel =
    totalTokens > 0
      ? te('tokenLine', {
          input: fmtCount(record.input_tokens),
          output: fmtCount(record.output_tokens),
          total: fmtCount(totalTokens),
        })
      : null

  return (
    <div style={{ borderBottom: '1px solid var(--tm-hair)', padding: '5px 0' }}>
      {/* cycle header bar */}
      <div
        className="tm-sc"
        style={{
          display: 'flex',
          alignItems: 'center',
          flexWrap: 'wrap',
          gap: 7,
          fontSize: 9,
          padding: '2px 6px',
          marginBottom: actions.length || logs.length || record.error_message ? 4 : 0,
          background: 'rgba(25,36,52,0.045)',
          borderLeft: `2px solid ${fault ? 'var(--tm-dn)' : 'var(--tm-hair)'}`,
          color: 'var(--tm-ink-2)',
        }}
      >
        <span style={{ color: 'var(--tm-ink)', fontWeight: 700 }}>{te('cycle', { n: record.cycle_number })}</span>
        <span style={{ color: 'var(--tm-muted)' }}>·</span>
        <span style={{ color: 'var(--tm-muted)' }} title={te('localTime')}>{time}</span>
        {durationLabel ? (
          <>
            <span style={{ color: 'var(--tm-muted)' }}>·</span>
            <span title={te('aiDuration')}>{durationLabel}</span>
          </>
        ) : null}
        {tokenLabel ? (
          <>
            <span style={{ color: 'var(--tm-muted)' }}>·</span>
            <span title={te('aiTokens')}>{tokenLabel}</span>
          </>
        ) : null}
        <span style={{ marginLeft: 'auto', color: 'var(--tm-muted)' }}>
          {count === 0
            ? te('noAction')
            : te(count > 1 ? 'actionsMany' : 'actionOne', { n: count })}
        </span>
        {fault ? (
          <span style={{ color: 'var(--tm-dn)', fontWeight: 700 }}>{te('fault')}{failed > 0 ? te('faultTrades', { f: failed, t: trades.length }) : ''}</span>
        ) : null}
      </div>

      {/* AI action lines */}
      {actions.map((a, i) => {
        const side = actionSide(a.action)
        const aTime = fmtTime(a.timestamp)
        return (
          <div
            key={`act-${i}`}
            style={{
              display: 'flex',
              alignItems: 'center',
              gap: 8,
              padding: '1px 6px',
              color: 'var(--tm-ink-2)',
            }}
          >
            <span style={{ color: 'var(--tm-muted)', flex: '0 0 auto', minWidth: 52 }}>
              {aTime !== '--:--:--' ? aTime : time}
            </span>
            <ActionBadge action={a.action} side={side} />
            <span style={{ color: 'var(--tm-ink)', fontWeight: 600, flex: '0 0 auto', minWidth: 48 }}>
              {baseSymbol(a.symbol)}
            </span>
            {a.confidence != null ? (
              <span style={{ color: 'var(--tm-muted)', flex: '0 0 auto' }}>
                {te('conf')}<span style={{ color: 'var(--tm-ink-2)' }}>{Math.round(a.confidence)}</span>
              </span>
            ) : null}
          </div>
        )
      })}

      {/* execution-log result sub-lines */}
      {logs.map((line, i) => (
        <SubLine key={`log-${i}`} tone={logTone(line)} text={cleanLog(line, language)} />
      ))}

      {/* fault message */}
      {record.error_message ? (
        <SubLine tone="risk" text={cleanLog(record.error_message, language)} />
      ) : null}
    </div>
  )
}

function ActionBadge({ action, side }: { action: string; side: Side }) {
  const c = sideColor(side)
  return (
    <span
      style={{
        display: 'inline-flex',
        alignItems: 'center',
        flex: '0 0 auto',
        padding: '0 5px',
        height: 14,
        fontSize: 9,
        letterSpacing: '0.04em',
        color: c,
        border: `1px solid ${c}`,
        background:
          side === 'long'
            ? 'rgba(46,139,87,0.08)'
            : side === 'short'
              ? 'rgba(214,67,58,0.08)'
              : 'transparent',
        borderRadius: 2,
        whiteSpace: 'nowrap',
      }}
    >
      {action.toLowerCase()}
    </span>
  )
}

function SubLine({ tone, text }: { tone: LogTone; text: string }) {
  const color = TONE_COLOR[tone]
  const glyph = TONE_GLYPH[tone]
  return (
    <div
      style={{
        display: 'flex',
        gap: 6,
        padding: '0 6px 0 10px',
        marginLeft: 6,
        borderLeft: '1px solid var(--tm-hair)',
        color,
      }}
    >
      <span style={{ flex: '0 0 auto', width: 10, textAlign: 'center' }}>{glyph}</span>
      <span style={{ minWidth: 0, overflowWrap: 'anywhere' }}>{text}</span>
    </div>
  )
}

export default ExecutionLog
