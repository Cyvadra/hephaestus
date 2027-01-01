// Package command implements the platform's slash-command surface
// (/help, /status, /list, /switch, ...). Command input never enters the
// LLM context, and template responses are never persisted to chat history.
package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/notify"
	"github.com/Cyvadra/hephaestus/internal/plugin"
	"github.com/Cyvadra/hephaestus/internal/project"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/steering"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
	"github.com/Cyvadra/hephaestus/internal/transform"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Kind is one of the config/runtime concepts addressable via /list, /detail,
// /switch, /activate and /deactivate.
type Kind string

const (
	maxSessionListItems = 20
	maxHistoryRounds    = 20
	maxTaskSummaryBytes = 120

	interactionApprove           = "approve"
	interactionDeny              = "deny"
	interactionAutoApprove       = "auto-approve"
	interactionCancelAutoApprove = "cancel-auto-approve"
	interactionUsage             = "command: usage: /interact <approve|deny|auto-approve|cancel-auto-approve>"
	autoApproveEnabledResponse   = "Automatic approval enabled for this session. Any pending request was approved."
	autoApproveDisabledResponse  = "Automatic approval disabled for this session."

	KindIdentity   Kind = "identity"
	KindImpression Kind = "impression"
	KindToolGroup  Kind = "toolgroup"
	KindPlugin     Kind = "plugin"
	KindConcierge  Kind = "concierge"
	KindSession    Kind = "session"
	KindJob        Kind = "job"
	KindWorkflow   Kind = "workflow"
	KindProject    Kind = "project"
)

// Service dispatches slash commands against the platform's static registry
// and runtime store.
type Service struct {
	registries          *registry.Store
	toolReg             *toolkit.Registry
	pluginReg           *plugin.Registry
	sessions            *session.Service
	notifier            *notify.Notifier
	db                  *gorm.DB
	projects            *project.Service
	interactions        *interaction.Manager
	interactionControls interaction.Controls
	runCanceler         func(uint) error
	putSteering         func(uint, string, steering.Mode) (steering.Outcome, uint, error)
	cancelSteering      func(uint) (bool, error)
	compactor           func(context.Context, uint) (string, string, error)
	sideQuestioner      func(context.Context, uint, string) (string, error)
	goals               Goals
	tasks               Tasks

	mu       sync.Mutex
	lastList map[uint]map[Kind][]string
	cancels  map[uint]cancelRegistration
	nextTurn uint64
}

// Goals is the session-goal surface behind /goal.
type Goals interface {
	Get(sessionID uint) (*store.SessionGoal, error)
	// Set returns the message that starts work and a function that stores the
	// goal in the transaction creating that run. The message is empty, and the
	// goal already stored, when a run is active.
	Set(sessionID uint, condition string) (string, func(*gorm.DB) error, error)
	Clear(sessionID uint) (bool, error)
	Stop(sessionID uint) (bool, error)
}

// Tasks is the background tool call surface behind /tasks.
type Tasks interface {
	List(sessionID uint) ([]store.ToolTask, error)
	Stop(sessionID, taskID uint) error
}

// SetTasks registers the background tool call service before serving.
func (s *Service) SetTasks(tasks Tasks) { s.tasks = tasks }

// SetGoals registers the goal controller before serving.
func (s *Service) SetGoals(goals Goals) { s.goals = goals }

// SetInteractionControls installs owner-routed runtime controls before serving.
func (s *Service) SetInteractionControls(c interaction.Controls) { s.interactionControls = c }

// AutoApprove reports whether permission requests are automatically approved
// for sessionID.
func (s *Service) AutoApprove(sessionID uint) bool {
	return s.interactions != nil && s.interactions.AutoApprove(sessionID)
}

// SetAutoApprove changes whether permission requests for sessionID are
// automatically approved. The policy is persisted with the session, so it
// survives restarts and is shared by every process.
func (s *Service) SetAutoApprove(sessionID uint, enabled bool) error {
	if s.interactions == nil {
		return nil
	}
	return s.interactions.SetAutoApprove(sessionID, enabled)
}

type cancelRegistration struct {
	id     uint64
	cancel context.CancelFunc
}

// SessionTarget identifies the session a command asks its caller to select.
// The command service never changes either session when producing a target.
type SessionTarget struct {
	ID          uint   `json:"id"`
	ProjectName string `json:"project"`
}

// Result is the outcome of a slash command. SessionTarget is set for commands
// that require a transport-specific session switch, such as /switch session.
type Result struct {
	Response string
	// Summary is the summary text produced by /compact.
	Summary          string
	SessionTarget    *SessionTarget
	ReplayedMessages []ReplayedMessage
	Edit             *EditRequest
	// StartText asks the caller to run a turn on the current branch with this
	// text as the user message, in place of showing Response.
	StartText string
	// StartAccept must run in the transaction that creates the StartText run.
	StartAccept func(*gorm.DB) error
}

// EditRequest asks the caller to resend Text from the parent of a previous
// user message, creating a new branch without modifying history.
type EditRequest struct {
	Text         string
	ParentLeafID *uint
}

// ReplayedMessage is transient command output and is never persisted.
type ReplayedMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// MessageID lets transports resend files delivered with an assistant message.
	MessageID uint `json:"-"`
}

// NewService wires the command dispatcher to its dependencies.
func NewService(registries *registry.Store, toolReg *toolkit.Registry, pluginReg *plugin.Registry, sessions *session.Service, notifier *notify.Notifier, db *gorm.DB, projects *project.Service, interactions *interaction.Manager) *Service {
	return &Service{
		registries:          registries,
		toolReg:             toolReg,
		pluginReg:           pluginReg,
		sessions:            sessions,
		notifier:            notifier,
		db:                  db,
		projects:            projects,
		interactions:        interactions,
		interactionControls: interaction.LocalControls(interactions),
		lastList:            map[uint]map[Kind][]string{},
		cancels:             map[uint]cancelRegistration{},
	}
}

// SetRunCanceler registers cancellation for durable, transport-independent
// chat runs. It supplements legacy request-bound cancellation registrations.
func (s *Service) SetRunCanceler(cancel func(uint) error) {
	s.mu.Lock()
	s.runCanceler = cancel
	s.mu.Unlock()
}

// SetSteeringController registers the active-run steering operations used by
// the transport-neutral /steer command.
func (s *Service) SetSteeringController(put func(uint, string, steering.Mode) (steering.Outcome, uint, error), cancel func(uint) (bool, error)) {
	s.mu.Lock()
	s.putSteering = put
	s.cancelSteering = cancel
	s.mu.Unlock()
}

// SetCompactor registers the explicit context compaction used by /compact.
// The callback returns the user-visible outcome and the new summary, if any,
// and must not run while the session has an active turn.
func (s *Service) SetCompactor(compact func(context.Context, uint) (response, summary string, err error)) {
	s.mu.Lock()
	s.compactor = compact
	s.mu.Unlock()
}

