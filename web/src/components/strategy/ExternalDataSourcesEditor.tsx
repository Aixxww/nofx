import { useEffect, useRef, useState } from 'react'
import { Plus, Trash2 } from 'lucide-react'
import type { ExternalDataSource } from '../../types/strategy'

const text = (language: string, zh: string, en: string) =>
  language === 'zh' ? zh : en

/** Display sentinel for secret header values. Never emitted as data: on
 * save, a field still showing the sentinel (or cleared after focus)
 * restores the originally loaded value. */
const SECRET_MASK = '••••••••'

const SECRET_HEADER_RE = /authorization|api[-_]?key|token|secret|password|passwd|bearer|cookie/i

export function isSecretHeaderName(name: string): boolean {
  return SECRET_HEADER_RE.test(name)
}

interface HeaderRow {
  rowId: number
  key: string
  value: string
}

interface DraftSource {
  id: number
  name: string
  type: string
  url: string
  method: string
  data_path: string
  refresh_secs: number
  disabled: boolean
  headers: HeaderRow[]
}

interface ExternalDataSourcesEditorProps {
  /** Sources as loaded from the strategy config. Read once at mount —
   * the parent remounts this editor (via key) when another strategy is
   * selected. */
  initialSources?: ExternalDataSource[]
  onChange: (sources: ExternalDataSource[]) => void
  language: string
}

let nextDraftId = 1

function toDraft(source: ExternalDataSource, originals: Map<number, string>): DraftSource {
  const id = nextDraftId++
  const headers: HeaderRow[] = Object.entries(source.headers || {}).map(
    ([key, value]) => {
      const rowId = nextDraftId++
      if (isSecretHeaderName(key)) {
        // Keyed by the stable row id, so renaming the header later still
        // restores the right value.
        originals.set(rowId, value)
        return { rowId, key, value: SECRET_MASK }
      }
      return { rowId, key, value }
    }
  )
  return {
    id,
    name: source.name || '',
    type: source.type || 'api',
    url: source.url || '',
    method: source.method || 'GET',
    data_path: source.data_path || '',
    refresh_secs: source.refresh_secs || 0,
    disabled: !!source.disabled,
    headers,
  }
}

/**
 * Structured editor for indicators.external_data_sources. The engine
 * fetches each enabled source into the decision context on every cycle.
 *
 * SECURITY: header values for credential-like names (Authorization,
 * X-Api-Key, tokens, secrets…) are masked on load following the codebase's
 * safe-display pattern. The real value is held outside the rendered inputs
 * and is re-emitted untouched on save unless the user actually replaces it,
 * so secrets never round-trip through the DOM in clear text.
 */
