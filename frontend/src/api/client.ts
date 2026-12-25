import type { ChatRun, ChatRunKind, ConfigurationByKind, ConfigurationCatalog, ConfigurationKind, ConfigurationMessage, ConciergeItem, GenerationOptions, HistoryResponse, JobRun, JobRunDetail, MessageSearchResult, Project, SendMessageResponse, Session, SessionGoal, SteeringMode, SteeringResponse, SubagentRunDetail, SummarizeDirection, WorkflowRun, WorkflowRunDetail } from './types'
import { authFetch } from './auth'

const BASE = '/api/v1'

export const attachmentDownloadURL = (sessionId: number, attachmentId: number) =>
  `${BASE}/sessions/${sessionId}/attachments/${attachmentId}/download`

export async function downloadAttachment(sessionId: number, attachmentId: number, filename: string) {
  const response = await authFetch(attachmentDownloadURL(sessionId, attachmentId))
  if (!response.ok) throw new Error(response.statusText || 'Attachment download failed')
  const url = URL.createObjectURL(await response.blob())
  const link = document.createElement('a')
  link.href = url
  link.download = filename
  link.click()
  URL.revokeObjectURL(url)
}

/** A response that reports a failure, as opposed to a request without an answer. */
export class ApiError extends Error {
  status: number

  constructor(message: string, status: number) {
    super(message)
    this.status = status
  }
}

/** Whether the server refused the request, so that it had no effect. */
export const isRejection = (cause: unknown) => cause instanceof ApiError && cause.status >= 400 && cause.status < 500

/** Throws the server's `{ error }` message (or status text) for a failed response. */
export async function ensureOk(res: Response): Promise<Response> {
  if (res.ok) return res
  const body = await res.json().catch(() => ({ error: res.statusText }))
  throw new ApiError(body.error ?? res.statusText, res.status)
}

async function fetchJSON<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await ensureOk(await authFetch(url, init))
  if (res.status === 204 || res.headers.get('Content-Length') === '0') return undefined as T
  return res.json()
}

export const listSessions = (project?: string, signal?: AbortSignal) => {
  const query = project ? `?project=${encodeURIComponent(project)}` : ''
  return fetchJSON<Session[]>(`${BASE}/sessions${query}`, { signal })
}

export const searchSessions = (project: string, q: string, signal?: AbortSignal) => {
  const params = new URLSearchParams({ project, q })
  return fetchJSON<Session[]>(`${BASE}/search/sessions?${params.toString()}`, { signal })
}

export const searchMessages = (project: string, q: string, limit = 20, offset = 0, signal?: AbortSignal) => {
  const params = new URLSearchParams({ project, q })
  if (limit !== 20) params.set('limit', String(limit))
  if (offset > 0) params.set('offset', String(offset))
  return fetchJSON<MessageSearchResult[]>(`${BASE}/search/messages?${params.toString()}`, { signal })
}

export const listProjects = () =>
  fetchJSON<Project[]>(`${BASE}/projects`)

export const createProject = (name: string, description: string) =>
  fetchJSON<Project>(`${BASE}/projects`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ name, description }),
  })

export const deleteProject = (name: string, deleteDirectory = false) =>
  fetchJSON<void>(`${BASE}/projects/${encodeURIComponent(name)}`, {
    method: 'DELETE',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ delete_directory: deleteDirectory }),
  })

export const listConcierges = (project?: string) => {
  const query = project ? `?project=${encodeURIComponent(project)}` : ''
  return fetchJSON<ConciergeItem[]>(`${BASE}/concierges${query}`)
}

export const createSession = (concierge: string, project: string, toolGroups: string[], plugins: string[], autoApprove = false) =>
  fetchJSON<Session>(`${BASE}/sessions`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ concierge, project, tool_groups: toolGroups, plugins, auto_approve: autoApprove }),
  })