// SetSideQuestioner registers the ephemeral answer used by /btw. The
// callback must answer from committed context only and must not persist the
// question, the answer, or any derived state.
func (s *Service) SetSideQuestioner(ask func(context.Context, uint, string) (string, error)) {
	s.mu.Lock()
	s.sideQuestioner = ask
	s.mu.Unlock()
}

func (s *Service) currentRegistry() *registry.Registry {
	return s.registries.Current()
}

// IsCommand reports whether text is a slash command rather than a chat
// message.
func IsCommand(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "/")
}

type commandDefinition struct {
	name string
	help string
}

var commandDefinitions = []commandDefinition{
	{name: "help", help: "show this help"},
	{name: "ping", help: "platform health"},
	{name: "stop", help: "stop the current task"},
	{name: "steer", help: "send an instruction to the running task"},
	{name: "status", help: "session info, context usage, recent warnings"},
	{name: "compact", help: "compact older conversation context now"},
	{name: "goal", help: "keep working until a condition holds; without arguments, show the current goal"},
	{name: "btw", help: "ask an ephemeral side question about the current context; never saved"},
	{name: "tasks", help: "list background tool calls, or stop one"},
	{name: "list", help: "list available options (identity|impression|toolgroup|plugin|concierge|session|job|workflow|project)"},
	{name: "detail", help: "show details of one option"},
	{name: "switch", help: "switch settings, project, or selected session"},
	{name: "activate", help: "enable session capabilities"},
	{name: "deactivate", help: "disable session capabilities"},
	{name: "enable", help: "alias of /activate"},
	{name: "disable", help: "alias of /deactivate"},
	{name: "clear", help: "start a new session with the concierge's default settings; true archives the current one"},
	{name: "new", help: "start a new session with the current settings, in another project, or with another concierge's defaults"},
	{name: "fork", help: "copy this conversation into a new session and switch to it"},
	{name: "cd", help: "return to the previous session (external channels only)"},
	{name: "last", help: "resend recent assistant messages"},
	{name: "replay", help: "resend recent conversation rounds"},
	{name: "edit", help: "edit and resend a previous user message (/edit [n] <text>)"},
	{name: "interact", help: "respond to a pending request or change session automatic approval"},
}

// Names returns every supported slash command without the leading slash.
// External channel adapters use this to register platform command routing.
func Names() []string {
	names := make([]string, 0, len(commandDefinitions))
	for _, definition := range commandDefinitions {
		names = append(names, definition.name)
	}
	return names
}

// RegisterCancel records cancel as the way to interrupt sessionID's
// in-flight turn, so a later /stop can invoke it. Callers must call
// UnregisterCancel once the turn finishes.
func (s *Service) RegisterCancel(sessionID uint, cancel context.CancelFunc) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextTurn++
	s.cancels[sessionID] = cancelRegistration{id: s.nextTurn, cancel: cancel}
	return s.nextTurn
}

// UnregisterCancel removes sessionID's cancel func once its turn is done.
func (s *Service) UnregisterCancel(sessionID uint, registrationID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if registration, ok := s.cancels[sessionID]; ok && registration.id == registrationID {
		delete(s.cancels, sessionID)
	}
}

// Execute parses and runs a slash command, returning its template response.
// The response must never be persisted or fed back into the LLM context.
func (s *Service) Execute(sessionID uint, text string) (string, error) {
	result, err := s.ExecuteResult(sessionID, text)
	return result.Response, err
}

// ExecuteResult parses and runs a slash command with any transport-specific
// intent returned separately from the user-visible response.
func (s *Service) ExecuteResult(sessionID uint, text string) (Result, error) {
	return s.ExecuteResultContext(context.Background(), sessionID, text)
}

// ExecuteResultContext runs a slash command with a context that may report
// and await interactive permission requests.
func (s *Service) ExecuteResultContext(ctx context.Context, sessionID uint, text string) (Result, error) {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return Result{}, fmt.Errorf("command: empty input")
	}
	name := fields[0]
	args := fields[1:]
	var response, summary string
	var target *SessionTarget
	var replayed []ReplayedMessage
	var edit *EditRequest
	var startText string
	var startAccept func(*gorm.DB) error
	var err error

	switch name {
	case "/help":
		response = helpText
	case "/ping":
		response = "pong"
	case "/stop":
		response = s.stop(sessionID)
	case "/steer":
		response, err = s.steer(sessionID, args)
	case "/status":
		response, err = s.status(sessionID)
	case "/compact":
		response, summary, err = s.compact(ctx, sessionID)
	case "/goal":
		response, startText, startAccept, err = s.goal(sessionID, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), name)))
	case "/btw":
		response, err = s.sideQuestion(ctx, sessionID, args)
	case "/tasks":
		response, err = s.backgroundTasks(sessionID, args)
	case "/list":
		response, err = s.list(sessionID, args)
	case "/detail":
		response, err = s.detail(sessionID, args)
	case "/switch":
		response, target, err = s.switchTo(ctx, sessionID, args)
	case "/activate", "/enable":
		response, err = s.setActive(sessionID, args, true)
	case "/deactivate", "/disable":
		response, err = s.setActive(sessionID, args, false)
	case "/clear":
		response, target, err = s.clear(sessionID, args)
	case "/new":
		response, target, err = s.new(sessionID, strings.Join(args, " "))
	case "/fork":
		response, target, err = s.fork(sessionID, args)
	case "/cd":
		response, target, err = s.previous(ctx, args)
	case "/last":
		replayed, err = s.last(sessionID, args)
	case "/replay":
		replayed, err = s.replay(sessionID, args)
	case "/edit":
		edit, err = s.edit(sessionID, args)
	case "/interact":
		response, err = s.interact(sessionID, args)
	default:
		err = fmt.Errorf("command: unknown command %q", name)
	}
	return Result{Response: response, Summary: summary, SessionTarget: target, ReplayedMessages: replayed, Edit: edit, StartText: startText, StartAccept: startAccept}, err
}

func (s *Service) steer(sessionID uint, args []string) (string, error) {
	s.mu.Lock()
	put := s.putSteering
	cancel := s.cancelSteering
	s.mu.Unlock()
	if put == nil || cancel == nil {
		return "", fmt.Errorf("command: steering is unavailable")
	}
	if len(args) == 1 && args[0] == "cancel" {
		cancelled, err := cancel(sessionID)
		if err != nil {
			return "", err
		}
		if !cancelled {
			return "", fmt.Errorf("command: no replaceable steering is pending")
		}
		return "Pending steering cancelled.", nil
	}

	mode := steering.ModeNormal
	if len(args) > 0 && (args[0] == string(steering.ModeNormal) || args[0] == string(steering.ModeAggressive)) {
		mode = steering.Mode(args[0])
		args = args[1:]
	}
	text := strings.TrimSpace(strings.Join(args, " "))
	if text == "" {
		return "", fmt.Errorf("command: usage: /steer [normal|aggressive] <text> | /steer cancel")
	}
	outcome, _, err := put(sessionID, text, mode)
	if err != nil {
		return "", err
	}
	if outcome == steering.OutcomeReplaced {
		return "Steering updated; the previous pending instruction was replaced.", nil
	}
	return "Steering queued.", nil
}

