package tooltask

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func newService(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	oldSync, oldWait := syncInterval, waitInterval
	syncInterval, waitInterval = 10*time.Millisecond, 5*time.Millisecond
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "task.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&store.Session{}, &store.ToolTask{}, &store.ToolEvent{}, &store.APIInstance{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO sessions (id, project_id) VALUES (7, 1), (8, 1)").Error; err != nil {
		t.Fatal(err)
	}
	s := New(db)
	t.Cleanup(func() {
		s.Shutdown()
		_ = sqlDB.Close()
		syncInterval, waitInterval = oldSync, oldWait
	})
	return s, db
}

func start(t *testing.T, s *Service, ctx context.Context, call toolkit.AsyncCall, run func(context.Context) *toolkit.ToolResult) uint {
	t.Helper()
	call.SessionID, call.Tool = 7, "stub"
	id, err := s.StartAsync(ctx, call, run)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func untilCancelled(ctx context.Context) *toolkit.ToolResult {
	<-ctx.Done()
	return toolkit.ErrorResult("stopped")
}

func await(t *testing.T, s *Service, id uint, want store.ToolTaskStatus) store.ToolTask {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		task, err := s.get(7, id)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status == want {
			return *task
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("task %d never became %s", id, want)
	return store.ToolTask{}
}

func events(t *testing.T, db *gorm.DB, pendingOnly bool) []store.ToolEvent {
	t.Helper()
	query := db
	if pendingOnly {
		query = query.Where("consumed_at IS NULL")
	}
	var out []store.ToolEvent
	if err := query.Find(&out).Error; err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTaskOutlivesItsTurnAndNotifies(t *testing.T) {
	s, db := newService(t)
	completed, ended := make(chan uint, 1), make(chan uint, 1)
	s.SetOnCompletion(func(id uint) { completed <- id })
	s.SetOnEnded(func(id uint) { ended <- id })
	turn, endTurn := context.WithCancel(toolkit.WithWorkspace(context.Background(), "/work"))
	release := make(chan struct{})
	id := start(t, s, turn, toolkit.AsyncCall{}, func(ctx context.Context) *toolkit.ToolResult {
		if workspace, _ := toolkit.WorkspaceFromContext(ctx); workspace != "/work" {
			t.Errorf("workspace = %q", workspace)
		}
		toolkit.ReportDetail(ctx, "resume-id")
		toolkit.ReportOutput(ctx, "half way\x00")
		<-release
		if ctx.Err() != nil {
			t.Error("the task ended with its turn")
		}
		return toolkit.NewToolResult(strings.Repeat("x", maxNoticeBytes+1))
	})
	endTurn()
	deadline := time.Now().Add(5 * time.Second)
	for {
		task, err := s.Get(7, id)
		if err != nil {
			t.Fatal(err)
		}
		if task.Output == "half way" && task.Detail == "resume-id" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("progress not saved: %+v", task)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	if got := <-completed; got != 7 {
		t.Fatalf("completed session %d", got)
	}
	<-ended
	pending := events(t, db, true)
	if len(pending) != 1 {
		t.Fatalf("events = %+v", pending)
	}
	var got notice
	if err := json.Unmarshal(pending[0].Payload, &got); err != nil {
		t.Fatal(err)
	}
	if got.TaskID != id || got.Status != store.ToolTaskSucceeded || got.Detail != "resume-id" || !got.Truncated || len(got.Result) > maxNoticeBytes {
		t.Fatalf("notice = %+v", got)
	}
	// Another session can neither read the task nor consume its event.
	if _, err := s.Get(8, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign get: %v", err)
	}
	if len(events(t, db, true)) != 1 {
		t.Fatal("foreign get consumed the event")
	}
}

func TestWaitClaimsTheNotification(t *testing.T) {
	s, db := newService(t)
	release := make(chan struct{})
	id := start(t, s, context.Background(), toolkit.AsyncCall{}, func(context.Context) *toolkit.ToolResult {
		<-release
		return toolkit.ErrorResult("bad")
	})
	task, err := s.Wait(context.Background(), 7, id, 20*time.Millisecond)
	if err != nil || task.Terminal() {
		t.Fatalf("wait past its timeout = %+v, %v", task, err)
	}
	close(release)
	task, err = s.Wait(context.Background(), 7, id, 5*time.Second)
	if err != nil || task.Status != store.ToolTaskFailed || task.Result != "bad" {
		t.Fatalf("wait = %+v, %v", task, err)
	}
	// Claimed for the reader, but consumed only once its turn is stored.
	got := events(t, db, true)
	if len(got) != 1 || got[0].ClaimedAt == nil || task.NoticeID != got[0].ID {
		t.Fatalf("notice %d, events %+v", task.NoticeID, got)
	}
}

func TestStop(t *testing.T) {
	s, db := newService(t)
	ended := make(chan uint, 2)
	s.SetOnEnded(func(id uint) { ended <- id })
	id := start(t, s, context.Background(), toolkit.AsyncCall{}, untilCancelled)
	if err := s.Stop(8, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign stop: %v", err)
	}
	if err := s.Stop(7, id); err != nil {
		t.Fatal(err)
	}
	if task := await(t, s, id, store.ToolTaskCancelled); task.Result != "stopped" {
		t.Fatalf("task = %+v", task)
	}
	<-ended
	if err := s.Stop(7, id); !errors.Is(err, ErrFinished) {
		t.Fatalf("second stop: %v", err)
	}

	// A stop issued in another process reaches the owner through the row.
	id = start(t, s, context.Background(), toolkit.AsyncCall{}, untilCancelled)
	if err := New(db).Stop(7, id); err != nil {
		t.Fatal(err)
	}
	await(t, s, id, store.ToolTaskCancelled)
	got := events(t, db, true)
	if len(got) != 2 || got[0].Kind != store.ToolEventTaskCancelled || got[1].Kind != store.ToolEventTaskCancelled {
		t.Fatalf("stopped tasks left events %+v", got)
	}
}

func TestOutcomeIsRetriedUntilStored(t *testing.T) {
	oldMin := finishRetryMin
	finishRetryMin = 10 * time.Millisecond
	t.Cleanup(func() { finishRetryMin = oldMin })
	s, db := newService(t)
	var failures atomic.Int32
	if err := db.Callback().Update().Before("gorm:update").Register("test:outage", func(tx *gorm.DB) {
		if failures.Add(1) <= 3 {
			_ = tx.AddError(errors.New("outage"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	id := start(t, s, context.Background(), toolkit.AsyncCall{}, func(context.Context) *toolkit.ToolResult { return toolkit.NewToolResult("ok") })
	if task := await(t, s, id, store.ToolTaskSucceeded); task.Result != "ok" {
		t.Fatalf("task = %+v", task)
	}
	if len(events(t, db, true)) != 1 {
		t.Fatal("no completion event")
	}
}

func TestAwaitingInputIsNotSuccess(t *testing.T) {
	s, db := newService(t)
	id := start(t, s, context.Background(), toolkit.AsyncCall{}, func(context.Context) *toolkit.ToolResult {
		return &toolkit.ToolResult{ForLLM: "Password:", AwaitingInput: true}
	})
	await(t, s, id, store.ToolTaskAwaitingInput)
	if got := events(t, db, true); len(got) != 1 || got[0].Kind != store.ToolEventTask {
		t.Fatalf("events = %+v", got)
	}
}

func TestCancelByChatRunStopsOnlyItsTasks(t *testing.T) {
	s, _ := newService(t)
	one, two := uint(1), uint(2)
	mine := start(t, s, context.Background(), toolkit.AsyncCall{ChatRunID: &one}, untilCancelled)
	other := start(t, s, context.Background(), toolkit.AsyncCall{ChatRunID: &two}, untilCancelled)
	s.CancelByChatRun(one)
	await(t, s, mine, store.ToolTaskCancelled)
	if task, _ := s.get(7, other); task.Status != store.ToolTaskRunning {
		t.Fatalf("task of another turn is %s", task.Status)
	}
	// A turn already cancelled when its task starts must not leave it running.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	await(t, s, start(t, s, ctx, toolkit.AsyncCall{}, untilCancelled), store.ToolTaskCancelled)
}

func TestRunningLimit(t *testing.T) {
	s, _ := newService(t)
	for range MaxRunningPerSession {
		start(t, s, context.Background(), toolkit.AsyncCall{}, untilCancelled)
	}
	if _, err := s.StartAsync(context.Background(), toolkit.AsyncCall{SessionID: 7, Tool: "stub"}, untilCancelled); err == nil {
		t.Fatal("started more tasks than allowed")
	}
	if _, err := s.StartAsync(context.Background(), toolkit.AsyncCall{SessionID: 8, Tool: "stub"}, untilCancelled); err != nil {
		t.Fatalf("another session was limited: %v", err)
	}
}

func TestShutdownAndReconcileNotifyInterrupted(t *testing.T) {
	s, db := newService(t)
	s.SetOnCompletion(func(uint) { t.Error("started a turn while shutting down") })
	id := start(t, s, context.Background(), toolkit.AsyncCall{}, untilCancelled)
	s.Shutdown()
	await(t, s, id, store.ToolTaskInterrupted)
	if _, err := s.StartAsync(context.Background(), toolkit.AsyncCall{SessionID: 7, Tool: "stub"}, untilCancelled); err == nil {
		t.Fatal("started a task after shutdown")
	}

	orphan := store.ToolTask{SessionID: 7, Tool: "stub", Status: store.ToolTaskRunning, OwnerInstance: "dead"}
	live := store.ToolTask{SessionID: 7, Tool: "stub", Status: store.ToolTaskRunning, OwnerInstance: "live"}
	if err := db.Create(&store.APIInstance{ID: "live", HeartbeatAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&orphan).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&live).Error; err != nil {
		t.Fatal(err)
	}
	next := New(db)
	for range 2 {
		if err := next.Reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	await(t, s, orphan.ID, store.ToolTaskInterrupted)
	if task, _ := s.get(7, live.ID); task.Status != store.ToolTaskRunning {
		t.Fatalf("a live peer's task was reconciled: %s", task.Status)
	}
	if got := events(t, db, true); len(got) != 2 {
		t.Fatalf("events = %d, want one per interrupted task", len(got))
	}
}
