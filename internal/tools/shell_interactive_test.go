package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/toolkit"
)

var interactiveSessionIDPattern = regexp.MustCompile(`\[Interactive session (sh_[0-9a-f]+) is running and waiting for input\]`)

func extractInteractiveSessionID(t *testing.T, output string) string {
	t.Helper()
	matches := interactiveSessionIDPattern.FindStringSubmatch(output)
	if len(matches) != 2 {
		t.Fatalf("expected interactive session header in output, got:\n%s", output)
	}
	return matches[1]
}

func TestShellToolInteractivePromptAutoDetectAndContinue(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY interactive shell tests require POSIX")
	}
	tool := NewShellTool(true, 10*time.Second)
	defer tool.Close()

	ctx := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), t.TempDir()), 42)
	res := tool.Execute(ctx, map[string]any{
		"command": `printf 'Name: '; read name; printf 'Hello, %s!\n' "$name"`,
	})
	if res.IsError {
		t.Fatalf("initial interactive command failed: %s", res.ForLLM)
	}
	sessionID := extractInteractiveSessionID(t, res.ForLLM)
	if !strings.Contains(res.ForLLM, "Name:") {
		t.Fatalf("expected prompt in initial output, got:\n%s", res.ForLLM)
	}

	res2 := tool.Execute(ctx, map[string]any{
		"session_id": sessionID,
		"input":      "alice\n",
	})
	if res2.IsError {
		t.Fatalf("continue session failed: %s", res2.ForLLM)
	}
	if !strings.Contains(res2.ForLLM, "Hello, alice!") {
		t.Fatalf("expected greeting after input, got:\n%s", res2.ForLLM)
	}
	if strings.Contains(res2.ForLLM, "[Interactive session") {
		t.Fatalf("expected session to have exited, got:\n%s", res2.ForLLM)
	}
}

func TestShellToolInteractiveNoEchoPrompt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY interactive shell tests require POSIX")
	}
	tool := NewShellTool(true, 10*time.Second)
	defer tool.Close()

	ctx := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), t.TempDir()), 43)
	res := tool.Execute(ctx, map[string]any{
		"command": `stty -echo; printf 'Secret'; read s; stty echo; printf '\nlen=%d\n' "${#s}"`,
	})
	if res.IsError {
		t.Fatalf("initial no-echo command failed: %s", res.ForLLM)
	}
	sessionID := extractInteractiveSessionID(t, res.ForLLM)

	res2 := tool.Execute(ctx, map[string]any{
		"session_id": sessionID,
		"input":      "hunter2\n",
	})
	if res2.IsError {
		t.Fatalf("continue no-echo session failed: %s", res2.ForLLM)
	}
	if !strings.Contains(res2.ForLLM, "len=7") {
		t.Fatalf("expected secret length in output, got:\n%s", res2.ForLLM)
	}
}

func TestShellToolSlowNonInteractiveDoesNotFalsePositive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY interactive shell tests require POSIX")
	}
	tool := NewShellTool(true, 10*time.Second)
	defer tool.Close()

	ctx := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), t.TempDir()), 44)
	res := tool.Execute(ctx, map[string]any{
		"command": `printf 'step 1\n'; sleep 1; printf 'step 2\n'`,
	})
	if res.IsError {
		t.Fatalf("slow command failed: %s", res.ForLLM)
	}
	if strings.Contains(res.ForLLM, "[Interactive session") {
		t.Fatalf("expected one-shot completion without interactive pause, got:\n%s", res.ForLLM)
	}
	if !strings.Contains(res.ForLLM, "step 1") || !strings.Contains(res.ForLLM, "step 2") {
		t.Fatalf("expected full output, got:\n%s", res.ForLLM)
	}
}

