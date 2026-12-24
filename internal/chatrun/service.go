// Package chatrun owns durable, reconnectable chat turn execution.
package chatrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Cyvadra/hephaestus/internal/agent"
	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/runctrl"
	"github.com/Cyvadra/hephaestus/internal/steering"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// runTimeout is a backstop for a wedged turn, not a work budget. It is large
// because a parent turn blocks on fork/await for delegated children doing
// long coding, research, or background work; users can cancel at any time.
const runTimeout = 8 * time.Hour

// defaultCancelGracePeriod gives cooperative executors time to flush their
// final state before a cancellation is finalized independently of the
// executor. It is a per-Service field rather than a global so that tests
// shortening it cannot race with another Service's in-flight finalizer.
const defaultCancelGracePeriod = 10 * time.Second

// snapshotTimeout bounds the terminal-snapshot rebuild so that finalizing a
// run always reaches a terminal status. The snapshot is a diagnostic
// aggregate: losing it is strictly better than leaving the row 'running'.
const snapshotTimeout = 2 * time.Minute

// defaultMaxEventBytes caps the total streamed payload persisted for one run.
// internal/llm guards runaway model output far below this; this is a backstop
// for any emitter that reaches recordDelta without passing through that guard,
// since every delta becomes its own chat_run_events row.
const defaultMaxEventBytes int64 = 16 << 20

var (
	ErrRunNotFound = errors.New("chatrun: run not found")
	ErrRunActive   = errors.New("chatrun: session already has an active run")
	ErrRunFinished = errors.New("chatrun: run already finished")
	// ErrNotSteerable rejects steering for a run that is not a turn: nothing
	// would claim the instruction, and its follow-up would miss a fork.
	ErrNotSteerable = errors.New("chatrun: a summary in progress cannot be steered")
	ErrShuttingDown = errors.New("chatrun: service is shutting down")
)

// Result is the final client-visible payload and optional persisted message id
// produced by one durable chat turn.
type Result struct {
	FinalMessageID *uint
	Response       any
}

// Execute performs a chat pipeline entry point and reports its typed progress.
type Execute func(context.Context, func(chat.StreamEvent)) (*Result, error)

// ProgressEvent is sent to live subscribers after each durable snapshot update.
type ProgressEvent struct {
	Sequence uint64         `json:"sequence"`
	Type     string         `json:"type"`
	Payload  datatypes.JSON `json:"payload"`
	Run      *store.ChatRun `json:"-"`
}

// Subscription is a live progress subscription. Close releases the listener.
type Subscription struct {
	Events <-chan ProgressEvent
	Close  func()
}

// Service runs chat turns outside individual HTTP request lifetimes.
type Service struct {
	db       *gorm.DB
	ctrl     *runctrl.Controller
	steering *steering.Manager

	mu         sync.Mutex
	subs       map[uint]map[chan ProgressEvent]struct{}
	progressMu sync.Mutex
	sequences  map[uint]uint64
	// runBytes accumulates persisted payload bytes per run. A run is marked
	// overBudget once it trips the cap so it is cancelled exactly once.
	runBytes      map[uint]int64
	overBudget    map[uint]struct{}
	maxEventBytes int64

	// cancelGrace is read by finalizeCancelledAfterGrace and set once at
	// construction, so it needs no synchronization.
	cancelGrace  time.Duration
	wg           sync.WaitGroup
	shuttingDown bool
	// stopping is closed by Shutdown to release pending cancel grace timers.
	stopping chan struct{}

	// onRunEnded notifies the delivery layer that a session's run finished,
	// so completions that arrived too late to be steered can be delivered.
	onRunEnded func(runID, sessionID uint, status store.ChatRunStatus)

	// relay delivers automatic turns to the external chat they belong to.
	relay Relay
}

// SetOnRunEnded registers a callback invoked after a run reaches a terminal
// state for the given session.
func (s *Service) SetOnRunEnded(fn func(runID, sessionID uint, status store.ChatRunStatus)) {
	s.onRunEnded = fn
}

