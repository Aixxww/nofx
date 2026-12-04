import { Monitor, Moon, Sun } from 'lucide-react'
import { useTheme, type ThemeMode } from '../../contexts/ThemeContext'

const MODE_LABELS: Record<ThemeMode, string> = {
  system: 'System theme',
  light: 'Light theme',
  dark: 'Dark theme',
}

/**
 * Cycles system → light → dark. The icon shows the active mode; the label
 * (aria + tooltip) names it so the control is self-explanatory.
 */
export function ThemeToggle() {
  const { mode, cycle } = useTheme()
  const Icon = mode === 'system' ? Monitor : mode === 'light' ? Sun : Moon
  const label = MODE_LABELS[mode]
  return (
    <button
      type="button"
      className="nofx-theme-toggle"
      onClick={cycle}
      aria-label={`${label} — switch theme`}
      title={`${label} — switch theme`}
    >
      <Icon size={17} aria-hidden />
    </button>
  )
}
