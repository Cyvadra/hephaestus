// Package tooltask runs tool calls in the background and owns their durable
// lifecycle. When a task ends, its completion event joins the tool-event
// outbox, which delivers it to the session and wakes the session if idle.
package tooltask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/Cyvadra/hephaestus/internal/runctrl"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
	"github.com/Cyvadra/hephaestus/internal/transform"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

var (
	ErrNotFound = errors.New("tooltask: task not found")
	ErrFinished = errors.New("tooltask: task already finished")
)

const (
	// MaxRunningPerSession bounds a session's concurrent background calls.
	MaxRunningPerSession = 8

	maxArgumentBytes = 16 << 10
	maxOutputBytes   = 16 << 10
	maxResultBytes   = 192 << 10
	// maxNoticeBytes bounds the result carried by a completion notice; the
	// rest is read with the tool_task tool.
	maxNoticeBytes = 8 << 10
	maxListed      = 50
)

// Intervals; variables so tests can shorten them.
var (
	// syncInterval paces saving streamed output and noticing a stop
	// requested through another process.
	syncInterval = 2 * time.Second
	waitInterval = 200 * time.Millisecond
	// finishRetryMin and finishRetryMax pace storing an outcome that could
	// not be saved.
	finishRetryMin = time.Second
	finishRetryMax = 30 * time.Second
)

// notice is the payload of a completion event.
type notice struct {
	TaskID    uint                 `json:"task_id"`
	Tool      string               `json:"tool"`
	Status    store.ToolTaskStatus `json:"status"`
	Detail    string               `json:"detail,omitempty"`
	Result    string               `json:"result"`
	Truncated bool                 `json:"truncated,omitempty"`
}

// Service runs background tool calls.
type Service struct {
	db   *gorm.DB
	ctrl *runctrl.Controller

	mu      sync.Mutex
	closing bool
	// stopping is closed when closing is set.
	stopping chan struct{}
	wg       sync.WaitGroup

	onCompletion func(sessionID uint)
	onEnded      func(sessionID uint)
}

func New(db *gorm.DB) *Service {
	return &Service{db: db, ctrl: runctrl.New(), stopping: make(chan struct{})}
}

// SetOnCompletion registers a callback run once a task's completion event is
// durable, typically to deliver it.
func (s *Service) SetOnCompletion(fn func(sessionID uint)) { s.onCompletion = fn }

// SetOnEnded registers a callback run after onCompletion for every task that
// ended, including stopped ones, whose event starts no turn.
func (s *Service) SetOnEnded(fn func(sessionID uint)) { s.onEnded = fn }

// StartAsync implements toolkit.AsyncStarter.
func (s *Service) StartAsync(ctx context.Context, call toolkit.AsyncCall, run func(context.Context) *toolkit.ToolResult) (uint, error) {
	task := &store.ToolTask{
		SessionID: call.SessionID, ChatRunID: call.ChatRunID, ToolCallID: call.ToolCallID, Tool: call.Tool,
		Arguments: transform.SanitizeText(transform.LimitTextBytes(call.Arguments, maxArgumentBytes)),
		Status:    store.ToolTaskRunning, StartedAt: time.Now(),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return 0, errors.New("the server is shutting down")
	}
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if _, err := store.LockSession(tx, call.SessionID); err != nil {
			return fmt.Errorf("load session: %w", err)
		}
		var running int64
		if err := tx.Model(&store.ToolTask{}).Where("session_id = ? AND status = ?", call.SessionID, store.ToolTaskRunning).Count(&running).Error; err != nil {
			return err
		}
		if running >= MaxRunningPerSession {
			return fmt.Errorf("%d background calls are already running in this session; wait for one or stop one with tool_task", running)
		}
		return tx.Create(task).Error
	}); err != nil {
		return 0, err
	}
	taskCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s.ctrl.Register(task.ID, cancel)
	if ctx.Err() != nil {
		// The turn was cancelled while the task was being created, possibly
		// too late for CancelByChatRun to see it.
		cancel()
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.ctrl.Release(task.ID)
		s.execute(taskCtx, cancel, task, run)
	}()
	return task.ID, nil
}

// progress collects what a running task reports.
type progress struct {
	mu     sync.Mutex
	output string
	detail string
	dirty  bool
}

func (p *progress) addOutput(chunk string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.output += chunk
	// Trim in steps, so a chatty tool does not copy the tail on every write.
	if len(p.output) > 2*maxOutputBytes {
		p.output = transform.TrimUTF8Suffix(p.output, maxOutputBytes)
	}
	p.dirty = true
}

func (p *progress) setDetail(detail string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.detail, p.dirty = detail, true
}

