import { startIdleDiscovery } from '../lib/idleDiscovery'
import { useEffect, useLayoutEffect, useMemo, useRef, useState, useCallback, useSyncExternalStore, type Dispatch, type DragEvent, type SetStateAction } from 'react'
import { useSearchParams } from 'react-router-dom'
import { ArrowDown, ChevronDown, ChevronUp, UploadCloud, Zap } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { cancelChatRun, cancelSteering, cancelSubagentRun, clearGoal, createSession, editAssistantMessage, forkSessionAtMessage, getActiveChatRun, getCommandHelp, getConfigurationCatalog, getGoal, getHistory, getSteering, getSubagentRun, isRejection, listConcierges, putSteering, respondToInteraction, respondToQuestions, sendCommand, setAutomaticApproval, updateSession } from '../api/client'
import { streamBtwQuestion, streamContinue, streamMessage, streamRegenerate, streamRun, streamSummarize, type StreamEvent } from '../api/stream'
import type { ChatMessage, ChatRun, ConciergeItem, GenerationOptions, HistorySummary, InteractionRequest, PermissionInteractionRequest, QuestionsInteractionRequest, ReasoningEffort, ReplayedMessage, SendMessageResponse, Session, SessionGoal, SessionTarget, SteeringMode, StreamToolCall, SubagentRunDetail, SummarizeDirection, UploadResult } from '../api/types'
import { activePath, buildById, buildChildrenMap } from '../lib/tree'
import { parseBtwCommand, type BtwAnswer } from '../lib/btw'
import { summaryId, summarySpans, transcriptRows } from '../lib/summaries'
import { groupToolChains } from '../lib/transcript'
import GoalBar from './GoalBar'
import SummaryCard from './SummaryCard'
import HistoryViewSwitch, { type HistoryView } from './HistoryViewSwitch'
import MessageBubble from './MessageBubble'
import BtwAnswerCard from './BtwAnswerCard'
import Composer from './Composer'
import GenerationProgress, { type StreamActivity } from './GenerationProgress'
import Markdown from './Markdown'
import { appendTerminalOutput, renderTerminalOutput } from '../lib/terminalOutput'
import { fileLimitViolation, parseAttachmentPrefix, pendingAttachmentPrefix } from '../lib/attachments'
import { isTerminalSubagentStatus } from '../lib/subagentRuns'
import { conciergeComposerOptions, composerReasoningEffort, rememberWebSearchPreference, sessionOptionOverrides, supportsWebSearch, webSearchSelectable, WEB_TOOL_GROUP, type AuthorizationMode } from '../lib/composerOptions'
import { useStickToBottom } from '../lib/useStickToBottom'
import { adjacentUserMessage } from '../lib/userMessageNavigation'
import { composerDrafts, draftFromMessage, draftKey } from '../lib/composerDraft'
import { optimisticMessageRedundant, sendOwnsSession } from '../lib/optimisticMessage'
import i18n from '../i18n'

