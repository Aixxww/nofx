import { useState } from 'react'
import { ChevronDown, ChevronRight, RotateCcw } from 'lucide-react'
import type { PromptSectionsConfig } from '../../types/strategy'

const text = (language: string, zh: string, en: string) =>
  language === 'zh' ? zh : en

type SectionKey = keyof PromptSectionsConfig

const SECTION_FIELDS: Array<{
  key: SectionKey
  zh: string
  en: string
  hintZh: string
  hintEn: string
}> = [
  {
    key: 'role_definition',
    zh: '角色定义',
    en: 'Role definition',
    hintZh: 'AI 的身份、市场范围与总体职责。',
    hintEn: "The AI's identity, market scope and overall mandate.",
  },
  {
    key: 'trading_frequency',
    zh: '交易频率',
    en: 'Trading frequency',
    hintZh: '决策周期、持仓时长与频率纪律。',
    hintEn: 'Decision cadence, holding horizon and frequency discipline.',
  },
  {
    key: 'entry_standards',
    zh: '入场标准',
    en: 'Entry standards',
    hintZh: '开仓前必须满足的证据与确认条件。',
    hintEn: 'Evidence and confirmations required before opening a position.',
  },
  {
    key: 'decision_process',
    zh: '决策流程',
    en: 'Decision process',
    hintZh: '分析顺序、输出结构与推理步骤。',
    hintEn: 'Analysis order, output structure and reasoning steps.',
  },
]

interface PromptSectionsEditorProps {
  sections?: PromptSectionsConfig
  onChange: (sections: PromptSectionsConfig) => void
  /** The strategy's prompt language (config.language). */
  promptLanguage: string
  onPromptLanguageChange: (language: 'zh' | 'en') => void
  language: string
}

/**
 * Editor for the four structured prompt sections the engine composes into
 * the system prompt (kernel.BuildSystemPrompt). An empty section means
 * "use the engine's built-in canonical text" — clearing a section is the
 * reset. The composed result can be verified with the preview-prompt
 * action in the validation panel below.
 */
export function PromptSectionsEditor({
  sections,
  onChange,
  promptLanguage,
  onPromptLanguageChange,
  language,
}: PromptSectionsEditorProps) {
  const [open, setOpen] = useState<Record<string, boolean>>({})
  const current: PromptSectionsConfig = sections || {}
  const customizedCount = SECTION_FIELDS.filter(
    (f) => (current[f.key] || '').trim() !== ''
  ).length

  const setSection = (key: SectionKey, value: string) => {
    onChange({ ...current, [key]: value })
  }

  return (
    <div className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
      <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
        <div className="text-sm font-semibold text-nofx-text">
          {text(language, '结构化提示词分段', 'Structured prompt sections')}
          {customizedCount > 0 ? (
            <span className="ml-2 rounded-full bg-nofx-gold/15 px-2 py-0.5 text-xs text-nofx-gold">
              {text(
                language,
                `已自定义 ${customizedCount}/4`,
                `${customizedCount}/4 customized`
              )}
            </span>
          ) : null}
        </div>
        <label className="flex items-center gap-2 text-xs text-nofx-text-muted">
          {text(language, '策略语言', 'Strategy language')}
          <select
            value={promptLanguage === 'zh' ? 'zh' : 'en'}
            onChange={(e) =>
              onPromptLanguageChange(e.target.value as 'zh' | 'en')
            }
            className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-2 py-1 text-xs text-nofx-text"
          >
            <option value="en">English</option>
            <option value="zh">中文</option>
          </select>
        </label>
      </div>
      <p className="mb-3 text-xs text-nofx-text-muted">
        {text(
          language,
          '这四段会被引擎逐字拼进系统提示词。留空的分段使用引擎内置规范文本；点分段右上角的重置即清空恢复内置。用下方「验证」面板的“预览提示词”可核对拼装结果。',
          'The engine composes these four sections verbatim into the system prompt. An empty section falls back to the built-in canonical text; the reset button clears a section back to that default. Verify the composed result with Preview Prompt in the validation panel below.'
        )}
      </p>
      {promptLanguage === 'zh' ? (
        <p className="mb-3 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs text-amber-600 dark:text-amber-400">
          {text(
            language,
            '注意：策略语言为中文时，引擎会整体忽略自定义分段与自定义提示词、改用内置英文规范段（既有引擎行为）。要使用这里的分段，请把策略语言切为 English。',
            'Note: with the strategy language set to Chinese, the engine ignores custom sections and the custom prompt entirely and uses its built-in English sections (existing engine behavior). Switch the strategy language to English to use these sections.'
          )}
        </p>
      ) : null}

      <div className="space-y-2">
        {SECTION_FIELDS.map((field) => {
          const value = current[field.key] || ''
          const customized = value.trim() !== ''
          const isOpen = !!open[field.key]
          return (
            <div
              key={field.key}
              className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg"
            >
              <div className="flex items-center justify-between gap-2 px-3 py-2">
                <button
                  type="button"
                  onClick={() =>
                    setOpen((prev) => ({ ...prev, [field.key]: !isOpen }))
                  }
                  className="flex items-center gap-2 text-sm text-nofx-text"
                >
                  {isOpen ? (
                    <ChevronDown className="h-4 w-4" />
                  ) : (
                    <ChevronRight className="h-4 w-4" />
                  )}
                  {text(language, field.zh, field.en)}
                  {customized ? (
                    <span className="rounded-full bg-nofx-gold/15 px-2 py-0.5 text-[11px] text-nofx-gold">
                      {text(language, '已自定义', 'Customized')}
                    </span>
                  ) : (
                    <span className="text-[11px] text-nofx-text-muted">
                      {text(language, '内置默认', 'Built-in default')}
                    </span>
                  )}
                </button>
                <div className="flex items-center gap-2">
                  <span className="text-[11px] text-nofx-text-muted">
                    {value.length} {text(language, '字符', 'chars')}
                  </span>
                  {customized ? (
                    <button
                      type="button"
                      onClick={() => setSection(field.key, '')}
                      className="flex items-center gap-1 rounded-md border border-[rgba(25,36,52,0.14)] px-2 py-1 text-[11px] text-nofx-text-muted hover:text-nofx-text"
                    >
                      <RotateCcw className="h-3 w-3" />
                      {text(language, '重置', 'Reset')}
                    </button>
                  ) : null}
                </div>
              </div>
              {isOpen ? (
                <div className="px-3 pb-3">
                  <p className="mb-2 text-xs text-nofx-text-muted">
                    {text(language, field.hintZh, field.hintEn)}
                  </p>
                  <textarea
                    value={value}
                    onChange={(e) => setSection(field.key, e.target.value)}
                    rows={7}
                    placeholder={text(
                      language,
                      '留空 = 使用引擎内置规范文本；在此输入将逐字替换该分段。',
                      'Leave empty to use the built-in canonical text; anything typed here replaces that section verbatim.'
                    )}
                    className="w-full rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-3 py-2 font-mono text-xs leading-relaxed text-nofx-text"
                  />
                </div>
              ) : null}
            </div>
          )
        })}
      </div>
    </div>
  )
}
