package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
	claudecode "github.com/Cyvadra/hephaestus/pkg/claude-code"

	"github.com/Cyvadra/claude-agent-sdk-go/types"
)

type fakeClaudeCode struct {
	runReq, continueReq claudecode.Request
	result              claudecode.TurnResult
	messages            []types.SessionMessage
}

func (f *fakeClaudeCode) Run(_ context.Context, r claudecode.Request) (*claudecode.TurnResult, error) {
	f.runReq = r
	return &f.result, nil
}

func (f *fakeClaudeCode) Continue(_ context.Context, r claudecode.Request) (*claudecode.TurnResult, error) {
	f.continueReq = r
	return &f.result, nil
}

func (f *fakeClaudeCode) Stop(context.Context, uint, string, string) error { return nil }
func (f *fakeClaudeCode) List(string, int) ([]claudecode.SessionInfo, error) {
	return nil, nil
}
func (f *fakeClaudeCode) GetInfo(string, string) (*claudecode.SessionInfo, error) {
	return &claudecode.SessionInfo{}, nil
}
func (f *fakeClaudeCode) Messages(string, string, int, int) ([]types.SessionMessage, error) {
	return f.messages, nil
}
func (f *fakeClaudeCode) Fork(uint, string, string, string, string) (string, error) {
	return "new", nil
}

func claudeCodeToolByName(t *testing.T, svc ClaudeCodeService, cfg ClaudeCodeConfig, name string) toolkit.Tool {
	t.Helper()
	for _, tool := range NewClaudeCodeTools(svc, cfg) {
		if tool.Name() == name {
			return tool
		}
	}
	t.Fatalf("no tool %q", name)
	return nil
}

func TestClaudeCodeToolsRequireAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	if err := writeTestFile(file); err != nil {
		t.Fatal(err)
	}
	cfg := ClaudeCodeConfig{Access: FileAccessConfig{SharedRoots: []string{dir}}}
	cases := map[string]string{
		"missing":      "",
		"relative":     "some/dir",
		"home":         "~",
		"not a dir":    file,
		"nonexistent":  filepath.Join(dir, "nope"),
		"outside root": t.TempDir(),
	}
	for _, tool := range NewClaudeCodeTools(&fakeClaudeCode{}, cfg) {
		if tool.Name() == "claude_code_models" {
			continue
		}
		props := tool.Parameters()["required"].([]string)
		if props[0] != "path" {
			t.Errorf("%s: path is not required: %v", tool.Name(), props)
		}
		for name, path := range cases {
			args := map[string]any{"prompt": "x", "session_id": "s"}
			if path != "" {
				args["path"] = path
			}
			if res := tool.Execute(context.Background(), args); !res.IsError {
				t.Errorf("%s with %s path %q: want error, got %s", tool.Name(), name, path, res.ForLLM)
			}
		}
	}
}

// What execute may do is decided by the operator and the calling context,
// never by the model.
func TestClaudeCodeSkipPermissionsFollowsOperator(t *testing.T) {
	dir := t.TempDir()
	access := FileAccessConfig{SharedRoots: []string{dir}}
	args := map[string]any{"path": dir, "prompt": "do it"}
	auto := toolkit.WithAutoApprove(context.Background())
	cases := []struct {
		name  string
		ctx   context.Context
		allow bool
		want  bool
	}{
		{name: "disabled", ctx: context.Background()},
		{name: "operator allows", ctx: context.Background(), allow: true, want: true},
		{name: "workflow auto-approve", ctx: auto, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeClaudeCode{result: claudecode.TurnResult{SessionID: "s1"}}
			run := claudeCodeToolByName(t, svc, ClaudeCodeConfig{Access: access, AllowSkipPermissions: tc.allow}, "claude_code_run")
			if res := run.Execute(tc.ctx, args); res.IsError {
				t.Fatal(res.ForLLM)
			}
			if svc.runReq.SkipPermissions != tc.want {
				t.Fatalf("SkipPermissions = %v, want %v", svc.runReq.SkipPermissions, tc.want)
			}
		})
	}
}

