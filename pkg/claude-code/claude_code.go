// Package claudecode manages Claude Code sessions on top of
// github.com/Cyvadra/claude-agent-sdk-go. It keeps live CLI processes pooled
// by session id so a conversation can span several turns, captures plans
// produced in plan mode, and exposes the CLI's on-disk session history.
//
// The package does not depend on any hephaestus internals.
package claudecode

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	claude "github.com/Cyvadra/claude-agent-sdk-go"
	"github.com/Cyvadra/claude-agent-sdk-go/types"
)

// ToolExitPlanMode is the Claude Code tool that ends plan mode.
const ToolExitPlanMode = "ExitPlanMode"

var (
	// ErrSessionBusy is returned when a turn is already running in a session.
	ErrSessionBusy = errors.New("claudecode: session already has a turn in progress")
	// ErrSessionNotFound is returned for an unknown or foreign session id.
	ErrSessionNotFound = errors.New("claudecode: session not found")
	// ErrTooManySessions is returned when the live-session cap is reached.
	ErrTooManySessions = errors.New("claudecode: too many active sessions")
)

// Config configures a Manager. Zero values pick defaults.
type Config struct {
	// CLIPath overrides Claude Code CLI discovery.
	CLIPath string
	// Model is the default model; empty uses the CLI default.
	Model string
	// Settings is a Claude Code settings JSON file passed to the CLI with
	// --settings (for example a profile that selects a provider or model).
	// Empty leaves the CLI's own settings sources in charge.
	Settings string
	// ConfigDir is the Claude config directory holding projects/; empty uses
	// $CLAUDE_CONFIG_DIR or ~/.claude.
	ConfigDir string
	// IdleTimeout closes live sessions that have been idle this long. They
	// stay resumable. Default 15 minutes.
	IdleTimeout time.Duration
	// MaxSessions caps live CLI processes. Default 8.
	MaxSessions int
	// MaxTurnTime bounds one turn. Default 30 minutes.
	MaxTurnTime time.Duration
	// Env adds environment variables to every CLI process (for example
	// ANTHROPIC_BASE_URL).
	Env map[string]string
	// AllowedTools pre-approves tool rules (for example "Bash(go test:*)")
	// that would otherwise be denied because no human can answer a prompt.
	AllowedTools []string
}

// Request describes one turn.
type Request struct {
	// Owner scopes control operations to the calling hephaestus session.
	Owner uint
	// Cwd is the absolute working directory of the Claude Code session.
	Cwd    string
	Prompt string
	// Mode is the permission mode; empty means default.
	Mode  types.PermissionMode
	Model string
	// SessionID is the session to resume (Run) or continue (Continue).
	SessionID string
	// Fork makes Run start a new session branching from SessionID.
	Fork bool
	// SkipPermissions runs the CLI with --dangerously-skip-permissions.
	SkipPermissions bool
	// OnProgress receives streamed assistant text.
	OnProgress func(string)
}

// TurnResult is the outcome of one turn.
type TurnResult struct {
	SessionID string
	Text      string
	// Plan is the plan Claude submitted via ExitPlanMode, when PlanPending.
	Plan        string
	PlanPending bool
	CostUSD     float64
	NumTurns    int
	IsError     bool
	// PermissionsSkipped reports that the session runs with
	// --dangerously-skip-permissions.
	PermissionsSkipped bool
	Denied             []string
}

// SessionInfo summarizes a stored session.
type SessionInfo struct {
	SessionID    string `json:"session_id"`
	Summary      string `json:"summary"`
	FirstPrompt  string `json:"first_prompt,omitempty"`
	GitBranch    string `json:"git_branch,omitempty"`
	LastModified int64  `json:"last_modified"`
	Live         bool   `json:"live"`
}

type session struct {
	id     string
	owner  uint
	cwd    string
	client *claude.Client
	mode   types.PermissionMode
	skip   bool

	mu       sync.Mutex // guards the fields below
	busy     bool
	lastUsed time.Time
	plan     string
	planSeen bool
	denied   []string
}

// Manager pools live Claude Code sessions.
type Manager struct {
	cfg   Config
	store *types.FileSessionStore

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	sessions map[string]*session
	owners   map[string]uint
	pending  int
	closed   bool
}

