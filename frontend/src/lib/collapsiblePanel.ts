import type { ToggleEvent } from 'react'

/** After collapsing from a sticky summary mid-scroll, bring the panel back into view if it ended up off-screen. */
export function keepCollapsedPanelInView(event: ToggleEvent<HTMLDetailsElement>) {
  const panel = event.currentTarget
  if (event.target !== panel || panel.open) return
  panel.scrollIntoView({ block: 'nearest' })
}