func New(db *gorm.DB) *Service {
	return &Service{db: db, ctrl: runctrl.New(), steering: steering.NewManager(), subs: map[uint]map[chan ProgressEvent]struct{}{}, sequences: map[uint]uint64{}, runBytes: map[uint]int64{}, overBudget: map[uint]struct{}{}, maxEventBytes: defaultMaxEventBytes, cancelGrace: defaultCancelGracePeriod, stopping: make(chan struct{})}
}

// PutSteering creates or replaces the pending instruction for the session's
// currently active run.
func (s *Service) PutSteering(sessionID uint, text string, mode steering.Mode) (steering.Outcome, uint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, err := s.ActiveForSession(sessionID)
	if err != nil {
		return "", 0, err
	}
	if run.Status == store.ChatRunCancelling {
		return "", 0, ErrRunFinished
	}
	if run.Kind == store.ChatRunSummarize {
		return "", 0, ErrNotSteerable
	}
	outcome, err := s.steering.Put(run.ID, sessionID, text, mode)
	return outcome, run.ID, err
}

// GetSteering returns the replaceable instruction for the active run.
func (s *Service) GetSteering(sessionID uint) (steering.Pending, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, err := s.ActiveForSession(sessionID)
	if err != nil {
		return steering.Pending{}, false, err
	}
	pending, ok := s.steering.Get(run.ID)
	return pending, ok, nil
}

// CancelSteering removes the active run's unclaimed instruction.
func (s *Service) CancelSteering(sessionID uint) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, err := s.ActiveForSession(sessionID)
	if err != nil {
		return false, err
	}
	return s.steering.Cancel(run.ID), nil
}

// ClaimSteering adapts a run-scoped lease to the reusable agent API.
func (s *Service) ClaimSteering(runID uint) (*agent.Steering, error) {
	lease, ok := s.steering.Claim(runID)
	if !ok {
		return nil, nil
	}
	return &agent.Steering{Token: lease.Token, Text: lease.Text, Aggressive: lease.Mode == steering.ModeAggressive}, nil
}

// ClaimNormalSteering claims a Normal instruction after a tool completes.
func (s *Service) ClaimNormalSteering(runID uint) (*agent.Steering, error) {
	lease, ok := s.steering.ClaimNormal(runID)
	if !ok {
		return nil, nil
	}
	return &agent.Steering{Token: lease.Token, Text: lease.Text}, nil
}

// ClaimAggressiveSteering claims an Aggressive instruction while tools run,
// so the agent can interrupt them.
func (s *Service) ClaimAggressiveSteering(runID uint) (*agent.Steering, error) {
	lease, ok := s.steering.ClaimAggressive(runID)
	if !ok {
		return nil, nil
	}
	return &agent.Steering{Token: lease.Token, Text: lease.Text, Aggressive: true}, nil
}

// AcknowledgeSteering confirms that the tool result carrying the instruction
// was durably persisted in the transcript.
func (s *Service) AcknowledgeSteering(runID uint, value agent.Steering) {
	s.steering.Acknowledge(steering.Lease{Pending: steering.Pending{RunID: runID}, Token: value.Token})
}

// ReleaseSteering returns an unpersisted claimed instruction to the pending
// slot, preserving it for a later tool boundary or fallback turn.
func (s *Service) ReleaseSteering(runID uint, value agent.Steering) {
	s.steering.Release(steering.Lease{Pending: steering.Pending{RunID: runID}, Token: value.Token})
}

// StartSteeringFallback atomically hands unresolved steering from a terminal
// run to its successor. The instruction remains available when creating the
// successor fails, so callers can retry rather than silently losing input.
// Steering left on a subagent child's run is left for the subagent executor
// to collect with TakeSubagentSteering: the subagent run owns that turn, and a
// successor would run untracked and unstoppable.
func (s *Service) StartSteeringFallback(sourceRunID, sessionID, projectID uint, request map[string]any, execute func(string) Execute) (*store.ChatRun, bool, error) {
	_, ok, err := s.PrepareSteeringFallback(sourceRunID)
	if err != nil || !ok {
		return nil, false, err
	}
	run, err := s.AcceptSteeringFallback(sourceRunID, sessionID, projectID, request, execute)
	if err != nil {
		return nil, false, err
	}
	return run, true, nil
}