const WIDE_CHAT_HISTORY_STORAGE_KEY = 'hephaestus.wideChatHistory'
const HISTORY_VIEW_STORAGE_KEY = 'hephaestus.historyView'
const HISTORY_NAV_TOP_THRESHOLD = 120
const HISTORY_NAV_BOTTOM_THRESHOLD = 900
const HISTORY_NAV_UNLOCK_DISTANCE = 48
const HISTORY_NAV_TARGET_OFFSET = 28
const STRUCTURED_MESSAGE_PREFIX = /^[<`[>#{(*-]/
// The optimistic bubble has no siblings; share one empty map rather than
// allocating a fresh one on every render.
const NO_CHILDREN: ReturnType<typeof buildChildrenMap> = new Map()

interface UserMessageNavigationItem {
  id: number
  summary: string
  index: number
}

/** A summary that a command just created. */
interface SummaryResult {
  /** The session whose context the summary is part of. */
  sessionId: number
  outcome: string
  text: string
}

interface PendingSteering {
  sessionId: number
  runId: number
  text: string
  mode: SteeringMode
}

function sameNavigationItem(left: UserMessageNavigationItem | null, right: UserMessageNavigationItem | null): boolean {
  return left?.id === right?.id && left?.summary === right?.summary && left?.index === right?.index
}

function summarizeUserMessage(content: string): string {
  const body = parseAttachmentPrefix(content)?.body ?? content
  const lines = body.split(/\r?\n/).map(line => line.trim()).filter(Boolean)
  if (lines.length === 0) return ''
  const line = STRUCTURED_MESSAGE_PREFIX.test(body.trimStart()) ? lines[lines.length - 1] : lines[0]
  return line.replace(/\s+/g, ' ')
}

function messageScrollTop(pane: HTMLElement, message: HTMLElement): number {
  return message.getBoundingClientRect().top - pane.getBoundingClientRect().top + pane.scrollTop
}

/** A row of the transcript and its distance from the top of the pane. */
interface ScrollAnchor {
  messageId?: number
  summaryId?: string
  top: number
}

// The row at the top of the pane, which is the one being read.
function readingAnchor(pane: HTMLElement): ScrollAnchor | null {
  const paneTop = pane.getBoundingClientRect().top
  for (const row of pane.querySelectorAll<HTMLElement>('[data-row-message-id],[data-summary-id]')) {
    const rect = row.getBoundingClientRect()
    if (rect.bottom - paneTop <= HISTORY_NAV_TARGET_OFFSET) continue
    const { rowMessageId, summaryId: id } = row.dataset
    return { messageId: rowMessageId == null ? undefined : Number(rowMessageId), summaryId: id, top: rect.top - paneTop }
  }
  return null
}

interface Props {
  sessionId: number | null
	project: string | null
  draftConcierge?: ConciergeItem | null
  isChoosingConcierge?: boolean
  defaultConciergeId?: string | null
  configurationRefreshKey: number
  onChooseConcierge?: (concierge: ConciergeItem) => void
  onDefaultConciergeResolved?: (conciergeId: string) => void
  onSessionCreated?: (id: number) => void
  onSessionUpdated?: (session: Session) => void
  onSessionTarget?: (target: SessionTarget) => void
  onHeaderTitleChange?: (title: string) => void
}

// notifyPermissionRequest surfaces a desktop notification for an
// ask_permission event when the user has already granted notification
// permission, and lazily asks for it otherwise so the first prompt in a
// session can request it (browsers require a user gesture to grant, so a
// fire-and-forget call here is best-effort, not guaranteed to prompt).
function notifyPermissionRequest(request: PermissionInteractionRequest) {
  if (typeof Notification === 'undefined') return
  if (Notification.permission === 'default') {
    void Notification.requestPermission()
    return
  }
  if (Notification.permission === 'granted') {
    new Notification(request.title, { body: i18n.t('chat.permission.notification') })
  }
}

// consumeStream centralizes the event switch shared by send/regenerate/
// continue, so all three streaming paths handle every event type
// identically (in particular, ask_permission used to be silently dropped
// by regenerate and continue).
async function consumeStream(
  gen: AsyncGenerator<StreamEvent>,
  signal: AbortSignal,
  handlers: {
    setStreamingText: (updater: (text: string) => string) => void
    setStreamingActivities: (updater: (activities: StreamActivity[]) => StreamActivity[]) => void
    onSessionUpdated?: (session: Session) => void
    onSteeringUpdated?: () => void
    onSnapshot?: (run: ChatRun) => void
      onDone: (data: SendMessageResponse) => void | Promise<void>
    onError: (message: string) => void
    isCurrent?: () => boolean
  },
) {
  for await (const ev of gen) {
    if (handlers.isCurrent && !handlers.isCurrent()) continue
    if (ev.type === 'delta') {
      handlers.setStreamingText(t => t + ev.data)
    } else if (ev.type === 'reasoning') {
      handlers.setStreamingActivities(current => appendReasoningActivity(current, ev.sequence, ev.data))
    } else if (ev.type === 'tool_call' || ev.type === 'tool_output' || ev.type === 'tool_result') {
      handlers.setStreamingActivities(current => mergeToolActivity(current, ev.sequence, ev.data))
    } else if (ev.type === 'session_updated') {
      handlers.onSessionUpdated?.(ev.data)
    } else if (ev.type === 'steering_updated') {
      handlers.onSteeringUpdated?.()
    } else if (ev.type === 'ask_permission' && ev.data.kind === 'permission') {
	  const request = ev.data as PermissionInteractionRequest
      handlers.setStreamingActivities(current => [...current, { type: 'permission', sequence: ev.sequence, request }])
      notifyPermissionRequest(request)
	} else if (ev.type === 'ask_questions' && ev.data.kind === 'questions') {
	  handlers.setStreamingActivities(current => [...current, { type: 'questions', sequence: ev.sequence, request: ev.data as QuestionsInteractionRequest }])
    } else if (ev.type === 'snapshot') {
      handlers.onSnapshot?.(ev.data)
    } else if (ev.type === 'done') {
      if (ev.data.status === 'succeeded') await handlers.onDone(ev.data.response)
      else if (!signal.aborted) handlers.onError(ev.data.error || 'chat generation failed')
      return
    } else if (ev.type === 'error') {
      if (!signal.aborted) handlers.onError(ev.data)
    }
  }
}

export default function ChatView({ sessionId, project, draftConcierge, isChoosingConcierge = false, defaultConciergeId, configurationRefreshKey, onChooseConcierge, onDefaultConciergeResolved, onSessionCreated, onSessionUpdated, onSessionTarget, onHeaderTitleChange }: Props) {
  const { t } = useTranslation()
  const [messages, setMessages] = useState<ChatMessage[]>([])
  const [localLeafId, setLocalLeafId] = useState<number | null>(null)
  const [streaming, setStreaming] = useState(false)
  const [streamingText, setStreamingText] = useState('')
  const [streamingActivities, setStreamingActivities] = useState<StreamActivity[]>([])
  const [steeringMode, setSteeringMode] = useState<SteeringMode>('normal')
  const [pendingSteering, setPendingSteeringState] = useState<PendingSteering | null>(null)
  // Every write bumps the version so an in-flight refresh started before it
  // cannot overwrite newer state with a stale server read.
  const steeringVersionRef = useRef(0)
  const setPendingSteering = useCallback((value: PendingSteering | null) => {
    steeringVersionRef.current += 1
    setPendingSteeringState(value)
  }, [])
  // steering_updated events carry no identity, and replay re-sends old ones
  // on reattach, so treat each as a hint and re-read the server's state.
  // Refreshes are coalesced: at most one request is in flight, and triggers
  // that arrive meanwhile cause one more read for the latest session.
  const steeringEventsRef = useRef(0)
  const steeringRefreshRef = useRef<{ running: boolean; next: number | null }>({ running: false, next: null })
  const refreshSteering = useCallback(async (sessionId: number) => {
    const state = steeringRefreshRef.current
    state.next = sessionId
    if (state.running) return
    state.running = true
    try {
      while (state.next != null) {
        const target = state.next
        state.next = null
        const epoch = viewEpochRef.current
        const version = steeringVersionRef.current
        const current = await getSteering(target).catch(() => undefined)
        if (current === undefined || currentSessionRef.current !== target || epoch !== viewEpochRef.current || version !== steeringVersionRef.current) continue
        setPendingSteering(current?.run_id == null || current.text == null || current.mode == null
          ? null
          : { sessionId: target, runId: current.run_id, text: current.text, mode: current.mode })
      }
    } finally {
      state.running = false
    }
  }, [setPendingSteering])
  const handleSteeringUpdated = useCallback((sessionId: number | null | undefined) => {
    steeringEventsRef.current += 1
    if (sessionId != null) void refreshSteering(sessionId)
  }, [refreshSteering])
  const [optimisticUserMessage, setOptimisticUserMessage] = useState<ChatMessage | null>(null)
  const [regeneratingMessageId, setRegeneratingMessageId] = useState<number | null>(null)
  const [continuingMessageId, setContinuingMessageId] = useState<number | null>(null)
  const [summarizingMessageId, setSummarizingMessageId] = useState<number | null>(null)
  // A summary run found already going, after a reload or from another tab.
  const [attachedSummarize, setAttachedSummarize] = useState(false)
  const [summaries, setSummaries] = useState<HistorySummary[]>([])
  const [goal, setGoal] = useState<SessionGoal | null>(null)
  const [editingMessageId, setEditingMessageId] = useState<number | null>(null)
  const [forking, setForking] = useState(false)
  const [commandResponse, setCommandResponse] = useState<{ sessionId: number; text: string } | null>(null)
  const [summaryResult, setSummaryResult] = useState<SummaryResult | null>(null)
  const [historyView, setHistoryView] = useState<HistoryView>(() => localStorage.getItem(HISTORY_VIEW_STORAGE_KEY) === 'full' ? 'full' : 'condensed')
  // Spans folded or unfolded on their own, against the chosen view.
  const [foldOverrides, setFoldOverrides] = useState<ReadonlyMap<string, boolean>>(new Map())
  const [replayedMessages, setReplayedMessages] = useState<ReplayedMessage[]>([])
  const [commandHelp, setCommandHelp] = useState<string | null>(null)
  const [commandHelpLoading, setCommandHelpLoading] = useState(false)
  const [commandHelpFailed, setCommandHelpFailed] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [uploadWarnings, setUploadWarnings] = useState<string[]>([])
  const [dragDepth, setDragDepth] = useState(0)
  const [concierges, setConcierges] = useState<ConciergeItem[]>([])
  const [pluginDescriptions, setPluginDescriptions] = useState<Record<string, string>>({})
  const [resolvedSessionId, setResolvedSessionId] = useState<number | null>(sessionId)
  const composerKey = draftKey(resolvedSessionId, project)
  const draftRevision = useSyncExternalStore(composerDrafts.subscribe, composerDrafts.getRevision)
  const [pendingFiles, setPendingFiles] = useState<File[]>([])
  const [filesError, setFilesError] = useState<string | null>(null)
  useLayoutEffect(() => {
    setPendingFiles(composerDrafts.get(composerKey).files)
    setFilesError(null)
  }, [composerKey, draftRevision])
  useEffect(() => {
    // Without a session there is no history that could hold the message.
    if (resolvedSessionId == null) composerDrafts.reconcile(composerKey, [])
  }, [composerKey, resolvedSessionId])
  const [unsentEdit, setUnsentEdit] = useState<{ messageId: number; text: string } | null>(null)
  const loadedHistoryRef = useRef<{ sessionId: number; messages: ChatMessage[] } | null>(null)
  const [activeSession, setActiveSession] = useState<Session | null>(null)
  const [activeSubagentRun, setActiveSubagentRun] = useState<SubagentRunDetail | null>(null)
  const [headerTitleDraft, setHeaderTitleDraft] = useState('')
  const [generationOptions, setGenerationOptions] = useState<GenerationOptions>({ reasoningEffort: 'high', webSearch: false })
  const [authorizationMode, setAuthorizationMode] = useState<AuthorizationMode>('askEachTime')
  const [draftToolGroups, setDraftToolGroups] = useState<string[]>([])
  const [draftPlugins, setDraftPlugins] = useState<string[]>([])
  const [previousUserMessage, setPreviousUserMessage] = useState<UserMessageNavigationItem | null>(null)
  const [showBackToBottom, setShowBackToBottom] = useState(false)
  const [wideChatHistory, setWideChatHistory] = useState(() => localStorage.getItem(WIDE_CHAT_HISTORY_STORAGE_KEY) === 'true')
  // A reply that completes while the user reads elsewhere keeps its reasoning
  // expanded, as it was while streaming, so nothing collapses under them.
  const [reasoningOpenMessageId, setReasoningOpenMessageId] = useState<number | null>(null)
  const messagesPaneRef = useRef<HTMLDivElement>(null)
  const messagesContentRef = useRef<HTMLDivElement>(null)
  const { stuckRef, setStuck, scrollToBottom, handleScroll: handleStickScroll } = useStickToBottom(messagesPaneRef, messagesContentRef)
  const runControlRef = useRef<{ controller: AbortController; runId: number | null; stop: boolean } | null>(null)
  const discoveryWakeRef = useRef<(() => void) | null>(null)
  const historyRequestRef = useRef(0)
  const acceptedInputIdRef = useRef<number | null>(null)
  const branchRevisionRef = useRef(0)
  const selectedBranchRef = useRef(false)
  // Leaf picked with the branch switcher; only meaningful with selectedBranchRef.
  const selectedLeafRef = useRef<number | null>(null)
  const streamAbortRef = useRef<AbortController | null>(null)
  const streamSessionRef = useRef<number | null>(null)
  const currentSessionRef = useRef<number | null>(sessionId)
	const viewEpochRef = useRef(0)
  // /btw is one-at-a-time: a new question aborts and replaces the previous
  // card, and its controller is independent of the main run's stream.
  const [btwAnswer, setBtwAnswer] = useState<BtwAnswer | null>(null)
  const btwAbortRef = useRef<AbortController | null>(null)
  const btwSeqRef = useRef(0)
  // optionsOwnerRef names whose composer options are mounted (`session:<id>` or
  // `draft:<project>\0<concierge>`), so async loads cannot clobber the user's
  // choices and a draft cannot inherit the previous session's values.
  const optionsOwnerRef = useRef<string | null>(null)
  // The summaries last loaded, to recognize those a turn adds.
  const loadedSummariesRef = useRef<{ sessionId: number; leaf: number | null; ids: Set<string> } | null>(null)
  const scrollAnchorRef = useRef<ScrollAnchor | null>(null)
  const shownSummaryResultRef = useRef<SummaryResult | null>(null)
  const createdSessionRef = useRef<number | null>(null)
  const cancelledTitleEditRef = useRef(false)
  const lockedUserMessageIdRef = useRef<number | null>(null)
  const navigationTargetRef = useRef<{ id: number; top: number } | null>(null)
  const navigationSelectionRef = useRef<UserMessageNavigationItem | null>(null)
  const highlightedMessageRef = useRef<number | null>(null)
  const [searchParams, setSearchParams] = useSearchParams()
  const selectedConcierge = useMemo(
    () => draftConcierge ?? concierges.find(concierge => concierge.name === defaultConciergeId) ?? concierges[0] ?? null,
    [concierges, defaultConciergeId, draftConcierge],
  )
  const newSessionConcierge = draftConcierge ?? selectedConcierge
  const sessionConcierge = useMemo(
    () => concierges.find(concierge => concierge.name === activeSession?.SourceConcierge),
    [activeSession?.SourceConcierge, concierges],
  )
  // The composer's 联网 control answers to one (Concierge, tool groups) pair:
  // the draft's Concierge and draft tool groups before the session exists, the
  // session's own afterwards.
  const [webConcierge, webToolGroups] = activeSession == null
    ? [newSessionConcierge, draftToolGroups]
    : [sessionConcierge, activeSession.Settings.tool_groups]
  // 联网 is offered whenever the web tool group is within reach: the Concierge
  // may provide it (for a draft, or for a session able to activate it) or the
  // session may already carry it. It is only live once that group is part of
  // the session's own tool groups, because EnableWebSearch merely mutes the
  // tools the group contributes.
  const webSearchAvailable = webSearchSelectable(webConcierge, webToolGroups)
  const webSearchActive = generationOptions.webSearch && supportsWebSearch(webToolGroups)

  const clearStreamingPresentation = useCallback(() => {
    setStreaming(false)
    setStreamingText('')
    setStreamingActivities([])
    setOptimisticUserMessage(null)
    acceptedInputIdRef.current = null
  }, [])

  useLayoutEffect(() => {
    const isPromotingDraftSession = sessionId != null && streamSessionRef.current === sessionId
    if (isPromotingDraftSession) {
      currentSessionRef.current = sessionId
      setResolvedSessionId(sessionId)
      return
    }

		viewEpochRef.current++
    selectedBranchRef.current = false
    historyRequestRef.current++
    currentSessionRef.current = sessionId
    if (streamSessionRef.current != null && streamSessionRef.current !== sessionId) {
      streamAbortRef.current?.abort()
      streamAbortRef.current = null
      streamSessionRef.current = null
    }
    btwAbortRef.current?.abort()
    btwAbortRef.current = null
    setBtwAnswer(null)
    setResolvedSessionId(sessionId)
    setActiveSession(null)
    setActiveSubagentRun(null)
    clearStreamingPresentation()
    setRegeneratingMessageId(null)
    setContinuingMessageId(null)
    setSummarizingMessageId(null)
    setAttachedSummarize(false)
    setSummaries([])
    setFoldOverrides(new Map())
    loadedSummariesRef.current = null
    scrollAnchorRef.current = null
    // Summarizing up to a message opens the new session with its result.
    setSummaryResult(result => result?.sessionId === sessionId ? result : null)
    setGoal(null)
    optionsOwnerRef.current = null
    createdSessionRef.current = null
    // A pending ?highlight= scrolls to a specific message once messages load,
    // so the default jump-to-bottom must not fight it on this session's first render.
    setStuck(new URLSearchParams(window.location.search).get('highlight') == null)
    highlightedMessageRef.current = null
    lockedUserMessageIdRef.current = null
    navigationTargetRef.current = null
    navigationSelectionRef.current = null
    setPreviousUserMessage(null)
    setShowBackToBottom(false)
  }, [sessionId, clearStreamingPresentation, setStuck])

  useEffect(() => () => {
    viewEpochRef.current++
    streamAbortRef.current?.abort()
    btwAbortRef.current?.abort()
    btwAbortRef.current = null
  }, [])

  // The child's chat run ends slightly before its subagent run is finalized,
  // so keep refreshing the run until it reaches a terminal status.
  useEffect(() => {
    if (activeSubagentRun == null || streaming || isTerminalSubagentStatus(activeSubagentRun.status)) return
    const runId = activeSubagentRun.id
    const epoch = viewEpochRef.current
    const timer = window.setTimeout(() => {
      void getSubagentRun(runId).then(run => {
        if (epoch === viewEpochRef.current) setActiveSubagentRun(run)
      }).catch(() => {})
    }, 1500)
    return () => window.clearTimeout(timer)
  }, [activeSubagentRun, streaming])

  const loadHistory = useCallback(async (targetSessionId: number, signal?: AbortSignal, epoch = viewEpochRef.current, preserveBranch = false, syncAuthorization = true) => {
    const request = ++historyRequestRef.current
    const branchRevision = branchRevisionRef.current
    const stream = streamAbortRef.current
    const isCurrent = () => !signal?.aborted && epoch === viewEpochRef.current
      && currentSessionRef.current === targetSessionId && request === historyRequestRef.current
      && stream === streamAbortRef.current && branchRevision === branchRevisionRef.current
    const h = await getHistory(targetSessionId, signal, preserveBranch && selectedBranchRef.current ? selectedLeafRef.current : null)
    if (!isCurrent()) return
    const run = h.session.ParentSubagentRunID == null ? null : await getSubagentRun(h.session.ParentSubagentRunID, signal)
    if (!isCurrent()) return
    setActiveSession(h.session)
    setActiveSubagentRun(run)
    setMessages(h.messages)
    loadedHistoryRef.current = { sessionId: targetSessionId, messages: h.messages }
    composerDrafts.reconcile(draftKey(targetSessionId, null), h.messages)
    const loadedSummaries = h.summaries ?? []
    const leaf = preserveBranch && selectedBranchRef.current ? selectedLeafRef.current : h.session.ActiveLeafMessageID
    const known = loadedSummariesRef.current
    loadedSummariesRef.current = { sessionId: targetSessionId, leaf, ids: new Set(loadedSummaries.map(summaryId)) }
    const added = known?.sessionId === targetSessionId ? loadedSummaries.map(summaryId).filter(id => !known.ids.has(id)) : []
    // Automatic compaction must not fold messages away from someone reading
    // them. Another branch brings its own summaries, which are not new.
    if (added.length > 0 && !stuckRef.current && messagesPaneRef.current
      && activePath(leaf, buildById(h.messages)).some(message => message.ID === known?.leaf)) {
      scrollAnchorRef.current = readingAnchor(messagesPaneRef.current)
      setFoldOverrides(current => new Map([...current, ...added.map(id => [id, false] as const)]))
    }
    setSummaries(loadedSummaries)
    setGoal(h.goal ?? null)
    // Read at commit time: the run can be acknowledged while this request is in
    // flight, so a stale response must not retire the bubble early and a fresh
    // one must retire it even if the id swap has not been applied yet.
    const acceptedInputId = acceptedInputIdRef.current
    setOptimisticUserMessage(message => optimisticMessageRedundant(message, h.messages, acceptedInputId) ? null : message)
    if (!preserveBranch || !selectedBranchRef.current) setLocalLeafId(h.session.ActiveLeafMessageID)
    if (syncAuthorization) setAuthorizationMode(h.auto_approve ? 'allowAll' : 'askEachTime')
    const owner = `session:${targetSessionId}`
    if (optionsOwnerRef.current !== owner) {
      setGenerationOptions({
        reasoningEffort: composerReasoningEffort(h.session.ReasoningEffort || h.reasoning_effort),
        webSearch: h.session.EnableWebSearch ?? false,
      })
      optionsOwnerRef.current = owner
    }
  }, [stuckRef])

  const showCommandOutcome = useCallback((data: SendMessageResponse, targetSessionId: number) => {
    if (data.session_target && data.draft) composerDrafts.giveBack(draftKey(data.session_target.id, null), draftFromMessage(data.draft))
    // A command may have changed the stored options, such as /switch identity,
    // so the next history load reads them again.
    if (data.command_response) optionsOwnerRef.current = null
    if (data.summary) {
      setSummaryResult({ sessionId: data.session_target?.id ?? targetSessionId, outcome: data.command_response ?? '', text: data.summary })
      setStuck(true)
    } else if (data.command_response) setCommandResponse({ sessionId: data.session_target?.id ?? targetSessionId, text: data.command_response })
  }, [setStuck])

  // Swaps the streamed reply for the stored one in a single commit: clearing
  // the stream before the history arrives would blank the list and jolt the
  // scroll position.
  const settleStream = useCallback(async (targetSessionId: number, epoch: number, isCurrent: () => boolean, leafId: number | undefined) => {
    if (leafId != null && !stuckRef.current) setReasoningOpenMessageId(leafId)
    try {
      await loadHistory(targetSessionId, undefined, epoch, true)
    } catch (cause) {
      if (isCurrent()) setError(String(cause))
    }
    if (!isCurrent()) return false
    if (leafId != null && !selectedBranchRef.current) setLocalLeafId(leafId)
    clearStreamingPresentation()
    // A pending instruction belongs to the run that just ended; re-read the
    // server so an unclaimed instruction stops showing as cancellable and a
    // successor run's state is picked up.
    void refreshSteering(targetSessionId)
    return true
  }, [clearStreamingPresentation, loadHistory, refreshSteering, stuckRef])

  // Automatic approval is runtime state on the server, so a draft always starts
  // from the asking default and only carries "allow all" into createSession.
  useEffect(() => {
    if (resolvedSessionId == null) setAuthorizationMode('askEachTime')
  }, [resolvedSessionId])

  useEffect(() => {
    const controller = new AbortController()
    if (resolvedSessionId == null) {
      setMessages([])
      setLocalLeafId(null)
    } else if (!sendOwnsSession(streamAbortRef.current != null, streamSessionRef.current, resolvedSessionId)) {
      // A new session's first message changes resolvedSessionId while its send
      // is starting. Loading history here can render the persisted user message
      // before the acknowledgement retires the optimistic bubble; the send's
      // acceptance and settle paths already refresh history.
      void loadHistory(resolvedSessionId, controller.signal).catch((cause: unknown) => {
        if (!controller.signal.aborted) setError(String(cause))
      })
    }
    setRegeneratingMessageId(null)
    // A command that switches session reports the status of the new one there.
    setCommandResponse(response => response?.sessionId === resolvedSessionId ? response : null)
    setReplayedMessages([])
    setError(null)
    setUploadWarnings([])
    setPendingSteering(null)
    return () => controller.abort()
  }, [resolvedSessionId, loadHistory])

  useEffect(() => {
    if (resolvedSessionId == null) return
    let disposed = false
    let controller: AbortController | null = null
    const epoch = viewEpochRef.current
    // Idle ticks skip the full history fetch unless something can have
    // changed: a run is active, or the user just returned to the tab.
    let refreshRequested = false
    const discovery = startIdleDiscovery(async () => {
      if (streamAbortRef.current != null) return
      const refresh = refreshRequested
      refreshRequested = false
      controller = new AbortController()
      const requestController = controller
      let attached = false
      let completedLeafId: number | undefined
      const isCurrent = () => !disposed && !requestController.signal.aborted
        && epoch === viewEpochRef.current && currentSessionRef.current === resolvedSessionId
        && (!attached || streamAbortRef.current === requestController)
      try {
        const run = await getActiveChatRun(resolvedSessionId, requestController.signal)
        if (!isCurrent() || streamAbortRef.current != null) return
        if (run == null && !refresh) return
        // On focus/visibility wakes, also catches runs which completed entirely between checks.
        await loadHistory(resolvedSessionId, requestController.signal, epoch, true, false)
        if (!isCurrent() || streamAbortRef.current != null || run == null) return
        streamAbortRef.current = requestController
        streamSessionRef.current = resolvedSessionId
        attached = true
        runControlRef.current = { controller: requestController, runId: run.id, stop: false }
        setStreaming(true)
        setAttachedSummarize(run.kind === 'summarize')
        const steering = await getSteering(resolvedSessionId).catch((cause: unknown) => {
          if (isCurrent()) setError(String(cause))
          return null
        })
        if (!isCurrent()) return
        setPendingSteering(steering?.run_id == null || steering.text == null || steering.mode == null
          ? null
          : { sessionId: resolvedSessionId, runId: steering.run_id, text: steering.text, mode: steering.mode })
        await consumeStream(streamRun(run.id, requestController.signal), requestController.signal, {
          setStreamingText,
          setStreamingActivities,
          onSessionUpdated,
          onSteeringUpdated: () => handleSteeringUpdated(resolvedSessionId),
          onDone: data => {
            if (!isCurrent()) return
            completedLeafId = data.message?.ID
            showCommandOutcome(data, resolvedSessionId)
            if (data.session_target) onSessionTarget?.(data.session_target)
          },
          onError: setError,
          isCurrent,
        })
      } catch (cause) {
        if (isCurrent()) setError(String(cause))
        throw cause
      } finally {
        if (attached && isCurrent()) {
          try {
            // Subscription may race finalization, or end without a done event.
            await settleStream(resolvedSessionId, epoch, isCurrent, completedLeafId)
          } finally {
            if (streamAbortRef.current === requestController) {
              streamAbortRef.current = null
              streamSessionRef.current = null
            }
          }
        }
      }
    }, () => document.visibilityState !== 'hidden')
    const wake = () => {
      refreshRequested = true
      discovery.wake()
    }
    discoveryWakeRef.current = wake
    window.addEventListener('focus', wake)
    document.addEventListener('visibilitychange', wake)
    return () => {
      disposed = true
      discovery.stop()
      if (discoveryWakeRef.current === wake) discoveryWakeRef.current = null
      controller?.abort()
      if (streamAbortRef.current === controller) streamAbortRef.current = null
      window.removeEventListener('focus', wake)
      document.removeEventListener('visibilitychange', wake)
    }
  }, [resolvedSessionId, onSessionUpdated, handleSteeringUpdated, settleStream, loadHistory, showCommandOutcome])

  useEffect(() => {
    void listConcierges(project ?? undefined).then(items => {
      setConcierges(items)
      if (isChoosingConcierge && !items.some(concierge => concierge.name === defaultConciergeId)) {
        const fallback = items[0]
        if (fallback) onDefaultConciergeResolved?.(fallback.name)
      }
    }).catch((cause: unknown) => setError(String(cause)))
  }, [project, isChoosingConcierge, defaultConciergeId, configurationRefreshKey, onDefaultConciergeResolved])

  useEffect(() => {
    void getConfigurationCatalog().then(catalog => {
      setPluginDescriptions(catalog.plugin_descriptions ?? {})
    }).catch(() => undefined)
  }, [configurationRefreshKey])

  // 历史加载 / 切换会话 / 编辑完成：整段内容被替换，直接瞬间跳到最新位置，
  // 避免从顶部做一次跨全高的平滑滚动（会给人“被硬控”的感觉）。
  useLayoutEffect(() => {
    if (searchParams.get('highlight') != null && highlightedMessageRef.current == null) return
    if (stuckRef.current) scrollToBottom()
  }, [messages, searchParams, scrollToBottom, stuckRef])

  // Scroll to and briefly highlight a message deep-linked via ?highlight=,
  // e.g. from a chat history search result. Guarded by a ref (rather than
  // just clearing the param) so re-renders while the id is still in flight
  // don't re-highlight, and clearing the param doesn't need to race removal
  // of the highlight class.
  useEffect(() => {
    const raw = searchParams.get('highlight')
    const highlightId = raw ? Number(raw) : null
    if (highlightId == null || Number.isNaN(highlightId) || highlightedMessageRef.current === highlightId) return
    const el = document.getElementById(`message-${highlightId}`)
    if (!el) return
    highlightedMessageRef.current = highlightId
    el.scrollIntoView({ block: 'center', behavior: 'smooth' })
    el.classList.add('message-highlighted')
    window.setTimeout(() => el.classList.remove('message-highlighted'), 2000)
    setSearchParams(params => { params.delete('highlight'); return params }, { replace: true })
  }, [messages, foldOverrides, searchParams, setSearchParams])

  const handleHeaderTitleSubmit = useCallback(async () => {
    if (resolvedSessionId == null) return
    const currentTitle = activeSession?.Title || `Session #${resolvedSessionId}`
    const title = headerTitleDraft.trim()
    if (!title || title === currentTitle) {
      setHeaderTitleDraft(currentTitle)
      return
    }
    try {
      const updated = await updateSession(resolvedSessionId, { title })
      setActiveSession(updated)
      setHeaderTitleDraft(updated.Title)
      onSessionUpdated?.(updated)
    } catch (cause) {
      setHeaderTitleDraft(currentTitle)
      setError(String(cause))
    }
  }, [activeSession, headerTitleDraft, onSessionUpdated, resolvedSessionId])

  const handleFilesChange = useCallback((next: File[]) => {
    // Restoring a message can exceed the limits; removing files must still work.
    const removing = next.length < pendingFiles.length
    const violation = removing ? null : fileLimitViolation(next)
    if (violation) {
      setFilesError(violation.kind === 'fileTooLarge'
        ? t('chat.files.fileTooLarge', { names: violation.names.join(', ') })
        : t(`chat.files.${violation.kind}`))
      return
    }
    setFilesError(null)
    setPendingFiles(next)
    composerDrafts.update(composerKey, { files: next })
  }, [composerKey, pendingFiles, t])

  const toggleSessionSetting = useCallback(async (kind: 'toolgroup' | 'plugin', key: 'tool_groups' | 'plugins', name: string, active: boolean) => {
    if (resolvedSessionId == null || streaming) return false
    try {
      await sendCommand(resolvedSessionId, `/${active ? 'activate' : 'deactivate'} ${kind} ${name}`)
      setActiveSession(current => {
        if (current == null) return current
        const names = active
          ? [...new Set([...current.Settings[key], name])]
          : current.Settings[key].filter(currentName => currentName !== name)
        return { ...current, Settings: { ...current.Settings, [key]: names } }
      })
      return true
    } catch (cause) {
      setError(String(cause))
      return false
    }
  }, [resolvedSessionId, streaming])

  // 联网 is gated by two things: the session's tool groups decide whether
  // web_search/web_fetch exist at all, and EnableWebSearch only mutes them.
  // Switching 联网 on therefore has to make sure the group is there: a draft
  // carries it into createSession, and a live session activates it with the
  // same command the tools menu issues. Resolves to whether the group is there.
  const enableWebToolGroup = useCallback(async () => {
    if (resolvedSessionId == null) {
      setDraftToolGroups(current => supportsWebSearch(current) ? current : [...current, WEB_TOOL_GROUP])
      return true
    }
    if (supportsWebSearch(activeSession?.Settings.tool_groups)) return true
    return toggleSessionSetting('toolgroup', 'tool_groups', WEB_TOOL_GROUP, true)
  }, [activeSession, resolvedSessionId, toggleSessionSetting])

  const persistGenerationOptions = useCallback((options: GenerationOptions) => {
    setGenerationOptions(options)
    if (resolvedSessionId == null) return
    void updateSession(resolvedSessionId, {
      reasoningEffort: options.reasoningEffort,
      enableWebSearch: options.webSearch,
    }).catch((cause: unknown) => setError(String(cause)))
  }, [resolvedSessionId])

  const handleReasoningEffortChange = useCallback((reasoningEffort: ReasoningEffort) => {
    persistGenerationOptions({ ...generationOptions, reasoningEffort })
  }, [generationOptions, persistGenerationOptions])

  const handleWebSearchToggle = useCallback(async (enabled: boolean) => {
    // Without the tool group the flag would record 联网 as on while it is not.
    if (enabled && !(await enableWebToolGroup())) return
    // 联网 is remembered per Concierge so sessions started from it later reuse
    // the choice instead of inheriting another Concierge's state.
    const concierge = activeSession?.SourceConcierge ?? newSessionConcierge?.name
    if (concierge != null) rememberWebSearchPreference(concierge, enabled)
    persistGenerationOptions({ ...generationOptions, webSearch: enabled })
  }, [activeSession, enableWebToolGroup, generationOptions, newSessionConcierge, persistGenerationOptions])

  // The command list is static and needs no session, so it loads once and
  // works in a new chat or while a turn is streaming. After a failure only the
  // explicit retry fetches again, so typing does not hammer a failing endpoint.
  const handleCommandHelpRequest = useCallback(async (retry = false) => {
    if (commandHelp != null || commandHelpLoading || (commandHelpFailed && !retry)) return
    setCommandHelpLoading(true)
    setCommandHelpFailed(false)
    try {
      const data = await getCommandHelp()
      setCommandHelp(data.help)
    } catch {
      setCommandHelpFailed(true)
    } finally {
      setCommandHelpLoading(false)
    }
  }, [commandHelp, commandHelpFailed, commandHelpLoading])

  const handleToolGroupToggle = useCallback((toolGroup: string, active: boolean) =>
    toggleSessionSetting('toolgroup', 'tool_groups', toolGroup, active), [toggleSessionSetting])

  const handlePluginToggle = useCallback((plugin: string, active: boolean) =>
    toggleSessionSetting('plugin', 'plugins', plugin, active), [toggleSessionSetting])

  // Accepts a file drag while idle, claiming the event; returns false for
  // drags the composer should ignore.
  const acceptFileDrag = useCallback((event: DragEvent<HTMLDivElement>) => {
    if (streaming || !Array.from(event.dataTransfer.types).includes('Files')) return false
    event.preventDefault()
    return true
  }, [streaming])

  const handleDragEnter = useCallback((event: DragEvent<HTMLDivElement>) => {
    if (acceptFileDrag(event)) setDragDepth(depth => depth + 1)
  }, [acceptFileDrag])
  const handleDragOver = useCallback((event: DragEvent<HTMLDivElement>) => {
    if (acceptFileDrag(event)) event.dataTransfer.dropEffect = 'copy'
  }, [acceptFileDrag])
  const handleDragLeave = useCallback((event: DragEvent<HTMLDivElement>) => {
    if (acceptFileDrag(event)) setDragDepth(depth => Math.max(0, depth - 1))
  }, [acceptFileDrag])
  const handleDrop = useCallback((event: DragEvent<HTMLDivElement>) => {
    if (!acceptFileDrag(event)) return
    setDragDepth(0)
    handleFilesChange([...pendingFiles, ...Array.from(event.dataTransfer.files)])
  }, [acceptFileDrag, handleFilesChange, pendingFiles])

  // Derived once per message-tree change rather than on every streamed token.
  const childrenMap = useMemo(() => buildChildrenMap(messages), [messages])
  const path = useMemo(() => activePath(localLeafId, buildById(messages)), [messages, localLeafId])
  const displayMessages = useMemo(() => groupToolChains(path), [path])
  const spans = useMemo(() => summarySpans(path, summaries), [path, summaries])
  const isFolded = useCallback((id: string) => foldOverrides.get(id) ?? historyView === 'condensed', [foldOverrides, historyView])
  const rows = useMemo(() => transcriptRows(path, spans, isFolded), [path, spans, isFolded])
  const lastAssistantId = useMemo(
    () => displayMessages.findLast(item => item.message.Role === 'assistant')?.message.ID,
    [displayMessages],
  )
  // Regenerating or continuing shows its progress in place of the message,
  // unless that message is folded.
  const progressMessageId = regeneratingMessageId ?? continuingMessageId
  const progressInPlace = progressMessageId != null && rows.some(row => row.kind === 'message' && row.item.message.ID === progressMessageId)

  const keepScrollPosition = useCallback((anchor: ScrollAnchor | null) => {
    if (!stuckRef.current) scrollAnchorRef.current = anchor
  }, [stuckRef])

  const handleHistoryViewChange = useCallback((view: HistoryView) => {
    if (messagesPaneRef.current) keepScrollPosition(readingAnchor(messagesPaneRef.current))
    localStorage.setItem(HISTORY_VIEW_STORAGE_KEY, view)
    setHistoryView(view)
    setFoldOverrides(new Map())
  }, [keepScrollPosition])

  const handleFoldedChange = useCallback((id: string, folded: boolean) => {
    const pane = messagesPaneRef.current
    const card = pane?.querySelector(`[data-summary-id="${id}"]`)
    setStuck(false)
    if (pane && card) {
      // The messages appear above the card, so leave room to see them.
      const top = card.getBoundingClientRect().top - pane.getBoundingClientRect().top
      scrollAnchorRef.current = { summaryId: id, top: folded ? top : Math.max(top, pane.clientHeight / 2) }
    }
    setFoldOverrides(current => new Map(current).set(id, folded))
  }, [setStuck])

  // Restores the reading position after spans were folded or unfolded.
  useLayoutEffect(() => {
    const anchor = scrollAnchorRef.current
    const pane = messagesPaneRef.current
    scrollAnchorRef.current = null
    if (!anchor || !pane) return
    const find = (id: string) => pane.querySelector(`[data-summary-id="${id}"]`)
    let row = anchor.summaryId != null ? find(anchor.summaryId) : pane.querySelector(`[data-row-message-id="${anchor.messageId}"]`)
    let top = anchor.top
    if (!row) {
      // The row was folded, so its summary takes the place it was read at.
      const index = path.findIndex(message => message.ID === anchor.messageId)
      const span = spans.find(span => index >= span.start && index < span.end)
      row = span ? find(span.id) : null
      top = Math.max(top, HISTORY_NAV_TARGET_OFFSET)
    }
    if (row) pane.scrollTop += row.getBoundingClientRect().top - pane.getBoundingClientRect().top - top
  }, [path, rows, spans])

  // Brings a summary that a command just created into view.
  const resultSummaryId = summaryResult?.sessionId === resolvedSessionId
    ? spans.findLast(span => span.summary.content === summaryResult?.text)?.id
    : undefined
  useLayoutEffect(() => {
    const pane = messagesPaneRef.current
    if (resultSummaryId == null || shownSummaryResultRef.current === summaryResult || !pane) return
    const card = pane.querySelector<HTMLElement>(`[data-summary-id="${resultSummaryId}"]`)
    if (!card) return
    shownSummaryResultRef.current = summaryResult
    setStuck(false)
    pane.scrollTop = messageScrollTop(pane, card) - HISTORY_NAV_TARGET_OFFSET
  }, [resultSummaryId, rows, setStuck, summaryResult])

  // Unfolds the span that holds the message a search result links to.
  useEffect(() => {
    const index = path.findIndex(message => String(message.ID) === searchParams.get('highlight'))
    const span = spans.find(span => index >= span.start && index < span.end)
    if (span && isFolded(span.id)) setFoldOverrides(current => new Map(current).set(span.id, false))
  }, [isFolded, path, searchParams, spans])

  const dismissBtwAnswer = useCallback(() => {
    btwAbortRef.current?.abort()
    btwAbortRef.current = null
    setBtwAnswer(null)
  }, [])

  // askBtwQuestion runs an ephemeral aside. It deliberately shares nothing
  // with the main run: no streaming state, no optimistic message, no history
  // reload, and a separate abort controller that is replaced by the next ask.
  const askBtwQuestion = useCallback(async (question: string) => {
    const targetSessionId = resolvedSessionId
    if (targetSessionId == null) {
      setError(t('chat.btw.requiresSession'))
      return false
    }
    const epoch = viewEpochRef.current

    btwAbortRef.current?.abort()
    const controller = new AbortController()
    btwAbortRef.current = controller
    const id = ++btwSeqRef.current
    setError(null)
    setBtwAnswer({ id, sessionId: targetSessionId, question, text: '', status: 'streaming' })
    // The card renders at the bottom; follow it there.
    setStuck(true)
    const update = (patch: (answer: BtwAnswer) => BtwAnswer) =>
      setBtwAnswer(current => current && current.id === id ? patch(current) : current)

    try {
      for await (const event of streamBtwQuestion(targetSessionId, question, localLeafId, controller.signal)) {
        if (controller.signal.aborted || epoch !== viewEpochRef.current || currentSessionRef.current !== targetSessionId) return true
        if (event.type === 'delta') update(answer => ({ ...answer, text: answer.text + event.data }))
        else if (event.type === 'error') {
          update(answer => ({ ...answer, status: 'error', error: event.data }))
          return false
        }
        else if (event.type === 'done') update(answer => ({ ...answer, status: 'done' }))
      }
      update(answer => answer.status === 'streaming' ? { ...answer, status: 'done' } : answer)
      return true
    } catch (cause) {
      // A dismissed or replaced question was given up on purpose.
      if (controller.signal.aborted) return true
      update(answer => ({ ...answer, status: 'error', error: String(cause) }))
      return false
    } finally {
      if (btwAbortRef.current === controller) btwAbortRef.current = null
    }
  }, [resolvedSessionId, localLeafId, t, setStuck])

  const userMessageNavigationItems = useMemo(() => {
    const items: UserMessageNavigationItem[] = rows
      .flatMap(row => row.kind === 'message' && row.item.message.Role === 'user' ? [row.item] : [])
      .map((item, index) => ({
        id: item.message.ID,
        summary: summarizeUserMessage(item.message.Content),
        index: index + 1,
      }))
    if (optimisticUserMessage) {
      items.push({
        id: optimisticUserMessage.ID,
        summary: summarizeUserMessage(optimisticUserMessage.Content),
        index: items.length + 1,
      })
    }
    return items
  }, [rows, optimisticUserMessage])
  const userMessageNavigationRef = useRef(userMessageNavigationItems)
  userMessageNavigationRef.current = userMessageNavigationItems

  const syncScrollNavigation = useCallback(() => {
    const pane = messagesPaneRef.current
    if (!pane) return
    const distanceFromBottom = pane.scrollHeight - pane.scrollTop - pane.clientHeight
    const isNavigationVisible = pane.scrollTop >= HISTORY_NAV_TOP_THRESHOLD && distanceFromBottom >= HISTORY_NAV_BOTTOM_THRESHOLD
    setShowBackToBottom(isNavigationVisible)
    const items = userMessageNavigationRef.current
    const selectedId = navigationSelectionRef.current?.id
    const selected = items.find(item => item.id === selectedId)
    if (selected) {
      navigationSelectionRef.current = selected
      setPreviousUserMessage(current => sameNavigationItem(current, selected) ? current : selected)
      const target = navigationTargetRef.current
      if (target && Math.abs(pane.scrollTop - target.top) <= 1) navigationTargetRef.current = null
      return
    }
    navigationSelectionRef.current = null
    navigationTargetRef.current = null
    if (!isNavigationVisible) {
      lockedUserMessageIdRef.current = null
      setPreviousUserMessage(null)
      return
    }

    const elements = new Map(Array.from(pane.querySelectorAll<HTMLElement>('[data-user-message-id]')).map(element => [
      Number(element.dataset.userMessageId),
      element,
    ]))
    let candidate: UserMessageNavigationItem | null = null
    for (const item of items) {
      const element = elements.get(item.id)
      if (element && messageScrollTop(pane, element) <= pane.scrollTop + 1) candidate = item
      else if (element) break
    }

    const lockedId = lockedUserMessageIdRef.current
    if (lockedId != null) {
      const lockedElement = elements.get(lockedId)
      const lockedItem = items.find(item => item.id === lockedId)
      const movedUpPastTarget = lockedElement && pane.scrollTop < messageScrollTop(pane, lockedElement) - HISTORY_NAV_UNLOCK_DISTANCE
      const movedDownToLaterMessage = lockedItem && candidate && candidate.index > lockedItem.index
      if (lockedElement && lockedItem && !movedUpPastTarget && !movedDownToLaterMessage) {
        setPreviousUserMessage(current => sameNavigationItem(current, lockedItem) ? current : lockedItem)
        return
      }
      lockedUserMessageIdRef.current = null
    }

    setPreviousUserMessage(current => sameNavigationItem(current, candidate) ? current : candidate)
  }, [])

  useLayoutEffect(() => {
    syncScrollNavigation()
  }, [messages, rows, localLeafId, optimisticUserMessage, syncScrollNavigation])

  useEffect(() => {
    const pane = messagesPaneRef.current
    if (!pane) return
    const observer = new ResizeObserver(syncScrollNavigation)
    observer.observe(pane)
    return () => observer.disconnect()
  }, [syncScrollNavigation])

  const scrollToUserMessage = useCallback((item: UserMessageNavigationItem, preserveSelection: boolean) => {
    const pane = messagesPaneRef.current
    if (!pane) return
    const target = pane.querySelector<HTMLElement>(`[data-user-message-id="${item.id}"]`)
    if (!target) return
    const top = Math.max(0, Math.min(pane.scrollHeight - pane.clientHeight, messageScrollTop(pane, target) - HISTORY_NAV_TARGET_OFFSET))
    lockedUserMessageIdRef.current = item.id
    if (preserveSelection) {
      navigationSelectionRef.current = item
      navigationTargetRef.current = { id: item.id, top }
      setPreviousUserMessage(item)
    }
    setStuck(false)
    pane.scrollTo({ top, behavior: 'smooth' })
  }, [setStuck])

  const handlePreviousUserMessageClick = useCallback(() => {
    if (previousUserMessage) scrollToUserMessage(previousUserMessage, false)
  }, [previousUserMessage, scrollToUserMessage])

  const handleAdjacentUserMessageClick = useCallback((direction: -1 | 1) => {
    const current = navigationSelectionRef.current ?? previousUserMessage
    const target = adjacentUserMessage(userMessageNavigationRef.current, current?.id, direction)
    if (target) scrollToUserMessage(target, true)
  }, [previousUserMessage, scrollToUserMessage])

  const releaseNavigationSelection = useCallback(() => {
    if (!navigationSelectionRef.current) return
    navigationSelectionRef.current = null
    navigationTargetRef.current = null
    lockedUserMessageIdRef.current = null
    syncScrollNavigation()
  }, [syncScrollNavigation])

  useEffect(() => {
    navigationSelectionRef.current = null
    navigationTargetRef.current = null
    lockedUserMessageIdRef.current = null
    syncScrollNavigation()
  }, [localLeafId, syncScrollNavigation])

  const handleBackToBottom = useCallback(() => {
    const pane = messagesPaneRef.current
    if (!pane) return
    lockedUserMessageIdRef.current = null
    navigationSelectionRef.current = null
    navigationTargetRef.current = null
    stuckRef.current = true
    pane.scrollTo({ top: pane.scrollHeight, behavior: 'smooth' })
  }, [stuckRef])

  const handlePaneScroll = useCallback(() => {
    handleStickScroll()
    syncScrollNavigation()
  }, [handleStickScroll, syncScrollNavigation])
  useEffect(() => {
    if (resolvedSessionId != null || newSessionConcierge == null) return
    setDraftToolGroups(newSessionConcierge.default_tool_groups)
    setDraftPlugins(newSessionConcierge.default_plugins)
  }, [newSessionConcierge, resolvedSessionId])

  // A draft starts from the selected Concierge's Identity defaults rather than
  // from the session the user was just looking at. Its options belong to one
  // (project, Concierge) pair, so edits made during the draft survive
  // re-renders while picking another Concierge re-applies its defaults.
  useEffect(() => {
    if (resolvedSessionId != null || newSessionConcierge == null) return
    const owner = `draft:${project ?? ''}\u0000${newSessionConcierge.name}`
    if (optionsOwnerRef.current === owner) return
    optionsOwnerRef.current = owner
    setGenerationOptions(conciergeComposerOptions(newSessionConcierge))
  }, [newSessionConcierge, project, resolvedSessionId])

  const stopActiveRun = useCallback(async () => {
    if (resolvedSessionId == null) return
    // A subagent child is stopped through its subagent run, which then ends
    // as cancelled and keeps its partial output; cancelling only the child's
    // chat run would record the delegation as failed.
    const subagentRunId = activeSession?.ID === resolvedSessionId ? activeSession.ParentSubagentRunID : null
    try {
      const control = runControlRef.current
      if (control == null || control.controller !== streamAbortRef.current) return
      control.stop = true
      if (subagentRunId != null) {
        await cancelSubagentRun(subagentRunId)
      } else if (control.runId != null) {
        await cancelChatRun(control.runId)
      }
      // Keep observing: aborting a request is not proof the run was cancelled.
    } catch (cause) {
      setError(String(cause))
    }
  }, [resolvedSessionId, activeSession, clearStreamingPresentation])

  // Returns whether the server took the message, which includes a run that
  // fails later: its input is part of the history by then. unsentId names the
  // composer draft being sent.
  const handleSend = useCallback(async (text: string, files: File[] = [], leafOverride?: number | null, unsentId?: string): Promise<boolean> => {
    let delivered = false
    // A refused message was not stored, whatever the history looks like.
    const returnRejected = (cause: unknown) => {
      if (!delivered && unsentId != null && isRejection(cause)) composerDrafts.failed(unsentId)
    }
    const markDelivered = () => {
      delivered = true
      if (unsentId != null) composerDrafts.delivered(unsentId)
    }
    // /btw is an ephemeral aside, not a turn. Intercept it before the
    // steering branch so it works while the main run is streaming. Edit-resend
    // passes leafOverride, which keeps edited text from being reinterpreted.
    const btwQuestion = leafOverride === undefined ? parseBtwCommand(text) : null
    if (btwQuestion !== null && activeSession?.ParentSubagentRunID == null) {
      if (files.length > 0) {
        setError(t('chat.btw.attachmentsUnsupported'))
        return false
      }
      if (btwQuestion === '') {
        setError(t('chat.btw.usage'))
        return false
      }
      return askBtwQuestion(btwQuestion)
    }
    // Everything but /stop typed into a live subagent child is steering text.
    const isCommand = text.trimStart().startsWith('/') && activeSession?.ParentSubagentRunID == null
    if (streaming && resolvedSessionId != null && text.trim() === '/stop') {
      await stopActiveRun()
      return true
    }
    if (streaming && resolvedSessionId != null && !isCommand) {
      if (files.length > 0) {
        setError(t('chat.compose.steeringFilesUnsupported'))
        return false
      }
      const targetSessionId = resolvedSessionId
      const epoch = viewEpochRef.current
      try {
        const eventsBefore = steeringEventsRef.current
        const response = await putSteering(targetSessionId, text, steeringMode)
        markDelivered()
        if (currentSessionRef.current !== targetSessionId || epoch !== viewEpochRef.current || response.run_id == null) return true
        setPendingSteering({ sessionId: targetSessionId, runId: response.run_id, text: response.text ?? text, mode: response.mode ?? steeringMode })
        // A claim may have taken this instruction while the PUT was in
        // flight; the refresh started by that event predates this write and
        // is discarded, so read the server's state once more.
        if (steeringEventsRef.current !== eventsBefore) void refreshSteering(targetSessionId)
      } catch (cause) {
        returnRejected(cause)
        if (currentSessionRef.current === targetSessionId && epoch === viewEpochRef.current) setError(String(cause))
      }
      return delivered
    }
    if (resolvedSessionId == null && text.trimStart().startsWith('/stop')) {
      return true
    }

    const leafId = leafOverride !== undefined ? leafOverride : localLeafId
    const previousLeafId = localLeafId
    const previousBranchSelected = selectedBranchRef.current
    setUnsentEdit(null)
    branchRevisionRef.current++
    selectedBranchRef.current = false
    if (leafOverride !== undefined) setLocalLeafId(leafId ?? null)
    setCommandResponse(null)
    setSummaryResult(null)
    setReplayedMessages([])
    setError(null)
    setStreaming(true)
    setStreamingText('')
    setStreamingActivities([])
    setStuck(true)
    acceptedInputIdRef.current = null
    setOptimisticUserMessage({
      ID: -Date.now(),
      SessionID: resolvedSessionId ?? 0,
      ParentMessageID: leafId ?? null,
      Timestamp: new Date().toISOString(),
      Role: 'user',
      Content: pendingAttachmentPrefix(files) + text,
      Status: 'complete',
      ReasoningContent: '',
      ToolCalls: null,
      ToolCallID: '',
	  Attachments: [],
    })

    const controller = new AbortController()
    streamAbortRef.current = controller
    const control = { controller, runId: null as number | null, stop: false }
    runControlRef.current = control
    let targetSessionId = resolvedSessionId
    streamSessionRef.current = targetSessionId
		const epoch = viewEpochRef.current
		const isCurrent = () => !controller.signal.aborted && streamAbortRef.current === controller && epoch === viewEpochRef.current && currentSessionRef.current === targetSessionId
    let switchedSession = false
		let completed = false
    try {
      if (targetSessionId == null) {
        if (!selectedConcierge) {
          throw new Error(t('chat.concierge.selectBeforeStarting'))
        }
        if (project == null) throw new Error('No project selected')
        // "allow all" is runtime state on the server, so it is seeded with the
        // session instead of being patched in after the session exists.
        const created = await createSession(selectedConcierge.name, project, draftToolGroups, draftPlugins, authorizationMode === 'allowAll')
        targetSessionId = created.ID
        setActiveSession(created)
        optionsOwnerRef.current = `session:${created.ID}`
        createdSessionRef.current = created.ID
        if (unsentId != null) composerDrafts.moveToSession(unsentId, draftKey(created.ID, project))
        setResolvedSessionId(created.ID)
        streamSessionRef.current = created.ID
        onSessionCreated?.(created.ID)
        // The backend seeds a new session with the Concierge's Identity
        // defaults, so only persist composer values the user changed away
        // from them (sessionOptionOverrides returns null when they match).
        const overrides = sessionOptionOverrides(created, generationOptions)
        if (overrides != null) setActiveSession(await updateSession(created.ID, overrides))
      }

      const gen = streamMessage(targetSessionId, text, leafId, files, generationOptions, controller.signal, async run => {
        markDelivered()
        control.runId = run.id
        // Honor an early Stop even if this view was left while acceptance arrived.
        if (control.stop) await cancelChatRun(run.id)
        // The 202 is sent only after the input is durable. Record its id outside
        // React state: on a new session's first message the route change races
        // this callback, so isCurrent() may still be false while the optimistic
        // bubble is mounted. loadHistory reads the ref when its response
        // commits, so any history load can retire the bubble. Still require
        // this send to be live: a late callback (e.g. after cancelChatRun)
        // must not write into a later send's state.
        if (streamAbortRef.current !== controller || epoch !== viewEpochRef.current) return
        const inputMessageId = run.input_message_id ?? null
        acceptedInputIdRef.current = inputMessageId
        if (inputMessageId != null) {
          setOptimisticUserMessage(message => message == null ? null : { ...message, ID: inputMessageId })
          if (isCurrent()) await loadHistory(targetSessionId!, controller.signal, epoch, true)
        }
      }, markDelivered)
      await consumeStream(gen, controller.signal, {
        setStreamingText,
        setStreamingActivities,
        onSessionUpdated,
        onSteeringUpdated: () => handleSteeringUpdated(targetSessionId),
        onDone: async data => {
          showCommandOutcome(data, targetSessionId!)
          setReplayedMessages(data.replayed_messages ?? [])
          if (data.session_target) {
			switchedSession = true
            onSessionTarget?.(data.session_target)
            return
          }
          const uploads = data.metadata?.uploads as UploadResult | undefined
          setUploadWarnings(uploads?.warnings ?? [])
          if (!isCurrent()) return
          completed = true
          await settleStream(targetSessionId!, epoch, isCurrent, data.message?.ID)
        },
        onError: setError,
			isCurrent,
      })
    } catch (cause) {
      returnRejected(cause)
      if (leafOverride !== undefined) setLocalLeafId(previousLeafId)
      if (!delivered) selectedBranchRef.current = previousBranchSelected
      if (!controller.signal.aborted) setError(String(cause))
    } finally {
      if (streamAbortRef.current === controller) streamAbortRef.current = null
      if (!completed && !switchedSession && targetSessionId != null && currentSessionRef.current === targetSessionId && epoch === viewEpochRef.current) {
        try { await loadHistory(targetSessionId, undefined, epoch, true) }
        catch (cause) { if (epoch === viewEpochRef.current) setError(String(cause)) }
      }
      if (currentSessionRef.current === targetSessionId && epoch === viewEpochRef.current) {
        clearStreamingPresentation()
        setPendingSteering(null)
        discoveryWakeRef.current?.()
      }
    }
    return delivered
  }, [clearStreamingPresentation, resolvedSessionId, selectedConcierge, project, localLeafId, loadHistory, onSessionCreated, onSessionUpdated, handleSteeringUpdated, refreshSteering, onSessionTarget, showCommandOutcome, generationOptions, draftToolGroups, draftPlugins, steeringMode, stopActiveRun, streaming, authorizationMode, activeSession, askBtwQuestion, t, setStuck, settleStream])

  const handleComposerSend = useCallback(async (text: string, files: File[], attachmentPrefix: string) => {
    const history = loadedHistoryRef.current
    // Before the history is loaded, an older message with the same text must
    // not pass for this one.
    const knownMessageId = resolvedSessionId == null ? 0
      : history?.sessionId !== resolvedSessionId ? Number.MAX_SAFE_INTEGER
        : history.messages.reduce((latest, message) => Math.max(latest, message.ID), 0)
    const unsentId = composerDrafts.send(composerKey, { text, attachmentPrefix, files }, knownMessageId)
    if (await handleSend(attachmentPrefix + text, files, undefined, unsentId)) composerDrafts.delivered(unsentId)
    else {
      // A failed send has just reloaded the history of the session it was for.
      const latest = loadedHistoryRef.current
      const sentHere = latest != null && currentSessionRef.current === latest.sessionId && (resolvedSessionId ?? latest.sessionId) === latest.sessionId
      composerDrafts.failed(unsentId, sentHere ? latest.messages : [])
    }
  }, [composerKey, handleSend, resolvedSessionId])

  const handleEditResend = useCallback(async (message: ChatMessage, text: string) => {
    // Cleared first, so that failing again with the same text reopens the editor.
    setUnsentEdit(null)
    if (!await handleSend(text, [], message.ParentMessageID)) setUnsentEdit({ messageId: message.ID, text })
  }, [handleSend])

  const runExistingSessionStream = useCallback(async (
    messageId: number,
    createStream: (signal: AbortSignal, onAccepted: (run: ChatRun) => Promise<void>) => AsyncGenerator<StreamEvent>,
    setActiveMessageId: Dispatch<SetStateAction<number | null>>,
  ) => {
    if (resolvedSessionId == null) return

    setError(null)
    setStreaming(true)
    setStreamingText('')
    setStreamingActivities([])
    setActiveMessageId(messageId)
    setStuck(true)
    const controller = new AbortController()
    streamAbortRef.current = controller
    runControlRef.current = { controller, runId: null, stop: false }
    streamSessionRef.current = resolvedSessionId
    const epoch = viewEpochRef.current
    const isCurrent = () => !controller.signal.aborted && streamAbortRef.current === controller && epoch === viewEpochRef.current && currentSessionRef.current === resolvedSessionId
    let completed = false
    try {
      const control = runControlRef.current!
      await consumeStream(createStream(controller.signal, async run => {
        control.runId = run.id
        if (control.stop) await cancelChatRun(run.id)
      }), controller.signal, {
        setStreamingText,
        setStreamingActivities,
        onSessionUpdated,
        onSteeringUpdated: () => handleSteeringUpdated(resolvedSessionId),
        onDone: async data => {
          if (!isCurrent()) return
          completed = true
          showCommandOutcome(data, resolvedSessionId)
          if (data.session_target) {
            onSessionTarget?.(data.session_target)
            return
          }
          if (await settleStream(resolvedSessionId, epoch, isCurrent, data.message?.ID)) setActiveMessageId(null)
        },
        onError: setError,
        isCurrent,
      })
    } catch (cause) {
      if (!controller.signal.aborted) setError(String(cause))
    } finally {
      if (streamAbortRef.current === controller) streamAbortRef.current = null
      if (currentSessionRef.current === resolvedSessionId && epoch === viewEpochRef.current) {
        if (!completed) {
          try { await loadHistory(resolvedSessionId, undefined, epoch, true) }
          catch (cause) { if (epoch === viewEpochRef.current) setError(String(cause)) }
        }
        setStreaming(false)
		setPendingSteering(null)
        setStreamingText('')
        setStreamingActivities([])
        setActiveMessageId(null)
        discoveryWakeRef.current?.()
      }
    }
  }, [loadHistory, onSessionTarget, onSessionUpdated, handleSteeringUpdated, resolvedSessionId, setStuck, settleStream, showCommandOutcome])

  const handleRegenerate = useCallback(async (messageId: number) => {
    if (resolvedSessionId == null) return
    await runExistingSessionStream(
      messageId,
      (signal, onAccepted) => streamRegenerate(resolvedSessionId, generationOptions, signal, onAccepted),
      setRegeneratingMessageId,
    )
  }, [generationOptions, resolvedSessionId, runExistingSessionStream])

  const handleContinue = useCallback(async (messageId: number) => {
    if (resolvedSessionId == null) return
    await runExistingSessionStream(
      messageId,
      (signal, onAccepted) => streamContinue(resolvedSessionId, messageId, generationOptions, signal, onAccepted),
      setContinuingMessageId,
    )
  }, [generationOptions, resolvedSessionId, runExistingSessionStream])

  const handleSummarize = useCallback(async (messageId: number, direction: SummarizeDirection) => {
    if (resolvedSessionId == null || streaming) return
    setCommandResponse(null)
    setSummaryResult(null)
    await runExistingSessionStream(
      messageId,
      (signal, onAccepted) => streamSummarize(resolvedSessionId, messageId, direction, localLeafId, signal, onAccepted),
      setSummarizingMessageId,
    )
  }, [localLeafId, resolvedSessionId, runExistingSessionStream, streaming])

  // A finished turn is judged on the server afterwards, so keep reading the
  // goal until the check settles or starts the next turn. A user turn resumes a
  // paused goal only after its stream closed, so a paused goal is read for a
  // short while too.
  const [goalSettling, setGoalSettling] = useState(false)
  useEffect(() => {
    if (!streaming) return
    setGoalSettling(false)
    return () => setGoalSettling(true)
  }, [streaming])
  useEffect(() => {
    if (!goalSettling) return
    const timer = window.setTimeout(() => setGoalSettling(false), 15_000)
    return () => window.clearTimeout(timer)
  }, [goalSettling])
  const goalPending = !streaming && (goal?.status === 'active' || (goalSettling && goal?.status === 'paused'))
  useEffect(() => {
    if (!goalPending || resolvedSessionId == null) return
    const controller = new AbortController()
    const timer = window.setInterval(() => {
      if (document.visibilityState === 'hidden') return
      void getGoal(resolvedSessionId, controller.signal).then(response => {
        if (!controller.signal.aborted) setGoal(response.goal)
      }).catch(() => undefined)
    }, 3000)
    return () => {
      controller.abort()
      window.clearInterval(timer)
    }
  }, [goalPending, resolvedSessionId])

  const handleClearGoal = useCallback(async () => {
    if (resolvedSessionId == null) return
    const epoch = viewEpochRef.current
    try {
      await clearGoal(resolvedSessionId)
      if (epoch === viewEpochRef.current) setGoal(null)
    } catch (cause) {
      if (epoch === viewEpochRef.current) setError(String(cause))
    }
  }, [resolvedSessionId])

  const handleEditAssistant = useCallback(async (messageId: number, content: string) => {
    if (resolvedSessionId == null || localLeafId == null) return

    setError(null)
    setEditingMessageId(messageId)
    try {
      const response = await editAssistantMessage(
        resolvedSessionId,
        messageId,
        localLeafId,
        content,
      )
      await loadHistory(resolvedSessionId)
      if (response.message) {
        // Later refreshes of a picked branch must follow the edit.
        selectedLeafRef.current = response.message.ID
        setLocalLeafId(response.message.ID)
      }
    } catch (cause) {
      setError(String(cause))
      throw cause
    } finally {
      setEditingMessageId(null)
    }
  }, [resolvedSessionId, localLeafId, loadHistory])

  const handleCancelSteering = useCallback(async () => {
    if (pendingSteering == null || resolvedSessionId !== pendingSteering.sessionId) return
    const { sessionId: targetSessionId, runId } = pendingSteering
    const epoch = viewEpochRef.current
    try {
      await cancelSteering(targetSessionId)
      composerDrafts.giveBack(draftKey(targetSessionId, null), draftFromMessage(pendingSteering.text))
      if (currentSessionRef.current === targetSessionId && epoch === viewEpochRef.current) setPendingSteering(null)
    } catch (cause) {
      try {
        const current = await getSteering(targetSessionId)
        if (currentSessionRef.current === targetSessionId && epoch === viewEpochRef.current) {
          setPendingSteering(current?.run_id === runId && current.text != null && current.mode != null
            ? { sessionId: targetSessionId, runId, text: current.text, mode: current.mode }
            : null)
        }
      } catch {
        // Preserve the original failure when state refresh is unavailable.
      }
      if (currentSessionRef.current === targetSessionId && epoch === viewEpochRef.current) setError(String(cause))
    }
  }, [pendingSteering, resolvedSessionId])

  const handleForkAtMessage = useCallback(async (messageId: number) => {
    if (resolvedSessionId == null || forking) return
    setForking(true)
    setError(null)
    try {
      const fork = await forkSessionAtMessage(resolvedSessionId, messageId)
      onSessionCreated?.(fork.ID)
    } catch (cause) {
      setError(String(cause))
    } finally {
      setForking(false)
    }
  }, [forking, onSessionCreated, resolvedSessionId])

  const handlePermissionResponse = useCallback(async (_request: import('../api/types').InteractionRequest, approved: boolean): Promise<boolean> => {
  if (resolvedSessionId == null) return false
  try {
    await respondToInteraction(resolvedSessionId, approved)
    setStreamingActivities(current => current.filter(activity => activity.type !== 'permission'))
    return true
  } catch (cause) {
    setError(String(cause))
    return false
  }
  }, [resolvedSessionId])

  const handleAutomaticPermissionApproval = useCallback(async (_request: InteractionRequest): Promise<boolean> => {
    if (resolvedSessionId == null) return false
    try {
      await setAutomaticApproval(resolvedSessionId, true)
      setStreamingActivities(current => current.filter(activity => activity.type !== 'permission'))
      return true
    } catch (cause) {
      setError(String(cause))
      return false
    }
  }, [resolvedSessionId])

  const handleQuestionsResponse = useCallback(async (request: QuestionsInteractionRequest, answers: import('../api/types').QuestionAnswer[]): Promise<boolean> => {
    if (resolvedSessionId == null) return false
    try {
      await respondToQuestions(resolvedSessionId, request.id, answers)
      setStreamingActivities(current => current.filter(activity => activity.type !== 'questions' || activity.request.id !== request.id))
      return true
    } catch (cause) {
      setError(String(cause))
      return false
    }
  }, [resolvedSessionId])

  const handleAuthorizationModeChange = useCallback((mode: AuthorizationMode) => {
    setAuthorizationMode(mode)
    if (resolvedSessionId == null) return
    void setAutomaticApproval(resolvedSessionId, mode === 'allowAll').catch((cause: unknown) => setError(String(cause)))
  }, [resolvedSessionId])

  const handleChatHeaderDoubleClick = () => {
    setWideChatHistory(current => {
      const next = !current
      localStorage.setItem(WIDE_CHAT_HISTORY_STORAGE_KEY, String(next))
      return next
    })
  }

  const isNewSession = resolvedSessionId == null && path.length === 0 && !streaming
  const headerTitle = activeSession?.Title || (resolvedSessionId == null ? t('chat.session.new') : t('chat.session.unnamed', { id: resolvedSessionId }))
  const isSubagentSession = activeSession?.ParentSubagentRunID != null
  // A subagent session accepts only steering and stop, and only while its run
  // is live: a new turn in a finished child would never report back.
  const subagentRunLive = isSubagentSession && streaming && activeSubagentRun != null && !isTerminalSubagentStatus(activeSubagentRun.status)
  const conciergeName = activeSession?.SourceConcierge || selectedConcierge?.name
  const conciergeNickname = concierges.find(concierge => concierge.name === conciergeName)?.nickname || conciergeName || t('chat.concierge.notSelected')
  const toolGroups = activeSession == null ? (newSessionConcierge?.tool_groups ?? []) : [...new Set([
    ...(activeSession.Settings.tool_groups ?? []),
    ...(sessionConcierge?.tool_groups ?? []),
  ])].filter(toolGroup => toolGroup !== WEB_TOOL_GROUP).sort((left, right) => left.localeCompare(right))
  const activeToolGroups = (activeSession == null ? draftToolGroups : activeSession.Settings.tool_groups).filter(toolGroup => toolGroup !== WEB_TOOL_GROUP)
  const plugins = activeSession == null ? (newSessionConcierge?.plugins ?? []) : [...new Set([...(sessionConcierge?.plugins ?? []), ...(activeSession.Settings.plugins ?? [])])]
    .sort((left, right) => left.localeCompare(right))
  const activePlugins = activeSession == null ? draftPlugins : activeSession.Settings.plugins

  useEffect(() => {
    setHeaderTitleDraft(headerTitle)
  }, [headerTitle])

  useEffect(() => {
    onHeaderTitleChange?.(headerTitle)
  }, [headerTitle, onHeaderTitleChange])

  return (
    <div
      className={'chat-surface' + (isNewSession ? ' new-session' : '')}
      onDragEnter={handleDragEnter}
      onDragOver={handleDragOver}
      onDragLeave={handleDragLeave}
      onDrop={handleDrop}
    >
      {dragDepth > 0 && (
        <div className="file-drop-overlay" role="status" aria-live="polite">
          <UploadCloud aria-hidden="true" size={32} strokeWidth={1.8} />
          <strong>{t('chat.dropFiles.title')}</strong>
          <span>{t('chat.dropFiles.limits')}</span>
        </div>
      )}
      <header
        className="chat-header"
        onDoubleClick={event => {
          if (event.target instanceof Element && event.target.closest('.chat-history-navigation, .history-view-switch')) return
          handleChatHeaderDoubleClick()
        }}
      >
        <div className="chat-header-content">
          {resolvedSessionId == null ? <h2 className="chat-header-title">{headerTitle}</h2> : (
            <label className="chat-header-title-editor">
              <input
                value={headerTitleDraft}
                maxLength={64}
                aria-label={t('chat.session.title')}
                onChange={event => setHeaderTitleDraft(event.target.value)}
                onKeyDown={event => {
                  if (event.key === 'Enter') {
                    event.preventDefault()
                    event.currentTarget.blur()
                  } else if (event.key === 'Escape') {
                    event.preventDefault()
                    cancelledTitleEditRef.current = true
                    setHeaderTitleDraft(headerTitle)
                    event.currentTarget.blur()
                  }
                }}
                onBlur={() => {
                  if (cancelledTitleEditRef.current) {
                    cancelledTitleEditRef.current = false
                    return
                  }
                  void handleHeaderTitleSubmit()
                }}
              />
              <span aria-hidden="true">{headerTitleDraft || ' '}</span>
            </label>
          )}
          <div className="chat-header-identity">
            <Zap aria-hidden="true" size={12} strokeWidth={1.8} fill="currentColor" />
            <span>{conciergeNickname}</span>
          </div>
        </div>
        {(previousUserMessage || spans.length > 0) && <div className="chat-header-actions">
        {previousUserMessage && (
          <div className="chat-history-navigation">
            <button
              type="button"
              className="chat-history-message"
              onClick={handlePreviousUserMessageClick}
              title={`${previousUserMessage.summary} [${previousUserMessage.index}/${userMessageNavigationItems.length}]`}
              aria-label={t('chat.navigation.previousUserMessage', { index: previousUserMessage.index, total: userMessageNavigationItems.length })}
            >
              <span>{previousUserMessage.summary}</span>
              <small>[{previousUserMessage.index}/{userMessageNavigationItems.length}]</small>
            </button>
            <button type="button" className="chat-history-arrow" disabled={previousUserMessage.index <= 1}
              onClick={() => handleAdjacentUserMessageClick(-1)} title={t('chat.navigation.olderUserMessage')} aria-label={t('chat.navigation.olderUserMessage')}>
              <ChevronUp size={16} aria-hidden="true" />
            </button>
            <button type="button" className="chat-history-arrow" disabled={previousUserMessage.index >= userMessageNavigationItems.length}
              onClick={() => handleAdjacentUserMessageClick(1)} title={t('chat.navigation.newerUserMessage')} aria-label={t('chat.navigation.newerUserMessage')}>
              <ChevronDown size={16} aria-hidden="true" />
            </button>
          </div>
        )}
        {spans.length > 0 && <HistoryViewSwitch view={historyView} onChange={handleHistoryViewChange} />}
        </div>}
      </header>
      {/* The header is hidden on narrow screens. */}
      {spans.length > 0 && <div className="history-view-bar"><HistoryViewSwitch view={historyView} onChange={handleHistoryViewChange} /></div>}
      <div className={'messages-region' + (wideChatHistory && !isNewSession ? ' wide-chat-history' : '')}>
        <div className="messages-pane" ref={messagesPaneRef} onScroll={handlePaneScroll}
          onWheel={releaseNavigationSelection} onTouchMove={releaseNavigationSelection}
          onPointerDown={releaseNavigationSelection}
          onKeyDown={event => {
            if (['ArrowUp', 'ArrowDown', 'PageUp', 'PageDown', 'Home', 'End', ' '].includes(event.key)) releaseNavigationSelection()
          }}>
        <div ref={messagesContentRef}>
        {isNewSession ? (
          <div className="empty-state-card">
            <h2>{isChoosingConcierge ? t('chat.concierge.select') : t('chat.concierge.start')}</h2>
            {isChoosingConcierge ? (
              <div className="concierge-card-grid">
                {concierges.map(concierge => (
                  <button
                    className={'concierge-card' + (concierge.name === selectedConcierge?.name ? ' selected' : '')}
                    key={concierge.name}
                    onClick={() => onChooseConcierge?.(concierge)}
                    aria-pressed={concierge.name === selectedConcierge?.name}
                  >
                    <strong>{concierge.identity}</strong>
                    <p>{concierge.description}</p>
                    <CardTags label={t('chat.concierge.toolGroups')} values={concierge.tool_groups} />
                    <CardTags label={t('chat.concierge.impressions')} values={concierge.impressions} />
                  </button>
                ))}
              </div>
            ) : selectedConcierge && (
              <div className="concierge-details">
                <div className="concierge-detail">
                  <span>{t('chat.concierge.advisor')}</span>
                  <strong>{selectedConcierge.name}</strong>
                </div>
                <div className="concierge-detail">
                  <span>{t('chat.concierge.identity')}</span>
                  <p>{selectedConcierge.identity}</p>
                </div>
                <DetailList label={t('chat.concierge.impressions')} values={selectedConcierge.impressions} />
                <DetailList label={t('chat.concierge.toolGroups')} values={selectedConcierge.tool_groups} />
                <DetailList label={t('chat.concierge.plugins')} values={selectedConcierge.plugins} />
              </div>
            )}
          </div>
        ) : (
          rows.map(row => {
            if (row.kind === 'summary') {
              return (
                <SummaryCard
                  key={row.id}
                  id={row.id}
                  summary={row.summary}
                  count={row.count}
                  folded={row.folded}
                  outcome={row.id === resultSummaryId ? summaryResult?.outcome : undefined}
                  onBeforeResize={() => setStuck(false)}
                  onFoldedChange={folded => handleFoldedChange(row.id, folded)}
                />
              )
            }
            const { item } = row
            const isLastAssistant = item.message.ID === lastAssistantId
            return (
            <div key={item.message.ID} className={row.condensed ? 'condensed-message' : undefined} data-row-message-id={item.message.ID}>
              {progressMessageId === item.message.ID ? (
                <div className="message-row assistant">
                  <GenerationProgress content={streamingText} activities={streamingActivities} onRespondToPermission={handlePermissionResponse} onRespondToQuestions={handleQuestionsResponse} authorizationMode={authorizationMode} onAutoApprovePermission={handleAutomaticPermissionApproval} />
                </div>
              ) : (
                <MessageBubble
                  msg={item.message}
                  branchMessage={item.branchMessage}
                  processMessages={item.processMessages}
                  childrenMap={childrenMap}
                  defaultReasoningOpen={item.message.ID === reasoningOpenMessageId}
                  onBranchSwitch={leaf => {
                    branchRevisionRef.current++
                    selectedBranchRef.current = true
                    selectedLeafRef.current = leaf
                    setLocalLeafId(leaf)
                    // Summaries belong to a branch. A running turn reloads
                    // them itself when it ends.
                    if (resolvedSessionId != null && !streaming) {
                      void loadHistory(resolvedSessionId, undefined, undefined, true, false).catch((cause: unknown) => setError(String(cause)))
                    }
                  }}
                  onEditResend={newText => void handleEditResend(item.message, newText)}
                  unsentEdit={unsentEdit?.messageId === item.message.ID ? unsentEdit.text : undefined}
                  onEditCancel={() => setUnsentEdit(current => current?.messageId === item.message.ID ? null : current)}
                  onEditAssistant={(content) => handleEditAssistant(item.message.ID, content)}
                  editSaving={editingMessageId === item.message.ID}
                  editDisabled={streaming || editingMessageId != null}
                  forkDisabled={forking}
                  readOnly={isSubagentSession}
                  // A turn is stored only once it ends, so every reply listed
                  // during a run is complete and safe to fork from.
                  onFork={isSubagentSession || (isLastAssistant && !streaming) ? undefined : () => void handleForkAtMessage(item.message.ID)}
                  onRegenerate={!isSubagentSession && isLastAssistant && !streaming ? () => handleRegenerate(item.message.ID) : undefined}
                  onContinue={!isSubagentSession && item.message.ID === localLeafId && isLastAssistant && !streaming && item.message.Content.trim() && (!item.message.ToolCalls || item.message.ToolCalls.length === 0)
                    ? () => handleContinue(item.message.ID)
                    : undefined}
                  onSummarize={isSubagentSession ? undefined : direction => void handleSummarize(item.message.ID, direction)}
                  summarizeDisabled={streaming || editingMessageId != null}
                  canSummarizeUpTo={item.message.ID !== path[0]?.ID}
                />
              )}
            </div>
            )
          })
        )}
        {optimisticUserMessage && (
          <div className="optimistic-message">
            <MessageBubble
              msg={optimisticUserMessage}
              childrenMap={NO_CHILDREN}
              onBranchSwitch={() => undefined}
              onEditResend={() => undefined}
              onEditAssistant={async () => undefined}
            />
          </div>
        )}
        {summarizingMessageId != null && (
          <div className="command-block" role="status">{t('chat.summarize.running')}</div>
        )}
        {streaming && !progressInPlace && summarizingMessageId == null && (
          <div className="message-row assistant">
      <GenerationProgress content={streamingText} activities={streamingActivities} onRespondToPermission={handlePermissionResponse} onRespondToQuestions={handleQuestionsResponse} authorizationMode={authorizationMode} onAutoApprovePermission={handleAutomaticPermissionApproval} />
          </div>
        )}
        {/* The /btw card always sits at the bottom of the transcript. */}
        {btwAnswer && (
          <BtwAnswerCard answer={btwAnswer} onDismiss={dismissBtwAnswer} />
        )}
        {commandResponse && commandResponse.sessionId === resolvedSessionId && (
          <div className="command-block">{commandResponse.text}</div>
        )}
        {replayedMessages.map((message, index) => (
          <div className={`message-row ${message.role} replayed-message`} key={`${message.role}-${index}`}>
            <div className={`message-card ${message.role}`}>{message.content}</div>
          </div>
        ))}
        {error && (
          <div className="error-block">{error}</div>
        )}
        {uploadWarnings.length > 0 && (
          <div className="upload-warning-block">{uploadWarnings.map(warning => <div key={warning}>{warning}</div>)}</div>
        )}
        {isSubagentSession && activeSubagentRun && (activeSubagentRun.status === 'failed' || activeSubagentRun.status === 'interrupted' || activeSubagentRun.status === 'cancelled') && (
          <div className="subagent-terminal-detail">
            <strong>{t('session.subagentOutcome')}</strong>
            {activeSubagentRun.error && <p>{activeSubagentRun.error}</p>}
            {activeSubagentRun.result && <div className="subagent-terminal-result"><Markdown>{activeSubagentRun.result}</Markdown></div>}
            {!activeSubagentRun.result && <small>{t('session.subagentNoResult')}</small>}
          </div>
        )}
        </div>
        </div>
        {showBackToBottom && (
          <button
            type="button"
            className="chat-back-to-bottom"
            onClick={handleBackToBottom}
            title={t('chat.navigation.backToBottom')}
            aria-label={t('chat.navigation.backToBottom')}
          >
            <ArrowDown aria-hidden="true" size={17} />
          </button>
        )}
      </div>
      {goal && !isSubagentSession && <GoalBar goal={goal} onClear={() => void handleClearGoal()} />}
      {(!isSubagentSession || subagentRunLive) && <Composer
        steeringOnly={isSubagentSession}
        focusKey={resolvedSessionId == null ? `new:${isChoosingConcierge}` : String(resolvedSessionId)}
        draftKey={composerKey}
        draftRevision={draftRevision}
        unsentMessages={composerDrafts.failedMessages(composerKey)}
        onSend={(text, files, attachmentPrefix) => void handleComposerSend(text, files, attachmentPrefix)}
        commandHelp={commandHelp}
        commandHelpLoading={commandHelpLoading}
        commandHelpFailed={commandHelpFailed}
        onCommandHelpRequest={handleCommandHelpRequest}
        disabled={streaming}
        sendBlocked={streaming && (summarizingMessageId != null || attachedSummarize)}
        onStop={stopActiveRun}
    steeringMode={steeringMode}
    onSteeringModeChange={setSteeringMode}
    pendingSteering={pendingSteering?.text ?? null}
    onCancelSteering={handleCancelSteering}
        files={pendingFiles}
        filesError={filesError}
        onFilesChange={handleFilesChange}
        // The composer reads and writes the effective 联网 state: a session whose
        // web tool group is not active yet shows up as off, so switching it on
        // is exactly what adds the group.
        generationOptions={{ ...generationOptions, webSearch: webSearchActive }}
        webSearchAvailable={webSearchAvailable}
        onReasoningEffortChange={handleReasoningEffortChange}
        onWebSearchToggle={handleWebSearchToggle}
    authorizationMode={authorizationMode}
    onAuthorizationModeChange={handleAuthorizationModeChange}
        toolGroups={toolGroups}
        activeToolGroups={activeToolGroups}
        onToolGroupToggle={(toolGroup, active) => {
          if (resolvedSessionId == null) {
            setDraftToolGroups(current => active ? [...new Set([...current, toolGroup])] : current.filter(item => item !== toolGroup))
            return
          }
          void handleToolGroupToggle(toolGroup, active)
        }}
        plugins={plugins}
        pluginDescriptions={pluginDescriptions}
        activePlugins={activePlugins}
        onPluginToggle={(plugin, active) => {
          if (resolvedSessionId == null) {
            setDraftPlugins(current => active ? [...new Set([...current, plugin])] : current.filter(item => item !== plugin))
            return
          }
          void handlePluginToggle(plugin, active)
        }}
      />}
    </div>
  )
}

