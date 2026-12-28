package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
)

const (
	// defaultCommandTimeout is used when NewShellTool receives a zero timeout.
	defaultCommandTimeout = 30 * time.Second
	// maxSyncCommandTimeout caps timeout_seconds for a call that waits for
	// its result. defaultAsyncCommandTimeout is the default for background
	// commands, which hold up no one; maxAsyncCommandTimeout caps them.
	maxSyncCommandTimeout      = 900 * time.Second
	defaultAsyncCommandTimeout = 900 * time.Second
	maxAsyncCommandTimeout     = 12 * time.Hour
	interruptGracePeriod       = 5 * time.Second
	defaultWaitDelay           = interruptGracePeriod + 100*time.Millisecond
	maxRetainedOutput          = 1024 * 1024
)

type streamingOutputWriter struct {
	ctx        context.Context
	mu         sync.Mutex
	retained   []byte
	readOffset int
	truncated  bool
	// droppedUnread is set when overflow discarded output DrainDelta had not
	// returned yet, so the next delta can say so.
	droppedUnread bool
}

func (w *streamingOutputWriter) SetContext(ctx context.Context) {
	w.mu.Lock()
	w.ctx = ctx
	w.mu.Unlock()
}

func (w *streamingOutputWriter) ClearContext() {
	w.mu.Lock()
	w.ctx = nil
	w.mu.Unlock()
}

func (w *streamingOutputWriter) Write(chunk []byte) (int, error) {
	w.mu.Lock()
	ctx := w.ctx
	if len(chunk) >= maxRetainedOutput {
		if w.readOffset < len(w.retained) || len(chunk) > maxRetainedOutput {
			w.droppedUnread = true
		}
		w.retained = append(w.retained[:0], chunk[len(chunk)-maxRetainedOutput:]...)
		w.readOffset = 0
		w.truncated = true
	} else {
		overflow := len(w.retained) + len(chunk) - maxRetainedOutput
		if overflow > 0 {
			copy(w.retained, w.retained[overflow:])
			w.retained = w.retained[:len(w.retained)-overflow]
			if w.readOffset > overflow {
				w.readOffset -= overflow
			} else {
				if w.readOffset < overflow {
					w.droppedUnread = true
				}
				w.readOffset = 0
			}
			w.truncated = true
		}
		w.retained = append(w.retained, chunk...)
	}
	w.mu.Unlock()
	// Reported outside the lock: the caller may be a slow SSE consumer, and
	// this must not back-pressure into the command's stdout/stderr drain.
	if ctx != nil {
		toolkit.ReportOutput(ctx, string(chunk))
	}
	return len(chunk), nil
}

func (w *streamingOutputWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	output := normalizeCarriageReturns(string(w.retained))
	if w.truncated {
		return "[earlier output omitted]\n" + output
	}
	return output
}

// DrainDelta returns the normalized output written since the previous
// DrainDelta call and advances the read offset.
func (w *streamingOutputWriter) DrainDelta() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.readOffset >= len(w.retained) {
		return ""
	}
	delta := normalizeCarriageReturns(string(w.retained[w.readOffset:]))
	w.readOffset = len(w.retained)
	if w.droppedUnread {
		w.droppedUnread = false
		delta = "[earlier output omitted]\n" + delta
	}
	return delta
}

// normalizeCarriageReturns removes transient progress text overwritten by a
// carriage return. Chunks are still reported unchanged so the client can
// render terminal updates as they arrive; this normalization is only for the
// final tool result that is sent to the LLM and persisted.
func normalizeCarriageReturns(output string) string {
	normalized := make([]byte, 0, len(output))
	lineStart := 0
	for index := 0; index < len(output); index++ {
		switch output[index] {
		case '\r':
			if index+1 < len(output) && output[index+1] == '\n' {
				normalized = append(normalized, '\n')
				lineStart = len(normalized)
				index++
				continue
			}
			normalized = normalized[:lineStart]
		case '\n':
			normalized = append(normalized, '\n')
			lineStart = len(normalized)
		default:
			normalized = append(normalized, output[index])
		}
	}
	return string(normalized)
}

