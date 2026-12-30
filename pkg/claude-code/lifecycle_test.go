package claudecode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/claude-agent-sdk-go/types"
)

func TestContinueDropsInheritedBypass(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	cwd := t.TempDir()
	res, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi", SkipPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	seedSession(t, m, cwd, res.SessionID)
	res, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "again"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Text, "bypassPermissions") || strings.Contains(res.Text, "dangerously") || res.PermissionsSkipped {
		t.Fatalf("bypass leaked into continuation: %+v", res)
	}
}

func TestBusySessionNotDropped(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	cwd := t.TempDir()
	res, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	seedSession(t, m, cwd, res.SessionID)
	s := m.sessions[res.SessionID]
	s.mu.Lock()
	s.busy = true
	s.mu.Unlock()
	_, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "x", Effort: types.EffortHigh})
	if !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("err = %v, want ErrSessionBusy", err)
	}
	if m.sessions[res.SessionID] != s {
		t.Fatal("busy session was replaced")
	}
	if _, err := m.reserve("r"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.reserve("r"); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("second reserve err = %v", err)
	}
}

func TestStartingSessionCountsTowardLimit(t *testing.T) {
	m := newTestManager(t)
	m.cfg.MaxSessions = 1
	ctx := context.Background()
	req := Request{Owner: 1, Cwd: t.TempDir(), Prompt: "hi"}
	set, err := m.resolve(req)
	if err != nil {
		t.Fatal(err)
	}
	a, err := m.open(ctx, req, "", set)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.open(ctx, req, "", set); !errors.Is(err, ErrTooManySessions) {
		t.Fatalf("err = %v, want ErrTooManySessions", err)
	}
	m.drop(a)
	b, err := m.open(ctx, req, "", set)
	if err != nil {
		t.Fatalf("slot not released after drop: %v", err)
	}
	m.Close()
	if len(m.starting) != 0 {
		t.Fatal("Close left starting sessions")
	}
	_ = b
}

func TestConfigDirFromEnvAlignsStore(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	m, err := NewManager(Config{CLIPath: exe, Env: map[string]string{fakeCLIEnv: "1", "CLAUDE_CONFIG_DIR": dir}, IdleTimeout: time.Hour, MaxTurnTime: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if m.store.ConfigDir() != filepath.Clean(dir) {
		t.Fatalf("store dir %q, want %q", m.store.ConfigDir(), dir)
	}
}

func TestEffortRestartKeepsModel(t *testing.T) {
	m := newTestManager(t)
	m.cfg.Model = "model-a"
	ctx := context.Background()
	cwd := t.TempDir()
	res, err := m.Run(ctx, Request{Owner: 1, Cwd: cwd, Prompt: "hi", Model: "model-b"})
	if err != nil {
		t.Fatal(err)
	}
	seedSession(t, m, cwd, res.SessionID)
	res, err = m.Continue(ctx, Request{Owner: 1, Cwd: cwd, SessionID: res.SessionID, Prompt: "go", Effort: types.EffortHigh})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "--model model-b") {
		t.Fatalf("model not preserved: %s", res.Text)
	}
}