export const forkSessionAtMessage = (sessionId: number, messageId: number) =>
  fetchJSON<Session>(`${BASE}/sessions/${sessionId}/messages/${messageId}/fork`, { method: 'POST' })

export const updateSession = (sessionId: number, changes: { title?: string; archived?: boolean; pinned?: boolean; reasoningEffort?: string; enableWebSearch?: boolean }) =>
  fetchJSON<Session>(`${BASE}/sessions/${sessionId}`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      title: changes.title,
      archived: changes.archived,
      pinned: changes.pinned,
      reasoning_effort: changes.reasoningEffort,
      enable_web_search: changes.enableWebSearch,
    }),
  })

export const deleteSession = (sessionId: number) =>
  fetchJSON<void>(`${BASE}/sessions/${sessionId}`, { method: 'DELETE' })

/** Executes a slash command in the session without starting a chat run. */
export const sendCommand = (sessionId: number, text: string) =>
  fetchJSON<SendMessageResponse>(`${BASE}/sessions/${sessionId}/messages`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ text }),
  })

export const getCommandHelp = () =>
  fetchJSON<{ help: string }>(`${BASE}/commands/help`)

/** Summaries are those of the branch ending at leafId, or of the active branch. */
export const getHistory = (sessionId: number, signal?: AbortSignal, leafId?: number | null) =>
  fetchJSON<HistoryResponse>(`${BASE}/sessions/${sessionId}/history${leafId == null ? '' : `?active_leaf_message_id=${leafId}`}`, { signal })

export const getSubagentRun = (runId: number, signal?: AbortSignal) =>
  fetchJSON<SubagentRunDetail>(`${BASE}/subagent-runs/${runId}`, { signal })

/** Stops a subagent run; its partial output is kept on the run. */
export const cancelSubagentRun = (runId: number) =>
  fetchJSON<{ status: string }>(`${BASE}/subagent-runs/${runId}/cancel`, { method: 'POST' })

export const getActiveChatRun = async (sessionId: number, signal?: AbortSignal): Promise<ChatRun | null> => {
  const res = await authFetch(`${BASE}/sessions/${sessionId}/chat-run`, { signal })
  // Only this endpoint's explicit absence response is an idle session.
  if (res.status === 404) {
    const body = await res.clone().json().catch(() => null)
    if (body?.error === 'no active chat run') return null
  }
  await ensureOk(res)
  return res.json() as Promise<ChatRun>
}

export const getSteering = async (sessionId: number): Promise<SteeringResponse | null> => {
  const res = await authFetch(`${BASE}/sessions/${sessionId}/chat-run/steering`)
  // 204 means a run is active with nothing queued; 404 means no run is active.
  if (res.status === 204 || res.status === 404) return null
  await ensureOk(res)
  return res.json() as Promise<SteeringResponse>
}

export const putSteering = (sessionId: number, text: string, mode: SteeringMode) =>
  fetchJSON<SteeringResponse>(`${BASE}/sessions/${sessionId}/chat-run/steering`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ text, mode }),
  })

export const cancelSteering = (sessionId: number) =>
  fetchJSON<SteeringResponse>(`${BASE}/sessions/${sessionId}/chat-run/steering`, { method: 'DELETE' })

export const startChatRun = (sessionId: number, kind: ChatRunKind, text: string, options: GenerationOptions, messageId?: number, activeLeafMessageId?: number | null) =>
  fetchJSON<ChatRun | SendMessageResponse>(`${BASE}/sessions/${sessionId}/chat-runs`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      kind,
      text,
      message_id: messageId,
      options: {
        reasoning_effort: options.reasoningEffort,
        disabled_tools: options.webSearch ? [] : ['web_search', 'web_fetch'],
        ...(activeLeafMessageId === null ? { select_root: true } : {}),
        ...(activeLeafMessageId === undefined || activeLeafMessageId === null ? {} : { active_leaf_message_id: activeLeafMessageId }),
      },
    }),
  })

