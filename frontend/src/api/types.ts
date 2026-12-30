// Go store.Session and store.ChatMessage have no json tags → exported field names used as keys.
// Handler request/response structs DO have snake_case json tags.

export interface SessionSettings {
  identity: string
  impressions: string[]
  tool_groups: string[]
  default_tool_groups: string[]
  plugins: string[]
  default_plugins: string[]
}

export interface Session {
  ID: number
  ProjectID: number
  ParentSubagentRunID: number | null
  SourceConcierge: string
  Settings: SessionSettings
  Title: string
  Summary: string
  ActiveLeafMessageID: number | null
  CompressionID: number | null
  CompressionLastMessageID: number | null
  FlagArchived: boolean
  FlagPinned: number
  ReasoningEffort: string
  EnableWebSearch: boolean | null
  LastMessageTime: string
  CreatedAt: string
  UpdatedAt: string
  subagent_runs: SubagentRunSummary[]
}

export type SubagentRunStatus = 'pending' | 'running' | 'succeeded' | 'failed' | 'cancelled' | 'interrupted'

export interface SubagentRunSummary {
  id: number
  child_session_id?: number
  status: SubagentRunStatus
  label: string
  started_at?: string
  finished_at?: string
  created_at: string
}

export interface SubagentRunDetail extends SubagentRunSummary {
  parent_session_id: number
  result?: string
  error?: string
}

export interface Project {
  ID: number
  Name: string
  Description: string
  AvailableConciergeList: string[]
  CreatedAt: string
  is_default: boolean
}

export interface ChatMessage {
  ID: number
  SessionID: number
  ParentMessageID: number | null
  Timestamp: string
  Role: 'user' | 'assistant' | 'tool' | 'system'
  Content: string
  Status: 'complete' | 'incomplete' | ''
  ReasoningContent: string
  ToolCalls: ToolCall[] | null
  ToolCallID: string
  Attachments: MessageAttachment[]
}

export interface MessageAttachment {
  ID: number
  SessionID: number
  MessageID: number
  ProjectID: number
  Path: string
  Name: string
  Size: number
  MIME: string
  Kind: 'assistant_delivery' | 'user_upload' | 'visual_input'
  CreatedAt: string
}

export interface ToolCall {
  id?: string
  type?: string
  function?: {
    name?: string
    arguments?: string
  }
}

export interface StreamToolCall {
  call_index: number
  index: number
  id?: string
  name?: string
  arguments?: string
  result?: string
  status: 'calling' | 'complete' | 'error'
  output_cursor?: number
  output_pending_control?: string
  output_carriage_return?: boolean
}

export type SummarizeDirection = 'from' | 'up_to'

/** One span of the active branch that the model sees condensed. */
export interface HistorySummary {
  /** 0 when the span begins at the start of the branch. */
  first_message_id: number
  last_message_id: number
  content: string
}

export type GoalStatus = 'active' | 'paused' | 'met' | 'unfinished' | 'impossible'

export interface SessionGoal {
  id: number
  session_id: number
  condition: string
  status: GoalStatus
  turns: number
  auto_turns: number
  reason: string
}

export type ChatRunKind = 'message' | 'regenerate' | 'continue' | 'subagent_resume' | 'summarize' | 'goal_continue'
export type ChatRunStatus = 'pending' | 'running' | 'cancelling' | 'succeeded' | 'failed' | 'cancelled' | 'interrupted'

export interface ChatRunSnapshot {
  sequence: number
  content: string
  reasoning_content: string
  tool_calls: StreamToolCall[] | null
  interaction: InteractionRequest | null
  session_update: Session | null
}

export interface ChatRun {
  id: number
  session_id: number
  project_id: number
  kind: ChatRunKind
  status: ChatRunStatus
  input_message_id?: number
  final_message_id?: number
  error?: string
  started_at?: string
  finished_at?: string
}

export interface ChatRunDone {
  status: ChatRunStatus
  error?: string
  response: SendMessageResponse
}

export type SteeringMode = 'normal' | 'aggressive'

export interface SteeringResponse {
  status: 'queued' | 'replaced' | 'cancelled'
  run_id?: number
  text?: string
  mode?: SteeringMode
}

export interface PermissionInteractionRequest {
  id: number
  session_id: number
  kind: 'permission'
  title: string
  details: string
  created_at: string
}

