import type {
  Configuration,
  ConfigurationByKind,
  ConfigurationKind,
} from '../../api/types'

export interface ConfigurationKindMeta {
  kind: ConfigurationKind
  translationKey: string
}

// CONFIGURATION_GROUPS orders the kinds as the sidebar and overview show them.
export const CONFIGURATION_GROUPS: { group: 'assistant' | 'system'; items: ConfigurationKindMeta[] }[] = [
  {
    group: 'assistant',
    items: [
      { kind: 'identities', translationKey: 'configuration.kinds.identities' },
      { kind: 'impressions', translationKey: 'configuration.kinds.impressions' },
      { kind: 'tool-groups', translationKey: 'configuration.kinds.toolGroups' },
      { kind: 'concierges', translationKey: 'configuration.kinds.concierges' },
      { kind: 'workflows', translationKey: 'configuration.kinds.workflows' },
      { kind: 'jobs', translationKey: 'configuration.kinds.jobs' },
    ],
  },
  {
    group: 'system',
    items: [
      { kind: 'claude-code-profiles', translationKey: 'configuration.kinds.claudeCodeProfiles' },
      { kind: 'llm-providers', translationKey: 'configuration.kinds.llmProviders' },
      { kind: 'constants', translationKey: 'configuration.kinds.constants' },
    ],
  },
]

export const CONFIGURATION_META = CONFIGURATION_GROUPS.flatMap(({ items }) => items)

export const getConfigurationMeta = (kind: ConfigurationKind) =>
  CONFIGURATION_META.find(item => item.kind === kind) ?? CONFIGURATION_META[0]

export function createEmptyConfiguration<K extends ConfigurationKind>(kind: K): ConfigurationByKind[K] {
  const values: ConfigurationByKind = {
    identities: {
      name: '', description: '', preferred_model: '', reasoning_effort: 'none',
      context_window_tokens: 0, max_tokens: 0, temperature: null, top_p: null,
      system_prompt: '', injected_messages: [],
    },
    impressions: { name: '', description: '', enabled: true, messages: [] },
    'tool-groups': { name: '', tools: [] },
    concierges: { name: '', nickname: '', description: '', identity: '', impressions: [], tool_groups: [], default_tool_groups: [], plugins: [], default_plugins: [], available_projects: [] },
    workflows: { name: '', description: '', concierge: '', input_schema: {}, output_schema: {}, steps: [] },
    jobs: { name: '', title: '', description: '', goal: '', workflows: [], trigger: 'false', max_executions_per_day: 1 },
    constants: { name: '', value: '' },
    'llm-providers': { name: '', description: '', enabled: false, protocol: 'anthropic', base_url: '', api_key_env: '', workspace: '', models: [], default_model: '' },
    'claude-code-profiles': { name: '', description: '', settings_path: '', default_model: '', models: [], is_default: false },
  }
  return structuredClone(values[kind])
}

/** Copies a record for a new one. The copy starts inactive, because saving an active provider or default profile deactivates the original. */
export function duplicateConfiguration(kind: ConfigurationKind, value: Configuration): Configuration {
  const copy = { ...structuredClone(value), name: '' }
  if (kind === 'llm-providers') return { ...copy, enabled: false } as Configuration
  if (kind === 'claude-code-profiles') return { ...copy, is_default: false } as Configuration
  return copy as Configuration
}

export interface TranslationDescriptor {
  key?: string
  text?: string
  values?: Record<string, string | number>
}

const PROMPT_PLACEHOLDER = /\{\{([^{}]*)\}\}/g
const PROMPT_VARIABLE = /^[A-Za-z_][A-Za-z0-9_]*$/

function validatePromptTemplates(contents: string[], constants?: string[]): TranslationDescriptor | null {
  const missing = new Set<string>()
  const invalid = new Set<string>()
  for (const content of contents) {
    for (const match of content.matchAll(PROMPT_PLACEHOLDER)) {
      const name = match[1]
      if (!PROMPT_VARIABLE.test(name)) invalid.add(match[0])
      else if (constants != null && !constants.includes(name)) missing.add(name)
    }
  }
  if (invalid.size > 0) return { key: 'configuration.validation.promptPlaceholdersInvalid', values: { names: [...invalid].join(', ') } }
  if (missing.size > 0) return { key: 'configuration.validation.promptConstantsMissing', values: { names: [...missing].join(', ') } }
  return null
}

export function findUndefinedPromptVariables(contents: string[], constants: string[]): string[] {
  const missing = new Set<string>()
  for (const content of contents) {
    for (const match of content.matchAll(PROMPT_PLACEHOLDER)) {
      const name = match[1]
      if (PROMPT_VARIABLE.test(name) && !constants.includes(name)) missing.add(name)
    }
  }
  return [...missing]
}

