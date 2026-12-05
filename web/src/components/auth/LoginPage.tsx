import { BrandLogo } from '../common/BrandLogo'
import React, { useState, useEffect } from 'react'
import { Eye, EyeOff, Loader2, ArrowRight, ArrowLeft, ShieldCheck } from 'lucide-react'
import { useNavigate } from 'react-router-dom'
import { toast } from 'sonner'
import { useAuth } from '../../contexts/AuthContext'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'
import { normalizeCode } from '../../lib/mfa'
import { DeepVoidBackground } from '../common/DeepVoidBackground'
import { ThemeToggle } from '../common/ThemeToggle'
import { MfaCodeInput } from './MfaCodeInput'

export function LoginPage() {
  const { language } = useLanguage()
  const { login, verifyMfa } = useAuth()
  const navigate = useNavigate()
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const [showPassword, setShowPassword] = useState(false)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(false)
  // MFA challenge state (P24b): set when the password step returns 202.
  const [mfaToken, setMfaToken] = useState<string | null>(null)
  const [mfaCode, setMfaCode] = useState('')
  const [mfaRecovery, setMfaRecovery] = useState('')
  const [useRecovery, setUseRecovery] = useState(false)
  const [mfaError, setMfaError] = useState('')
  const [mfaAttemptsLeft, setMfaAttemptsLeft] = useState<number | null>(null)
  const [verifying, setVerifying] = useState(false)
  const [expiredToastId, setExpiredToastId] = useState<string | number | null>(
    null
  )

  useEffect(() => {
    localStorage.removeItem('auth_token')
    localStorage.removeItem('auth_user')
    localStorage.removeItem('user_id')
  }, [])

  useEffect(() => {
    if (sessionStorage.getItem('from401') === 'true') {
      const id = toast.warning(t('sessionExpired', language), {
        duration: Infinity,
      })
      setExpiredToastId(id)
      sessionStorage.removeItem('from401')
    }
  }, [language])

  // Account wipe was removed from the public API (it was an unauthenticated
  // destructive endpoint). It now runs as a local CLI command on the server,
  // so we surface the instruction instead of calling an endpoint.
  const handleResetAccount = () => {
    toast(t('resetAccountCliIntro', language), {
      description: 'nofx reset-account',
      duration: 10000,
    })
  }

  const handleLogin = async (e: React.FormEvent) => {
    e.preventDefault()
    setError('')
    setLoading(true)
    const result = await login(email, password)
    setLoading(false)
    if (result.success) {
      if (expiredToastId) toast.dismiss(expiredToastId)
    } else if (result.mfaRequired && result.mfaToken) {
      // Password accepted; move to the authenticator step.
      setMfaToken(result.mfaToken)
      setMfaCode('')
      setMfaRecovery('')
      setUseRecovery(false)
      setMfaError('')
      setMfaAttemptsLeft(null)
    } else {
      const msg = result.message || t('loginFailed', language)
      setError(msg)
      toast.error(msg)
    }
  }

  const cancelMfa = () => {
    setMfaToken(null)
    setMfaCode('')
    setMfaRecovery('')
    setMfaError('')
    setMfaAttemptsLeft(null)
  }

  const handleVerifyMfa = async (rawCode: string) => {
    if (!mfaToken || verifying) return
    const code = normalizeCode(rawCode)
    if (!code) return
    setMfaError('')
    setVerifying(true)
    const result = await verifyMfa(mfaToken, code)
    setVerifying(false)
    if (result.success) {
      if (expiredToastId) toast.dismiss(expiredToastId)
      return
    }
    if (result.reason === 'invalid_code') {
      // Typo-level failure: the challenge survives, retry in place.
      setMfaError(t('p24b.mfa.invalidCode', language))
      setMfaAttemptsLeft(result.attemptsLeft ?? null)
      setMfaCode('')
      setMfaRecovery('')
      return
    }
    // Terminal failure (expired / too many attempts / limiter): restart
    // from the password step.
    const msg =
      result.reason === 'too_many_attempts'
        ? t('p24b.mfa.tooManyAttempts', language)
        : t('p24b.mfa.challengeExpired', language)
    cancelMfa()
    setError(msg)
    toast.error(msg)
  }

  return (
    <DeepVoidBackground className="nofx-auth" disableAnimation>
      {/* Self-contained centering grid — works regardless of parent flex setup */}
      <main className="flex-1 grid lg:grid-cols-2">
        {/* ───────── LEFT: brand panel (desktop only) ───────── */}
        <section className="hidden lg:flex flex-col justify-between p-12 xl:p-16 relative overflow-hidden">
          {/* Soft brand background */}
          <div className="absolute -left-32 top-1/3 w-md h-112 bg-nofx-gold/6 rounded-full blur-3xl pointer-events-none" />
          <div className="absolute -right-16 bottom-0 w-72 h-72 bg-nofx-accent/4 rounded-full blur-3xl pointer-events-none" />

          {/* Brand mark */}
          <div className="flex items-center gap-3 relative">
            <BrandLogo />
          </div>

          {/* Headline */}
          <div className="relative max-w-lg">
            <div className="inline-flex items-center gap-2 mb-7 px-3 py-1 rounded-full border border-nofx-gold/20 bg-nofx-gold/6">
              <div className="w-1.5 h-1.5 rounded-full bg-nofx-gold" />
              <span className="text-xs font-medium text-nofx-gold">
                {t('p14.chrome.badgeWorkspace', language)}
              </span>
            </div>
            <h2 className="text-4xl xl:text-5xl font-bold tracking-tight text-nofx-text leading-[1.05]">
              {language === 'zh' ? (
                <>
                  AI 驱动
                  <br />
                  <span className="text-nofx-gold">多市场交易终端</span>
                </>
              ) : language === 'id' ? (
                <>
                  Terminal Trading
                  <br />
                  <span className="text-nofx-gold">Multi-Pasar AI</span>
                </>
              ) : (
                <>
                  AI-Powered
                  <br />
                  <span className="text-nofx-gold">Trading Terminal</span>
                </>
              )}
            </h2>
            <p className="mt-5 text-nofx-text-muted text-base leading-relaxed max-w-md">
              {language === 'zh'
                ? '在币安、OKX 与 Hyperliquid 上，由 AI 智能体 24/7 自动交易。使用你自己的交易所与 AI 密钥——自托管部署，完全由你掌控。'
                : 'Trade Binance, OKX and Hyperliquid with an AI agent that runs 24/7. Bring your own exchange and AI keys — self-hosted and fully under your control.'}
            </p>
          </div>

          {/* Stats strip */}
          <div className="relative grid grid-cols-3 gap-8 max-w-md">
            <Stat
              value="3"
              label={language === 'zh' ? '交易所' : 'Exchanges'}
            />
            <Stat
              value="8+"
              label={language === 'zh' ? 'AI 服务商' : 'AI Providers'}
            />
            <Stat
              value="24/7"
              label={
                language === 'zh'
                  ? '全天候运行'
                  : language === 'id'
                    ? 'Sepanjang Waktu'
                    : 'Always On'
              }
            />
          </div>
        </section>

        {/* ───────── RIGHT: form panel ───────── */}
        <section className="flex items-center justify-center p-6 sm:p-12 relative">
          <div className="absolute right-5 top-5 sm:right-8 sm:top-8">
            <ThemeToggle />
          </div>
          <div className="w-full max-w-sm">
            {/* Mobile brand */}
            <div className="lg:hidden flex flex-col items-center gap-3 mb-10">
              <BrandLogo />
            </div>

            {/* Form header */}
            <div className="mb-7">
              <h1 className="text-[26px] sm:text-3xl font-bold tracking-tight text-nofx-text">
                {mfaToken
                  ? t('p24b.mfa.loginTitle', language)
                  : t('signIn', language)}
              </h1>
              <p className="mt-1.5 text-sm text-nofx-text-muted">
                {mfaToken
                  ? t('p24b.mfa.loginHint', language)
                  : language === 'zh'
                    ? '使用邮箱继续'
                    : language === 'id'
                      ? 'Lanjutkan dengan email Anda'
                      : 'Continue with your email'}
              </p>
            </div>

            {mfaToken ? (
              /* ── MFA step (P24b) ─────────────────────────────────── */
              <form
                onSubmit={(e) => {
                  e.preventDefault()
                  void handleVerifyMfa(useRecovery ? mfaRecovery : mfaCode)
                }}
                className="space-y-4"
              >
                <div className="flex items-center gap-2 text-xs text-nofx-text-muted">
                  <ShieldCheck size={14} className="text-nofx-gold" />
                  <span>{email}</span>
                </div>

                {useRecovery ? (
                  <div>
                    <label className="block text-[10.5px] font-medium uppercase tracking-[0.14em] text-nofx-text-muted mb-2">
                      {t('p24b.mfa.recoveryLabel', language)}
                    </label>
                    <input
                      type="text"
                      value={mfaRecovery}
                      onChange={(e) => setMfaRecovery(e.target.value)}
                      className="w-full bg-nofx-bg-lighter border border-[rgba(25,36,52,0.14)] rounded-lg px-4 py-[11px] text-[14px] font-mono tracking-wider text-nofx-text placeholder-nofx-text-muted focus:outline-hidden focus:border-nofx-gold/50 focus:ring-2 focus:ring-nofx-gold/20 transition-all"
                      placeholder="XXXXXXXXXXXXX"
                      autoFocus
                      autoComplete="one-time-code"
                    />
                  </div>
                ) : (
                  <div className="flex justify-center py-1">
                    <MfaCodeInput
                      value={mfaCode}
                      onChange={setMfaCode}
                      onComplete={(code) => void handleVerifyMfa(code)}
                      disabled={verifying}
                      autoFocus
                    />
                  </div>
                )}

                {mfaError && (
                  <div className="flex items-start gap-2 rounded-lg border border-nofx-danger/25 bg-nofx-danger/8 px-3 py-2.5 text-xs text-nofx-danger">
                    <span className="text-nofx-danger font-bold mt-px">!</span>
                    <span className="leading-relaxed">
                      {mfaError}
                      {mfaAttemptsLeft !== null &&
                        ` ${t('p24b.mfa.attemptsLeft', language, { count: mfaAttemptsLeft })}`}
                    </span>
                  </div>
                )}

                <button
                  type="submit"
                  disabled={
                    verifying ||
                    (useRecovery
                      ? normalizeCode(mfaRecovery).length === 0
                      : mfaCode.length !== 6)
                  }
                  className="group mt-2 flex w-full items-center justify-center gap-2 rounded-lg bg-nofx-gold py-[11px] text-sm font-semibold text-nofx-bg transition-all hover:bg-nofx-gold-highlight active:scale-[0.98] disabled:cursor-not-allowed disabled:opacity-60"
                >
                  {verifying ? (
                    <>
                      <Loader2 size={16} className="animate-spin" />
                      {t('p24b.mfa.verifying', language)}
                    </>
                  ) : (
                    <>
                      {t('p24b.mfa.verify', language)}
                      <ArrowRight
                        size={16}
                        className="transition-transform group-hover:translate-x-0.5"
                      />
                    </>
                  )}
                </button>

                <div className="flex items-center justify-between text-xs">
                  <button
                    type="button"
                    onClick={cancelMfa}
                    className="inline-flex items-center gap-1 text-nofx-text-muted hover:text-nofx-text transition-colors"
                  >
                    <ArrowLeft size={13} />
                    {t('p24b.mfa.backToLogin', language)}
                  </button>
                  <button
                    type="button"
                    onClick={() => {
                      setUseRecovery(!useRecovery)
                      setMfaError('')
                    }}
                    className="text-nofx-text-muted hover:text-nofx-gold transition-colors"
                  >
                    {useRecovery
                      ? t('p24b.mfa.useAuthenticator', language)
                      : t('p24b.mfa.useRecovery', language)}
                  </button>
                </div>
              </form>
            ) : (
            /* Form */
            <form onSubmit={handleLogin} className="space-y-4">
              {/* Email */}
              <div>
                <label className="block text-[10.5px] font-medium uppercase tracking-[0.14em] text-nofx-text-muted mb-2">
                  {t('email', language)}
                </label>
                <input
                  type="email"
                  value={email}
                  onChange={(e) => setEmail(e.target.value)}
                  className="w-full bg-nofx-bg-lighter border border-[rgba(25,36,52,0.14)] rounded-lg px-4 py-[11px] text-[14px] text-nofx-text placeholder-nofx-text-muted focus:outline-hidden focus:border-nofx-gold/50 focus:bg-nofx-bg-lighter focus:ring-2 focus:ring-nofx-gold/20 transition-all"
                  placeholder="you@example.com"
                  required
                  autoFocus
                  autoComplete="email"
                />
              </div>

              {/* Password */}
              <div>
                <div className="flex items-center justify-between mb-2">
                  <label className="text-[10.5px] font-medium uppercase tracking-[0.14em] text-nofx-text-muted">
                    {t('password', language)}
                  </label>
                  <button
                    type="button"
                    onClick={() => navigate('/reset-password')}
                    className="text-xs text-nofx-text-muted hover:text-nofx-gold transition-colors"
                  >
                    {t('forgotPassword', language)}
                  </button>
                </div>
                <div className="relative">
                  <input
                    type={showPassword ? 'text' : 'password'}
                    value={password}
                    onChange={(e) => setPassword(e.target.value)}
                    className="w-full bg-nofx-bg-lighter border border-[rgba(25,36,52,0.14)] rounded-lg px-4 py-[11px] pr-11 text-[14px] text-nofx-text placeholder-nofx-text-muted focus:outline-hidden focus:border-nofx-gold/50 focus:bg-nofx-bg-lighter focus:ring-2 focus:ring-nofx-gold/20 transition-all"
                    placeholder="••••••••"
                    required
                    autoComplete="current-password"
                  />
                  <button
                    type="button"
                    onClick={() => setShowPassword(!showPassword)}
                    className="absolute right-3 top-1/2 -translate-y-1/2 text-nofx-text-muted hover:text-nofx-text transition-colors"
                    aria-label={
                      showPassword ? 'Hide password' : 'Show password'
                    }
                  >
                    {showPassword ? <EyeOff size={16} /> : <Eye size={16} />}
                  </button>
                </div>
              </div>

              {/* Error banner */}
              {error && (
                <div className="flex items-start gap-2 rounded-lg border border-nofx-danger/25 bg-nofx-danger/8 px-3 py-2.5 text-xs text-nofx-danger">
                  <span className="text-nofx-danger font-bold mt-px">!</span>
                  <span className="leading-relaxed">{error}</span>
                </div>
              )}

              {/* Submit */}
              <button
                type="submit"
                disabled={loading}
                className="group mt-2 flex w-full items-center justify-center gap-2 rounded-lg bg-nofx-gold py-[11px] text-sm font-semibold text-nofx-bg transition-all hover:bg-nofx-gold-highlight active:scale-[0.98] disabled:cursor-not-allowed disabled:opacity-60"
              >
                {loading ? (
                  <>
                    <Loader2 size={16} className="animate-spin" />
                    {t('loggingIn', language) || 'Signing in...'}
                  </>
                ) : (
                  <>
                    {t('signIn', language)}
                    <ArrowRight
                      size={16}
                      className="transition-transform group-hover:translate-x-0.5"
                    />
                  </>
                )}
              </button>
            </form>
            )}

            {/* Footer */}
            <div className="mt-8 pt-5 border-t border-[rgba(25,36,52,0.14)] flex items-center justify-between text-[11px]">
              <span className="text-nofx-text-muted">
                {t('p14.chrome.localWorkspace', language)}
              </span>
              <button
                type="button"
                onClick={handleResetAccount}
                className="text-nofx-text-muted transition-colors hover:text-nofx-danger"
              >
                {t('forgotAccount', language)}
              </button>
            </div>
          </div>
        </section>
      </main>
    </DeepVoidBackground>
  )
}

function Stat({ value, label }: { value: string; label: string }) {
  return (
    <div>
      <div className="font-sans text-2xl xl:text-3xl font-bold text-nofx-text">
        {value}
      </div>
      <div className="mt-1 text-[10.5px] uppercase tracking-[0.14em] text-nofx-text-muted">
        {label}
      </div>
    </div>
  )
}
