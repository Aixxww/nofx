import { useCallback, useEffect, useState, type FormEvent } from 'react'
import { toast } from 'sonner'
import { QRCodeSVG } from 'qrcode.react'
import {
  ShieldCheck,
  ShieldOff,
  Copy,
  Check,
  Download,
  Loader2,
  AlertTriangle,
  KeyRound,
} from 'lucide-react'
import { useAuth } from '../../contexts/AuthContext'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'
import { MfaCodeInput } from '../auth/MfaCodeInput'
import { mfaApi, normalizeCode, type MfaSetupPayload } from '../../lib/mfa'

/**
 * Security settings: TOTP MFA enrollment / disable (P24b restore).
 *
 * Ported from the AiT SecuritySettings (same phase machine and server
 * contract), restyled to NOFX's settings idiom. Enrollment is opt-in;
 * recovery codes are shown exactly once, right after enabling.
 */

type Phase = 'idle' | 'setup' | 'codes' | 'disable'

async function writeClipboard(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text)
      return true
    }
  } catch {
    /* fall through to the legacy path */
  }
  try {
    const area = document.createElement('textarea')
    area.value = text
    area.setAttribute('readonly', '')
    area.style.position = 'fixed'
    area.style.top = '-1000px'
    area.style.opacity = '0'
    document.body.appendChild(area)
    area.select()
    const ok = document.execCommand('copy')
    document.body.removeChild(area)
    return ok
  } catch {
    return false
  }
}

function buildRecoveryFile(email: string | undefined, codes: string[]): string {
  const header = [
    'NOFX — two-factor authentication recovery codes',
    email ? `Account: ${email}` : '',
    `Generated: ${new Date().toISOString()}`,
    '',
    'Each code can be used once, in place of an authenticator code.',
    'Keep this file somewhere safe and offline.',
    '',
  ].filter(Boolean)
  const body = codes.map(
    (code, i) => `${String(i + 1).padStart(2, ' ')}. ${code}`
  )
  return [...header, ...body, ''].join('\n')
}

const primaryBtn =
  'inline-flex items-center justify-center gap-2 bg-nofx-gold hover:bg-nofx-gold-highlight active:scale-[0.98] text-nofx-bg font-semibold px-4 py-2.5 rounded-xl text-sm transition-all disabled:opacity-50 disabled:cursor-not-allowed'
const secondaryBtn =
  'inline-flex items-center justify-center gap-2 border border-[rgba(25,36,52,0.14)] text-nofx-text hover:border-nofx-gold/40 px-4 py-2.5 rounded-xl text-sm font-medium transition-all disabled:opacity-50 disabled:cursor-not-allowed'
const dangerBtn =
  'inline-flex items-center justify-center gap-2 bg-nofx-danger hover:opacity-90 active:scale-[0.98] text-white font-semibold px-4 py-2.5 rounded-xl text-sm transition-all disabled:opacity-50 disabled:cursor-not-allowed'
const errorBox =
  'text-xs text-nofx-danger bg-nofx-danger/8 border border-nofx-danger/25 rounded-lg px-3 py-2'