export interface QuestionOption {
  id: string
  title: string
  description: string
}

export interface Question {
  id: string
  prompt: string
  multi_select: boolean
  options: QuestionOption[]
}

export interface QuestionsInteractionRequest {
  id: number
  session_id: number
  kind: 'questions'
  questions: Question[]
  created_at: string
}

export type InteractionRequest = PermissionInteractionRequest | QuestionsInteractionRequest

export interface QuestionAnswer {
  question_id: string
  selected_option_ids: string[]
  custom_text?: string
}

export interface MessageSearchResult {
  message_id: number
  session_id: number
  session_title: string
  role: 'user' | 'assistant' | 'tool' | 'system'
  timestamp: string
  snippet: string
}

export interface HistoryResponse {
  session: Session
  messages: ChatMessage[]
  reasoning_effort: string
  auto_approve: boolean
  summaries: HistorySummary[]
  goal: SessionGoal | null
}

export type ReasoningEffort = 'none' | 'low' | 'high' | 'max'

export interface GenerationOptions {
  reasoningEffort: ReasoningEffort
  webSearch: boolean
}

export interface SendMessageResponse {
  command_response?: string
  /** Text of a summary that this request just created. */
  summary?: string
  replayed_messages?: ReplayedMessage[]
  session_target?: SessionTarget
  /** Text for the input box of session_target. */
  draft?: string
  message?: ChatMessage
  metadata?: Record<string, unknown>
}

export interface ReplayedMessage {
  role: 'user' | 'assistant'
  content: string
}

export interface SessionTarget {
  id: number
  project: string
}

export interface UploadAttachment {
  path: string
  size: number
  content_included: boolean
}

export interface UploadResult {
  attachments: UploadAttachment[]
  warnings?: string[]
}

export interface ConciergeItem {
  name: string
  nickname: string
  description: string
  identity: string
  reasoning_effort: string
  impressions: string[]
  tool_groups: string[]
  default_tool_groups: string[]
  plugins: string[]
  default_plugins: string[]
}

export const CONFIGURATION_KINDS = [
  'identities',
  'impressions',
  'tool-groups',
  'concierges',
  'workflows',
  'jobs',
  'claude-code-profiles',
  'llm-providers',
  'constants',
] as const

export type ConfigurationKind = typeof CONFIGURATION_KINDS[number]

export interface ConfigurationMessage {
  role: string
  content: string
}

export interface IdentityConfiguration {
  name: string
  description: string
  preferred_model: string
  reasoning_effort: string
  context_window_tokens: number
  max_tokens: number
  temperature: number | null
  top_p: number | null
  system_prompt: string
  injected_messages: ConfigurationMessage[]
}

export interface ImpressionConfiguration {
  name: string
  description: string
  enabled: boolean
  messages: ConfigurationMessage[]
}

export interface ToolGroupConfiguration {
  name: string
  tools: string[]
}

export interface ConciergeConfiguration {
  name: string
  nickname: string
  description: string
  identity: string
  impressions: string[]
  tool_groups: string[]
  default_tool_groups: string[]
  plugins: string[]
  default_plugins: string[]
  available_projects: string[]
}

export interface WorkflowConfiguration {
  name: string
  description: string
  concierge: string
  input_schema: unknown
  output_schema: unknown
  steps: string[]
}

export interface JobWorkflowBinding {
  workflow: string
  project: string
  input: Record<string, unknown>
  max_attempts: number
  retry_delay_seconds: number
}

export interface JobConfiguration {
  name: string
  title: string
  description: string
  goal: string
  workflows: JobWorkflowBinding[]
  trigger: string
  max_executions_per_day: number
}

export interface ConstantConfiguration {
  name: string
  value: string
}

// 在线测试与运行记录
export type WorkflowRunStatus = 'pending' | 'running' | 'succeeded' | 'failed' | 'fatal' | 'cancelled' | 'interrupted'
export type WorkflowStepRunStatus = WorkflowRunStatus
export type JobRunStatus = 'pending' | 'running' | 'succeeded' | 'completed_with_errors' | 'failed' | 'cancelled' | 'interrupted'

// Go store.WorkflowRun / store.JobRun have no json tags → exported field names.
export interface WorkflowDefinition {
  name: string
  description: string
  concierge: string
  input_schema: unknown
  output_schema: unknown
  steps: string[]
}