// TakeSubagentSteering removes and returns steering a finished subagent child
// run never claimed, so the executor can report it as undelivered.
func (s *Service) TakeSubagentSteering(runID uint) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, ok := s.steering.Finish(runID)
	return pending.Text, ok
}

// Start creates one pending run and executes it in a background goroutine.
// PostgreSQL's partial unique index enforces one active run per session.
func (s *Service) Start(sessionID, projectID uint, kind store.ChatRunKind, request map[string]any, execute Execute) (*store.ChatRun, error) {
	return s.start(sessionID, projectID, nil, kind, request, execute)
}

// StartSubagent creates the durable child turn for one delegated run.
func (s *Service) StartSubagent(sessionID, projectID, subagentRunID uint, request map[string]any, execute Execute) (*store.ChatRun, error) {
	return s.start(sessionID, projectID, &subagentRunID, store.ChatRunMessage, request, execute)
}

func (s *Service) start(sessionID, projectID uint, subagentRunID *uint, kind store.ChatRunKind, request map[string]any, execute Execute) (*store.ChatRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startAcceptedLocked(sessionID, projectID, subagentRunID, kind, request, nil, execute)
}

// StartAccepted commits normalized input and the pending run together before launching work.
func (s *Service) StartAccepted(sessionID, projectID uint, kind store.ChatRunKind, request map[string]any, accept func(*gorm.DB, *store.ChatRun) error, execute Execute) (*store.ChatRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startAcceptedLocked(sessionID, projectID, nil, kind, request, accept, execute)
}

func (s *Service) startAcceptedLocked(sessionID, projectID uint, subagentRunID *uint, kind store.ChatRunKind, request map[string]any, accept func(*gorm.DB, *store.ChatRun) error, execute Execute) (*store.ChatRun, error) {
	return s.startReceiptLocked(sessionID, projectID, subagentRunID, kind, request, accept, execute, 0)
}

func (s *Service) startReceiptLocked(sessionID, projectID uint, subagentRunID *uint, kind store.ChatRunKind, request map[string]any, accept func(*gorm.DB, *store.ChatRun) error, execute Execute, sourceRunID uint) (*store.ChatRun, error) {
	if s.shuttingDown {
		return nil, ErrShuttingDown
	}

	run := &store.ChatRun{
		SessionID:     sessionID,
		ProjectID:     projectID,
		SubagentRunID: subagentRunID,
		Kind:          kind,
		Status:        store.ChatRunPending,
		Request:       datatypes.NewJSONType(request),
		Snapshot:      datatypes.NewJSONType(store.ChatRunSnapshot{}),
	}
	duplicate := false
	var origin Origin
	relayed := false
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		session, err := store.LockSession(tx, sessionID)
		if err != nil {
			return err
		}
		if session.ProjectID != projectID {
			return gorm.ErrRecordNotFound
		}
		if sourceRunID != 0 {
			var receipt store.SteeringReceipt
			if err := tx.First(&receipt, "source_run_id = ? AND session_id = ?", sourceRunID, sessionID).Error; err != nil {
				return err
			}
			if receipt.AcceptedRunID != nil {
				duplicate = true
				return tx.First(run, *receipt.AcceptedRunID).Error
			}
			var older int64
			if err := tx.Model(&store.SteeringReceipt{}).Where("session_id = ? AND source_run_id < ? AND accepted_run_id IS NULL", sessionID, sourceRunID).Count(&older).Error; err != nil {
				return err
			}
			if older != 0 {
				return ErrRunActive
			}

		}
		if automaticTurn(kind, request, sourceRunID) {
			if origin, relayed, err = inheritOrigin(tx, run); err != nil {
				return err
			}
		}
		if err := tx.Create(run).Error; err != nil {
			return err
		}
		if sourceRunID != 0 {
			if err := tx.Model(&store.SteeringReceipt{}).Where("source_run_id = ?", sourceRunID).Update("accepted_run_id", run.ID).Error; err != nil {
				return err
			}
		}
		if accept != nil {
			if err := accept(tx, run); err != nil {
				return err
			}
			return tx.Model(run).Update("input_message_id", run.InputMessageID).Error
		}
		return nil
	}); err != nil {
		if isActiveRunConflict(err) {
			return nil, ErrRunActive
		}
		return nil, fmt.Errorf("chatrun: create: %w", err)
	}

	if duplicate {
		return run, nil
	}
	if relayed && s.relay != nil {
		execute = s.relay(sessionID, origin, execute)
	}
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	s.ctrl.Register(run.ID, cancel)
	// Do not touch progressMu here: callers hold s.mu, and the lock order is
	// progressMu before s.mu (recordDelta -> publish). A missing sequence
	// reads as zero, so the new run needs no initialization.
	s.wg.Add(1)
	go s.execute(ctx, run.ID, sessionID, execute)
	return run, nil
}

