// Package store defines the GORM-backed runtime data models (session, chat
// history, compression) and their Postgres migration. No raw SQL is used
// anywhere; AutoMigrate is the only schema management mechanism.
package store

import (
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/datatypes"
)

const DefaultProjectName = "default-workspace"

const (
	MessageStatusComplete   = "complete"
	MessageStatusIncomplete = "incomplete"

	MessageAttachmentAssistantDelivery = "assistant_delivery"
	MessageAttachmentUserUpload        = "user_upload"
	MessageAttachmentVisualInput       = "visual_input"
)

// ChatRunStatus is the durable lifecycle state of a background chat turn.
type ChatRunStatus string

const (
	ChatRunPending     ChatRunStatus = "pending"
	ChatRunRunning     ChatRunStatus = "running"
	ChatRunCancelling  ChatRunStatus = "cancelling"
	ChatRunSucceeded   ChatRunStatus = "succeeded"
	ChatRunFailed      ChatRunStatus = "failed"
	ChatRunCancelled   ChatRunStatus = "cancelled"
	ChatRunInterrupted ChatRunStatus = "interrupted"
)

// IsTerminal reports whether a chat run can no longer receive progress.
func (s ChatRunStatus) IsTerminal() bool {
	return s == ChatRunSucceeded || s == ChatRunFailed || s == ChatRunCancelled || s == ChatRunInterrupted
}

// ChatRunKind identifies the pipeline entry point being executed.
type ChatRunKind string

const (
	ChatRunMessage        ChatRunKind = "message"
	ChatRunRegenerate     ChatRunKind = "regenerate"
	ChatRunContinue       ChatRunKind = "continue"
	ChatRunSubagentResume ChatRunKind = "subagent_resume"
	ChatRunSummarize      ChatRunKind = "summarize"
	ChatRunGoalContinue   ChatRunKind = "goal_continue"
)

// ChatRunSnapshot is the terminal aggregate retained for quick inspection.
type ChatRunSnapshot struct {
	Sequence         uint64         `json:"sequence"`
	Content          string         `json:"content"`
	ReasoningContent string         `json:"reasoning_content"`
	ToolCalls        datatypes.JSON `json:"tool_calls"`
	Interaction      datatypes.JSON `json:"interaction"`
	SessionUpdate    datatypes.JSON `json:"session_update"`
}

// ChatRunEvent is one durable progress update. Its sequence is monotonically
// increasing within a run and permits exact replay after a reconnect.
type ChatRunEvent struct {
	ID        uint           `gorm:"primaryKey;autoIncrement"`
	RunID     uint           `gorm:"not null;index:idx_chat_run_events_sequence,unique,priority:1"`
	Sequence  uint64         `gorm:"not null;index:idx_chat_run_events_sequence,unique,priority:2"`
	Type      string         `gorm:"size:32;not null"`
	Payload   datatypes.JSON `gorm:"type:jsonb;not null"`
	CreatedAt time.Time
}

