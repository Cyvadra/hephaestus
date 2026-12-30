package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Cyvadra/hephaestus/internal/registry"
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
	// AllowSkipPermissions makes execute turns run with
	// --dangerously-skip-permissions; otherwise they run in acceptEdits and
	// tools needing approval are denied. Runs under toolkit.WithAutoApprove
	// (workflow steps) always skip.
	AllowSkipPermissions bool
	// Models are the model names offered to the LLM by claude_code_models.
	// When non-empty, claude_code_run rejects any other name.
	Models []string
	// DefaultModel is the model used when a run names none; empty means the
	// CLI's own default.
	DefaultModel string
	// Profiles returns the current profiles in name order. A selected profile
	// supplies its own models, replacing Models and DefaultModel. Nil means
	// none.
	Profiles func() []registry.ClaudeCodeProfile
	// MaxTurnTime is the service's per-turn limit. Background turns get at
	// least this long.
	MaxTurnTime time.Duration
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
	// async marks a tool that runs a whole turn and may take minutes.
	async bool
	// noPath marks a tool that does not work in a directory.
	noPath  bool
	config  ClaudeCodeConfig
	service ClaudeCodeService
	run     func(t *claudeCodeTool, ctx context.Context, args map[string]any, cwd string) *toolkit.ToolResult
}

func (t *claudeCodeTool) Name() string        { return t.name }
func (t *claudeCodeTool) Description() string { return t.description }
func (t *claudeCodeTool) Audited() bool       { return t.audited }
func (t *claudeCodeTool) Available() bool     { return t.config.Enabled && t.service != nil }
func (t *claudeCodeTool) Delegating()         {}
func (t *claudeCodeTool) AsyncCapable() bool  { return t.async }

func (t *claudeCodeTool) Parameters() map[string]any {
	props := map[string]any{}
	required := []string{}
	if !t.noPath {
		props["path"] = claudeCodePathParam
		required = append(required, "path")
	}
	for k, v := range t.properties {
		props[k] = v
	}
	return map[string]any{
		"type":       "object",
		"properties": props,
		"required":   append(required, t.required...),
		// Unknown arguments, including ones removed from earlier versions,
		// are rejected by toolkit validation instead of silently ignored.
		"additionalProperties": false,
	}
}

// asyncTurnTime bounds a turn started with async=true, unless the configured
// limit is higher.
const asyncTurnTime = 12 * time.Hour

