import {
  Brain,
  Landmark,
  Eye,
  EyeOff,
  Copy,
  Check,
  Plus,
  ArrowUpRight,
} from 'lucide-react'
import type { AIModel, Exchange, ExchangeAccountState } from '../../types'
import { t, type Language } from '../../i18n/translations'
import { getModelIcon } from '../common/ModelIcons'
import { getExchangeIcon } from '../common/ExchangeIcons'
import { AI_PROVIDER_CONFIG, truncateAddress } from './model-constants'

interface UsageInfo {
  runningCount: number
  totalCount: number
}
interface ConfigStatusGridProps {
  configuredModels: AIModel[]
  configuredExchanges: Exchange[]
  exchangeAccountStates?: Record<string, ExchangeAccountState>
  isExchangeAccountStatesLoading?: boolean
  accountStateError?: string
  onCheckAccounts?: () => void
  visibleExchangeAddresses: Set<string>
  copiedId: string | null
  language: Language
  getModelUsageInfo: (id: string) => UsageInfo
  getExchangeUsageInfo: (id: string) => UsageInfo
  onModelClick: (id: string) => void
  onExchangeClick: (id: string) => void
  onToggleExchangeAddress: (id: string) => void
  onCopyAddress: (id: string, address: string) => void
  onAddModel?: () => void
  onAddExchange?: () => void
  loading?: boolean
}
const displayFunds = (value: string) => {
  const raw = value.replace(/,/g, '').trim()
  if (!/^\d+(?:\.\d+)?$/.test(raw) || !Number.isFinite(Number(raw)))
    return value
  const amount = Number(raw)
  return amount.toLocaleString('en-US', {
    minimumFractionDigits: 2,
    maximumFractionDigits: amount > 0 && amount < 0.01 ? 6 : 2,
  })
}
const accountStatus = (state: ExchangeAccountState | undefined, lang: Language) => {
  const L = (key: string) => t('p14.cfg.' + key, lang)
  if (!state) return L('gridVerifyNeeded')
  const labels: Record<string, string> = {
    ok: L('gridConnected'),
    disabled: L('gridDisabled'),
    missing_credentials: L('gridFinishSetup'),
    invalid_credentials: L('gridCheckCreds'),
    permission_denied: L('gridCheckPerms'),
  }
  return labels[state.status] || L('gridUnavailable')
}
const accountBalance = (state: ExchangeAccountState) => {
  const asset = state.asset || ''
  const balance = state.display_balance || String(state.total_equity ?? '')
  const numeric =
    asset && balance.endsWith(' ' + asset)
      ? balance.slice(0, -asset.length - 1)
      : balance
  return `${displayFunds(numeric)}${asset ? ' ' + asset : ''}`
}
const usage = (value: UsageInfo, lang: Language) =>
  value.runningCount > 0
    ? t('p14.cfg.gridUsageRunning', lang, {
        count: value.runningCount,
        s: value.runningCount === 1 ? '' : 's',
      })
    : value.totalCount > 0
      ? t('p14.cfg.gridUsageSaved', lang, {
          count: value.totalCount,
          s: value.totalCount === 1 ? '' : 's',
        })
      : t('p14.cfg.gridUsageNone', lang)