export const startChatRunWithFiles = (sessionId: number, text: string, files: File[], options: GenerationOptions, activeLeafMessageId?: number | null) => {
  const form = new FormData()
  form.set('text', text)
  if (activeLeafMessageId === null) form.set('select_root', 'true')
  else if (activeLeafMessageId !== undefined) form.set('active_leaf_message_id', String(activeLeafMessageId))
  form.set('reasoning_effort', options.reasoningEffort)
  ;(options.webSearch ? [] : ['web_search', 'web_fetch']).forEach(tool => form.append('disabled_tools', tool))
  files.forEach(file => form.append('files', file))
  return fetchJSON<ChatRun>(`${BASE}/sessions/${sessionId}/chat-runs`, { method: 'POST', body: form })
}

export const cancelChatRun = (runId: number) =>
  fetchJSON<{ status: string }>(`${BASE}/chat-runs/${runId}/cancel`, { method: 'POST' })

export const cancelActiveChatRun = (sessionId: number) =>
  fetchJSON<{ status: string }>(`${BASE}/sessions/${sessionId}/chat-runs/cancel`, { method: 'POST' })

export const editAssistantMessage = (
  sessionId: number,
  messageId: number,
  activeLeafMessageId: number,
  content: string,
) =>
  fetchJSON<SendMessageResponse>(`${BASE}/sessions/${sessionId}/messages/${messageId}/edit`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      active_leaf_message_id: activeLeafMessageId,
      content,
    }),
  })

/** Starts a run that condenses one side of a user message for the model. */
export const startSummarize = (sessionId: number, messageId: number, direction: SummarizeDirection, activeLeafMessageId: number | null) =>
  fetchJSON<ChatRun>(`${BASE}/sessions/${sessionId}/messages/${messageId}/summarize`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ direction, active_leaf_message_id: activeLeafMessageId }),
  })

export const getGoal = (sessionId: number, signal?: AbortSignal) =>
  fetchJSON<{ goal: SessionGoal | null }>(`${BASE}/sessions/${sessionId}/goal`, { signal })

export const clearGoal = (sessionId: number) =>
  fetchJSON<void>(`${BASE}/sessions/${sessionId}/goal`, { method: 'DELETE' })

export const regenerate = (sessionId: number) =>
  fetchJSON<SendMessageResponse>(`${BASE}/sessions/${sessionId}/regenerate`, {
    method: 'POST',
  })

export const respondToInteraction = (sessionId: number, approved: boolean) =>
  fetchJSON<SendMessageResponse>(`${BASE}/sessions/${sessionId}/messages`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ text: approved ? '/interact approve' : '/interact deny' }),
  })

export const respondToQuestions = (sessionId: number, requestId: number, answers: import('./types').QuestionAnswer[]) =>
  fetchJSON<void>(`${BASE}/sessions/${sessionId}/interactions/${requestId}/responses`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ answers }),
  })

export const setAutomaticApproval = (sessionId: number, enabled: boolean) =>
  fetchJSON<SendMessageResponse>(`${BASE}/sessions/${sessionId}/messages`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ text: enabled ? '/interact auto-approve' : '/interact cancel-auto-approve' }),
  })

const configurationURL = (kind: ConfigurationKind, name?: string) => {
  const base = `${BASE}/configurations/${encodeURIComponent(kind)}`
  return name == null ? base : `${base}/${encodeURIComponent(name)}`
}

export const getConfigurationCatalog = () =>
  fetchJSON<ConfigurationCatalog>(`${BASE}/configurations/catalog`)

export const listConfigurations = <K extends ConfigurationKind>(kind: K) =>
  fetchJSON<ConfigurationByKind[K][]>(configurationURL(kind))

export const getConfiguration = <K extends ConfigurationKind>(kind: K, name: string) =>
  fetchJSON<ConfigurationByKind[K]>(configurationURL(kind, name))

