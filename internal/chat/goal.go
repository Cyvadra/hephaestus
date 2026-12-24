package chat

import (
	"context"
	"fmt"

	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/transform"
)

const (
	// goalTranscriptRatio is the share of the context window the evaluator's
	// transcript may fill.
	goalTranscriptRatio = 0.7
	// goalTranscriptFallbackUnits applies when no window is configured.
	goalTranscriptFallbackUnits = 64_000
)

// EvaluateGoal judges condition against the session's committed context. It
// writes nothing.
func (p *Pipeline) EvaluateGoal(ctx context.Context, sessionID uint, condition string, turns int) (transform.GoalVerdict, error) {
	sess, err := p.sessions.Get(sessionID)
	if err != nil {
		return transform.GoalVerdict{}, fmt.Errorf("chat: load session %d: %w", sessionID, err)
	}
	reg := p.registries.Current()
	settings, _, err := p.sanitizeSettings(reg, *sess)
	if err != nil {
		return transform.GoalVerdict{}, err
	}
	path, err := p.sessions.ActivePath(*sess)
	if err != nil {
		return transform.GoalVerdict{}, err
	}
	var segments []store.CompressionSegment
	compRow, err := p.sessions.ResolveCompressionReadOnly(*sess, path)
	if err != nil {
		return transform.GoalVerdict{}, err
	}
	if compRow != nil {
		if segments, err = compRow.Segments(); err != nil {
			return transform.GoalVerdict{}, err
		}
	}
	entries, err := condensedHistory(path, segments)
	if err != nil {
		return transform.GoalVerdict{}, err
	}
	window := reg.Identities[settings.Identity].ContextWindowTokens
	messages, omitted := newestWithin(entries, goalTranscriptBudget(window, condition))
	input, _ := compressInput(messages)
	return transform.EvaluateGoal(ctx, p.llm, input, omitted, condition, turns, window)
}

// goalTranscriptBudget leaves room in the window for the evaluator's prompt
// and verdict, but always keeps a quarter of it for the transcript.
func goalTranscriptBudget(window int, condition string) int {
	if window <= 0 {
		return goalTranscriptFallbackUnits
	}
	room := window - transform.GoalPromptUnits(condition) - transform.GoalOutputTokens(condition)
	return max(min(int(goalTranscriptRatio*float64(window)), room), window/4)
}

// newestWithin returns the newest messages that fit in budget estimated
// units, and whether anything was left out. The newest message is always
// present, shortened when it alone exceeds the budget.
func newestWithin(entries []historyEntry, budget int) ([]store.ChatMessage, bool) {
	start, used := len(entries), 0
	for start > 0 {
		m := entries[start-1].message
		units := transform.EstimateLength(m.Content) + transform.EstimateLength(string(m.ToolCalls))
		if used+units > budget {
			break
		}
		used += units
		start--
	}
	if start == len(entries) && start > 0 {
		m := entries[start-1].message
		m.Content = transform.LimitTextBytes(m.Content, budget)
		m.ToolCalls = nil
		return []store.ChatMessage{m}, true
	}
	messages := make([]store.ChatMessage, 0, len(entries)-start)
	for _, entry := range entries[start:] {
		messages = append(messages, entry.message)
	}
	return messages, start > 0
}