func (s *Service) edit(sessionID uint, args []string) (*EditRequest, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("command: usage: /edit [n] <text>")
	}
	distance := 1
	textStart := 0
	if parsed, err := strconv.Atoi(args[0]); err == nil {
		if parsed < 1 {
			return nil, fmt.Errorf("command: edit distance must be a positive integer")
		}
		distance = parsed
		textStart = 1
	}
	if textStart == len(args) {
		return nil, fmt.Errorf("command: edit text is required")
	}
	if s.sessions == nil {
		return nil, fmt.Errorf("command: sessions are not configured")
	}
	sess, err := s.sessions.Get(sessionID)
	if err != nil {
		return nil, err
	}
	path, err := s.sessions.ActivePath(*sess)
	if err != nil {
		return nil, err
	}
	requestedDistance := distance
	for index := len(path) - 1; index >= 0; index-- {
		if path[index].Role != "user" {
			continue
		}
		distance--
		if distance == 0 {
			return &EditRequest{Text: strings.Join(args[textStart:], " "), ParentLeafID: path[index].ParentMessageID}, nil
		}
	}
	return nil, fmt.Errorf("command: user message %d does not exist on the active branch", requestedDistance)
}

func (s *Service) interact(sessionID uint, args []string) (string, error) {
	if len(args) != 1 {
		return "", errors.New(interactionUsage)
	}
	if s.interactions == nil {
		return "", fmt.Errorf("command: interactions are not configured")
	}
	switch args[0] {
	case interactionAutoApprove:
		if err := s.interactionControls.EnableAutoApprove(sessionID); err != nil {
			return "", err
		}
		return autoApproveEnabledResponse, nil
	case interactionCancelAutoApprove:
		if err := s.interactionControls.SetAutoApprove(sessionID, false); err != nil {
			return "", err
		}
		return autoApproveDisabledResponse, nil
	case interactionApprove, interactionDeny:
	default:
		return "", errors.New(interactionUsage)
	}
	if err := s.interactionControls.RespondPermission(sessionID, 0, args[0] == interactionApprove); err != nil {
		if errors.Is(err, interaction.ErrNoPending) {
			return "", fmt.Errorf("command: no interaction is awaiting a response")
		}
		return "", err
	}
	if args[0] == interactionApprove {
		return "Permission approved. Continuing the task.", nil
	}
	return "Permission denied. The requested operation will not run.", nil
}

var helpText = formatHelp(commandDefinitions)

