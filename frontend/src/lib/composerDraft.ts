import { parseAttachmentPrefix } from './attachments'
import type { ChatMessage } from '../api/types'

// What the user typed, per session, and what was sent but not yet known to be
// stored by the server. Both survive a reload, except for File objects, which
// only live as long as the page.

export interface ComposerDraft {
  text: string
  /** Attachment header of a stored message, sent in front of the text. */
  attachmentPrefix: string
  files: File[]
}

export interface UnsentMessage {
  id: string
  key: string
  draft: ComposerDraft
  /** Largest message ID known when sending; a stored copy has a larger one. */
  knownMessageId: number
  /** The tab that sent it, so that other tabs leave a send in progress alone. */
  owner: string
  at: number
  /** Known not to have arrived, and waiting for the user to restore it. */
  failed: boolean
}

type HistoryMessage = Pick<ChatMessage, 'ID' | 'Role' | 'Content'>
type KeyValueStorage = Pick<Storage, 'getItem' | 'setItem' | 'removeItem' | 'key' | 'length'>

const DRAFT_PREFIX = 'hephaestus.draft.'
const UNSENT_PREFIX = 'hephaestus.unsent.'
const PERSIST_DELAY_MS = 300
/** After this long, a send of another tab is no longer in progress. */
const FOREIGN_SEND_MS = 5 * 60_000
const MAX_AGE_MS = 30 * 24 * 60 * 60_000

export const EMPTY_DRAFT: ComposerDraft = { text: '', attachmentPrefix: '', files: [] }

export const draftKey = (sessionId: number | null, project: string | null | undefined) =>
  sessionId == null ? `new:${project ?? ''}` : `session:${sessionId}`

export const isEmptyDraft = (draft: ComposerDraft) =>
  draft.text.trim() === '' && draft.attachmentPrefix === '' && draft.files.length === 0

/** Splits a stored message into its attachment header and the typed text. */
export function draftFromMessage(content: string): ComposerDraft {
  const body = parseAttachmentPrefix(content)?.body ?? content
  return { text: body, attachmentPrefix: content.slice(0, content.length - body.length), files: [] }
}

/** Puts an unsent message in front of what was typed since. */
export function mergeDrafts(first: ComposerDraft, second: ComposerDraft): ComposerDraft {
  return {
    text: [first.text, second.text].filter(text => text.trim() !== '').join('\n\n'),
    attachmentPrefix: first.attachmentPrefix + second.attachmentPrefix,
    files: [...first.files, ...second.files],
  }
}

/** Whether the server stored the message although its answer never arrived. */
export function wasStored(unsent: UnsentMessage, messages: HistoryMessage[]): boolean {
  const text = unsent.draft.text.trim()
  return messages.some(message => message.Role === 'user' && message.ID > unsent.knownMessageId
    && draftFromMessage(message.Content).text.trim() === text)
}

export class ComposerDraftStore {
  private drafts = new Map<string, ComposerDraft>()
  private unsent = new Map<string, UnsentMessage>()
  /** Sends of this page that have no outcome yet. */
  private inFlight = new Set<string>()
  private timers = new Map<string, ReturnType<typeof setTimeout>>()
  private listeners = new Set<() => void>()
  private revision = 0
  private storage: KeyValueStorage | null
  private owner: string
  private now: () => number

  constructor(storage: KeyValueStorage | null, owner: string, now: () => number = Date.now) {
    this.storage = storage
    this.owner = owner
    this.now = now
    this.loadStored()
  }

  /** Changes whenever the store, rather than typing, changed a draft. */
  getRevision = () => this.revision

  subscribe = (listener: () => void) => {
    this.listeners.add(listener)
    return () => { this.listeners.delete(listener) }
  }

  get(key: string): ComposerDraft {
    return this.drafts.get(key) ?? EMPTY_DRAFT
  }

