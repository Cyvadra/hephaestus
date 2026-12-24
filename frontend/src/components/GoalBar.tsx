import { useTranslation } from 'react-i18next'
import { Target, X } from 'lucide-react'
import type { SessionGoal } from '../api/types'

interface Props {
  goal: SessionGoal
  onClear: () => void
}

/** Shows the session goal set with /goal and the result of its last check. */
export default function GoalBar({ goal, onClear }: Props) {
  const { t } = useTranslation()
  return (
    <div className={`goal-bar ${goal.status}`} role="status">
      <Target size={15} aria-hidden="true" />
      <div className="goal-bar-text">
        <div className="goal-bar-head">
          <strong>{t(`chat.goal.status.${goal.status}`)}</strong>
          <span className="goal-bar-condition" title={goal.condition}>{goal.condition}</span>
          <small>{t('chat.goal.turns', { count: goal.turns })}</small>
        </div>
        {goal.reason && <div className="goal-bar-reason" title={goal.reason}>{goal.reason}</div>}
      </div>
      <button type="button" className="btw-dismiss" onClick={onClear} title={t('chat.goal.clear')} aria-label={t('chat.goal.clear')}>
        <X size={16} aria-hidden="true" />
      </button>
    </div>
  )
}