func TestClaudeCodeModeArgument(t *testing.T) {
	dir := t.TempDir()
	cfg := ClaudeCodeConfig{Access: FileAccessConfig{SharedRoots: []string{dir}}, AllowSkipPermissions: true}
	svc := &fakeClaudeCode{result: claudecode.TurnResult{SessionID: "s1", Mode: claudecode.ModePlan, Effort: types.EffortMedium}}
	cont := claudeCodeToolByName(t, svc, cfg, "claude_code_continue")
	args := map[string]any{"path": dir, "session_id": "s1", "prompt": "what about X?"}

	// An omitted mode is left for the session to decide.
	res := cont.Execute(context.Background(), args)
	if res.IsError {
		t.Fatal(res.ForLLM)
	}
	if svc.continueReq.Mode != "" || svc.continueReq.SessionID != "s1" {
		t.Fatalf("request = %+v, want empty mode", svc.continueReq)
	}
	if !strings.Contains(res.ForLLM, `"mode":"plan"`) || !strings.Contains(res.ForLLM, `"effort":"medium"`) {
		t.Fatalf("result does not report mode and effort: %s", res.ForLLM)
	}

	args["mode"] = "execute"
	if res := cont.Execute(context.Background(), args); res.IsError || svc.continueReq.Mode != claudecode.ModeExecute {
		t.Fatalf("execute: %s, request = %+v", res.ForLLM, svc.continueReq)
	}
	for _, old := range []string{"acceptEdits", "bypassPermissions", "default"} {
		args["mode"] = old
		if res := cont.Execute(context.Background(), args); !res.IsError {
			t.Errorf("mode %q accepted", old)
		}
	}

	// run always starts a new session.
	run := claudeCodeToolByName(t, svc, cfg, "claude_code_run")
	if res := run.Execute(context.Background(), map[string]any{"path": dir, "prompt": "x"}); res.IsError {
		t.Fatal(res.ForLLM)
	}
	if svc.runReq.SessionID != "" {
		t.Fatalf("run forwarded session id %q", svc.runReq.SessionID)
	}
}

func TestClaudeCodeModels(t *testing.T) {
	dir := t.TempDir()
	access := FileAccessConfig{SharedRoots: []string{dir}}
	svc := &fakeClaudeCode{result: claudecode.TurnResult{SessionID: "s1"}}
	cfg := ClaudeCodeConfig{Access: access, Models: []string{"model-a", "model-b"}, DefaultModel: "model-a"}

	models := claudeCodeToolByName(t, svc, cfg, "claude_code_models")
	params := models.Parameters()
	if props, _ := params["properties"].(map[string]any); len(props) != 0 {
		t.Fatalf("models takes parameters: %v", props)
	}
	if required, _ := params["required"].([]string); len(required) != 0 {
		t.Fatalf("models requires %v", required)
	}
	res := models.Execute(context.Background(), map[string]any{})
	if res.IsError || !strings.Contains(res.ForLLM, `"default":"model-a"`) || !strings.Contains(res.ForLLM, `"models":["model-a","model-b"]`) {
		t.Fatalf("models result = %s", res.ForLLM)
	}

	run := claudeCodeToolByName(t, svc, cfg, "claude_code_run")
	args := map[string]any{"path": dir, "prompt": "x", "model": "model-b"}
	if res := run.Execute(context.Background(), args); res.IsError || svc.runReq.Model != "model-b" {
		t.Fatalf("listed model: %s, request = %+v", res.ForLLM, svc.runReq)
	}
	args["model"] = "model-z"
	if res := run.Execute(context.Background(), args); !res.IsError || !strings.Contains(res.ForLLM, "claude_code_models") {
		t.Fatalf("unlisted model: %s", res.ForLLM)
	}

	// Without a configured list any name passes through.
	open := claudeCodeToolByName(t, svc, ClaudeCodeConfig{Access: access}, "claude_code_run")
	if res := open.Execute(context.Background(), args); res.IsError || svc.runReq.Model != "model-z" {
		t.Fatalf("unrestricted model: %s", res.ForLLM)
	}
	empty := claudeCodeToolByName(t, svc, ClaudeCodeConfig{Access: access}, "claude_code_models").Execute(context.Background(), nil)
	if empty.IsError || !strings.Contains(empty.ForLLM, `"models":[]`) {
		t.Fatalf("empty models result = %s", empty.ForLLM)
	}
}

func TestClaudeCodeSessionGetReturnsText(t *testing.T) {
	dir := t.TempDir()
	svc := &fakeClaudeCode{messages: []types.SessionMessage{
		{Type: "user", UUID: "u1", Message: map[string]any{"role": "user", "content": "fix the bug"}},
		{Type: "assistant", UUID: "a1", Message: map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "Looking."},
			map[string]any{"type": "tool_use", "name": "Read", "input": map[string]any{"file_path": "/x"}},
		}}},
		{Type: "user", UUID: "u2", Message: map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "content": "data"},
		}}},
	}}
	get := claudeCodeToolByName(t, svc, ClaudeCodeConfig{Access: FileAccessConfig{SharedRoots: []string{dir}}}, "claude_code_session_get")
	res := get.Execute(context.Background(), map[string]any{"path": dir, "session_id": "s1"})
	if res.IsError {
		t.Fatal(res.ForLLM)
	}
	var out struct {
		Messages []struct{ Text string } `json:"messages"`
	}
	if err := json.Unmarshal([]byte(res.ForLLM), &out); err != nil {
		t.Fatal(err)
	}
	want := []string{"fix the bug", "Looking.\n[tool: Read]", "[tool result]\ndata"}
	if len(out.Messages) != len(want) {
		t.Fatalf("messages = %+v", out.Messages)
	}
	for i, w := range want {
		if out.Messages[i].Text != w {
			t.Errorf("message %d = %q, want %q", i, out.Messages[i].Text, w)
		}
	}
}