func isActiveRunConflict(err error) bool {
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "idx_chat_runs_active_session"
}

func (s *Service) execute(ctx context.Context, runID, sessionID uint, execute Execute) {
	defer s.wg.Done()
	defer s.ctrl.Release(runID)
	defer s.closeRun(runID)

	now := time.Now()
	start := s.db.Model(&store.ChatRun{}).Where("id = ? AND status = ?", runID, store.ChatRunPending).Updates(map[string]any{
		"status": store.ChatRunRunning, "started_at": &now,
	})
	if start.Error != nil || start.RowsAffected == 0 {
		status := store.ChatRunInterrupted
		runErr := start.Error
		if runErr == nil {
			runErr = errors.New("chat run did not start")
			var run store.ChatRun
			if err := s.db.First(&run, runID).Error; err == nil && run.Status == store.ChatRunCancelling {
				status = store.ChatRunCancelled
				runErr = context.Canceled
			}
		}
		if _, finalized, finishErr := s.finish(runID, status, nil, runErr); finishErr != nil {
			log.Printf("chatrun: finalize run %d after start failure: %v", runID, finishErr)
		} else if finalized && s.onRunEnded != nil {
			s.onRunEnded(runID, sessionID, status)
		}
		return
	}
	var progressErr error
	ctx = toolkit.WithChatRunID(ctx, runID)
	result, runErr := execute(ctx, func(delta chat.StreamEvent) {
		if progressErr == nil {
			progressErr = s.recordDelta(runID, delta)
		}
	})
	if runErr == nil {
		runErr = progressErr
	}
	status := store.ChatRunSucceeded
	if errors.Is(ctx.Err(), context.Canceled) {
		s.mu.Lock()
		interrupted := s.shuttingDown
		s.mu.Unlock()
		if interrupted {
			status = store.ChatRunInterrupted
		} else {
			status = store.ChatRunCancelled
		}
		if runErr == nil {
			runErr = ctx.Err()
		}
	} else if runErr != nil {
		status = store.ChatRunFailed
	}
	status, finalized, err := s.finish(runID, status, result, runErr)
	if err != nil {
		log.Printf("chatrun: finalize run %d: %v", runID, err)
		return
	}
	if finalized && s.onRunEnded != nil {
		s.onRunEnded(runID, sessionID, status)
	}
}

// WithMaxEventBytes overrides the per-run cap on persisted streamed payload.
// A non-positive value restores the default.
func (s *Service) WithMaxEventBytes(limit int64) *Service {
	if limit <= 0 {
		limit = defaultMaxEventBytes
	}
	s.progressMu.Lock()
	s.maxEventBytes = limit
	s.progressMu.Unlock()
	return s
}

