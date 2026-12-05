import {
  Compass,
  DollarSign,
  Grid as GridIcon,
  Shield,
  TrendingUp,
} from 'lucide-react'
import type { GridStrategyConfig } from '../../types'
import { gridConfig, ts } from '../../i18n/strategy-translations'

interface GridConfigEditorProps {
  config: GridStrategyConfig
  onChange: (config: GridStrategyConfig) => void
  disabled?: boolean
  language: string
}

// Default grid configuration — mirrors store.DefaultGridStrategyConfig on
// the backend so a strategy created here matches what the server would
// fill in on its own.
export const defaultGridConfig: GridStrategyConfig = {
  symbol: 'BTCUSDT',
  grid_count: 10,
  total_investment: 1000,
  leverage: 5,
  upper_price: 0,
  lower_price: 0,
  use_atr_bounds: true,
  atr_multiplier: 2.0,
  distribution: 'gaussian',
  max_drawdown_pct: 15,
  stop_loss_pct: 5,
  daily_loss_limit_pct: 10,
  use_maker_only: true,
  enable_direction_adjust: false,
  direction_bias_ratio: 0.7,
}

const symbolSuggestions = [
  'BTCUSDT',
  'ETHUSDT',
  'SOLUSDT',
  'BNBUSDT',
  'XRPUSDT',
  'DOGEUSDT',
  'ADAUSDT',
  'LINKUSDT',
]

const inputClass =
  'w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text outline-hidden disabled:opacity-50'
const cardClass =
  'rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper p-4'

function FieldLabel({
  title,
  desc,
}: {
  title: string
  desc: string
}) {
  return (
    <>
      <label className="mb-1 block text-sm text-nofx-text">{title}</label>
      <p className="mb-2 text-xs text-nofx-text-muted">{desc}</p>
    </>
  )
}

function SectionTitle({
  icon,
  title,
}: {
  icon: React.ReactNode
  title: string
}) {
  return (
    <div className="mb-4 flex items-center gap-2">
      {icon}
      <h3 className="text-sm font-semibold text-nofx-text">{title}</h3>
    </div>
  )
}

function Toggle({
  checked,
  onChange,
  disabled,
  title,
  desc,
}: {
  checked: boolean
  onChange: (value: boolean) => void
  disabled?: boolean
  title: string
  desc: string
}) {
  return (
    <div className={cardClass}>
      <div className="flex items-center justify-between gap-4">
        <div>
          <label className="block text-sm text-nofx-text">{title}</label>
          <p className="text-xs text-nofx-text-muted">{desc}</p>
        </div>
        <label className="relative inline-flex shrink-0 cursor-pointer items-center">
          <input
            type="checkbox"
            checked={checked}
            onChange={(e) => onChange(e.target.checked)}
            disabled={disabled}
            className="peer sr-only"
          />
          <div className="h-6 w-11 rounded-full bg-[rgba(25,36,52,0.25)] transition after:absolute after:start-[2px] after:top-[2px] after:h-5 after:w-5 after:rounded-full after:bg-white after:transition-all after:content-[''] peer-checked:bg-nofx-gold peer-checked:after:translate-x-full peer-disabled:opacity-50 rtl:peer-checked:after:-translate-x-full" />
        </label>
      </div>
    </div>
  )
}

