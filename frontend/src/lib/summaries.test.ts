import { describe, expect, it } from 'vitest'
import type { ChatMessage, HistorySummary } from '../api/types'
import { summarySpans, transcriptRows } from './summaries'

const message = (ID: number, Role: string) => ({ ID, Role }) as ChatMessage
const summary = (last: number, first = 0): HistorySummary => ({ first_message_id: first, last_message_id: last, content: `to ${last}` })
const path = [
  message(1, 'user'), message(2, 'assistant'),
  message(3, 'user'), message(4, 'assistant'), message(5, 'tool'), message(6, 'assistant'), message(7, 'tool'), message(8, 'assistant'),
  message(9, 'user'), message(10, 'assistant'),
]

// Messages print as their id, with * when condensed; summaries as S or, folded, F.
const layout = (summaries: HistorySummary[], folded: boolean | string[], messages = path) =>
  transcriptRows(messages, summarySpans(messages, summaries), id => typeof folded === 'boolean' ? folded : folded.includes(id))
    .map(row => row.kind === 'message' ? `${row.item.message.ID}${row.condensed ? '*' : ''}` : `${row.folded ? 'F' : 'S'}${row.id}(${row.count})`)
    .join(' ')

describe('transcriptRows', () => {
  it('shows every message without summaries', () => {
    expect(layout([], true)).toBe('1 2 3 8 9 10')
  })

  it('replaces a folded span and marks an unfolded one', () => {
    expect(layout([summary(8)], true)).toBe('F0:8(8) 9 10')
    expect(layout([summary(8)], false)).toBe('1* 2* 3* 8* S0:8(8) 9 10')
  })

  it('folds several spans independently', () => {
    const summaries = [summary(2), summary(10, 9)]
    expect(layout(summaries, true)).toBe('F0:2(2) 3 8 F9:10(2)')
    expect(layout(summaries, ['9:10'])).toBe('1* 2* S0:2(2) 3 8 F9:10(2)')
  })

  it('splits a reply at the end of a folded span only', () => {
    expect(layout([summary(5)], true)).toBe('F0:5(5) 8 9 10')
    expect(layout([summary(5)], false)).toBe('1* 2* 3* 8 S0:5(5) 9 10')
    const [, reply] = transcriptRows(path, summarySpans(path, [summary(5)]), () => true)
    expect(reply.kind === 'message' && reply.item.processMessages?.map(step => step.ID)).toEqual([6, 7, 8])
  })

  it('handles a branch that is condensed as a whole', () => {
    expect(layout([summary(10)], true)).toBe('F0:10(10)')
  })

  it('leaves out summaries of another branch', () => {
    expect(layout([summary(99)], true)).toBe('1 2 3 8 9 10')
  })

  it('starts at the beginning when the first message is absent', () => {
    expect(layout([summary(2, 77)], true)).toBe('F77:2(2) 3 8 9 10')
  })
})
