import { describe, expect, it } from 'vitest'
import { AI_PROVIDER_CONFIG } from './model-constants'

describe('AI provider configuration', () => {
  it('covers the 8 direct providers plus custom, mirroring the backend table', () => {
    expect(Object.keys(AI_PROVIDER_CONFIG).sort()).toEqual(
      [
        'claude',
        'custom',
        'deepseek',
        'gemini',
        'grok',
        'kimi',
        'minimax',
        'openai',
        'qwen',
      ].sort()
    )
    expect(AI_PROVIDER_CONFIG.deepseek.defaultModel).toBe('deepseek-chat')
    expect(AI_PROVIDER_CONFIG.openai.defaultModel).toBe('gpt-5.4')
    expect(AI_PROVIDER_CONFIG.claude.defaultModel).toBe('claude-opus-4-6')
    expect(AI_PROVIDER_CONFIG.qwen.defaultModel).toBe('qwen3-max')
    expect(AI_PROVIDER_CONFIG.gemini.defaultModel).toBe('gemini-3.1-pro')
    expect(AI_PROVIDER_CONFIG.grok.defaultModel).toBe('grok-3-latest')
    expect(AI_PROVIDER_CONFIG.kimi.defaultModel).toBe('moonshot-v1-auto')
    expect(AI_PROVIDER_CONFIG.minimax.defaultModel).toBe('MiniMax-M2.7')
  })

  it('has no paid-gateway provider', () => {
    expect(AI_PROVIDER_CONFIG.claw402).toBeUndefined()
    for (const cfg of Object.values(AI_PROVIDER_CONFIG)) {
      expect(cfg.apiUrl).not.toContain('claw402')
    }
  })
})
