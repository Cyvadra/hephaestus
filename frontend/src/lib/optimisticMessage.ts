import type { ChatMessage } from '../api/types'

/**
 * Whether a fetched history has made the optimistic user bubble redundant.
 *
 * The server persists the incoming user message before it acknowledges a chat
 * run, so a history response can already contain the real bubble while the
 * client still renders its optimistic copy. `acceptedInputId` is the durable
 * id from that acknowledgement: when the fetched history contains it, the
 * stored message is about to be rendered and the optimistic one must go, even
 * if its temporary id was never swapped (the first message of a new session
 * navigates while the send is in flight, so the route-change history load can
 * race the acknowledgement).
 */
export function optimisticMessageRedundant(
  optimistic: ChatMessage | null,
  messages: ChatMessage[],
  acceptedInputId: number | null,
): boolean {
  if (optimistic == null) return false
  if (messages.some(message => message.ID === optimistic.ID)) return true
  return acceptedInputId != null
    && messages.some(message => message.ID === acceptedInputId && message.Role === 'user')
}

/**
 * Whether an in-flight send owns the given session. The first message of a new
 * session changes `resolvedSessionId` while its stream is starting; reloading
 * history in that window can render the stored user message before the run is
 * acknowledged, alongside the optimistic bubble. Later loads (`onAccepted`,
 * `settleStream`, the send's `finally`) already refresh history.
 */
export function sendOwnsSession(
  streamActive: boolean,
  streamSessionId: number | null,
  sessionId: number,
): boolean {
  return streamActive && streamSessionId === sessionId
}
