// Package runctrl owns the cancellation lifecycle shared by the long-running
// executors (workflows and jobs): a registry of active runs and their cancel
// functions, plus the terminal-state guard used by Cancel. It removes the
// duplicated mu/ctrl/cancel/reconcile scaffolding that each executor used to
// carry on its own.
package runctrl

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"gorm.io/gorm"
)

// ErrNotActive is returned by Cancel when the run has no live executor handle
// registered (it is finishing, or its executor was never started).
var ErrNotActive = errors.New("runctrl: run has no active cancel handle")

// TerminalRow is a persisted run row that knows whether it has finished.
type TerminalRow interface {
	Terminal() bool
}

// Controller tracks the active runs of one executor type. It is safe for
// concurrent use.
type Controller struct {
	mu   sync.Mutex
	ctrl map[uint]context.CancelFunc
	// closed is set by Shutdown; runs registered afterwards are cancelled
	// at once, so work started concurrently with shutdown still stops.
	closed bool
}

// New creates an empty Controller.
func New() *Controller {
	return &Controller{ctrl: map[uint]context.CancelFunc{}}
}

// Register records the cancel function for a run. Registering an existing id
// replaces its handle. After Shutdown the run is cancelled immediately; it
// is still recorded so the executor's deferred Release stays balanced.
func (c *Controller) Register(id uint, cancel context.CancelFunc) {
	c.mu.Lock()
	c.ctrl[id] = cancel
	closed := c.closed
	c.mu.Unlock()
	if closed {
		cancel()
	}
}

// Cancel cancels an active run. It does not remove the handle; the executor's
// deferred Release does. It returns ErrNotActive when no live handle exists.
func (c *Controller) Cancel(id uint) error {
	c.mu.Lock()
	cancel, ok := c.ctrl[id]
	c.mu.Unlock()
	if !ok {
		return ErrNotActive
	}
	cancel()
	return nil
}

// Release cancels and forgets a run. It is idempotent and safe to defer.
func (c *Controller) Release(id uint) {
	c.mu.Lock()
	cancel, ok := c.ctrl[id]
	if ok {
		delete(c.ctrl, id)
	}
	c.mu.Unlock()
	if ok {
		cancel()
	}
}

// Active reports how many runs currently hold a cancel handle. A draining
// process polls it to learn when its in-flight work has finished.
func (c *Controller) Active() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.ctrl)
}

// Shutdown cancels every active run and every run registered later. Used
// during process shutdown; workers observe cancellation and finalize their
// run statuses.
func (c *Controller) Shutdown() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for _, cancel := range c.ctrl {
		cancel()
	}
}

// CancelRun is the persisted-run cancellation shared by the job and workflow
// services: load the row into run, reject finished runs, then cancel the
// live handle. errNotFound/errFinished are the caller's API sentinels.
func (c *Controller) CancelRun(db *gorm.DB, run TerminalRow, id uint, errNotFound, errFinished error) error {
	if err := db.First(run, id).Error; err != nil {
		return errNotFound
	}
	if run.Terminal() {
		return fmt.Errorf("%w: run %d already finished", errFinished, id)
	}
	if err := c.Cancel(id); err != nil {
		// The run exists but has no live executor handle: it is finishing or
		// has not been picked up yet, so it is no longer cancellable.
		return fmt.Errorf("%w: run %d is not actively executing", errFinished, id)
	}
	return nil
}