// take returns the columns to save, or nil when nothing changed.
func (p *progress) take() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.dirty {
		return nil
	}
	p.dirty = false
	return map[string]any{
		"output": transform.SanitizeText(transform.TrimUTF8Suffix(p.output, maxOutputBytes)),
		"detail": transform.SanitizeText(p.detail),
	}
}

func (s *Service) execute(ctx context.Context, cancel context.CancelFunc, task *store.ToolTask, run func(context.Context) *toolkit.ToolResult) {
	var live progress
	ctx = toolkit.WithOutputReporter(ctx, live.addOutput)
	ctx = toolkit.WithDetailReporter(ctx, live.setDetail)

	finished := make(chan *toolkit.ToolResult, 1)
	go func() { finished <- run(ctx) }()
	ticker := time.NewTicker(syncInterval)
	defer ticker.Stop()
	var result *toolkit.ToolResult
	for result == nil {
		select {
		case result = <-finished:
			if result == nil {
				result = toolkit.ErrorResult("the tool returned no result")
			}
		case <-ticker.C:
			s.sync(task.ID, &live, cancel)
		}
	}
	s.save(task.ID, &live)

	status := store.ToolTaskSucceeded
	switch {
	case ctx.Err() != nil && s.isClosing():
		status = store.ToolTaskInterrupted
	case ctx.Err() != nil:
		status = store.ToolTaskCancelled
	case result.IsError:
		status = store.ToolTaskFailed
	case result.AwaitingInput:
		status = store.ToolTaskAwaitingInput
	}
	s.finishWithRetry(task.ID, status, result.ContentForLLM())
}

// finishWithRetry stores the outcome, retrying until it succeeds: nothing else
// ends a task whose process is alive. On shutdown it tries once more and
// leaves the task to the next leader's Reconcile.
func (s *Service) finishWithRetry(taskID uint, status store.ToolTaskStatus, result string) {
	delay := finishRetryMin
	for {
		last := s.isClosing()
		err := s.finish(taskID, status, result)
		if err == nil {
			return
		}
		log.Printf("tooltask: finalize task %d: %v", taskID, err)
		if last {
			return
		}
		select {
		case <-time.After(delay):
		case <-s.stopping:
		}
		delay = min(2*delay, finishRetryMax)
	}
}

// sync saves new progress and applies a stop requested in the database.
func (s *Service) sync(taskID uint, live *progress, cancel context.CancelFunc) {
	s.save(taskID, live)
	var row store.ToolTask
	if err := s.db.Select("cancel_requested").First(&row, taskID).Error; err != nil {
		log.Printf("tooltask: check task %d: %v", taskID, err)
	} else if row.CancelRequested {
		cancel()
	}
}

func (s *Service) save(taskID uint, live *progress) {
	if updates := live.take(); updates != nil {
		if err := s.db.Model(&store.ToolTask{}).Where("id = ?", taskID).Updates(updates).Error; err != nil {
			log.Printf("tooltask: save progress of task %d: %v", taskID, err)
		}
	}
}

func (s *Service) isClosing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closing
}

// finish stores a task's outcome and its completion event. The event of a
// stopped task waits for the session's next turn instead of starting one.
func (s *Service) finish(taskID uint, status store.ToolTaskStatus, result string) error {
	result = transform.SanitizeText(transform.LimitTextBytes(result, maxResultBytes))
	var task store.ToolTask
	ended := false
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		update := tx.Model(&store.ToolTask{}).Where("id = ? AND status = ?", taskID, store.ToolTaskRunning).
			Updates(map[string]any{"status": status, "result": result, "finished_at": &now})
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected == 0 {
			return nil // Already reconciled by another process.
		}
		ended = true
		if err := tx.First(&task, taskID).Error; err != nil {
			return err
		}
		return createEvent(tx, task)
	}); err != nil {
		return err
	}
	// While shutting down, the next leader delivers the event instead.
	if !ended || s.isClosing() {
		return nil
	}
	if status != store.ToolTaskCancelled && s.onCompletion != nil {
		s.onCompletion(task.SessionID)
	}
	if s.onEnded != nil {
		s.onEnded(task.SessionID)
	}
	return nil
}

func createEvent(tx *gorm.DB, task store.ToolTask) error {
	payload, err := json.Marshal(notice{
		TaskID: task.ID, Tool: task.Tool, Status: task.Status, Detail: task.Detail,
		Result: transform.LimitTextBytes(task.Result, maxNoticeBytes), Truncated: len(task.Result) > maxNoticeBytes,
	})
	if err != nil {
		return err
	}
	kind := store.ToolEventTask
	if task.Status == store.ToolTaskCancelled {
		kind = store.ToolEventTaskCancelled
	}
	return tx.Create(&store.ToolEvent{SessionID: task.SessionID, Kind: kind, TaskID: &task.ID, Payload: datatypes.JSON(payload)}).Error
}