func TestShellToolInteractiveSignalsAndClose(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY interactive shell tests require POSIX")
	}
	tool := NewShellTool(true, 10*time.Second)
	defer tool.Close()

	ctx := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), t.TempDir()), 45)

	// Test EOF on cat
	res := tool.Execute(ctx, map[string]any{
		"command": `printf 'ready> '; cat`,
	})
	if res.IsError {
		t.Fatalf("cat start failed: %s", res.ForLLM)
	}
	sessID := extractInteractiveSessionID(t, res.ForLLM)

	resEOF := tool.Execute(ctx, map[string]any{
		"session_id": sessID,
		"signal":     "EOF",
	})
	if resEOF.IsError {
		t.Fatalf("EOF signal failed: %s", resEOF.ForLLM)
	}
	if strings.Contains(resEOF.ForLLM, "[Interactive session") {
		t.Fatalf("expected cat to exit after EOF, got:\n%s", resEOF.ForLLM)
	}

	// Test close: true
	res2 := tool.Execute(ctx, map[string]any{
		"command": `printf 'prompt> '; read line`,
	})
	if res2.IsError {
		t.Fatalf("read start failed: %s", res2.ForLLM)
	}
	sessID2 := extractInteractiveSessionID(t, res2.ForLLM)

	resClose := tool.Execute(ctx, map[string]any{
		"session_id": sessID2,
		"close":      true,
	})
	if resClose.IsError {
		t.Fatalf("close session failed: %s", resClose.ForLLM)
	}
	// Subsequent access must fail
	resAfter := tool.Execute(ctx, map[string]any{
		"session_id": sessID2,
		"input":      "x\n",
	})
	if !resAfter.IsError {
		t.Fatalf("expected error accessing closed session, got: %s", resAfter.ForLLM)
	}
}

func TestShellToolInteractiveSessionIsolationAndLimits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY interactive shell tests require POSIX")
	}
	tool := NewShellTool(true, 10*time.Second)
	defer tool.Close()

	dir := t.TempDir()
	ctx1 := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), dir), 100)
	ctx2 := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), dir), 200)

	res := tool.Execute(ctx1, map[string]any{
		"command": `printf 'prompt> '; read line`,
	})
	if res.IsError {
		t.Fatalf("start failed: %s", res.ForLLM)
	}
	sessID := extractInteractiveSessionID(t, res.ForLLM)

	// Different chat session cannot access sessID.
	cross := tool.Execute(ctx2, map[string]any{
		"session_id": sessID,
		"input":      "hijack\n",
	})
	if !cross.IsError || !strings.Contains(cross.ForLLM, "does not belong") {
		t.Fatalf("expected cross-session access denial, got: isError=%v %s", cross.IsError, cross.ForLLM)
	}

	// Idle reaper cleans up expired sessions.
	tool.sessions.mu.Lock()
	tool.sessions.idleTimeout = 10 * time.Millisecond
	tool.sessions.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	tool.sessions.reapExpired(time.Now())

	afterReap := tool.Execute(ctx1, map[string]any{
		"session_id": sessID,
		"input":      "late\n",
	})
	if !afterReap.IsError {
		t.Fatalf("expected reaped session to be gone, got: %s", afterReap.ForLLM)
	}
}

func TestShellToolArgumentValidation(t *testing.T) {
	tool := NewShellTool(true, 5*time.Second)
	defer tool.Close()
	ctx := toolkit.WithWorkspace(context.Background(), t.TempDir())

	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"neither", map[string]any{}, "command or session_id is required"},
		{"both", map[string]any{"command": "echo hi", "session_id": "sh_12345678"}, "mutually exclusive"},
		{"input without session", map[string]any{"command": "echo hi", "input": "x\n"}, "input requires session_id"},
		{"signal without session", map[string]any{"command": "echo hi", "signal": "SIGINT"}, "signal requires session_id"},
		{"close without session", map[string]any{"command": "echo hi", "close": true}, "close requires session_id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := tool.Execute(ctx, tc.args)
			if !res.IsError || !strings.Contains(res.ForLLM, tc.want) {
				t.Fatalf("got isError=%v %q, want substring %q", res.IsError, res.ForLLM, tc.want)
			}
		})
	}
}

