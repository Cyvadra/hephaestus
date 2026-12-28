package goal

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/transform"
	"github.com/glebarez/sqlite"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type fixture struct {
	t        *testing.T
	db       *gorm.DB
	runs     *chatrun.Service
	goals    *Service
	session  store.Session
	turns    atomic.Int32
	checks   atomic.Int32
	halted   atomic.Bool
	evaluate Evaluate
	options  atomic.Pointer[TurnOptions]
}

func newFixture(t *testing.T, evaluate Evaluate) *fixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "goal.db")), &gorm.Config{TranslateError: true})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&store.Project{}, &store.Session{}, &store.ChatRun{}, &store.ChatRunEvent{}, &store.SteeringReceipt{}, &store.SubagentRun{}, &store.ToolTask{}, &store.SessionGoal{}); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, db: db, runs: chatrun.New(db), evaluate: evaluate}
	f.session = store.Session{ProjectID: 1, LastMessageTime: time.Now()}
	if err := db.Create(&f.session).Error; err != nil {
		t.Fatal(err)
	}
	f.goals = New(db, f.runs, func(ctx context.Context, sessionID uint, condition string, turns int) (transform.GoalVerdict, error) {
		f.checks.Add(1)
		return f.evaluate(ctx, sessionID, condition, turns)
	}, func(_ uint, _ string, opts TurnOptions) chatrun.Execute {
		f.options.Store(&opts)
		return func(context.Context, func(chat.StreamEvent)) (*chatrun.Result, error) {
			f.turns.Add(1)
			return nil, nil
		}
	}, f.halted.Load)
	f.runs.SetOnRunEnded(f.goals.OnRunEnded)
	t.Cleanup(func() {
		f.goals.Shutdown()
		f.runs.Shutdown()
		_ = sqlDB.Close()
	})
	return f
}

func (f *fixture) set(condition string) {
	f.t.Helper()
	f.begin(condition)
}

// begin sets a goal the way a started run would and returns its prompt.
func (f *fixture) begin(condition string) string {
	f.t.Helper()
	prompt, accept, err := f.goals.Set(f.session.ID, condition)
	if err != nil {
		f.t.Fatal(err)
	}
	if accept != nil {
		if err := f.db.Transaction(accept); err != nil {
			f.t.Fatal(err)
		}
	}
	return prompt
}

func (f *fixture) run(kind store.ChatRunKind, err error) {
	f.t.Helper()
	if _, startErr := f.runs.Start(f.session.ID, 1, kind, nil, func(context.Context, func(chat.StreamEvent)) (*chatrun.Result, error) {
		return nil, err
	}); startErr != nil {
		f.t.Fatal(startErr)
	}
}