func (s *Service) recordDelta(runID uint, delta chat.StreamEvent) error {
	payload, err := json.Marshal(delta)
	if err != nil {
		return fmt.Errorf("chatrun: encode progress: %w", err)
	}
	s.progressMu.Lock()
	if _, tripped := s.overBudget[runID]; tripped {
		s.progressMu.Unlock()
		return nil
	}
	total := s.runBytes[runID] + int64(len(payload))
	if total > s.maxEventBytes {
		limit := s.maxEventBytes
		s.overBudget[runID] = struct{}{}
		s.progressMu.Unlock()
		// Cancel outside the lock: the executor may still be emitting, and
		// the lock order here is progressMu before s.mu.
		if cancelErr := s.ctrl.Cancel(runID); cancelErr != nil && !errors.Is(cancelErr, runctrl.ErrNotActive) {
			log.Printf("chatrun: cancel oversized run %d: %v", runID, cancelErr)
		}
		return fmt.Errorf("chatrun: run %d exceeded the %d byte streamed-output budget", runID, limit)
	}
	sequence := s.sequences[runID] + 1
	event := store.ChatRunEvent{RunID: runID, Sequence: sequence, Type: delta.Type, Payload: payload}
	if err := s.db.Create(&event).Error; err != nil {
		s.progressMu.Unlock()
		return fmt.Errorf("chatrun: persist progress: %w", err)
	}
	s.sequences[runID] = sequence
	s.runBytes[runID] = total
	s.publish(runID, ProgressEvent{Sequence: sequence, Type: delta.Type, Payload: payload})
	s.progressMu.Unlock()
	return nil
}

func (s *Service) finish(runID uint, status store.ChatRunStatus, result *Result, runErr error) (store.ChatRunStatus, bool, error) {
	finished := time.Now()
	update := map[string]any{"status": status, "finished_at": &finished}
	terminal := &store.ChatRun{ID: runID, Status: status, FinishedAt: &finished}
	snapshotCtx, cancelSnapshot := context.WithTimeout(context.Background(), snapshotTimeout)
	snapshot, snapshotErr := s.snapshot(snapshotCtx, runID)
	cancelSnapshot()
	if snapshotErr == nil {
		update["snapshot"] = datatypes.NewJSONType(snapshot)
	} else {
		log.Printf("chatrun: snapshot run %d: %v", runID, snapshotErr)
	}
	if result != nil {
		if result.FinalMessageID != nil {
			update["final_message_id"] = result.FinalMessageID
		}
		if result.Response != nil {
			encoded, err := json.Marshal(result.Response)
			if err != nil {
				runErr = fmt.Errorf("chatrun: encode terminal result: %w", err)
				status = store.ChatRunFailed
				update["status"] = status
				terminal.Status = status
			} else {
				update["result"] = datatypes.JSON(encoded)
				terminal.Result = datatypes.JSON(encoded)
			}
		}
	}
	if runErr != nil {
		update["error"] = runErr.Error()
		terminal.Error = runErr.Error()
	}
	write := s.db.Model(&store.ChatRun{}).Where("id = ? AND status IN ?", runID, []store.ChatRunStatus{store.ChatRunPending, store.ChatRunRunning, store.ChatRunCancelling}).Updates(update)
	if write.Error != nil {
		return status, false, fmt.Errorf("chatrun: persist terminal state: %w", write.Error)
	}
	if write.RowsAffected == 0 {
		current, err := s.Get(runID)
		if err != nil {
			return status, false, err
		}
		return current.Status, false, nil
	}
	s.publish(runID, ProgressEvent{Type: "done", Run: terminal})
	return status, true, nil
}

func (s *Service) snapshot(ctx context.Context, runID uint) (store.ChatRunSnapshot, error) {
	var events []store.ChatRunEvent
	if err := s.db.WithContext(ctx).Where("run_id = ?", runID).Order("sequence").Find(&events).Error; err != nil {
		return store.ChatRunSnapshot{}, err
	}
	var snapshot store.ChatRunSnapshot
	var content, reasoning strings.Builder
	calls := newToolCallAccumulator()
	for _, event := range events {
		if err := ctx.Err(); err != nil {
			return store.ChatRunSnapshot{}, err
		}
		var delta chat.StreamEvent
		if err := json.Unmarshal(event.Payload, &delta); err != nil {
			continue
		}
		snapshot.Sequence = event.Sequence
		switch delta.Type {
		case "delta":
			content.WriteString(delta.Text)
		case "reasoning":
			reasoning.WriteString(delta.Text)
		case "tool_call", "tool_output", "tool_result":
			calls.merge(delta.Type, delta.ToolCall)
		case "ask_permission", "ask_questions":
			snapshot.Interaction = marshalJSON(delta.Interaction)
		case "session_updated":
			snapshot.SessionUpdate = marshalJSON(delta.Session)
		}
	}
	snapshot.Content = content.String()
	snapshot.ReasoningContent = reasoning.String()
	snapshot.ToolCalls = calls.encode()
	return snapshot, nil
}