func formatHelp(definitions []commandDefinition) string {
	var b strings.Builder
	b.WriteString("Available commands:\n")
	for _, definition := range definitions {
		switch definition.name {
		case "list":
			fmt.Fprintf(&b, "/list <kind> - %s\n", definition.help)
		case "detail":
			fmt.Fprintf(&b, "/detail <kind> <id> - %s\n", definition.help)
		case "switch":
			fmt.Fprintf(&b, "/switch <identity|concierge|project> <#id|name> - %s\n", definition.help)
			b.WriteString("/switch session <ordinal|#session-id> - select another session\n")
		case "activate", "deactivate", "enable", "disable":
			fmt.Fprintf(&b, "/%s <impression|toolgroup|plugin> <#id[,#id...]|name[,name...]> - %s\n", definition.name, definition.help)
		case "interact":
			fmt.Fprintf(&b, "/interact <approve|deny|auto-approve|cancel-auto-approve> - %s\n", definition.help)
		case "goal":
			fmt.Fprintf(&b, "/goal [<condition>|clear] - %s\n", definition.help)
		case "btw":
			fmt.Fprintf(&b, "/btw <question> - %s\n", definition.help)
		case "tasks":
			fmt.Fprintf(&b, "/tasks [stop <id>] - %s\n", definition.help)
		case "clear":
			fmt.Fprintf(&b, "/clear [true|false] - %s\n", definition.help)
		case "new":
			fmt.Fprintf(&b, "/new [concierge|project] - %s\n", definition.help)
		case "cd":
			fmt.Fprintf(&b, "/cd [-] - %s\n", definition.help)
		case "last", "replay":
			fmt.Fprintf(&b, "/%s [count] - %s; count defaults to 1\n", definition.name, definition.help)
		default:
			fmt.Fprintf(&b, "/%s - %s\n", definition.name, definition.help)
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// kindDescriptor bundles the per-Kind lookups /list and /detail need, so
// adding a new Kind means adding one table entry instead of extending two
// parallel switch statements. Either func may be nil where that operation
// isn't supported for the Kind (e.g. /detail on a plugin).
type kindDescriptor struct {
	names    func(s *Service, sessionID uint) ([]listItem, error)
	detail   func(s *Service, name string) (any, error)
	validate func(s *Service, name string) error
}

type listItem struct {
	name  string
	label string
	group string
}

func namedItems(names []string) []listItem {
	items := make([]listItem, 0, len(names))
	for _, name := range names {
		items = append(items, listItem{name: name, label: name})
	}
	return items
}

// sortedNames renders a registry map as list items in stable name order.
func sortedNames[T any](values func(*Service) map[string]T) func(*Service, uint) ([]listItem, error) {
	return func(s *Service, _ uint) ([]listItem, error) {
		return namedItems(slices.Sorted(maps.Keys(values(s)))), nil
	}
}

func knownName[T any](kind Kind, values func(*Service) map[string]T) func(*Service, string) error {
	return func(s *Service, name string) error {
		if _, ok := values(s)[name]; !ok {
			return fmt.Errorf("command: unknown %s %q", kind, name)
		}
		return nil
	}
}

var kindDescriptors = map[Kind]kindDescriptor{
	KindIdentity: {
		names:    sortedNames(func(s *Service) map[string]registry.Identity { return s.currentRegistry().Identities }),
		detail:   func(s *Service, name string) (any, error) { return s.currentRegistry().Identities[name], nil },
		validate: knownName(KindIdentity, func(s *Service) map[string]registry.Identity { return s.currentRegistry().Identities }),
	},
	KindImpression: {
		names:    sortedNames(func(s *Service) map[string]registry.Impression { return s.currentRegistry().Impressions }),
		detail:   func(s *Service, name string) (any, error) { return s.currentRegistry().Impressions[name], nil },
		validate: knownName(KindImpression, func(s *Service) map[string]registry.Impression { return s.currentRegistry().Impressions }),
	},
	KindToolGroup: {
		names:    sortedNames(func(s *Service) map[string]registry.ToolGroup { return s.currentRegistry().ToolGroups }),
		detail:   func(s *Service, name string) (any, error) { return s.currentRegistry().ToolGroups[name], nil },
		validate: knownName(KindToolGroup, func(s *Service) map[string]registry.ToolGroup { return s.currentRegistry().ToolGroups }),
	},
	KindPlugin: {
		names: sortedNames(func(s *Service) map[string]bool { return s.pluginReg.KnownNames() }),
		validate: func(s *Service, name string) error {
			if !s.pluginReg.Has(name) {
				return fmt.Errorf("command: unknown plugin %q", name)
			}
			return nil
		},
	},
	KindConcierge: {
		names:    sortedNames(func(s *Service) map[string]registry.Concierge { return s.currentRegistry().Concierges }),
		detail:   func(s *Service, name string) (any, error) { return s.currentRegistry().Concierges[name], nil },
		validate: knownName(KindConcierge, func(s *Service) map[string]registry.Concierge { return s.currentRegistry().Concierges }),
	},
	KindWorkflow: {
		names:    sortedNames(func(s *Service) map[string]registry.Workflow { return s.currentRegistry().Workflows }),
		detail:   func(s *Service, name string) (any, error) { return s.currentRegistry().Workflows[name], nil },
		validate: knownName(KindWorkflow, func(s *Service) map[string]registry.Workflow { return s.currentRegistry().Workflows }),
	},
	KindJob: {
		names:    sortedNames(func(s *Service) map[string]registry.Job { return s.currentRegistry().Jobs }),
		detail:   func(s *Service, name string) (any, error) { return s.currentRegistry().Jobs[name], nil },
		validate: knownName(KindJob, func(s *Service) map[string]registry.Job { return s.currentRegistry().Jobs }),
	},
	KindSession: {
		names: func(s *Service, sessionID uint) ([]listItem, error) {
			var sessions []store.Session
			if err := s.db.Preload("Project").Where("parent_subagent_run_id IS NULL").Order("last_message_time desc, id desc").Limit(maxSessionListItems).Find(&sessions).Error; err != nil {
				return nil, err
			}
			return sessionListItems(sessions, sessionID), nil
		},
		detail: func(s *Service, name string) (any, error) {
			id, err := strconv.Atoi(name)
			if err != nil {
				return nil, fmt.Errorf("command: invalid session id %q", name)
			}
			return s.loadSession(uint(id))
		},
	},
	KindProject: {
		names: func(s *Service, _ uint) ([]listItem, error) {
			projects, err := s.projects.List()
			if err != nil {
				return nil, err
			}
			names := make([]string, 0, len(projects))
			for _, p := range projects {
				names = append(names, p.Name)
			}
			return namedItems(names), nil
		},
		detail: func(s *Service, name string) (any, error) { return s.projects.GetByName(name) },
		validate: func(s *Service, name string) error {
			if _, err := s.projects.GetByName(name); err != nil {
				return fmt.Errorf("command: unknown project %q", name)
			}
			return nil
		},
	},
}

func (s *Service) stop(sessionID uint) string {
	paused := false
	if s.goals != nil {
		// Pause first, so a goal being checked right now starts no new turn.
		var err error
		if paused, err = s.goals.Stop(sessionID); err != nil && s.notifier != nil {
			s.notifier.Warn("command: pause goal for session %d: %v", sessionID, err)
		}
	}
	s.mu.Lock()
	registration, ok := s.cancels[sessionID]
	runCanceler := s.runCanceler
	s.mu.Unlock()
	if ok {
		registration.cancel()
		return "Stopping current task."
	}
	if runCanceler != nil && runCanceler(sessionID) == nil {
		return "Stopping current task."
	}
	if paused {
		return "Goal paused."
	}
	return "Nothing is currently running for this session."
}

func (s *Service) compact(ctx context.Context, sessionID uint) (response, summary string, err error) {
	s.mu.Lock()
	compact := s.compactor
	s.mu.Unlock()
	if compact == nil {
		return "", "", fmt.Errorf("command: context compaction is unavailable")
	}
	return compact(ctx, sessionID)
}

// goal shows, sets or clears the session goal.
func (s *Service) goal(sessionID uint, argument string) (response, startText string, accept func(*gorm.DB) error, err error) {
	if s.goals == nil {
		return "", "", nil, fmt.Errorf("command: goals are unavailable")
	}
	switch argument {
	case "":
		goal, err := s.goals.Get(sessionID)
		if err != nil {
			return "", "", nil, err
		}
		if goal == nil {
			return "No goal is set. Use /goal <condition> to set one.", "", nil, nil
		}
		response = fmt.Sprintf("Goal: %s\nStatus: %s\nTurns: %d", goal.Condition, goal.Status, goal.Turns)
		if goal.Reason != "" {
			response += "\nLast check: " + goal.Reason
		}
		return response, "", nil, nil
	case "clear":
		cleared, err := s.goals.Clear(sessionID)
		if err != nil {
			return "", "", nil, err
		}
		if !cleared {
			return "No goal is set.", "", nil, nil
		}
		return "Goal cleared.", "", nil, nil
	}
	if startText, accept, err = s.goals.Set(sessionID, argument); err != nil {
		return "", "", nil, err
	}
	if startText == "" {
		return "Goal set. It will be checked when the current task ends.", "", nil, nil
	}
	return "", startText, accept, nil
}

const tasksUsage = "command: usage: /tasks [stop <id>]"

// backgroundTasks lists the session's background tool calls or stops one.
func (s *Service) backgroundTasks(sessionID uint, args []string) (string, error) {
	if s.tasks == nil {
		return "", fmt.Errorf("command: background tasks are unavailable")
	}
	if len(args) == 0 {
		tasks, err := s.tasks.List(sessionID)
		if err != nil {
			return "", err
		}
		if len(tasks) == 0 {
			return "This session has no background tasks.", nil
		}
		var b strings.Builder
		b.WriteString("Background tasks:\n")
		for _, task := range tasks {
			end := time.Now()
			if task.FinishedAt != nil {
				end = *task.FinishedAt
			}
			summary := strings.Join(strings.Fields(task.Arguments), " ")
			if len(summary) > maxTaskSummaryBytes {
				summary = transform.TrimUTF8Prefix(summary, maxTaskSummaryBytes) + "…"
			}
			fmt.Fprintf(&b, "#%d %s - %s (%s) %s\n", task.ID, task.Tool, task.Status, end.Sub(task.StartedAt).Round(time.Second), summary)
		}
		return strings.TrimSuffix(b.String(), "\n"), nil
	}
	if len(args) != 2 || args[0] != "stop" {
		return "", errors.New(tasksUsage)
	}
	id, err := strconv.ParseUint(strings.TrimPrefix(args[1], "#"), 10, 32)
	if err != nil || id == 0 {
		return "", errors.New(tasksUsage)
	}
	if err := s.tasks.Stop(sessionID, uint(id)); err != nil {
		return "", err
	}
	return fmt.Sprintf("Stopping background task #%d.", id), nil
}

// sideQuestion answers /btw from the session's committed context. The
// response is transient by contract: callers must not persist it or feed it
// back into later turns. It never registers a cancel callback, so /stop
// still targets the main turn.
func (s *Service) sideQuestion(ctx context.Context, sessionID uint, args []string) (string, error) {
	question := strings.TrimSpace(strings.Join(args, " "))
	if question == "" {
		return "", fmt.Errorf("command: usage: /btw <question>")
	}
	s.mu.Lock()
	ask := s.sideQuestioner
	s.mu.Unlock()
	if ask == nil {
		return "", fmt.Errorf("command: side questions are unavailable")
	}
	return ask(ctx, sessionID, question)
}

func (s *Service) status(sessionID uint) (string, error) {
	sess, err := s.loadSession(sessionID)
	if err != nil {
		return "", err
	}
	settings := sess.Settings.Data()

	activePath, err := s.sessions.ActivePath(*sess)
	if err != nil {
		return "", err
	}
	total := 0
	for _, m := range activePath {
		total += transform.EstimateLength(m.Content)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "session: %d (concierge: %s, archived: %v)\n", sess.ID, sess.SourceConcierge, sess.FlagArchived)
	fmt.Fprintf(&b, "identity: %s\n", settings.Identity)
	fmt.Fprintf(&b, "impressions: %s\n", strings.Join(settings.Impressions, ", "))
	if concierge, ok := s.currentRegistry().Concierges[sess.SourceConcierge]; ok {
		fmt.Fprintf(&b, "available tool_groups: %s\n", strings.Join(concierge.ToolGroups, ", "))
		fmt.Fprintf(&b, "available plugins: %s\n", strings.Join(concierge.Plugins, ", "))
	}
	fmt.Fprintf(&b, "enabled tool_groups: %s\n", strings.Join(settings.ToolGroups, ", "))
	fmt.Fprintf(&b, "enabled plugins: %s\n", strings.Join(settings.Plugins, ", "))
	boundProject, err := s.projects.Get(sess.ProjectID)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "project: %s\n", boundProject.Name)
	fmt.Fprintf(&b, "context usage (estimated units): %d\n", total)
	if sess.CompressionID != nil {
		fmt.Fprintf(&b, "compression: #%d (up to message %d)\n", *sess.CompressionID, *sess.CompressionLastMessageID)
	}

	warnings := s.notifier.Recent()
	if len(warnings) > 0 {
		b.WriteString("\nrecent warnings:\n")
	}
	for _, e := range warnings {
		fmt.Fprintf(&b, "[%s] %s: %s\n", e.Time.Format(time.RFC3339), e.Level, e.Message)
	}

	return b.String(), nil
}

func (s *Service) list(sessionID uint, args []string) (string, error) {
	if len(args) != 1 {
		return "", fmt.Errorf("command: usage: /list <kind>")
	}
	kind := Kind(args[0])
	desc, ok := kindDescriptors[kind]
	if !ok {
		return "", fmt.Errorf("command: unknown kind %q", kind)
	}
	items, err := s.listItems(sessionID, kind, desc)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.name)
	}

	s.mu.Lock()
	if s.lastList[sessionID] == nil {
		s.lastList[sessionID] = map[Kind][]string{}
	}
	s.lastList[sessionID][kind] = names
	s.mu.Unlock()

	return formatList(kind, items), nil
}

