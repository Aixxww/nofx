interface BrandLogoProps {
  compact?: boolean
  className?: string
}

/**
 * NOFX brand lockup: a geometric "N" monogram (two stems, one diagonal)
 * rendered as inline SVG. Inline on purpose — the previous <img> pointed at
 * /icons/nofx-flow.svg, which the production image served as 403 (public
 * assets copied with a restrictive 0660 checkout mode are unreadable by the
 * nginx worker), so the header showed a broken-image placeholder. The mark
 * takes the theme accent via --brand, so it stays correct in light and dark.
 */
export function BrandLogo({ compact = false, className = '' }: BrandLogoProps) {
  return (
    <span className={`nofx-brand ${className}`} aria-label="NOFX">
      <svg
        className="nofx-brand-mark"
        viewBox="0 0 40 36"
        width="38"
        height="33"
        aria-hidden="true"
        focusable="false"
      >
        <path
          d="M8 29V7L32 29V7"
          fill="none"
          stroke="currentColor"
          strokeWidth="5"
          strokeLinecap="round"
          strokeLinejoin="round"
        />
      </svg>
      {!compact && (
        <span className="nofx-wordmark" aria-hidden="true">
          nofx
        </span>
      )}
    </span>
  )
}