var _ io.Writer = (*streamingOutputWriter)(nil)

// ShellTool runs one shell command in the current Project. It intentionally
// exposes ordinary shell semantics only: use standard shell commands for
// inspection, file operations, background jobs, and process management.
type ShellTool struct {
	enabled      bool
	timeout      time.Duration
	backend      shellBackend
	interactions *interaction.Manager
	sessions     *shellSessionManager
}

// ShellConfig selects the host on which commands run. The tool's public
// parameters are independent of this configuration.
type ShellConfig struct {
	Enabled         bool
	Timeout         time.Duration
	Access          FileAccessConfig
	Backend         string
	SSHDestination  string
	SSHProjectsRoot string
}

type shellBackend interface {
	command(context.Context, string, string) (*exec.Cmd, error)
	interactiveCommand(context.Context, string, string) (*exec.Cmd, error)
	workingDirectory(context.Context, string) (string, error)
	hostInfo() string
}

func NewShellTool(enabled bool, timeout time.Duration) *ShellTool {
	return NewShellToolWithAccess(enabled, timeout, FileAccessConfig{})
}

func NewShellToolWithAccess(enabled bool, timeout time.Duration, access FileAccessConfig) *ShellTool {
	tool, err := NewShellToolWithConfig(ShellConfig{Enabled: enabled, Timeout: timeout, Access: access, Backend: "local"})
	if err != nil {
		panic(err)
	}
	return tool
}

// NewShellToolWithConfig constructs a tool whose local or SSH backend is
// selected at process startup. SSH authentication remains the responsibility
// of the user's OpenSSH configuration and agent.
func NewShellToolWithConfig(config ShellConfig) (*ShellTool, error) {
	timeout := config.Timeout
	if timeout <= 0 {
		timeout = defaultCommandTimeout
	}
	var backend shellBackend
	switch config.Backend {
	case "", "local":
		backend = localShellBackend{access: config.Access}
	case "ssh":
		sshBackend, err := newSSHShellBackend(config.SSHDestination, config.SSHProjectsRoot, config.Access)
		if err != nil {
			return nil, err
		}
		if config.Enabled {
			if err := sshBackend.probe(); err != nil {
				return nil, err
			}
		}
		backend = sshBackend
	default:
		return nil, fmt.Errorf("shell: unsupported backend %q", config.Backend)
	}
	return &ShellTool{
		enabled:  config.Enabled,
		timeout:  timeout,
		backend:  backend,
		sessions: newShellSessionManager(),
	}, nil
}

// Close terminates any active interactive shell sessions and stops the idle
// session reaper.
func (t *ShellTool) Close() {
	if t.sessions != nil {
		t.sessions.CloseAll()
	}
}

// SetInteractionManager enables user confirmation requested by the model or
// required by the fallback policy. It is wired from cmd/hephaestus/main.go;
// direct callers can omit it when no interactive approval surface is available.
func (t *ShellTool) SetInteractionManager(manager *interaction.Manager) {
	t.interactions = manager
}

// Example returns a concrete shell invocation (uname -a) together with the
// host's actual response, so the model sees both the tool's I/O format and
// the environment it runs in. It is attached to the tool's description when
// the tool is registered to an LLM request.
func (t *ShellTool) Example() string {
	hostInfo := t.backend.hostInfo()
	if hostInfo == "" {
		return ""
	}
	return `{"command": "uname -a", "requires_confirmation": false}` + "\n\u2192 " + hostInfo
}