func (t *claudeCodeTool) Execute(ctx context.Context, args map[string]any) *toolkit.ToolResult {
	if t.service == nil {
		return toolkit.ErrorResult(t.name + ": Claude Code is not enabled")
	}
	if t.noPath {
		return t.run(t, ctx, args, "")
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

var claudeCodeModes = map[string]claudecode.Mode{
	"plan":    claudecode.ModePlan,
	"execute": claudecode.ModeExecute,
}

var claudeCodeEfforts = map[string]types.EffortLevel{
	"low":    types.EffortLow,
	"medium": types.EffortMedium,
	"high":   types.EffortHigh,
	"xhigh":  types.EffortXHigh,
	"max":    types.EffortMax,
}

// turnArgs parses the arguments shared by run and continue. An omitted mode
// or effort is left empty so the session keeps its own.
func (t *claudeCodeTool) turnArgs(ctx context.Context, args map[string]any, cwd string) (claudecode.Request, error) {
	req := claudecode.Request{Cwd: cwd}
	req.Owner, _ = toolkit.SessionIDFromContext(ctx)
	req.Prompt, _ = args["prompt"].(string)
	req.SessionID, _ = args["session_id"].(string)
	if strings.TrimSpace(req.Prompt) == "" {
		return req, errors.New("prompt is required")
	}
	if name, _ := args["mode"].(string); name != "" {
		mode, ok := claudeCodeModes[name]
		if !ok {
			return req, fmt.Errorf("mode must be one of plan, execute; got %q", name)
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
	// What execute may do is the operator's decision, made on every call.
	req.SkipPermissions = t.config.AllowSkipPermissions || toolkit.AutoApproveFromContext(ctx)
	req.OnProgress = func(chunk string) { toolkit.ReportOutput(ctx, chunk) }
	req.OnSession = func(id string) { toolkit.ReportDetail(ctx, "Claude Code session_id: "+id) }
	if req.SessionID != "" {
		req.OnSession(req.SessionID)
	}
	return req, nil
}

func (t *claudeCodeTool) profiles() []registry.ClaudeCodeProfile {
	if t.config.Profiles == nil {
		return nil
	}
	return t.config.Profiles()
}

// profileAndModel resolves the optional profile and model arguments of a new
// session. An omitted profile is the default one, or "" for the operator's
// environment settings when no profile is the default.
func (t *claudeCodeTool) profileAndModel(args map[string]any) (profile, model string, err error) {
	wanted, _ := args["profile"].(string)
	wanted = strings.TrimSpace(wanted)
	models, defaultModel := t.config.Models, ""
	for _, p := range t.profiles() {
		if p.Name == wanted || (wanted == "" && p.IsDefault) {
			profile, models, defaultModel = p.Name, p.Models, p.DefaultModel
			break
		}
	}
	if profile != wanted && wanted != "" {
		return "", "", fmt.Errorf("unknown profile %q; call claude_code_models for the available names", wanted)
	}
	model, _ = args["model"].(string)
	if model = strings.TrimSpace(model); model == "" {
		return profile, defaultModel, nil
	}
	if len(models) > 0 && !slices.Contains(models, model) {
		return "", "", fmt.Errorf("unknown model %q; call claude_code_models for the available names", model)
	}
	return profile, model, nil
}

// claudeCodeMessageText renders a transcript message as plain text: text
// blocks as they are, tool calls and results as short markers.
func claudeCodeMessageText(message any) string {
	m, ok := message.(map[string]any)
	if !ok {
		if s, ok := message.(string); ok {
			return s
		}
		if message == nil {
			return ""
		}
		// Unknown shape: round-trip through JSON so a struct or typed map
		// still yields its content instead of an empty string.
		raw, err := json.Marshal(message)
		if err != nil {
			return fmt.Sprint(message)
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return string(raw)
		}
	}
	switch content := m["content"].(type) {
	case string:
		return content
	case []any:
		var parts []string
		for _, item := range content {
			block, _ := item.(map[string]any)
			switch block["type"] {
			case "text":
				if text, _ := block["text"].(string); text != "" {
					parts = append(parts, text)
				}
			case "tool_use":
				name, _ := block["name"].(string)
				parts = append(parts, "[tool: "+name+"]")
			case "tool_result":
				if text := claudeCodeToolResultText(block["content"]); text != "" {
					parts = append(parts, "[tool result]\n"+text)
				} else {
					parts = append(parts, "[tool result]")
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// claudeCodeToolResultText extracts the text of a tool_result block's
// content, which is either a string or a list of text blocks.
func claudeCodeToolResultText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			block, _ := item.(map[string]any)
			if text, _ := block["text"].(string); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

type claudeCodeTurnJSON struct {
	SessionID          string   `json:"session_id"`
	Text               string   `json:"text"`
	PlanPending        bool     `json:"plan_pending,omitempty"`
	Plan               string   `json:"plan,omitempty"`
	CostUSD            float64  `json:"cost_usd"`
	NumTurns           int      `json:"num_turns"`
	IsError            bool     `json:"is_error,omitempty"`
	Mode               string   `json:"mode,omitempty"`
	Effort             string   `json:"effort,omitempty"`
	Profile            string   `json:"profile,omitempty"`
	PermissionsSkipped bool     `json:"permissions_skipped,omitempty"`
	DeniedTools        []string `json:"denied_tools,omitempty"`
	Next               string   `json:"next,omitempty"`
}

// applyAsyncLimit lifts the per-turn limit for background turns, which hold
// up no one and may take hours.
func (t *claudeCodeTool) applyAsyncLimit(ctx context.Context, req *claudecode.Request) {
	if toolkit.IsAsync(ctx) {
		req.MaxTurnTime = max(asyncTurnTime, t.config.MaxTurnTime)
	}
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
		Mode:               string(res.Mode),
		Effort:             string(res.Effort),
		Profile:            res.Profile,
		PermissionsSkipped: res.PermissionsSkipped,
		DeniedTools:        res.Denied,
	}
	switch {
	case res.PlanPending:
		out.Next = "Review the plan. To approve it, call claude_code_continue with the same path and session_id, mode=execute and a prompt such as \"Proceed with the plan.\" To revise it, continue with your feedback; the session stays in plan mode."
	case len(res.Denied) > 0:
		out.Next = "Some tools were denied because they need approval and no human is present to give it. Retrying will not help: continue with a prompt that avoids them, or report that the operator must allow them."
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
		"enum":        []string{"plan", "execute"},
		"description": "plan: research and propose a plan without changing anything; the plan is returned for your review. execute: do the work. Defaults to execute for a new session and to the session's current mode on continue.",
	}
	claudeCodeEffortParam = map[string]any{
		"type":        "string",
		"enum":        []string{"low", "medium", "high", "xhigh", "max"},
		"description": "Thinking effort. Defaults to low (medium while planning), which suits most tasks; raise it for risky or ambiguous work. Once set, it applies to the rest of the session.",
	}
	claudeCodeSessionParam = map[string]any{"type": "string", "description": "Claude Code session id, as returned by claude_code_run, claude_code_fork or claude_code_sessions."}
)

// NewClaudeCodeTools returns the claude_code_* tools backed by service.
func NewClaudeCodeTools(service ClaudeCodeService, config ClaudeCodeConfig) []toolkit.Tool {
	mk := func(name, description string, audited bool, props map[string]any, required []string, run func(*claudeCodeTool, context.Context, map[string]any, string) *toolkit.ToolResult) toolkit.Tool {
		return &claudeCodeTool{name: name, description: description, audited: audited, properties: props, required: required, config: config, service: service, run: run,
			async: name == "claude_code_run" || name == "claude_code_continue"}
	}
	return []toolkit.Tool{
		mk("claude_code_run",
			"Hand a coding task to Claude Code, a coding agent that reads, edits and runs code in a directory. Starts a new session and runs its first turn. Use mode=plan to get a plan for review before anything is changed. Returns a session_id for follow-up turns with claude_code_continue. Turns often take minutes: set async=true unless this response needs the result.",
			true,
			map[string]any{
				"prompt":  map[string]any{"type": "string", "description": "The task. Claude Code sees none of your conversation, so state the goal and why it matters, who or what uses the result, known constraints, and how you will judge it done. Leave the choice of implementation to Claude Code."},
				"mode":    claudeCodeModeParam,
				"effort":  claudeCodeEffortParam,
				"profile": map[string]any{"type": "string", "description": "Configured profile (provider and settings) for this session. Omit to use the default unless the user asks for one; claude_code_models lists the available names."},
				"model":   map[string]any{"type": "string", "description": "Model for this session. Omit to use the profile's default; claude_code_models lists the available names."},
			}, []string{"prompt"},
			func(t *claudeCodeTool, ctx context.Context, args map[string]any, cwd string) *toolkit.ToolResult {
				req, err := t.turnArgs(ctx, args, cwd)
				if err == nil {
					req.SessionID = ""
					req.Profile, req.Model, err = t.profileAndModel(args)
				}
				if err != nil {
					return toolkit.ErrorResult(t.name + ": " + err.Error())
				}
				t.applyAsyncLimit(ctx, &req)
				return t.turnResult(t.service.Run(ctx, req))
			}),
		mk("claude_code_continue",
			"Send the next turn to an existing Claude Code session. The session keeps its mode and effort unless you pass new ones; its profile and model are fixed when the session is created. To approve a plan, continue with mode=execute; to revise it, continue with your feedback. Set async=true unless this response needs the result.",
			true,
			map[string]any{
				"session_id": claudeCodeSessionParam,
				"prompt":     map[string]any{"type": "string", "description": "Follow-up message. Claude Code remembers this session but still sees none of your conversation; include any new background it needs."},
				"mode":       claudeCodeModeParam,
				"effort":     claudeCodeEffortParam,
			}, []string{"session_id", "prompt"},
			func(t *claudeCodeTool, ctx context.Context, args map[string]any, cwd string) *toolkit.ToolResult {
				req, err := t.turnArgs(ctx, args, cwd)
				if err != nil {
					return toolkit.ErrorResult(t.name + ": " + err.Error())
				}
				if req.SessionID == "" {
					return toolkit.ErrorResult(t.name + ": session_id is required")
				}
				t.applyAsyncLimit(ctx, &req)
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
					out = append(out, message{UUID: m.UUID, Role: m.Type, Text: t.truncate(claudeCodeMessageText(m.Message))})
				}
				return jsonResult(t.name, map[string]any{"session": info, "messages": out})
			}),
		mk("claude_code_fork",
			"Copy a Claude Code session into a new one to explore an alternative without disturbing the original. The copy keeps the original's mode, effort, profile and model. Continue it with claude_code_continue.",
			false,
			map[string]any{
				"session_id":       claudeCodeSessionParam,
				"up_to_message_id": map[string]any{"type": "string", "description": "Copy only up to and including this message uuid (see claude_code_session_get). Omit to copy the whole session."},
				"title":            map[string]any{"type": "string", "description": "Title for the new session. Omit to leave it untitled."},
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
			"Interrupt a running Claude Code session and shut its process down. The session stays on disk and can be continued later. To stop a turn started with async=true, use tool_task instead.",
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
		func() toolkit.Tool {
			tool := mk("claude_code_models",
				"List the profiles and model names available to Claude Code sessions, and the defaults. Each profile has its own models.",
				false, map[string]any{}, nil,
				func(t *claudeCodeTool, _ context.Context, _ map[string]any, _ string) *toolkit.ToolResult {
					type profileJSON struct {
						Name         string   `json:"name"`
						Description  string   `json:"description,omitempty"`
						DefaultModel string   `json:"default_model"`
						Models       []string `json:"models"`
					}
					// The top-level names are those of a run without a profile.
					models, defaultModel, defaultProfile := t.config.Models, t.config.DefaultModel, ""
					var profiles []profileJSON
					for _, p := range t.profiles() {
						if p.IsDefault {
							models, defaultModel, defaultProfile = p.Models, p.DefaultModel, p.Name
						}
						profiles = append(profiles, profileJSON{p.Name, p.Description, p.DefaultModel, p.Models})
					}
					if models == nil {
						models = []string{}
					}
					out := map[string]any{"default": defaultModel, "models": models}
					if len(profiles) > 0 {
						out["default_profile"], out["profiles"] = defaultProfile, profiles
					}
					if len(models) == 0 {
						out["note"] = "No model list is configured. Omit model to use the default."
					}
					return jsonResult(t.name, out)
				}).(*claudeCodeTool)
			tool.noPath = true
			return tool
		}(),
	}
}