// toolCallKey identifies one tool invocation within a run. call_index
// numbers the assistant iteration and index the position within that
// iteration's parallel tool batch, so the pair is stable across the
// tool_call, tool_output and tool_result events describing one call.
type toolCallKey struct {
	callIndex int
	index     int
}

// toolCallEntry accumulates the streamed fragments of a single tool call.
type toolCallEntry struct {
	call      chat.StreamToolCall
	arguments strings.Builder
	output    strings.Builder
}

// toolCallAccumulator coalesces a run's tool-call event fragments into one
// entry per invocation. The stream emits arguments and output token by
// token, so a tool-heavy run produces tens of thousands of fragments for a
// few hundred calls; merging them here keeps the snapshot both linear to
// build and readable once stored.
type toolCallAccumulator struct {
	order   []toolCallKey
	entries map[toolCallKey]*toolCallEntry
}

func newToolCallAccumulator() *toolCallAccumulator {
	return &toolCallAccumulator{entries: map[toolCallKey]*toolCallEntry{}}
}

func (a *toolCallAccumulator) merge(eventType string, call *chat.StreamToolCall) {
	if call == nil {
		return
	}
	key := toolCallKey{callIndex: call.CallIndex, index: call.Index}
	entry := a.entries[key]
	if entry == nil {
		entry = &toolCallEntry{}
		a.entries[key] = entry
		a.order = append(a.order, key)
	}
	entry.call.CallIndex = call.CallIndex
	entry.call.Index = call.Index
	if call.ID != "" {
		entry.call.ID = call.ID
	}
	if call.Name != "" {
		entry.call.Name = call.Name
	}
	if call.Status != "" {
		entry.call.Status = call.Status
	}
	switch eventType {
	case "tool_call":
		entry.arguments.WriteString(call.Arguments)
	case "tool_output":
		entry.output.WriteString(call.Result)
	case "tool_result":
		// tool_result carries the complete, limit-applied content and
		// supersedes the chunks streamed as tool_output.
		entry.output.Reset()
		entry.output.WriteString(call.Result)
	}
}

func (a *toolCallAccumulator) encode() datatypes.JSON {
	if len(a.order) == 0 {
		return nil
	}
	calls := make([]chat.StreamToolCall, 0, len(a.order))
	for _, key := range a.order {
		entry := a.entries[key]
		call := entry.call
		call.Arguments = entry.arguments.String()
		call.Result = entry.output.String()
		calls = append(calls, call)
	}
	encoded, err := json.Marshal(calls)
	if err != nil {
		return nil
	}
	return encoded
}

func marshalJSON(value any) datatypes.JSON {
	encoded, _ := json.Marshal(value)
	return encoded
}

// Get loads a run and maps missing rows to a domain error.
func (s *Service) Get(runID uint) (*store.ChatRun, error) {
	var run store.ChatRun
	if err := s.db.First(&run, runID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrRunNotFound
		}
		return nil, fmt.Errorf("chatrun: get: %w", err)
	}
	return &run, nil
}

