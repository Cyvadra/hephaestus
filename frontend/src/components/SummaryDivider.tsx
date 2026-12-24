import { useTranslation } from 'react-i18next'
import type { HistorySummary } from '../api/types'
import Markdown from './Markdown'

/** Marks the end of a span that the model sees only as a summary. */
export default function SummaryDivider({ summary }: { summary: HistorySummary }) {
  const { t } = useTranslation()
  return (
    <details className="summary-divider">
      <summary>{t(summary.first_message_id === 0 ? 'chat.summarize.dividerUpTo' : 'chat.summarize.dividerFrom')}</summary>
      <div className="summary-divider-body"><Markdown>{summary.content}</Markdown></div>
    </details>
  )
}
