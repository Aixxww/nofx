import { useEffect, useState } from 'react'
import { planningAPI } from '../../lib/planning'
import { formatRequestError } from '../../lib/requestErrors'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'

type Board = {
  coins: { pair: string; score: number }[]
  source: string
  fetched_at: string
}
export function PlanningAI500({
  venue,
  onSelect,
  disabled,
  selected,
  onMarkets,
}: {
  venue: string
  onSelect: (symbol: string) => void
  disabled: boolean
  selected?: string
  onMarkets?: (symbols: string[]) => void
}) {
  const { language } = useLanguage()
  const tp = (key: string, params?: Record<string, string | number>) =>
    t('p14.plan.' + key, language, params)
  const [board, setBoard] = useState<Board | null>(null)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(false)
  const [search, setSearch] = useState('')
  const [revision, setRevision] = useState(0)
  useEffect(() => {
    if (venue !== 'binance') return
    let current = true
    setLoading(true)
    setError('')
    planningAPI<Board>('ai500')
      .then((v) => {
        if (
          !Array.isArray(v.coins) ||
          v.coins.some(
            (c) => typeof c.pair !== 'string' || !Number.isFinite(c.score)
          )
        )
          throw new Error('Invalid AI500 response')
        if (current) {
          setBoard(v)
          onMarkets?.(v.coins.map((coin) => coin.pair))
        }
      })
      .catch((e) => {
        if (current) setError(formatRequestError(e, language))
      })
      .finally(() => {
        if (current) setLoading(false)
      })
    return () => {
      current = false
    }
  }, [venue, revision, onMarkets, language])
  if (venue !== 'binance') return null
  const coins =
    board?.coins.filter((v) =>
      v.pair.toLowerCase().includes(search.toLowerCase())
    ) || []
  return (
    <section className="planning-ai500" aria-label={tp('aiAria')}>
      <div>
        <b>AI500</b>
        <small>{tp('aiCached')}</small>
        <small>{tp('aiLongEntries')}</small>
        <input
          aria-label={tp('aiSearchAria')}
          placeholder={tp('aiSearchPlaceholder')}
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />
        <button
          disabled={loading || disabled}
          onClick={() => setRevision((v) => v + 1)}
        >
          {tp('aiRefresh')}
        </button>
      </div>
      {loading && <p role="status">{tp('aiLoading')}</p>}
      {error && <p role="alert">{error}</p>}
      {!loading && !error && board && (
        <>
          <div className="planning-ai500-symbols">
            {coins.map((v) => (
              <button
                disabled={disabled}
                key={v.pair}
                aria-pressed={selected === v.pair}
                onClick={() => onSelect(v.pair)}
                title={tp('aiScoreTitle', { score: v.score })}
              >
                {v.pair.replace(/USDT$/, '')}{' '}
                <small>{Number(v.score).toFixed(0)}</small>
              </button>
            ))}
          </div>
          {!coins.length && <small>{tp('aiNoMatch')}</small>}
          <small>
            {tp('aiAsOf', {
              time: new Date(board.fetched_at).toLocaleTimeString('en-US'),
              count: board.coins.length,
            })}
          </small>
        </>
      )}
    </section>
  )
}
