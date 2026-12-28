package tools

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxInteractiveSessionsPerChat = 4
	interactiveSessionIdleTimeout = 5 * time.Minute
	// interactiveSessionMaxLifetime caps a session regardless of activity,
	// counted from when it first paused or a background call last returned it,
	// so a mis-detected long-running job cannot run forever.
	interactiveSessionMaxLifetime = 30 * time.Minute
	interactiveReaperInterval     = 30 * time.Second
	defaultContinueWait           = 10 * time.Second
	maxContinueWait               = 300 * time.Second

	ptyEchoOffSettle      = 300 * time.Millisecond
	ptyNonCanonicalSettle = 500 * time.Millisecond
	ptyPromptTailSettle   = 800 * time.Millisecond
	ptyContinueSettle     = 600 * time.Millisecond
	ptyContinueIdleSettle = 1500 * time.Millisecond
	ptyStdinReadSettle    = 1 * time.Second
	ptyPollInterval       = 100 * time.Millisecond
	// ptyAsyncCueSettle is how long a background command must be silent
	// before output that merely resembles a prompt counts as one.
	ptyAsyncCueSettle   = 30 * time.Second
	ptyReaderDrainGrace = 100 * time.Millisecond

	// ptyHupGuard is prefixed to PTY commands so background children ignore
	// the SIGHUP sent when the PTY master closes.
	ptyHupGuard       = "trap '' HUP; "
	ptyTailBufferSize = 512
)

// ptyEnvOverrides keeps ordinary commands from treating the PTY as a human
// terminal: no pagers, no colour codes.
var ptyEnvOverrides = []string{
	"TERM=dumb",
	"NO_COLOR=1",
	"PAGER=cat",
	"GIT_PAGER=cat",
	"SYSTEMD_PAGER=cat",
	"MANPAGER=cat",
}

var ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)

type interactiveSession struct {
	id             string
	ownerSessionID uint
	command        string
	isRemote       bool

	cmd    *exec.Cmd
	ptmx   *os.File
	output *streamingOutputWriter

	mu        sync.Mutex
	startedAt time.Time
	// lifetimeStart is when interactiveSessionMaxLifetime began to count.
	lifetimeStart time.Time
	lastOutputAt  time.Time
	lastActivity  time.Time
	// deadline, when set, is the original command timeout carried over
	// from a paused run; cleared once the model sends input.
	deadline  time.Time
	hasOutput bool
	tail      []byte
	closed    bool
	// turns counts the calls currently waiting on the session. The reaper
	// leaves such a session alone; the call bounds it instead.
	turns int

	notifyCh     chan struct{}
	doneCh       chan struct{}
	readerDoneCh chan struct{}
	exitErr      error
	closeOnce    sync.Once
}

func newInteractiveSession(
	ctx context.Context,
	cmd *exec.Cmd,
	ptmx *os.File,
	command string,
	ownerSessionID uint,
	isRemote bool,
) *interactiveSession {
	now := time.Now()
	s := &interactiveSession{
		id:             generateInteractiveSessionID(),
		ownerSessionID: ownerSessionID,
		command:        command,
		isRemote:       isRemote,
		cmd:            cmd,
		ptmx:           ptmx,
		output:         &streamingOutputWriter{ctx: ctx},
		startedAt:      now,
		lastOutputAt:   now,
		lastActivity:   now,
		notifyCh:       make(chan struct{}, 1),
		doneCh:         make(chan struct{}),
		readerDoneCh:   make(chan struct{}),
	}
	go s.readLoop()
	go s.waitLoop()
	return s
}

func generateInteractiveSessionID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("sh_%x", time.Now().UnixNano()&0xffffffff)
	}
	return "sh_" + hex.EncodeToString(buf[:])
}

func (s *interactiveSession) readLoop() {
	defer close(s.readerDoneCh)
	buf := make([]byte, 4096)
	for {
		n, err := s.ptmx.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			_, _ = s.output.Write(chunk)
			s.mu.Lock()
			s.lastOutputAt = time.Now()
			s.lastActivity = s.lastOutputAt
			s.hasOutput = true
			if len(chunk) >= ptyTailBufferSize {
				s.tail = append(s.tail[:0], chunk[len(chunk)-ptyTailBufferSize:]...)
			} else {
				overflow := len(s.tail) + len(chunk) - ptyTailBufferSize
				if overflow > 0 {
					copy(s.tail, s.tail[overflow:])
					s.tail = s.tail[:len(s.tail)-overflow]
				}
				s.tail = append(s.tail, chunk...)
			}
			s.mu.Unlock()
			select {
			case s.notifyCh <- struct{}{}:
			default:
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) || isPTYEOF(err) {
				return
			}
			return
		}
	}
}

