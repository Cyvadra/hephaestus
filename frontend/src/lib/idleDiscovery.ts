// Schedule from completion, not from start: even slow lookups never overlap.
export function startIdleDiscovery(check: () => Promise<void>, visible: () => boolean, delay = 5000) {
  let stopped = false
  let running = false
  let requested = false
  let failures = 0
  let timer: ReturnType<typeof setTimeout> | undefined
  const wake = () => {
    if (stopped) return
    if (timer != null) clearTimeout(timer)
    if (!visible()) return
    if (running) {
      requested = true
      return
    }
    running = true
    requested = false
    void check().then(() => { failures = 0 }, () => { failures = Math.min(failures + 1, 4) }).finally(() => {
      running = false
      if (stopped || !visible()) return
      timer = setTimeout(wake, requested ? 0 : delay * 2 ** failures)
    })
  }
  wake()
  return {
    wake,
    stop: () => {
      stopped = true
      if (timer != null) clearTimeout(timer)
    },
  }
}