export function configurationSummary(kind: ConfigurationKind, value: Configuration): TranslationDescriptor | null {
  switch (kind) {
    case 'identities': {
      const identity = value as ConfigurationByKind['identities']
      return identity.description || identity.preferred_model ? { text: identity.description || identity.preferred_model } : { key: 'configuration.summary.systemIdentity' }
    }
    case 'impressions': {
      const impression = value as ConfigurationByKind['impressions']
      return impression.description ? { text: impression.description } : { key: 'configuration.summary.messages', values: { count: impression.messages.length } }
    }
    case 'tool-groups':
      return { key: 'configuration.summary.tools', values: { count: (value as ConfigurationByKind['tool-groups']).tools.length } }
    case 'concierges':
      return { key: 'configuration.summary.concierge', values: { identity: (value as ConfigurationByKind['concierges']).identity || '__not_configured__' } }
    case 'workflows': {
      const workflow = value as ConfigurationByKind['workflows']
      return workflow.description ? { text: workflow.description } : { key: 'configuration.summary.steps', values: { count: workflow.steps.length } }
    }
    case 'jobs': {
      const job = value as ConfigurationByKind['jobs']
      return job.title || job.description ? { text: job.title || job.description } : { key: 'configuration.summary.workflows', values: { count: job.workflows.length } }
    }
    case 'llm-providers': {
      const provider = value as ConfigurationByKind['llm-providers']
      return { key: provider.enabled ? 'configuration.summary.providerEnabled' : 'configuration.summary.providerDisabled', values: { protocol: provider.protocol } }
    }
    case 'claude-code-profiles': {
      const profile = value as ConfigurationByKind['claude-code-profiles']
      if (profile.is_default) return { key: 'configuration.summary.defaultProfile' }
      return { text: profile.description || profile.default_model || profile.settings_path }
    }
    case 'constants':
      return { text: (value as ConfigurationByKind['constants']).value }
  }
}

export function validateConfiguration(kind: ConfigurationKind, value: Configuration, constants: string[] = []): Record<string, TranslationDescriptor> {
  const errors: Record<string, TranslationDescriptor> = {}
  if (!value.name.trim()) errors.name = { key: 'configuration.validation.nameRequired' }

  if (kind === 'constants' && value.name && !PROMPT_VARIABLE.test(value.name)) errors.name = { key: 'configuration.validation.constantNameInvalid' }

  if ('nickname' in value && Array.from(value.nickname).length > 20) errors.nickname = { key: 'configuration.validation.nicknameTooLong' }

	if (kind === 'identities') {
		const identity = value as ConfigurationByKind['identities']
    const systemPromptError = validatePromptTemplates([identity.system_prompt])
    if (systemPromptError) errors.systemPrompt = systemPromptError
    const messagesError = validatePromptTemplates(identity.injected_messages.map(message => message.content))
    if (messagesError) errors.injectedMessages = messagesError
  }
	if (kind === 'impressions') {
		const impression = value as ConfigurationByKind['impressions']
    const messagesError = validatePromptTemplates(impression.messages.map(message => message.content), constants)
    if (messagesError) errors.messages = messagesError
  }
  if (kind === 'llm-providers') {
    const provider = value as ConfigurationByKind['llm-providers']
    const baseURL = provider.base_url.trim()
    if (baseURL ? !/^https?:\/\/[^\s/?#@]+[^\s?#@]*$/i.test(baseURL) : provider.protocol !== 'deepseek') errors.baseURL = { key: 'configuration.validation.baseURLInvalid' }
    else if (provider.protocol === 'deepseek' && /\/v1\/*$/.test(baseURL)) errors.baseURL = { key: 'configuration.validation.deepseekBaseURLInvalid' }
    else if (provider.protocol === 'anthropic' && /\/v1\/*$/.test(baseURL)) errors.baseURL = { key: 'configuration.validation.anthropicBaseURLInvalid' }
    const apiKeyEnv = provider.api_key_env.trim()
    if (apiKeyEnv ? !/^HEPHAESTUS_([A-Z0-9_]+_)?API_KEY$/.test(apiKeyEnv) : provider.protocol === 'deepseek') errors.apiKeyEnv = { key: 'configuration.validation.apiKeyEnvInvalid' }
  }
  if (kind === 'claude-code-profiles') {
    const profile = value as ConfigurationByKind['claude-code-profiles']
    const defaultModel = profile.default_model.trim()
    if (defaultModel && profile.models.length > 0 && !profile.models.includes(defaultModel)) errors.defaultModel = { key: 'configuration.validation.defaultModelNotListed' }
  }
  return errors
}