// ActiveForSession returns the pending or running run for a session.
func (s *Service) ActiveForSession(sessionID uint) (*store.ChatRun, error) {
	var run store.ChatRun
	result := s.db.Where("session_id = ? AND status IN ?", sessionID, []store.ChatRunStatus{store.ChatRunPending, store.ChatRunRunning, store.ChatRunCancelling}).Limit(1).Find(&run)
	if result.Error != nil {
		return nil, fmt.Errorf("chatrun: active session run: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, ErrRunNotFound
	}
	return &run, nil
}

// LiveContent rebuilds the assistant content streamed so far by runID. The
// stored snapshot is only written once the run finishes.
func (s *Service) LiveContent(ctx context.Context, runID uint) (string, error) {
	snapshot, err := s.snapshot(ctx, runID)
	if err != nil {
		return "", fmt.Errorf("chatrun: live content: %w", err)
	}
	return snapshot.Content, nil
}

// Wait blocks until runID reaches a terminal state or ctx is cancelled.
func (s *Service) Wait(ctx context.Context, runID uint) (*store.ChatRun, error) {
	run, _, subscription, err := s.Subscribe(runID)
	if err != nil {
		return nil, err
	}
	if run.Status.IsTerminal() {
		return run, nil
	}
	defer subscription.Close()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case event, ok := <-subscription.Events:
			if !ok {
				return s.Get(runID)
			}
			if event.Type == "done" {
				return s.Get(runID)
			}
		}
	}
}

// InterruptedSubagentResult returns a recovered child snapshot for a run
// interrupted by the previous process.
func (s *Service) InterruptedSubagentResult(subagentRunID uint) (uint, string, bool, error) {
	var run store.ChatRun
	result := s.db.Where("subagent_run_id = ?", subagentRunID).First(&run)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return 0, "", false, nil
	}
	if result.Error != nil {
		return 0, "", false, fmt.Errorf("chatrun: load subagent run %d: %w", subagentRunID, result.Error)
	}
	if run.Status != store.ChatRunInterrupted {
		return 0, "", false, nil
	}
	return run.SessionID, run.Snapshot.Data().Content, true, nil
}

