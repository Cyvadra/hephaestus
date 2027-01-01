import { useEffect, useId, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { ChevronRight, Layers } from 'lucide-react'
import type { HistorySummary } from '../api/types'
import Markdown from './Markdown'

interface Props {
  id: string
  summary: HistorySummary
  count: number
  /** Whether the card stands in for the messages it covers. */
  folded: boolean
  /** The result line of the command that just created this summary. */
  outcome?: string
  /** Called before the card changes height. */
  onBeforeResize: () => void
  onFoldedChange: (folded: boolean) => void
}

/** A span of the conversation that the model sees only as a summary. */
export default function SummaryCard({ id, summary, count, folded, outcome, onBeforeResize, onFoldedChange }: Props) {
  const { t } = useTranslation()
  const [open, setOpen] = useState(outcome != null)
  const bodyId = useId()
  useEffect(() => {
    if (outcome != null) setOpen(true)
  }, [outcome])

  return (
    <section className="summary-card" data-summary-id={id} aria-label={t('chat.summarize.card', { count })}>
      <div className="summary-card-head">
        <button
          type="button"
          className="summary-card-toggle"
          aria-expanded={open}
          aria-controls={bodyId}
          onClick={() => {
            onBeforeResize()
            setOpen(!open)
          }}
        >
          <ChevronRight className="summary-card-chevron" size={15} aria-hidden="true" />
          <Layers size={14} aria-hidden="true" />
          <span>{t('chat.summarize.card', { count })}</span>
        </button>
        <button type="button" className="summary-card-originals" aria-pressed={!folded} onClick={() => onFoldedChange(!folded)}>
          {t(folded ? 'chat.summarize.showOriginals' : 'chat.summarize.hideOriginals')}
        </button>
      </div>
      {outcome != null && <div className="summary-card-outcome" role="status">{outcome}</div>}
      <div id={bodyId} hidden={!open}>
        {open && <>
          <div className="summary-card-body"><Markdown>{summary.content}</Markdown></div>
          <div className="summary-card-note">{t('chat.summarize.note')}</div>
        </>}
      </div>
    </section>
  )
}