func TestClaudeCodeRunReturnsPlan(t *testing.T) {
	dir := t.TempDir()
	svc := &fakeClaudeCode{result: claudecode.TurnResult{SessionID: "s1", Plan: "1. edit", PlanPending: true}}
	run := claudeCodeToolByName(t, svc, ClaudeCodeConfig{Access: FileAccessConfig{SharedRoots: []string{dir}}}, "claude_code_run")
	res := run.Execute(toolkit.WithSessionID(context.Background(), 7), map[string]any{"path": dir, "prompt": "plan it", "mode": "plan"})
	if res.IsError {
		t.Fatal(res.ForLLM)
	}
	var out claudeCodeTurnJSON
	if err := json.Unmarshal([]byte(res.ForLLM), &out); err != nil {
		t.Fatal(err)
	}
	if !out.PlanPending || out.Plan != "1. edit" || out.SessionID != "s1" || !strings.Contains(out.Next, "mode=execute") {
		t.Fatalf("result = %+v", out)
	}
	if svc.runReq.Owner != 7 || svc.runReq.Mode != claudecode.ModePlan {
		t.Fatalf("request = %+v", svc.runReq)
	}
}

func TestClaudeCodeEffortSchema(t *testing.T) {
	want := []string{"low", "medium", "high", "xhigh", "max"}
	for _, name := range []string{"claude_code_run", "claude_code_continue"} {
		tool := claudeCodeToolByName(t, &fakeClaudeCode{}, ClaudeCodeConfig{}, name)
		props, _ := tool.Parameters()["properties"].(map[string]any)
		param, ok := props["effort"].(map[string]any)
		if !ok {
			t.Fatalf("%s: missing effort param", name)
		}
		if param["type"] != "string" {
			t.Errorf("%s: effort type = %v, want string", name, param["type"])
		}
		got, _ := param["enum"].([]string)
		if len(got) != len(want) {
			t.Fatalf("%s: effort enum = %v, want %v", name, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: effort enum = %v, want %v", name, got, want)
			}
		}
	}
}