  /** Records typing. The caller already shows the new value. */
  update(key: string, patch: Partial<ComposerDraft>) {
    const draft = { ...this.get(key), ...patch }
    if (isEmptyDraft(draft)) this.drafts.delete(key)
    else this.drafts.set(key, draft)
    if (!this.timers.has(key)) this.timers.set(key, setTimeout(() => this.persistDraft(key), PERSIST_DELAY_MS))
  }

  /** Replaces a draft and shows it wherever its session is open. */
  set(key: string, draft: ComposerDraft) {
    this.update(key, draft)
    this.persistDraft(key)
    this.changed()
  }

  /** Writes what typing has not written yet. */
  flush = () => {
    for (const key of [...this.timers.keys()]) this.persistDraft(key)
  }

  /** Takes the draft out of the input box because it is being sent. */
  send(key: string, draft: ComposerDraft, knownMessageId: number): string {
    const id = `${this.owner}-${this.now()}-${Math.random().toString(36).slice(2, 8)}`
    const unsent: UnsentMessage = { id, key, draft, knownMessageId, owner: this.owner, at: this.now(), failed: false }
    this.unsent.set(id, unsent)
    this.inFlight.add(id)
    // The outcome of a command cannot be read from the history after a reload.
    if (!draftIsCommand(draft)) this.persistUnsent(unsent)
    this.set(key, EMPTY_DRAFT)
    return id
  }

  /** The server has the message. */
  delivered(id: string) {
    this.inFlight.delete(id)
    if (!this.unsent.delete(id)) return
    this.remove(UNSENT_PREFIX + id)
    this.changed()
  }

  /** A first message created its session: what was typed since moves along. */
  moveToSession(id: string, key: string) {
    const unsent = this.unsent.get(id)
    if (!unsent || unsent.key === key) return
    const typed = this.get(unsent.key)
    if (!isEmptyDraft(typed)) {
      this.set(key, mergeDrafts(this.get(key), typed))
      this.set(unsent.key, EMPTY_DRAFT)
    }
    const moved = { ...unsent, key }
    this.unsent.set(id, moved)
    if (!draftIsCommand(moved.draft)) this.persistUnsent(moved)
  }

  /**
   * The message did not arrive. It returns to an empty input box; otherwise it
   * is offered next to the text typed since. messages is the history read after
   * the failure, which shows a message whose acknowledgement was lost.
   */
  failed(id: string, messages: HistoryMessage[] = []) {
    this.inFlight.delete(id)
    const unsent = this.unsent.get(id)
    if (!unsent || unsent.failed) return
    if (wasStored(unsent, messages)) {
      this.delivered(id)
      return
    }
    if (isEmptyDraft(this.get(unsent.key))) {
      this.restore(id)
      return
    }
    const failed = { ...unsent, failed: true }
    this.unsent.set(id, failed)
    this.persistUnsent(failed)
    this.changed()
  }

  /** Puts an unsent message back into the input box. */
  restore(id: string) {
    this.refreshForeign(id)
    const unsent = this.unsent.get(id)
    if (!unsent) return
    this.set(unsent.key, mergeDrafts(unsent.draft, this.get(unsent.key)))
    this.delivered(id)
  }

  /** Puts text that was withdrawn, rather than rejected, back. */
  giveBack(key: string, draft: ComposerDraft) {
    this.set(key, mergeDrafts(draft, this.get(key)))
  }

  failedMessages(key: string): UnsentMessage[] {
    return [...this.unsent.values()].filter(unsent => unsent.key === key && unsent.failed).sort((a, b) => a.at - b.at)
  }

  /** Settles sends that a reload interrupted, given the session's history. */
  reconcile(key: string, messages: HistoryMessage[]) {
    for (const id of [...this.unsent.keys()]) {
      this.refreshForeign(id)
      const unsent = this.unsent.get(id)
      if (!unsent || unsent.key !== key || unsent.failed || this.inFlight.has(unsent.id)) continue
      if (unsent.owner !== this.owner && this.now() - unsent.at < FOREIGN_SEND_MS) continue
      this.failed(unsent.id, messages)
    }
  }

