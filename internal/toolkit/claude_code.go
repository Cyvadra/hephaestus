package toolkit

import "context"

// ClaudeCodeTool is a skeleton tool for integrating Claude Code.
type ClaudeCodeTool struct{}

// NewClaudeCodeTool creates a new ClaudeCodeTool.
func NewClaudeCodeTool() *ClaudeCodeTool {
	return &ClaudeCodeTool{}
}

func (t *ClaudeCodeTool) Name() string {
	return "claude_code"
}

func (t *ClaudeCodeTool) Description() string {
	return "TODO: describe claude_code tool"
}

func (t *ClaudeCodeTool) Parameters() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{},
	}
}

func (t *ClaudeCodeTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	return ErrorResult("claude_code: not implemented")
}