func TestSSHShellBackendInteractiveCommandUsesTTY(t *testing.T) {
	backend := sshShellBackend{destination: "dev@example.com", projectsRoot: "/srv/projects"}
	ctx := toolkit.WithWorkspace(context.Background(), "/local/workspaces/demo")
	cmd, err := backend.interactiveCommand(ctx, "python3", "/srv/projects/demo")
	if err != nil {
		t.Fatalf("interactiveCommand failed: %v", err)
	}
	args := strings.Join(cmd.Args, " ")
	for _, flag := range []string{"-tt", "BatchMode=yes", "LogLevel=ERROR", "dev@example.com"} {
		if !strings.Contains(args, flag) {
			t.Fatalf("expected %q in ssh interactive args, got: %s", flag, args)
		}
	}
}

func TestShellToolSessionInputIsDenyListChecked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY interactive shell tests require POSIX")
	}
	tool := NewShellTool(true, 10*time.Second)
	defer tool.Close()
	ctx := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), t.TempDir()), 7)

	res := tool.Execute(ctx, map[string]any{"command": `printf 'cmd> '; read line; echo "ran: $line"`})
	if res.IsError {
		t.Fatalf("start failed: %s", res.ForLLM)
	}
	sessID := extractInteractiveSessionID(t, res.ForLLM)

	// No interaction manager is configured, so a denied input must be refused
	// rather than written to the PTY.
	denied := tool.Execute(ctx, map[string]any{"session_id": sessID, "input": "sudo reboot\n"})
	if !denied.IsError || !strings.Contains(denied.ForLLM, "approval") {
		t.Fatalf("expected denied input to require approval, got: isError=%v %s", denied.IsError, denied.ForLLM)
	}
	if strings.Contains(denied.ForLLM, "ran:") {
		t.Fatalf("denied input reached the process: %s", denied.ForLLM)
	}
}

func TestShellToolExitedSessionSurvivesReaper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY interactive shell tests require POSIX")
	}
	tool := NewShellTool(true, 10*time.Second)
	defer tool.Close()
	ctx := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), t.TempDir()), 8)

	res := tool.Execute(ctx, map[string]any{"command": `printf 'wait: '; sleep 2; echo finished-ok`})
	if res.IsError {
		t.Fatalf("start failed: %s", res.ForLLM)
	}
	sessID := extractInteractiveSessionID(t, res.ForLLM)

	time.Sleep(2500 * time.Millisecond)
	tool.sessions.reapExpired(time.Now())

	poll := tool.Execute(ctx, map[string]any{"session_id": sessID})
	if poll.IsError || !strings.Contains(poll.ForLLM, "finished-ok") {
		t.Fatalf("expected final output after exit, got: isError=%v %s", poll.IsError, poll.ForLLM)
	}
}

func TestShellToolPausedSessionKeepsTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY interactive shell tests require POSIX")
	}
	tool := NewShellTool(true, 2*time.Second)
	defer tool.Close()
	ctx := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), t.TempDir()), 9)

	res := tool.Execute(ctx, map[string]any{"command": `printf 'building: '; sleep 30`})
	if res.IsError {
		t.Fatalf("start failed: %s", res.ForLLM)
	}
	sessID := extractInteractiveSessionID(t, res.ForLLM)

	poll := tool.Execute(ctx, map[string]any{"session_id": sessID, "wait_seconds": float64(20)})
	if !poll.IsError || !strings.Contains(poll.ForLLM, "timed out") {
		t.Fatalf("expected original timeout to apply to paused session, got: isError=%v %s", poll.IsError, poll.ForLLM)
	}
}

func TestLooksLikeInteractivePromptIgnoresProgress(t *testing.T) {
	for _, tail := range []string{"downloading 45%", "[=====>    ]", "step (3/10)", "Continue? [y/N]\nok, continuing\nbuilding"} {
		if looksLikeInteractivePrompt(tail) {
			t.Errorf("progress-like tail %q detected as prompt", tail)
		}
	}
	for _, tail := range []string{"Password:", "Proceed? [y/N] ", ">>> ", "Overwrite (y/n)"} {
		if !looksLikeInteractivePrompt(tail) {
			t.Errorf("prompt %q not detected", tail)
		}
	}
}

