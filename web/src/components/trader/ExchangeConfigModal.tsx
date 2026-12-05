import React, { useState, useEffect } from 'react'
import type { Exchange } from '../../types'
import { t, type Language } from '../../i18n/translations'
import { api } from '../../lib/api'
import { useAuth } from '../../contexts/AuthContext'
import { HyperliquidWalletConnect } from '../common/HyperliquidWalletConnect'
import { HyperliquidFundsPanel } from '../common/HyperliquidFundsPanel'
import { getExchangeIcon } from '../common/ExchangeIcons'
import {
  TwoStageKeyModal,
  type TwoStageKeyModalResult,
} from '../modals/TwoStageKeyModal'
import {
  WebCryptoEnvironmentCheck,
  type WebCryptoCheckStatus,
} from '../common/WebCryptoEnvironmentCheck'
import {
  BookOpen,
  Trash2,
  ExternalLink,
  UserPlus,
  Key,
  Shield,
  ChevronLeft,
  Check,
  Copy,
  ArrowRight,
} from 'lucide-react'
import { toast } from 'sonner'
import { getShortName } from './utils'

// Supported exchange templates
const SUPPORTED_EXCHANGE_TEMPLATES = [
  { exchange_type: 'binance', name: 'Binance Futures', type: 'cex' as const },
  { exchange_type: 'okx', name: 'OKX Futures', type: 'cex' as const },
  { exchange_type: 'hyperliquid', name: 'Hyperliquid', type: 'dex' as const },
]

interface ExchangeConfigModalProps {
  allExchanges: Exchange[]
  editingExchangeId: string | null
  initialExchangeType?: string | null
  allowedExchangeTypes?: string[]
  onSave: (
    exchangeId: string | null,
    exchangeType: string,
    accountName: string,
    apiKey: string,
    secretKey?: string,
    passphrase?: string,
    testnet?: boolean,
    hyperliquidWalletAddr?: string
  ) => Promise<void>
  onDelete: (exchangeId: string) => void
  onClose: () => void
  language: Language
}

// Step indicator component
function StepIndicator({
  currentStep,
  labels,
}: {
  currentStep: number
  labels: string[]
}) {
  return (
    <div className="flex items-center justify-center gap-2 mb-6">
      {labels.map((label, index) => (
        <React.Fragment key={index}>
          <div className="flex items-center gap-2">
            <div
              className="w-8 h-8 rounded-full flex items-center justify-center text-sm font-bold transition-all"
              style={{
                background:
                  index < currentStep
                    ? '#2E8B57'
                    : index === currentStep
                      ? '#295be8'
                      : '#edf1f7',
                color: index <= currentStep ? '#fff' : '#707e92',
              }}
            >
              {index < currentStep ? <Check className="w-4 h-4" /> : index + 1}
            </div>
            <span
              className="text-xs font-medium hidden sm:block"
              style={{ color: index === currentStep ? '#192434' : '#707e92' }}
            >
              {label}
            </span>
          </div>
          {index < labels.length - 1 && (
            <div
              className="w-8 h-0.5 mx-1"
              style={{
                background: index < currentStep ? '#2E8B57' : '#edf1f7',
              }}
            />
          )}
        </React.Fragment>
      ))}
    </div>
  )
}

// Exchange card component
function ExchangeCard({
  template,
  selected,
  onClick,
  disabled,
}: {
  template: (typeof SUPPORTED_EXCHANGE_TEMPLATES)[0]
  selected: boolean
  onClick: () => void
  disabled?: boolean
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      disabled={disabled}
      className="flex flex-col items-center gap-2 p-4 rounded-xl transition-all hover:scale-105 disabled:opacity-50 disabled:cursor-not-allowed disabled:hover:scale-100"
      style={{
        background: selected ? 'rgba(41,91,232, 0.15)' : '#ffffff',
        border: selected
          ? '2px solid #295be8'
          : '2px solid rgba(25,36,52,0.14)',
      }}
    >
      <div className="relative">
        {getExchangeIcon(template.exchange_type, { width: 48, height: 48 })}
        {selected && (
          <div
            className="absolute -top-1 -right-1 w-5 h-5 rounded-full flex items-center justify-center"
            style={{ background: '#2E8B57' }}
          >
            <Check className="w-3 h-3 text-white" />
          </div>
        )}
      </div>
      <span className="text-sm font-semibold" style={{ color: 'var(--text-primary)' }}>
        {getShortName(template.name)}
      </span>
      <span
        className="text-xs px-2 py-0.5 rounded-full"
        style={{
          background:
            template.type === 'cex'
              ? 'rgba(41,91,232, 0.2)'
              : 'rgba(41,91,232, 0.2)',
          color: template.type === 'cex' ? '#295be8' : '#295be8',
        }}
      >
        {template.type.toUpperCase()}
      </span>
    </button>
  )
}

