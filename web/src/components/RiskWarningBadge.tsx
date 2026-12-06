import { useEffect, useRef, useState, type CSSProperties } from 'react'
import { TriangleAlert } from 'lucide-react'
import { t, type Language } from '../i18n/translations'
import {
  riskWarningText,
  worstRiskWarningLevel,
  type RiskWarning,
} from '../lib/riskWarnings'

/**
 * P31 — shared abnormal-value warning badge. Renders nothing when the
 * warning list is empty. The pill is colored by the worst level
 * present (red beats amber) and shows the count; clicking it opens a
 * panel listing every warning. Advisory only — it never disables or
 * blocks anything around it.
 *
 * Self-contained inline styles so it works across the surfaces that
 * consume it (terminal dashboard, trader list, trader config modal),
 * which each use different theming systems.
 */
const LEVEL_COLORS = {
  red: {
    fg: '#D6433A',
    bg: 'rgba(214, 67, 58, 0.10)',
    border: 'rgba(214, 67, 58, 0.45)',
  },
  amber: {
    fg: '#C77400',
    bg: 'rgba(230, 150, 20, 0.12)',
    border: 'rgba(230, 150, 20, 0.50)',
  },
} as const

export function RiskWarningBadge({
  warnings,
  language,
  style,
}: {
  warnings: RiskWarning[]
  language: Language
  style?: CSSProperties
}) {
  const [open, setOpen] = useState(false)
  const ref = useRef<HTMLSpanElement>(null)

  useEffect(() => {
    if (!open) return
    const onDocClick = (event: MouseEvent) => {
      if (ref.current && !ref.current.contains(event.target as Node)) {
        setOpen(false)
      }
    }
    document.addEventListener('mousedown', onDocClick)
    return () => document.removeEventListener('mousedown', onDocClick)
  }, [open ])

  if (warnings.length === 0) return null
  const worst = worstRiskWarningLevel(warnings) ?? 'amber'
  const colors = LEVEL_COLORS[worst]

  return (
    <span
      ref={ref}
      style={{ position: 'relative', display: 'inline-block', ...style }}
    >
      <button
        type="button"
        onClick={() => setOpen((v) => !v)}
        aria-expanded={open}
        style={{
          display: 'inline-flex',
          alignItems: 'center',
          gap: 4,
          padding: '2px 8px',
          fontSize: 11,
          fontWeight: 600,
          lineHeight: 1.4,
          color: colors.fg,
          background: colors.bg,
          border: `1px solid ${colors.border}`,
          borderRadius: 999,
          cursor: 'pointer',
          whiteSpace: 'nowrap',
        }}
      >
        <TriangleAlert size={12} />
        {t('p31.riskWarnings.badge', language)} · {warnings.length}
      </button>
      {open ? (
        <span
          style={{
            position: 'absolute',
            top: 'calc(100% + 6px)',
            right: 0,
            zIndex: 60,
            display: 'block',
            width: 330,
            maxWidth: '82vw',
            padding: '6px 10px',
            background: 'var(--panel-bg, var(--tm-panel, #ffffff))',
            color: 'var(--text-primary, var(--tm-ink, #192434))',
            border: `1px solid ${colors.border}`,
            borderRadius: 8,
            boxShadow: '0 8px 24px rgba(0, 0, 0, 0.18)',
            textAlign: 'left',
            whiteSpace: 'normal',
          }}
        >
          {warnings.map((warning, i) => (
            <span
              key={`${warning.field}-${warning.messageKey}-${i}`}
              style={{
                display: 'flex',
                gap: 6,
                alignItems: 'flex-start',
                padding: '4px 0',
                fontSize: 12,
                fontWeight: 400,
                lineHeight: 1.45,
                color: LEVEL_COLORS[warning.level].fg,
              }}
            >
              <TriangleAlert size={13} style={{ flexShrink: 0, marginTop: 1 }} />
              <span>{riskWarningText(warning, language)}</span>
            </span>
          ))}
        </span>
      ) : null}
    </span>
  )
}