export function ExternalDataSourcesEditor({
  initialSources,
  onChange,
  language,
}: ExternalDataSourcesEditorProps) {
  const originalsRef = useRef<Map<number, string>>(new Map())
  const [drafts, setDrafts] = useState<DraftSource[]>(() =>
    (initialSources || []).map((s) => toDraft(s, originalsRef.current))
  )
  const onChangeRef = useRef(onChange)
  onChangeRef.current = onChange
  const firstRender = useRef(true)

  // Emit the reconstructed sources on every edit (not on mount: the loaded
  // config is already the source of truth until the user changes it).
  useEffect(() => {
    if (firstRender.current) {
      firstRender.current = false
      return
    }
    const sources: ExternalDataSource[] = drafts.map((d) => {
      const headers: Record<string, string> = {}
      for (const row of d.headers) {
        const key = row.key.trim()
        if (!key) continue
        let value = row.value
        if (value === SECRET_MASK || (isSecretHeaderName(key) && value === '')) {
          // Untouched (or focused-then-cleared) secret: restore the loaded
          // value instead of emitting the mask or an empty string.
          value = originalsRef.current.get(row.rowId) ?? value
          if (value === SECRET_MASK) value = ''
        }
        headers[key] = value
      }
      return {
        name: d.name,
        type: (d.type === 'webhook' ? 'webhook' : 'api') as ExternalDataSource['type'],
        url: d.url,
        method: d.method,
        headers,
        data_path: d.data_path || undefined,
        refresh_secs: d.refresh_secs || undefined,
        disabled: d.disabled || undefined,
      }
    })
    onChangeRef.current(sources)
  }, [drafts])

  const patchDraft = (id: number, patch: Partial<DraftSource>) =>
    setDrafts((prev) => prev.map((d) => (d.id === id ? { ...d, ...patch } : d)))

  const patchHeader = (id: number, idx: number, patch: Partial<HeaderRow>) =>
    setDrafts((prev) =>
      prev.map((d) =>
        d.id === id
          ? {
              ...d,
              headers: d.headers.map((h, i) => (i === idx ? { ...h, ...patch } : h)),
            }
          : d
      )
    )

  const addSource = () =>
    setDrafts((prev) => [
      ...prev,
      {
        id: nextDraftId++,
        name: '',
        type: 'api',
        url: '',
        method: 'GET',
        data_path: '',
        refresh_secs: 0,
        disabled: false,
        headers: [],
      },
    ])

  const validate = (d: DraftSource): string[] => {
    const errors: string[] = []
    if (!d.name.trim()) errors.push(text(language, '名称不能为空', 'Name is required'))
    if (!d.url.trim()) {
      errors.push(text(language, 'URL 不能为空', 'URL is required'))
    } else {
      try {
        const u = new URL(d.url)
        if (u.protocol !== 'http:' && u.protocol !== 'https:') {
          errors.push(text(language, 'URL 必须以 http:// 或 https:// 开头', 'URL must start with http:// or https://'))
        }
      } catch {
        errors.push(text(language, 'URL 格式无效', 'URL is not valid'))
      }
    }
    if (!Number.isFinite(d.refresh_secs) || d.refresh_secs < 0) {
      errors.push(text(language, '刷新间隔不能为负数', 'Refresh interval cannot be negative'))
    }
    const seen = new Set<string>()
    for (const h of d.headers) {
      const k = h.key.trim()
      if (k && seen.has(k)) {
        errors.push(text(language, `请求头 ${k} 重复`, `Duplicate header ${k}`))
      }
      seen.add(k)
    }
    return errors
  }

  const inputCls =
    'rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg px-2 py-1.5 text-xs text-nofx-text'
  const labelCls = 'mb-1 block text-[11px] text-nofx-text-muted'

  return (
    <div className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg-lighter p-4">
      <div className="mb-2 flex items-center justify-between gap-2">
        <div className="text-sm font-semibold text-nofx-text">
          {text(language, '外部数据源', 'External data sources')}
        </div>
        <button
          type="button"
          onClick={addSource}
          className="flex items-center gap-1 rounded-md border border-[rgba(25,36,52,0.14)] px-2 py-1 text-xs text-nofx-text hover:bg-nofx-bg"
        >
          <Plus className="h-3 w-3" />
          {text(language, '添加数据源', 'Add source')}
        </button>
      </div>
      <p className="mb-3 text-xs text-nofx-text-muted">
        {text(
          language,
          '每个启用的数据源会在每轮决策时被抓取并注入 AI 上下文（按名称引用）。带凭据的请求头（Authorization、Api-Key 等）加载时会被掩码显示，未修改则按原值保存，不会明文回显。',
          'Each enabled source is fetched into the AI decision context every cycle (referenced by name). Credential headers (Authorization, Api-Key, …) are masked on load and saved back unchanged unless you replace them — they are never echoed in clear text.'
        )}
      </p>

      {drafts.length === 0 ? (
        <p className="text-xs text-nofx-text-muted">
          {text(language, '尚未配置外部数据源。', 'No external data sources configured.')}
        </p>
      ) : null}

      <div className="space-y-3">
        {drafts.map((d) => {
          const errors = validate(d)
          return (
            <div
              key={d.id}
              className="rounded-lg border border-[rgba(25,36,52,0.14)] bg-nofx-bg p-3"
            >
              <div className="mb-3 flex items-center justify-between gap-2">
                <label className="flex cursor-pointer items-center gap-2 text-xs text-nofx-text">
                  <input
                    type="checkbox"
                    checked={!d.disabled}
                    onChange={(e) => patchDraft(d.id, { disabled: !e.target.checked })}
                  />
                  {text(language, '启用', 'Enabled')}
                </label>
                <button
                  type="button"
                  onClick={() => setDrafts((prev) => prev.filter((x) => x.id !== d.id))}
                  className="flex items-center gap-1 rounded-md border border-[rgba(25,36,52,0.14)] px-2 py-1 text-[11px] text-red-500 hover:bg-red-500/10"
                >
                  <Trash2 className="h-3 w-3" />
                  {text(language, '删除', 'Remove')}
                </button>
              </div>

              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <div>
                  <label className={labelCls}>{text(language, '名称', 'Name')}</label>
                  <input
                    value={d.name}
                    onChange={(e) => patchDraft(d.id, { name: e.target.value })}
                    placeholder="fear_greed_index"
                    className={`${inputCls} w-full`}
                  />
                </div>
                <div className="grid grid-cols-2 gap-2">
                  <div>
                    <label className={labelCls}>{text(language, '类型', 'Type')}</label>
                    <select
                      value={d.type}
                      onChange={(e) => patchDraft(d.id, { type: e.target.value })}
                      className={`${inputCls} w-full`}
                    >
                      <option value="api">api</option>
                      <option value="webhook">webhook</option>
                    </select>
                  </div>
                  <div>
                    <label className={labelCls}>{text(language, '方法', 'Method')}</label>
                    <select
                      value={d.method}
                      onChange={(e) => patchDraft(d.id, { method: e.target.value })}
                      className={`${inputCls} w-full`}
                    >
                      {['GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'HEAD'].map((m) => (
                        <option key={m} value={m}>
                          {m}
                        </option>
                      ))}
                    </select>
                  </div>
                </div>
                <div className="sm:col-span-2">
                  <label className={labelCls}>URL</label>
                  <input
                    value={d.url}
                    onChange={(e) => patchDraft(d.id, { url: e.target.value })}
                    placeholder="https://api.example.com/v1/data"
                    className={`${inputCls} w-full font-mono`}
                  />
                </div>
                <div>
                  <label className={labelCls}>
                    {text(language, '数据路径（JSON 路径，可选）', 'Data path (JSON path, optional)')}
                  </label>
                  <input
                    value={d.data_path}
                    onChange={(e) => patchDraft(d.id, { data_path: e.target.value })}
                    placeholder="data.result"
                    className={`${inputCls} w-full font-mono`}
                  />
                </div>
                <div>
                  <label className={labelCls}>
                    {text(language, '刷新/超时秒数（0 = 默认 30）', 'Refresh/timeout seconds (0 = 30 default)')}
                  </label>
                  <input
                    type="number"
                    min={0}
                    value={d.refresh_secs}
                    onChange={(e) =>
                      patchDraft(d.id, { refresh_secs: Number(e.target.value) })
                    }
                    className={`${inputCls} w-full`}
                  />
                </div>
              </div>

              <div className="mt-3">
                <div className="mb-1 flex items-center justify-between">
                  <span className={labelCls}>{text(language, '请求头', 'Headers')}</span>
                  <button
                    type="button"
                    onClick={() =>
                      patchDraft(d.id, {
                        headers: [
                          ...d.headers,
                          { rowId: nextDraftId++, key: '', value: '' },
                        ],
                      })
                    }
                    className="flex items-center gap-1 text-[11px] text-nofx-gold hover:underline"
                  >
                    <Plus className="h-3 w-3" />
                    {text(language, '添加请求头', 'Add header')}
                  </button>
                </div>
                <div className="space-y-1.5">
                  {d.headers.map((h, idx) => {
                    const secret = isSecretHeaderName(h.key)
                    return (
                      <div key={h.rowId} className="flex items-center gap-2">
                        <input
                          value={h.key}
                          onChange={(e) => patchHeader(d.id, idx, { key: e.target.value })}
                          placeholder="Authorization"
                          className={`${inputCls} w-2/5 font-mono`}
                        />
                        <input
                          value={h.value}
                          type={secret ? 'password' : 'text'}
                          autoComplete="off"
                          onFocus={() => {
                            // Focusing a masked secret clears the sentinel so
                            // the user types a replacement; clearing without
                            // typing keeps the stored value on save.
                            if (secret && h.value === SECRET_MASK) {
                              patchHeader(d.id, idx, { value: '' })
                            }
                          }}
                          onChange={(e) => patchHeader(d.id, idx, { value: e.target.value })}
                          placeholder={secret ? SECRET_MASK : 'value'}
                          className={`${inputCls} w-full font-mono`}
                        />
                        <button
                          type="button"
                          onClick={() =>
                            patchDraft(d.id, {
                              headers: d.headers.filter((_, i) => i !== idx),
                            })
                          }
                          className="rounded-md border border-[rgba(25,36,52,0.14)] p-1.5 text-red-500 hover:bg-red-500/10"
                        >
                          <Trash2 className="h-3 w-3" />
                        </button>
                      </div>
                    )
                  })}
                </div>
              </div>

              {errors.length > 0 ? (
                <div className="mt-2 text-xs text-red-500">
                  {errors.map((e) => (
                    <div key={e}>• {e}</div>
                  ))}
                </div>
              ) : null}
            </div>
          )
        })}
      </div>
    </div>
  )
}