func formatList(kind Kind, items []listItem) string {
	var b strings.Builder
	for i, item := range items {
		if kind == KindSession && (i == 0 || item.group != items[i-1].group) {
			fmt.Fprintf(&b, "%s:\n", item.group)
		}
		fmt.Fprintf(&b, "%d. %s\n", i+1, item.label)
	}
	if b.Len() == 0 {
		return fmt.Sprintf("No %s configured.", kind)
	}
	return b.String()
}

func (s *Service) listItems(sessionID uint, kind Kind, desc kindDescriptor) ([]listItem, error) {
	items, err := desc.names(s, sessionID)
	if err != nil {
		return nil, err
	}
	if kind != KindIdentity && kind != KindConcierge && kind != KindProject && kind != KindImpression && kind != KindToolGroup && kind != KindPlugin {
		return items, nil
	}
	sess, err := s.loadSession(sessionID)
	if err != nil {
		return nil, err
	}
	settings := sess.Settings.Data()
	var active []string
	switch kind {
	case KindIdentity:
		active = []string{settings.Identity}
	case KindConcierge:
		active = []string{sess.SourceConcierge}
	case KindProject:
		boundProject, err := s.projects.Get(sess.ProjectID)
		if err != nil {
			return nil, err
		}
		active = []string{boundProject.Name}
	case KindImpression:
		active = settings.Impressions
	case KindToolGroup:
		active = settings.ToolGroups
	case KindPlugin:
		active = settings.Plugins
	}
	return markActiveItems(items, active), nil
}

