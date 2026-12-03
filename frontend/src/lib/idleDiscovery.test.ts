import { afterEach, describe, expect, it, vi } from 'vitest'
import { startIdleDiscovery } from './idleDiscovery'

afterEach(() => vi.useRealTimers())

describe('idle discovery', () => {
  it('never overlaps slow requests and schedules from completion', async () => {
    vi.useFakeTimers()
    let finish!: () => void
    const check = vi.fn(() => new Promise<void>(resolve => { finish = resolve }))
    const loop = startIdleDiscovery(check, () => true)
    await vi.advanceTimersByTimeAsync(20000)
    expect(check).toHaveBeenCalledTimes(1)
    finish()
    await vi.advanceTimersByTimeAsync(4999)
    expect(check).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(1)
    expect(check).toHaveBeenCalledTimes(2)
    loop.stop()
    finish()
  })

  it('refreshes idle history even when no run is discovered', async () => {
    vi.useFakeTimers()
    const history = vi.fn().mockResolvedValue(undefined)
    const lookup = vi.fn().mockResolvedValue(null)
    const loop = startIdleDiscovery(async () => { await lookup(); await history() }, () => true)
    await vi.advanceTimersByTimeAsync(15000)
    expect(history).toHaveBeenCalledTimes(4)
    loop.stop()
  })

  it('suspends hidden checks, wakes immediately and stops pending work', async () => {
    vi.useFakeTimers()
    let visible = false
    const check = vi.fn().mockResolvedValue(undefined)
    const loop = startIdleDiscovery(check, () => visible)
    await vi.advanceTimersByTimeAsync(20000)
    expect(check).not.toHaveBeenCalled()
    visible = true
    loop.wake()
    await vi.advanceTimersByTimeAsync(0)
    expect(check).toHaveBeenCalledTimes(1)
    loop.stop()
    await vi.advanceTimersByTimeAsync(20000)
    expect(check).toHaveBeenCalledTimes(1)
  })

  it('backs off failures and resets the cadence after recovery', async () => {
    vi.useFakeTimers()
    const check = vi.fn().mockRejectedValueOnce(new Error('offline')).mockResolvedValue(undefined)
    const loop = startIdleDiscovery(check, () => true)
    await vi.advanceTimersByTimeAsync(9999)
    expect(check).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(1)
    expect(check).toHaveBeenCalledTimes(2)
    await vi.advanceTimersByTimeAsync(5000)
    expect(check).toHaveBeenCalledTimes(3)
    loop.stop()
  })
})
