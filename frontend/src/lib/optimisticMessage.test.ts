import { describe, expect, it } from 'vitest'
import type { ChatMessage } from '../api/types'
import { optimisticMessageRedundant, sendOwnsSession } from './optimisticMessage'

function message(id: number, role: ChatMessage['Role'] = 'user'): ChatMessage {
  return {
    ID: id,
    SessionID: 7,
    ParentMessageID: null,
    Timestamp: '2026-12-06T00:00:00.000Z',
    Role: role,
    Content: 'hello',
    Status: 'complete',
    ReasoningContent: '',
    ToolCalls: null,
    ToolCallID: '',
    Attachments: [],
  }
}

// The optimistic bubble uses a negative timestamp as its temporary id.
const TEMP_ID = -1730000000000
const STORED_ID = 23

describe('optimisticMessageRedundant', () => {
  it('keeps nothing to retire when there is no optimistic message', () => {
    expect(optimisticMessageRedundant(null, [message(STORED_ID)], STORED_ID)).toBe(false)
  })

  it('retires the bubble once its own id is in history', () => {
    expect(optimisticMessageRedundant(message(STORED_ID), [message(STORED_ID)], null)).toBe(true)
  })

  it('keeps the bubble while history has not caught up', () => {
    expect(optimisticMessageRedundant(message(TEMP_ID), [], null)).toBe(false)
  })

  it('retires a still-temporary bubble once history contains the accepted input', () => {
    // First message of a new session: a history load can beat the
    // acknowledgement's id swap, leaving the temporary id against the DB id.
    expect(optimisticMessageRedundant(message(TEMP_ID), [message(STORED_ID)], STORED_ID)).toBe(true)
  })

  it('does not retire the bubble against a stale history response', () => {
    // The accepted input is durable, but this response was served before the
    // insert; clearing now would make the user message disappear briefly.
    expect(optimisticMessageRedundant(message(TEMP_ID), [], STORED_ID)).toBe(false)
  })

  it('ignores an accepted id that belongs to a non-user message', () => {
    expect(optimisticMessageRedundant(message(TEMP_ID), [message(STORED_ID, 'assistant')], STORED_ID)).toBe(false)
  })

  it('ignores an accepted id from a different turn', () => {
    expect(optimisticMessageRedundant(message(TEMP_ID), [message(24)], STORED_ID)).toBe(false)
  })

  it('keeps an unrelated optimistic bubble after a later turn is accepted', () => {
    expect(optimisticMessageRedundant(message(TEMP_ID), [message(STORED_ID)], 24)).toBe(false)
  })
})

describe('sendOwnsSession', () => {
  it('blocks a history reload while the first message of a new session is starting', () => {
    expect(sendOwnsSession(true, 7, 7)).toBe(true)
  })

  it('allows the reload once the send has finished', () => {
    expect(sendOwnsSession(false, 7, 7)).toBe(false)
  })

  it('allows the reload when the in-flight send belongs to another session', () => {
    expect(sendOwnsSession(true, 6, 7)).toBe(false)
  })

  it('allows the reload for a draft that has no session yet', () => {
    expect(sendOwnsSession(true, null, 7)).toBe(false)
  })
})
