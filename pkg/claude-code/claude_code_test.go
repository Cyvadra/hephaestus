package claudecode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	claude "github.com/Cyvadra/claude-agent-sdk-go"
	"github.com/Cyvadra/claude-agent-sdk-go/types"
)

const fakeCLIEnv = "CLAUDECODE_PKG_FAKE_CLI"

// TestMain lets the test binary stand in for the Claude Code CLI.
func TestMain(m *testing.M) {
	if os.Getenv(fakeCLIEnv) != "" {
		runFakeCLI()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runFakeCLI() {
	out := bufio.NewWriter(os.Stdout)
	emit := func(v any) {
		data, _ := json.Marshal(v)
		_, _ = out.Write(append(data, '\n'))
		_ = out.Flush()
	}
	result := func(text string) {
		emit(map[string]any{
			"type": "result", "subtype": "success", "session_id": "sess-1",
			"num_turns": 1, "result": text + " pid: " + strconv.Itoa(os.Getpid()), "total_cost_usd": 0.5,
		})
	}
	args := strings.Join(os.Args[1:], " ")

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 10<<20)
	for in.Scan() {
		var msg map[string]any
		if json.Unmarshal(in.Bytes(), &msg) != nil {
			continue
		}
		switch msg["type"] {
		case "control_request":
			req, _ := msg["request"].(map[string]any)
			resp := map[string]any{}
			if req["subtype"] == "set_permission_mode" {
				resp = map[string]any{"mode": req["mode"]}
			}
			emit(map[string]any{"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": msg["request_id"], "response": resp,
			}})
		case "user":
			if strings.Contains(in.Text(), "hang forever") {
				emit(map[string]any{"type": "system", "subtype": "init", "session_id": "sess-1"})
				continue
			}
			if strings.Contains(in.Text(), "make a plan") {
				emit(map[string]any{"type": "control_request", "request_id": "perm-1", "request": map[string]any{
					"subtype": "can_use_tool", "tool_name": "ExitPlanMode", "input": map[string]any{"plan": "1. do it"},
				}})
				continue
			}
			result("args: " + args)
		case "control_response":
			// The permission answer for the plan request ends the turn.
			result("plan submitted")
		}
	}
}

// resultPID extracts the fake CLI process id appended to every result.
func resultPID(t *testing.T, text string) int {
	t.Helper()
	const marker = " pid: "
	i := strings.LastIndex(text, marker)
	if i < 0 {
		t.Fatalf("no pid in result %q", text)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(text[i+len(marker):]))
	if err != nil {
		t.Fatalf("parse pid from %q: %v", text, err)
	}
	return pid
}

// seedSession writes a minimal transcript so GetInfo can find a session that
// the fake CLI never persists on disk.
func seedSession(t *testing.T, m *Manager, cwd, sessionID string) {
	t.Helper()
	dir := filepath.Join(m.cfg.ConfigDir, "projects", claude.ProjectKeyForDirectory(cwd))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, sessionID+".jsonl"), []byte("{\"type\":\"summary\",\"summary\":\"test\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(Config{CLIPath: exe, Env: map[string]string{fakeCLIEnv: "1"}, ConfigDir: t.TempDir(), IdleTimeout: time.Hour, MaxTurnTime: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func TestRunThenContinueReusesLiveSession(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	cwd := t.TempDir()

	res, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hello", Mode: ModeExecute})
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "sess-1" || res.CostUSD != 0.5 || !strings.Contains(res.Text, "--permission-mode acceptEdits") || !strings.Contains(res.Text, "--effort low") {
		t.Fatalf("run result = %+v", res)
	}
	if strings.Contains(res.Text, "dangerously") {
		t.Fatalf("unexpected skip flag: %s", res.Text)
	}
	pid := resultPID(t, res.Text)

	// Changing the mode in-band is not a CLI flag change, so the process is
	// reused; passing the current effort keeps it that way.
	res, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: "sess-1", Prompt: "again", Mode: ModePlan, Effort: types.EffortLow})
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "sess-1" {
		t.Fatalf("continue session = %q", res.SessionID)
	}
	if got := resultPID(t, res.Text); got != pid {
		t.Fatalf("pid changed %d -> %d, want process reused", pid, got)
	}
	if got := len(m.sessions); got != 1 {
		t.Fatalf("live sessions = %d, want 1 (process reused)", got)
	}
}