func (s *Service) detail(sessionID uint, args []string) (string, error) {
	if len(args) != 2 {
		return "", fmt.Errorf("command: usage: /detail <kind> <id>")
	}
	kind := Kind(args[0])
	name, err := s.resolveName(sessionID, kind, args[1])
	if err != nil {
		return "", err
	}

	desc, ok := kindDescriptors[kind]
	if !ok || desc.detail == nil {
		return "", fmt.Errorf("command: /detail does not support kind %q", kind)
	}
	if desc.validate != nil {
		if err := desc.validate(s, name); err != nil {
			return "", err
		}
	}
	v, err := desc.detail(s, name)
	if err != nil {
		return "", err
	}

	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (s *Service) switchTo(ctx context.Context, sessionID uint, args []string) (string, *SessionTarget, error) {
	if len(args) != 2 {
		return "", nil, fmt.Errorf("command: usage: /switch <identity|concierge|project> <#id|name> | /switch session <ordinal|#session-id>")
	}
	kind, target := Kind(args[0]), args[1]

	sess, err := s.loadSession(sessionID)
	if err != nil {
		return "", nil, err
	}
	settings := sess.Settings.Data()

	switch kind {
	case KindIdentity:
		name, err := s.resolveName(sessionID, KindIdentity, target)
		if err != nil {
			return "", nil, err
		}
		if err := validateKindName(s, KindIdentity, name); err != nil {
			return "", nil, err
		}
		settings.Identity = name
		if err := s.db.Model(sess).Updates(map[string]any{
			"settings":         datatypes.NewJSONType(settings),
			"reasoning_effort": s.reasoningEffort(name),
		}).Error; err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("Switched identity to %q.", name), nil, nil

	case KindConcierge:
		name, err := s.resolveName(sessionID, KindConcierge, target)
		if err != nil {
			return "", nil, err
		}
		if err := validateKindName(s, KindConcierge, name); err != nil {
			return "", nil, err
		}
		c := s.currentRegistry().Concierges[name]
		boundProject, err := s.projects.Get(sess.ProjectID)
		if err != nil {
			return "", nil, err
		}
		if !s.projects.IsConciergeAvailable(*boundProject, c.Name) {
			return "", nil, fmt.Errorf("command: concierge %q is not available for project %q", c.Name, boundProject.Name)
		}
		settings = session.SettingsFromConcierge(c)
		if err := s.saveConciergeSettings(sess, c.Name, settings); err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("Switched to concierge %q (identity now %q).", name, c.Identity), nil, nil

	case KindProject:
		name, err := s.resolveName(sessionID, KindProject, target)
		if err != nil {
			return "", nil, err
		}
		boundProject, err := s.projects.GetByName(name)
		if err != nil {
			return "", nil, fmt.Errorf("command: unknown project %q", name)
		}
		if !s.projects.IsConciergeAvailable(*boundProject, sess.SourceConcierge) {
			concierge, ok := firstAvailableConcierge(*boundProject, s.currentRegistry().Concierges)
			if !ok || !interaction.HasReporter(ctx) {
				return "", nil, fmt.Errorf("command: concierge %q is not available for project %q", sess.SourceConcierge, name)
			}
			title := fmt.Sprintf("Concierge %q is unavailable for project %q.", sess.SourceConcierge, name)
			details := fmt.Sprintf("Switch Concierge to %q and continue switching the project?", concierge.Name)
			if err := s.interactions.RequestPermission(ctx, sessionID, title, details); err != nil {
				return "", nil, fmt.Errorf("command: switch project: %w", err)
			}
			settings := session.SettingsFromConcierge(concierge)
			if err := s.db.Model(sess).Updates(map[string]any{
				"source_concierge": concierge.Name,
				"settings":         datatypes.NewJSONType(settings),
				"reasoning_effort": s.reasoningEffort(concierge.Identity),
				"project_id":       boundProject.ID,
			}).Error; err != nil {
				return "", nil, fmt.Errorf("command: switch project: %w", err)
			}
			return fmt.Sprintf("Switched to concierge %q (identity now %q) and project %q.", concierge.Name, concierge.Identity, name), nil, nil
		}
		if err := s.db.Model(sess).Update("project_id", boundProject.ID).Error; err != nil {
			return "", nil, fmt.Errorf("command: switch project: %w", err)
		}
		return fmt.Sprintf("Switched project to %q.", name), nil, nil

	case KindSession:
		targetID, err := s.resolveSessionID(sessionID, target)
		if err != nil {
			return "", nil, err
		}
		targetSession, err := s.loadSession(targetID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil, fmt.Errorf("command: session %d not found", targetID)
		}
		if err != nil {
			return "", nil, err
		}
		return s.selectSession(targetSession)

	default:
		return "", nil, fmt.Errorf("command: /switch does not support kind %q", kind)
	}
}

func firstAvailableConcierge(project store.Project, concierges map[string]registry.Concierge) (registry.Concierge, bool) {
	for _, name := range project.AvailableConciergeList {
		if concierge, ok := concierges[name]; ok {
			return concierge, true
		}
	}
	return registry.Concierge{}, false
}

func (s *Service) setActive(sessionID uint, args []string, active bool) (string, error) {
	usage := errors.New("command: usage: /activate|/deactivate <impression|toolgroup|plugin> <id[,id...]>")
	if len(args) < 2 {
		return "", usage
	}
	kind := Kind(args[0])

	var names []string
	for id := range strings.SplitSeq(strings.Join(args[1:], " "), ",") {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		name, err := s.resolveName(sessionID, kind, id)
		if err != nil {
			return "", err
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return "", usage
	}
	for _, name := range names {
		if err := validateKindName(s, kind, name); err != nil {
			return "", err
		}
	}

	sess, err := s.loadSession(sessionID)
	if err != nil {
		return "", err
	}
	settings := sess.Settings.Data()
	concierge, ok := s.currentRegistry().Concierges[sess.SourceConcierge]
	if !ok {
		return "", fmt.Errorf("command: source concierge %q no longer exists", sess.SourceConcierge)
	}

	var target *[]string
	switch kind {
	case KindImpression:
		target = &settings.Impressions
	case KindToolGroup:
		if active {
			if unavailable := firstUnavailable(names, concierge.ToolGroups); unavailable != "" {
				return "", fmt.Errorf("command: tool group %q is not available for concierge %q", unavailable, concierge.Name)
			}
		}
		target = &settings.ToolGroups
	case KindPlugin:
		if active {
			if unavailable := firstUnavailable(names, concierge.Plugins); unavailable != "" {
				return "", fmt.Errorf("command: plugin %q is not available for concierge %q", unavailable, concierge.Name)
			}
		}
		if !active {
			for _, name := range names {
				if s.pluginReg.IsFixed(name) {
					return "", fmt.Errorf("command: plugin %q is fixed and cannot be deactivated", name)
				}
			}
		}
		target = &settings.Plugins
	default:
		return "", fmt.Errorf("command: /activate and /deactivate do not support kind %q", kind)
	}

	if active {
		*target = unionAppend(*target, names)
	} else {
		*target = removeAll(*target, names)
	}

	if err := s.saveSettings(sess, settings); err != nil {
		return "", err
	}
	verb := "Activated"
	if !active {
		verb = "Deactivated"
	}
	return fmt.Sprintf("%s %s: %s.", verb, kind, strings.Join(names, ", ")), nil
}

func firstUnavailable(names, available []string) string {
	allowed := make(map[string]struct{}, len(available))
	for _, name := range available {
		allowed[name] = struct{}{}
	}
	for _, name := range names {
		if _, ok := allowed[name]; !ok {
			return name
		}
	}
	return ""
}

func parseArchiveArgument(commandName string, args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	if len(args) != 1 || (args[0] != "true" && args[0] != "false") {
		return false, fmt.Errorf("command: usage: /%s [true|false]", commandName)
	}
	return args[0] == "true", nil
}

// clear starts a session with the current defaults of the source Concierge.
func (s *Service) clear(sessionID uint, args []string) (string, *SessionTarget, error) {
	archive, err := parseArchiveArgument("clear", args)
	if err != nil {
		return "", nil, err
	}
	sess, err := s.loadSession(sessionID)
	if err != nil {
		return "", nil, err
	}
	concierge, ok := s.currentRegistry().Concierges[sess.SourceConcierge]
	if !ok {
		return "", nil, fmt.Errorf("command: source concierge %q no longer exists; use /new to keep the current settings or /new <concierge> to choose another", sess.SourceConcierge)
	}
	return s.replaceSession(sess.ID, s.sessionWithDefaults(concierge, sess.ProjectID), archive)
}

// new starts a session that keeps the current settings, or uses the defaults
// of the Concierge ref names. A ref naming a Project selects that Project.
func (s *Service) new(sessionID uint, ref string) (string, *SessionTarget, error) {
	sess, err := s.loadSession(sessionID)
	if err != nil {
		return "", nil, err
	}
	next := store.Session{
		ProjectID:       sess.ProjectID,
		SourceConcierge: sess.SourceConcierge,
		Settings:        sess.Settings,
		ReasoningEffort: sess.ReasoningEffort,
		EnableWebSearch: sess.EnableWebSearch,
	}
	if ref != "" {
		concierge, boundProject, err := s.resolveNewTarget(sessionID, ref)
		if err != nil {
			return "", nil, err
		}
		if concierge != nil {
			if boundProject, err = s.projects.Get(sess.ProjectID); err != nil {
				return "", nil, err
			}
			next = s.sessionWithDefaults(*concierge, sess.ProjectID)
		}
		next.ProjectID = boundProject.ID
		if !s.projects.IsConciergeAvailable(*boundProject, next.SourceConcierge) {
			available := "none"
			if len(boundProject.AvailableConciergeList) > 0 {
				available = strings.Join(boundProject.AvailableConciergeList, ", ")
			}
			return "", nil, fmt.Errorf("command: concierge %q is not available for project %q; available: %s", next.SourceConcierge, boundProject.Name, available)
		}
	}
	return s.replaceSession(sess.ID, next, false)
}

// resolveNewTarget finds the Concierge ref names or, when there is none, the
// Project. Exactly one of the results is set on success.
func (s *Service) resolveNewTarget(sessionID uint, ref string) (*registry.Concierge, *store.Project, error) {
	conciergeRef, projectRef := ref, ref
	if strings.HasPrefix(ref, "#") {
		// A reference to a list that was not shown resolves to no name.
		conciergeRef, _ = s.resolveName(sessionID, KindConcierge, ref)
		projectRef, _ = s.resolveName(sessionID, KindProject, ref)
		if conciergeRef == "" && projectRef == "" {
			return nil, nil, fmt.Errorf("command: %s is not in a list; run /list concierge or /list project first", ref)
		}
	}

	concierges := s.currentRegistry().Concierges
	names := slices.Sorted(maps.Keys(concierges))
	name, err := matchName(KindConcierge, conciergeRef, names, func(name string) string { return name })
	if err == nil && name == "" {
		name, err = matchName(KindConcierge, conciergeRef, names, func(name string) string { return concierges[name].Nickname })
	}
	if err != nil {
		return nil, nil, err
	}
	if name != "" {
		concierge := concierges[name]
		return &concierge, nil, nil
	}

	projects, err := s.projects.List()
	if err != nil {
		return nil, nil, err
	}
	names = make([]string, 0, len(projects))
	for _, p := range projects {
		names = append(names, p.Name)
	}
	if name, err = matchName(KindProject, projectRef, names, func(name string) string { return name }); err != nil {
		return nil, nil, err
	}
	if name == "" {
		if ref == "true" || ref == "false" {
			return nil, nil, fmt.Errorf("command: /new no longer takes an archive argument; use /clear %s", ref)
		}
		return nil, nil, fmt.Errorf("command: no concierge or project is named %q", ref)
	}
	return nil, &projects[slices.Index(names, name)], nil
}

// matchName returns the name whose label equals ref, ignoring case unless one
// matches exactly. It returns "" when none does.
func matchName(kind Kind, ref string, names []string, label func(string) string) (string, error) {
	if ref == "" {
		return "", nil
	}
	var exact, folded []string
	for _, name := range names {
		if label(name) == ref {
			exact = append(exact, name)
		}
		if strings.EqualFold(label(name), ref) {
			folded = append(folded, name)
		}
	}
	matches := folded
	if len(exact) > 0 {
		matches = exact
	}
	switch len(matches) {
	case 0:
		return "", nil
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("command: %q matches more than one %s: %s", ref, kind, strings.Join(matches, ", "))
	}
}

// sessionWithDefaults returns an unsaved session with concierge's defaults.
func (s *Service) sessionWithDefaults(concierge registry.Concierge, projectID uint) store.Session {
	enableWebSearch := true
	return store.Session{
		ProjectID:       projectID,
		SourceConcierge: concierge.Name,
		Settings:        datatypes.NewJSONType(session.SettingsFromConcierge(concierge)),
		ReasoningEffort: s.reasoningEffort(concierge.Identity),
		EnableWebSearch: &enableWebSearch,
	}
}

// reasoningEffort returns the default of the named identity.
func (s *Service) reasoningEffort(identity string) string {
	return s.currentRegistry().Identities[identity].ReasoningEffort
}

func (s *Service) replaceSession(sessionID uint, next store.Session, archive bool) (string, *SessionTarget, error) {
	created, err := s.sessions.Replace(sessionID, next, archive)
	if err != nil {
		return "", nil, err
	}
	s.forgetSession(sessionID)
	return s.selectSession(created)
}

// fork copies the active branch into a new session and selects it.
func (s *Service) fork(sessionID uint, args []string) (string, *SessionTarget, error) {
	if len(args) != 0 {
		return "", nil, errors.New("command: usage: /fork")
	}
	created, err := s.sessions.ForkLatest(sessionID)
	if errors.Is(err, session.ErrNothingToFork) {
		return "", nil, errors.New("command: nothing to fork: this session has no completed reply yet")
	}
	if err != nil {
		return "", nil, err
	}
	return s.selectSession(created)
}

type previousSessionKey struct{}

// WithPreviousSession tells /cd which session the chat showed before the
// current one. Zero means there is none. Without it /cd is unavailable.
func WithPreviousSession(ctx context.Context, sessionID uint) context.Context {
	return context.WithValue(ctx, previousSessionKey{}, sessionID)
}

// previous selects the session the chat showed before the current one.
func (s *Service) previous(ctx context.Context, args []string) (string, *SessionTarget, error) {
	if len(args) > 1 || len(args) == 1 && args[0] != "-" {
		return "", nil, errors.New("command: usage: /cd [-]")
	}
	id, ok := ctx.Value(previousSessionKey{}).(uint)
	if !ok {
		return "", nil, errors.New("command: /cd is only available in external channels")
	}
	if id == 0 {
		return "", nil, errors.New("command: there is no previous session to return to")
	}
	sess, err := s.loadSession(id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil, errors.New("command: the previous session no longer exists")
	}
	if err != nil {
		return "", nil, err
	}
	return s.selectSession(sess)
}

// selectSession returns the target for sess with its status as the response.
func (s *Service) selectSession(sess *store.Session) (string, *SessionTarget, error) {
	target, err := s.sessionTarget(sess)
	if err != nil {
		return "", nil, err
	}
	response, err := s.status(sess.ID)
	if err != nil {
		// The session is usable, so a failed report must not block the switch.
		response = fmt.Sprintf("Switched to session #%d.", sess.ID)
	}
	return response, target, nil
}

func parseHistoryCount(commandName string, args []string) (int, error) {
	if len(args) == 0 {
		return 1, nil
	}
	if len(args) != 1 {
		return 0, fmt.Errorf("command: usage: /%s [count]", commandName)
	}
	count, err := strconv.Atoi(args[0])
	if err != nil || count < 1 || count > maxHistoryRounds {
		return 0, fmt.Errorf("command: %s count must be between 1 and %d", commandName, maxHistoryRounds)
	}
	return count, nil
}

func (s *Service) last(sessionID uint, args []string) ([]ReplayedMessage, error) {
	count, err := parseHistoryCount("last", args)
	if err != nil {
		return nil, err
	}
	path, err := s.activePath(sessionID)
	if err != nil {
		return nil, err
	}
	messages := make([]ReplayedMessage, 0, count)
	for index := len(path) - 1; index >= 0 && len(messages) < count; index-- {
		if path[index].Role == "assistant" && s.replayable(path[index]) {
			messages = append(messages, ReplayedMessage{Role: "assistant", Content: path[index].Content, MessageID: path[index].ID})
		}
	}
	reverseReplayed(messages)
	return messages, nil
}

func (s *Service) replay(sessionID uint, args []string) ([]ReplayedMessage, error) {
	count, err := parseHistoryCount("replay", args)
	if err != nil {
		return nil, err
	}
	path, err := s.activePath(sessionID)
	if err != nil {
		return nil, err
	}
	start := len(path)
	users := 0
	for start > 0 {
		start--
		if path[start].Role == "user" {
			users++
			if users == count {
				break
			}
		}
	}
	messages := make([]ReplayedMessage, 0, len(path)-start)
	for _, message := range path[start:] {
		if message.Role == "user" && message.Content != "" {
			messages = append(messages, ReplayedMessage{Role: message.Role, Content: message.Content})
		} else if message.Role == "assistant" && s.replayable(message) {
			messages = append(messages, ReplayedMessage{Role: message.Role, Content: message.Content, MessageID: message.ID})
		}
	}
	return messages, nil
}

// replayable reports whether an assistant message has text or delivered files.
func (s *Service) replayable(message store.ChatMessage) bool {
	if message.Content != "" {
		return true
	}
	attachments, err := s.sessions.MessageAttachments(message.ID)
	if err != nil {
		return false
	}
	for _, attachment := range attachments {
		if attachment.Kind == store.MessageAttachmentAssistantDelivery {
			return true
		}
	}
	return false
}

func (s *Service) activePath(sessionID uint) ([]store.ChatMessage, error) {
	sess, err := s.loadSession(sessionID)
	if err != nil {
		return nil, err
	}
	return s.sessions.ActivePath(*sess)
}

func reverseReplayed(messages []ReplayedMessage) {
	for left, right := 0, len(messages)-1; left < right; left, right = left+1, right-1 {
		messages[left], messages[right] = messages[right], messages[left]
	}
}

func (s *Service) loadSession(id uint) (*store.Session, error) {
	var sess store.Session
	if err := s.db.First(&sess, id).Error; err != nil {
		return nil, fmt.Errorf("command: load session %d: %w", id, err)
	}
	return &sess, nil
}

func (s *Service) saveSettings(sess *store.Session, settings store.SessionSettings) error {
	return s.db.Model(sess).Update("settings", datatypes.NewJSONType(settings)).Error
}

func (s *Service) saveConciergeSettings(sess *store.Session, concierge string, settings store.SessionSettings) error {
	return s.db.Model(sess).Updates(map[string]any{
		"source_concierge": concierge,
		"settings":         datatypes.NewJSONType(settings),
		"reasoning_effort": s.reasoningEffort(settings.Identity),
	}).Error
}

func (s *Service) resolveSessionID(sessionID uint, ref string) (uint, error) {
	if strings.HasPrefix(ref, "#") {
		parsed, err := strconv.ParseUint(strings.TrimPrefix(ref, "#"), 10, 64)
		if err != nil || parsed == 0 {
			return 0, fmt.Errorf("command: invalid session id %q", ref)
		}
		return uint(parsed), nil
	}
	ordinal, err := strconv.Atoi(ref)
	if err != nil || ordinal < 1 {
		return 0, fmt.Errorf("command: session selection %q must be a list ordinal or #session-id", ref)
	}
	s.mu.Lock()
	names := s.lastList[sessionID][KindSession]
	s.mu.Unlock()
	if ordinal > len(names) {
		return 0, fmt.Errorf("command: session ordinal %d out of range; run /list session first", ordinal)
	}
	parsed, err := strconv.ParseUint(names[ordinal-1], 10, 64)
	if err != nil || parsed == 0 {
		return 0, fmt.Errorf("command: invalid session list entry %q", names[ordinal-1])
	}
	return uint(parsed), nil
}

func (s *Service) sessionTarget(sess *store.Session) (*SessionTarget, error) {
	project, err := s.projects.Get(sess.ProjectID)
	if err != nil {
		return nil, err
	}
	return &SessionTarget{ID: sess.ID, ProjectName: project.Name}, nil
}

func (s *Service) resolveName(sessionID uint, kind Kind, ref string) (string, error) {
	explicit := strings.HasPrefix(ref, "#")
	id, err := strconv.Atoi(strings.TrimPrefix(ref, "#"))
	if err != nil {
		if explicit {
			return "", fmt.Errorf("command: invalid list reference %q", ref)
		}
		return ref, nil
	}
	s.mu.Lock()
	names := s.lastList[sessionID][kind]
	s.mu.Unlock()
	if id >= 1 && id <= len(names) {
		return names[id-1], nil
	}
	if explicit {
		return "", fmt.Errorf("command: id %d out of range; run /list %s first", id, kind)
	}
	return ref, nil
}

func validateKindName(s *Service, kind Kind, name string) error {
	desc, ok := kindDescriptors[kind]
	if !ok || desc.validate == nil {
		return fmt.Errorf("command: unknown kind %q", kind)
	}
	return desc.validate(s, name)
}

func (s *Service) forgetSession(sessionID uint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.lastList, sessionID)
}

func sessionListItems(sessions []store.Session, currentSessionID uint) []listItem {
	items := make([]listItem, 0, len(sessions))
	grouped := make(map[uint][]store.Session)
	projectOrder := make([]uint, 0)
	for _, sess := range sessions {
		if _, ok := grouped[sess.ProjectID]; !ok {
			projectOrder = append(projectOrder, sess.ProjectID)
		}
		grouped[sess.ProjectID] = append(grouped[sess.ProjectID], sess)
	}
	for _, projectID := range projectOrder {
		for _, sess := range grouped[projectID] {
			name := strconv.Itoa(int(sess.ID))
			label := fmt.Sprintf("Session #%s", name)
			if title := strings.TrimSpace(sess.Title); title != "" {
				label = fmt.Sprintf("%s (#%s)", title, name)
			}
			if sess.ID == currentSessionID {
				label = "* " + label
			}
			items = append(items, listItem{name: name, label: label, group: sess.Project.Name})
		}
	}
	return items
}

func markActiveItems(items []listItem, active []string) []listItem {
	activeSet := make(map[string]struct{}, len(active))
	for _, name := range active {
		activeSet[name] = struct{}{}
	}
	for i := range items {
		if _, ok := activeSet[items[i].name]; ok {
			items[i].label = "* " + items[i].label
		}
	}
	return items
}

func unionAppend(existing, add []string) []string {
	set := map[string]bool{}
	for _, v := range existing {
		set[v] = true
	}
	out := append([]string(nil), existing...)
	for _, v := range add {
		if !set[v] {
			out = append(out, v)
			set[v] = true
		}
	}
	return out
}

func removeAll(existing, remove []string) []string {
	drop := map[string]bool{}
	for _, v := range remove {
		drop[v] = true
	}
	var out []string
	for _, v := range existing {
		if !drop[v] {
			out = append(out, v)
		}
	}
	return out
}

// HelpText returns the static /help listing so clients can show the command
// list without a session.
func HelpText() string { return helpText }