export function SecuritySettings() {
  const { language } = useLanguage()
  const { user, refreshSessionToken } = useAuth()
  const tm = (key: string, params?: Record<string, string | number>) =>
    t('p24b.mfa.' + key, language, params)

  const [status, setStatus] = useState<boolean | null>(null)
  const [loadError, setLoadError] = useState('')
  const [phase, setPhase] = useState<Phase>('idle')
  const [error, setError] = useState('')

  const [setup, setSetup] = useState<MfaSetupPayload | null>(null)
  const [setupCode, setSetupCode] = useState('')
  const [setupPassword, setSetupPassword] = useState('')
  const [setupBusy, setSetupBusy] = useState(false)

  const [recoveryCodes, setRecoveryCodes] = useState<string[] | null>(null)

  const [disableCode, setDisableCode] = useState('')
  const [disableBusy, setDisableBusy] = useState(false)

  const [copied, setCopied] = useState<string | null>(null)

  const loadStatus = useCallback(async () => {
    setLoadError('')
    const result = await mfaApi.status()
    if (result.ok) {
      setStatus(result.data.enabled)
    } else {
      setStatus(null)
      setLoadError(result.error)
    }
  }, [])

  useEffect(() => {
    void loadStatus()
  }, [loadStatus])

  const flashCopied = (tag: string) => {
    setCopied(tag)
    window.setTimeout(() => {
      setCopied((current) => (current === tag ? null : current))
    }, 2000)
  }

  const copy = async (text: string, tag: string) => {
    if (await writeClipboard(text)) {
      flashCopied(tag)
    } else {
      toast.error(tm('copyFailed'))
    }
  }

  const startSetup = async () => {
    setError('')
    const result = await mfaApi.setup()
    if (!result.ok) {
      setError(result.error || tm('setupFailed'))
      return
    }
    setSetup(result.data)
    setSetupCode('')
    setSetupPassword('')
    setPhase('setup')
  }

  const cancelSetup = () => {
    setSetup(null)
    setSetupCode('')
    setSetupPassword('')
    setError('')
    setPhase('idle')
  }

  const confirmEnable = async (code: string) => {
    if (!setup || setupBusy) return
    const value = normalizeCode(code)
    if (value.length !== 6 || setupPassword === '') return
    setError('')
    setSetupBusy(true)
    // The server holds the pending secret from setup; enabling only
    // proves the code and re-authenticates with the account password.
    const result = await mfaApi.enable(value, setupPassword)
    setSetupBusy(false)
    if (!result.ok) {
      setError(result.error)
      setSetupCode('')
      return
    }
    // The server mints a fresh JWT on enable — keep the stored one in step.
    if (result.data.token) {
      refreshSessionToken(result.data.token)
    }
    setRecoveryCodes(result.data.recovery_codes ?? [])
    setSetup(null)
    setSetupCode('')
    setSetupPassword('')
    setStatus(true)
    setPhase('codes')
    toast.success(tm('enabledToast'))
  }

  const confirmDisable = async (e: FormEvent) => {
    e.preventDefault()
    if (disableBusy) return
    const value = normalizeCode(disableCode)
    if (!value) return
    setError('')
    setDisableBusy(true)
    const result = await mfaApi.disable(value)
    setDisableBusy(false)
    if (!result.ok) {
      setError(result.error)
      return
    }
    // Disable bumps AuthVersion too — adopt the fresh token it returns.
    if (result.data.token) {
      refreshSessionToken(result.data.token)
    }
    setDisableCode('')
    setStatus(false)
    setPhase('idle')
    toast.success(tm('disabledToast'))
  }

  // ── Loading ────────────────────────────────────────────────────────────
  if (status === null) {
    return (
      <div className="space-y-4">
        <div className="flex items-center gap-2 text-sm text-nofx-text-muted">
          <Loader2 size={16} className="animate-spin" />
          {tm('settingsTitle')}
        </div>
        {loadError && (
          <div className={`flex items-start gap-2 ${errorBox}`}>
            <AlertTriangle size={14} className="mt-0.5 shrink-0" />
            <span className="flex-1">{loadError}</span>
            <button
              type="button"
              onClick={() => void loadStatus()}
              className="underline hover:no-underline"
            >
              {tm('retry')}
            </button>
          </div>
        )}
      </div>
    )
  }

  // ── Recovery codes (one-time reveal) ───────────────────────────────────
  if (phase === 'codes' && recoveryCodes) {
    return (
      <div className="space-y-5">
        <div className="flex items-start gap-3">
          <div className="w-10 h-10 rounded-xl flex items-center justify-center border bg-nofx-gold/10 border-nofx-gold/25 shrink-0">
            <KeyRound size={18} className="text-nofx-gold" />
          </div>
          <div>
            <h3 className="text-sm font-semibold text-nofx-text">
              {tm('codesTitle')}
            </h3>
            <p className="text-xs text-nofx-text-muted mt-1">{tm('codesHint')}</p>
          </div>
        </div>

        <div className="grid grid-cols-2 gap-2">
          {recoveryCodes.map((code) => (
            <div
              key={code}
              className="font-mono text-xs tracking-wider text-nofx-text bg-nofx-bg-deeper border border-[rgba(25,36,52,0.14)] rounded-lg px-3 py-2 text-center select-all"
            >
              {code}
            </div>
          ))}
        </div>

        <p className="text-xs text-nofx-gold flex items-center gap-1.5">
          <AlertTriangle size={13} className="shrink-0" />
          {tm('codesWarning')}
        </p>

        <div className="flex flex-wrap gap-2">
          <button
            type="button"
            className={secondaryBtn}
            onClick={() => void copy(recoveryCodes.join('\n'), 'all')}
          >
            {copied === 'all' ? <Check size={14} /> : <Copy size={14} />}
            {copied === 'all' ? tm('copied') : tm('copyAll')}
          </button>
          <button
            type="button"
            className={secondaryBtn}
            onClick={() => {
              const blob = new Blob(
                [buildRecoveryFile(user?.email, recoveryCodes)],
                { type: 'text/plain;charset=utf-8' }
              )
              const url = URL.createObjectURL(blob)
              const link = document.createElement('a')
              link.href = url
              link.download = 'nofx-recovery-codes.txt'
              document.body.appendChild(link)
              link.click()
              document.body.removeChild(link)
              URL.revokeObjectURL(url)
            }}
          >
            <Download size={14} />
            {tm('download')}
          </button>
          <button
            type="button"
            className={primaryBtn}
            onClick={() => {
              setRecoveryCodes(null)
              setPhase('idle')
            }}
          >
            {tm('codesDone')}
          </button>
        </div>
      </div>
    )
  }

  // ── Setup: scan QR, then confirm ───────────────────────────────────────
  if (phase === 'setup' && setup) {
    return (
      <div className="space-y-5">
        <div>
          <h3 className="text-sm font-semibold text-nofx-text mb-1">
            {tm('scanTitle')}
          </h3>
          <p className="text-xs text-nofx-text-muted">{tm('scanHint')}</p>
        </div>

        {/* Always rendered dark-on-white: a themed QR would be unscannable. */}
        <div className="flex justify-center">
          <div className="bg-white rounded-xl p-4 border border-[rgba(25,36,52,0.14)]">
            <QRCodeSVG
              value={setup.otpauth_uri}
              size={168}
              level="M"
              marginSize={0}
              bgColor="#ffffff"
              fgColor="#000000"
            />
          </div>
        </div>

        <div>
          <p className="text-xs text-nofx-text-muted mb-2">{tm('manualTitle')}</p>
          <div className="flex items-center gap-2">
            <code className="flex-1 font-mono text-xs tracking-wider text-nofx-text bg-nofx-bg-deeper border border-[rgba(25,36,52,0.14)] rounded-lg px-3 py-2 break-all">
              {setup.secret}
            </code>
            <button
              type="button"
              className={secondaryBtn}
              onClick={() => void copy(setup.secret, 'secret')}
            >
              {copied === 'secret' ? <Check size={14} /> : <Copy size={14} />}
              {copied === 'secret' ? tm('copied') : tm('copy')}
            </button>
          </div>
        </div>

        <div className="border-t border-[rgba(25,36,52,0.14)] pt-5">
          <h3 className="text-sm font-semibold text-nofx-text mb-1">
            {tm('confirmTitle')}
          </h3>
          <p className="text-xs text-nofx-text-muted mb-4">{tm('confirmHint')}</p>

          <div className="flex flex-col items-center gap-4">
            <div className="w-full">
              <label
                htmlFor="mfa-setup-password"
                className="block text-xs text-nofx-text-muted mb-2"
              >
                {tm('passwordLabel')}
              </label>
              <input
                id="mfa-setup-password"
                type="password"
                autoComplete="current-password"
                value={setupPassword}
                onChange={(e) => setSetupPassword(e.target.value)}
                disabled={setupBusy}
                className="w-full bg-nofx-bg-deeper border border-[rgba(25,36,52,0.14)] rounded-lg px-3 py-2 text-sm text-nofx-text focus:outline-none focus:border-nofx-gold/50"
              />
            </div>
            <MfaCodeInput
              value={setupCode}
              onChange={setSetupCode}
              onComplete={(code) => void confirmEnable(code)}
              disabled={setupBusy}
            />
            {error && <p className={`w-full ${errorBox}`}>{error}</p>}
            <div className="flex gap-2 w-full">
              <button
                type="button"
                className={`${secondaryBtn} flex-1`}
                onClick={cancelSetup}
                disabled={setupBusy}
              >
                {tm('cancel')}
              </button>
              <button
                type="button"
                className={`${primaryBtn} flex-1`}
                onClick={() => void confirmEnable(setupCode)}
                disabled={setupBusy || setupCode.length !== 6 || setupPassword === ''}
              >
                {setupBusy && <Loader2 size={14} className="animate-spin" />}
                {setupBusy ? tm('enabling') : tm('confirmEnable')}
              </button>
            </div>
          </div>
        </div>
      </div>
    )
  }

  // ── Disable ────────────────────────────────────────────────────────────
  if (phase === 'disable') {
    return (
      <form onSubmit={confirmDisable} className="space-y-5">
        <div>
          <h3 className="text-sm font-semibold text-nofx-text mb-1">
            {tm('disableTitle')}
          </h3>
          <p className="text-xs text-nofx-text-muted">{tm('disableHint')}</p>
        </div>

        <div className="flex justify-center">
          <MfaCodeInput
            value={disableCode}
            onChange={setDisableCode}
            disabled={disableBusy}
            autoFocus
          />
        </div>

        {error && <p className={errorBox}>{error}</p>}

        <div className="flex gap-2">
          <button
            type="button"
            className={`${secondaryBtn} flex-1`}
            onClick={() => {
              setPhase('idle')
              setDisableCode('')
              setError('')
            }}
            disabled={disableBusy}
          >
            {tm('cancel')}
          </button>
          <button
            type="submit"
            className={`${dangerBtn} flex-1`}
            disabled={disableBusy || disableCode.length !== 6}
          >
            {disableBusy && <Loader2 size={14} className="animate-spin" />}
            {disableBusy ? tm('disabling') : tm('confirmDisable')}
          </button>
        </div>
      </form>
    )
  }

  // ── Idle: status summary ───────────────────────────────────────────────
  const enabled = status === true
  return (
    <div className="space-y-6">
      <div className="flex items-start justify-between gap-4">
        <div className="flex items-start gap-3">
          <div
            className={`w-10 h-10 rounded-xl flex items-center justify-center border shrink-0 ${
              enabled
                ? 'bg-nofx-success/10 border-nofx-success/25'
                : 'bg-nofx-bg-deeper border-[rgba(25,36,52,0.14)]'
            }`}
          >
            {enabled ? (
              <ShieldCheck size={18} className="text-nofx-success" />
            ) : (
              <ShieldOff size={18} className="text-nofx-text-muted" />
            )}
          </div>
          <div>
            <div className="flex items-center gap-2">
              <h3 className="text-sm font-semibold text-nofx-text">
                {tm('settingsTitle')}
              </h3>
              <span
                className={`text-[11px] px-2 py-0.5 rounded-full ${
                  enabled
                    ? 'bg-nofx-success/10 text-nofx-success'
                    : 'bg-nofx-bg-deeper text-nofx-text-muted'
                }`}
              >
                {enabled ? tm('statusOn') : tm('statusOff')}
              </span>
            </div>
            <p className="text-xs text-nofx-text-muted mt-1.5 max-w-md leading-relaxed">
              {enabled ? tm('descOn') : tm('descOff')}
            </p>
          </div>
        </div>

        <button
          type="button"
          className={`${enabled ? secondaryBtn : primaryBtn} shrink-0`}
          onClick={() => {
            setError('')
            if (enabled) {
              setDisableCode('')
              setPhase('disable')
            } else {
              void startSetup()
            }
          }}
        >
          {enabled ? tm('turnOff') : tm('setup')}
        </button>
      </div>

      {error && <p className={errorBox}>{error}</p>}
    </div>
  )
}
