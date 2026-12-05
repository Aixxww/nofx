import { useCallback, useEffect, useState } from 'react'
import { toast } from 'sonner'
import { Loader2, Send, Trash2 } from 'lucide-react'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'
import { api } from '../../lib/api'
import type { TelegramConfig } from '../../lib/api/notifications'

/**
 * Telegram notification settings (P24b restore — notification subset).
 *
 * The user brings their own bot (created via @BotFather) and a chat id.
 * The token is write-only: it is stored encrypted server-side and the API
 * only ever returns a masked hint. Event delivery is fire-and-forget on
 * the server, so nothing here can affect trading.
 */

function Toggle({
  checked,
  onChange,
  disabled,
}: {
  checked: boolean
  onChange: (v: boolean) => void
  disabled?: boolean
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      disabled={disabled}
      onClick={() => onChange(!checked)}
      className={`relative w-10 h-[22px] rounded-full transition-colors shrink-0 disabled:opacity-50 ${
        checked ? 'bg-nofx-gold' : 'bg-nofx-bg-deeper border border-[rgba(25,36,52,0.14)]'
      }`}
    >
      <span
        className={`absolute top-1/2 -translate-y-1/2 w-4 h-4 rounded-full bg-white shadow transition-all ${
          checked ? 'left-[22px]' : 'left-[3px]'
        }`}
      />
    </button>
  )
}

const inputCls =
  'w-full bg-nofx-bg-deeper border border-[rgba(25,36,52,0.14)] rounded-xl px-4 py-3 text-sm text-nofx-text placeholder-nofx-text-muted focus:outline-hidden focus:border-nofx-gold/60 focus:ring-1 focus:ring-nofx-gold/30 transition-all'
const primaryBtn =
  'inline-flex items-center justify-center gap-2 bg-nofx-gold hover:bg-nofx-gold-highlight active:scale-[0.98] text-nofx-bg font-semibold px-4 py-2.5 rounded-xl text-sm transition-all disabled:opacity-50 disabled:cursor-not-allowed'
const secondaryBtn =
  'inline-flex items-center justify-center gap-2 border border-[rgba(25,36,52,0.14)] text-nofx-text hover:border-nofx-gold/40 px-4 py-2.5 rounded-xl text-sm font-medium transition-all disabled:opacity-50 disabled:cursor-not-allowed'