func (ShellTool) Name() string       { return "shell" }
func (t *ShellTool) Available() bool { return t.enabled }
func (ShellTool) Audited() bool      { return true }
func (ShellTool) AsyncCapable() bool { return true }
func (ShellTool) Description() string {
	return "Runs one shell command on the configured execution host in the current Project and returns stdout and stderr. If a command waits for interactive CLI input (such as a prompt, confirmation, password, or REPL), the tool pauses and returns a session_id so you can send input, control signals, or close the session on subsequent calls. For coding tasks, prefer Claude Code (claude_code_run) when it is available; for multi-step operational work, prefer a spawn or fork subagent when available, so the main conversation remains focused. Use shell directly only for simple inspection, when neither is available, or when direct main-context action is explicitly necessary. Never run low-value expansive filesystem scans such as `find /`; limit searches to relevant directories and use targeted commands. When essential data, scope, requirements, or access details are missing, ask the user for clarification rather than guessing or scanning broadly. Request user confirmation for commands that may be destructive, elevate privileges, change system state, or execute untrusted external code."
}
func (t ShellTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{
		"command": map[string]any{
			"type":        "string",
			"description": "A complete shell command to run. Required when session_id is omitted; mutually exclusive with session_id.",
		},
		"session_id": map[string]any{
			"type":        "string",
			"description": "Active interactive session ID returned by a previous shell call. Mutually exclusive with command.",
		},
		"input": map[string]any{
			"type":        "string",
			"description": "Text to write to an active interactive session's stdin (include \\n to press Enter). Requires session_id.",
		},
		"signal": map[string]any{
			"type":        "string",
			"enum":        []string{"SIGINT", "EOF", "SIGTERM", "SIGKILL"},
			"description": "Control signal to send to an active interactive session. Requires session_id.",
		},
		"close": map[string]any{
			"type":        "boolean",
			"description": "Terminate and clean up an active interactive session immediately. Requires session_id.",
		},
		"wait_seconds": map[string]any{
			"type":        "integer",
			"minimum":     1,
			"maximum":     300,
			"description": "Maximum seconds to wait for output or exit when continuing an interactive session (default 10). Ignored with async, where timeout_seconds applies.",
		},
		"requires_confirmation": map[string]any{
			"type":        "boolean",
			"description": "Whether the command should require explicit user approval before execution. Set true for potentially destructive operations, privilege elevation, system-state changes, or execution of untrusted external code. Defaults to false; server safety rules may still require approval.",
		},
		"working_directory": map[string]any{
			"type":        "string",
			"description": "Execution directory. Defaults to the bound Project; shared temporary paths are also allowed.",
		},
		"timeout_seconds": map[string]any{
			"type":    "integer",
			"minimum": 1,
			"description": fmt.Sprintf("Maximum seconds to run the command before it is terminated. Default %d, at most %d; where async=true is offered, it allows default %d, at most %d, so set it explicitly for longer background work. With session_id it applies only to async calls, which end the process when it passes.",
				int(t.timeout.Seconds()), int(maxSyncCommandTimeout.Seconds()), int(defaultAsyncCommandTimeout.Seconds()), int(maxAsyncCommandTimeout.Seconds())),
		},
	}}
}
func (t *ShellTool) Execute(ctx context.Context, args map[string]any) *toolkit.ToolResult {
	if !t.enabled {
		return toolkit.ErrorResult("shell: disabled by server configuration")
	}
	return t.run(ctx, args)
}

type shellApprovedKey struct{}

// Prepare rejects an out-of-range timeout, applies the safety rules and asks
// for any needed approval before a background call detaches from the turn whose
// user can answer.
func (t *ShellTool) Prepare(ctx context.Context, args map[string]any) (context.Context, *toolkit.ToolResult) {
	if !t.enabled {
		return ctx, toolkit.ErrorResult("shell: disabled by server configuration")
	}
	if err := t.checkTimeout(ctx, args); err != nil {
		return ctx, toolkit.ErrorResult("shell: " + err.Error())
	}
	what := "command"
	text, _ := args["command"].(string)
	if sessionID, _ := args["session_id"].(string); strings.TrimSpace(sessionID) != "" {
		what = "input"
		text, _ = args["input"].(string)
	}
	if text != "" {
		if failure := t.approve(ctx, args, what, text); failure != nil {
			return ctx, failure
		}
	}
	return context.WithValue(ctx, shellApprovedKey{}, text), nil
}

