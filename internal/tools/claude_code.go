package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/Cyvadra/hephaestus/internal/toolkit"
	claudecode "github.com/Cyvadra/hephaestus/pkg/claude-code"

	"github.com/Cyvadra/claude-agent-sdk-go/types"
)

const defaultClaudeCodeMaxChars = 20_000

// ClaudeCodeService is the part of claudecode.Manager the tools use.
type ClaudeCodeService interface {
	Run(ctx context.Context, req claudecode.Request) (*claudecode.TurnResult, error)
	Continue(ctx context.Context, req claudecode.Request) (*claudecode.TurnResult, error)
	Stop(ctx context.Context, owner uint, cwd, sessionID string) error
	List(cwd string, limit int) ([]claudecode.SessionInfo, error)
	GetInfo(cwd, sessionID string) (*claudecode.SessionInfo, error)
	Messages(cwd, sessionID string, limit, offset int) ([]types.SessionMessage, error)
	Fork(owner uint, cwd, sessionID, upToMessageID, title string) (string, error)
}

// ClaudeCodeConfig configures the claude_code_* tools.
type ClaudeCodeConfig struct {
	// Enabled makes the tools available to the LLM. The tools are always
	// registered so tool groups validate, but disabled ones are skipped when
	// groups are expanded.
	Enabled bool
	// Access bounds which absolute directories the tools may be pointed at.
	Access FileAccessConfig
	// AllowSkipPermissions permits --dangerously-skip-permissions. Runs
	// under toolkit.WithAutoApprove (workflow steps) are always permitted.
	AllowSkipPermissions bool
	// MaxChars truncates text returned to the LLM. Default 20000.
	MaxChars int
}

// claudeCodeTool is one claude_code_* tool.
type claudeCodeTool struct {
	name        string
	description string
	properties  map[string]any
	required    []string
	audited     bool
	config      ClaudeCodeConfig
	service     ClaudeCodeService
	run         func(t *claudeCodeTool, ctx context.Context, args map[string]any, cwd string) *toolkit.ToolResult
}

func (t *claudeCodeTool) Name() string        { return t.name }
func (t *claudeCodeTool) Description() string { return t.description }
func (t *claudeCodeTool) Audited() bool       { return t.audited }
func (t *claudeCodeTool) Available() bool     { return t.config.Enabled && t.service != nil }
func (t *claudeCodeTool) Delegating()         {}

func (t *claudeCodeTool) Parameters() map[string]any {
	props := map[string]any{"path": claudeCodePathParam}
	for k, v := range t.properties {
		props[k] = v
	}
	return map[string]any{
		"type":       "object",
		"properties": props,
		"required":   append([]string{"path"}, t.required...),
	}
}

func (t *claudeCodeTool) Execute(ctx context.Context, args map[string]any) *toolkit.ToolResult {
	if t.service == nil {
		return toolkit.ErrorResult(t.name + ": Claude Code is not enabled")
	}
	cwd, err := claudeCodePath(ctx, args, t.config.Access)
	if err != nil {
		return toolkit.ErrorResult(t.name + ": " + err.Error())
	}
	return t.run(t, ctx, args, cwd)
}

var claudeCodePathParam = map[string]any{
	"type":        "string",
	"description": "Absolute path of the directory Claude Code works in. Required; relative paths and ~ are rejected.",
}

// claudeCodePath validates the mandatory absolute path argument.
func claudeCodePath(ctx context.Context, args map[string]any, access FileAccessConfig) (string, error) {
	raw, _ := args["path"].(string)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("path is required and must be an absolute directory path")
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("path must be absolute, got %q", raw)
	}
	resolved, err := projectPath(ctx, filepath.Clean(raw), access)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("path %q is not accessible: %w", raw, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("path %q is not a directory", raw)
	}
	return resolved, nil
}

var claudeCodeModes = map[string]types.PermissionMode{
	"default":           types.PermissionModeDefault,
	"plan":              types.PermissionModePlan,
	"acceptEdits":       types.PermissionModeAcceptEdits,
	"bypassPermissions": types.PermissionModeBypassPermissions,
}