  /** Follows what another tab did with an unsent message. */
  storageChanged = (storageKey: string | null) => {
    if (!storageKey?.startsWith(UNSENT_PREFIX)) return
    const id = storageKey.slice(UNSENT_PREFIX.length)
    if (this.inFlight.has(id)) return
    this.refresh(id)
    this.changed()
  }

  /** The tab that sent a message may have settled or moved it since. */
  private refreshForeign(id: string) {
    const unsent = this.unsent.get(id)
    if (unsent && unsent.owner !== this.owner) this.refresh(id)
  }

  private refresh(id: string) {
    try {
      const stored = JSON.parse(this.storage?.getItem(UNSENT_PREFIX + id) ?? 'null') as UnsentMessage | null
      if (stored) this.unsent.set(id, { ...stored, draft: { ...stored.draft, files: this.unsent.get(id)?.draft.files ?? [] } })
      else this.unsent.delete(id)
    } catch {
      this.unsent.delete(id)
    }
  }

  private changed() {
    this.revision++
    for (const listener of this.listeners) listener()
  }

  private loadStored() {
    if (!this.storage) return
    const keys: string[] = []
    for (let i = 0; i < this.storage.length; i++) keys.push(this.storage.key(i) ?? '')
    for (const key of keys) {
      if (!key.startsWith(DRAFT_PREFIX) && !key.startsWith(UNSENT_PREFIX)) continue
      try {
        const value = JSON.parse(this.storage.getItem(key) ?? '') as { at: number }
        if (!(this.now() - value.at < MAX_AGE_MS)) throw new Error('expired')
        if (key.startsWith(DRAFT_PREFIX)) {
          const stored = value as { at: number; text: string; attachmentPrefix: string }
          this.drafts.set(key.slice(DRAFT_PREFIX.length), { text: stored.text, attachmentPrefix: stored.attachmentPrefix, files: [] })
        } else {
          const stored = value as UnsentMessage
          this.unsent.set(stored.id, { ...stored, draft: { ...stored.draft, files: [] } })
        }
      } catch {
        this.remove(key)
      }
    }
  }

  private persistDraft(key: string) {
    clearTimeout(this.timers.get(key))
    this.timers.delete(key)
    const { text, attachmentPrefix } = this.get(key)
    if (text === '' && attachmentPrefix === '') this.remove(DRAFT_PREFIX + key)
    else this.write(DRAFT_PREFIX + key, { text, attachmentPrefix, at: this.now() })
  }

  private persistUnsent(unsent: UnsentMessage) {
    this.write(UNSENT_PREFIX + unsent.id, { ...unsent, draft: { ...unsent.draft, files: [] } })
  }

  private write(key: string, value: unknown) {
    try {
      this.storage?.setItem(key, JSON.stringify(value))
    } catch {
      // Out of space: the draft still lives in memory.
    }
  }

  private remove(key: string) {
    this.storage?.removeItem(key)
  }
}

const draftIsCommand = (draft: ComposerDraft) => draft.text.trimStart().startsWith('/')

const TAB_ID_KEY = 'hephaestus.tabId'

function tabId(): string {
  const stored = sessionStorage.getItem(TAB_ID_KEY)
  if (stored) return stored
  const created = Math.random().toString(36).slice(2, 10)
  sessionStorage.setItem(TAB_ID_KEY, created)
  return created
}

export const composerDrafts = typeof localStorage === 'undefined' || typeof sessionStorage === 'undefined'
  ? new ComposerDraftStore(null, 'memory')
  : new ComposerDraftStore(localStorage, tabId())

if (typeof window !== 'undefined') {
  window.addEventListener('pagehide', composerDrafts.flush)
  window.addEventListener('storage', event => composerDrafts.storageChanged(event.key))
}
