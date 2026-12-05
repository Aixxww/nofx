import { useCallback, useEffect, useState } from 'react'
import { useNavigate } from 'react-router-dom'
import { toast } from 'sonner'
import {
  Loader2,
  Store,
  Users,
  Copy,
  Eye,
  EyeOff,
  ChevronLeft,
  Bot,
  Grid3X3,
} from 'lucide-react'
import { useLanguage } from '../contexts/LanguageContext'
import { t } from '../i18n/translations'
import { api } from '../lib/api'
import type {
  PublicStrategyView,
  PublicConfigSummary,
} from '../lib/api/strategies'
import { ROUTES } from '../router/paths'

/**
 * Strategy market (P24b restore).
 *
 * Browses strategies other users published. Everything rendered here comes
 * from the server's whitelist serializer: names, descriptions, author
 * display names, usage counts, and — only when the author enabled config
 * visibility — a structural summary (source type, timeframes, indicator
 * names, risk caps). Prompt text and data-source credentials never leave
 * the server; cloning is the explicit act that imports a full config into
 * the cloner's own strategy list.
 */

function SummaryRows({ summary }: { summary: PublicConfigSummary }) {
  const { language } = useLanguage()
  const tm = (key: string, params?: Record<string, string | number>) =>
    t('p24b.market.' + key, language, params)
  const rows: { label: string; value: string }[] = []
  if (summary.coin_source_type) {
    rows.push({ label: tm('coinSource'), value: summary.coin_source_type })
  }
  if (summary.timeframes?.length) {
    rows.push({ label: tm('timeframes'), value: summary.timeframes.join(', ') })
  }
  if (summary.enabled_indicators?.length) {
    rows.push({
      label: tm('indicators'),
      value: summary.enabled_indicators
        .map((name) => name.replace(/^enable_/, ''))
        .join(', '),
    })
  }
  if (summary.max_positions) {
    rows.push({ label: tm('maxPositions'), value: String(summary.max_positions) })
  }
  if (summary.btc_eth_max_leverage) {
    rows.push({
      label: tm('btcEthLeverage'),
      value: `${summary.btc_eth_max_leverage}x`,
    })
  }
  if (summary.altcoin_max_leverage) {
    rows.push({
      label: tm('altcoinLeverage'),
      value: `${summary.altcoin_max_leverage}x`,
    })
  }
  if (summary.min_confidence) {
    rows.push({ label: tm('minConfidence'), value: String(summary.min_confidence) })
  }
  if (summary.grid_symbol) {
    rows.push({ label: tm('gridSymbol'), value: summary.grid_symbol })
  }
  if (summary.grid_count) {
    rows.push({ label: tm('gridCount'), value: String(summary.grid_count) })
  }
  if (rows.length === 0) return null
  return (
    <dl className="grid grid-cols-1 sm:grid-cols-2 gap-x-6 gap-y-2">
      {rows.map((row) => (
        <div key={row.label} className="flex items-baseline justify-between gap-3">
          <dt className="text-xs text-nofx-text-muted shrink-0">{row.label}</dt>
          <dd className="text-xs text-nofx-text font-medium text-right break-all">
            {row.value}
          </dd>
        </div>
      ))}
    </dl>
  )
}