// NewManager creates a Manager and starts its idle janitor. Call Close to
// terminate every live session.
func NewManager(cfg Config) (*Manager, error) {
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 15 * time.Minute
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = 8
	}
	if cfg.MaxTurnTime <= 0 {
		cfg.MaxTurnTime = 30 * time.Minute
	}
	store, err := types.NewFileSessionStore(cfg.ConfigDir)
	if err != nil {
		return nil, fmt.Errorf("claudecode: session store: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		cfg:      cfg,
		store:    store,
		ctx:      ctx,
		cancel:   cancel,
		sessions: map[string]*session{},
		owners:   map[string]uint{},
	}
	m.wg.Add(1)
	go m.janitor()
	return m, nil
}

// Run starts a new session, or resumes or forks req.SessionID, and runs one
// turn.
func (m *Manager) Run(ctx context.Context, req Request) (*TurnResult, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, errors.New("claudecode: prompt must be non-empty")
	}
	if req.SessionID != "" && !req.Fork {
		return m.Continue(ctx, req)
	}
	s, err := m.open(ctx, req, req.SessionID, req.Fork)
	if err != nil {
		return nil, err
	}
	return m.finish(ctx, s, req)
}

// Continue sends another turn to a session, reusing its live process or
// resuming it from disk when it was evicted.
func (m *Manager) Continue(ctx context.Context, req Request) (*TurnResult, error) {
	if req.SessionID == "" {
		return nil, errors.New("claudecode: session id is required")
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, errors.New("claudecode: prompt must be non-empty")
	}
	s, err := m.lookup(req)
	if err != nil {
		return nil, err
	}
	if s != nil && s.skip != req.SkipPermissions {
		// --dangerously-skip-permissions is a CLI flag: restart the process.
		m.drop(s)
		s = nil
	}
	if s == nil {
		if _, err := m.GetInfo(req.Cwd, req.SessionID); err != nil {
			return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, req.SessionID)
		}
		if s, err = m.open(ctx, req, req.SessionID, false); err != nil {
			return nil, err
		}
	} else if req.Mode != "" && req.Mode != s.mode {
		if err := s.client.SetPermissionMode(ctx, req.Mode); err != nil {
			return nil, fmt.Errorf("claudecode: set permission mode: %w", err)
		}
		s.mode = req.Mode
	}
	return m.finish(ctx, s, req)
}

// Stop interrupts and closes a live session. The session stays resumable.
func (m *Manager) Stop(ctx context.Context, owner uint, cwd, sessionID string) error {
	s, err := m.lookup(Request{Owner: owner, Cwd: cwd, SessionID: sessionID})
	if err != nil {
		return err
	}
	if s == nil {
		return fmt.Errorf("%w: %s is not running", ErrSessionNotFound, sessionID)
	}
	_ = s.client.Interrupt(ctx)
	m.drop(s)
	return nil
}

// List returns stored sessions for a directory, newest first.
func (m *Manager) List(cwd string, limit int) ([]SessionInfo, error) {
	infos, err := claude.ListSessions(m.store, claude.ProjectKeyForDirectory(cwd), limit, 0)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SessionInfo, 0, len(infos))
	for _, info := range infos {
		out = append(out, m.toInfo(info))
	}
	return out, nil
}

// GetInfo returns one stored session.
func (m *Manager) GetInfo(cwd, sessionID string) (*SessionInfo, error) {
	info, err := claude.GetSessionInfo(m.store, claude.ProjectKeyForDirectory(cwd), sessionID)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.toInfo(*info)
	return &out, nil
}

// Messages returns transcript messages of a stored session.
func (m *Manager) Messages(cwd, sessionID string, limit, offset int) ([]types.SessionMessage, error) {
	return claude.GetSessionMessages(m.store, claude.ProjectKeyForDirectory(cwd), sessionID, limit, offset)
}

// Fork copies a stored session (up to upToMessageID when set) into a new one.
func (m *Manager) Fork(owner uint, cwd, sessionID, upToMessageID, title string) (string, error) {
	newID, err := newSessionID()
	if err != nil {
		return "", err
	}
	res, err := claude.ForkSession(m.store, claude.ProjectKeyForDirectory(cwd), sessionID, newID, upToMessageID, title)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	m.owners[res.SessionID] = owner
	m.mu.Unlock()
	return res.SessionID, nil
}