var claudeCodeEfforts = map[string]types.EffortLevel{
	"low":    types.EffortLow,
	"medium": types.EffortMedium,
	"high":   types.EffortHigh,
	"xhigh":  types.EffortXHigh,
	"max":    types.EffortMax,
}

// turnArgs parses the mode, effort and skip-permissions arguments shared by
// run and continue, enforcing the skip-permissions gate.
func (t *claudeCodeTool) turnArgs(ctx context.Context, args map[string]any, cwd string) (claudecode.Request, error) {
	req := claudecode.Request{Cwd: cwd}
	req.Owner, _ = toolkit.SessionIDFromContext(ctx)
	req.Prompt, _ = args["prompt"].(string)
	req.Model, _ = args["model"].(string)
	req.SessionID, _ = args["session_id"].(string)
	if id, _ := args["resume_session_id"].(string); id != "" {
		req.SessionID = id
	}
	req.Fork, _ = args["fork"].(bool)
	if strings.TrimSpace(req.Prompt) == "" {
		return req, errors.New("prompt is required")
	}
	if name, _ := args["mode"].(string); name != "" {
		mode, ok := claudeCodeModes[name]
		if !ok {
			return req, fmt.Errorf("mode must be one of default, plan, acceptEdits, bypassPermissions; got %q", name)
		}
		req.Mode = mode
	}
	if name, _ := args["effort"].(string); name != "" {
		effort, ok := claudeCodeEfforts[name]
		if !ok {
			return req, fmt.Errorf("effort must be one of low, medium, high, xhigh, max; got %q", name)
		}
		req.Effort = effort
	}
	skip, _ := args["dangerously_skip_permissions"].(bool)
	req.SkipPermissions = skip || req.Mode == types.PermissionModeBypassPermissions
	if req.SkipPermissions {
		if req.Mode == types.PermissionModePlan {
			return req, errors.New("plan mode cannot be combined with skipping permissions")
		}
		if !t.config.AllowSkipPermissions && !toolkit.AutoApproveFromContext(ctx) {
			return req, errors.New("skipping permissions is disabled (set HEPHAESTUS_CLAUDE_CODE_ALLOW_SKIP_PERMISSIONS=true to allow it)")
		}
		if req.Mode == types.PermissionModeBypassPermissions || req.Mode == "" {
			req.Mode = types.PermissionModeBypassPermissions
		}
	}
	req.OnProgress = func(chunk string) { toolkit.ReportOutput(ctx, chunk) }
	return req, nil
}

type claudeCodeTurnJSON struct {
	SessionID          string   `json:"session_id"`
	Text               string   `json:"text"`
	PlanPending        bool     `json:"plan_pending,omitempty"`
	Plan               string   `json:"plan,omitempty"`
	CostUSD            float64  `json:"cost_usd"`
	NumTurns           int      `json:"num_turns"`
	IsError            bool     `json:"is_error,omitempty"`
	PermissionsSkipped bool     `json:"permissions_skipped,omitempty"`
	DeniedTools        []string `json:"denied_tools,omitempty"`
	Next               string   `json:"next,omitempty"`
}

func (t *claudeCodeTool) turnResult(res *claudecode.TurnResult, err error) *toolkit.ToolResult {
	if err != nil {
		return toolkit.ErrorResult(t.name + ": " + err.Error())
	}
	out := claudeCodeTurnJSON{
		SessionID:          res.SessionID,
		Text:               t.truncate(res.Text),
		PlanPending:        res.PlanPending,
		Plan:               t.truncate(res.Plan),
		CostUSD:            res.CostUSD,
		NumTurns:           res.NumTurns,
		IsError:            res.IsError,
		PermissionsSkipped: res.PermissionsSkipped,
		DeniedTools:        res.Denied,
	}
	switch {
	case res.PlanPending:
		out.Next = "Review the plan. To approve it, call claude_code_continue with the same path and session_id, mode=acceptEdits and a prompt such as \"Proceed with the plan.\" To revise it, continue with mode=plan and your feedback."
	case len(res.Denied) > 0:
		out.Next = "Some tools were denied because no human could approve them. Retry with mode=acceptEdits, or with dangerously_skip_permissions if that is enabled."
	}
	result := jsonResult(t.name, out)
	result.IsError = res.IsError
	return result
}

