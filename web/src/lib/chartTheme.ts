/**
 * Theme colors for lightweight-charts instances. The library takes plain
 * color strings (no CSS variables), so colors are resolved from the
 * active theme: dark when <html> carries the .dark class (ThemeContext).
 */
export interface ChartThemeColors {
  background: string
  textColor: string
  gridColor: string
  upColor: string
  downColor: string
}

export function chartThemeColors(): ChartThemeColors {
  const dark =
    typeof document !== 'undefined' &&
    document.documentElement.classList.contains('dark')
  return dark
    ? {
        background: '#161e2b',
        textColor: '#93a1b5',
        gridColor: 'rgba(232,237,245,0.08)',
        upColor: '#3fb27f',
        downColor: '#e5605a',
      }
    : {
        background: '#FFFFFF',
        textColor: '#7a8275',
        gridColor: '#eef0eb',
        upColor: '#2E8B57',
        downColor: '#D6433A',
      }
}

/** Subscribe to theme switches; returns the unsubscribe function. */
export function onThemeChange(callback: () => void): () => void {
  const handler = () => callback()
  window.addEventListener('nofx-theme-change', handler)
  return () => window.removeEventListener('nofx-theme-change', handler)
}