func TestSettingsFlag(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(t.TempDir(), "opencode-go.json")
	m, err := NewManager(Config{CLIPath: exe, Env: map[string]string{fakeCLIEnv: "1"}, ConfigDir: t.TempDir(), Settings: settings, IdleTimeout: time.Hour, MaxTurnTime: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	res, err := m.Run(context.Background(), Request{Owner: 1, Cwd: t.TempDir(), Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "--settings "+settings) {
		t.Fatalf("settings flag missing from CLI args: %s", res.Text)
	}
}

func TestEffortDefaults(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		req  Request
		want string
	}{
		{name: "default", req: Request{Prompt: "hi"}, want: "--effort low"},
		{name: "plan", req: Request{Prompt: "hi", Mode: ModePlan}, want: "--effort medium"},
		{name: "plan explicit", req: Request{Prompt: "hi", Mode: ModePlan, Effort: types.EffortHigh}, want: "--effort high"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestManager(t)
			tc.req.Owner = 1
			tc.req.Cwd = t.TempDir()
			res, err := m.Run(ctx, tc.req)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("text = %q, want %q", res.Text, tc.want)
			}
		})
	}
}

func TestContinueRestartsOnEffortChange(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	cwd := t.TempDir()

	res, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi", Mode: ModeExecute})
	if err != nil {
		t.Fatal(err)
	}
	pid := resultPID(t, res.Text)

	seedSession(t, m, cwd, res.SessionID)
	res, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "go", Effort: types.EffortHigh})
	if err != nil {
		t.Fatal(err)
	}
	got := resultPID(t, res.Text)
	if got == pid {
		t.Fatal("process reused, want restart on effort change")
	}
	pid = got
	if !strings.Contains(res.Text, "--effort high") || !strings.Contains(res.Text, "--permission-mode acceptEdits") {
		t.Fatalf("restart text = %q, want new effort and preserved mode", res.Text)
	}

	res, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "again", Effort: types.EffortHigh})
	if err != nil {
		t.Fatal(err)
	}
	if got := resultPID(t, res.Text); got != pid {
		t.Fatalf("pid changed %d -> %d, want no restart for unchanged effort", pid, got)
	}

	// An explicit effort belongs to the session: omitting it keeps it.
	res, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "more"})
	if err != nil {
		t.Fatal(err)
	}
	if got := resultPID(t, res.Text); got != pid || res.Effort != types.EffortHigh {
		t.Fatalf("pid %d -> %d, effort %q; want high effort kept without a restart", pid, got, res.Effort)
	}
}

func TestContinueOmittedEffortUsesEffectiveMode(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	cwd := t.TempDir()

	res, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi", Mode: ModePlan})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "--effort medium") {
		t.Fatalf("plan run text = %q, want medium", res.Text)
	}
	pid := resultPID(t, res.Text)

	res, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "again"})
	if err != nil {
		t.Fatal(err)
	}
	if got := resultPID(t, res.Text); got != pid {
		t.Fatalf("pid changed %d -> %d, want reuse for plan/medium", pid, got)
	}
	if res.Mode != ModePlan || res.Effort != types.EffortMedium {
		t.Fatalf("mode %q effort %q, want the session to stay in plan/medium", res.Mode, res.Effort)
	}

	// Leaving plan mode takes an explicit mode; effort then follows it.
	seedSession(t, m, cwd, res.SessionID)
	res, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "go", Mode: ModeExecute})
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != ModeExecute || !strings.Contains(res.Text, "--permission-mode acceptEdits") || !strings.Contains(res.Text, "--effort low") {
		t.Fatalf("execute result = %+v", res)
	}
}

func TestContinueRestartsOnSkipChange(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	cwd := t.TempDir()

	res, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi", Mode: ModeExecute})
	if err != nil {
		t.Fatal(err)
	}
	pid := resultPID(t, res.Text)

	seedSession(t, m, cwd, res.SessionID)
	res, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "go", SkipPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := resultPID(t, res.Text); got == pid {
		t.Fatal("process reused, want restart on skip-permissions change")
	}
	if !strings.Contains(res.Text, "--permission-mode bypassPermissions") || !strings.Contains(res.Text, "--dangerously-skip-permissions") {
		t.Fatalf("restart text = %q, want bypass mode and skip flag", res.Text)
	}
}