export function TelegramSettings() {
  const { language } = useLanguage()
  const tt = (key: string, params?: Record<string, string | number>) =>
    t('p24b.telegram.' + key, language, params)

  const [config, setConfig] = useState<TelegramConfig | null>(null)
  const [loadError, setLoadError] = useState('')
  const [tokenInput, setTokenInput] = useState('')
  const [chatId, setChatId] = useState('')
  const [enabled, setEnabled] = useState(false)
  const [notifyOpen, setNotifyOpen] = useState(true)
  const [notifyClose, setNotifyClose] = useState(true)
  const [notifyBreaker, setNotifyBreaker] = useState(true)
  const [notifyTraderError, setNotifyTraderError] = useState(true)
  const [saving, setSaving] = useState(false)
  const [testing, setTesting] = useState(false)

  const applyConfig = useCallback((cfg: TelegramConfig) => {
    setConfig(cfg)
    setChatId(cfg.chat_id)
    setEnabled(cfg.enabled)
    setNotifyOpen(cfg.notify_open)
    setNotifyClose(cfg.notify_close)
    setNotifyBreaker(cfg.notify_breaker)
    setNotifyTraderError(cfg.notify_trader_error)
  }, [])

  const load = useCallback(async () => {
    setLoadError('')
    try {
      applyConfig(await api.getTelegramConfig())
    } catch {
      setLoadError(tt('loadFailed'))
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [applyConfig, language])

  useEffect(() => {
    void load()
  }, [load])

  const handleSave = async () => {
    setSaving(true)
    try {
      const updated = await api.updateTelegramConfig({
        bot_token: tokenInput.trim() === '' ? undefined : tokenInput.trim(),
        chat_id: chatId,
        enabled,
        notify_open: notifyOpen,
        notify_close: notifyClose,
        notify_breaker: notifyBreaker,
        notify_trader_error: notifyTraderError,
      })
      applyConfig(updated)
      setTokenInput('')
      toast.success(tt('saved'))
    } catch {
      toast.error(tt('saveFailed'))
    } finally {
      setSaving(false)
    }
  }

  const handleClearToken = async () => {
    setSaving(true)
    try {
      const updated = await api.updateTelegramConfig({ bot_token: '__clear__' })
      applyConfig(updated)
      setTokenInput('')
      toast.success(tt('tokenCleared'))
    } catch {
      toast.error(tt('saveFailed'))
    } finally {
      setSaving(false)
    }
  }

  const handleTest = async () => {
    setTesting(true)
    try {
      await api.sendTelegramTest()
      toast.success(tt('testSent'))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : tt('testFailed'))
    } finally {
      setTesting(false)
    }
  }

  if (config === null) {
    return (
      <div className="space-y-4">
        <div className="flex items-center gap-2 text-sm text-nofx-text-muted">
          <Loader2 size={16} className="animate-spin" />
          {tt('title')}
        </div>
        {loadError && (
          <p className="text-xs text-nofx-danger bg-nofx-danger/8 border border-nofx-danger/25 rounded-lg px-3 py-2">
            {loadError}
          </p>
        )}
      </div>
    )
  }

  const eventRows: {
    label: string
    hint: string
    value: boolean
    set: (v: boolean) => void
  }[] = [
    { label: tt('eventOpen'), hint: tt('eventOpenHint'), value: notifyOpen, set: setNotifyOpen },
    { label: tt('eventClose'), hint: tt('eventCloseHint'), value: notifyClose, set: setNotifyClose },
    { label: tt('eventBreaker'), hint: tt('eventBreakerHint'), value: notifyBreaker, set: setNotifyBreaker },
    { label: tt('eventError'), hint: tt('eventErrorHint'), value: notifyTraderError, set: setNotifyTraderError },
  ]

  return (
    <div className="space-y-6">
      <div>
        <h3 className="text-sm font-semibold text-nofx-text">{tt('title')}</h3>
        <p className="text-xs text-nofx-text-muted mt-1 leading-relaxed">
          {tt('intro')}
        </p>
      </div>

      <div className="space-y-4">
        <div>
          <label className="block text-xs font-medium text-nofx-text-muted mb-2">
            {tt('botToken')}
          </label>
          <div className="flex gap-2">
            <input
              type="password"
              value={tokenInput}
              onChange={(e) => setTokenInput(e.target.value)}
              className={inputCls}
              placeholder={
                config.has_token
                  ? `${config.token_hint ?? '••••'} — ${tt('tokenKeepHint')}`
                  : '123456789:AA...'
              }
              autoComplete="off"
            />
            {config.has_token && (
              <button
                type="button"
                className={secondaryBtn}
                onClick={() => void handleClearToken()}
                disabled={saving}
                title={tt('clearToken')}
              >
                <Trash2 size={15} />
              </button>
            )}
          </div>
          <p className="text-[11px] text-nofx-text-muted mt-1.5">{tt('tokenHint')}</p>
        </div>

        <div>
          <label className="block text-xs font-medium text-nofx-text-muted mb-2">
            {tt('chatId')}
          </label>
          <input
            type="text"
            value={chatId}
            onChange={(e) => setChatId(e.target.value)}
            className={inputCls}
            placeholder="123456789"
            autoComplete="off"
          />
          <p className="text-[11px] text-nofx-text-muted mt-1.5">{tt('chatIdHint')}</p>
        </div>

        <div className="flex items-center justify-between gap-4 border-t border-[rgba(25,36,52,0.14)] pt-5">
          <div>
            <p className="text-sm font-medium text-nofx-text">{tt('enabled')}</p>
            <p className="text-xs text-nofx-text-muted mt-0.5">{tt('enabledHint')}</p>
          </div>
          <Toggle checked={enabled} onChange={setEnabled} />
        </div>

        <div className="space-y-3 border-t border-[rgba(25,36,52,0.14)] pt-5">
          <p className="text-xs font-medium text-nofx-text-muted">{tt('eventsTitle')}</p>
          {eventRows.map((row) => (
            <div key={row.label} className="flex items-center justify-between gap-4">
              <div>
                <p className="text-sm text-nofx-text">{row.label}</p>
                <p className="text-[11px] text-nofx-text-muted mt-0.5">{row.hint}</p>
              </div>
              <Toggle checked={row.value} onChange={row.set} disabled={!enabled} />
            </div>
          ))}
        </div>
      </div>

      <div className="flex flex-wrap gap-2 border-t border-[rgba(25,36,52,0.14)] pt-5">
        <button
          type="button"
          className={`${primaryBtn} flex-1`}
          onClick={() => void handleSave()}
          disabled={saving}
        >
          {saving && <Loader2 size={14} className="animate-spin" />}
          {tt('save')}
        </button>
        <button
          type="button"
          className={secondaryBtn}
          onClick={() => void handleTest()}
          disabled={testing || !config.has_token || !config.chat_id}
          title={tt('testHint')}
        >
          {testing ? (
            <Loader2 size={14} className="animate-spin" />
          ) : (
            <Send size={14} />
          )}
          {tt('test')}
        </button>
      </div>
      <p className="text-[11px] text-nofx-text-muted -mt-3">{tt('testHint')}</p>
    </div>
  )
}
