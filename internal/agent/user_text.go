package agent

import "strings"

// Prefixes of the user-role messages that the platform writes itself.
const (
	SubagentCompletionPrefix = "Subagent completion (details available from subagent-runs API): "
	LateToolCompletionPrefix = "Late tool completion (a tool call abandoned after a force steer has now finished): "
	ToolTaskCompletionPrefix = "Background tool completion (more from tool_task with this task_id): "
	GoalContinuePrefix       = "[Automatic goal check] "
)

const steeringElsewhereNote = "(The user's steering instruction is attached to another tool result in this batch.)"

// IsGeneratedUserMessage reports whether text is a user-role message that the
// platform wrote rather than the user.
func IsGeneratedUserMessage(text string) bool {
	for _, prefix := range []string{SubagentCompletionPrefix, LateToolCompletionPrefix, ToolTaskCompletionPrefix, GoalContinuePrefix} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}
