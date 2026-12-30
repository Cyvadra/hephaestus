import { describe, expect, it } from 'vitest'
import { CONFIGURATION_KINDS } from '../../api/types'
import { CONFIGURATION_META, createEmptyConfiguration, duplicateConfiguration, validateConfiguration } from './model'

describe('system settings', () => {
  it('lists every kind exactly once', () => {
    expect(CONFIGURATION_META.map(item => item.kind).sort()).toEqual([...CONFIGURATION_KINDS].sort())
  })

  it('validates provider address and key variable', () => {
    const provider = { ...createEmptyConfiguration('llm-providers'), name: 'p', base_url: 'https://api.anthropic.com', api_key_env: 'HEPHAESTUS_ANTHROPIC_API_KEY' }
    expect(validateConfiguration('llm-providers', provider)).toEqual({})
    expect(validateConfiguration('llm-providers', { ...provider, api_key_env: 'HEPHAESTUS_JWT_SECRET' })).toHaveProperty('apiKeyEnv')
    expect(validateConfiguration('llm-providers', { ...provider, base_url: '' })).toHaveProperty('baseURL')
    expect(validateConfiguration('llm-providers', { ...provider, protocol: 'deepseek', base_url: '' })).toEqual({})
    expect(validateConfiguration('llm-providers', { ...provider, protocol: 'deepseek', base_url: 'https://api.deepseek.com/v1/' })).toHaveProperty('baseURL')
  })

  it('rejects an anthropic address ending in /v1', () => {
    const provider = { ...createEmptyConfiguration('llm-providers'), name: 'p', base_url: 'https://api.anthropic.com/v1/' }
    expect(validateConfiguration('llm-providers', provider)).toHaveProperty('baseURL')
    expect(validateConfiguration('llm-providers', { ...provider, protocol: 'openai' })).toEqual({})
  })

  it('duplicates active records as inactive', () => {
    const provider = { ...createEmptyConfiguration('llm-providers'), name: 'p', enabled: true, base_url: 'https://a.example' }
    expect(duplicateConfiguration('llm-providers', provider)).toEqual({ ...provider, name: '', enabled: false })
    const profile = { ...createEmptyConfiguration('claude-code-profiles'), name: 'p', is_default: true }
    expect(duplicateConfiguration('claude-code-profiles', profile)).toEqual({ ...profile, name: '', is_default: false })
    const impression = { ...createEmptyConfiguration('impressions'), name: 'i' }
    expect(duplicateConfiguration('impressions', impression)).toEqual({ ...impression, name: '' })
  })

  it('requires the default model to be listed', () => {
    const profile = { ...createEmptyConfiguration('claude-code-profiles'), name: 'p', default_model: 'a', models: ['b'] }
    expect(validateConfiguration('claude-code-profiles', profile)).toHaveProperty('defaultModel')
  })
})
