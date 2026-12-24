import type { ChatMessage, HistorySummary } from '../api/types'

interface DisplayItem {
  message: ChatMessage
  processMessages?: ChatMessage[]
}

/**
 * Maps each display item's message ID to the summaries that end there. A
 * summary may end on a tool step that is folded into an assistant item.
 * Summaries whose last message is not on the displayed branch are left out.
 */
export function summariesByItem(items: DisplayItem[], summaries: HistorySummary[]): Map<number, HistorySummary[]> {
  const result = new Map<number, HistorySummary[]>()
  for (const summary of summaries) {
    const item = items.find(({ message, processMessages }) =>
      message.ID === summary.last_message_id || processMessages?.some(step => step.ID === summary.last_message_id))
    if (item) result.set(item.message.ID, [...(result.get(item.message.ID) ?? []), summary])
  }
  return result
}
