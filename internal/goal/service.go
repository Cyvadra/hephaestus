// Package goal keeps a session working toward a user-set condition: after each
// turn an evaluator judges the transcript, and an unmet goal starts another
// turn, up to MaxAutoTurns without user input.
package goal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Cyvadra/hephaestus/internal/agent"
	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/transform"
	"gorm.io/gorm"
)

const (
	// MaxAutoTurns bounds the automatic turns between two user messages.
	MaxAutoTurns = 5

	maxConditionRunes  = 4000
	evaluationTimeout  = 3 * time.Minute
	evaluationAttempts = 2
	// staleAfter is how long an active goal may sit without a run before
	// Reconcile checks it again. It exceeds the longest evaluation.
	staleAfter = 10 * time.Minute

	reasonStopped     = "Stopped by the user."
	reasonFailed      = "The last turn failed."
	reasonInterrupted = "The last turn was interrupted by a server restart."
)

var (
	// ErrSubagentSession rejects goals in delegated child sessions.
	ErrSubagentSession = errors.New("goal: goals are not available in subagent sessions")
	errChanged         = errors.New("goal: the goal changed")
)

// Evaluate judges a goal against the session's committed transcript.
type Evaluate func(ctx context.Context, sessionID uint, condition string, turns int) (transform.GoalVerdict, error)

// TurnOptions are the generation options automatic turns take over from the
// user's last turn. The names match the options stored in run requests.
type TurnOptions struct {
	ReasoningEffort string   `json:"reasoning_effort"`
	DisabledTools   []string `json:"disabled_tools"`
}

// Execute runs one turn with text as the user message.
type Execute func(sessionID uint, text string, opts TurnOptions) chatrun.Execute

// Service owns session goals.
type Service struct {
	db       *gorm.DB
	runs     *chatrun.Service
	evaluate Evaluate
	execute  Execute
	halted   func() bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New wires the service. halted reports that this process must not start new
// turns (it is draining).
func New(db *gorm.DB, runs *chatrun.Service, evaluate Evaluate, execute Execute, halted func() bool) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{db: db, runs: runs, evaluate: evaluate, execute: execute, halted: halted, ctx: ctx, cancel: cancel}
}

// Shutdown aborts evaluations in progress, pausing their goals, and waits.
func (s *Service) Shutdown() {
	s.cancel()
	s.wg.Wait()
}

// Get returns the session's goal, or nil when it has none.
func (s *Service) Get(sessionID uint) (*store.SessionGoal, error) {
	var goals []store.SessionGoal
	if err := s.db.Where("session_id = ?", sessionID).Limit(1).Find(&goals).Error; err != nil {
		return nil, fmt.Errorf("goal: load for session %d: %w", sessionID, err)
	}
	if len(goals) == 0 {
		return nil, nil
	}
	return &goals[0], nil
}

// Set replaces the session's goal. While a run is active the goal is stored at
// once and that run's end triggers the check. Otherwise nothing is stored yet:
// Set returns the message that starts work and a function that stores the goal,
// to be called in the transaction that creates the run, so a run that cannot
// start leaves the previous goal in place.
func (s *Service) Set(sessionID uint, condition string) (string, func(*gorm.DB) error, error) {
	condition = strings.TrimSpace(transform.SanitizeText(condition))
	if condition == "" {
		return "", nil, errors.New("goal: a condition is required")
	}
	if utf8.RuneCountInString(condition) > maxConditionRunes {
		return "", nil, fmt.Errorf("goal: the condition is longer than %d characters", maxConditionRunes)
	}
	var session store.Session
	if err := s.db.First(&session, sessionID).Error; err != nil {
		return "", nil, fmt.Errorf("goal: load session %d: %w", sessionID, err)
	}
	if session.ParentSubagentRunID != nil {
		return "", nil, ErrSubagentSession
	}
	replace := func(tx *gorm.DB) error {
		if _, err := store.LockSession(tx, sessionID); err != nil {
			return err
		}
		if err := tx.Where("session_id = ?", sessionID).Delete(&store.SessionGoal{}).Error; err != nil {
			return err
		}
		return tx.Create(&store.SessionGoal{SessionID: sessionID, Condition: condition, Status: store.GoalActive}).Error
	}
	active, err := s.runActive(sessionID)
	if err != nil {
		return "", nil, err
	}
	if !active {
		return startPrompt(condition), replace, nil
	}
	if err := s.db.Transaction(replace); err != nil {
		return "", nil, fmt.Errorf("goal: set: %w", err)
	}
	// The run may have ended before the goal was visible to OnRunEnded.
	s.CheckIdle(sessionID)
	return "", nil, nil
}