export const createConfiguration = <K extends ConfigurationKind>(kind: K, value: ConfigurationByKind[K]) =>
  fetchJSON<ConfigurationByKind[K]>(configurationURL(kind), {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(value),
  })

export const replaceConfiguration = <K extends ConfigurationKind>(kind: K, name: string, value: ConfigurationByKind[K]) =>
  fetchJSON<ConfigurationByKind[K]>(configurationURL(kind, name), {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(value),
  })

export const deleteConfiguration = (kind: ConfigurationKind, name: string) =>
  fetchJSON<void>(configurationURL(kind, name), { method: 'DELETE' })

export interface ConfigurationCompletionRequest {
  kind: Extract<ConfigurationKind, 'identities' | 'impressions'>
  identity?: ConfigurationByKind['identities']
  base_identity?: ConfigurationByKind['identities']
  messages: ConfigurationMessage[]
  user_message: string
}

export const startConfigurationCompletion = (request: ConfigurationCompletionRequest, signal?: AbortSignal) =>
  authFetch(`${BASE}/configurations/complete`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(request),
    signal,
  })

export interface JobTriggerSuggestion {
  expression: string
  explanation: string
}

/** Converts a natural-language schedule into a compile-checked trigger expression. */
export const generateJobTrigger = (description: string, current: string, signal?: AbortSignal) =>
  fetchJSON<JobTriggerSuggestion>(`${BASE}/configurations/jobs/trigger`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ description, current }),
    signal,
  })

/** Asks an ephemeral side question; the answer is streamed and never persisted. */
export const startBtwQuestion = (
  sessionId: number,
  question: string,
  activeLeafMessageId?: number | null,
  signal?: AbortSignal,
) =>
  authFetch(`${BASE}/sessions/${sessionId}/btw`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      question,
      ...(activeLeafMessageId === null ? { select_root: true } : {}),
      ...(activeLeafMessageId === undefined || activeLeafMessageId === null
        ? {}
        : { active_leaf_message_id: activeLeafMessageId }),
    }),
    signal,
  })

// --- 工作流 / 任务 运行（在线测试与运行记录） ---

export const startWorkflowRun = (workflowName: string, project: string, input: Record<string, unknown>) =>
  fetchJSON<WorkflowRun>(`${BASE}/workflows/${encodeURIComponent(workflowName)}/runs`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ project, input }),
  })

export const listWorkflowRuns = (workflow?: string, limit = 50, offset = 0) => {
  const params = new URLSearchParams()
  if (workflow) params.set('workflow', workflow)
  if (limit !== 50) params.set('limit', String(limit))
  if (offset > 0) params.set('offset', String(offset))
  const query = params.size > 0 ? `?${params.toString()}` : ''
  return fetchJSON<WorkflowRun[]>(`${BASE}/workflow-runs${query}`)
}

export const getWorkflowRun = (runID: number) =>
  fetchJSON<WorkflowRunDetail>(`${BASE}/workflow-runs/${runID}`)

export const cancelWorkflowRun = (runID: number) =>
  fetchJSON<{ status: string }>(`${BASE}/workflow-runs/${runID}/cancel`, { method: 'POST' })

export const listJobRuns = (job?: string, limit = 50, offset = 0) => {
  const params = new URLSearchParams()
  if (job) params.set('job', job)
  if (limit !== 50) params.set('limit', String(limit))
  if (offset > 0) params.set('offset', String(offset))
  const query = params.size > 0 ? `?${params.toString()}` : ''
  return fetchJSON<JobRun[]>(`${BASE}/job-runs${query}`)
}

export const getJobRun = (runID: number) =>
  fetchJSON<JobRunDetail>(`${BASE}/job-runs/${runID}`)

export const cancelJobRun = (runID: number) =>
  fetchJSON<{ status: string }>(`${BASE}/job-runs/${runID}/cancel`, { method: 'POST' })