export function ConfigStatusGrid({
  configuredModels,
  configuredExchanges,
  exchangeAccountStates,
  isExchangeAccountStatesLoading,
  accountStateError,
  onCheckAccounts,
  visibleExchangeAddresses,
  copiedId,
  getModelUsageInfo,
  getExchangeUsageInfo,
  onModelClick,
  onExchangeClick,
  onToggleExchangeAddress,
  onCopyAddress,
  onAddModel,
  onAddExchange,
  loading,
  language,
}: ConfigStatusGridProps) {
  const tc = (key: string, params?: Record<string, string | number>) =>
    t('p14.cfg.' + key, language, params)
  return (
    <div className="config-connections">
      <section className="config-card" aria-labelledby="config-models-title">
        <header>
          <div className="config-section-icon">
            <Brain size={20} />
          </div>
          <div>
            <h2 id="config-models-title">{tc('gridAiTitle')}</h2>
            <p>{tc('gridAiSub')}</p>
          </div>
          <button
            className="config-add"
            onClick={onAddModel}
            disabled={loading}
          >
            <Plus size={14} /> {tc('gridAddAI')}
          </button>
        </header>
        <div className="config-card-body">
          {loading ? (
            <p role="status" className="config-loading">
              {tc('gridLoadingAI')}
            </p>
          ) : (
            configuredModels.map((model) => (
              <article className="config-connection" key={model.id}>
                <button
                  className="config-connection-main"
                  onClick={() => onModelClick(model.id)}
                  aria-label={tc('gridEditAria', { name: model.name })}
                >
                  <span className="config-provider-icon">
                    {getModelIcon(model.provider || model.id, {
                      width: 23,
                      height: 23,
                    }) || <Brain size={22} />}
                  </span>
                  <span className="config-connection-name">
                    <strong>{model.name}</strong>
                    <span>
                      {model.customModelName ||
                        AI_PROVIDER_CONFIG[model.provider]?.defaultModel ||
                        model.provider}
                    </span>
                  </span>
                  <span
                    className={
                      'config-status ' + (model.enabled ? 'positive' : '')
                    }
                  >
                    {model.enabled ? tc('gridEnabled') : tc('gridDisabledWord')}
                  </span>
                  <ArrowUpRight size={14} />
                </button>
                <div className="config-connection-foot">
                  <span>{usage(getModelUsageInfo(model.id), language)}</span>
                  <button onClick={() => onModelClick(model.id)}>
                    {tc('gridManageConnection')}
                  </button>
                </div>
              </article>
            ))
          )}
          {!loading && !configuredModels.length && (
            <div className="config-empty">
              <Brain size={28} />
              <h3>{tc('gridFirstAITitle')}</h3>
              <p>{tc('gridFirstAIBody')}</p>
              <button onClick={onAddModel}>
                {tc('gridConnectAI')} <ArrowUpRight size={14} />
              </button>
            </div>
          )}
        </div>
        <footer>
          {tc('gridAiFooter')}
        </footer>
      </section>
      <section className="config-card" aria-labelledby="config-accounts-title">
        <header>
          <div className="config-section-icon">
            <Landmark size={20} />
          </div>
          <div>
            <h2 id="config-accounts-title">{tc('gridAccountsTitle')}</h2>
            <p>{tc('gridAccountsSub')}</p>
          </div>
          <button
            className="config-add"
            onClick={onAddExchange}
            disabled={loading}
          >
            <Plus size={14} /> {tc('gridAddAccount')}
          </button>
        </header>
        <div className="config-card-body">
          {accountStateError && (
            <p role="alert" className="config-load-error">
              {accountStateError}
            </p>
          )}
          {loading ? (
            <p role="status" className="config-loading">
              {tc('gridLoadingAccounts')}
            </p>
          ) : (
            configuredExchanges.map((exchange) => {
              const state = exchangeAccountStates?.[exchange.id]
              const address = exchange.hyperliquidWalletAddr
              const visible = visibleExchangeAddresses.has(exchange.id)
              return (
                <article className="config-connection" key={exchange.id}>
                  <button
                    className="config-connection-main"
                    onClick={() => onExchangeClick(exchange.id)}
                    aria-label={tc('gridEditAria', { name: exchange.name })}
                  >
                    <span className="config-provider-icon">
                      {getExchangeIcon(exchange.exchange_type || exchange.id, {
                        width: 23,
                        height: 23,
                      }) || <Landmark size={22} />}
                    </span>
                    <span className="config-connection-name">
                      <strong>{exchange.account_name || exchange.name}</strong>
                      <span>
                        {exchange.exchange_type || exchange.type}
                        {exchange.testnet ? tc('gridTestnet') : tc('gridMainnet')}
                      </span>
                    </span>
                    <span
                      className={
                        'config-status ' +
                        (state?.status === 'ok' ? 'positive' : '')
                      }
                    >
                      {isExchangeAccountStatesLoading && !state
                        ? tc('gridChecking')
                        : accountStateError
                          ? tc('gridVerificationUnavailable')
                          : accountStatus(state, language)}
                    </span>
                    <ArrowUpRight size={14} />
                  </button>
                  <div className="config-account-balance">
                    <span>
                      {exchange.exchange_type === 'binance'
                        ? tc('gridUsdtBalance')
                        : tc('gridAccountBalance')}
                    </span>
                    <strong>
                      {state?.status === 'ok' && state.display_balance
                        ? accountBalance(state)
                        : isExchangeAccountStatesLoading
                          ? tc('gridChecking')
                          : tc('gridNotVerified')}
                    </strong>
                  </div>
                  {state?.status === 'ok' &&
                    state.available_balance !== undefined && (
                      <div className="config-account-available">
                        <span>{tc('gridAvailable')}</span>
                        <strong>
                          {displayFunds(String(state.available_balance))}{' '}
                          {state.asset}
                        </strong>
                      </div>
                    )}
                  {state?.error_message && (
                    <p className="config-account-error">
                      {state.error_message}
                    </p>
                  )}
                  {address && (
                    <div className="config-address">
                      <code>
                        {visible ? address : truncateAddress(address)}
                      </code>
                      <button
                        aria-label={tc('gridAddressAria', { action: visible ? tc('gridHide') : tc('gridShow'), name: exchange.name })}
                        onClick={() => onToggleExchangeAddress(exchange.id)}
                      >
                        {visible ? <EyeOff size={13} /> : <Eye size={13} />}
                      </button>
                      <button
                        aria-label={tc('gridCopyAria', { name: exchange.name })}
                        onClick={() =>
                          onCopyAddress(`exchange-${exchange.id}`, address)
                        }
                      >
                        {copiedId === `exchange-${exchange.id}` ? (
                          <Check size={13} />
                        ) : (
                          <Copy size={13} />
                        )}
                      </button>
                    </div>
                  )}
                  <div className="config-connection-foot">
                    <span>
                      {getExchangeUsageInfo(exchange.id).totalCount > 0
                        ? usage(getExchangeUsageInfo(exchange.id), language)
                        : tc('gridOptional')}
                    </span>
                    <button
                      disabled={isExchangeAccountStatesLoading}
                      onClick={onCheckAccounts}
                    >
                      {isExchangeAccountStatesLoading
                        ? tc('gridChecking')
                        : tc('gridVerify')}
                    </button>
                    <button onClick={() => onExchangeClick(exchange.id)}>
                      {tc('gridManageAccount')}
                    </button>
                  </div>
                </article>
              )
            })
          )}
          {!loading && !configuredExchanges.length && (
            <div className="config-empty">
              <Landmark size={28} />
              <h3>{tc('gridConnectTitle')}</h3>
              <p>{tc('gridConnectBody')}</p>
              <button onClick={onAddExchange}>
                {tc('gridAddAccount')} <ArrowUpRight size={14} />
              </button>
            </div>
          )}
        </div>
        <footer>
          {tc('gridAccountsFooter')}
        </footer>
      </section>
    </div>
  )
}