func TestPlanModeCapturesExitPlanMode(t *testing.T) {
	m := newTestManager(t)
	// Plan mode never skips permissions, even when the call allows it: the
	// plan is captured through the permission callback.
	res, err := m.Run(context.Background(), Request{Owner: 1, Cwd: t.TempDir(), Prompt: "make a plan", Mode: ModePlan, SkipPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.PlanPending || res.Plan != "1. do it" || res.PermissionsSkipped {
		t.Fatalf("result = %+v", res)
	}
}

func TestSkipPermissionsFlags(t *testing.T) {
	m := newTestManager(t)
	res, err := m.Run(context.Background(), Request{Owner: 1, Cwd: t.TempDir(), Prompt: "go", SkipPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.PermissionsSkipped || !strings.Contains(res.Text, "--dangerously-skip-permissions") {
		t.Fatalf("result = %+v", res)
	}
}

func TestForeignOwnerCannotContinueOrStop(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	cwd := t.TempDir()
	if _, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Continue(ctx, Request{Owner: 2, Cwd: cwd, SessionID: "sess-1", Prompt: "steal"}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("continue err = %v, want ErrSessionNotFound", err)
	}
	if err := m.Stop(ctx, 2, cwd, "sess-1"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("stop err = %v, want ErrSessionNotFound", err)
	}
	if _, err := m.Continue(ctx, Request{Owner: 1, Cwd: t.TempDir(), SessionID: "sess-1", Prompt: "x"}); err == nil {
		t.Fatal("continue with another directory must fail")
	}
}

func TestStopClosesLiveSession(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	cwd := t.TempDir()
	if _, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(ctx, 1, cwd, "sess-1"); err != nil {
		t.Fatal(err)
	}
	if len(m.sessions) != 0 {
		t.Fatal("session still live after Stop")
	}
}

func TestMaxSessions(t *testing.T) {
	exe, _ := os.Executable()
	m, err := NewManager(Config{CLIPath: exe, Env: map[string]string{fakeCLIEnv: "1"}, ConfigDir: t.TempDir(), MaxSessions: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if _, err := m.Run(context.Background(), Request{Cwd: t.TempDir(), Prompt: "one"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Run(context.Background(), Request{Cwd: t.TempDir(), Prompt: "two"}); !errors.Is(err, ErrTooManySessions) {
		t.Fatalf("err = %v, want ErrTooManySessions", err)
	}
}

func TestSettingsSurviveStop(t *testing.T) {
	m := newTestManager(t)
	m.cfg.Model = "model-a"
	ctx := context.Background()
	cwd := t.TempDir()

	res, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi", Mode: ModePlan, Effort: types.EffortHigh, Model: "model-b"})
	if err != nil {
		t.Fatal(err)
	}
	seedSession(t, m, cwd, res.SessionID)
	if err := m.Stop(ctx, 1, cwd, res.SessionID); err != nil {
		t.Fatal(err)
	}

	res, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "again", SkipPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--permission-mode plan", "--effort high", "--model model-b"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("resumed args = %q, want %q", res.Text, want)
		}
	}
	if res.PermissionsSkipped || res.Mode != ModePlan || res.Effort != types.EffortHigh {
		t.Fatalf("resumed result = %+v", res)
	}
}

func TestForkCopiesSettings(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	cwd := t.TempDir()

	res, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi", Mode: ModePlan, Effort: types.EffortHigh})
	if err != nil {
		t.Fatal(err)
	}
	seedSession(t, m, cwd, res.SessionID)
	forked, err := m.Fork(1, cwd, res.SessionID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := m.settings[forked], m.settings[res.SessionID]; got != want || got.mode != ModePlan || got.effort != types.EffortHigh {
		t.Fatalf("fork settings = %+v, want %+v", got, want)
	}
}

func TestRunReportsSessionBeforeTurnEnds(t *testing.T) {
	m := newTestManager(t)
	cwd := t.TempDir()
	seedSession(t, m, cwd, "sess-1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ids := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		_, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hang forever", Mode: ModePlan, OnSession: func(id string) { ids <- id }})
		done <- err
	}()
	select {
	case id := <-ids:
		if id != "sess-1" {
			t.Fatalf("session id = %q", id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("session id was not reported during the turn")
	}
	// The id is public now, but a second process must not resume it yet.
	if _, err := m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: "sess-1", Prompt: "hi"}); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("continue during run: %v, want ErrSessionBusy", err)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("aborted run succeeded")
	}
	// The aborted session keeps its mode and owner.
	if _, err := m.Continue(context.Background(), Request{Owner: 2, Cwd: cwd, SessionID: "sess-1", Prompt: "hi"}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("continue by another owner: %v, want ErrSessionNotFound", err)
	}
	res, err := m.Continue(context.Background(), Request{Owner: 1, Cwd: cwd, SessionID: "sess-1", Prompt: "hi"})
	if err != nil || res.Mode != ModePlan {
		t.Fatalf("continue after abort = %+v, %v", res, err)
	}
}
