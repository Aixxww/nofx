import {
  apiKeyVenues,
  defaultMarket,
  venueName,
} from '../../lib/frontierAccounts'
import { accountLabel } from '../../lib/frontierAccounts'
import { useCallback, useEffect, useRef, useState } from 'react'
import type { AIModel, Exchange } from '../../types'
import { api } from '../../lib/api'
import { planningAPI } from '../../lib/planning'
import type { AccountCheck } from '../../lib/frontierWorkspace'
import { HyperliquidWalletConnect } from '../common/HyperliquidWalletConnect'
import { ExchangeConfigModal } from '../trader/ExchangeConfigModal'
import { ModelConfigModal } from '../trader/ModelConfigModal'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'

const formatBalance = (value: string | undefined) =>
  Number(value).toLocaleString('en-US', {
    minimumFractionDigits: 2,
    maximumFractionDigits: 2,
  })
export function FrontierSetup({
  models,
  modelID,
  accounts,
  accountID,
  venue,
  loaded,
  open,
  onOpen,
  onRefresh,
  onComplete,
}: {
  models: AIModel[]
  modelID: string
  accounts: Exchange[]
  accountID: string
  venue: string
  loaded: boolean
  open: 'ai' | 'exchange' | null
  onOpen: (step: 'ai' | 'exchange' | null) => void
  onRefresh: (
    modelID?: string,
    venue?: string,
    accountID?: string
  ) => Promise<void>
  onComplete?: (step: 'ai' | 'exchange') => void
}) {
  const { language } = useLanguage()
  const ts = (key: string, params?: Record<string, string | number>) =>
    t('p14.setup.' + key, language, params)
  const [error, setError] = useState('')
  const [cex, setCex] = useState(false)
  const [addingAccount, setAddingAccount] = useState(false)
  const [choice, setChoice] = useState(venue)
  const [ownAI, setOwnAI] = useState<AIModel[] | null>(null)
  const [directProviders, setDirectProviders] = useState<AIModel[]>([])
  const [check, setCheck] = useState<AccountCheck | null>(null)
  const dialog = useRef<HTMLElement>(null)
  const mounted = useRef(true),
    request = useRef(0),
    pending = useRef(false),
    accountRequest = useRef(0)
  const selectedModel = models.find((m) => m.id === modelID)
  const aiReady =
    !!selectedModel &&
    selectedModel.enabled &&
    !!(selectedModel.has_api_key || selectedModel.apiKey)
  const checked = check?.accountID === accountID ? check : null
  const exchangeReady = checked?.status === 'verified'
  const currentAccount = accounts.find((a) => a.id === accountID)
  const verifyAccount = useCallback(
    async (background = false) => {
      const revision = ++accountRequest.current
      if (!accountID) {
        setCheck(null)
        return
      }
      setCheck((previous) =>
        background &&
        previous?.accountID === accountID &&
        previous.status === 'verified'
          ? previous
          : { accountID, status: 'checking' }
      )
      try {
        const next = await planningAPI<{
          equity: string
          available: string
          position: string
          open_orders: number
        }>(
          `account?exchange_id=${encodeURIComponent(accountID)}&symbol=${defaultMarket(venue)}`
        )
        if (
          !Number.isFinite(Number(next.equity)) ||
          !Number.isFinite(Number(next.available)) ||
          next.equity == null ||
          next.available == null ||
          String(next.equity).trim() === '' ||
          String(next.available).trim() === ''
        )
          throw new Error(ts('incompleteBalance'))
        if (mounted.current && revision === accountRequest.current)
          setCheck({
            ...next,
            accountID,
            status: 'verified',
            checkedAt: Date.now(),
          })
      } catch (e) {
        if (mounted.current && revision === accountRequest.current)
          setCheck({
            accountID,
            status: 'unavailable',
            error:
              e instanceof Error ? e.message : ts('verifyFailed'),
          })
      }
    },
    [accountID, venue]
  )
  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
      request.current++
      pending.current = false
    }
  }, [])
  useEffect(() => {
    let cancelled = false
    let timer: ReturnType<typeof setTimeout>
    const poll = async (background = false) => {
      if (!document.hidden) await verifyAccount(background)
      if (!cancelled && accountID)
        timer = setTimeout(() => void poll(true), 30000)
    }
    void poll()
    return () => {
      cancelled = true
      clearTimeout(timer)
      accountRequest.current++
    }
  }, [verifyAccount, accountID])
  useEffect(() => {
    if (open !== 'ai') return
    let cancelled = false
    void (async () => {
      try {
        const supported = await api.getSupportedModels()
        if (!cancelled)
          setDirectProviders(
            supported.filter(
              (model) => !model.provider?.startsWith('blockrun')
            )
          )
      } catch {
        if (!cancelled) setDirectProviders([])
      }
    })()
    return () => {
      cancelled = true
    }
  }, [open])
  useEffect(() => {
    if (open === 'exchange') {
      setChoice(venue)
      void verifyAccount()
    }
  }, [open, venue, verifyAccount])
  useEffect(() => {
    if (!open || cex || ownAI) return
    const previous = document.activeElement as HTMLElement | null
    const overflow = document.body.style.overflow
    document.body.style.overflow = 'hidden'
    dialog.current?.querySelector<HTMLButtonElement>('button')?.focus()
    const keys = (event: KeyboardEvent) => {
      if (event.key === 'Escape') onOpen(null)
      if (event.key !== 'Tab') return
      const items = Array.from(
        dialog.current?.querySelectorAll<HTMLElement>(
          'button:not(:disabled),a[href],input:not(:disabled),select:not(:disabled)'
        ) || []
      )
      const first = items[0],
        last = items[items.length - 1]
      if (event.shiftKey && document.activeElement === first) {
        event.preventDefault()
        last?.focus()
      } else if (!event.shiftKey && document.activeElement === last) {
        event.preventDefault()
        first?.focus()
      }
    }
    document.addEventListener('keydown', keys)
    return () => {
      document.removeEventListener('keydown', keys)
      document.body.style.overflow = overflow
      previous?.focus()
    }
  }, [open, cex, ownAI, onOpen])
  async function savedExchange(id?: string) {
    const latest = await api.getExchangeConfigs()
    const saved =
      id ||
      latest.find(
        (a) =>
          a.exchange_type === choice && !accounts.some((old) => old.id === a.id)
      )?.id
    await onRefresh(undefined, choice, saved)
    setCex(false)
    // Stay here for the live check. Saving credentials alone is not verification.
  }
  function finish(step: 'ai' | 'exchange') {
    onComplete?.(step)
    onOpen(null)
  }
  return (
    <>
      {loaded && (
        <section className="frontier-connections" aria-label={ts('aria')}>
          <button onClick={() => onOpen('ai')}>
            <span>{ts('aiData')}</span>
            <b>{selectedModel ? ts('yourProvider') : ts('setUpAI')}</b>
          </button>
          <button
            className="frontier-account-funds"
            onClick={() => onOpen('exchange')}
          >
            <span>{ts('tradingAccount')}</span>
            <b>
              {!accountID
                ? t('p14.plan.stConnectTrade', language)
                : exchangeReady
                  ? currentAccount
                    ? accountLabel(currentAccount, accounts)
                    : ts('accountWord')
                  : checked?.status === 'checking'
                    ? ts('loadingBalance')
                    : ts('balanceUnavailable')}
            </b>
            {exchangeReady && (
              <>
                <span
                  className="frontier-funds-metric"
                  title={ts('equityTitle')}
                >
                  {ts('accountEquity')}{' '}
                  <b>
                    {formatBalance(checked.equity)}{' '}
                    {venue === 'hyperliquid' ? 'USDC' : 'USDT'}
                  </b>
                </span>
                <span
                  className="frontier-funds-metric"
                  title={ts('availableTitle')}
                >
                  {ts('availableToTrade')}{' '}
                  <b>
                    {formatBalance(checked.available)}{' '}
                    {venue === 'hyperliquid' ? 'USDC' : 'USDT'}
                  </b>
                </span>
              </>
            )}
          </button>
        </section>
      )}
      {open && !cex && !ownAI && (
        <div className="frontier-setup-backdrop">
          <section
            ref={dialog}
            className="frontier-setup-dialog"
            role="dialog"
            aria-modal="true"
            aria-labelledby="frontier-setup-title"
          >
            <header>
              <div>
                <small>
                  {open === 'ai' ? ts('analysisData') : ts('yourFunds')}
                </small>
                <h2 id="frontier-setup-title">
                  {open === 'ai'
                    ? ts('setupAITitle')
                    : currentAccount
                      ? ts('yourAccountTitle')
                      : ts('connectAccountTitle')}
                </h2>
              </div>
              <button aria-label={ts('closeSetup')} onClick={() => onOpen(null)}>
                ×
              </button>
            </header>
            {error && (
              <p role="alert" className="frontier-setup-error">
                {error}
              </p>
            )}
            {open === 'ai' ? (
              <>
                <p>{ts('aiIntro')}</p>
                {selectedModel ? (
                  <div className="frontier-setup-success">
                    <b>{ts('aiConfigured')}</b>
                    <p>{ts('aiConfiguredBody', { name: selectedModel.name })}</p>
                  </div>
                ) : (
                  <div className="frontier-setup-start">
                    <p>{ts('aiStartBody')}</p>
                  </div>
                )}
                {directProviders.length > 0 && (
                  <button
                    className="frontier-own-ai"
                    onClick={() => setOwnAI(directProviders)}
                  >
                    {selectedModel ? ts('differentKey') : ts('ownKey')}
                  </button>
                )}
                <footer>
                  <button onClick={() => onOpen(null)}>{ts('keepExploring')}</button>
                  <button
                    className="planning-primary"
                    disabled={!aiReady}
                    onClick={() => finish('ai')}
                  >
                    {ts('continueAI')}
                  </button>
                </footer>
              </>
            ) : (
              <>
                <p>{ts('exchangeIntro')}</p>
                <div className="frontier-exchange-choices">
                  <button
                    aria-pressed={choice === 'hyperliquid'}
                    onClick={() => setChoice('hyperliquid')}
                  >
                    <b>Hyperliquid</b>
                    <span>{ts('connectWallet')}</span>
                  </button>
                  {apiKeyVenues.map((exchange) => (
                    <button
                      key={exchange}
                      aria-pressed={choice === exchange}
                      onClick={() => setChoice(exchange)}
                    >
                      <b>{ts('futuresSuffix', { name: venueName(exchange) })}</b>
                      <span>
                        {exchange !== 'binance' ? ts('apiKeyPass') : ts('apiKeyOnly')}
                      </span>
                    </button>
                  ))}
                </div>
                {choice === venue && currentAccount && (
                  <div
                    className={
                      exchangeReady
                        ? 'frontier-setup-success'
                        : 'frontier-account-check'
                    }
                    role="status"
                  >
                    <b>
                      {currentAccount.name} ·{' '}
                      {exchangeReady
                        ? ts('accountVerified')
                        : checked?.status === 'checking'
                          ? ts('checkingExchange')
                          : ts('verificationIncomplete')}
                    </b>
                    {exchangeReady ? (
                      <>
                        <p>
                          {ts('equityLine', {
                            equity: Number(checked.equity).toFixed(2),
                            available: Number(checked.available).toFixed(2),
                            unit: venue === 'hyperliquid' ? 'USDC' : 'USDT',
                          })}
                        </p>
                        {Number(checked.available) <= 0 && (
                          <p>{ts('noMarginBody')}</p>
                        )}
                      </>
                    ) : (
                      <p>
                        {checked?.error || ts('checkingBody')}
                      </p>
                    )}
                    <button
                      onClick={() => void verifyAccount()}
                      disabled={checked?.status === 'checking'}
                    >
                      {ts('verifyAccountBtn')}
                    </button>
                  </div>
                )}
                {choice === 'hyperliquid' ? (
                  currentAccount?.exchange_type === 'hyperliquid' ? (
                    <details className="frontier-wallet-details">
                      <summary>{ts('walletDetails')}</summary>
                      <HyperliquidWalletConnect
                        key={currentAccount.id}
                        account={{
                          id: currentAccount.id,
                          walletAddress:
                            currentAccount.hyperliquidWalletAddr || '',
                        }}
                        language={language}
                        isLoggedIn
                        variant="inline"
                        onSaved={savedExchange}
                      />
                    </details>
                  ) : (
                    <HyperliquidWalletConnect
                      language={language}
                      isLoggedIn
                      variant="inline"
                      onSaved={savedExchange}
                    />
                  )
                ) : (
                  <div className="frontier-setup-start">
                    <b>{ts('connectFutures', { name: venueName(choice) })}</b>
                    <ol>
                      <li>{ts('step1')}</li>
                      <li>{ts('step2')}</li>
                      <li>{ts('step3')}</li>
                    </ol>
                    <button
                      className="planning-primary"
                      onClick={() => {
                        setAddingAccount(false)
                        setCex(true)
                      }}
                    >
                      {currentAccount?.exchange_type === choice
                        ? ts('updateConnection', { name: venueName(choice) })
                        : ts('connectName', { name: venueName(choice) })}
                    </button>
                    {currentAccount?.exchange_type === choice && (
                      <button
                        onClick={() => {
                          setAddingAccount(true)
                          setCex(true)
                        }}
                      >
                        {ts('addAnother', { name: venueName(choice) })}
                      </button>
                    )}
                  </div>
                )}
                <p className="frontier-setup-note">{ts('setupNote')}</p>
                <footer>
                  <button onClick={() => onOpen(null)}>
                    {currentAccount ? ts('closeWord') : ts('planWithout')}
                  </button>
                  <button
                    className="planning-primary"
                    disabled={!exchangeReady || choice !== venue}
                    onClick={() => finish('exchange')}
                  >
                    {ts('returnToPlan')}
                  </button>
                </footer>
              </>
            )}
          </section>
        </div>
      )}
      {cex && (
        <ExchangeConfigModal
          allExchanges={accounts}
          editingExchangeId={
            !addingAccount && currentAccount?.exchange_type === choice
              ? currentAccount.id
              : null
          }
          initialExchangeType={choice}
          allowedExchangeTypes={[choice]}
          language={language}
          onClose={() => setCex(false)}
          onDelete={() => {}}
          onSave={async (id, type, name, key, secret, passphrase, testnet) => {
            if (!apiKeyVenues.includes(type) || type !== choice || testnet)
              throw new Error(ts('mainnetRequired'))
            if (id) {
              await api.updateExchangeConfigsEncrypted({
                exchanges: {
                  [id]: {
                    enabled: true,
                    api_key: key,
                    secret_key: secret || '',
                    passphrase: passphrase || '',
                    testnet: false,
                  },
                },
              })
              await savedExchange(id)
            } else {
              const result = await api.createExchangeEncrypted({
                exchange_type: type,
                account_name: name,
                enabled: true,
                api_key: key,
                secret_key: secret || '',
                passphrase: passphrase || '',
                testnet: false,
              })
              await savedExchange(result.id)
            }
          }}
        />
      )}
      {ownAI && (
        <ModelConfigModal
          allModels={ownAI}
          configuredModels={models}
          editingModelId={null}
          language={language}
          onClose={() => setOwnAI(null)}
          onDelete={() => {}}
          onSave={async (id, key, url, name) => {
            try {
              await api.updateModelConfigs({
                models: {
                  [id]: {
                    enabled: true,
                    api_key: key,
                    custom_api_url: url || '',
                    custom_model_name: name || '',
                  },
                },
              })
              const configured = await api.getModelConfigs()
              const match =
                configured.find((m) => m.id === id) ||
                configured.find((m) => m.provider === id && m.enabled)
              await onRefresh(match?.id)
              setOwnAI(null)
              setError('')
            } catch {
              throw new Error(ts('saveAiFailed'))
            }
          }}
        />
      )}
    </>
  )
}