// CheckIdle evaluates the session's goal if it is active and nothing is
// running that would trigger the check later.
func (s *Service) CheckIdle(sessionID uint) {
	goal, err := s.Get(sessionID)
	if err != nil {
		log.Printf("goal: %v", err)
		return
	}
	if goal == nil || goal.Status != store.GoalActive {
		return
	}
	if busy, err := s.busy(sessionID); err != nil {
		log.Printf("goal: check session %d: %v", sessionID, err)
	} else if !busy {
		s.check(*goal)
	}
}

// Clear removes the session's goal and reports whether there was one.
func (s *Service) Clear(sessionID uint) (bool, error) {
	result := s.db.Where("session_id = ?", sessionID).Delete(&store.SessionGoal{})
	return result.RowsAffected > 0, result.Error
}

// Stop pauses the goal at the user's request. An already paused goal is
// updated too, so that a run still finishing does not reactivate it.
// It reports whether an active goal was paused.
func (s *Service) Stop(sessionID uint) (bool, error) {
	stop := func(status store.GoalStatus) *gorm.DB {
		return s.db.Model(&store.SessionGoal{}).Where("session_id = ? AND status = ?", sessionID, status).
			Updates(map[string]any{"status": store.GoalPaused, "reason": reasonStopped})
	}
	// Paused first, so the goal paused next is not counted twice.
	if err := stop(store.GoalPaused).Error; err != nil {
		return false, err
	}
	active := stop(store.GoalActive)
	return active.RowsAffected > 0, active.Error
}

func (s *Service) pauseSession(sessionID uint, reason string) error {
	return s.db.Model(&store.SessionGoal{}).Where("session_id = ? AND status = ?", sessionID, store.GoalActive).
		Updates(map[string]any{"status": store.GoalPaused, "reason": reason}).Error
}

// OnRunEnded reacts to a finished chat run. It must be called after any
// steering or completion follow-up has been started, since those take
// precedence over an automatic goal turn.
func (s *Service) OnRunEnded(runID, sessionID uint, status store.ChatRunStatus) {
	if err := s.onRunEnded(runID, sessionID, status); err != nil {
		log.Printf("goal: session %d after run %d: %v", sessionID, runID, err)
	}
}

func (s *Service) onRunEnded(runID, sessionID uint, status store.ChatRunStatus) error {
	goal, err := s.Get(sessionID)
	if err != nil || goal == nil || (goal.Status != store.GoalActive && goal.Status != store.GoalPaused) {
		return err
	}
	run, err := s.runs.Get(runID)
	if err != nil {
		return err
	}
	if run.Kind == store.ChatRunSummarize {
		if status == store.ChatRunCancelled {
			return s.pauseSession(sessionID, reasonStopped)
		}
		// Not a turn, but it may have displaced a continuation.
		if goal.Status == store.GoalActive {
			s.check(*goal)
		}
		return nil
	}
	switch status {
	case store.ChatRunSucceeded:
	case store.ChatRunCancelled:
		return s.pauseSession(sessionID, reasonStopped)
	case store.ChatRunInterrupted:
		return s.pauseSession(sessionID, reasonInterrupted)
	default:
		return s.pauseSession(sessionID, reasonFailed)
	}

	human := run.Kind == store.ChatRunMessage || run.Kind == store.ChatRunRegenerate || run.Kind == store.ChatRunContinue
	if goal.Status == store.GoalPaused {
		// A user turn resumes a paused goal, unless the user stopped it while
		// that turn was running.
		stopped := goal.Reason == reasonStopped && goal.UpdatedAt.After(run.CreatedAt)
		if !human || stopped {
			return nil
		}
	}
	updates := map[string]any{"turns": gorm.Expr("turns + 1"), "status": store.GoalActive}
	if human {
		updates["auto_turns"] = 0
	}
	// Matching the status read above keeps a concurrent /stop from being undone.
	result := s.db.Model(&store.SessionGoal{}).Where("id = ? AND status = ?", goal.ID, goal.Status).Updates(updates)
	if result.Error != nil || result.RowsAffected == 0 {
		return result.Error
	}
	if goal, err = s.Get(sessionID); err != nil || goal == nil {
		return err
	}
	s.check(*goal)
	return nil
}

// check evaluates goal in the background.
func (s *Service) check(goal store.SessionGoal) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.evaluateAndContinue(goal); err != nil && !errors.Is(err, errChanged) {
			log.Printf("goal: evaluate session %d: %v", goal.SessionID, err)
		}
	}()
}

