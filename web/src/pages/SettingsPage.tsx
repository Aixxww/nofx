import { useState, useEffect } from 'react'
import { useSearchParams } from 'react-router-dom'
import { toast } from 'sonner'
import {
  User,
  Cpu,
  Building2,
  Eye,
  EyeOff,
  ChevronRight,
  Plus,
  Pencil,
  ShieldCheck,
  Send,
} from 'lucide-react'
import { useAuth } from '../contexts/AuthContext'
import { useLanguage } from '../contexts/LanguageContext'
import { t } from '../i18n/translations'
import { api } from '../lib/api'
import { ExchangeConfigModal } from '../components/trader/ExchangeConfigModal'
import { ModelConfigModal } from '../components/trader/ModelConfigModal'
import { SecuritySettings } from '../components/settings/SecuritySettings'
import { TelegramSettings } from '../components/settings/TelegramSettings'
import type { Exchange, AIModel, ExchangeAccountState } from '../types'

type Tab = 'account' | 'models' | 'exchanges' | 'security' | 'notifications'

function configBadge(label: string, active: boolean) {
  return (
    <span
      className={`text-[11px] px-2 py-0.5 rounded-full ${
        active
          ? 'bg-nofx-success/10 text-nofx-success'
          : 'bg-nofx-bg-deeper text-nofx-text-muted'
      }`}
    >
      {label}
    </span>
  )
}