func (t *claudeCodeTool) truncate(s string) string {
	limit := t.config.MaxChars
	if limit <= 0 {
		limit = defaultClaudeCodeMaxChars
	}
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	return string(runes[:limit]) + "\n…[truncated]"
}

var (
	claudeCodeModeParam = map[string]any{
		"type":        "string",
		"enum":        []string{"default", "plan", "acceptEdits", "bypassPermissions"},
		"description": "Permission mode. plan: research and propose a plan without editing (the plan is returned for your review). acceptEdits: edit files freely. default: ask for everything (non-read tools are denied unattended). bypassPermissions is the same as dangerously_skip_permissions.",
	}
	claudeCodeSkipParam = map[string]any{
		"type":        "boolean",
		"description": "Run with --dangerously-skip-permissions: Claude Code executes every tool without asking. Disabled unless the operator enabled it. Cannot be combined with mode=plan.",
	}
	claudeCodeEffortParam = map[string]any{
		"type":        "string",
		"enum":        []string{"low", "medium", "high", "xhigh", "max"},
		"description": "Thinking effort. Defaults to low, or medium in plan mode; an explicit value always wins, including in plan mode. Changing it on continue restarts the session's CLI process.",
	}
	claudeCodeSessionParam = map[string]any{"type": "string", "description": "Claude Code session id returned by claude_code_run."}
)