func (s *Service) evaluateAndContinue(goal store.SessionGoal) error {
	if s.halted() {
		return s.release(goal)
	}
	// Whatever is still working ends in a run of its own, which checks again.
	if busy, err := s.busy(goal.SessionID); err != nil || busy {
		return err
	}
	var verdict transform.GoalVerdict
	var err error
	for range evaluationAttempts {
		ctx, cancel := context.WithTimeout(s.ctx, evaluationTimeout)
		verdict, err = s.evaluate(ctx, goal.SessionID, goal.Condition, goal.Turns)
		cancel()
		if err == nil || s.ctx.Err() != nil {
			break
		}
	}
	if s.halted() {
		return s.release(goal)
	}
	if s.ctx.Err() != nil {
		return s.finish(goal, store.GoalPaused, reasonInterrupted)
	}
	if err != nil {
		return errors.Join(err, s.finish(goal, store.GoalPaused, "The goal could not be checked: "+err.Error()))
	}
	// A turn that started meanwhile makes this verdict out of date.
	if busy, err := s.busy(goal.SessionID); err != nil || busy {
		return err
	}
	switch {
	case verdict.OK && verdict.Unfinished:
		return s.finish(goal, store.GoalUnfinished, verdict.Reason)
	case verdict.OK:
		return s.finish(goal, store.GoalMet, verdict.Reason)
	case verdict.Impossible:
		return s.finish(goal, store.GoalImpossible, verdict.Reason)
	case goal.AutoTurns >= MaxAutoTurns:
		return s.finish(goal, store.GoalPaused, fmt.Sprintf("Paused after %d automatic turns. %s", MaxAutoTurns, verdict.Reason))
	}
	return s.continueTurn(goal, verdict.Reason)
}

// unchanged matches goal only while no turn, pause or replacement intervened.
func unchanged(tx *gorm.DB, goal store.SessionGoal) *gorm.DB {
	return tx.Model(&store.SessionGoal{}).Where("id = ? AND status = ? AND turns = ?", goal.ID, store.GoalActive, goal.Turns)
}

func (s *Service) finish(goal store.SessionGoal, status store.GoalStatus, reason string) error {
	return unchanged(s.db, goal).Updates(map[string]any{"status": status, "reason": reason}).Error
}

// release leaves goal active for the leader, backdated so that its next
// Reconcile checks it without waiting for it to become stale.
func (s *Service) release(goal store.SessionGoal) error {
	return unchanged(s.db, goal).UpdateColumn("updated_at", time.Now().Add(-2*staleAfter)).Error
}

func (s *Service) continueTurn(goal store.SessionGoal, reason string) error {
	var session store.Session
	if err := s.db.First(&session, goal.SessionID).Error; err != nil {
		return err
	}
	opts, err := s.userTurnOptions(goal.SessionID)
	if err != nil {
		return err
	}
	text := continuePrompt(goal.Condition, reason)
	_, err = s.runs.StartAccepted(goal.SessionID, session.ProjectID, store.ChatRunGoalContinue, map[string]any{"text": text, "goal_id": goal.ID},
		func(tx *gorm.DB, _ *store.ChatRun) error {
			result := unchanged(tx, goal).Updates(map[string]any{"auto_turns": gorm.Expr("auto_turns + 1"), "reason": reason})
			if result.Error == nil && result.RowsAffected == 0 {
				return errChanged
			}
			return result.Error
		}, s.execute(goal.SessionID, text, opts))
	switch {
	case err == nil, errors.Is(err, chatrun.ErrRunActive), errors.Is(err, errChanged):
		return nil
	case errors.Is(err, chatrun.ErrShuttingDown):
		if s.halted() {
			return s.release(goal)
		}
		return s.finish(goal, store.GoalPaused, reasonInterrupted)
	}
	return errors.Join(err, s.finish(goal, store.GoalPaused, "The next turn could not start."))
}

// userTurnOptions returns the options of the newest turn the user started.
// Turns from external channels carry none and use the identity's defaults.
func (s *Service) userTurnOptions(sessionID uint) (TurnOptions, error) {
	var runs []store.ChatRun
	if err := s.db.Select("id", "request").Where("session_id = ? AND kind IN ?", sessionID,
		[]store.ChatRunKind{store.ChatRunMessage, store.ChatRunRegenerate, store.ChatRunContinue}).
		Order("id desc").Limit(20).Find(&runs).Error; err != nil {
		return TurnOptions{}, fmt.Errorf("goal: load turn options of session %d: %w", sessionID, err)
	}
	for _, run := range runs {
		request := run.Request.Data()
		if request["steering_fallback"] == true {
			continue // started by the server without options
		}
		var opts TurnOptions
		encoded, err := json.Marshal(request["options"])
		if err == nil {
			err = json.Unmarshal(encoded, &opts)
		}
		if err != nil {
			return TurnOptions{}, fmt.Errorf("goal: decode options of run %d: %w", run.ID, err)
		}
		return opts, nil
	}
	return TurnOptions{}, nil
}