// ChatRun represents one durable, background chat generation. A partial
// unique index permits at most one pending/running run for each session.
type ChatRun struct {
	ID        uint `gorm:"primaryKey;autoIncrement"`
	SessionID uint `gorm:"not null;index:idx_chat_runs_active_session,unique,where:status = 'pending' OR status = 'running' OR status = 'cancelling';index"`
	ProjectID uint `gorm:"not null;index"`
	// OwnerInstance is the APIInstance executing this run.
	OwnerInstance string        `gorm:"size:64;index"`
	SubagentRunID *uint         `gorm:"uniqueIndex"`
	Kind          ChatRunKind   `gorm:"size:32;not null"`
	Status        ChatRunStatus `gorm:"size:32;not null;index"`

	// Request stores immutable normalized turn input/options for diagnosis.
	Request  datatypes.JSONType[map[string]any]  `gorm:"type:jsonb"`
	Snapshot datatypes.JSONType[ChatRunSnapshot] `gorm:"type:jsonb"`
	Result   datatypes.JSON                      `gorm:"type:jsonb"`

	InputMessageID *uint
	FinalMessageID *uint
	Error          string `gorm:"type:text"`
	StartedAt      *time.Time
	FinishedAt     *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// Terminal implements runctrl.TerminalRow.
func (r ChatRun) Terminal() bool { return r.Status.IsTerminal() }

// SubagentMode selects how a child agent's initial conversation is built.
type SubagentMode string

const (
	SubagentModeSpawn SubagentMode = "spawn"
	SubagentModeFork  SubagentMode = "fork"
)

// SubagentSchedule selects whether the caller waits for the child result.
type SubagentSchedule string

const (
	SubagentScheduleBackground SubagentSchedule = "background"
	SubagentScheduleForeground SubagentSchedule = "foreground"
)

// SubagentCategory describes the nature of work delegated to a child agent.
type SubagentCategory string

const (
	SubagentCategoryCoding     SubagentCategory = "coding"
	SubagentCategoryOperations SubagentCategory = "operations"
	SubagentCategoryResearch   SubagentCategory = "research"
	SubagentCategoryBackground SubagentCategory = "background"
	SubagentCategoryGeneral    SubagentCategory = "general"
)

func (c SubagentCategory) Valid() bool {
	switch c {
	case SubagentCategoryCoding, SubagentCategoryOperations, SubagentCategoryResearch, SubagentCategoryBackground, SubagentCategoryGeneral:
		return true
	default:
		return false
	}
}

func SubagentCategories() []SubagentCategory {
	return []SubagentCategory{
		SubagentCategoryCoding,
		SubagentCategoryOperations,
		SubagentCategoryResearch,
		SubagentCategoryBackground,
		SubagentCategoryGeneral,
	}
}

// SubagentRunStatus is the durable lifecycle state of a delegated agent run.
type SubagentRunStatus string

const (
	SubagentRunPending     SubagentRunStatus = "pending"
	SubagentRunRunning     SubagentRunStatus = "running"
	SubagentRunSucceeded   SubagentRunStatus = "succeeded"
	SubagentRunFailed      SubagentRunStatus = "failed"
	SubagentRunCancelled   SubagentRunStatus = "cancelled"
	SubagentRunInterrupted SubagentRunStatus = "interrupted"
)

func (s SubagentRunStatus) IsTerminal() bool {
	return s == SubagentRunSucceeded || s == SubagentRunFailed || s == SubagentRunCancelled || s == SubagentRunInterrupted
}

// SubagentRun represents one child-agent execution. Multiple background runs
// may be active for the same parent session.
type SubagentRun struct {
	ID              uint  `gorm:"primaryKey;autoIncrement"`
	ParentSessionID uint  `gorm:"not null;index:idx_subagent_parent_status,priority:1;index"`
	ParentRunID     *uint `gorm:"index"`
	ParentChatRunID *uint `gorm:"index"`
	ChildSessionID  *uint `gorm:"index"`
	ProjectID       uint  `gorm:"not null;index"`
	// OwnerInstance is the APIInstance executing this run.
	OwnerInstance string            `gorm:"size:64;index"`
	Mode          SubagentMode      `gorm:"size:16;not null"`
	Schedule      SubagentSchedule  `gorm:"size:16;not null"`
	Status        SubagentRunStatus `gorm:"size:32;not null;index:idx_subagent_parent_status,priority:2;index"`
	Category      SubagentCategory  `gorm:"size:32;not null;default:general"`
	Label         string            `gorm:"size:255;not null"`
	Prompt        string            `gorm:"type:text;not null"`
	Seed          datatypes.JSON    `gorm:"type:jsonb" json:"-"`
	Result        string            `gorm:"type:text"`
	Error         string            `gorm:"type:text"`
	StartedAt     *time.Time
	FinishedAt    *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Terminal implements runctrl.TerminalRow.
func (r SubagentRun) Terminal() bool { return r.Status.IsTerminal() }

// SubagentEvent is a durable parent-facing completion notification. Delivery
// is acknowledged only after steer, await, or next-turn context consumes it.
type SubagentEvent struct {
	ID              uint           `gorm:"primaryKey;autoIncrement"`
	RunID           uint           `gorm:"not null;uniqueIndex"`
	ParentSessionID uint           `gorm:"not null;index:idx_subagent_events_pending,priority:1"`
	Payload         datatypes.JSON `gorm:"type:jsonb;not null"`
	ClaimedAt       *time.Time     `gorm:"index"`
	ConsumedAt      *time.Time     `gorm:"index:idx_subagent_events_pending,priority:2"`
	CreatedAt       time.Time
}

// ToolTaskStatus is the durable lifecycle state of a background tool call.
type ToolTaskStatus string

const (
	ToolTaskRunning     ToolTaskStatus = "running"
	ToolTaskSucceeded   ToolTaskStatus = "succeeded"
	ToolTaskFailed      ToolTaskStatus = "failed"
	ToolTaskCancelled   ToolTaskStatus = "cancelled"
	ToolTaskInterrupted ToolTaskStatus = "interrupted"
	// ToolTaskAwaitingInput ends a task whose process still runs but needs
	// input, which the model supplies with a new call.
	ToolTaskAwaitingInput ToolTaskStatus = "awaiting_input"
)

// ToolTask is one tool call running, or having run, in the background.
type ToolTask struct {
	ID        uint  `gorm:"primaryKey;autoIncrement"`
	SessionID uint  `gorm:"not null;index:idx_tool_tasks_session_status,priority:1"`
	ChatRunID *uint `gorm:"index"`
	// OwnerInstance is the APIInstance executing this task.
	OwnerInstance string         `gorm:"size:64;index"`
	Status        ToolTaskStatus `gorm:"size:32;not null;index:idx_tool_tasks_session_status,priority:2;index"`
	// CancelRequested asks the owning process to stop the task.
	CancelRequested bool   `gorm:"not null;default:false"`
	ToolCallID      string `gorm:"size:255"`
	Tool            string `gorm:"size:255;not null"`
	Arguments       string `gorm:"type:text"`
	// Detail is a fact the tool reported early, such as a resumable id.
	Detail string `gorm:"type:text"`
	// Output is the tail of the output streamed so far.
	Output string `gorm:"type:text"`
	// Result is what the tool returned.
	Result     string `gorm:"type:text"`
	StartedAt  time.Time
	FinishedAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time

	// NoticeID is the ToolEvent claimed for whoever reads the result, or zero.
	NoticeID uint `gorm:"-"`
}

// Terminal reports whether the task has ended.
func (t ToolTask) Terminal() bool { return t.Status != ToolTaskRunning }

// Kinds of ToolEvent. Late completions predate the column and leave it empty.
const (
	ToolEventLate = ""
	ToolEventTask = "task"
	// ToolEventTaskCancelled is a ToolEventTask for a stopped task. It joins
	// the session's next turn but does not start one, since a user who
	// cancelled a turn does not want another.
	ToolEventTaskCancelled = "task_cancelled"
)

// ToolEvent is a durable session-facing notice that a tool call has finished
// after its turn moved on: one abandoned by a force steer, or a background
// ToolTask. It is delivered like SubagentEvent.
type ToolEvent struct {
	ID        uint   `gorm:"primaryKey;autoIncrement"`
	SessionID uint   `gorm:"not null;index:idx_tool_events_pending,priority:1"`
	Kind      string `gorm:"size:16;not null;default:''"`
	// TaskID is the ToolTask of a task event.
	TaskID     *uint          `gorm:"uniqueIndex"`
	Payload    datatypes.JSON `gorm:"type:jsonb;not null"`
	ClaimedAt  *time.Time     `gorm:"index"`
	ConsumedAt *time.Time     `gorm:"index:idx_tool_events_pending,priority:2"`
	CreatedAt  time.Time
}

// SessionSettings is the mutable, per-session snapshot of which identity,
// impressions, tool groups and plugins are active. It starts as a copy of
// the source Concierge and may diverge from it over the session's lifetime.
type SessionSettings struct {
	Identity    string   `json:"identity"`
	Impressions []string `json:"impressions"`
	ToolGroups  []string `json:"tool_groups"`
	Plugins     []string `json:"plugins"`

	// Project is retained only to migrate legacy sessions to Session.ProjectID.
	Project string `json:"project"`
}

// Session is a real, addressable conversation.
type Session struct {
	ID                  uint    `gorm:"primaryKey;autoIncrement"`
	ProjectID           uint    `gorm:"not null;index"`
	Project             Project `gorm:"foreignKey:ProjectID;constraint:OnUpdate:CASCADE,OnDelete:RESTRICT;"`
	ParentSubagentRunID *uint   `gorm:"index"`

	// SourceConcierge is the active Concierge used to derive session settings
	// and validate project availability.
	SourceConcierge string `gorm:"size:255"`

	// Settings is the live, mutable configuration for this session.
	Settings datatypes.JSONType[SessionSettings] `gorm:"type:jsonb"`

	// ReasoningEffort is this session's persisted thinking mode
	// (none/low/high/max), initialized from the identity at creation and
	// updated whenever the user changes the composer control. Empty is
	// backward compatible with legacy sessions, treated as the identity
	// default by clients.
	ReasoningEffort string `gorm:"size:32"`

	// EnableWebSearch persists whether the web_search/web_fetch tools stay
	// enabled for this session. Nil means "not yet set" and is treated as
	// enabled by clients, keeping legacy sessions backward compatible.
	EnableWebSearch *bool

	// Title and Summary are maintained by the session-summary Plugin
	// (title <=20 chars, summary <=300 chars per design doc); both are
	// empty until that plugin has run at least once.
	Title   string `gorm:"size:64"`
	Summary string `gorm:"size:1024"`

	// ActiveLeafMessageID points at the tip of the currently active
	// branch in ChatMessage; nil for a session with no messages yet.
	ActiveLeafMessageID *uint

	// CompressionID references the most recently applicable Compression
	// row for this session, if any.
	CompressionID *uint
	// CompressionLastMessageID is the ChatMessage id up to which
	// CompressionID's compression covers.
	CompressionLastMessageID *uint

	FlagArchived bool  `gorm:"default:false"`
	FlagPinned   uint8 `gorm:"default:0"`

	// AutoApprove persists the session's "allow all" permission policy so
	// it survives restarts and is shared by every instance.
	AutoApprove bool `gorm:"not null;default:false"`

	// LastMessageTime is the activity time of the current active message
	// branch. It is independent from UpdatedAt so metadata writes do not
	// affect conversation ordering.
	LastMessageTime time.Time `gorm:"not null;default:CURRENT_TIMESTAMP;index:idx_session_last_message_time"`

	CreatedAt time.Time
	UpdatedAt time.Time
}

// ChatMessage is one node in a session's full, unpruned message tree.
// Branching is reconstructed in memory by walking ParentMessageID from a
// Session's ActiveLeafMessageID.
type ChatMessage struct {
	ID uint `gorm:"primaryKey;autoIncrement"`

	SessionID uint `gorm:"index:idx_session_timestamp,priority:1"`

	// ParentMessageID is nil for the first message of a session.
	ParentMessageID *uint

	Timestamp time.Time `gorm:"index:idx_session_timestamp,priority:2"`

	Role    string `gorm:"size:32"`
	Content string `gorm:"type:text"`
	// Status is complete unless generation ended before the Agent finished.
	Status string `gorm:"size:32;default:complete"`

	// ReasoningContent holds chain-of-thought output, when the model
	// provided one.
	ReasoningContent string `gorm:"type:text"`

	// ToolCalls is the raw tool_calls payload for an assistant message,
	// or empty for other roles.
	ToolCalls datatypes.JSON `gorm:"type:jsonb"`

	// ToolImages stores immutable processed model inputs, hidden from public JSON.
	ToolImages datatypes.JSON `gorm:"type:jsonb" json:"-"`

	// Steering holds the user instructions that Content of a tool message
	// carries. Tool output can imitate their markup, so they are recorded here.
	Steering []string `gorm:"type:text;serializer:json" json:"-"`

	// ToolCallID links a tool-role message back to the assistant
	// message's tool_calls entry it answers.
	ToolCallID string `gorm:"size:255"`

	// Attachments are files uploaded with a user message or delivered by an
	// assistant. Visual inputs are included only when their user message is
	// the final user message in an LLM request.
	Attachments []MessageAttachment `gorm:"foreignKey:MessageID;constraint:OnUpdate:CASCADE,OnDelete:CASCADE;"`
}

// MessageAttachment is a project-relative reference to a file uploaded with a
// user message or delivered by an assistant. The source file is not copied: it
// is revalidated when downloaded, so its contents may change or become
// unavailable later.
type MessageAttachment struct {
	ID uint `gorm:"primaryKey;autoIncrement"`

	SessionID uint `gorm:"not null;index"`
	MessageID uint `gorm:"not null;index"`
	ProjectID uint `gorm:"not null;index"`

	Path string `gorm:"size:2048;not null"`
	Name string `gorm:"size:1024;not null"`
	Size int64
	MIME string `gorm:"size:255"`
	Kind string `gorm:"size:32;not null;default:assistant_delivery"`

	CreatedAt time.Time
}

// Compression is a compacted replacement for a contiguous message range,
// generated by a direct LLM call outside of any Concierge pipeline.
type Compression struct {
	ID uint `gorm:"primaryKey;autoIncrement"`

	SessionID      uint `gorm:"index"`
	FirstMessageID uint
	LastMessageID  uint

	// Messages stores the checkpoint as a JSON array. New rows hold one
	// framed user message (preamble plus <compacted-summary> tags);
	// historical rows may hold a multi-message compacted sequence. Both
	// replay through buildContext.
	Messages datatypes.JSON `gorm:"type:jsonb"`

	// KeepsEarlier marks a "summarize from here" row: messages before
	// FirstMessageID stay in context. Other rows cover the path from its
	// start, whatever FirstMessageID says.
	KeepsEarlier bool `gorm:"not null;default:false"`
	// Earlier holds the summaries, oldest first, that still replace parts of
	// the path before this row's own range, as a JSON []CompressionSegment.
	Earlier datatypes.JSON `gorm:"type:jsonb"`

	CreatedAt time.Time
}

// CompressionSegment replaces one contiguous span of a path with a summary.
// A zero FirstMessageID means the span begins at the start of the path.
type CompressionSegment struct {
	FirstMessageID uint           `json:"first_message_id"`
	LastMessageID  uint           `json:"last_message_id"`
	Messages       datatypes.JSON `json:"messages"`
}

// Segments returns every span the row replaces, in path order.
func (c Compression) Segments() ([]CompressionSegment, error) {
	var segments []CompressionSegment
	if len(c.Earlier) > 0 {
		if err := json.Unmarshal(c.Earlier, &segments); err != nil {
			return nil, fmt.Errorf("store: decode earlier summaries of compression %d: %w", c.ID, err)
		}
	}
	own := CompressionSegment{LastMessageID: c.LastMessageID, Messages: c.Messages}
	if c.KeepsEarlier {
		own.FirstMessageID = c.FirstMessageID
	}
	return append(segments, own), nil
}

// CompressionFromSegments builds the unsaved row that represents segments,
// or nil when there are none.
func CompressionFromSegments(sessionID uint, segments []CompressionSegment) (*Compression, error) {
	if len(segments) == 0 {
		return nil, nil
	}
	own := segments[len(segments)-1]
	row := &Compression{
		SessionID: sessionID, FirstMessageID: own.FirstMessageID, LastMessageID: own.LastMessageID,
		Messages: own.Messages, KeepsEarlier: own.FirstMessageID != 0,
	}
	if len(segments) > 1 {
		encoded, err := json.Marshal(segments[:len(segments)-1])
		if err != nil {
			return nil, fmt.Errorf("store: encode earlier summaries: %w", err)
		}
		row.Earlier = encoded
	}
	return row, nil
}

// Project is a named, on-disk folder the Agent may create (gated behind an
// opt-in ToolGroup so creation only happens with the user's explicit
// authorization) to scope file/shell tools and take memory-retrieval
// priority over raw chat history. Its directory lives under the process's
// projects root and is named after it, with a skeleton AGENTS.md inside.
type Project struct {
	ID uint `gorm:"primaryKey;autoIncrement"`

	Name                   string   `gorm:"size:255;uniqueIndex"`
	Description            string   `gorm:"size:1024"`
	AvailableConciergeList []string `json:"available_concierge_list" gorm:"serializer:json;type:jsonb"`

	CreatedAt time.Time
}

// GoalStatus is the lifecycle state of a session goal.
type GoalStatus string

const (
	// GoalActive is judged after every turn.
	GoalActive GoalStatus = "active"
	// GoalPaused waits for the user's next message.
	GoalPaused GoalStatus = "paused"
	// GoalMet, GoalUnfinished (its own limit ended it) and GoalImpossible are
	// final and kept only so the outcome can be shown.
	GoalMet        GoalStatus = "met"
	GoalUnfinished GoalStatus = "unfinished"
	GoalImpossible GoalStatus = "impossible"
)

// SessionGoal is the condition a session works toward. A session has at most
// one; setting a new goal replaces the row, so ID identifies one goal.
type SessionGoal struct {
	ID        uint       `gorm:"primaryKey;autoIncrement" json:"id"`
	SessionID uint       `gorm:"not null;uniqueIndex" json:"session_id"`
	Condition string     `gorm:"type:text;not null" json:"condition"`
	Status    GoalStatus `gorm:"size:32;not null;index" json:"status"`
	// Turns counts completed turns since the goal was set; AutoTurns counts
	// the automatic ones since the user's last message.
	Turns     int       `gorm:"not null;default:0" json:"turns"`
	AutoTurns int       `gorm:"not null;default:0" json:"auto_turns"`
	Reason    string    `gorm:"type:text" json:"reason"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// PluginState is a generic per-session, per-plugin key-value store, so any
// Plugin can persist its own state (e.g. a storyline snapshot, the last
// time a session was summarized) without a one-off table per plugin.
type PluginState struct {
	ID uint `gorm:"primaryKey;autoIncrement"`

	SessionID  uint   `gorm:"uniqueIndex:idx_session_plugin"`
	PluginName string `gorm:"size:255;uniqueIndex:idx_session_plugin"`

	Data datatypes.JSON `gorm:"type:jsonb"`

	UpdatedAt time.Time
}

// ToolAudit records externally visible tool actions even when a turn aborts.
// Ownership is scope-relative: a chat turn sets SessionID; a workflow step
// sets WorkflowRunID and WorkflowStepRunID. Exactly one group is set.
type ToolAudit struct {
	ID uint `gorm:"primaryKey;autoIncrement"`

	SessionID         *uint          `gorm:"index"`
	WorkflowRunID     *uint          `gorm:"index"`
	WorkflowStepRunID *uint          `gorm:"index"`
	ToolCallID        string         `gorm:"size:255;index"`
	ToolName          string         `gorm:"size:255"`
	Arguments         datatypes.JSON `gorm:"type:jsonb"`
	Result            string         `gorm:"type:text"`
	IsError           bool

	CreatedAt time.Time
	UpdatedAt time.Time
}