export interface WorkflowRun {
  ID: number
  JobRunID: number | null
  JobName: string
  BindingIndex: number
  WorkflowName: string
  Concierge: string
  ProjectName: string
  Workflow: WorkflowDefinition
  Input: unknown
  Output: unknown
  Attempt: number
  Status: WorkflowRunStatus
  Error: string
  Cancelled: boolean
  StartedAt: string | null
  FinishedAt: string | null
  CreatedAt: string
  UpdatedAt: string
}

export interface WorkflowStepRun {
  ID: number
  WorkflowRunID: number
  Index: number
  Text: string
  Transcript: unknown
  Output: string
  Status: WorkflowStepRunStatus
  Error: string
  StartedAt: string | null
  FinishedAt: string | null
  CreatedAt: string
  UpdatedAt: string
}

export interface JobDefinition {
  name: string
  title: string
  description: string
  goal: string
  workflows: JobWorkflowBinding[]
  trigger: string
  max_executions_per_day: number
}

export interface JobRun {
  ID: number
  JobName: string
  LocalDate: string
  Job: JobDefinition
  Status: JobRunStatus
  Error: string
  Cancelled: boolean
  StartedAt: string | null
  FinishedAt: string | null
  CreatedAt: string
  UpdatedAt: string
}

export interface WorkflowRunDetail {
  run: WorkflowRun
  steps: WorkflowStepRun[]
}

export interface JobRunDetail {
  run: JobRun
  workflow_runs: WorkflowRun[]
}

// 工作流运行实时进度（SSE）。后端把 agent.StreamEvent 序列化为
// { type, text?, tool_call? }，run/step 事件携带完整快照。
export interface WorkflowStreamToolCall {
  call_index: number
  index: number
  id?: string
  name?: string
  arguments?: string
  result?: string
  status: string
}

export interface WorkflowDelta {
  type: 'delta' | 'reasoning' | 'tool_call' | 'tool_output' | 'tool_result'
  text?: string
  tool_call?: WorkflowStreamToolCall
}

export interface WorkflowProgressEvent {
  type: 'run' | 'step' | 'delta' | 'done'
  run?: WorkflowRun
  step?: WorkflowStepRun
  delta?: WorkflowDelta
}

export interface WorkflowProgressEnvelope {
  sequence: number
  data: WorkflowProgressEvent | WorkflowRun
}

// Job 输入占位符与触发器求值环境，用于表单自动补全。
export const JOB_INPUT_PLACEHOLDERS = [
  'job.name',
  'job.title',
  'job.goal',
  'run.local_date',
  'run.started_at',
  'trigger.last_succeeded_at',
  'now',
] as const

export const JOB_TRIGGER_ENV = [
  'Now', 'Date', 'Hour', 'Minute', 'Weekday',
  'HasMessages', 'LastMessageAt', 'IdleSeconds',
  'ExecutionsToday', 'HasLastStarted', 'LastStartedAt', 'HasLastSucceeded', 'LastSucceededAt', 'LastSucceededDate',
] as const

export interface LLMProviderConfiguration {
  name: string
  description: string
  enabled: boolean
  protocol: 'deepseek' | 'openai' | 'anthropic'
  base_url: string
  api_key_env: string
  workspace: string
  models: string[]
  default_model: string
}

export interface ClaudeCodeProfileConfiguration {
  name: string
  description: string
  settings_path: string
  default_model: string
  models: string[]
  is_default: boolean
}

export interface ConfigurationByKind {
  identities: IdentityConfiguration
  impressions: ImpressionConfiguration
  'tool-groups': ToolGroupConfiguration
  concierges: ConciergeConfiguration
  workflows: WorkflowConfiguration
  jobs: JobConfiguration
  constants: ConstantConfiguration
  'llm-providers': LLMProviderConfiguration
  'claude-code-profiles': ClaudeCodeProfileConfiguration
}

export type Configuration = ConfigurationByKind[ConfigurationKind]

export interface ConfigurationCatalog {
  identities: string[]
  impressions: string[]
  tool_groups: string[]
  concierges: string[]
  workflows: string[]
  jobs: string[]
  constants: string[]
  tools: string[]
  plugins: string[]
	plugin_descriptions: Record<string, string>
}