export function ExchangeConfigModal({
  allExchanges,
  editingExchangeId,
  initialExchangeType,
  allowedExchangeTypes,
  onSave,
  onDelete,
  onClose,
  language,
}: ExchangeConfigModalProps) {
  const { user } = useAuth()
  // Step: 0 = select exchange, 1 = configure
  const [currentStep, setCurrentStep] = useState(
    editingExchangeId || initialExchangeType ? 1 : 0
  )
  const [selectedExchangeType, setSelectedExchangeType] = useState(
    initialExchangeType || ''
  )
  const [apiKey, setApiKey] = useState('')
  const [secretKey, setSecretKey] = useState('')
  const [passphrase, setPassphrase] = useState('')
  const [testnet, setTestnet] = useState(false)
  const [showGuide, setShowGuide] = useState(false)
  const [serverIP, setServerIP] = useState<{
    public_ip: string
    message: string
  } | null>(null)
  const [loadingIP, setLoadingIP] = useState(false)
  const [copiedIP, setCopiedIP] = useState(false)
  const [webCryptoStatus, setWebCryptoStatus] =
    useState<WebCryptoCheckStatus>('idle')
  const [showBinanceGuide, setShowBinanceGuide] = useState(false)

  // Other state
  const [secureInputTarget, setSecureInputTarget] = useState<
    null | 'hyperliquid'
  >(null)
  const [isSaving, setIsSaving] = useState(false)
  const [accountName, setAccountName] = useState('')

  const selectedExchange = editingExchangeId
    ? allExchanges?.find((e) => e.id === editingExchangeId)
    : null

  const selectedTemplate = editingExchangeId
    ? SUPPORTED_EXCHANGE_TEMPLATES.find(
        (t) => t.exchange_type === selectedExchange?.exchange_type
      )
    : SUPPORTED_EXCHANGE_TEMPLATES.find(
        (t) => t.exchange_type === selectedExchangeType
      )

  const currentExchangeType = editingExchangeId
    ? selectedExchange?.exchange_type
    : selectedExchangeType

  // Plain official sites only (cleaned build removed all upstream
  // referral/affiliate parameters).
  const exchangeRegistrationLinks: Record<string, { url: string }> = {
    binance: { url: 'https://www.binance.com' },
    okx: { url: 'https://www.okx.com' },
    hyperliquid: { url: 'https://app.hyperliquid.xyz' },
  }

  // Initialize form when editing
  useEffect(() => {
    if (editingExchangeId && selectedExchange) {
      setAccountName(selectedExchange.account_name || '')
      setApiKey(selectedExchange.apiKey || '')
      setSecretKey(selectedExchange.secretKey || '')
      setPassphrase('')
      setTestnet(selectedExchange.testnet || false)
    }
  }, [editingExchangeId, selectedExchange])

  // Load server IP for Binance
  useEffect(() => {
    if (currentExchangeType === 'binance' && !serverIP) {
      setLoadingIP(true)
      api
        .getServerIP()
        .then((data) => setServerIP(data))
        .catch((err) => console.error('Failed to load server IP:', err))
        .finally(() => setLoadingIP(false))
    }
  }, [currentExchangeType, serverIP])

  const handleCopyIP = async (ip: string) => {
    try {
      if (navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(ip)
        setCopiedIP(true)
        setTimeout(() => setCopiedIP(false), 2000)
        toast.success(t('ipCopied', language))
      } else {
        const textArea = document.createElement('textarea')
        textArea.value = ip
        textArea.style.position = 'fixed'
        textArea.style.left = '-999999px'
        document.body.appendChild(textArea)
        textArea.select()
        document.execCommand('copy')
        document.body.removeChild(textArea)
        setCopiedIP(true)
        setTimeout(() => setCopiedIP(false), 2000)
        toast.success(t('ipCopied', language))
      }
    } catch {
      toast.error(t('copyIPFailed', language))
    }
  }

  const secureInputContextLabel =
    secureInputTarget === 'hyperliquid'
      ? t('hyperliquidExchangeName', language)
      : undefined

  const handleSecureInputComplete = ({ value }: TwoStageKeyModalResult) => {
    const trimmed = value.trim()
    if (secureInputTarget === 'hyperliquid') setApiKey(trimmed)
    setSecureInputTarget(null)
  }

  const handleSelectExchange = (exchangeType: string) => {
    setSelectedExchangeType(exchangeType)
    setCurrentStep(1)
  }

  const handleBack = () => {
    if (editingExchangeId) {
      onClose()
    } else {
      setCurrentStep(0)
      setSelectedExchangeType('')
    }
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (isSaving) return
    if (!editingExchangeId && !selectedExchangeType) return

    const trimmedAccountName = accountName.trim()
    if (!trimmedAccountName) {
      toast.error(t('exchangeConfig.pleaseEnterAccountName', language))
      return
    }

    const exchangeId = editingExchangeId || null
    const exchangeType = currentExchangeType || ''

    // When editing, blank credential fields mean "keep the stored value"
    // (the backend preserves stored credentials for empty fields, the same
    // contract as the AI model form). Only require input for credentials
    // that are not already stored — and say so instead of silently no-oping.
    const keepKey = !!editingExchangeId && !!selectedExchange?.has_api_key
    const keepSecret =
      !!editingExchangeId && !!selectedExchange?.has_secret_key
    const keepPassphrase =
      !!editingExchangeId && !!selectedExchange?.has_passphrase
    if (!apiKey.trim() && !keepKey) {
      toast.error('Please enter the API key')
      return
    }
    if (!secretKey.trim() && !keepSecret) {
      toast.error('Please enter the secret key')
      return
    }
    if (
      currentExchangeType === 'okx' &&
      !passphrase.trim() &&
      !keepPassphrase
    ) {
      toast.error('Please enter the passphrase')
      return
    }

    setIsSaving(true)
    try {
      if (currentExchangeType === 'binance') {
        await onSave(
          exchangeId,
          exchangeType,
          trimmedAccountName,
          apiKey.trim(),
          secretKey.trim(),
          '',
          testnet
        )
      } else if (currentExchangeType === 'okx') {
        await onSave(
          exchangeId,
          exchangeType,
          trimmedAccountName,
          apiKey.trim(),
          secretKey.trim(),
          passphrase.trim(),
          testnet
        )
      } else if (currentExchangeType === 'hyperliquid') {
        toast.error(
          language === 'zh'
            ? '使用钱包授权流程连接 Hyperliquid。'
            : 'Use the wallet authorization flow to connect Hyperliquid.'
        )
        return
      } else {
        await onSave(
          exchangeId,
          exchangeType,
          trimmedAccountName,
          apiKey.trim(),
          secretKey.trim(),
          '',
          testnet
        )
      }
    } finally {
      setIsSaving(false)
    }
  }

  const stepLabels = [
    t('exchangeConfig.selectExchange', language),
    t('exchangeConfig.configure', language),
  ]
  const cexExchanges = SUPPORTED_EXCHANGE_TEMPLATES.filter(
    (t) =>
      t.type === 'cex' &&
      (!allowedExchangeTypes || allowedExchangeTypes.includes(t.exchange_type))
  )
  const dexExchanges = SUPPORTED_EXCHANGE_TEMPLATES.filter(
    (t) =>
      t.type === 'dex' &&
      (!allowedExchangeTypes || allowedExchangeTypes.includes(t.exchange_type))
  )

  return (
    <div className="fixed inset-0 bg-black/60 flex items-center justify-center z-50 p-4 overflow-y-auto backdrop-blur-xs">
      <div
        className="rounded-2xl w-full max-w-2xl relative my-8 shadow-2xl"
        style={{ background: 'var(--panel-bg)', maxHeight: 'calc(100vh - 4rem)' }}
      >
        {/* Header */}
        <div className="flex items-center justify-between p-6 pb-2">
          <div className="flex items-center gap-3">
            {currentStep > 0 && !editingExchangeId && (
              <button
                type="button"
                onClick={handleBack}
                className="p-2 rounded-lg hover:bg-black/5 transition-colors"
              >
                <ChevronLeft className="w-5 h-5" style={{ color: 'var(--text-tertiary)' }} />
              </button>
            )}
            <h3 className="text-xl font-bold" style={{ color: 'var(--text-primary)' }}>
              {editingExchangeId
                ? t('editExchange', language)
                : t('addExchange', language)}
            </h3>
          </div>
          <div className="flex items-center gap-2">
            {currentExchangeType === 'binance' && currentStep === 1 && (
              <button
                type="button"
                onClick={() => setShowGuide(true)}
                className="px-3 py-2 rounded-lg text-sm font-semibold transition-all hover:scale-105 flex items-center gap-2"
                style={{
                  background: 'rgba(41,91,232, 0.1)',
                  color: 'var(--color-nofx-gold)',
                }}
              >
                <BookOpen className="w-4 h-4" />
                {t('viewGuide', language)}
              </button>
            )}
            {editingExchangeId && (
              <button
                type="button"
                onClick={() => onDelete(editingExchangeId)}
                className="p-2 rounded-lg hover:bg-nofx-danger/20 transition-colors"
                style={{ color: '#D6433A' }}
              >
                <Trash2 className="w-4 h-4" />
              </button>
            )}
            <button
              type="button"
              onClick={onClose}
              className="p-2 rounded-lg hover:bg-black/5 transition-colors"
              style={{ color: 'var(--text-tertiary)' }}
            >
              ✕
            </button>
          </div>
        </div>

        {/* Step Indicator */}
        {!editingExchangeId && (
          <div className="px-6">
            <StepIndicator currentStep={currentStep} labels={stepLabels} />
          </div>
        )}

        {/* Content */}
        <div
          className="px-6 pb-6 overflow-y-auto"
          style={{ maxHeight: 'calc(100vh - 16rem)' }}
        >
          {/* Step 0: Select Exchange */}
          {currentStep === 0 && !editingExchangeId && (
            <div className="space-y-6">
              {/* WebCrypto Check */}
              <div className="space-y-2">
                <div
                  className="flex items-center gap-2 text-xs font-semibold uppercase tracking-wide"
                  style={{ color: 'var(--text-tertiary)' }}
                >
                  <Shield className="w-4 h-4" />
                  {t('environmentSteps.checkTitle', language)}
                </div>
                <WebCryptoEnvironmentCheck
                  language={language}
                  variant="card"
                  onStatusChange={setWebCryptoStatus}
                />
              </div>

              {/* Exchange Grid */}
              <div className="space-y-4">
                <div
                  className="text-sm font-semibold"
                  style={{ color: 'var(--text-primary)' }}
                >
                  {t('exchangeConfig.chooseExchange', language)}
                </div>

                {/* CEX */}
                <div className="space-y-3">
                  <div
                    className="text-xs font-medium uppercase tracking-wide"
                    style={{ color: 'var(--color-nofx-gold)' }}
                  >
                    {t('exchangeConfig.centralizedExchanges', language)}
                  </div>
                  <div className="grid grid-cols-3 sm:grid-cols-5 gap-3">
                    {cexExchanges.map((template) => (
                      <ExchangeCard
                        key={template.exchange_type}
                        template={template}
                        selected={
                          selectedExchangeType === template.exchange_type
                        }
                        onClick={() =>
                          handleSelectExchange(template.exchange_type)
                        }
                        disabled={
                          webCryptoStatus !== 'secure' &&
                          webCryptoStatus !== 'disabled'
                        }
                      />
                    ))}
                  </div>
                </div>

                {/* DEX */}
                <div className="space-y-3">
                  <div
                    className="text-xs font-medium uppercase tracking-wide"
                    style={{ color: 'var(--color-nofx-gold)' }}
                  >
                    {t('exchangeConfig.decentralizedExchanges', language)}
                  </div>
                  <div className="grid grid-cols-3 sm:grid-cols-5 gap-3">
                    {dexExchanges.map((template) => (
                      <ExchangeCard
                        key={template.exchange_type}
                        template={template}
                        selected={
                          selectedExchangeType === template.exchange_type
                        }
                        onClick={() =>
                          handleSelectExchange(template.exchange_type)
                        }
                        disabled={
                          webCryptoStatus !== 'secure' &&
                          webCryptoStatus !== 'disabled'
                        }
                      />
                    ))}
                  </div>
                </div>
              </div>
            </div>
          )}

          {/* Step 1: Configure */}
          {(currentStep === 1 || editingExchangeId) && selectedTemplate && (
            <form onSubmit={handleSubmit} className="space-y-5">
              {/* Selected Exchange Header */}
              <div
                className="p-4 rounded-xl flex items-center gap-4"
                style={{
                  background: 'var(--background)',
                  border: '1px solid var(--panel-border)',
                }}
              >
                {getExchangeIcon(selectedTemplate.exchange_type, {
                  width: 48,
                  height: 48,
                })}
                <div className="flex-1">
                  <div
                    className="font-semibold text-lg"
                    style={{ color: 'var(--text-primary)' }}
                  >
                    {getShortName(selectedTemplate.name)}
                  </div>
                  <div className="text-xs" style={{ color: 'var(--text-tertiary)' }}>
                    {selectedTemplate.type.toUpperCase()} •{' '}
                    {selectedTemplate.exchange_type}
                  </div>
                </div>
                <a
                  href={
                    exchangeRegistrationLinks[currentExchangeType || '']?.url ||
                    '#'
                  }
                  target="_blank"
                  rel="noopener noreferrer"
                  className="flex items-center gap-2 px-4 py-2 rounded-lg transition-all hover:scale-105"
                  style={{
                    background: 'rgba(41,91,232, 0.1)',
                    border: '1px solid rgba(41,91,232, 0.3)',
                  }}
                >
                  <UserPlus className="w-4 h-4" style={{ color: 'var(--color-nofx-gold)' }} />
                  <span
                    className="text-sm font-medium"
                    style={{ color: 'var(--color-nofx-gold)' }}
                  >
                    {t('exchangeConfig.register', language)}
                  </span>
                </a>
              </div>

              {/* Account Name */}
              <div className="space-y-2">
                <label
                  className="flex items-center gap-2 text-sm font-semibold"
                  style={{ color: 'var(--text-primary)' }}
                >
                  <Key className="w-4 h-4" style={{ color: 'var(--color-nofx-gold)' }} />
                  {t('exchangeConfig.accountName', language)} *
                </label>
                <input
                  type="text"
                  value={accountName}
                  onChange={(e) => setAccountName(e.target.value)}
                  placeholder={t(
                    'exchangeConfig.accountNamePlaceholder',
                    language
                  )}
                  className="w-full px-4 py-3 rounded-xl text-base"
                  style={{
                    background: 'var(--background)',
                    border: '1px solid var(--panel-border)',
                    color: 'var(--text-primary)',
                  }}
                  required
                />
              </div>

              {/* CEX Fields */}
              {(currentExchangeType === 'binance' ||
                currentExchangeType === 'okx') && (
                <>
                  {currentExchangeType === 'binance' && (
                    <div
                      className="p-4 rounded-xl cursor-pointer transition-colors"
                      style={{
                        background: 'rgba(41,91,232, 0.08)',
                        border: '1px solid rgba(41,91,232, 0.2)',
                      }}
                      onClick={() => setShowBinanceGuide(!showBinanceGuide)}
                    >
                      <div className="flex items-center justify-between">
                        <div className="flex items-center gap-2">
                          <span style={{ color: 'var(--color-nofx-gold)' }}>ℹ️</span>
                          <span
                            className="text-sm font-medium"
                            style={{ color: 'var(--text-primary)' }}
                          >
                            {t('exchangeConfig.useBinanceFuturesApi', language)}
                          </span>
                        </div>
                        <span style={{ color: 'var(--text-tertiary)' }}>
                          {showBinanceGuide ? '▲' : '▼'}
                        </span>
                      </div>
                      {showBinanceGuide && (
                        <div
                          className="mt-3 pt-3 text-sm"
                          style={{
                            borderTop: '1px solid rgba(41,91,232, 0.2)',
                            color: 'var(--text-primary)',
                          }}
                        >
                          <a
                            href="https://www.binance.com/en/support/faq/how-to-create-api-keys-on-binance-360002502072"
                            target="_blank"
                            rel="noopener noreferrer"
                            className="inline-flex items-center gap-1 hover:underline"
                            style={{ color: 'var(--color-nofx-gold)' }}
                            onClick={(e) => e.stopPropagation()}
                          >
                            {t('exchangeConfig.viewTutorial', language)}{' '}
                            <ExternalLink className="w-3 h-3" />
                          </a>
                        </div>
                      )}
                    </div>
                  )}

                  {editingExchangeId && selectedExchange && (
                    <div
                      className="p-3 rounded-xl text-xs"
                      style={{
                        background: 'rgba(46, 139, 87, 0.08)',
                        border: '1px solid rgba(46, 139, 87, 0.2)',
                        color: '#2E8B57',
                      }}
                    >
                      Saved credential status: API Key{' '}
                      {selectedExchange.has_api_key
                        ? 'configured'
                        : 'not configured'}
                      {' · '}
                      Secret{' '}
                      {selectedExchange.has_secret_key
                        ? 'configured'
                        : 'not configured'}
                      {currentExchangeType === 'okx'
                        ? ` · Passphrase ${selectedExchange.has_passphrase ? 'configured' : 'not configured'}`
                        : ''}
                    </div>
                  )}

                  <div className="space-y-2">
                    <label
                      className="flex items-center gap-2 text-sm font-semibold"
                      style={{ color: 'var(--text-primary)' }}
                    >
                      <Key className="w-4 h-4" style={{ color: 'var(--color-nofx-gold)' }} />
                      {t('apiKey', language)}
                    </label>
                    <input
                      type="password"
                      value={apiKey}
                      onChange={(e) => setApiKey(e.target.value)}
                      placeholder={
                        editingExchangeId && selectedExchange?.has_api_key
                          ? 'Saved. Re-enter to replace.'
                          : t('enterAPIKey', language)
                      }
                      className="w-full px-4 py-3 rounded-xl"
                      style={{
                        background: 'var(--background)',
                        border: '1px solid var(--panel-border)',
                        color: 'var(--text-primary)',
                      }}
                      required={!editingExchangeId}
                    />
                  </div>

                  <div className="space-y-2">
                    <label
                      className="flex items-center gap-2 text-sm font-semibold"
                      style={{ color: 'var(--text-primary)' }}
                    >
                      <Shield
                        className="w-4 h-4"
                        style={{ color: 'var(--color-nofx-gold)' }}
                      />
                      {t('secretKey', language)}
                    </label>
                    <input
                      type="password"
                      value={secretKey}
                      onChange={(e) => setSecretKey(e.target.value)}
                      placeholder={
                        editingExchangeId && selectedExchange?.has_secret_key
                          ? 'Saved. Re-enter to replace.'
                          : t('enterSecretKey', language)
                      }
                      className="w-full px-4 py-3 rounded-xl"
                      style={{
                        background: 'var(--background)',
                        border: '1px solid var(--panel-border)',
                        color: 'var(--text-primary)',
                      }}
                      required={!editingExchangeId}
                    />
                  </div>

                  {currentExchangeType === 'okx' && (
                    <div className="space-y-2">
                      <label
                        className="flex items-center gap-2 text-sm font-semibold"
                        style={{ color: 'var(--text-primary)' }}
                      >
                        <Key className="w-4 h-4" style={{ color: 'var(--color-nofx-gold)' }} />
                        {t('passphrase', language)}
                      </label>
                      <input
                        type="password"
                        value={passphrase}
                        onChange={(e) => setPassphrase(e.target.value)}
                        placeholder={
                          editingExchangeId && selectedExchange?.has_passphrase
                            ? 'Saved. Re-enter to replace.'
                            : t('enterPassphrase', language)
                        }
                        className="w-full px-4 py-3 rounded-xl"
                        style={{
                          background: 'var(--background)',
                          border: '1px solid var(--panel-border)',
                          color: 'var(--text-primary)',
                        }}
                        required={!editingExchangeId}
                      />
                    </div>
                  )}

                  {/* Testnet / demo trading. Now honored by every venue:
                      Binance routes to the USD-M futures testnet, OKX uses
                      demo trading (x-simulated-trading), Hyperliquid uses
                      its testnet. Never enable this on a live account you
                      expect to trade real funds with. */}
                  {(currentExchangeType === 'binance' ||
                    currentExchangeType === 'okx') && (
                    <label
                      className="flex cursor-pointer items-start gap-3 p-4 rounded-xl"
                      style={{
                        background: 'var(--background-secondary, rgba(127,127,127,0.06))',
                        border: '1px solid var(--panel-border)',
                      }}
                    >
                      <input
                        type="checkbox"
                        checked={testnet}
                        onChange={(e) => setTestnet(e.target.checked)}
                        className="mt-0.5"
                      />
                      <span>
                        <span
                          className="block text-sm font-semibold"
                          style={{ color: 'var(--text-primary)' }}
                        >
                          {currentExchangeType === 'binance'
                            ? language === 'zh'
                              ? '币安测试网（USD-M 合约测试网）'
                              : 'Binance testnet (USD-M futures testnet)'
                            : language === 'zh'
                              ? 'OKX 模拟交易（Demo Trading）'
                              : 'OKX demo trading'}
                        </span>
                        <span
                          className="mt-1 block text-xs"
                          style={{ color: 'var(--text-tertiary)' }}
                        >
                          {t('testnetDescription', language)}
                          {language === 'zh'
                            ? ' 需要使用对应测试环境签发的 API 密钥；开启后该账户的行情与下单都走测试环境，不会动用真实资金。'
                            : ' Requires API keys issued by that test environment; quotes and orders for this account then run against the test environment, never real funds.'}
                        </span>
                      </span>
                    </label>
                  )}

                  {currentExchangeType === 'binance' && (
                    <div
                      className="p-4 rounded-xl"
                      style={{
                        background: 'rgba(41,91,232, 0.1)',
                        border: '1px solid rgba(41,91,232, 0.2)',
                      }}
                    >
                      <div
                        className="text-sm font-semibold mb-2"
                        style={{ color: 'var(--color-nofx-gold)' }}
                      >
                        {t('whitelistIP', language)}
                      </div>
                      <div
                        className="text-xs mb-3"
                        style={{ color: 'var(--text-tertiary)' }}
                      >
                        {t('whitelistIPDesc', language)}
                      </div>
                      {loadingIP ? (
                        <div className="text-xs" style={{ color: 'var(--text-tertiary)' }}>
                          {t('loadingServerIP', language)}
                        </div>
                      ) : serverIP?.public_ip ? (
                        <div
                          className="flex items-center gap-2 p-3 rounded-lg"
                          style={{ background: 'var(--background)' }}
                        >
                          <code
                            className="flex-1 text-sm font-mono"
                            style={{ color: 'var(--color-nofx-gold)' }}
                          >
                            {serverIP.public_ip}
                          </code>
                          <button
                            type="button"
                            onClick={() => handleCopyIP(serverIP.public_ip)}
                            className="flex items-center gap-1 px-3 py-1.5 rounded-lg text-xs font-semibold transition-all hover:scale-105"
                            style={{
                              background: 'rgba(41,91,232, 0.2)',
                              color: 'var(--color-nofx-gold)',
                            }}
                          >
                            <Copy className="w-3 h-3" />
                            {copiedIP
                              ? t('ipCopied', language)
                              : t('copyIP', language)}
                          </button>
                        </div>
                      ) : null}
                    </div>
                  )}
                </>
              )}

              {/* Hyperliquid Wallet Authorization */}
              {currentExchangeType === 'hyperliquid' && (
                <div className="space-y-4">
                  <div
                    className="p-4 rounded-xl"
                    style={{
                      background: 'rgba(41,91,232, 0.1)',
                      border: '1px solid rgba(41,91,232, 0.3)',
                    }}
                  >
                    <div className="flex items-start gap-2">
                      <span style={{ fontSize: '16px' }}>🔐</span>
                      <div>
                        <div
                          className="text-sm font-semibold mb-1"
                          style={{ color: 'var(--color-nofx-gold)' }}
                        >
                          {language === 'zh'
                            ? 'Hyperliquid 需要钱包授权'
                            : 'Hyperliquid requires wallet authorization'}
                        </div>
                        <div
                          className="text-xs leading-5"
                          style={{ color: 'var(--text-tertiary)' }}
                        >
                          {language === 'zh'
                            ? '手动输入私钥/API 密钥已禁用。使用 MetaMask、Rabby、OKX、Coinbase Wallet 或其他 EVM 钱包连接并授权 agent。'
                            : 'Manual private-key/API-key entry is disabled. Use MetaMask, Rabby, OKX, Coinbase Wallet or another EVM wallet to connect and authorize the agent.'}
                        </div>
                      </div>
                    </div>
                  </div>
                  <div className="flex justify-start">
                    <HyperliquidWalletConnect
                      language={language}
                      isLoggedIn={Boolean(user)}
                      variant="inline"
                    />
                  </div>
                  {selectedExchange?.hyperliquidWalletAddr && (
                    <HyperliquidFundsPanel
                      language={language}
                      walletAddress={selectedExchange.hyperliquidWalletAddr}
                      unifiedAccount={
                        selectedExchange.hyperliquidUnifiedAccount ?? true
                      }
                    />
                  )}
                </div>
              )}

              {/* Buttons */}
              <div className="flex gap-3 pt-4">
                <button
                  type="button"
                  onClick={handleBack}
                  className="flex-1 px-4 py-3 rounded-xl text-sm font-semibold transition-all hover:bg-black/5"
                  style={{ background: 'var(--color-nofx-bg-deeper)', color: 'var(--text-tertiary)' }}
                >
                  {currentExchangeType === 'hyperliquid'
                    ? t('closeGuide', language)
                    : editingExchangeId
                      ? t('cancel', language)
                      : t('exchangeConfig.back', language)}
                </button>
                {currentExchangeType !== 'hyperliquid' && (
                  <button
                    type="submit"
                    disabled={isSaving || !accountName.trim()}
                    className="flex-1 flex items-center justify-center gap-2 px-4 py-3 rounded-xl text-sm font-bold transition-all hover:scale-[1.02] disabled:opacity-50 disabled:cursor-not-allowed"
                    style={{ background: 'var(--color-nofx-gold)', color: '#fff' }}
                  >
                    {isSaving ? (
                      t('saving', language)
                    ) : (
                      <>
                        {t('saveConfig', language)}{' '}
                        <ArrowRight className="w-4 h-4" />
                      </>
                    )}
                  </button>
                )}
              </div>
            </form>
          )}
        </div>
      </div>

      {/* Binance Guide Modal */}
      {showGuide && (
        <div
          className="fixed inset-0 bg-black/75 flex items-center justify-center z-50 p-4"
          onClick={() => setShowGuide(false)}
        >
          <div
            className="rounded-2xl p-6 w-full max-w-4xl"
            style={{ background: 'var(--panel-bg)' }}
            onClick={(e) => e.stopPropagation()}
          >
            <div className="flex items-center justify-between mb-4">
              <h3
                className="text-xl font-bold flex items-center gap-2"
                style={{ color: 'var(--text-primary)' }}
              >
                <BookOpen className="w-6 h-6" style={{ color: 'var(--color-nofx-gold)' }} />
                {t('binanceSetupGuide', language)}
              </h3>
              <button
                onClick={() => setShowGuide(false)}
                className="px-4 py-2 rounded-lg text-sm font-semibold"
                style={{ background: 'var(--color-nofx-bg-deeper)', color: 'var(--text-tertiary)' }}
              >
                {t('closeGuide', language)}
              </button>
            </div>
            <div className="overflow-y-auto max-h-[80vh]">
              <img
                src="/images/guide.png"
                alt={t('binanceSetupGuide', language)}
                className="w-full h-auto rounded-lg"
              />
            </div>
          </div>
        </div>
      )}

      {/* Secure Input Modal */}
      <TwoStageKeyModal
        isOpen={secureInputTarget !== null}
        language={language}
        contextLabel={secureInputContextLabel}
        expectedLength={64}
        onCancel={() => setSecureInputTarget(null)}
        onComplete={handleSecureInputComplete}
      />
    </div>
  )
}