// Close terminates every live session and stops the janitor.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	live := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		live = append(live, s)
	}
	m.sessions = map[string]*session{}
	m.mu.Unlock()

	m.cancel()
	for _, s := range live {
		closeClient(s)
	}
	m.wg.Wait()
}

func (m *Manager) toInfo(info types.SDKSessionInfo) SessionInfo {
	out := SessionInfo{SessionID: info.SessionID, Summary: info.Summary, LastModified: info.LastModified}
	if info.FirstPrompt != nil {
		out.FirstPrompt = *info.FirstPrompt
	}
	if info.GitBranch != nil {
		out.GitBranch = *info.GitBranch
	}
	_, out.Live = m.sessions[info.SessionID]
	return out
}

// lookup returns the live session for req, or nil when none is live. It
// rejects sessions owned by someone else or bound to another directory.
func (m *Manager) lookup(req Request) (*session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner, ok := m.owners[req.SessionID]; ok && owner != req.Owner {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, req.SessionID)
	}
	s := m.sessions[req.SessionID]
	if s == nil {
		return nil, nil
	}
	if s.cwd != req.Cwd {
		return nil, fmt.Errorf("claudecode: session %s belongs to %s, not %s", req.SessionID, s.cwd, req.Cwd)
	}
	return s, nil
}

// open starts a CLI process for a new, resumed or forked session.
func (m *Manager) open(ctx context.Context, req Request, resumeID string, fork bool) (*session, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("claudecode: manager is closed")
	}
	if len(m.sessions)+m.pending >= m.cfg.MaxSessions {
		m.mu.Unlock()
		return nil, ErrTooManySessions
	}
	m.pending++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.pending--
		m.mu.Unlock()
	}()

	mode := req.Mode
	if mode == "" {
		mode = types.PermissionModeDefault
	}
	s := &session{owner: req.Owner, cwd: req.Cwd, mode: mode, skip: req.SkipPermissions, lastUsed: time.Now()}

	opts := types.NewClaudeAgentOptions().WithCWD(req.Cwd).WithPermissionMode(mode)
	model := req.Model
	if model == "" {
		model = m.cfg.Model
	}
	if model != "" {
		opts.WithModel(model)
	}
	if m.cfg.CLIPath != "" {
		opts.WithCLIPath(m.cfg.CLIPath)
	}
	if m.cfg.Settings != "" {
		opts.WithSettings(m.cfg.Settings)
	}
	if len(m.cfg.Env) > 0 {
		opts.WithEnv(m.cfg.Env)
	}
	if len(m.cfg.AllowedTools) > 0 {
		opts.WithAllowedTools(m.cfg.AllowedTools...)
	}
	if resumeID != "" {
		opts.WithResume(resumeID).WithForkSession(fork)
	}
	if req.SkipPermissions {
		opts.WithAllowDangerouslySkipPermissions(true).WithDangerouslySkipPermissions(true)
	} else {
		opts.WithCanUseTool(s.canUseTool)
	}

	// The client outlives this call, so it hangs off the manager's context.
	client, err := claude.NewClient(m.ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("claudecode: create client: %w", err)
	}
	if err := client.Connect(ctx); err != nil {
		_ = client.Close(context.Background())
		return nil, fmt.Errorf("claudecode: connect: %w", err)
	}
	s.client = client
	s.id = resumeID
	if resumeID != "" && !fork {
		m.mu.Lock()
		if m.owners[resumeID] == 0 {
			m.owners[resumeID] = req.Owner
		}
		m.sessions[resumeID] = s
		m.mu.Unlock()
	}
	return s, nil
}

// canUseTool answers CLI permission requests. Plans are captured and handed
// back to the caller; everything else is denied because no human is present
// to approve it (use AllowedTools or skip-permissions for unattended work).
func (s *session) canUseTool(_ context.Context, toolName string, input map[string]any, _ types.ToolPermissionContext) (types.PermissionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if toolName == ToolExitPlanMode {
		plan, _ := input["plan"].(string)
		s.plan, s.planSeen = plan, true
		return types.PermissionResultDeny{
			Message:   "The plan was captured and sent to the requester for approval. Stop now and wait for their decision.",
			Interrupt: true,
		}, nil
	}
	s.denied = append(s.denied, toolName)
	return types.PermissionResultDeny{
		Message: fmt.Sprintf("%s needs approval and no human is available. Choose another approach, or ask the requester to allow it.", toolName),
	}, nil
}