// Cancel cancels a live run after rejecting nonexistent and terminal rows.
func (s *Service) Cancel(runID uint) error {
	var run store.ChatRun
	if err := s.db.First(&run, runID).Error; err != nil {
		return ErrRunNotFound
	}
	if run.Terminal() {
		return fmt.Errorf("%w: run %d already finished", ErrRunFinished, runID)
	}
	if err := s.db.Model(&run).Where("status IN ?", []store.ChatRunStatus{store.ChatRunPending, store.ChatRunRunning}).Update("status", store.ChatRunCancelling).Error; err != nil {
		return fmt.Errorf("chatrun: mark run %d cancelling: %w", runID, err)
	}
	if err := s.ctrl.Cancel(runID); err != nil {
		return fmt.Errorf("%w: run %d is not actively executing", ErrRunFinished, runID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shuttingDown {
		return nil
	}
	s.wg.Add(1)
	go s.finalizeCancelledAfterGrace(run.ID, run.SessionID)
	return nil
}

// finalizeCancelledAfterGrace prevents an executor that ignores its context
// from holding its session's active-run slot forever.
func (s *Service) finalizeCancelledAfterGrace(runID, sessionID uint) {
	timer := time.NewTimer(s.cancelGrace)
	defer s.wg.Done()
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-s.stopping:
		return
	}

	run, err := s.Get(runID)
	if err != nil || run.Status != store.ChatRunCancelling {
		return
	}
	status, finalized, err := s.finish(runID, store.ChatRunCancelled, nil, context.Canceled)
	if err != nil {
		log.Printf("chatrun: force-finalize cancelled run %d: %v", runID, err)
		return
	}
	if finalized && s.onRunEnded != nil {
		s.onRunEnded(runID, sessionID, status)
	}
}

// CancelSession cancels the session's one active run, if it has one.
func (s *Service) CancelSession(sessionID uint) error {
	run, err := s.ActiveForSession(sessionID)
	if err != nil {
		return err
	}
	return s.Cancel(run.ID)
}

// Active reports how many runs this process is executing.
func (s *Service) Active() int { return s.ctrl.Active() }

// Shutdown interrupts all active worker contexts. Startup reconciliation owns
// marking any unfinished persisted runs as interrupted.
func (s *Service) Shutdown() {
	s.mu.Lock()
	if !s.shuttingDown {
		s.shuttingDown = true
		close(s.stopping)
	}
	s.mu.Unlock()
	s.ctrl.Shutdown()
	s.wg.Wait()
}

// Reconcile marks runs left active by a process that is no longer alive as
// interrupted (runs owned by live peers are skipped) and
// retains partial output only for delegated child turns.
func (s *Service) Reconcile() error {
	finished := time.Now()
	var runs []store.ChatRun
	if err := s.db.Scopes(store.Orphaned).Where("status IN ?", []store.ChatRunStatus{store.ChatRunPending, store.ChatRunRunning, store.ChatRunCancelling}).Find(&runs).Error; err != nil {
		return err
	}
	for index := range runs {
		run := &runs[index]
		if err := s.db.Transaction(func(tx *gorm.DB) error {
			snapshot, err := (&Service{db: tx}).snapshot(context.Background(), run.ID)
			if err != nil {
				return err
			}
			if run.SubagentRunID != nil && (snapshot.Content != "" || snapshot.ReasoningContent != "") {
				var session store.Session
				if err := tx.First(&session, run.SessionID).Error; err != nil {
					return err
				}
				message := store.ChatMessage{
					SessionID: run.SessionID, ParentMessageID: session.ActiveLeafMessageID, Timestamp: finished,
					Role: "assistant", Content: snapshot.Content, ReasoningContent: snapshot.ReasoningContent,
					Status: store.MessageStatusIncomplete,
				}
				if err := tx.Create(&message).Error; err != nil {
					return err
				}
				if err := tx.Model(&store.Session{}).Where("id = ?", run.SessionID).Updates(map[string]any{
					"active_leaf_message_id": message.ID, "last_message_time": finished,
				}).Error; err != nil {
					return err
				}
			}
			return tx.Model(run).Updates(map[string]any{
				"status": store.ChatRunInterrupted, "snapshot": datatypes.NewJSONType(snapshot),
				"finished_at": &finished, "error": "server restarted before chat generation finished",
			}).Error
		}); err != nil {
			return fmt.Errorf("chatrun: reconcile run %d: %w", run.ID, err)
		}
	}
	return nil
}

// Subscribe registers before returning a snapshot. Consumers must use the
// returned run as their first state and then consume Events to avoid gaps.
func (s *Service) Subscribe(runID uint) (*store.ChatRun, []store.ChatRunEvent, *Subscription, error) {
	ch := make(chan ProgressEvent, 64)
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	s.mu.Lock()
	if s.subs[runID] == nil {
		s.subs[runID] = map[chan ProgressEvent]struct{}{}
	}
	s.subs[runID][ch] = struct{}{}
	s.mu.Unlock()
	sub := &Subscription{Events: ch, Close: func() { s.removeSub(runID, ch) }}
	run, err := s.Get(runID)
	if err != nil {
		s.removeSub(runID, ch)
		return nil, nil, nil, err
	}
	var events []store.ChatRunEvent
	if err := s.db.Where("run_id = ?", runID).Order("sequence").Find(&events).Error; err != nil {
		s.removeSub(runID, ch)
		return nil, nil, nil, fmt.Errorf("chatrun: list events: %w", err)
	}
	if run.Status.IsTerminal() {
		s.removeSub(runID, ch)
	}
	return run, events, sub, nil
}

func (s *Service) removeSub(runID uint, ch chan ProgressEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if subscribers := s.subs[runID]; subscribers != nil {
		if _, ok := subscribers[ch]; ok {
			delete(subscribers, ch)
			close(ch)
		}
		if len(subscribers) == 0 {
			delete(s.subs, runID)
		}
	}
}

func (s *Service) closeRun(runID uint) {
	s.progressMu.Lock()
	delete(s.sequences, runID)
	delete(s.runBytes, runID)
	delete(s.overBudget, runID)
	s.progressMu.Unlock()
	s.mu.Lock()
	for ch := range s.subs[runID] {
		close(ch)
	}
	delete(s.subs, runID)
	s.mu.Unlock()
}

func (s *Service) publish(runID uint, event ProgressEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subs[runID] {
		select {
		case ch <- event:
		default:
			delete(s.subs[runID], ch)
			close(ch)
		}
	}
	if len(s.subs[runID]) == 0 {
		delete(s.subs, runID)
	}
}
