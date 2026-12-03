import { describe, expect, it } from 'vitest'
import { adjacentUserMessage } from './userMessageNavigation'

describe('adjacentUserMessage', () => {
  const items = [{ id: 10 }, { id: 20 }, { id: 30 }]

  it('moves to adjacent messages in either direction', () => {
    expect(adjacentUserMessage(items, 20, -1)).toEqual(items[0])
    expect(adjacentUserMessage(items, 20, 1)).toEqual(items[2])
  })

  it('stops at the first and last message', () => {
    expect(adjacentUserMessage(items, 10, -1)).toBeUndefined()
    expect(adjacentUserMessage(items, 30, 1)).toBeUndefined()
    expect(adjacentUserMessage([{ id: 1 }], 1, -1)).toBeUndefined()
    expect(adjacentUserMessage([{ id: 1 }], 1, 1)).toBeUndefined()
  })

  it('does not navigate if the selected message is missing', () => {
    expect(adjacentUserMessage([], 10, 1)).toBeUndefined()
    expect(adjacentUserMessage(items, 99, -1)).toBeUndefined()
  })
})