func TestClaudeCodeEffortForwarding(t *testing.T) {
	dir := t.TempDir()
	access := FileAccessConfig{SharedRoots: []string{dir}}
	cases := []struct {
		name    string
		tool    string
		mode    string
		effort  string
		want    types.EffortLevel
		wantErr bool
	}{
		{name: "run omitted", tool: "claude_code_run"},
		{name: "run low", tool: "claude_code_run", effort: "low", want: types.EffortLow},
		{name: "run medium", tool: "claude_code_run", effort: "medium", want: types.EffortMedium},
		{name: "run high", tool: "claude_code_run", effort: "high", want: types.EffortHigh},
		{name: "run xhigh", tool: "claude_code_run", effort: "xhigh", want: types.EffortXHigh},
		{name: "run max", tool: "claude_code_run", effort: "max", want: types.EffortMax},
		{name: "run plan omitted stays unset", tool: "claude_code_run", mode: "plan"},
		{name: "run plan explicit wins", tool: "claude_code_run", mode: "plan", effort: "high", want: types.EffortHigh},
		{name: "continue medium", tool: "claude_code_continue", effort: "medium", want: types.EffortMedium},
		{name: "run invalid", tool: "claude_code_run", effort: "extreme", wantErr: true},
		{name: "run invalid case", tool: "claude_code_run", effort: "High", wantErr: true},
		{name: "continue invalid", tool: "claude_code_continue", effort: "ultra", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeClaudeCode{result: claudecode.TurnResult{SessionID: "s1"}}
			tool := claudeCodeToolByName(t, svc, ClaudeCodeConfig{Access: access}, tc.tool)
			args := map[string]any{"path": dir, "prompt": "x"}
			if tc.tool == "claude_code_continue" {
				args["session_id"] = "s1"
			}
			if tc.mode != "" {
				args["mode"] = tc.mode
			}
			if tc.effort != "" {
				args["effort"] = tc.effort
			}
			res := tool.Execute(context.Background(), args)
			if tc.wantErr {
				if !res.IsError || !strings.Contains(res.ForLLM, "effort must be one of") {
					t.Fatalf("result = %+v, want effort error", res)
				}
				return
			}
			if res.IsError {
				t.Fatal(res.ForLLM)
			}
			got := svc.runReq.Effort
			if tc.tool == "claude_code_continue" {
				got = svc.continueReq.Effort
			}
			if got != tc.want {
				t.Fatalf("effort = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClaudeCodeToolsAreAudited(t *testing.T) {
	for _, tool := range NewClaudeCodeTools(&fakeClaudeCode{}, ClaudeCodeConfig{}) {
		_, delegating := tool.(toolkit.Delegating)
		if !delegating {
			t.Errorf("%s is not Delegating", tool.Name())
		}
		audited := tool.(toolkit.Audited).Audited()
		wantAudited := tool.Name() == "claude_code_run" || tool.Name() == "claude_code_continue"
		if audited != wantAudited {
			t.Errorf("%s audited = %v, want %v", tool.Name(), audited, wantAudited)
		}
	}
}

func writeTestFile(path string) error {
	return os.WriteFile(path, []byte("x"), 0o600)
}

func TestClaudeCodeToolsUnavailableUntilEnabled(t *testing.T) {
	for _, tool := range NewClaudeCodeTools(nil, ClaudeCodeConfig{}) {
		if tool.(interface{ Available() bool }).Available() {
			t.Errorf("%s available while disabled", tool.Name())
		}
		if res := tool.Execute(context.Background(), map[string]any{}); !res.IsError {
			t.Errorf("%s executed without a service", tool.Name())
		}
	}
	for _, tool := range NewClaudeCodeTools(&fakeClaudeCode{}, ClaudeCodeConfig{Enabled: true}) {
		if !tool.(interface{ Available() bool }).Available() {
			t.Errorf("%s unavailable while enabled", tool.Name())
		}
	}
}

func TestClaudeCodeAsyncTurnLimit(t *testing.T) {
	async, failure := toolkit.PrepareAsync(context.Background(), NewShellTool(true, 0), map[string]any{"command": "true"})
	if failure != nil {
		t.Fatalf("prepare async: %+v", failure)
	}
	for _, tc := range []struct{ configured, want time.Duration }{
		{10 * time.Minute, asyncTurnTime},
		{24 * time.Hour, 24 * time.Hour},
	} {
		tool := &claudeCodeTool{config: ClaudeCodeConfig{MaxTurnTime: tc.configured}}
		var foreground, background claudecode.Request
		tool.applyAsyncLimit(context.Background(), &foreground)
		tool.applyAsyncLimit(async, &background)
		if foreground.MaxTurnTime != 0 || background.MaxTurnTime != tc.want {
			t.Errorf("configured %s: foreground %s, background %s, want 0 and %s", tc.configured, foreground.MaxTurnTime, background.MaxTurnTime, tc.want)
		}
	}
}

func TestClaudeCodeProfileSelection(t *testing.T) {
	dir := t.TempDir()
	svc := &fakeClaudeCode{}
	profiles := []registry.ClaudeCodeProfile{
		{Name: "home", DefaultModel: "h1", Models: []string{"h1", "h2"}},
		{Name: "work", DefaultModel: "w1", Models: []string{"w1"}, IsDefault: true},
	}
	cfg := ClaudeCodeConfig{
		Access:   FileAccessConfig{SharedRoots: []string{dir}},
		Models:   []string{"env"},
		Profiles: func() []registry.ClaudeCodeProfile { return profiles },
	}
	run := claudeCodeToolByName(t, svc, cfg, "claude_code_run")
	for _, test := range []struct{ profile, model, wantProfile, wantModel, wantErr string }{
		{"", "", "work", "w1", ""},
		{"home", "", "home", "h1", ""},
		{"home", "h2", "home", "h2", ""},
		{"home", "w1", "", "", "unknown model"},
		{"", "env", "", "", "unknown model"},
		{"nope", "", "", "", "unknown profile"},
	} {
		svc.runReq = claudecode.Request{}
		res := run.Execute(context.Background(), map[string]any{"path": dir, "prompt": "x", "profile": test.profile, "model": test.model})
		if res.IsError != (test.wantErr != "") || !strings.Contains(res.ForLLM, test.wantErr) || svc.runReq.Profile != test.wantProfile || svc.runReq.Model != test.wantModel {
			t.Errorf("%+v: %s, request %+v", test, res.ForLLM, svc.runReq)
		}
	}
	list := claudeCodeToolByName(t, svc, cfg, "claude_code_models").Execute(context.Background(), nil)
	if !strings.Contains(list.ForLLM, `"default_profile":"work"`) || !strings.Contains(list.ForLLM, `"name":"home"`) {
		t.Fatalf("models = %s", list.ForLLM)
	}
	// Edits apply without rebuilding the tools.
	profiles = nil
	if res := run.Execute(context.Background(), map[string]any{"path": dir, "prompt": "x"}); res.IsError || svc.runReq.Profile != "" {
		t.Fatalf("without profiles: %s, request %+v", res.ForLLM, svc.runReq)
	}
}