export function GridConfigEditor({
  config,
  onChange,
  disabled,
  language,
}: GridConfigEditorProps) {
  const updateField = <K extends keyof GridStrategyConfig>(
    key: K,
    value: GridStrategyConfig[K]
  ) => {
    if (!disabled) {
      onChange({ ...config, [key]: value })
    }
  }

  const biasPct = Math.round((config.direction_bias_ratio ?? 0.7) * 100)

  return (
    <div className="space-y-4">
      {/* Trading Setup */}
      <section className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
        <SectionTitle
          icon={<DollarSign className="h-4 w-4 text-nofx-gold" />}
          title={ts(gridConfig.tradingPair, language)}
        />
        <div className="grid gap-4 md:grid-cols-3">
          <div className={cardClass}>
            <FieldLabel
              title={ts(gridConfig.symbol, language)}
              desc={ts(gridConfig.symbolDesc, language)}
            />
            <input
              type="text"
              list="grid-symbol-suggestions"
              value={config.symbol}
              onChange={(e) =>
                updateField('symbol', e.target.value.toUpperCase())
              }
              disabled={disabled}
              className={inputClass}
            />
            <datalist id="grid-symbol-suggestions">
              {symbolSuggestions.map((symbol) => (
                <option key={symbol} value={symbol} />
              ))}
            </datalist>
          </div>

          <div className={cardClass}>
            <FieldLabel
              title={ts(gridConfig.totalInvestment, language)}
              desc={ts(gridConfig.totalInvestmentDesc, language)}
            />
            <input
              type="number"
              value={config.total_investment}
              onChange={(e) =>
                updateField(
                  'total_investment',
                  parseFloat(e.target.value) || 1000
                )
              }
              disabled={disabled}
              min={100}
              step={100}
              className={inputClass}
            />
          </div>

          <div className={cardClass}>
            <FieldLabel
              title={ts(gridConfig.leverage, language)}
              desc={ts(gridConfig.leverageDesc, language)}
            />
            <input
              type="number"
              value={config.leverage}
              onChange={(e) =>
                updateField('leverage', parseInt(e.target.value) || 5)
              }
              disabled={disabled}
              min={1}
              max={20}
              className={inputClass}
            />
          </div>
        </div>
      </section>

      {/* Grid Parameters */}
      <section className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
        <SectionTitle
          icon={<GridIcon className="h-4 w-4 text-nofx-gold" />}
          title={ts(gridConfig.gridParameters, language)}
        />
        <div className="grid gap-4 md:grid-cols-2">
          <div className={cardClass}>
            <FieldLabel
              title={ts(gridConfig.gridCount, language)}
              desc={ts(gridConfig.gridCountDesc, language)}
            />
            <input
              type="number"
              value={config.grid_count}
              onChange={(e) =>
                updateField('grid_count', parseInt(e.target.value) || 10)
              }
              disabled={disabled}
              min={5}
              max={50}
              className={inputClass}
            />
          </div>

          <div className={cardClass}>
            <FieldLabel
              title={ts(gridConfig.distribution, language)}
              desc={ts(gridConfig.distributionDesc, language)}
            />
            <select
              value={config.distribution}
              onChange={(e) =>
                updateField(
                  'distribution',
                  e.target.value as GridStrategyConfig['distribution']
                )
              }
              disabled={disabled}
              className={inputClass}
            >
              <option value="uniform">
                {ts(gridConfig.uniform, language)}
              </option>
              <option value="gaussian">
                {ts(gridConfig.gaussian, language)}
              </option>
              <option value="pyramid">
                {ts(gridConfig.pyramid, language)}
              </option>
            </select>
          </div>
        </div>
      </section>

      {/* Price Bounds */}
      <section className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
        <SectionTitle
          icon={<TrendingUp className="h-4 w-4 text-nofx-gold" />}
          title={ts(gridConfig.priceBounds, language)}
        />
        <div className="space-y-4">
          <Toggle
            checked={config.use_atr_bounds}
            onChange={(value) => updateField('use_atr_bounds', value)}
            disabled={disabled}
            title={ts(gridConfig.useAtrBounds, language)}
            desc={ts(gridConfig.useAtrBoundsDesc, language)}
          />

          {config.use_atr_bounds ? (
            <div className={cardClass}>
              <FieldLabel
                title={ts(gridConfig.atrMultiplier, language)}
                desc={ts(gridConfig.atrMultiplierDesc, language)}
              />
              <input
                type="number"
                value={config.atr_multiplier}
                onChange={(e) =>
                  updateField(
                    'atr_multiplier',
                    parseFloat(e.target.value) || 2.0
                  )
                }
                disabled={disabled}
                min={1}
                max={5}
                step={0.5}
                className={`${inputClass} w-32`}
              />
            </div>
          ) : (
            <div className="grid gap-4 md:grid-cols-2">
              <div className={cardClass}>
                <FieldLabel
                  title={ts(gridConfig.upperPrice, language)}
                  desc={ts(gridConfig.upperPriceDesc, language)}
                />
                <input
                  type="number"
                  value={config.upper_price}
                  onChange={(e) =>
                    updateField('upper_price', parseFloat(e.target.value) || 0)
                  }
                  disabled={disabled}
                  min={0}
                  step={0.01}
                  className={inputClass}
                />
              </div>
              <div className={cardClass}>
                <FieldLabel
                  title={ts(gridConfig.lowerPrice, language)}
                  desc={ts(gridConfig.lowerPriceDesc, language)}
                />
                <input
                  type="number"
                  value={config.lower_price}
                  onChange={(e) =>
                    updateField('lower_price', parseFloat(e.target.value) || 0)
                  }
                  disabled={disabled}
                  min={0}
                  step={0.01}
                  className={inputClass}
                />
              </div>
            </div>
          )}
        </div>
      </section>

      {/* Risk Control */}
      <section className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
        <SectionTitle
          icon={<Shield className="h-4 w-4 text-nofx-success" />}
          title={ts(gridConfig.riskControl, language)}
        />
        <div className="space-y-4">
          <div className="grid gap-4 md:grid-cols-3">
            <div className={cardClass}>
              <FieldLabel
                title={ts(gridConfig.maxDrawdown, language)}
                desc={ts(gridConfig.maxDrawdownDesc, language)}
              />
              <input
                type="number"
                value={config.max_drawdown_pct}
                onChange={(e) =>
                  updateField(
                    'max_drawdown_pct',
                    parseFloat(e.target.value) || 15
                  )
                }
                disabled={disabled}
                min={5}
                max={50}
                className={inputClass}
              />
            </div>

            <div className={cardClass}>
              <FieldLabel
                title={ts(gridConfig.stopLoss, language)}
                desc={ts(gridConfig.stopLossDesc, language)}
              />
              <input
                type="number"
                value={config.stop_loss_pct}
                onChange={(e) =>
                  updateField('stop_loss_pct', parseFloat(e.target.value) || 5)
                }
                disabled={disabled}
                min={1}
                max={20}
                className={inputClass}
              />
            </div>

            <div className={cardClass}>
              <FieldLabel
                title={ts(gridConfig.dailyLossLimit, language)}
                desc={ts(gridConfig.dailyLossLimitDesc, language)}
              />
              <input
                type="number"
                value={config.daily_loss_limit_pct}
                onChange={(e) =>
                  updateField(
                    'daily_loss_limit_pct',
                    parseFloat(e.target.value) || 10
                  )
                }
                disabled={disabled}
                min={1}
                max={30}
                className={inputClass}
              />
            </div>
          </div>

          <Toggle
            checked={config.use_maker_only}
            onChange={(value) => updateField('use_maker_only', value)}
            disabled={disabled}
            title={ts(gridConfig.useMakerOnly, language)}
            desc={ts(gridConfig.useMakerOnlyDesc, language)}
          />
        </div>
      </section>

      {/* Direction Auto-Adjust */}
      <section className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
        <SectionTitle
          icon={<Compass className="h-4 w-4 text-nofx-gold" />}
          title={ts(gridConfig.directionAdjust, language)}
        />
        <div className="space-y-4">
          <Toggle
            checked={config.enable_direction_adjust ?? false}
            onChange={(value) => updateField('enable_direction_adjust', value)}
            disabled={disabled}
            title={ts(gridConfig.enableDirectionAdjust, language)}
            desc={ts(gridConfig.enableDirectionAdjustDesc, language)}
          />

          {config.enable_direction_adjust ? (
            <>
              <div className="rounded-lg border border-nofx-gold/30 bg-nofx-gold/5 p-4">
                <p className="mb-2 text-xs font-medium text-nofx-gold">
                  {ts(gridConfig.directionModes, language)}
                </p>
                <div className="grid gap-2 text-xs text-nofx-text-muted md:grid-cols-2">
                  <div>• {ts(gridConfig.modeNeutral, language)}</div>
                  <div>
                    •{' '}
                    <span className="text-nofx-success">
                      {ts(gridConfig.modeLongBias, language)}
                    </span>
                  </div>
                  <div>
                    •{' '}
                    <span className="text-nofx-success">
                      {ts(gridConfig.modeLong, language)}
                    </span>
                  </div>
                  <div>
                    •{' '}
                    <span className="text-nofx-danger">
                      {ts(gridConfig.modeShortBias, language)}
                    </span>
                  </div>
                  <div>
                    •{' '}
                    <span className="text-nofx-danger">
                      {ts(gridConfig.modeShort, language)}
                    </span>
                  </div>
                </div>
                <p className="mt-3 border-t border-[rgba(25,36,52,0.14)] pt-2 text-xs text-nofx-text-muted">
                  {ts(gridConfig.directionExplain, language)}
                </p>
              </div>

              <div className={cardClass}>
                <FieldLabel
                  title={`${ts(gridConfig.directionBiasRatio, language)} (X)`}
                  desc={ts(gridConfig.directionBiasRatioDesc, language)}
                />
                <p className="mb-3 text-xs text-nofx-gold">
                  {ts(gridConfig.directionBiasExplain, language)}
                </p>
                <div className="flex items-center gap-3">
                  <input
                    type="range"
                    value={biasPct}
                    onChange={(e) =>
                      updateField(
                        'direction_bias_ratio',
                        parseInt(e.target.value) / 100
                      )
                    }
                    disabled={disabled}
                    min={55}
                    max={90}
                    step={5}
                    className="h-2 flex-1 cursor-pointer accent-nofx-gold"
                  />
                  <span className="w-20 text-right font-mono text-sm text-nofx-gold">
                    X = {biasPct}%
                  </span>
                </div>
                <div className="mt-2 grid grid-cols-2 gap-2 text-xs">
                  <div className="rounded border border-nofx-success/30 bg-nofx-success/10 p-2">
                    <span className="text-nofx-success">Long Bias: </span>
                    <span className="text-nofx-text">
                      {biasPct}% {ts(gridConfig.buy, language)} +{' '}
                      {100 - biasPct}% {ts(gridConfig.sell, language)}
                    </span>
                  </div>
                  <div className="rounded border border-nofx-danger/30 bg-nofx-danger/10 p-2">
                    <span className="text-nofx-danger">Short Bias: </span>
                    <span className="text-nofx-text">
                      {100 - biasPct}% {ts(gridConfig.buy, language)} +{' '}
                      {biasPct}% {ts(gridConfig.sell, language)}
                    </span>
                  </div>
                </div>
              </div>
            </>
          ) : null}
        </div>
      </section>
    </div>
  )
}