func (s *interactiveSession) waitLoop() {
	s.exitErr = s.cmd.Wait()
	close(s.doneCh)
	// Give the reader goroutine a brief window to drain any remaining buffered
	// PTY output before closing the master descriptor.
	s.waitReaderDrain()
	s.closePTY()
}

func (s *interactiveSession) waitReaderDrain() {
	select {
	case <-s.readerDoneCh:
	case <-time.After(ptyReaderDrainGrace):
	}
}

func (s *interactiveSession) closePTY() {
	s.closeOnce.Do(func() {
		if s.ptmx != nil {
			_ = s.ptmx.Close()
		}
	})
}

func (s *interactiveSession) isDone() bool {
	select {
	case <-s.doneCh:
		return true
	default:
		return false
	}
}

// touch records model activity (a poll counts) for the idle reaper.
func (s *interactiveSession) touch() {
	s.mu.Lock()
	s.lastActivity = time.Now()
	s.mu.Unlock()
}

// restartLifetime begins a new maximum lifetime. Time a call spent running the
// process is bounded by that call's timeout instead.
func (s *interactiveSession) restartLifetime() {
	s.mu.Lock()
	s.lifetimeStart = time.Now()
	s.mu.Unlock()
}

// beginTurn keeps the reaper away until the returned function is called.
func (s *interactiveSession) beginTurn() func() {
	s.mu.Lock()
	s.turns++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.turns--
		s.lastActivity = time.Now()
		s.mu.Unlock()
	}
}

func (s *interactiveSession) setDeadline(d time.Time) {
	s.mu.Lock()
	s.deadline = d
	s.mu.Unlock()
}

func (s *interactiveSession) clearDeadline() {
	s.mu.Lock()
	s.deadline = time.Time{}
	s.mu.Unlock()
}

func (s *interactiveSession) getDeadline() (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deadline, !s.deadline.IsZero()
}

func (s *interactiveSession) writeInput(data string) error {
	if s.isDone() {
		return fmt.Errorf("session %s has already exited", s.id)
	}
	s.mu.Lock()
	s.lastActivity = time.Now()
	s.mu.Unlock()
	_, err := io.WriteString(s.ptmx, data)
	return err
}

func (s *interactiveSession) sendSignal(sig string) error {
	if s.isDone() {
		return fmt.Errorf("session %s has already exited", s.id)
	}
	s.mu.Lock()
	s.lastActivity = time.Now()
	s.mu.Unlock()
	switch sig {
	case "SIGINT":
		_, err := s.ptmx.Write([]byte{0x03})
		return err
	case "EOF":
		_, err := s.ptmx.Write([]byte{0x04})
		return err
	case "SIGTERM":
		if s.isRemote {
			_, _ = s.ptmx.Write([]byte{0x03})
		}
		return signalProcessGroup(s.cmd.Process, syscall.SIGTERM)
	case "SIGKILL":
		return killProcessGroup(s.cmd.Process)
	default:
		return fmt.Errorf("unsupported signal %q (expected SIGINT, EOF, SIGTERM, or SIGKILL)", sig)
	}
}

// terminate interrupts the process group and escalates to SIGKILL after grace.
func (s *interactiveSession) terminate(grace time.Duration) {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	if s.isDone() {
		s.waitReaderDrain()
		s.closePTY()
		return
	}
	if s.cmd.Process != nil {
		if s.isRemote {
			_, _ = s.ptmx.Write([]byte{0x03})
		}
		_ = interruptProcessGroup(s.cmd.Process)
	}
	if grace > 0 {
		select {
		case <-s.doneCh:
			s.waitReaderDrain()
			s.closePTY()
			return
		case <-time.After(grace):
		}
	}
	if s.cmd.Process != nil {
		_ = killProcessGroup(s.cmd.Process)
	}
	s.closePTY()
	select {
	case <-s.doneCh:
	case <-time.After(500 * time.Millisecond):
	}
	s.waitReaderDrain()
}