// approve applies the forbidden-command and deny lists to text, the call's
// command or input, and asks the user when needed. It returns nil when text
// may run.
func (t *ShellTool) approve(ctx context.Context, args map[string]any, what, text string) *toolkit.ToolResult {
	if approved, ok := ctx.Value(shellApprovedKey{}).(string); ok && approved == text {
		return nil
	}
	if forbidden, reason := forbiddenCommand(text); forbidden {
		return toolkit.ErrorResult("shell: forbidden command: " + reason)
	}
	requiresConfirmation, _ := args["requires_confirmation"].(bool)
	denied, _ := deniedCommand(text)
	if (!requiresConfirmation && !denied) || toolkit.AutoApproveFromContext(ctx) {
		return nil
	}
	if t.interactions == nil {
		return toolkit.ErrorResult("shell: " + what + " requires interactive approval, but interactions are not configured")
	}
	if err := t.requestPermission(ctx, text); err != nil {
		return toolkit.ErrorResult("shell: " + err.Error())
	}
	return nil
}

func (t *ShellTool) run(ctx context.Context, args map[string]any) *toolkit.ToolResult {
	command, _ := args["command"].(string)
	sessionID, _ := args["session_id"].(string)
	hasCommand := strings.TrimSpace(command) != ""
	hasSessionID := strings.TrimSpace(sessionID) != ""

	if hasCommand && hasSessionID {
		return toolkit.ErrorResult("shell: command and session_id are mutually exclusive")
	}
	if !hasCommand && !hasSessionID {
		return toolkit.ErrorResult("shell: command or session_id is required")
	}
	if hasSessionID {
		return t.continueSession(ctx, strings.TrimSpace(sessionID), args)
	}
	if input, _ := args["input"].(string); input != "" {
		return toolkit.ErrorResult("shell: input requires session_id")
	}
	if signal, _ := args["signal"].(string); signal != "" {
		return toolkit.ErrorResult("shell: signal requires session_id")
	}
	if closeFlag, _ := args["close"].(bool); closeFlag {
		return toolkit.ErrorResult("shell: close requires session_id")
	}

	// Before approval, so the user is not asked about a call that cannot run.
	timeout, err := t.commandTimeout(ctx, args)
	if err != nil {
		return toolkit.ErrorResult("shell: " + err.Error())
	}
	if failure := t.approve(ctx, args, "command", command); failure != nil {
		return failure
	}
	workingDir, _ := args["working_directory"].(string)
	resolvedWorkingDir, err := t.backend.workingDirectory(ctx, workingDir)
	if err != nil {
		return toolkit.ErrorResult("shell: working_directory: " + err.Error())
	}

	cmd, err := t.backend.interactiveCommand(ctx, command, resolvedWorkingDir)
	if err != nil {
		if errors.Is(err, errPTYUnsupported) {
			return t.runNonInteractive(ctx, command, resolvedWorkingDir, timeout)
		}
		return toolkit.ErrorResult("shell: " + err.Error())
	}
	ptmx, err := startPTY(cmd)
	if err != nil {
		// Any PTY failure (unsupported platform, no devpts in a container,
		// exhausted pty limit) falls back to a plain pipe-based run. A real
		// exec failure resurfaces there with its own error.
		return t.runNonInteractive(ctx, command, resolvedWorkingDir, timeout)
	}
	ownerSessionID, _ := toolkit.SessionIDFromContext(ctx)
	_, isRemote := t.backend.(sshShellBackend)
	sess := newInteractiveSession(ctx, cmd, ptmx, command, ownerSessionID, isRemote)
	return t.waitForInitialTurn(ctx, sess, timeout)
}

// commandTimeout returns the call's timeout_seconds or its default. A value
// above the limit for the call's mode is an error, not a clamp, so the caller
// learns its request was not honoured.
func (t *ShellTool) commandTimeout(ctx context.Context, args map[string]any) (time.Duration, error) {
	timeout, limit := t.timeout, maxSyncCommandTimeout
	if toolkit.IsAsync(ctx) {
		timeout, limit = defaultAsyncCommandTimeout, maxAsyncCommandTimeout
	}
	// A sub-1s value falls back to the default rather than becoming a
	// near-instant timeout.
	if value, ok := args["timeout_seconds"].(float64); ok && value >= 1 {
		if value > limit.Seconds() {
			if toolkit.IsAsync(ctx) {
				return 0, fmt.Errorf("timeout_seconds exceeds the limit of %d for background calls", int(limit.Seconds()))
			}
			return 0, fmt.Errorf("timeout_seconds exceeds the limit of %d; where async is offered, use async=true for longer runs", int(limit.Seconds()))
		}
		timeout = time.Duration(value) * time.Second
	}
	return timeout, nil
}