func (s *Service) runActive(sessionID uint) (bool, error) {
	_, err := s.runs.ActiveForSession(sessionID)
	if errors.Is(err, chatrun.ErrRunNotFound) {
		return false, nil
	}
	return err == nil, err
}

// busy reports an active run, background subagents, or background tool calls
// for the session.
func (s *Service) busy(sessionID uint) (bool, error) {
	if active, err := s.runActive(sessionID); err != nil || active {
		return active, err
	}
	var count int64
	err := s.db.Model(&store.SubagentRun{}).Where("parent_session_id = ? AND status IN ?", sessionID,
		[]store.SubagentRunStatus{store.SubagentRunPending, store.SubagentRunRunning}).Count(&count).Error
	if err != nil || count > 0 {
		return count > 0, err
	}
	err = s.db.Model(&store.ToolTask{}).Where("session_id = ? AND status = ?", sessionID, store.ToolTaskRunning).Count(&count).Error
	return count > 0, err
}

// Reconcile recovers goals left active with nothing running, such as after a
// process exited before it could check them: it pauses those whose last run was
// interrupted and checks the others again once they are stale. The leader calls
// it periodically.
func (s *Service) Reconcile() error {
	var goals []store.SessionGoal
	if err := s.db.Where("status = ?", store.GoalActive).Find(&goals).Error; err != nil {
		return fmt.Errorf("goal: list active: %w", err)
	}
	for _, goal := range goals {
		if busy, err := s.busy(goal.SessionID); err != nil {
			return err
		} else if busy {
			continue
		}
		var last []store.ChatRun
		if err := s.db.Where("session_id = ?", goal.SessionID).Order("id desc").Limit(1).Find(&last).Error; err != nil {
			return err
		}
		// The run that set the goal, or was active when it was set, is older
		// than the goal but ended after it.
		interrupted := len(last) > 0 && last[0].Status == store.ChatRunInterrupted &&
			(last[0].CreatedAt.After(goal.CreatedAt) || (last[0].FinishedAt != nil && last[0].FinishedAt.After(goal.CreatedAt)))
		if interrupted {
			if err := s.finish(goal, store.GoalPaused, reasonInterrupted); err != nil {
				return err
			}
			continue
		}
		// A draining process leaves the check to the leader.
		if s.halted() {
			continue
		}
		// Touching the row claims the check, so later calls do not repeat it
		// while it is in progress.
		now := time.Now()
		claim := unchanged(s.db, goal).Where("updated_at < ?", now.Add(-staleAfter)).Update("updated_at", now)
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected > 0 {
			s.check(goal)
		}
	}
	return nil
}

func startPrompt(condition string) string {
	return fmt.Sprintf("Goal: %s\n\nA goal is now active for this session with the condition above. Briefly acknowledge the goal, then immediately start (or continue) working toward it - treat the condition itself as your directive and do not pause to ask the user what to do. After each turn the condition is checked against this conversation, and you will be asked to continue until it holds, so show the evidence for it. The goal clears itself once the condition is met - do not tell the user to run `/goal clear` after success; that is only for clearing a goal early.", condition)
}

func continuePrompt(condition, reason string) string {
	if reason == "" {
		reason = "no evidence yet that the condition holds"
	}
	return fmt.Sprintf(agent.GoalContinuePrefix+"The goal is not met yet.\n\nGoal: %s\n\nStill missing: %s\n\nContinue working toward the goal. Do not pause to ask the user what to do.", condition, reason)
}

// PipelineExecute adapts pipeline turns to Execute.
func PipelineExecute(pipeline *chat.Pipeline) Execute {
	return func(sessionID uint, text string, opts TurnOptions) chatrun.Execute {
		return func(ctx context.Context, onDelta func(chat.StreamEvent)) (*chatrun.Result, error) {
			result, err := pipeline.Run(ctx, sessionID, text, chat.TurnOptions{
				OnDelta: onDelta, ReasoningEffort: opts.ReasoningEffort, DisabledTools: opts.DisabledTools,
			})
			if result == nil || result.Message == nil {
				return nil, err
			}
			return &chatrun.Result{FinalMessageID: &result.Message.ID, Response: map[string]any{"message": result.Message}}, err
		}
	}
}