// NewClaudeCodeTools returns the claude_code_* tools backed by service.
func NewClaudeCodeTools(service ClaudeCodeService, config ClaudeCodeConfig) []toolkit.Tool {
	mk := func(name, description string, audited bool, props map[string]any, required []string, run func(*claudeCodeTool, context.Context, map[string]any, string) *toolkit.ToolResult) toolkit.Tool {
		return &claudeCodeTool{name: name, description: description, audited: audited, properties: props, required: required, config: config, service: service, run: run}
	}
	return []toolkit.Tool{
		mk("claude_code_run",
			"Start a Claude Code session in a directory and run its first turn: a coding agent that can read, edit and run code. Use mode=plan to get a plan first; the plan is returned in `plan`. Returns a session_id for follow-up turns with claude_code_continue.",
			true,
			map[string]any{
				"prompt":                       map[string]any{"type": "string", "description": "The task for Claude Code."},
				"mode":                         claudeCodeModeParam,
				"effort":                       claudeCodeEffortParam,
				"model":                        map[string]any{"type": "string", "description": "Optional model override."},
				"resume_session_id":            map[string]any{"type": "string", "description": "Resume this earlier session instead of starting a new one."},
				"fork":                         map[string]any{"type": "boolean", "description": "With resume_session_id: branch into a new session instead of appending."},
				"dangerously_skip_permissions": claudeCodeSkipParam,
			}, []string{"prompt"},
			func(t *claudeCodeTool, ctx context.Context, args map[string]any, cwd string) *toolkit.ToolResult {
				req, err := t.turnArgs(ctx, args, cwd)
				if err != nil {
					return toolkit.ErrorResult(t.name + ": " + err.Error())
				}
				return t.turnResult(t.service.Run(ctx, req))
			}),
		mk("claude_code_continue",
			"Send the next turn to an existing Claude Code session (multi-turn). To approve a plan returned by plan mode, continue with mode=acceptEdits.",
			true,
			map[string]any{
				"session_id":                   claudeCodeSessionParam,
				"prompt":                       map[string]any{"type": "string", "description": "Follow-up message."},
				"mode":                         claudeCodeModeParam,
				"effort":                       claudeCodeEffortParam,
				"dangerously_skip_permissions": claudeCodeSkipParam,
			}, []string{"session_id", "prompt"},
			func(t *claudeCodeTool, ctx context.Context, args map[string]any, cwd string) *toolkit.ToolResult {
				req, err := t.turnArgs(ctx, args, cwd)
				if err != nil {
					return toolkit.ErrorResult(t.name + ": " + err.Error())
				}
				if req.SessionID == "" {
					return toolkit.ErrorResult(t.name + ": session_id is required")
				}
				return t.turnResult(t.service.Continue(ctx, req))
			}),
		mk("claude_code_sessions",
			"List Claude Code sessions stored for a directory, newest first.",
			false,
			map[string]any{"limit": map[string]any{"type": "integer", "description": "Maximum sessions to return (default 20)."}},
			nil,
			func(t *claudeCodeTool, _ context.Context, args map[string]any, cwd string) *toolkit.ToolResult {
				limit := 20
				if v, ok := args["limit"].(float64); ok && v >= 1 {
					limit = int(v)
				}
				infos, err := t.service.List(cwd, limit)
				if err != nil {
					return toolkit.ErrorResult(t.name + ": " + err.Error())
				}
				return jsonResult(t.name, map[string]any{"sessions": infos})
			}),
		mk("claude_code_session_get",
			"Read a Claude Code session's summary and its most recent transcript messages.",
			false,
			map[string]any{
				"session_id": claudeCodeSessionParam,
				"limit":      map[string]any{"type": "integer", "description": "Number of most recent messages (default 10)."},
			}, []string{"session_id"},
			func(t *claudeCodeTool, _ context.Context, args map[string]any, cwd string) *toolkit.ToolResult {
				id, _ := args["session_id"].(string)
				if id == "" {
					return toolkit.ErrorResult(t.name + ": session_id is required")
				}
				info, err := t.service.GetInfo(cwd, id)
				if err != nil {
					return toolkit.ErrorResult(t.name + ": " + err.Error())
				}
				limit := 10
				if v, ok := args["limit"].(float64); ok && v >= 1 {
					limit = int(v)
				}
				msgs, err := t.service.Messages(cwd, id, 0, 0)
				if err != nil {
					return toolkit.ErrorResult(t.name + ": " + err.Error())
				}
				if len(msgs) > limit {
					msgs = msgs[len(msgs)-limit:]
				}
				type message struct {
					UUID string `json:"uuid"`
					Role string `json:"role"`
					Text string `json:"text"`
				}
				out := make([]message, 0, len(msgs))
				for _, m := range msgs {
					out = append(out, message{UUID: m.UUID, Role: m.Type, Text: t.truncate(fmt.Sprint(m.Message))})
				}
				return jsonResult(t.name, map[string]any{"session": info, "messages": out})
			}),
		mk("claude_code_fork",
			"Copy a Claude Code session (optionally only up to a message) into a new session to explore an alternative. Continue it with claude_code_continue.",
			false,
			map[string]any{
				"session_id":       claudeCodeSessionParam,
				"up_to_message_id": map[string]any{"type": "string", "description": "Copy only up to and including this message uuid."},
				"title":            map[string]any{"type": "string", "description": "Optional title for the new session."},
			}, []string{"session_id"},
			func(t *claudeCodeTool, ctx context.Context, args map[string]any, cwd string) *toolkit.ToolResult {
				id, _ := args["session_id"].(string)
				if id == "" {
					return toolkit.ErrorResult(t.name + ": session_id is required")
				}
				upTo, _ := args["up_to_message_id"].(string)
				title, _ := args["title"].(string)
				owner, _ := toolkit.SessionIDFromContext(ctx)
				newID, err := t.service.Fork(owner, cwd, id, upTo, title)
				if err != nil {
					return toolkit.ErrorResult(t.name + ": " + err.Error())
				}
				return jsonResult(t.name, map[string]any{"session_id": newID, "forked_from": id})
			}),
		mk("claude_code_stop",
			"Interrupt a running Claude Code session and shut its process down. The session stays on disk and can be continued later.",
			false,
			map[string]any{"session_id": claudeCodeSessionParam}, []string{"session_id"},
			func(t *claudeCodeTool, ctx context.Context, args map[string]any, cwd string) *toolkit.ToolResult {
				id, _ := args["session_id"].(string)
				if id == "" {
					return toolkit.ErrorResult(t.name + ": session_id is required")
				}
				owner, _ := toolkit.SessionIDFromContext(ctx)
				if err := t.service.Stop(ctx, owner, cwd, id); err != nil {
					return toolkit.ErrorResult(t.name + ": " + err.Error())
				}
				return jsonResult(t.name, map[string]any{"session_id": id, "stopped": true})
			}),
	}
}
