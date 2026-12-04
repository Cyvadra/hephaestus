package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/toolkit"
	claudecode "github.com/Cyvadra/hephaestus/pkg/claude-code"

	"github.com/Cyvadra/claude-agent-sdk-go/types"
)

type fakeClaudeCode struct {
	runReq, continueReq claudecode.Request
	result              claudecode.TurnResult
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
	return nil, nil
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

func TestClaudeCodeRunSkipPermissionsGate(t *testing.T) {
	dir := t.TempDir()
	access := FileAccessConfig{SharedRoots: []string{dir}}
	args := func(extra map[string]any) map[string]any {
		m := map[string]any{"path": dir, "prompt": "do it"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	svc := &fakeClaudeCode{result: claudecode.TurnResult{SessionID: "s1", PermissionsSkipped: true}}
	run := claudeCodeToolByName(t, svc, ClaudeCodeConfig{Access: access}, "claude_code_run")
	if res := run.Execute(context.Background(), args(map[string]any{"dangerously_skip_permissions": true})); !res.IsError {
		t.Fatal("skip permissions must be rejected when disabled")
	}
	if res := run.Execute(context.Background(), args(map[string]any{"mode": "bypassPermissions"})); !res.IsError {
		t.Fatal("bypassPermissions must be rejected when disabled")
	}

	// Unattended workflow runs may skip permissions.
	auto := toolkit.WithAutoApprove(context.Background())
	if res := run.Execute(auto, args(map[string]any{"dangerously_skip_permissions": true})); res.IsError {
		t.Fatalf("auto-approve run rejected: %s", res.ForLLM)
	}
	if !svc.runReq.SkipPermissions {
		t.Fatal("SkipPermissions not forwarded")
	}

	enabled := claudeCodeToolByName(t, svc, ClaudeCodeConfig{Access: access, AllowSkipPermissions: true}, "claude_code_run")
	res := enabled.Execute(context.Background(), args(map[string]any{"dangerously_skip_permissions": true}))
	if res.IsError || !strings.Contains(res.ForLLM, `"permissions_skipped":true`) {
		t.Fatalf("enabled run = %+v", res)
	}
	if svc.runReq.Mode != types.PermissionModeBypassPermissions {
		t.Fatalf("mode = %q, want bypassPermissions", svc.runReq.Mode)
	}
	if res := enabled.Execute(context.Background(), args(map[string]any{"dangerously_skip_permissions": true, "mode": "plan"})); !res.IsError {
		t.Fatal("plan + skip permissions must be rejected")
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
	if !out.PlanPending || out.Plan != "1. edit" || out.SessionID != "s1" || !strings.Contains(out.Next, "acceptEdits") {
		t.Fatalf("result = %+v", out)
	}
	if svc.runReq.Owner != 7 || svc.runReq.Mode != types.PermissionModePlan {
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