export function SettingsPage() {
  const { user, logout } = useAuth()
  const { language } = useLanguage()
  const ts = (key: string, params?: Record<string, string | number>) =>
    t('p14.settings.' + key, language, params)
  const [searchParams] = useSearchParams()
  const [activeTab, setActiveTab] = useState<Tab>(() => {
    const tab = searchParams.get('tab')
    return tab === 'models' ||
      tab === 'exchanges' ||
      tab === 'security' ||
      tab === 'notifications'
      ? tab
      : 'account'
  })

  // Account state
  const [newPassword, setNewPassword] = useState('')
  const [showPassword, setShowPassword] = useState(false)
  const [changingPassword, setChangingPassword] = useState(false)

  // AI Models state
  const [configuredModels, setConfiguredModels] = useState<AIModel[]>([])
  const [supportedModels, setSupportedModels] = useState<AIModel[]>([])
  const [showModelModal, setShowModelModal] = useState(false)
  const [editingModel, setEditingModel] = useState<string | null>(null)

  // Exchanges state
  const [exchanges, setExchanges] = useState<Exchange[]>([])
  const [exchangeStates, setExchangeStates] = useState<
    Record<string, ExchangeAccountState>
  >({})
  const [exchangeStatesLoading, setExchangeStatesLoading] = useState(false)
  const [showExchangeModal, setShowExchangeModal] = useState(false)
  const [editingExchange, setEditingExchange] = useState<string | null>(null)

  const refreshModelConfigs = async () => {
    const [configs, supported] = await Promise.all([
      api.getModelConfigs(),
      api.getSupportedModels(),
    ])
    setConfiguredModels(configs)
    setSupportedModels(supported)
  }

  const refreshExchangeConfigs = async () => {
    const [refreshed, accountStateResponse] = await Promise.all([
      api.getExchangeConfigs(),
      api.getExchangeAccountState().catch(() => ({ states: {} })),
    ])
    setExchanges(refreshed)
    setExchangeStates(accountStateResponse.states || {})
  }

  const refreshExchangeStates = async () => {
    setExchangeStatesLoading(true)
    try {
      const response = await api.getExchangeAccountState()
      setExchangeStates(response.states || {})
    } catch {
      toast.error(ts('toastBalancesFailed'))
    } finally {
      setExchangeStatesLoading(false)
    }
  }

  // Fetch data when tabs are visited
  useEffect(() => {
    if (activeTab === 'models') {
      refreshModelConfigs().catch(() => toast.error(ts('toastModelsFailed')))
    }
    if (activeTab === 'exchanges') {
      refreshExchangeConfigs().catch(() =>
        toast.error(ts('toastExchangesFailed'))
      )
    }
  }, [activeTab])

  const handleChangePassword = async (e: React.FormEvent) => {
    e.preventDefault()
    if (newPassword.length < 8) {
      toast.error(ts('toastPwShort'))
      return
    }
    setChangingPassword(true)
    try {
      const res = await fetch('/api/user/password', {
        method: 'PUT',
        headers: {
          'Content-Type': 'application/json',
          Authorization: `Bearer ${localStorage.getItem('auth_token') || ''}`,
        },
        body: JSON.stringify({ new_password: newPassword }),
      })
      if (!res.ok) {
        const data = await res.json().catch(() => ({}))
        throw new Error(data.error || ts('toastPwFailed'))
      }
      toast.success(ts('toastPwUpdated'))
      setNewPassword('')
      await logout()
    } catch (err) {
      toast.error(err instanceof Error ? err.message : ts('toastPwFailed'))
    } finally {
      setChangingPassword(false)
    }
  }

  const handleSaveModel = async (
    modelId: string,
    apiKey: string,
    customApiUrl?: string,
    customModelName?: string,
    connectionName?: string
  ) => {
    try {
      // Configured rows carry ids like "<user>_<provider>" while the
      // supported-model templates use the bare provider as id — match on
      // either so editing an already-configured provider updates its row
      // instead of appending a duplicate.
      const existingModel = configuredModels.find(
        (m) => m.id === modelId
      )
      const modelTemplate = supportedModels.find((m) => m.id === modelId || m.provider === modelId.split('_')[0])
      const modelToUpdate = existingModel || modelTemplate
      if (!modelToUpdate) {
        toast.error(ts('toastModelNotFound'))
        return
      }

      let updatedModels: AIModel[]
      if (existingModel) {
        updatedModels = configuredModels.map((m) =>
          m.id === existingModel.id
            ? {
                ...m,
                name: connectionName || m.name,
                apiKey,
                customApiUrl: customApiUrl || '',
                customModelName: customModelName || '',
                enabled: true,
              }
            : m
        )
      } else {
        updatedModels = [
          ...configuredModels,
          {
            ...modelToUpdate,
            id: modelId,
            name: connectionName || modelToUpdate.name,
            apiKey,
            customApiUrl: customApiUrl || '',
            customModelName: customModelName || '',
            enabled: true,
          },
        ]
      }

      const request = {
        models: Object.fromEntries(
          updatedModels.map((m) => [
            m.id,
            {
              provider: m.provider,
              name: m.name,
              enabled: m.enabled,
              api_key: m.apiKey || '',
              custom_api_url: m.customApiUrl || '',
              custom_model_name: m.customModelName || '',
            },
          ])
        ),
      }
      await api.updateModelConfigs(request)
      toast.success(ts('toastModelSaved'))
      await refreshModelConfigs()
      setShowModelModal(false)
      setEditingModel(null)
    } catch {
      toast.error(ts('toastModelSaveFailed'))
    }
  }

  const handleDeleteModel = async (modelId: string) => {
    try {
      const updatedModels = configuredModels.map((m) =>
        m.id === modelId || m.provider === modelId
          ? {
              ...m,
              apiKey: '',
              customApiUrl: '',
              customModelName: '',
              enabled: false,
            }
          : m
      )
      const request = {
        models: Object.fromEntries(
          updatedModels.map((m) => [
            m.id,
            {
              provider: m.provider,
              name: m.name,
              enabled: m.enabled,
              api_key: m.apiKey || '',
              custom_api_url: m.customApiUrl || '',
              custom_model_name: m.customModelName || '',
              // An empty api_key alone means "keep the stored key"
              // server-side; removal must explicitly clear it.
              clear_api_key:
                m.id === modelId || m.provider === modelId
                  ? true
                  : undefined,
            },
          ])
        ),
      }
      await api.updateModelConfigs(request)
      await refreshModelConfigs()
      setShowModelModal(false)
      setEditingModel(null)
      toast.success(ts('toastModelRemoved'))
    } catch {
      toast.error(ts('toastModelRemoveFailed'))
    }
  }

  const handleSaveExchange = async (
    exchangeId: string | null,
    exchangeType: string,
    accountName: string,
    apiKey: string,
    secretKey?: string,
    passphrase?: string,
    testnet?: boolean,
    hyperliquidWalletAddr?: string
  ) => {
    try {
      if (exchangeType === 'hyperliquid') {
        toast.error(ts('toastHlWallet'))
        return
      }
      if (exchangeId) {
        const request = {
          exchanges: {
            [exchangeId]: {
              enabled: true,
              account_name: accountName || '',
              api_key: apiKey || '',
              secret_key: secretKey || '',
              passphrase: passphrase || '',
              testnet: testnet || false,
              hyperliquid_wallet_addr: hyperliquidWalletAddr || '',
              hyperliquid_unified_account: exchangeType === 'hyperliquid',
            },
          },
        }
        await api.updateExchangeConfigsEncrypted(request)
        toast.success(ts('toastExchangeUpdated'))
      } else {
        const createRequest = {
          exchange_type: exchangeType,
          account_name: accountName,
          enabled: true,
          api_key: apiKey || '',
          secret_key: secretKey || '',
          passphrase: passphrase || '',
          testnet: testnet || false,
          hyperliquid_wallet_addr: hyperliquidWalletAddr || '',
          hyperliquid_unified_account: exchangeType === 'hyperliquid',
        }
        await api.createExchangeEncrypted(createRequest)
        toast.success(ts('toastExchangeCreated'))
      }
      await refreshExchangeConfigs()
      setShowExchangeModal(false)
      setEditingExchange(null)
    } catch {
      toast.error(ts('toastExchangeSaveFailed'))
    }
  }

  const handleDeleteExchange = async (exchangeId: string) => {
    try {
      await api.deleteExchange(exchangeId)
      toast.success(ts('toastExchangeDeleted'))
      await refreshExchangeConfigs()
      setShowExchangeModal(false)
      setEditingExchange(null)
    } catch {
      toast.error(ts('toastExchangeDeleteFailed'))
    }
  }

  const tabs: { key: Tab; label: string; icon: React.ReactNode }[] = [
    { key: 'account', label: ts('tabAccount'), icon: <User size={16} /> },
    { key: 'models', label: ts('tabModels'), icon: <Cpu size={16} /> },
    { key: 'exchanges', label: ts('tabExchanges'), icon: <Building2 size={16} /> },
    {
      key: 'security',
      label: t('p24b.settings.tabSecurity', language),
      icon: <ShieldCheck size={16} />,
    },
    {
      key: 'notifications',
      label: t('p24b.settings.tabNotifications', language),
      icon: <Send size={16} />,
    },
  ]

  return (
    <div
      className="nofx-settings min-h-screen pt-20 pb-12 px-4"
      style={{ background: 'var(--background)' }}
    >
      <div className="max-w-2xl mx-auto">
        <h1 className="text-xl font-bold text-nofx-text mb-6">
          {t('settings', language)}
        </h1>

        {/* Tabs */}
        <div className="flex gap-1 mb-6 bg-nofx-bg-lighter border border-[rgba(25,36,52,0.14)] rounded-xl p-1">
          {tabs.map((tab) => (
            <button
              key={tab.key}
              onClick={() => setActiveTab(tab.key)}
              className={`flex-1 flex items-center justify-center gap-2 px-3 py-2.5 rounded-lg text-sm font-medium transition-all
                ${
                  activeTab === tab.key
                    ? 'bg-nofx-gold text-nofx-bg'
                    : 'text-nofx-text-muted hover:text-nofx-text'
                }`}
            >
              {tab.icon}
              <span className="hidden sm:inline">{tab.label}</span>
            </button>
          ))}
        </div>

        {/* Tab Content */}
        <div className="bg-nofx-bg-lighter backdrop-blur-xl border border-[rgba(25,36,52,0.14)] rounded-2xl p-6">
          {/* Account Tab */}
          {activeTab === 'account' && (
            <div className="space-y-6">
              <div>
                <p className="text-xs text-nofx-text-muted mb-1">{ts('email')}</p>
                <p className="text-sm text-nofx-text font-medium">
                  {user?.email}
                </p>
              </div>

              <div className="border-t border-[rgba(25,36,52,0.14)] pt-6">
                <h3 className="text-sm font-semibold text-nofx-text mb-4">
                  {ts('changePassword')}
                </h3>
                <form onSubmit={handleChangePassword} className="space-y-4">
                  <div>
                    <label className="block text-xs font-medium text-nofx-text-muted mb-2">
                      {ts('newPassword')}
                    </label>
                    <div className="relative">
                      <input
                        type={showPassword ? 'text' : 'password'}
                        value={newPassword}
                        onChange={(e) => setNewPassword(e.target.value)}
                        className="w-full bg-nofx-bg-deeper border border-[rgba(25,36,52,0.14)] rounded-xl px-4 py-3 pr-11 text-sm text-nofx-text placeholder-nofx-text-muted focus:outline-hidden focus:border-nofx-gold/60 focus:ring-1 focus:ring-nofx-gold/30 transition-all"
                        placeholder={ts('pwPlaceholder')}
                        required
                      />
                      <button
                        type="button"
                        onClick={() => setShowPassword(!showPassword)}
                        className="absolute right-3.5 top-1/2 -translate-y-1/2 text-nofx-text-muted hover:text-nofx-text transition-colors"
                      >
                        {showPassword ? (
                          <EyeOff size={16} />
                        ) : (
                          <Eye size={16} />
                        )}
                      </button>
                    </div>
                  </div>
                  <button
                    type="submit"
                    disabled={changingPassword || newPassword.length < 8}
                    className="w-full bg-nofx-gold hover:bg-nofx-gold-highlight active:scale-[0.98] text-nofx-bg font-semibold py-3 rounded-xl text-sm transition-all disabled:opacity-50 disabled:cursor-not-allowed"
                  >
                    {changingPassword ? ts('updating') : ts('updatePassword')}
                  </button>
                </form>
              </div>
            </div>
          )}

          {/* AI Models Tab */}
          {activeTab === 'models' && (
            <div className="space-y-4">
              <div className="flex items-center justify-between">
                <p className="text-sm text-nofx-text-muted">
                  {ts('modelsCount', {
                    count: configuredModels.length,
                    s: configuredModels.length !== 1 ? 's' : '',
                  })}
                </p>
                <button
                  onClick={() => {
                    setEditingModel(null)
                    setShowModelModal(true)
                  }}
                  className="flex items-center gap-1.5 text-xs font-medium bg-nofx-gold/10 hover:bg-nofx-gold/20 text-nofx-gold px-3 py-1.5 rounded-lg transition-colors"
                >
                  <Plus size={14} />
                  {ts('addModel')}
                </button>
              </div>

              {configuredModels.length === 0 ? (
                <div className="text-center py-8 text-nofx-text-muted text-sm">
                  {ts('noModels')}
                </div>
              ) : (
                <div className="space-y-2">
                  {configuredModels.map((model) => (
                    <button
                      key={model.id}
                      onClick={() => {
                        setEditingModel(model.id)
                        setShowModelModal(true)
                      }}
                      className="w-full flex items-center justify-between px-4 py-3 rounded-xl bg-nofx-bg-deeper hover:bg-nofx-bg-deeper border border-[rgba(25,36,52,0.14)] transition-colors group"
                    >
                      <div className="flex items-center gap-3">
                        <div className="w-8 h-8 rounded-lg bg-nofx-bg-deeper flex items-center justify-center">
                          <Cpu size={14} className="text-nofx-text" />
                        </div>
                        <div className="text-left">
                          <p className="text-sm font-medium text-nofx-text">
                            {model.name}
                          </p>
                          <div className="flex flex-wrap items-center gap-1.5 mt-1">
                            <p className="text-xs text-nofx-text-muted">
                              {model.provider}
                            </p>
                            {configBadge(ts('badgeApiKey'), !!model.has_api_key)}
                            {model.customModelName
                              ? configBadge(ts('badgeCustomModel'), true)
                              : null}
                            {model.customApiUrl
                              ? configBadge(ts('badgeBaseUrl'), true)
                              : null}
                          </div>
                        </div>
                      </div>
                      <div className="flex items-center gap-2">
                        <span
                          className={`text-xs px-2 py-0.5 rounded-full ${model.enabled ? 'bg-nofx-success/10 text-nofx-success' : 'bg-nofx-bg-deeper text-nofx-text-muted'}`}
                        >
                          {model.enabled ? ts('activeWord') : ts('inactiveWord')}
                        </span>
                        <Pencil
                          size={14}
                          className="text-nofx-text-muted group-hover:text-nofx-text-muted transition-colors"
                        />
                      </div>
                    </button>
                  ))}
                </div>
              )}
            </div>
          )}

          {/* Exchanges Tab */}
          {activeTab === 'exchanges' && (
            <div className="space-y-4">
              <div className="flex items-center justify-between">
                <p className="text-sm text-nofx-text-muted">
                  {ts('accountsCount', {
                    count: exchanges.length,
                    s: exchanges.length !== 1 ? 's' : '',
                  })}
                </p>
                <div className="flex items-center gap-2">
                  <button
                    onClick={refreshExchangeStates}
                    disabled={exchangeStatesLoading}
                    className="text-xs font-medium bg-nofx-bg-deeper hover:bg-nofx-bg-deeper disabled:opacity-60 text-nofx-text px-3 py-1.5 rounded-lg transition-colors"
                  >
                    {exchangeStatesLoading ? ts('refreshing') : ts('refreshBalances')}
                  </button>
                  <button
                    onClick={() => {
                      setEditingExchange(null)
                      setShowExchangeModal(true)
                    }}
                    className="flex items-center gap-1.5 text-xs font-medium bg-nofx-gold/10 hover:bg-nofx-gold/20 text-nofx-gold px-3 py-1.5 rounded-lg transition-colors"
                  >
                    <Plus size={14} />
                    {ts('addExchange')}
                  </button>
                </div>
              </div>

              {exchanges.length === 0 ? (
                <div className="text-center py-8 text-nofx-text-muted text-sm">
                  {ts('noExchanges')}
                </div>
              ) : (
                <div className="space-y-2">
                  {exchanges.map((exchange) => {
                    const accountState = exchangeStates[exchange.id]
                    return (
                      <button
                        key={exchange.id}
                        onClick={() => {
                          setEditingExchange(exchange.id)
                          setShowExchangeModal(true)
                        }}
                        className="w-full flex items-center justify-between px-4 py-3 rounded-xl bg-nofx-bg-deeper hover:bg-nofx-bg-deeper border border-[rgba(25,36,52,0.14)] transition-colors group"
                      >
                        <div className="flex items-center gap-3">
                          <div className="w-8 h-8 rounded-lg bg-nofx-bg-deeper flex items-center justify-center">
                            <Building2 size={14} className="text-nofx-text" />
                          </div>
                          <div className="text-left">
                            <p className="text-sm font-medium text-nofx-text">
                              {exchange.account_name || exchange.name}
                            </p>
                            <div className="flex flex-wrap items-center gap-1.5 mt-1">
                              <p className="text-xs text-nofx-text-muted capitalize">
                                {exchange.exchange_type || exchange.type}
                              </p>
                              {configBadge(ts('badgeApiKey'), !!exchange.has_api_key)}
                              {configBadge(ts('badgeSecret'), !!exchange.has_secret_key)}
                              {exchange.has_passphrase
                                ? configBadge(ts('badgePassphrase'), true)
                                : null}
                              {exchange.hyperliquidWalletAddr
                                ? configBadge(ts('badgeWallet'), true)
                                : null}
                            </div>
                            {accountState && (
                              <div className="flex flex-wrap items-center gap-2 mt-2 text-xs">
                                {accountState.status === 'ok' ? (
                                  <>
                                    <span className="rounded-full bg-nofx-success/10 px-2 py-0.5 font-mono text-nofx-success">
                                      {ts('balanceWord')}{' '}
                                      {accountState.display_balance ||
                                        `${accountState.total_equity?.toFixed(2) ?? '--'} ${accountState.asset || ''}`}
                                    </span>
                                    {typeof accountState.available_balance ===
                                      'number' && (
                                      <span className="text-nofx-text-muted">
                                        {ts('availableWord')}{' '}
                                        {accountState.available_balance.toFixed(
                                          2
                                        )}{' '}
                                        {accountState.asset || ''}
                                      </span>
                                    )}
                                  </>
                                ) : (
                                  <span className="rounded-full bg-nofx-gold/10 px-2 py-0.5 text-nofx-gold">
                                    {ts('balanceUnavailable')}{' '}
                                    {accountState.error_message ||
                                      accountState.status}
                                  </span>
                                )}
                              </div>
                            )}
                          </div>
                        </div>
                        <ChevronRight
                          size={14}
                          className="text-nofx-text-muted group-hover:text-nofx-text-muted transition-colors"
                        />
                      </button>
                    )
                  })}
                </div>
              )}
            </div>
          )}

          {/* Security Tab (P24b: TOTP MFA) */}
          {activeTab === 'security' && <SecuritySettings />}

          {/* Notifications Tab (P24b: Telegram) */}
          {activeTab === 'notifications' && <TelegramSettings />}
        </div>
      </div>

      {/* AI Model Modal */}
      {showModelModal && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 backdrop-blur-xs px-4">
          <ModelConfigModal
            allModels={supportedModels}
            configuredModels={configuredModels}
            editingModelId={editingModel}
            onSave={handleSaveModel}
            onDelete={handleDeleteModel}
            onClose={() => {
              setShowModelModal(false)
              setEditingModel(null)
            }}
            language={language}
          />
        </div>
      )}

      {/* Exchange Modal */}
      {showExchangeModal && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 backdrop-blur-xs px-4">
          <ExchangeConfigModal
            allExchanges={exchanges}
            editingExchangeId={editingExchange}
            onSave={handleSaveExchange}
            onDelete={handleDeleteExchange}
            onClose={() => {
              setShowExchangeModal(false)
              setEditingExchange(null)
            }}
            language={language}
          />
        </div>
      )}
    </div>
  )
}
