import { describe, expect, it, vi } from 'vitest'
import { getActiveChatRun, cancelSteering, getSteering, putSteering, respondToQuestions } from './client'

vi.mock('./auth', () => ({
  authFetch: vi.fn(),
}))

import { authFetch } from './auth'

describe('active run discovery', () => {
  it('maps only explicit no-active-run responses to null and forwards cancellation', async () => {
    const signal = new AbortController().signal
    vi.mocked(authFetch).mockResolvedValue(new Response(JSON.stringify({ error: 'no active chat run' }), { status: 404 }))
    await expect(getActiveChatRun(7, signal)).resolves.toBeNull()
    expect(authFetch).toHaveBeenLastCalledWith('/api/v1/sessions/7/chat-run', { signal })
  })

  it('does not swallow server or unrelated not-found errors', async () => {
    for (const status of [404, 500]) {
      vi.mocked(authFetch).mockResolvedValue(new Response(JSON.stringify({ error: 'session unavailable' }), { status }))
      await expect(getActiveChatRun(7)).rejects.toThrow('session unavailable')
    }
  })
})

describe('respondToQuestions', () => {
  it('accepts an empty successful response', async () => {
    vi.mocked(authFetch).mockResolvedValue(new Response(null, { status: 204 }))

    await expect(respondToQuestions(7, 12, [{ question_id: 'stack', selected_option_ids: ['go'] }])).resolves.toBeUndefined()
  })
})

describe('steering requests', () => {
  it('maps an empty active-run steering response to null', async () => {
    vi.mocked(authFetch).mockResolvedValue(new Response(null, { status: 204 }))

    await expect(getSteering(7)).resolves.toBeNull()
  })

  it('sends the requested mode and parses the queued instruction', async () => {
    vi.mocked(authFetch).mockResolvedValue(new Response(JSON.stringify({ status: 'queued', run_id: 12, text: 'focus', mode: 'aggressive' })))

    await expect(putSteering(7, 'focus', 'aggressive')).resolves.toEqual({ status: 'queued', run_id: 12, text: 'focus', mode: 'aggressive' })
    expect(authFetch).toHaveBeenLastCalledWith('/api/v1/sessions/7/chat-run/steering', expect.objectContaining({ method: 'PUT', body: JSON.stringify({ text: 'focus', mode: 'aggressive' }) }))
  })

  it('cancels the replaceable instruction', async () => {
    vi.mocked(authFetch).mockResolvedValue(new Response(JSON.stringify({ status: 'cancelled' })))

    await expect(cancelSteering(7)).resolves.toEqual({ status: 'cancelled' })
    expect(authFetch).toHaveBeenLastCalledWith('/api/v1/sessions/7/chat-run/steering', { method: 'DELETE' })
  })
})