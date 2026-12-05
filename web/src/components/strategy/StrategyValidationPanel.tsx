import { useEffect, useMemo, useRef, useState } from 'react'
import {
  Check,
  Copy,
  Eye,
  FlaskConical,
  Loader2,
  ShieldCheck,
  X,
} from 'lucide-react'
import { api } from '../../lib/api'
import { notify } from '../../lib/notify'
import { parseTestRunDecisions } from '../../lib/testRunDecisions'
import type {
  AIModel,
  PreviewPromptResult,
  StrategyConfig,
  StrategyTestRunResult,
  TokenEstimate,
} from '../../types'

const text = (language: string, zh: string, en: string) =>
  language === 'zh' ? zh : en

interface StrategyValidationPanelProps {
  /** The editor's current working config (already normalized like a save). */
  config: StrategyConfig
  language: string
}

/**
 * Strategy validation tools wired to the long-dormant backend trio:
 * POST /strategies/preview-prompt, /strategies/test-run and
 * /strategies/estimate-tokens. All three are analysis-only: preview and
 * estimate are pure computation, and test-run's server path builds prompts
 * and (optionally) asks the AI once — it has no order-execution path.
 */
export function StrategyValidationPanel({
  config,
  language,
}: StrategyValidationPanelProps) {
  const [models, setModels] = useState<AIModel[]>([])
  const [modelId, setModelId] = useState('')
  const [estimate, setEstimate] = useState<TokenEstimate | null>(null)
  const [estimateFailed, setEstimateFailed] = useState(false)
  const [previewing, setPreviewing] = useState(false)
  const [preview, setPreview] = useState<PreviewPromptResult | null>(null)
  const [copied, setCopied] = useState(false)
  const [testing, setTesting] = useState(false)
  const [testResult, setTestResult] = useState<StrategyTestRunResult | null>(
    null
  )

  const configJson = useMemo(() => JSON.stringify(config), [config])
  const customPrompt = (config.ai_config?.custom_prompt || '').trim()

  // Enabled AI models for the test-run selector.
  useEffect(() => {
    let cancelled = false
    void (async () => {
      try {
        const list = await api.getModelConfigs()
        if (cancelled) return
        const enabled = (list || []).filter((m) => m.enabled)
        setModels(enabled)
        setModelId((prev) =>
          prev && enabled.some((m) => m.id === prev)
            ? prev
            : enabled[0]?.id || ''
        )
      } catch {
        if (!cancelled) setModels([])
      }
    })()
    return () => {
      cancelled = true
    }
  }, [])

  // Token estimate follows the working config (debounced, silent).
  const estimateTimer = useRef<ReturnType<typeof setTimeout> | null>(null)
  useEffect(() => {
    if (estimateTimer.current) clearTimeout(estimateTimer.current)
    estimateTimer.current = setTimeout(() => {
      void (async () => {
        try {
          const parsed = JSON.parse(configJson) as StrategyConfig
          const result = await api.estimateTokens(parsed)
          setEstimate(result)
          setEstimateFailed(false)
        } catch {
          setEstimateFailed(true)
        }
      })()
    }, 500)
    return () => {
      if (estimateTimer.current) clearTimeout(estimateTimer.current)
    }
  }, [configJson])

  // Escape closes the preview dialog.
  useEffect(() => {
    if (!preview) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setPreview(null)
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [preview])

  const runPreview = async () => {
    setPreviewing(true)
    try {
      const result = await api.previewPrompt(config)
      setPreview(result)
      setCopied(false)
    } catch (err) {
      notify.error(
        err instanceof Error
          ? err.message
          : text(language, '预览提示词失败', 'Failed to preview prompt')
      )
    } finally {
      setPreviewing(false)
    }
  }

  const runTestRun = async () => {
    setTesting(true)
    try {
      const result = await api.testRunStrategy(config, modelId || undefined)
      setTestResult(result)
    } catch (err) {
      notify.error(
        err instanceof Error
          ? err.message
          : text(language, '试跑失败', 'Test run failed')
      )
    } finally {
      setTesting(false)
    }
  }

  const copyPreview = async () => {
    if (!preview) return
    try {
      await navigator.clipboard.writeText(preview.system_prompt)
      setCopied(true)
      setTimeout(() => setCopied(false), 2000)
    } catch {
      notify.error(text(language, '复制失败', 'Copy failed'))
    }
  }

  // The prompt builder is English-only by design: a config whose language
  // is zh, or a custom prompt written in Chinese, never reaches the final
  // prompt. Surface that instead of letting the user wonder where their
  // text went.
  const customPromptDropped =
    preview !== null &&
    customPrompt !== '' &&
    !preview.system_prompt.includes(customPrompt)

  const decisions = useMemo(
    () => parseTestRunDecisions(testResult?.ai_response),
    [testResult]
  )

  return (
    <section className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
      <div className="mb-2 flex items-center gap-2 text-sm font-semibold text-nofx-text">
        <FlaskConical className="h-4 w-4 text-nofx-gold" />
        {text(language, '策略验证', 'Strategy validation')}
      </div>
      <p className="mb-3 text-xs text-nofx-text-muted">
        {text(
          language,
          '上线前先验证：预览这份配置实际生成的提示词，或让 AI 用实时行情试跑一次决策。',
          'Validate before going live: preview the exact prompt this config generates, or let the AI test-run one decision cycle on live market data.'
        )}
      </p>

      <div className="mb-3 text-xs text-nofx-text-muted">
        {estimate ? (
          <>
            {text(language, '单周期提示词估算', 'Per-cycle prompt estimate')}
            {' ≈ '}
            <span className="font-semibold text-nofx-text">
              {estimate.total.toLocaleString()} tokens
            </span>
            {' ('}
            {text(language, '输入侧', 'input side')}
            {': '}
            {text(language, '系统提示词', 'system prompt')}{' '}
            {estimate.breakdown.system_prompt.toLocaleString()}
            {' · '}
            {text(language, '行情数据', 'market data')}{' '}
            {estimate.breakdown.market_data.toLocaleString()}
            {' · '}
            {text(language, '排名/量化', 'ranking/quant')}{' '}
            {(
              estimate.breakdown.ranking_data + estimate.breakdown.quant_data
            ).toLocaleString()}
            {' · '}
            {text(language, '固定开销', 'fixed overhead')}{' '}
            {estimate.breakdown.fixed_overhead.toLocaleString()}
            {')'}
          </>
        ) : estimateFailed ? (
          text(language, '单周期 token 估算不可用', 'Per-cycle token estimate unavailable')
        ) : (
          text(language, '正在估算单周期 token…', 'Estimating per-cycle tokens…')
        )}
      </div>

      <div className="flex flex-wrap items-center gap-2">
        <select
          value={modelId}
          onChange={(event) => setModelId(event.target.value)}
          aria-label={text(language, '试跑使用的 AI 模型', 'AI model for the test run')}
          className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
        >
          <option value="">
            {text(
              language,
              '不调用 AI（仅构建提示词与候选）',
              'No AI call (build prompts & candidates only)'
            )}
          </option>
          {models.map((model) => (
            <option key={model.id} value={model.id}>
              {model.name || model.id}
            </option>
          ))}
        </select>
        <button
          type="button"
          onClick={() => void runPreview()}
          disabled={previewing}
          className="inline-flex items-center gap-2 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper px-3 py-2 text-sm text-nofx-text hover:text-nofx-gold disabled:opacity-50"
        >
          {previewing ? (
            <Loader2 className="h-4 w-4 animate-spin" />
          ) : (
            <Eye className="h-4 w-4" />
          )}
          {text(language, '预览提示词', 'Preview prompt')}
        </button>
        <button
          type="button"
          onClick={() => void runTestRun()}
          disabled={testing}
          className="inline-flex items-center gap-2 rounded-lg bg-nofx-gold px-3 py-2 text-sm font-semibold text-nofx-bg disabled:cursor-not-allowed disabled:opacity-45"
        >
          {testing ? (
            <Loader2 className="h-4 w-4 animate-spin" />
          ) : (
            <FlaskConical className="h-4 w-4" />
          )}
          {text(language, '试跑一次', 'Test run')}
        </button>
      </div>

      <div className="mt-3 flex items-start gap-2 text-xs text-nofx-text-muted">
        <ShieldCheck className="mt-0.5 h-3.5 w-3.5 shrink-0 text-nofx-success" />
        <span>
          {text(
            language,
            '试跑只做分析：不会下单、不会平仓、不会改动任何真实持仓；预览与估算是纯计算，不调用 AI。',
            'Test runs are analysis only: no orders are placed, no positions are closed, nothing real is touched. Preview and estimate are pure computation and never call the AI.'
          )}
        </span>
      </div>

      {testResult ? (
        <TestRunResultView
          result={testResult}
          decisions={decisions}
          language={language}
        />
      ) : null}

      {preview ? (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4 backdrop-blur-xs">
          <div className="flex max-h-[calc(100vh-4rem)] w-full max-w-3xl flex-col rounded-2xl border border-nofx-gold/20 bg-nofx-bg-lighter shadow-2xl">
            <div className="flex items-center justify-between gap-3 border-b border-nofx-gold/20 p-4">
              <div className="min-w-0">
                <div className="text-sm font-semibold text-nofx-text">
                  {text(language, '提示词预览', 'Prompt preview')}
                </div>
                <div className="mt-0.5 truncate text-xs text-nofx-text-muted">
                  {text(language, '变体', 'Variant')}: {preview.prompt_variant}
                  {' · '}
                  {text(language, '标的来源', 'Coin source')}:{' '}
                  {preview.config_summary.coin_source}
                  {' · '}
                  {text(language, '主周期', 'Primary TF')}:{' '}
                  {preview.config_summary.primary_tf}
                  {' · '}
                  {text(language, '最大持仓', 'Max positions')}:{' '}
                  {preview.config_summary.max_positions}
                </div>
              </div>
              <div className="flex shrink-0 items-center gap-2">
                <button
                  type="button"
                  onClick={() => void copyPreview()}
                  className="inline-flex items-center gap-1.5 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-deeper px-3 py-2 text-xs text-nofx-text hover:text-nofx-gold"
                >
                  {copied ? (
                    <Check className="h-3.5 w-3.5 text-nofx-success" />
                  ) : (
                    <Copy className="h-3.5 w-3.5" />
                  )}
                  {copied
                    ? text(language, '已复制', 'Copied')
                    : text(language, '复制', 'Copy')}
                </button>
                <button
                  type="button"
                  onClick={() => setPreview(null)}
                  aria-label={text(language, '关闭', 'Close')}
                  className="rounded-lg p-2 text-nofx-text-muted hover:text-nofx-text"
                >
                  <X className="h-4 w-4" />
                </button>
              </div>
            </div>
            {customPromptDropped ? (
              <div className="mx-4 mt-4 rounded-lg border border-nofx-gold/30 bg-nofx-gold/10 px-3 py-2 text-xs text-nofx-gold">
                {text(
                  language,
                  '注意：你的自定义提示词没有出现在生成的提示词中。后端按设计只生成英文系统提示词——配置语言为中文时，自定义提示词与分段设置会被整体忽略；用中文书写的自定义提示词也不会被采用。',
                  'Note: your custom prompt does not appear in the generated prompt. The backend builds English-only system prompts by design — when the config language is Chinese, the custom prompt and prompt sections are ignored entirely, and a custom prompt written in Chinese is never adopted.'
                )}
              </div>
            ) : null}
            <pre className="m-4 overflow-auto whitespace-pre-wrap break-words rounded-lg bg-nofx-bg p-4 font-mono text-xs leading-relaxed text-nofx-text">
              {preview.system_prompt}
            </pre>
          </div>
        </div>
      ) : null}
    </section>
  )
}

function actionBadgeClass(action: string): string {
  switch (action) {
    case 'open_long':
      return 'bg-nofx-success/15 text-nofx-success'
    case 'open_short':
      return 'bg-nofx-danger/15 text-nofx-danger'
    case 'close_long':
    case 'close_short':
      return 'bg-nofx-gold/15 text-nofx-gold'
    default:
      return 'bg-nofx-bg-deeper text-nofx-text-muted'
  }
}

function TestRunResultView({
  result,
  decisions,
  language,
}: {
  result: StrategyTestRunResult
  decisions: ReturnType<typeof parseTestRunDecisions>
  language: string
}) {
  return (
    <div className="mt-4 rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg p-4">
      <div className="mb-2 text-sm font-semibold text-nofx-text">
        {text(language, '试跑结果', 'Test run result')}
      </div>

      {result.ai_error ? (
        <div className="mb-3 rounded-lg border border-nofx-danger/25 bg-nofx-danger/10 px-3 py-2 text-xs text-nofx-danger">
          {text(language, 'AI 调用失败', 'AI call failed')}: {result.ai_error}
        </div>
      ) : null}
      {result.note ? (
        <div className="mb-3 text-xs text-nofx-text-muted">{result.note}</div>
      ) : null}

      <div className="mb-3 text-xs text-nofx-text-muted">
        {text(language, '候选币种', 'Candidates')}: {result.candidate_count}
        {result.candidates.length > 0
          ? ` — ${result.candidates.map((c) => c.symbol).join(' · ')}`
          : ''}
      </div>

      {decisions ? (
        <div className="space-y-2">
          {decisions.map((decision, index) => (
            <div
              key={`${decision.symbol}-${index}`}
              className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-3"
            >
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-mono text-sm font-semibold text-nofx-text">
                  {decision.symbol}
                </span>
                <span
                  className={`rounded-sm px-1.5 py-0.5 text-xs font-medium ${actionBadgeClass(decision.action)}`}
                >
                  {decision.action}
                </span>
                {typeof decision.confidence === 'number' ? (
                  <span className="text-xs text-nofx-text-muted">
                    {text(language, '置信度', 'Confidence')}{' '}
                    {decision.confidence}
                  </span>
                ) : null}
                {typeof decision.leverage === 'number' ? (
                  <span className="text-xs text-nofx-text-muted">
                    {decision.leverage}x
                  </span>
                ) : null}
                {typeof decision.position_size_usd === 'number' ? (
                  <span className="text-xs text-nofx-text-muted">
                    ${decision.position_size_usd}
                  </span>
                ) : null}
                {typeof decision.stop_loss === 'number' ? (
                  <span className="text-xs text-nofx-text-muted">
                    SL {decision.stop_loss}
                  </span>
                ) : null}
                {typeof decision.take_profit === 'number' ? (
                  <span className="text-xs text-nofx-text-muted">
                    TP {decision.take_profit}
                  </span>
                ) : null}
              </div>
              {decision.reasoning ? (
                <p className="mt-2 text-xs leading-relaxed text-nofx-text-muted">
                  {decision.reasoning}
                </p>
              ) : null}
            </div>
          ))}
        </div>
      ) : result.ai_response ? (
        <div>
          <div className="mb-2 text-xs text-nofx-text-muted">
            {text(
              language,
              '未能从 AI 回复中解析出结构化决策，原始回复如下：',
              'Could not parse structured decisions from the AI response; raw response below:'
            )}
          </div>
          <pre className="max-h-64 overflow-auto whitespace-pre-wrap break-words rounded-lg bg-nofx-bg-lighter p-3 font-mono text-xs text-nofx-text">
            {result.ai_response}
          </pre>
        </div>
      ) : null}

      <details className="mt-3">
        <summary className="cursor-pointer text-xs text-nofx-text-muted">
          {text(language, '查看本次试跑的系统提示词', 'View the system prompt used')}
        </summary>
        <pre className="mt-2 max-h-64 overflow-auto whitespace-pre-wrap break-words rounded-lg bg-nofx-bg-lighter p-3 font-mono text-xs text-nofx-text">
          {result.system_prompt}
        </pre>
      </details>
      <details className="mt-2">
        <summary className="cursor-pointer text-xs text-nofx-text-muted">
          {text(language, '查看本次试跑的用户提示词（实时行情上下文）', 'View the user prompt (live market context)')}
        </summary>
        <pre className="mt-2 max-h-64 overflow-auto whitespace-pre-wrap break-words rounded-lg bg-nofx-bg-lighter p-3 font-mono text-xs text-nofx-text">
          {result.user_prompt}
        </pre>
      </details>
    </div>
  )
}