function appendReasoningActivity(current: StreamActivity[], sequence: number, content: string): StreamActivity[] {
  const previous = current.at(-1)
  if (previous?.type === 'reasoning') {
    return [...current.slice(0, -1), { ...previous, content: previous.content + content }]
  }
  return [...current, { type: 'reasoning', sequence, content }]
}

function mergeToolActivity(current: StreamActivity[], sequence: number, incoming: StreamToolCall): StreamActivity[] {
  const maxDisplayedToolOutput = 1024 * 1024
  let index = current.findIndex(activity =>
    activity.type === 'tool' && activity.toolCall.call_index === incoming.call_index && Boolean(incoming.id && activity.toolCall.id === incoming.id),
  )
  if (index === -1) {
    index = current.findIndex(activity =>
      activity.type === 'tool' && activity.toolCall.call_index === incoming.call_index && activity.toolCall.index === incoming.index,
    )
  }
  if (index === -1) return [...current, { type: 'tool', sequence, toolCall: incoming }]

  const existing = current[index]
  if (existing.type !== 'tool') return current
  let result = existing.toolCall.result
  let outputCursor = existing.toolCall.output_cursor ?? result?.length ?? 0
  let outputPendingControl = existing.toolCall.output_pending_control
  let outputCarriageReturn = existing.toolCall.output_carriage_return
  if (incoming.result) {
    const rendered = incoming.status === 'calling'
      ? appendTerminalOutput({
          text: result ?? '',
          cursor: outputCursor,
          pendingControl: outputPendingControl,
          carriageReturn: outputCarriageReturn,
        }, incoming.result)
      : renderTerminalOutput(incoming.result)
    result = rendered.text
    outputCursor = rendered.cursor
	outputPendingControl = rendered.pendingControl
	outputCarriageReturn = rendered.carriageReturn
    if (result.length > maxDisplayedToolOutput) {
      const omitted = result.length - maxDisplayedToolOutput
      result = `[earlier output omitted]\n${result.slice(-maxDisplayedToolOutput)}`
      outputCursor = Math.max(0, outputCursor - omitted) + '[earlier output omitted]\n'.length
    }
  }
  const updated = {
    ...existing.toolCall,
    ...incoming,
    id: incoming.id || existing.toolCall.id,
    name: incoming.name || existing.toolCall.name,
    arguments: incoming.arguments
      ? `${existing.toolCall.arguments ?? ''}${incoming.arguments}`
      : existing.toolCall.arguments,
    result,
    output_cursor: outputCursor,
  output_pending_control: outputPendingControl,
  output_carriage_return: outputCarriageReturn,
  }
  return current.map((activity, currentIndex) => currentIndex === index
    ? { ...existing, toolCall: updated }
    : activity,
  )
}

function DetailList({ label, values }: { label: string; values?: string[] }) {
  const { t } = useTranslation()
  const configuredValues = Array.isArray(values) ? values : []

  return (
    <div className="concierge-detail">
      <span>{label}</span>
      {configuredValues.length > 0 ? (
        <div className="concierge-tag-list">
          {configuredValues.map(value => <span className="concierge-tag" key={value}>{value}</span>)}
        </div>
      ) : (
        <p>{t('chat.concierge.unconfigured')}</p>
      )}
    </div>
  )
}

function CardTags({ label, values }: { label: string; values: string[] }) {
  if (values.length === 0) return null

  return (
    <div className="concierge-card-tags">
      <span>{label}</span>
      <div className="concierge-tag-list">
        {values.map(value => <span className="concierge-tag" key={value}>{value}</span>)}
      </div>
    </div>
  )
}