// finish runs the turn and registers the session under its final id.
func (m *Manager) finish(ctx context.Context, s *session, req Request) (*TurnResult, error) {
	res, err := m.turn(ctx, s, req)
	if err != nil {
		if s.id == "" {
			closeClient(s)
		}
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return res, nil
	}
	if s.id != res.SessionID {
		delete(m.sessions, s.id)
		s.id = res.SessionID
	}
	if s.id != "" {
		m.sessions[s.id] = s
		if _, ok := m.owners[s.id]; !ok {
			m.owners[s.id] = s.owner
		}
	}
	return res, nil
}

// turn sends the prompt and collects the response until the result message.
func (m *Manager) turn(ctx context.Context, s *session, req Request) (*TurnResult, error) {
	s.mu.Lock()
	if s.busy {
		s.mu.Unlock()
		return nil, ErrSessionBusy
	}
	s.busy = true
	s.plan, s.planSeen, s.denied = "", false, nil
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.busy = false
		s.lastUsed = time.Now()
		s.mu.Unlock()
	}()

	turnCtx, cancel := context.WithTimeout(ctx, m.cfg.MaxTurnTime)
	defer cancel()

	if err := s.client.Query(turnCtx, req.Prompt); err != nil {
		return nil, fmt.Errorf("claudecode: send prompt: %w", err)
	}

	res := &TurnResult{SessionID: s.id, PermissionsSkipped: s.skip}
	var text strings.Builder
	var final *string
	for msg := range s.client.ReceiveResponse(turnCtx) {
		switch v := msg.(type) {
		case *types.SystemMessage:
			if id, _ := v.Data["session_id"].(string); id != "" && res.SessionID == "" {
				res.SessionID = id
			}
		case *types.AssistantMessage:
			if v.ParentToolUseID != nil {
				continue
			}
			for _, block := range v.Content {
				if tb, ok := block.(*types.TextBlock); ok && tb.Text != "" {
					text.WriteString(tb.Text)
					text.WriteString("\n")
					if req.OnProgress != nil {
						req.OnProgress(tb.Text)
					}
				}
			}
		case *types.ResultMessage:
			if v.SessionID != "" {
				res.SessionID = v.SessionID
			}
			res.IsError = v.IsError
			res.NumTurns = v.NumTurns
			if v.TotalCostUSD != nil {
				res.CostUSD = *v.TotalCostUSD
			}
			final = v.Result
		}
	}
	if err := turnCtx.Err(); err != nil {
		_ = s.client.Interrupt(context.Background())
		return nil, fmt.Errorf("claudecode: turn aborted: %w", err)
	}

	res.Text = strings.TrimSpace(text.String())
	if final != nil && strings.TrimSpace(*final) != "" {
		res.Text = strings.TrimSpace(*final)
	}
	s.mu.Lock()
	res.Plan, res.PlanPending = s.plan, s.planSeen
	res.Denied = append([]string(nil), s.denied...)
	s.mu.Unlock()
	if res.SessionID == "" {
		return nil, errors.New("claudecode: the CLI returned no session id")
	}
	return res, nil
}

// drop removes s from the pool and closes its process.
func (m *Manager) drop(s *session) {
	m.mu.Lock()
	if m.sessions[s.id] == s {
		delete(m.sessions, s.id)
	}
	m.mu.Unlock()
	closeClient(s)
}

func closeClient(s *session) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = s.client.Close(ctx)
}

// janitor closes sessions that have been idle past IdleTimeout.
func (m *Manager) janitor() {
	defer m.wg.Done()
	tick := time.NewTicker(max(m.cfg.IdleTimeout/4, time.Second))
	defer tick.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case now := <-tick.C:
			var idle []*session
			m.mu.Lock()
			for _, s := range m.sessions {
				s.mu.Lock()
				if !s.busy && now.Sub(s.lastUsed) >= m.cfg.IdleTimeout {
					idle = append(idle, s)
				}
				s.mu.Unlock()
			}
			m.mu.Unlock()
			for _, s := range idle {
				m.drop(s)
			}
		}
	}
}

// newSessionID returns a random RFC 4122 version 4 UUID.
func newSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("claudecode: generate session id: %w", err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}
