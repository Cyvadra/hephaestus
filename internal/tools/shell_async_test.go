package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/toolkit"
)

func asyncShell(t *testing.T) (tool *ShellTool, foreground context.Context, background func(map[string]any) context.Context) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("PTY interactive shell tests require POSIX")
	}
	tool = NewShellTool(true, 30*time.Second)
	t.Cleanup(tool.Close)
	foreground = toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), t.TempDir()), 7)
	return tool, foreground, func(args map[string]any) context.Context {
		ctx, failure := toolkit.PrepareAsync(foreground, tool, args)
		if failure != nil {
			t.Fatal(failure.ForLLM)
		}
		return ctx
	}
}

// pausedAt starts command, which must stop at a prompt, and returns arguments
// answering it.
func pausedAt(t *testing.T, tool *ShellTool, ctx context.Context, command string) map[string]any {
	t.Helper()
	res := tool.Execute(ctx, map[string]any{"command": command})
	return map[string]any{"session_id": extractInteractiveSessionID(t, res.ForLLM), "input": "y\n"}
}

func TestAsyncShellIgnoresPromptLikeOutput(t *testing.T) {
	t.Parallel()
	tool, _, background := asyncShell(t)
	args := map[string]any{"command": "printf 'Running integration tests:'; sleep 2; echo ok"}
	res := tool.Execute(background(args), args)
	if res.IsError || res.AwaitingInput || !strings.Contains(res.ForLLM, "ok") {
		t.Fatalf("result = %+v", res)
	}
}

func TestAsyncShellReportsRealPrompt(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("stdin-read detection is Linux-only")
	}
	tool, _, background := asyncShell(t)
	args := map[string]any{"command": "printf 'Name: '; read x; echo hi $x"}
	res := tool.Execute(background(args), args)
	if res.IsError || !res.AwaitingInput {
		t.Fatalf("result = %+v", res)
	}
	args = map[string]any{"session_id": extractInteractiveSessionID(t, res.ForLLM), "input": "bob\n"}
	res = tool.Execute(background(args), args)
	if res.IsError || res.AwaitingInput || !strings.Contains(res.ForLLM, "hi bob") {
		t.Fatalf("continued = %+v", res)
	}
}

func TestStoppingAsyncContinuationEndsProcess(t *testing.T) {
	t.Parallel()
	tool, foreground, background := asyncShell(t)
	marker := filepath.Join(t.TempDir(), "done")
	args := pausedAt(t, tool, foreground, "printf 'Deploy? [y/N] '; read x; sleep 2; echo done > "+marker)
	ctx, cancel := context.WithCancel(background(args))
	time.AfterFunc(300*time.Millisecond, cancel)
	if res := tool.Execute(ctx, args); !res.IsError {
		t.Fatalf("result = %+v", res)
	}
	if _, err := tool.sessions.Get(args["session_id"].(string), 7); err == nil {
		t.Fatal("the session is still registered")
	}
	time.Sleep(2500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the process kept running after the call was stopped")
	}
}

func TestAsyncContinuationRunsUntilItsTimeout(t *testing.T) {
	t.Parallel()
	tool, foreground, background := asyncShell(t)
	args := pausedAt(t, tool, foreground, "printf 'Install? [y/N] '; read x; echo installing; sleep 30")
	args["timeout_seconds"], args["wait_seconds"] = float64(3), float64(1)
	start := time.Now()
	res := tool.Execute(background(args), args)
	if !res.IsError || !strings.Contains(res.ForLLM, "timed out") || time.Since(start) < 3*time.Second {
		t.Fatalf("after %s: %+v", time.Since(start), res)
	}
}

func TestReaperSparesSessionInUse(t *testing.T) {
	t.Parallel()
	tool, foreground, _ := asyncShell(t)
	args := pausedAt(t, tool, foreground, "printf 'Go? [y/N] '; read x")
	id := args["session_id"].(string)
	sess, err := tool.sessions.Get(id, 7)
	if err != nil {
		t.Fatal(err)
	}
	end := sess.beginTurn()
	tool.sessions.reapExpired(time.Now().Add(time.Hour))
	if _, err := tool.sessions.Get(id, 7); err != nil {
		t.Fatalf("reaped while a call waits on it: %v", err)
	}
	end()
	tool.sessions.reapExpired(time.Now().Add(time.Hour))
	if _, err := tool.sessions.Get(id, 7); err == nil {
		t.Fatal("idle session was not reaped")
	}
}

func TestExplicitPromptCue(t *testing.T) {
	for tail, want := range map[string]bool{
		"Proceed? [y/N] ":            true,
		"[sudo] password for bob: ":  true,
		"Running integration tests:": false,
		"password updated\n":         false,
		"[y/n]\nworking":             false,
	} {
		if got := hasExplicitPromptCue(tail); got != want {
			t.Errorf("%q = %v, want %v", tail, got, want)
		}
	}
}