// shouldPauseForInput checks whether the running PTY process appears to be
// waiting for interactive stdin.
func (s *interactiveSession) shouldPauseForInput(now time.Time) bool {
	s.mu.Lock()
	hasOutput := s.hasOutput
	silence := now.Sub(s.lastOutputAt)
	tailCopy := make([]byte, len(s.tail))
	copy(tailCopy, s.tail)
	s.mu.Unlock()

	if !s.isRemote {
		echoOff, nonCanonical := inspectPTYMode(s.ptmx)
		if echoOff && silence >= ptyEchoOffSettle {
			return true
		}
		if nonCanonical && hasOutput && silence >= ptyNonCanonicalSettle {
			return true
		}
		// A command reading stdin without printing a prompt (`cat`, `jq .`)
		// would otherwise sit silently until the timeout.
		if silence >= ptyStdinReadSettle && foregroundReadingTTY(s.ptmx) {
			return true
		}
	}

	if hasOutput && silence >= ptyPromptTailSettle && looksLikeInteractivePrompt(string(tailCopy)) {
		return true
	}
	return false
}

// needsInput is the stricter check for background calls. Pausing one hands a
// still running process back to the model, so text that only resembles a
// prompt ("Running tests:") is not enough: the process must be reading the
// terminal or have echo off, or have been silent for long after an explicit
// cue. Anything else runs until it exits or times out.
func (s *interactiveSession) needsInput(now time.Time) bool {
	s.mu.Lock()
	hasOutput := s.hasOutput
	silence := now.Sub(s.lastOutputAt)
	tail := string(s.tail)
	s.mu.Unlock()

	nonCanonical := false
	if !s.isRemote {
		var echoOff bool
		echoOff, nonCanonical = inspectPTYMode(s.ptmx)
		// Full-screen programs turn off both; a password prompt only echo.
		if echoOff && !nonCanonical && silence >= ptyEchoOffSettle {
			return true
		}
		if silence >= ptyStdinReadSettle && foregroundReadingTTY(s.ptmx) {
			return true
		}
	}
	return hasOutput && silence >= ptyAsyncCueSettle && (nonCanonical || hasExplicitPromptCue(tail))
}

// hasExplicitPromptCue reports whether the output ends in wording that asks
// for input, ignoring punctuation that also ends ordinary progress lines.
func hasExplicitPromptCue(raw string) bool {
	line := promptFinalLine(cleanPromptTail(raw))
	if hasPromptCue(line) {
		return true
	}
	return strings.HasSuffix(strings.TrimSpace(line), ":") && (strings.Contains(line, "password") || strings.Contains(line, "passphrase"))
}

func cleanPromptTail(raw string) string {
	cleaned := ansiEscapePattern.ReplaceAllString(raw, "")
	cleaned = strings.ReplaceAll(cleaned, "\r\n", "\n")
	return strings.ReplaceAll(cleaned, "\r", "\n")
}

// promptFinalLine returns the last line in lower case. Only it matters: a cue
// scrolled further up the tail is output the program already moved past.
func promptFinalLine(cleaned string) string {
	line := strings.TrimRight(cleaned, "\n")
	if idx := strings.LastIndexByte(line, '\n'); idx >= 0 {
		line = line[idx+1:]
	}
	return strings.ToLower(line)
}

func hasPromptCue(lower string) bool {
	for _, cue := range []string{
		"[y/n]",
		"[n/y]",
		"(y/n)",
		"(yes/no)",
		"press any key",
		"press enter",
		"select an option",
		"continue?",
	} {
		if strings.Contains(lower, cue) {
			return true
		}
	}
	return false
}

