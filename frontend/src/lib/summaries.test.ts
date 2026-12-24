import { describe, expect, it } from 'vitest'
import type { ChatMessage, HistorySummary } from '../api/types'
import { summariesByItem } from './summaries'

const message = (ID: number) => ({ ID }) as ChatMessage
const summary = (last: number, first = 0): HistorySummary => ({ first_message_id: first, last_message_id: last, content: `to ${last}` })

describe('summariesByItem', () => {
  const items = [
    { message: message(1) },
    { message: message(4), processMessages: [message(2), message(3), message(4)] },
    { message: message(5) },
  ]

  it('places a summary after the item that holds its last message', () => {
    expect([...summariesByItem(items, [summary(1), summary(5, 5)]).keys()]).toEqual([1, 5])
  })

  it('finds a last message folded into an assistant item', () => {
    expect(summariesByItem(items, [summary(3)]).get(4)).toEqual([summary(3)])
  })

  it('ignores summaries of another branch', () => {
    expect(summariesByItem(items, [summary(99)]).size).toBe(0)
  })
})
