import { describe, expect, it } from 'vitest'
import { ComposerDraftStore, draftFromMessage, draftKey, type ComposerDraft } from './composerDraft'

class MemoryStorage {
  data = new Map<string, string>()
  get length() { return this.data.size }
  key(index: number) { return [...this.data.keys()][index] ?? null }
  getItem(key: string) { return this.data.get(key) ?? null }
  setItem(key: string, value: string) { this.data.set(key, value) }
  removeItem(key: string) { this.data.delete(key) }
}

const draft = (text: string, files: File[] = []): ComposerDraft => ({ text, attachmentPrefix: '', files })
const user = (ID: number, Content: string) => ({ ID, Role: 'user' as const, Content })
const key = draftKey(7, 'p')

describe('ComposerDraftStore', () => {
  it('keeps drafts apart per session and across a reload', () => {
    const storage = new MemoryStorage()
    const store = new ComposerDraftStore(storage, 'tab')
    store.update(key, { text: 'one' })
    store.update(draftKey(null, 'p'), { text: 'two' })
    store.flush()
    const reloaded = new ComposerDraftStore(storage, 'tab')
    expect([reloaded.get(key).text, reloaded.get(draftKey(null, 'p')).text, reloaded.get(draftKey(8, 'p')).text]).toEqual(['one', 'two', ''])
  })

  it('returns a rejected message, with its files, to an empty box', () => {
    const storage = new MemoryStorage()
    const store = new ComposerDraftStore(storage, 'tab')
    const file = new File(['x'], 'a.txt')
    const id = store.send(key, draft('hello', [file]), 3)
    expect(store.get(key).text).toBe('')
    store.failed(id)
    expect(store.get(key)).toEqual(draft('hello', [file]))
    expect([...storage.data.keys()]).toEqual([`hephaestus.draft.${key}`])
  })

  it('offers a rejected message instead of overwriting newer text', () => {
    const store = new ComposerDraftStore(new MemoryStorage(), 'tab')
    const id = store.send(key, draft('old'), 3)
    store.update(key, { text: 'new' })
    store.failed(id)
    expect(store.get(key).text).toBe('new')
    expect(store.failedMessages(key).map(item => item.draft.text)).toEqual(['old'])
    store.restore(id)
    expect(store.get(key).text).toBe('old\n\nnew')
    expect(store.failedMessages(key)).toEqual([])
  })

  it('drops a message that was stored although its answer was lost', () => {
    const store = new ComposerDraftStore(new MemoryStorage(), 'tab')
    store.failed(store.send(key, draft('hello'), 3), [user(4, 'hello')])
    expect(store.get(key).text).toBe('')
  })

  it('does not take an unrelated message for the unsent one', () => {
    const store = new ComposerDraftStore(new MemoryStorage(), 'tab')
    store.failed(store.send(key, draft('ok'), 3), [user(4, 'take a look'), user(5, 'ok then')])
    expect(store.get(key).text).toBe('ok')
  })

  it('keeps a refused message even if the history holds the same text', () => {
    const store = new ComposerDraftStore(new MemoryStorage(), 'tab')
    const id = store.send(key, draft('ok'), 3)
    store.update(key, { text: 'typed since' })
    store.failed(id)
    store.failed(id, [user(4, 'ok')])
    expect(store.failedMessages(key)).toHaveLength(1)
  })

  it('follows what another tab did with its message', () => {
    const storage = new MemoryStorage()
    let now = 1_000
    const fresh = draftKey(null, 'p')
    const store = new ComposerDraftStore(storage, 'tab', () => now)
    const sent = store.send(fresh, draft('first'), 0)
    const rejected = store.send(key, draft('second'), 3)
    store.update(key, { text: 'typed since' })
    store.failed(rejected)
    const other = new ComposerDraftStore(storage, 'other', () => now)
    expect(other.failedMessages(key)).toHaveLength(1)
    store.moveToSession(sent, draftKey(8, 'p'))
    store.delivered(sent)
    store.restore(rejected)
    now += 10 * 60_000
    other.reconcile(fresh, [])
    expect(other.get(fresh).text).toBe('')
    other.storageChanged(`hephaestus.unsent.${rejected}`)
    expect(other.failedMessages(key)).toEqual([])
  })

  it('forgets a delivered message', () => {
    const storage = new MemoryStorage()
    const store = new ComposerDraftStore(storage, 'tab')
    const id = store.send(key, draft('hello'), 3)
    store.delivered(id)
    store.failed(id)
    expect(store.get(key).text).toBe('')
    expect(storage.length).toBe(0)
  })

  it('settles a send that a reload interrupted against the history', () => {
    for (const [messages, want] of [
      [[user(2, 'hello')], 'hello'],
      [[user(2, 'hello'), user(4, 'hello')], ''],
      [[user(4, '[file name]: a\n[file size]: 1\n\nhello')], ''],
    ] as const) {
      const storage = new MemoryStorage()
      new ComposerDraftStore(storage, 'tab').send(key, draft('hello'), 3)
      const reloaded = new ComposerDraftStore(storage, 'tab')
      reloaded.reconcile(key, [...messages])
      expect(reloaded.get(key).text).toBe(want)
    }
  })

  it('leaves sends in progress alone, here and in other tabs', () => {
    const storage = new MemoryStorage()
    let now = 1_000
    const store = new ComposerDraftStore(storage, 'tab', () => now)
    store.send(key, draft('hello'), 3)
    store.reconcile(key, [])
    expect(store.get(key).text).toBe('')
    const other = new ComposerDraftStore(storage, 'other', () => now)
    other.reconcile(key, [])
    expect(other.get(key).text).toBe('')
    now += 10 * 60_000
    other.reconcile(key, [])
    expect(other.get(key).text).toBe('hello')
  })

  it('moves a first message and newer typing to the created session', () => {
    const store = new ComposerDraftStore(new MemoryStorage(), 'tab')
    const fresh = draftKey(null, 'p')
    const id = store.send(fresh, draft('first'), 0)
    store.update(fresh, { text: 'typed since' })
    store.moveToSession(id, key)
    expect([store.get(fresh).text, store.get(key).text]).toEqual(['', 'typed since'])
    store.failed(id)
    expect(store.failedMessages(key)).toHaveLength(1)
  })

  it('does not bring a command back after a reload', () => {
    const storage = new MemoryStorage()
    new ComposerDraftStore(storage, 'tab').send(key, draft('/compact'), 3)
    expect(storage.length).toBe(0)
  })

  it('survives full storage and drops damaged or expired entries', () => {
    const storage = new MemoryStorage()
    storage.setItem('hephaestus.draft.a', '{')
    storage.setItem('hephaestus.draft.b', JSON.stringify({ text: 'x', attachmentPrefix: '', at: 0 }))
    storage.setItem('other', 'kept')
    const store = new ComposerDraftStore(storage, 'tab')
    expect([...storage.data.keys()]).toEqual(['other'])
    storage.setItem = () => { throw new Error('quota') }
    store.failed(store.send(key, draft('hello'), 0))
    expect(store.get(key).text).toBe('hello')
  })
})

describe('draftFromMessage', () => {
  it('separates the attachment header from the text', () => {
    const header = '[file name]: uploads/a.txt\n[file size]: 1 KB\n\n'
    expect(draftFromMessage(`${header}read this`)).toEqual({ text: 'read this', attachmentPrefix: header, files: [] })
    expect(draftFromMessage('plain')).toEqual(draft('plain'))
  })
})