func TestShellToolBackgroundJobSurvivesCommandExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY interactive shell tests require POSIX")
	}
	tool := NewShellTool(true, 10*time.Second)
	defer tool.Close()
	dir := t.TempDir()
	ctx := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), dir), 42)
	res := tool.Execute(ctx, map[string]any{"command": `(sleep 1; echo alive > bg.txt) > /dev/null 2>&1 & echo started`})
	if res.IsError {
		t.Fatalf("command failed: %s", res.ForLLM)
	}
	time.Sleep(2 * time.Second)
	data, err := os.ReadFile(filepath.Join(dir, "bg.txt"))
	if err != nil || !strings.Contains(string(data), "alive") {
		t.Fatalf("background job did not survive the command returning: %v %q", err, data)
	}
}

func TestShellToolInputToExitedSessionReturnsFinalOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY interactive shell tests require POSIX")
	}
	tool := NewShellTool(true, 10*time.Second)
	defer tool.Close()
	ctx := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), t.TempDir()), 42)
	res := tool.Execute(ctx, map[string]any{"command": `printf 'wait: '; sleep 1; echo final-words; exit 3`})
	sessID := extractInteractiveSessionID(t, res.ForLLM)
	time.Sleep(1500 * time.Millisecond)
	res2 := tool.Execute(ctx, map[string]any{"session_id": sessID, "input": "y\n"})
	if !res2.IsError || !strings.Contains(res2.ForLLM, "final-words") || !strings.Contains(res2.ForLLM, "exit status 3") {
		t.Fatalf("expected final output and exit status, got (err=%v):\n%s", res2.IsError, res2.ForLLM)
	}
}

func TestShellToolQuietProcessHonorsWaitSeconds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY interactive shell tests require POSIX")
	}
	tool := NewShellTool(true, 30*time.Second)
	defer tool.Close()
	ctx := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), t.TempDir()), 42)
	res := tool.Execute(ctx, map[string]any{"command": `printf 'go? '; read x; sleep 3; echo built`})
	sessID := extractInteractiveSessionID(t, res.ForLLM)
	res2 := tool.Execute(ctx, map[string]any{"session_id": sessID, "input": "y\n", "wait_seconds": float64(10)})
	if res2.IsError || !strings.Contains(res2.ForLLM, "built") {
		t.Fatalf("expected to wait for the quiet build to finish, got:\n%s", res2.ForLLM)
	}
}

func TestShellToolSilentStdinReadPauses(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("stdin-read detection is Linux-only")
	}
	tool := NewShellTool(true, 30*time.Second)
	defer tool.Close()

	ctx := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), t.TempDir()), 77)
	start := time.Now()
	// Snapshot /proc while cat is still alive: the timeout kills it, which
	// would leave nothing to inspect after a failure.
	snapshot := make(chan string, 1)
	time.AfterFunc(4*time.Second, func() { snapshot <- procDiagnostics("cat") })
	res := tool.Execute(ctx, map[string]any{"command": "cat"})
	if res.IsError {
		diag := "no snapshot taken"
		select {
		case diag = <-snapshot:
		default:
		}
		t.Fatalf("expected pause, got error: %s\n%s", res.ForLLM, diag)
	}
	extractInteractiveSessionID(t, res.ForLLM)
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("pause took %s; stdin read was not detected promptly", elapsed)
	}
}

// procDiagnostics describes how the Linux stdin-read detector sees processes
// named comm, so a CI-only failure is debuggable from its log.
func procDiagnostics(comm string) string {
	var b strings.Builder
	entries, _ := os.ReadDir("/proc")
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		base := "/proc/" + entry.Name()
		name, _ := os.ReadFile(base + "/comm")
		if strings.TrimSpace(string(name)) != comm {
			continue
		}
		read := func(file string) string {
			data, err := os.ReadFile(base + "/" + file)
			if err != nil {
				return "ERR " + err.Error()
			}
			return strings.TrimSpace(string(data))
		}
		fd0, err := os.Readlink(base + "/fd/0")
		if err != nil {
			fd0 = "ERR " + err.Error()
		}
		fmt.Fprintf(&b, "pid %d pgrp %d\n  stat: %s\n  syscall: %s\n  wchan: %s\n  fd0: %s\n",
			pid, processGroupOf(pid), read("stat"), read("syscall"), read("wchan"), fd0)
	}
	if b.Len() == 0 {
		return "no process named " + comm + " found in /proc"
	}
	return b.String()
}
