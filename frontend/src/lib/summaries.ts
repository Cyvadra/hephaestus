import type { ChatMessage, HistorySummary } from '../api/types'
import { groupToolChains, type DisplayMessage } from './transcript'

export type TranscriptRow =
  | { kind: 'message'; item: DisplayMessage; condensed: boolean }
  | { kind: 'summary'; id: string; summary: HistorySummary; count: number; folded: boolean }

/** A summary with the messages of the branch that it replaces for the model. */
export interface SummarySpan {
  id: string
  summary: HistorySummary
  /** Half-open range of indexes into the branch. */
  start: number
  end: number
}

export function summaryId(summary: HistorySummary): string {
  return `${summary.first_message_id}:${summary.last_message_id}`
}

/**
 * Locates each summary on the branch, by the rules the server uses to build the
 * model's context: a first message that is absent means the start of the
 * branch. Summaries whose last message is absent belong to another branch and
 * are left out.
 */
export function summarySpans(path: ChatMessage[], summaries: HistorySummary[]): SummarySpan[] {
  const spans: SummarySpan[] = []
  let next = 0
  for (const summary of summaries) {
    const end = path.findIndex(message => message.ID === summary.last_message_id) + 1
    const first = path.findIndex(message => message.ID === summary.first_message_id)
    const start = Math.max(next, first)
    if (end <= start) continue
    spans.push({ id: summaryId(summary), summary, start, end })
    next = end
  }
  return spans
}

/**
 * Lays out the branch for display. A folded span is replaced by its summary. An
 * unfolded one keeps its messages, and its summary follows the item that holds
 * its last message, which may be a tool step folded into a reply.
 */
export function transcriptRows(path: ChatMessage[], spans: SummarySpan[], isFolded: (id: string) => boolean): TranscriptRow[] {
  const rows: TranscriptRow[] = []
  const condensedIds = new Set<number>()
  let visible: ChatMessage[] = []
  let following: SummarySpan[] = []
  const row = (span: SummarySpan, folded: boolean): TranscriptRow =>
    ({ kind: 'summary', id: span.id, summary: span.summary, count: span.end - span.start, folded })
  const flush = () => {
    for (const item of groupToolChains(visible)) {
      const ids = (item.processMessages ?? [item.message]).map(message => message.ID)
      rows.push({ kind: 'message', item, condensed: ids.every(id => condensedIds.has(id)) })
      for (const span of following) {
        if (ids.includes(span.summary.last_message_id)) rows.push(row(span, false))
      }
    }
    visible = []
    following = []
  }

  let next = 0
  for (const span of spans) {
    visible.push(...path.slice(next, span.start))
    next = span.end
    if (isFolded(span.id)) {
      flush()
      rows.push(row(span, true))
      continue
    }
    const covered = path.slice(span.start, span.end)
    covered.forEach(message => condensedIds.add(message.ID))
    visible.push(...covered)
    following.push(span)
  }
  visible.push(...path.slice(next))
  flush()
  return rows
}