// checkTimeout reports an out-of-range timeout_seconds on a call it applies
// to. Foreground calls on a session, and calls that close one, ignore it.
func (t *ShellTool) checkTimeout(ctx context.Context, args map[string]any) error {
	if sessionID, _ := args["session_id"].(string); strings.TrimSpace(sessionID) != "" {
		if closeFlag, _ := args["close"].(bool); closeFlag || !toolkit.IsAsync(ctx) {
			return nil
		}
	}
	_, err := t.commandTimeout(ctx, args)
	return err
}

// pauseResult hands a session waiting for input back to the model.
func pauseResult(sess *interactiveSession) *toolkit.ToolResult {
	result := toolkit.SilentResult(formatInteractivePause(sess.id, sess.output.DrainDelta()))
	result.AwaitingInput = true
	return result
}

func (t *ShellTool) waitForInitialTurn(ctx context.Context, sess *interactiveSession, timeout time.Duration) *toolkit.ToolResult {
	if interrupter, ok := toolkit.InterrupterFromContext(ctx); ok && !sess.isRemote && sess.cmd.Process != nil {
		process := sess.cmd.Process
		detach := interrupter.Attach(process.Pid, sess.command, func(sig os.Signal) error {
			return signalProcessGroup(process, sig)
		})
		defer detach()
	}

	waitingForInput := sess.shouldPauseForInput
	if toolkit.IsAsync(ctx) {
		waitingForInput = sess.needsInput
	}
	timeoutTimer := time.NewTimer(timeout)
	defer timeoutTimer.Stop()
	ticker := time.NewTicker(ptyPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-sess.doneCh:
			sess.waitReaderDrain()
			out := sess.output.String()
			if sess.exitErr != nil {
				return toolkit.ErrorResult(fmt.Sprintf("shell: %v\n%s", sess.exitErr, out))
			}
			return toolkit.SilentResult(out)

		case <-ctx.Done():
			sess.terminate(interruptGracePeriod)
			out := sess.output.String()
			// exitErr is only safe to read once doneCh is closed; terminate
			// can give up waiting before the process has been reaped.
			if sess.isDone() && sess.exitErr != nil {
				return toolkit.ErrorResult(fmt.Sprintf("shell: %v\n%s", sess.exitErr, out))
			}
			return toolkit.ErrorResult(fmt.Sprintf("shell: %v\n%s", ctx.Err(), out))

		case <-timeoutTimer.C:
			sess.terminate(interruptGracePeriod)
			return toolkit.ErrorResult(fmt.Sprintf("shell: command timed out after %s\n%s", timeout, sess.output.String()))

		case <-sess.notifyCh:
			// New output arrived; keep waiting until it settles.

		case now := <-ticker.C:
			if ctx.Err() == nil && waitingForInput(now) {
				if t.sessions == nil {
					sess.terminate(500 * time.Millisecond)
					return toolkit.ErrorResult("shell: interactive sessions are not configured")
				}
				if err := t.sessions.Add(sess); err != nil {
					sess.terminate(500 * time.Millisecond)
					return toolkit.ErrorResult("shell: " + err.Error())
				}
				// Keep the command's original deadline in force until the
				// model actually answers the prompt; a mis-detected pause of a
				// long-running job must not silently lose its timeout.
				sess.setDeadline(time.Now().Add(timeout - time.Since(sess.startedAt)))
				sess.output.ClearContext()
				return pauseResult(sess)
			}
		}
	}
}