func (f *fixture) waitStatus(want store.GoalStatus) store.SessionGoal {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		goal, err := f.goals.Get(f.session.ID)
		if err != nil {
			f.t.Fatal(err)
		}
		if goal != nil && goal.Status == want {
			return *goal
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("goal = %+v, want status %s", goal, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func verdict(v transform.GoalVerdict) Evaluate {
	return func(context.Context, uint, string, int) (transform.GoalVerdict, error) { return v, nil }
}

func TestGoalContinuesUntilMet(t *testing.T) {
	f := newFixture(t, func(_ context.Context, _ uint, condition string, turns int) (transform.GoalVerdict, error) {
		if condition != "tests pass" {
			t.Errorf("condition = %q", condition)
		}
		return transform.GoalVerdict{OK: turns == 3, Reason: "checked"}, nil
	})
	if prompt := f.begin("  tests pass "); !strings.Contains(prompt, "Goal: tests pass\n") {
		t.Fatalf("prompt = %q", prompt)
	}
	f.run(store.ChatRunMessage, nil)
	goal := f.waitStatus(store.GoalMet)
	if goal.Turns != 3 || goal.AutoTurns != 2 || f.turns.Load() != 2 || goal.Reason != "checked" {
		t.Fatalf("goal = %+v after %d automatic turns", goal, f.turns.Load())
	}
}

func TestGoalPausesAtLimitAndResumesOnUserMessage(t *testing.T) {
	f := newFixture(t, verdict(transform.GoalVerdict{Reason: "still red"}))
	f.set("tests pass")
	f.run(store.ChatRunMessage, nil)
	goal := f.waitStatus(store.GoalPaused)
	if f.turns.Load() != MaxAutoTurns || !strings.Contains(goal.Reason, "5 automatic turns") || !strings.Contains(goal.Reason, "still red") {
		t.Fatalf("goal = %+v after %d automatic turns", goal, f.turns.Load())
	}
	// A completion-triggered turn is not the user speaking.
	f.run(store.ChatRunSubagentResume, nil)
	f.waitIdle()
	if f.turns.Load() != MaxAutoTurns {
		t.Fatal("a subagent turn resumed the paused goal")
	}
	f.run(store.ChatRunMessage, nil)
	deadline := time.Now().Add(5 * time.Second)
	for f.turns.Load() != 2*MaxAutoTurns && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if goal = f.waitStatus(store.GoalPaused); f.turns.Load() != 2*MaxAutoTurns {
		t.Fatalf("automatic turns = %d, goal = %+v", f.turns.Load(), goal)
	}
}

func (f *fixture) waitIdle() {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f.runs.Active() > 0 {
		if time.Now().After(deadline) {
			f.t.Fatal("runs did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.goals.wg.Wait()
}

func TestGoalFinalVerdicts(t *testing.T) {
	for want, v := range map[store.GoalStatus]transform.GoalVerdict{
		store.GoalUnfinished: {OK: true, Unfinished: true},
		store.GoalImpossible: {Impossible: true},
	} {
		f := newFixture(t, verdict(v))
		f.set("x")
		f.run(store.ChatRunMessage, nil)
		f.waitStatus(want)
		if f.turns.Load() != 0 {
			t.Fatalf("%s: started a turn", want)
		}
	}
}

func TestGoalPausesOnFailureEvaluatorErrorAndDrain(t *testing.T) {
	f := newFixture(t, verdict(transform.GoalVerdict{}))
	f.set("x")
	f.run(store.ChatRunMessage, errors.New("boom"))
	f.waitStatus(store.GoalPaused)
	f.waitIdle()
	if f.checks.Load() != 0 {
		t.Fatal("a failed turn was evaluated")
	}

	f.evaluate = func(context.Context, uint, string, int) (transform.GoalVerdict, error) {
		return transform.GoalVerdict{}, errors.New("provider down")
	}
	f.set("x")
	f.run(store.ChatRunMessage, nil)
	if goal := f.waitStatus(store.GoalPaused); !strings.Contains(goal.Reason, "provider down") || f.checks.Load() != evaluationAttempts {
		t.Fatalf("goal = %+v after %d checks", goal, f.checks.Load())
	}
	f.waitIdle()

}

func TestDrainingLeavesGoalForLeader(t *testing.T) {
	f := newFixture(t, verdict(transform.GoalVerdict{OK: true}))
	f.halted.Store(true)
	f.set("x")
	f.run(store.ChatRunMessage, nil)
	f.waitIdle()
	// The draining process's own reconcile must not claim the check.
	if err := f.goals.Reconcile(); err != nil {
		t.Fatal(err)
	}
	f.waitStatus(store.GoalActive)
	if f.checks.Load() != 0 {
		t.Fatal("a draining process checked the goal")
	}

	f.halted.Store(false)
	if err := f.goals.Reconcile(); err != nil {
		t.Fatal(err)
	}
	f.waitStatus(store.GoalMet)
}

// Anything the user does while the evaluator runs must win over its verdict.
func TestGoalVerdictLosesToConcurrentChanges(t *testing.T) {
	for name, act := range map[string]func(*fixture){
		"stop":    func(f *fixture) { _, _ = f.goals.Stop(f.session.ID) },
		"clear":   func(f *fixture) { _, _ = f.goals.Clear(f.session.ID) },
		"replace": func(f *fixture) { f.set("another") },
	} {
		t.Run(name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			f := newFixture(t, func(context.Context, uint, string, int) (transform.GoalVerdict, error) {
				close(entered)
				<-release
				return transform.GoalVerdict{Reason: "stale"}, nil
			})
			f.set("original")
			f.run(store.ChatRunMessage, nil)
			<-entered
			act(f)
			close(release)
			f.waitIdle()
			if f.turns.Load() != 0 {
				t.Fatal("a stale verdict started a turn")
			}
			goal, err := f.goals.Get(f.session.ID)
			if err != nil || (goal != nil && goal.Reason == "stale") {
				t.Fatalf("goal = %+v, err = %v", goal, err)
			}
		})
	}
}

func TestGoalYieldsToActiveRunAndSummarizeRechecks(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	first := true
	f := newFixture(t, func(context.Context, uint, string, int) (transform.GoalVerdict, error) {
		if first {
			first = false
			close(entered)
			<-release
			return transform.GoalVerdict{}, nil
		}
		return transform.GoalVerdict{OK: true}, nil
	})
	f.set("x")
	f.run(store.ChatRunMessage, nil)
	<-entered
	finish := make(chan struct{})
	if _, err := f.runs.Start(f.session.ID, 1, store.ChatRunSummarize, nil, func(context.Context, func(chat.StreamEvent)) (*chatrun.Result, error) {
		<-finish
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	close(release)
	f.goals.wg.Wait()
	if f.turns.Load() != 0 {
		t.Fatal("the goal did not yield to the active run")
	}
	close(finish)
	if goal := f.waitStatus(store.GoalMet); goal.Turns != 1 {
		t.Fatalf("summarizing counted as a turn: %+v", goal)
	}
}

func TestGoalWaitsForSubagents(t *testing.T) {
	f := newFixture(t, verdict(transform.GoalVerdict{OK: true}))
	child := store.SubagentRun{ParentSessionID: f.session.ID, ProjectID: 1, Status: store.SubagentRunRunning, Label: "x", Prompt: "x"}
	if err := f.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	f.set("x")
	f.run(store.ChatRunMessage, nil)
	f.waitIdle()
	if f.checks.Load() != 0 {
		t.Fatal("evaluated while a subagent was running")
	}
	if err := f.db.Model(&child).Update("status", store.SubagentRunSucceeded).Error; err != nil {
		t.Fatal(err)
	}
	f.run(store.ChatRunSubagentResume, nil)
	f.waitStatus(store.GoalMet)
}

func TestSetWhileRunningAndValidation(t *testing.T) {
	f := newFixture(t, verdict(transform.GoalVerdict{OK: true}))
	finish := make(chan struct{})
	if _, err := f.runs.Start(f.session.ID, 1, store.ChatRunMessage, nil, func(context.Context, func(chat.StreamEvent)) (*chatrun.Result, error) {
		<-finish
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if prompt := f.begin("x"); prompt != "" {
		t.Fatalf("prompt = %q", prompt)
	}
	close(finish)
	f.waitStatus(store.GoalMet)

	if _, _, err := f.goals.Set(f.session.ID, " "); err == nil {
		t.Fatal("accepted an empty condition")
	}
	parent := uint(1)
	child := store.Session{ProjectID: 1, ParentSubagentRunID: &parent, LastMessageTime: time.Now()}
	if err := f.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.goals.Set(child.ID, "x"); !errors.Is(err, ErrSubagentSession) {
		t.Fatalf("error = %v", err)
	}
}

func TestReconcilePausesOrphanedGoals(t *testing.T) {
	f := newFixture(t, verdict(transform.GoalVerdict{}))
	f.set("x")
	if err := f.goals.Reconcile(); err != nil {
		t.Fatal(err)
	}
	f.waitStatus(store.GoalActive)
	if err := f.db.Create(&store.ChatRun{SessionID: f.session.ID, ProjectID: 1, Kind: store.ChatRunMessage, Status: store.ChatRunInterrupted}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.goals.Reconcile(); err != nil {
		t.Fatal(err)
	}
	f.waitStatus(store.GoalPaused)
}

// A stop that lands after the run was finalized must not be undone by it.
func TestStopWhileRunEndsKeepsGoalPaused(t *testing.T) {
	for name, before := range map[string]func(*fixture){
		"active goal": func(*fixture) {},
		"goal already paused": func(f *fixture) {
			if err := f.goals.pauseSession(f.session.ID, reasonFailed); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, verdict(transform.GoalVerdict{}))
			stop := true
			f.runs.SetOnRunEnded(func(runID, sessionID uint, status store.ChatRunStatus) {
				if stop {
					stop = false
					if _, err := f.goals.Stop(sessionID); err != nil {
						t.Error(err)
					}
				}
				f.goals.OnRunEnded(runID, sessionID, status)
			})
			f.set("x")
			before(f)
			f.run(store.ChatRunMessage, nil)
			f.waitIdle()
			if goal := f.waitStatus(store.GoalPaused); goal.Reason != reasonStopped || f.checks.Load() != 0 {
				t.Fatalf("goal = %+v after %d checks", goal, f.checks.Load())
			}
			// The next message still resumes it.
			f.evaluate = verdict(transform.GoalVerdict{OK: true})
			f.run(store.ChatRunMessage, nil)
			f.waitStatus(store.GoalMet)
		})
	}
}

func TestCancelledSummarizePausesGoal(t *testing.T) {
	f := newFixture(t, verdict(transform.GoalVerdict{}))
	f.set("x")
	started := make(chan struct{})
	run, err := f.runs.Start(f.session.ID, 1, store.ChatRunSummarize, nil, func(ctx context.Context, _ func(chat.StreamEvent)) (*chatrun.Result, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if err := f.runs.Cancel(run.ID); err != nil {
		t.Fatal(err)
	}
	f.waitStatus(store.GoalPaused)
	f.waitIdle()
	if f.checks.Load() != 0 {
		t.Fatal("the goal was checked after the user stopped the run")
	}
}

// The run seen by Set ends before the goal is stored, so its end finds none.
func TestSetChecksGoalWhenRunJustEnded(t *testing.T) {
	f := newFixture(t, verdict(transform.GoalVerdict{OK: true}))
	started, finish := make(chan struct{}), make(chan struct{})
	if _, err := f.runs.Start(f.session.ID, 1, store.ChatRunMessage, nil, func(context.Context, func(chat.StreamEvent)) (*chatrun.Result, error) {
		close(started)
		<-finish
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	<-started
	var armed atomic.Bool
	armed.Store(true)
	if err := f.db.Callback().Query().After("gorm:after_query").Register("test:end_run", func(tx *gorm.DB) {
		if tx.Statement.Table == "chat_runs" && armed.CompareAndSwap(true, false) {
			close(finish)
			f.waitIdle()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if prompt := f.begin("x"); prompt != "" {
		t.Fatalf("prompt = %q, want the busy path", prompt)
	}
	f.waitStatus(store.GoalMet)
}

func TestSetKeepsPreviousGoalWhenRunCannotStart(t *testing.T) {
	f := newFixture(t, verdict(transform.GoalVerdict{}))
	f.set("old")
	_, accept, err := f.goals.Set(f.session.ID, "new")
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("stale leaf")
	if _, err := f.runs.StartAccepted(f.session.ID, 1, store.ChatRunMessage, nil, func(tx *gorm.DB, _ *store.ChatRun) error {
		if err := accept(tx); err != nil {
			return err
		}
		return failure
	}, nil); !errors.Is(err, failure) {
		t.Fatalf("error = %v", err)
	}
	if goal := f.waitStatus(store.GoalActive); goal.Condition != "old" {
		t.Fatalf("goal = %+v", goal)
	}
}

func TestCheckIdleAfterSubagentEndsWithoutRun(t *testing.T) {
	f := newFixture(t, verdict(transform.GoalVerdict{OK: true}))
	child := store.SubagentRun{ParentSessionID: f.session.ID, ProjectID: 1, Status: store.SubagentRunRunning, Label: "x", Prompt: "x"}
	if err := f.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	f.set("x")
	f.run(store.ChatRunMessage, nil)
	f.waitIdle()
	f.goals.CheckIdle(f.session.ID)
	f.goals.wg.Wait()
	if f.checks.Load() != 0 {
		t.Fatal("evaluated while a subagent was running")
	}
	if err := f.db.Model(&child).Update("status", store.SubagentRunCancelled).Error; err != nil {
		t.Fatal(err)
	}
	f.goals.CheckIdle(f.session.ID)
	f.waitStatus(store.GoalMet)
}

func TestReconcileRechecksStaleGoalOnce(t *testing.T) {
	entered, release := make(chan struct{}, 2), make(chan struct{})
	f := newFixture(t, func(context.Context, uint, string, int) (transform.GoalVerdict, error) {
		entered <- struct{}{}
		<-release
		return transform.GoalVerdict{OK: true}, nil
	})
	f.set("x")
	reconcile := func() {
		t.Helper()
		if err := f.goals.Reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	f.goals.wg.Wait()
	if f.checks.Load() != 0 {
		t.Fatal("checked a goal that may still be under evaluation")
	}
	if err := f.db.Model(&store.SessionGoal{}).Where("session_id = ?", f.session.ID).UpdateColumn("updated_at", time.Now().Add(-2*staleAfter)).Error; err != nil {
		t.Fatal(err)
	}
	reconcile()
	<-entered
	reconcile()
	close(release)
	f.waitStatus(store.GoalMet)
	f.goals.wg.Wait()
	if f.checks.Load() != 1 {
		t.Fatalf("checks = %d, want 1", f.checks.Load())
	}
}

// The first turn's run is created before the goal it stores.
func TestReconcilePausesGoalWhoseFirstTurnWasInterrupted(t *testing.T) {
	f := newFixture(t, verdict(transform.GoalVerdict{}))
	run := store.ChatRun{SessionID: f.session.ID, ProjectID: 1, Kind: store.ChatRunMessage, Status: store.ChatRunInterrupted}
	if err := f.db.Create(&run).Error; err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	f.set("x")
	reconcile := func() {
		t.Helper()
		if err := f.goals.Reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	// A run that ended before the goal was set says nothing about it.
	if err := f.db.Model(&run).Update("finished_at", run.CreatedAt).Error; err != nil {
		t.Fatal(err)
	}
	reconcile()
	f.waitStatus(store.GoalActive)
	if err := f.db.Model(&run).Update("finished_at", time.Now().Add(time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	reconcile()
	if goal := f.waitStatus(store.GoalPaused); goal.Reason != reasonInterrupted {
		t.Fatalf("goal = %+v", goal)
	}
}

func TestAutomaticTurnsKeepUserTurnOptions(t *testing.T) {
	f := newFixture(t, func(_ context.Context, _ uint, _ string, turns int) (transform.GoalVerdict, error) {
		return transform.GoalVerdict{OK: turns >= 3}, nil
	})
	f.set("x")
	for _, request := range []map[string]any{
		{"options": map[string]any{"text": "x", "reasoning_effort": "max", "disabled_tools": []string{"web_search"}}},
		{"steering_fallback": true},
	} {
		if err := f.db.Create(&store.ChatRun{SessionID: f.session.ID, ProjectID: 1, Kind: store.ChatRunMessage, Status: store.ChatRunSucceeded, Request: datatypes.NewJSONType(request)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	f.goals.CheckIdle(f.session.ID)
	f.waitStatus(store.GoalMet)
	got := f.options.Load()
	if got == nil || got.ReasoningEffort != "max" || len(got.DisabledTools) != 1 || got.DisabledTools[0] != "web_search" {
		t.Fatalf("options = %+v", got)
	}
}
