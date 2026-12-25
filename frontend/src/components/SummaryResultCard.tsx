import { useTranslation } from 'react-i18next'
import { X } from 'lucide-react'
import Markdown from './Markdown'

export interface SummaryResult {
  /** The session whose context the summary is part of. */
  sessionId: number
  outcome: string
  text: string
}

interface Props {
  result: SummaryResult
  onDismiss: () => void
}

/** Shows a summary that was just created. The history keeps it as a divider. */
export default function SummaryResultCard({ result, onDismiss }: Props) {
  const { t } = useTranslation()
  return (
    <div className="btw-card">
      <div className="btw-head">
        <span className="btw-label">{t('chat.summarize.result')}</span>
        <span className="btw-question" />
        <button
          type="button"
          className="btw-dismiss"
          onClick={onDismiss}
          title={t('chat.summarize.dismiss')}
          aria-label={t('chat.summarize.dismiss')}
        >
          <X size={16} aria-hidden="true" />
        </button>
      </div>
      <div className="btw-body" role="status"><Markdown>{result.text}</Markdown></div>
      <div className="btw-note">{result.outcome}</div>
      <div className="btw-note">{t('chat.summarize.note')}</div>
    </div>
  )
}
