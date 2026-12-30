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
	"log"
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
	// ProfileSettings returns the settings file of a named profile, used in
	// place of Settings by sessions created with Request.Profile. A session
	// keeps the file it started with, but its processes no longer start once
	// this returns an error, as it should for a deleted profile.
	ProfileSettings func(name string) (string, error)
	// Sessions persists what each session was created with, so that a session
	// resumed after a restart keeps it. Nil keeps them in memory only.
	Sessions SessionStore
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

// SessionRecord is what a session was created with.
type SessionRecord struct {
	Profile string
	// Settings is the settings file in use. Without a profile it only tells
	// whether Model still fits Config.Settings.
	Settings string
	// Model is the explicitly requested model or the profile's default. Empty
	// follows Config.Model, or the CLI's default when Profile is set.
	Model string
}

// SessionStore persists session records.
type SessionStore interface {
	// LoadSession reports found=false for a session never saved.
	LoadSession(id string) (record SessionRecord, found bool, err error)
	SaveSession(id string, record SessionRecord) error
}

// Mode is what a session does with a turn.
type Mode string

const (
	// ModePlan researches and proposes a plan without changing anything.
	ModePlan Mode = "plan"
	// ModeExecute does the work.
	ModeExecute Mode = "execute"
)

// Request describes one turn. Mode, Effort and Model belong to the session:
// a value given here is remembered for its later turns.
type Request struct {
	// Owner scopes control operations to the calling hephaestus session.
	Owner uint
	// Cwd is the absolute working directory of the Claude Code session.
	Cwd    string
	Prompt string
	// Mode is the session mode. Empty keeps the session's mode, or
	// ModeExecute for a new session.
	Mode Mode
	// Profile names the profile of a new session; empty uses
	// Config.Settings. A session keeps the profile it started with.
	Profile string
	// Model is the model of a new session; empty uses Config.Model, or the
	// CLI's default when Profile is set. A session keeps the model it
	// started with, except that one without a profile returns to Config.Model
	// when Config.Settings changes, since its model may not exist there.
	Model string
	// Effort is the thinking effort level. Empty keeps the effort set
	// earlier in the session; when none was ever set it is EffortLow, or
	// EffortMedium in plan mode.
	Effort types.EffortLevel
	// SessionID is the session to continue. Run ignores it.
	SessionID string
	// SkipPermissions lets execute turns run with
	// --dangerously-skip-permissions (bypassPermissions); otherwise they run
	// in acceptEdits. It is decided per call and never remembered, and it
	// never applies in plan mode.
	SkipPermissions bool
	// MaxTurnTime bounds this turn instead of Config.MaxTurnTime when
	// positive.
	MaxTurnTime time.Duration
	// OnProgress receives streamed assistant text.
	OnProgress func(string)
	// OnSession receives the id of a new session as soon as the CLI reports
	// it, so the work can be resumed even if this turn is aborted.
	OnSession func(string)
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
	// Mode, Effort and Profile are what the turn ran with.
	Mode    Mode
	Effort  types.EffortLevel
	Profile string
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

// sessionSettings is what a session remembers between turns.
type sessionSettings struct {
	mode Mode
	// effort is the explicitly requested effort; empty follows the mode.
	effort types.EffortLevel
	SessionRecord
}

// effectiveEffort is the effort a turn runs with.
func (st sessionSettings) effectiveEffort() types.EffortLevel {
	if st.effort != "" {
		return st.effort
	}
	if st.mode == ModePlan {
		return types.EffortMedium
	}
	return types.EffortLow
}

// permissionMode maps a session mode onto the CLI's permission mode.
func permissionMode(mode Mode, skip bool) types.PermissionMode {
	switch {
	case mode == ModePlan:
		return types.PermissionModePlan
	case skip:
		return types.PermissionModeBypassPermissions
	default:
		return types.PermissionModeAcceptEdits
	}
}

type session struct {
	id     string
	owner  uint
	cwd    string
	client *claude.Client
	set    sessionSettings
	perm   types.PermissionMode
	effort types.EffortLevel // --effort the process was launched with
	skip   bool              // launched with --dangerously-skip-permissions
	saved  string            // id last written to Config.Sessions; owned by the running turn

	mu       sync.Mutex // guards the fields below
	closed   bool       // set by drop; a closed session is never registered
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
	// settings remembers each session's mode, effort, profile and model, so
	// they outlive the CLI process (idle eviction, Stop, restarts for a flag
	// change). Only the SessionRecord survives a restart of this process,
	// through Config.Sessions.
	settings map[string]sessionSettings
	// settingsUsed is when each settings entry was last written; the janitor
	// forgets entries of sessions that are not live after settingsTTL.
	settingsUsed map[string]time.Time
	// starting holds processes that are connected or connecting but not yet in
	// sessions (fresh sessions until their first turn ends). They
	// count toward MaxSessions and are closed by Close.
	starting map[*session]struct{}
	// reserved holds session ids with a continuation in flight.
	reserved map[string]struct{}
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
	// One directory serves both the transcript store and the CLI process.
	dir := cfg.ConfigDir
	if dir == "" {
		dir = cfg.Env["CLAUDE_CONFIG_DIR"]
	}
	store, err := types.NewFileSessionStore(dir)
	if err != nil {
		return nil, fmt.Errorf("claudecode: session store: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		cfg:          cfg,
		store:        store,
		ctx:          ctx,
		cancel:       cancel,
		sessions:     map[string]*session{},
		owners:       map[string]uint{},
		settings:     map[string]sessionSettings{},
		settingsUsed: map[string]time.Time{},
		starting:     map[*session]struct{}{},
		reserved:     map[string]struct{}{},
	}
	m.wg.Add(1)
	go m.janitor()
	return m, nil
}

// Run starts a new session and runs its first turn.
func (m *Manager) Run(ctx context.Context, req Request) (*TurnResult, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, errors.New("claudecode: prompt must be non-empty")
	}
	req.SessionID = ""
	set, err := m.resolve(req)
	if err != nil {
		return nil, err
	}
	s, err := m.open(ctx, req, "", set)
	if err != nil {
		return nil, err
	}
	// The id becomes known, and so usable, before the turn ends. Reserve it
	// so nothing resumes the session in a second process meanwhile.
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	onSession := req.OnSession
	req.OnSession = func(id string) {
		if done, err := m.reserve(id); err == nil {
			release = done
		}
		m.mu.Lock()
		m.remember(id, s.set)
		if _, ok := m.owners[id]; !ok {
			m.owners[id] = s.owner
		}
		m.mu.Unlock()
		m.persist(s, id)
		if onSession != nil {
			onSession(id)
		}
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
	// Reserve the session before reconfiguring it, so a concurrent call cannot
	// drop a process that is mid-turn.
	release, err := m.reserve(req.SessionID)
	if err != nil {
		return nil, err
	}
	defer release()
	s, err := m.lookup(req)
	if err != nil {
		return nil, err
	}
	set, err := m.resolve(req)
	if err != nil {
		return nil, err
	}
	if set.Profile != "" {
		// Keep the settings the session's model belongs to, but refuse to go
		// on once the profile is gone, even while the process is still live.
		if _, err := m.profileSettings(set.Profile); err != nil {
			return nil, err
		}
	}
	effort := set.effectiveEffort()
	skip := set.mode == ModeExecute && req.SkipPermissions
	if s != nil && (s.skip != skip || s.effort != effort) {
		// --dangerously-skip-permissions and --effort are CLI flags: restart
		// the process. Effort can differ solely because the mode changed,
		// e.g. plan/medium -> execute/low.
		s.mu.Lock()
		busy := s.busy
		s.mu.Unlock()
		if busy {
			return nil, ErrSessionBusy
		}
		m.drop(s)
		s = nil
	}
	if s == nil {
		if _, err := m.GetInfo(req.Cwd, req.SessionID); err != nil {
			return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, req.SessionID)
		}
		if s, err = m.open(ctx, req, req.SessionID, set); err != nil {
			return nil, err
		}
	} else {
		if perm := permissionMode(set.mode, skip); perm != s.perm {
			if err := s.client.SetPermissionMode(ctx, perm); err != nil {
				return nil, fmt.Errorf("claudecode: set permission mode: %w", err)
			}
			s.perm = perm
		}
		s.set = set
	}
	// Remember the settings even if the turn then fails.
	m.mu.Lock()
	m.remember(req.SessionID, s.set)
	m.mu.Unlock()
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
	set, known, err := m.recall(sessionID)
	if err != nil {
		return "", err
	}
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
	if known {
		m.remember(res.SessionID, set)
	}
	m.mu.Unlock()
	if known {
		m.saveRecord(res.SessionID, set.SessionRecord)
	}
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
	for s := range m.starting {
		live = append(live, s)
	}
	m.starting = map[*session]struct{}{}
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

// recall returns what is known about a session, from memory or else from
// Config.Sessions, which holds only its SessionRecord.
func (m *Manager) recall(id string) (sessionSettings, bool, error) {
	m.mu.Lock()
	set, ok := m.settings[id]
	m.mu.Unlock()
	if ok || id == "" || m.cfg.Sessions == nil {
		return set, ok, nil
	}
	record, found, err := m.cfg.Sessions.LoadSession(id)
	if err != nil {
		// Continuing would silently use another provider or model.
		return set, false, fmt.Errorf("claudecode: %w", err)
	}
	if record.Profile == "" && record.Settings != m.cfg.Settings {
		// The operator changed the environment's provider. Follow it entirely
		// rather than pair the old model with the new settings.
		record.Settings, record.Model = m.cfg.Settings, ""
	}
	set.SessionRecord = record
	return set, found, nil
}

// persist writes the SessionRecord of s under id, once per id. After a
// failure the next turn tries again.
func (m *Manager) persist(s *session, id string) {
	if s.saved != id && m.saveRecord(id, s.set.SessionRecord) {
		s.saved = id
	}
}

// saveRecord writes a record to Config.Sessions, if there is one, and reports
// whether it did. A failure is only logged: the session itself is fine.
func (m *Manager) saveRecord(id string, record SessionRecord) bool {
	if m.cfg.Sessions == nil {
		return false
	}
	if err := m.cfg.Sessions.SaveSession(id, record); err != nil {
		log.Printf("claudecode: %v", err)
		return false
	}
	return true
}

// resolve merges a request with what its session remembers: an explicit
// mode or effort wins and becomes the session's; the profile and model are
// fixed once the session exists.
func (m *Manager) resolve(req Request) (sessionSettings, error) {
	set, known, err := m.recall(req.SessionID)
	if err != nil {
		return set, err
	}
	if !known {
		set.Settings = m.cfg.Settings
	}
	if req.SessionID == "" && req.Profile != "" {
		set.Profile = req.Profile
		if set.Settings, err = m.profileSettings(req.Profile); err != nil {
			return set, err
		}
	}
	if req.Mode != "" {
		set.mode = req.Mode
	}
	if set.mode == "" {
		// KNOWN TRADE-OFF: the mode lives only in memory. After a server
		// restart, or once forgetStaleSettings drops the entry (7 days idle),
		// a plan-mode session resumed without an explicit mode runs in
		// execute mode. Accepted for now; fixing it means persisting the
		// mode or requiring an explicit mode when resuming.
		set.mode = ModeExecute
	}
	if req.Effort != "" {
		set.effort = req.Effort
	}
	if set.Model == "" {
		set.Model = req.Model
	}
	return set, nil
}

// profileSettings returns the current settings file of a profile.
func (m *Manager) profileSettings(name string) (string, error) {
	if m.cfg.ProfileSettings == nil {
		return "", fmt.Errorf("claudecode: unknown profile %q", name)
	}
	settings, err := m.cfg.ProfileSettings(name)
	if err != nil {
		return "", fmt.Errorf("claudecode: profile %q: %w", name, err)
	}
	return settings, nil
}

// open starts a CLI process for a new session, or for resumeID.
func (m *Manager) open(ctx context.Context, req Request, resumeID string, set sessionSettings) (*session, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("claudecode: manager is closed")
	}
	if len(m.sessions)+len(m.starting) >= m.cfg.MaxSessions {
		m.mu.Unlock()
		return nil, ErrTooManySessions
	}
	// Not stored in set: the environment's model must follow the environment.
	model := set.Model
	if model == "" && set.Profile == "" {
		model = m.cfg.Model
	}
	effort := set.effectiveEffort()
	// Plan mode never skips permissions: the plan is captured through the
	// permission callback.
	skip := set.mode == ModeExecute && req.SkipPermissions
	mode := permissionMode(set.mode, skip)
	s := &session{owner: req.Owner, cwd: req.Cwd, set: set, perm: mode, effort: effort, skip: skip, lastUsed: time.Now()}
	// The slot is held until the session is registered or closed.
	m.starting[s] = struct{}{}
	m.mu.Unlock()
	fail := func() {
		m.mu.Lock()
		delete(m.starting, s)
		m.mu.Unlock()
	}

	opts := types.NewClaudeAgentOptions().WithCWD(req.Cwd).WithPermissionMode(mode).WithEffort(effort).
		WithConfigDir(m.store.ConfigDir())
	if model != "" {
		opts.WithModel(model)
	}
	if m.cfg.CLIPath != "" {
		opts.WithCLIPath(m.cfg.CLIPath)
	}
	if set.Settings != "" {
		opts.WithSettings(set.Settings)
	}
	env := make(map[string]string, len(m.cfg.Env)+1)
	for k, v := range m.cfg.Env {
		env[k] = v
	}
	env["CLAUDE_CONFIG_DIR"] = m.store.ConfigDir() // never diverge from the store
	opts.WithEnv(env)
	if len(m.cfg.AllowedTools) > 0 {
		opts.WithAllowedTools(m.cfg.AllowedTools...)
	}
	if resumeID != "" {
		opts.WithResume(resumeID)
	}
	if skip {
		opts.WithAllowDangerouslySkipPermissions(true).WithDangerouslySkipPermissions(true)
	} else {
		opts.WithCanUseTool(s.canUseTool)
	}

	// The client outlives this call, so it hangs off the manager's context.
	client, err := claude.NewClient(m.ctx, opts)
	if err != nil {
		fail()
		return nil, fmt.Errorf("claudecode: create client: %w", err)
	}
	if err := client.Connect(ctx); err != nil {
		_ = client.Close(context.Background())
		fail()
		return nil, fmt.Errorf("claudecode: connect: %w", err)
	}
	s.client = client
	s.id = resumeID
	m.mu.Lock()
	if m.closed {
		delete(m.starting, s)
		m.mu.Unlock()
		closeClient(s)
		return nil, errors.New("claudecode: manager is closed")
	}
	if resumeID != "" {
		if m.owners[resumeID] == 0 {
			m.owners[resumeID] = req.Owner
		}
		m.sessions[resumeID] = s
		delete(m.starting, s)
	}
	m.mu.Unlock()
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
		// A session still in starting (a fresh one) was never registered,
		// so nothing else can reach it: drop it to free its slot and process.
		m.mu.Lock()
		_, unregistered := m.starting[s]
		m.mu.Unlock()
		if unregistered {
			m.drop(s)
		}
		return nil, err
	}
	m.persist(s, res.SessionID)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.remember(res.SessionID, s.set)
	s.mu.Lock()
	dropped := s.closed
	s.mu.Unlock()
	if m.closed || dropped {
		// Close or Stop already closed the process; do not re-register it.
		return res, nil
	}
	delete(m.starting, s)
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

	limit := m.cfg.MaxTurnTime
	if req.MaxTurnTime > 0 {
		limit = req.MaxTurnTime
	}
	turnCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	if err := s.client.Query(turnCtx, req.Prompt); err != nil {
		return nil, fmt.Errorf("claudecode: send prompt: %w", err)
	}

	res := &TurnResult{SessionID: s.id, Mode: s.set.mode, Effort: s.effort, Profile: s.set.Profile, PermissionsSkipped: s.skip}
	var text strings.Builder
	var final *string
	for msg := range s.client.ReceiveResponse(turnCtx) {
		switch v := msg.(type) {
		case *types.SystemMessage:
			if id, _ := v.Data["session_id"].(string); id != "" && res.SessionID == "" {
				res.SessionID = id
				if req.OnSession != nil {
					req.OnSession(id)
				}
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
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	m.mu.Lock()
	if m.sessions[s.id] == s {
		delete(m.sessions, s.id)
	}
	delete(m.starting, s)
	m.mu.Unlock()
	closeClient(s)
}

// reserve marks id as having a continuation in flight. A second concurrent
// call for the same id gets ErrSessionBusy instead of reconfiguring it.
func (m *Manager) reserve(id string) (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.reserved[id]; ok {
		return nil, ErrSessionBusy
	}
	m.reserved[id] = struct{}{}
	return func() {
		m.mu.Lock()
		delete(m.reserved, id)
		m.mu.Unlock()
	}, nil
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
			m.forgetStaleSettings(now)
			m.mu.Unlock()
			for _, s := range idle {
				m.drop(s)
			}
		}
	}
}

// settingsTTL is how long the settings of a session that is not live are kept.
const settingsTTL = 7 * 24 * time.Hour

// remember stores a session's settings. The caller holds m.mu.
func (m *Manager) remember(id string, set sessionSettings) {
	if m.settingsUsed == nil {
		m.settingsUsed = map[string]time.Time{}
	}
	m.settings[id] = set
	m.settingsUsed[id] = time.Now()
}

// forgetStaleSettings drops settings of sessions that are neither live nor
// reserved and were last written more than settingsTTL ago. The caller holds
// m.mu.
func (m *Manager) forgetStaleSettings(now time.Time) {
	for id, used := range m.settingsUsed {
		if now.Sub(used) < settingsTTL {
			continue
		}
		if _, live := m.sessions[id]; live {
			continue
		}
		if _, busy := m.reserved[id]; busy {
			continue
		}
		delete(m.settings, id)
		delete(m.settingsUsed, id)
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