// List returns a session's newest tasks without their output and results.
func (s *Service) List(sessionID uint) ([]store.ToolTask, error) {
	var tasks []store.ToolTask
	err := s.db.Omit("output", "result").Where("session_id = ?", sessionID).Order("id desc").Limit(maxListed).Find(&tasks).Error
	return tasks, err
}

func (s *Service) get(sessionID, taskID uint) (*store.ToolTask, error) {
	var task store.ToolTask
	err := s.db.Where("session_id = ?", sessionID).First(&task, taskID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &task, err
}

// Get returns a session's task. Reading a finished task claims its pending
// completion event and returns it as NoticeID, since the caller now has the
// result. The caller acknowledges it once the result is stored; otherwise the
// event is delivered after its lease.
func (s *Service) Get(sessionID, taskID uint) (*store.ToolTask, error) {
	task, err := s.get(sessionID, taskID)
	if err != nil || !task.Terminal() {
		return task, err
	}
	var ids []uint
	pending := s.db.Model(&store.ToolEvent{}).Where("task_id = ? AND consumed_at IS NULL", taskID)
	if err := pending.Session(&gorm.Session{}).Pluck("id", &ids).Error; err != nil || len(ids) == 0 {
		return task, err
	}
	task.NoticeID = ids[0]
	return task, pending.Session(&gorm.Session{}).Update("claimed_at", time.Now()).Error
}

// Wait returns the task once it ends, or as it is when timeout passes.
func (s *Service) Wait(ctx context.Context, sessionID, taskID uint, timeout time.Duration) (*store.ToolTask, error) {
	// Polling the row also covers a task owned by a draining process.
	ticker := time.NewTicker(waitInterval)
	defer ticker.Stop()
	deadline := time.After(timeout)
	for {
		task, err := s.Get(sessionID, taskID)
		if err != nil || task.Terminal() {
			return task, err
		}
		select {
		case <-ticker.C:
		case <-deadline:
			return s.Get(sessionID, taskID)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Stop asks a running task to stop. It ends once its tool has returned.
func (s *Service) Stop(sessionID, taskID uint) error {
	task, err := s.get(sessionID, taskID)
	if err != nil {
		return err
	}
	if task.Terminal() {
		return ErrFinished
	}
	return s.cancel(taskID)
}

func (s *Service) cancel(taskID uint) error {
	if s.ctrl.Cancel(taskID) == nil {
		return nil
	}
	// Another process owns the task; it notices the request on its next sync.
	return s.db.Model(&store.ToolTask{}).Where("id = ? AND status = ?", taskID, store.ToolTaskRunning).Update("cancel_requested", true).Error
}

// CancelByChatRun stops the running tasks a cancelled chat turn started. Tasks
// from earlier turns are unaffected.
func (s *Service) CancelByChatRun(chatRunID uint) {
	var ids []uint
	if err := s.db.Model(&store.ToolTask{}).Where("chat_run_id = ? AND status = ?", chatRunID, store.ToolTaskRunning).Pluck("id", &ids).Error; err != nil {
		log.Printf("tooltask: list tasks of cancelled chat run %d: %v", chatRunID, err)
		return
	}
	for _, id := range ids {
		if err := s.cancel(id); err != nil {
			log.Printf("tooltask: stop task %d of cancelled chat run %d: %v", id, chatRunID, err)
		}
	}
}

// Reconcile ends tasks whose process is gone, so their sessions learn of it.
func (s *Service) Reconcile() error {
	var ids []uint
	if err := s.db.Model(&store.ToolTask{}).Scopes(store.Orphaned).Where("status = ?", store.ToolTaskRunning).Pluck("id", &ids).Error; err != nil {
		return fmt.Errorf("tooltask: list orphaned tasks: %w", err)
	}
	for _, id := range ids {
		if err := s.finish(id, store.ToolTaskInterrupted, "The server stopped before this call finished. Its work may be incomplete."); err != nil {
			return fmt.Errorf("tooltask: reconcile task %d: %w", id, err)
		}
	}
	return nil
}

// Active reports how many tasks this process is running.
func (s *Service) Active() int { return s.ctrl.Active() }

// Shutdown stops every task, marking it interrupted, and waits for them.
func (s *Service) Shutdown() {
	s.mu.Lock()
	if !s.closing {
		s.closing = true
		close(s.stopping)
	}
	s.mu.Unlock()
	s.ctrl.Shutdown()
	s.wg.Wait()
}