func (t *ShellTool) continueSession(ctx context.Context, sessionID string, args map[string]any) *toolkit.ToolResult {
	// Reject an out-of-range timeout before anything is written to the session.
	if err := t.checkTimeout(ctx, args); err != nil {
		return toolkit.ErrorResult("shell: " + err.Error())
	}
	if t.sessions == nil {
		return toolkit.ErrorResult(fmt.Sprintf("shell: interactive session %q not found or already closed", sessionID))
	}
	ownerSessionID, _ := toolkit.SessionIDFromContext(ctx)
	sess, err := t.sessions.Get(sessionID, ownerSessionID)
	if err != nil {
		return toolkit.ErrorResult("shell: " + err.Error())
	}

	defer sess.beginTurn()()
	sess.output.SetContext(ctx)
	defer sess.output.ClearContext()

	if interrupter, ok := toolkit.InterrupterFromContext(ctx); ok && !sess.isRemote && sess.cmd.Process != nil {
		process := sess.cmd.Process
		detach := interrupter.Attach(process.Pid, sess.command, func(sig os.Signal) error {
			return signalProcessGroup(process, sig)
		})
		defer detach()
	}

	if closeFlag, _ := args["close"].(bool); closeFlag {
		sess.terminate(500 * time.Millisecond)
		t.sessions.Delete(sessionID)
		return toolkit.SilentResult(sess.output.DrainDelta())
	}

	input, _ := args["input"].(string)
	sig, _ := args["signal"].(string)

	// Input to a paused shell or REPL is effectively a new command, so it
	// gets the same forbidden-command, deny-list, and confirmation gate as `command`.
	if input != "" {
		if failure := t.approve(ctx, args, "input", input); failure != nil {
			return failure
		}
	}

	sess.touch()
	if deadline, ok := sess.getDeadline(); ok && input == "" && !toolkit.IsAsync(ctx) && !time.Now().Before(deadline) {
		sess.terminate(interruptGracePeriod)
		t.sessions.Delete(sessionID)
		return toolkit.ErrorResult(fmt.Sprintf("shell: command timed out\n%s", sess.output.DrainDelta()))
	}

	// Discard notifications for output that arrived before this turn, so only
	// the program's response to this input counts as new output.
	select {
	case <-sess.notifyCh:
	default:
	}
	turnStart := time.Now()

	// If the process already exited, skip input and signals and fall through
	// to the doneCh branch so the model still gets the final output and
	// exit status.
	exited := sess.isDone()
	if input != "" && !exited {
		// Answering the prompt confirms the session is genuinely
		// interactive; from here the idle timeout and max lifetime govern it.
		sess.clearDeadline()
		if err := sess.writeInput(input); err != nil {
			sess.terminate(500 * time.Millisecond)
			t.sessions.Delete(sessionID)
			return toolkit.ErrorResult("shell: " + err.Error())
		}
	}
	if sig != "" && !exited {
		if err := sess.sendSignal(sig); err != nil {
			return toolkit.ErrorResult("shell: " + err.Error())
		}
	}

	// A background call owns the process: it ends when the process exits,
	// needs input again, times out or is stopped, never while it still works.
	async := toolkit.IsAsync(ctx)
	waitDuration := defaultContinueWait
	waitingForInput := sess.shouldPauseForInput
	if async {
		// Validated above, so the error cannot occur here.
		waitDuration, _ = t.commandTimeout(ctx, args)
		waitingForInput = sess.needsInput
		sess.setDeadline(time.Now().Add(waitDuration))
	} else if value, ok := args["wait_seconds"].(float64); ok && value >= 1 && value <= maxContinueWait.Seconds() {
		waitDuration = time.Duration(value) * time.Second
	}
	if deadline, ok := sess.getDeadline(); ok {
		if remaining := time.Until(deadline); remaining < waitDuration {
			waitDuration = remaining
		}
	}

	waitTimer := time.NewTimer(waitDuration)
	defer waitTimer.Stop()
	ticker := time.NewTicker(ptyPollInterval)
	defer ticker.Stop()

	gotNewOutput := false
	for {
		select {
		case <-sess.doneCh:
			sess.waitReaderDrain()
			t.sessions.Delete(sessionID)
			delta := sess.output.DrainDelta()
			if sess.exitErr != nil {
				return toolkit.ErrorResult(fmt.Sprintf("shell: %v\n%s", sess.exitErr, delta))
			}
			return toolkit.SilentResult(delta)

		case <-ctx.Done():
			if async {
				sess.terminate(interruptGracePeriod)
				t.sessions.Delete(sessionID)
			}
			return toolkit.ErrorResult(fmt.Sprintf("shell: %v\n%s", ctx.Err(), sess.output.DrainDelta()))

		case <-waitTimer.C:
			if deadline, ok := sess.getDeadline(); async || (ok && !time.Now().Before(deadline)) {
				sess.terminate(interruptGracePeriod)
				t.sessions.Delete(sessionID)
				return toolkit.ErrorResult(fmt.Sprintf("shell: command timed out\n%s", sess.output.DrainDelta()))
			}
			return pauseResult(sess)

		case <-sess.notifyCh:
			gotNewOutput = true

		case now := <-ticker.C:
			sess.mu.Lock()
			lastOutputAt := sess.lastOutputAt
			sess.mu.Unlock()
			silence := now.Sub(lastOutputAt)
			// Return early only when the process looks like it is waiting for
			// input again; a busy process that has gone quiet (including one
			// whose only new output is the echoed input) runs until
			// wait_seconds elapses or it exits.
			settled := gotNewOutput && lastOutputAt.After(turnStart) && silence >= ptyContinueSettle
			if !gotNewOutput {
				settled = now.Sub(turnStart) >= ptyContinueIdleSettle
			}
			if settled && ctx.Err() == nil && waitingForInput(now) {
				if async {
					// As after any answered prompt, the idle timeout and
					// maximum lifetime govern the paused session.
					sess.clearDeadline()
					sess.restartLifetime()
				}
				return pauseResult(sess)
			}
		}
	}
}