export function StrategyMarketPage() {
  const { language } = useLanguage()
  const navigate = useNavigate()
  const tm = (key: string, params?: Record<string, string | number>) =>
    t('p24b.market.' + key, language, params)

  const [strategies, setStrategies] = useState<PublicStrategyView[] | null>(null)
  const [loadError, setLoadError] = useState('')
  const [selected, setSelected] = useState<PublicStrategyView | null>(null)
  const [detailLoading, setDetailLoading] = useState(false)
  const [cloning, setCloning] = useState(false)

  const load = useCallback(async () => {
    setLoadError('')
    try {
      setStrategies(await api.getMarketStrategies())
    } catch {
      setStrategies([])
      setLoadError(tm('loadFailed'))
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [language])

  useEffect(() => {
    void load()
  }, [load])

  const openDetail = async (id: string) => {
    setDetailLoading(true)
    try {
      setSelected(await api.getMarketStrategy(id))
    } catch {
      toast.error(tm('loadFailed'))
    } finally {
      setDetailLoading(false)
    }
  }

  const handleClone = async () => {
    if (!selected || cloning) return
    setCloning(true)
    try {
      await api.cloneMarketStrategy(selected.id)
      toast.success(tm('cloned'))
      navigate(ROUTES.strategy)
    } catch {
      toast.error(tm('cloneFailed'))
    } finally {
      setCloning(false)
    }
  }

  return (
    <div
      className="min-h-screen pt-20 pb-12 px-4"
      style={{ background: 'var(--background)' }}
    >
      <div className="max-w-4xl mx-auto">
        <div className="flex items-center gap-3 mb-2">
          <Store size={22} className="text-nofx-gold" />
          <h1 className="text-xl font-bold text-nofx-text">{tm('title')}</h1>
        </div>
        <p className="text-sm text-nofx-text-muted mb-6">{tm('subtitle')}</p>

        {selected ? (
          <div className="bg-nofx-bg-lighter backdrop-blur-xl border border-[rgba(25,36,52,0.14)] rounded-2xl p-6 space-y-5">
            <button
              type="button"
              onClick={() => setSelected(null)}
              className="inline-flex items-center gap-1 text-xs text-nofx-text-muted hover:text-nofx-text transition-colors"
            >
              <ChevronLeft size={14} />
              {tm('backToList')}
            </button>

            <div>
              <div className="flex flex-wrap items-center gap-2">
                <h2 className="text-lg font-semibold text-nofx-text">
                  {selected.name}
                </h2>
                <span className="inline-flex items-center gap-1 text-[11px] px-2 py-0.5 rounded-full bg-nofx-gold/10 text-nofx-gold">
                  {selected.strategy_type === 'grid_trading' ? (
                    <Grid3X3 size={11} />
                  ) : (
                    <Bot size={11} />
                  )}
                  {selected.strategy_type === 'grid_trading'
                    ? tm('typeGrid')
                    : tm('typeAi')}
                </span>
                <span className="inline-flex items-center gap-1 text-[11px] px-2 py-0.5 rounded-full bg-nofx-bg-deeper text-nofx-text-muted">
                  {selected.config_visible ? (
                    <Eye size={11} />
                  ) : (
                    <EyeOff size={11} />
                  )}
                  {selected.config_visible ? tm('configVisible') : tm('configHidden')}
                </span>
              </div>
              <p className="text-xs text-nofx-text-muted mt-1.5">
                {tm('byAuthor', { author: selected.author })} ·{' '}
                <Users size={11} className="inline -mt-0.5" />{' '}
                {tm('usedBy', { count: selected.used_by })}
              </p>
              {selected.description && (
                <p className="text-sm text-nofx-text mt-3 leading-relaxed whitespace-pre-wrap">
                  {selected.description}
                </p>
              )}
            </div>

            {detailLoading ? (
              <div className="flex items-center gap-2 text-sm text-nofx-text-muted">
                <Loader2 size={15} className="animate-spin" />
                {tm('loading')}
              </div>
            ) : selected.config_summary ? (
              <div className="border-t border-[rgba(25,36,52,0.14)] pt-4">
                <h3 className="text-xs font-medium text-nofx-text-muted mb-3">
                  {tm('summaryTitle')}
                </h3>
                <SummaryRows summary={selected.config_summary} />
                <p className="text-[11px] text-nofx-text-muted mt-3">
                  {tm('summaryNote')}
                </p>
              </div>
            ) : (
              <p className="text-xs text-nofx-text-muted border-t border-[rgba(25,36,52,0.14)] pt-4">
                {tm('summaryHidden')}
              </p>
            )}

            <div className="border-t border-[rgba(25,36,52,0.14)] pt-4">
              <button
                type="button"
                onClick={() => void handleClone()}
                disabled={cloning}
                className="inline-flex items-center justify-center gap-2 bg-nofx-gold hover:bg-nofx-gold-highlight active:scale-[0.98] text-nofx-bg font-semibold px-4 py-2.5 rounded-xl text-sm transition-all disabled:opacity-50 disabled:cursor-not-allowed"
              >
                {cloning ? (
                  <Loader2 size={14} className="animate-spin" />
                ) : (
                  <Copy size={14} />
                )}
                {tm('clone')}
              </button>
              <p className="text-[11px] text-nofx-text-muted mt-2">{tm('cloneHint')}</p>
            </div>
          </div>
        ) : strategies === null ? (
          <div className="flex items-center gap-2 text-sm text-nofx-text-muted">
            <Loader2 size={16} className="animate-spin" />
            {tm('loading')}
          </div>
        ) : (
          <>
            {loadError && (
              <p className="text-xs text-nofx-danger bg-nofx-danger/8 border border-nofx-danger/25 rounded-lg px-3 py-2 mb-4">
                {loadError}
              </p>
            )}
            {strategies.length === 0 ? (
              <div className="bg-nofx-bg-lighter border border-[rgba(25,36,52,0.14)] rounded-2xl p-10 text-center">
                <Store size={28} className="text-nofx-text-muted mx-auto mb-3" />
                <p className="text-sm text-nofx-text">{tm('empty')}</p>
                <p className="text-xs text-nofx-text-muted mt-1">{tm('emptyHint')}</p>
              </div>
            ) : (
              <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
                {strategies.map((st) => (
                  <button
                    key={st.id}
                    type="button"
                    onClick={() => void openDetail(st.id)}
                    className="text-left bg-nofx-bg-lighter backdrop-blur-xl border border-[rgba(25,36,52,0.14)] rounded-2xl p-5 hover:border-nofx-gold/40 transition-all group"
                  >
                    <div className="flex items-start justify-between gap-3">
                      <h2 className="text-sm font-semibold text-nofx-text group-hover:text-nofx-gold transition-colors">
                        {st.name}
                      </h2>
                      <span className="inline-flex items-center gap-1 text-[11px] px-2 py-0.5 rounded-full bg-nofx-gold/10 text-nofx-gold shrink-0">
                        {st.strategy_type === 'grid_trading' ? (
                          <Grid3X3 size={11} />
                        ) : (
                          <Bot size={11} />
                        )}
                        {st.strategy_type === 'grid_trading'
                          ? tm('typeGrid')
                          : tm('typeAi')}
                      </span>
                    </div>
                    {st.description && (
                      <p className="text-xs text-nofx-text-muted mt-2 leading-relaxed line-clamp-3">
                        {st.description}
                      </p>
                    )}
                    <div className="flex items-center gap-3 mt-4 text-[11px] text-nofx-text-muted">
                      <span>{tm('byAuthor', { author: st.author })}</span>
                      <span className="inline-flex items-center gap-1">
                        <Users size={11} />
                        {tm('usedBy', { count: st.used_by })}
                      </span>
                      <span className="inline-flex items-center gap-1">
                        {st.config_visible ? <Eye size={11} /> : <EyeOff size={11} />}
                        {st.config_visible ? tm('configVisible') : tm('configHidden')}
                      </span>
                    </div>
                  </button>
                ))}
              </div>
            )}
          </>
        )}
      </div>
    </div>
  )
}
