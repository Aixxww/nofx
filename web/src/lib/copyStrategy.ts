/**
 * Pure helpers for copying/duplicating a strategy from the My Strategies list.
 *
 * Naming convention matches StrategyStudioPage's import deduplication and
 * backend market clone convention:
 *   - zh: "<name>（副本）", deduplicated as "<name>（副本） 2", "<name>（副本） 3", ...
 *   - en / other locales: "<name> (copy)", deduplicated as "<name> (copy) 2", ...
 *
 * Config fidelity rule: the source config (fetched via owner GET /api/strategies/:id)
 * is deep-cloned verbatim without passing through simplifyConfig/defaultCoinSource,
 * so backend-only fields (multi-route, P42-P47, funnel, external data-source headers)
 * survive intact. Only publish_config is reset to { is_public: false, config_visible: false }
 * so copying a published strategy starts private and hidden (aligned with P32/#33).
 */
import type { Strategy, StrategyConfig } from '../types/strategy'

export interface CopyStrategyPayload {
  name: string
  description: string
  config: StrategyConfig
}

export function copyNameSuffix(language: string): string {
  return language === 'zh' ? '（副本）' : ' (copy)'
}

export function buildCopyStrategyName(
  sourceName: string | null | undefined,
  existingNames: Iterable<string>,
  language: string
): string {
  const fallback = language === 'zh' ? '未命名策略' : 'Untitled strategy'
  const base = (sourceName || '').trim() || fallback
  const suffix = copyNameSuffix(language)
  const taken = new Set<string>()
  for (const existing of existingNames) {
    if (typeof existing === 'string') {
      taken.add(existing.trim())
    }
  }

  let candidate = `${base}${suffix}`
  let counter = 2
  while (taken.has(candidate)) {
    candidate = `${base}${suffix} ${counter}`
    counter += 1
  }
  return candidate
}

export function cloneStrategyConfigForCopy(
  config: StrategyConfig | null | undefined
): StrategyConfig {
  const cloned: StrategyConfig = config
    ? (JSON.parse(JSON.stringify(config)) as StrategyConfig)
    : { strategy_type: 'ai_trading' }
  return {
    ...cloned,
    publish_config: {
      is_public: false,
      config_visible: false,
    },
  }
}

export function buildCopyStrategyPayload(
  source: Pick<Strategy, 'name' | 'description' | 'config'>,
  existingNames: Iterable<string>,
  language: string
): CopyStrategyPayload {
  return {
    name: buildCopyStrategyName(source.name, existingNames, language),
    description: source.description || '',
    config: cloneStrategyConfigForCopy(source.config),
  }
}