func (t *ShellTool) runNonInteractive(ctx context.Context, command, resolvedWorkingDir string, timeout time.Duration) *toolkit.ToolResult {
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd, err := t.backend.command(execCtx, command, resolvedWorkingDir)
	if err != nil {
		return toolkit.ErrorResult("shell: " + err.Error())
	}
	setProcessGroup(cmd)
	var cancelMu sync.Mutex
	var forceKill *time.Timer
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := interruptProcessGroup(cmd.Process); err != nil {
			return err
		}
		cancelMu.Lock()
		if forceKill == nil {
			forceKill = time.AfterFunc(interruptGracePeriod, func() {
				_ = killProcessGroup(cmd.Process)
			})
		}
		cancelMu.Unlock()
		return nil
	}
	cmd.WaitDelay = defaultWaitDelay
	output := &streamingOutputWriter{ctx: execCtx}
	cmd.Stdout = output
	cmd.Stderr = output
	if err = cmd.Start(); err == nil {
		// Over SSH a local signal reaches only the ssh client, not the remote
		// command, so the interrupter is not attached and the agent falls back
		// to context cancellation without claiming a delivered signal.
		_, remote := t.backend.(sshShellBackend)
		if interrupter, ok := toolkit.InterrupterFromContext(ctx); ok && !remote {
			process := cmd.Process
			detach := interrupter.Attach(process.Pid, command, func(sig os.Signal) error {
				return signalProcessGroup(process, sig)
			})
			err = cmd.Wait()
			detach()
		} else {
			err = cmd.Wait()
		}
	}
	cancelMu.Lock()
	if forceKill != nil {
		forceKill.Stop()
	}
	cancelMu.Unlock()
	if execCtx.Err() == context.DeadlineExceeded {
		return toolkit.ErrorResult(fmt.Sprintf("shell: command timed out after %s\n%s", timeout, output.String()))
	}
	if err != nil {
		return toolkit.ErrorResult(fmt.Sprintf("shell: %v\n%s", err, output.String()))
	}
	return toolkit.SilentResult(output.String())
}

func (t *ShellTool) requestPermission(ctx context.Context, command string) error {
	sessionID, ok := toolkit.SessionIDFromContext(ctx)
	if !ok || sessionID == 0 {
		return fmt.Errorf("command requires interactive approval, but no session is available")
	}
	if !interaction.HasReporter(ctx) {
		return fmt.Errorf("command requires interactive approval; use the streaming message endpoint")
	}
	return t.interactions.RequestPermission(ctx, sessionID, "Allow high-risk command?", fmt.Sprintf("Command:\n%s", command))
}