// looksLikeInteractivePrompt inspects the recent PTY output tail (with ANSI
// escape sequences stripped) for common interactive prompt patterns.
func looksLikeInteractivePrompt(raw string) bool {
	cleaned := cleanPromptTail(raw)
	if strings.TrimSpace(cleaned) == "" {
		return false
	}

	if hasPromptCue(promptFinalLine(cleaned)) {
		return true
	}

	// If the output ended with a newline and didn't match an explicit cue above,
	// it is much more likely a normal log line than an interactive prompt.
	if strings.HasSuffix(cleaned, "\n") {
		return false
	}

	lastLine := cleaned
	if idx := strings.LastIndexByte(cleaned, '\n'); idx >= 0 {
		lastLine = cleaned[idx+1:]
	}
	trimmed := strings.TrimRight(lastLine, " \t")
	if trimmed == "" {
		return false
	}
	last := trimmed[len(trimmed)-1]
	switch last {
	// '%', ']' and ')' are left out: progress output ("45%", "[====]",
	// "(3/10)") ends with them far more often than real prompts do, and
	// bracketed y/n prompts are already caught by the cues above.
	case ':', '?', '>', '$', '#':
		return true
	}
	return false
}

type shellSessionManager struct {
	mu            sync.Mutex
	sessions      map[string]*interactiveSession
	idleTimeout   time.Duration
	reaperStarted bool
	stopReaper    chan struct{}
	closed        bool
}

func newShellSessionManager() *shellSessionManager {
	return &shellSessionManager{
		sessions:    make(map[string]*interactiveSession),
		idleTimeout: interactiveSessionIdleTimeout,
		stopReaper:  make(chan struct{}),
	}
}

func (m *shellSessionManager) Add(sess *interactiveSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return fmt.Errorf("shell session manager is closed")
	}
	count := 0
	for _, existing := range m.sessions {
		if existing.ownerSessionID == sess.ownerSessionID {
			count++
		}
	}
	if count >= maxInteractiveSessionsPerChat {
		return fmt.Errorf("too many active interactive shell sessions (max %d); close an existing session first", maxInteractiveSessionsPerChat)
	}
	sess.restartLifetime()
	m.sessions[sess.id] = sess
	if !m.reaperStarted {
		m.reaperStarted = true
		go m.reapLoop()
	}
	return nil
}

func (m *shellSessionManager) Get(id string, ownerSessionID uint) (*interactiveSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[id]
	if !ok {
		return nil, fmt.Errorf("interactive session %q not found or already closed", id)
	}
	if sess.ownerSessionID != ownerSessionID {
		return nil, fmt.Errorf("interactive session %q does not belong to this session", id)
	}
	return sess, nil
}

func (m *shellSessionManager) Delete(id string) {
	m.mu.Lock()
	delete(m.sessions, id)
	m.mu.Unlock()
}

func (m *shellSessionManager) CloseAll() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	if m.reaperStarted {
		close(m.stopReaper)
	}
	toClose := make([]*interactiveSession, 0, len(m.sessions))
	for id, sess := range m.sessions {
		toClose = append(toClose, sess)
		delete(m.sessions, id)
	}
	m.mu.Unlock()

	for _, sess := range toClose {
		sess.terminate(500 * time.Millisecond)
	}
}

func (m *shellSessionManager) reapLoop() {
	ticker := time.NewTicker(interactiveReaperInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopReaper:
			return
		case now := <-ticker.C:
			m.reapExpired(now)
		}
	}
}

func (m *shellSessionManager) reapExpired(now time.Time) {
	m.mu.Lock()
	timeout := m.idleTimeout
	var expired []*interactiveSession
	for id, sess := range m.sessions {
		sess.mu.Lock()
		idle := now.Sub(sess.lastActivity)
		age := now.Sub(sess.lifetimeStart)
		inUse := sess.turns > 0
		sess.mu.Unlock()
		if inUse {
			continue
		}
		// An exited session is kept until it goes idle so the model can
		// still collect its final output and exit status.
		if idle >= timeout || age >= interactiveSessionMaxLifetime {
			expired = append(expired, sess)
			delete(m.sessions, id)
		}
	}
	m.mu.Unlock()

	for _, sess := range expired {
		sess.terminate(500 * time.Millisecond)
	}
}

func formatInteractivePause(sessID, output string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Interactive session %s is running and waiting for input]\n", sessID)
	if output != "" {
		b.WriteString(output)
		if !strings.HasSuffix(output, "\n") {
			b.WriteByte('\n')
		}
	}
	b.WriteString("---\n")
	fmt.Fprintf(&b, `To continue, call shell with {"session_id": %q, "input": "...\n"} (or "signal": "SIGINT"/"EOF", or "close": true). The session is closed after %d minutes without activity.`, sessID, int(interactiveSessionIdleTimeout.Minutes()))
	return b.String()
}
