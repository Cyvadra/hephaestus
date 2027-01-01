import { useTranslation } from 'react-i18next'

export type HistoryView = 'condensed' | 'full'

interface Props {
  view: HistoryView
  onChange: (view: HistoryView) => void
}

/** Chooses whether summarized messages are folded into their summaries. */
export default function HistoryViewSwitch({ view, onChange }: Props) {
  const { t } = useTranslation()
  return (
    <div className="history-view-switch" role="group" aria-label={t('chat.historyView.label')}>
      {(['condensed', 'full'] as const).map(value => (
        <button key={value} type="button" aria-pressed={view === value} title={t(`chat.historyView.${value}Hint`)} onClick={() => onChange(value)}>
          {t(`chat.historyView.${value}`)}
        </button>
      ))}
    </div>
  )
}
