// Package resume delivers background-subagent and tool completion events to their
// root parent session as durable user messages. It is the delivery half of
// the completion outbox: when a session is idle it auto-triggers a fresh
// turn that feeds the completions in; when a turn is already running it
// releases the lease so the in-flight turn's steer path consumes them.
package resume

import (
	"context"
	"fmt"
	"log"

	"github.com/Cyvadra/hephaestus/internal/agent"
	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/subagent"
	"gorm.io/gorm"
)

// maxFailedResumes bounds back-to-back completion-triggered turns that did not
// succeed. A failed turn returns its completions to the outbox, so without a
// bound a provider outage or a user's cancellation would restart it forever.
const maxFailedResumes = 3

// Dispatcher claims pending completion events for a session and, when the
// session is idle, starts a background turn that persists them as a user
// message and answers them.
type Dispatcher struct {
	db       *gorm.DB
	sessions *session.Service
	source   Source
	chatRuns *chatrun.Service
	pipeline *chat.Pipeline
	// maxResumes bounds back-to-back completion-triggered turns of any
	// outcome; zero means no limit.
	maxResumes int
}

// SetMaxResumes limits how many completion-triggered turns may run back to
// back without another turn, such as one from the user. Zero means no limit.
func (d *Dispatcher) SetMaxResumes(limit int) { d.maxResumes = limit }

// Source claims and releases durable completion notifications, e.g. a
// subagent.Service or a toolevent.Combined.
type Source interface {
	ClaimNotifications(uint) ([]agent.Notification, error)
	ReleaseNotifications([]uint) error
	PendingSessionIDs() ([]uint, error)
}

func New(db *gorm.DB, sessions *session.Service, source Source, chatRuns *chatrun.Service, pipeline *chat.Pipeline) *Dispatcher {
	return &Dispatcher{db: db, sessions: sessions, source: source, chatRuns: chatRuns, pipeline: pipeline}
}

// Deliver claims and delivers the pending completion notifications for
// sessionID. It is safe to call concurrently: chatrun's partial unique index
// enforces one active run per session, so a loser of a race releases its
// lease for the winner's steer path to consume.
func (d *Dispatcher) Deliver(sessionID uint) {
	notifications, err := d.source.ClaimNotifications(sessionID)
	if err != nil || len(notifications) == 0 {
		return
	}
	ids := make([]uint, len(notifications))
	quiet := true
	for i := range notifications {
		ids[i] = notifications[i].ID
		quiet = quiet && notifications[i].Quiet
	}
	release := func() {
		if err := d.source.ReleaseNotifications(ids); err != nil {
			log.Printf("resume: release notifications for session %d: %v", sessionID, err)
		}
	}

	if quiet {
		// Nothing here is worth a turn; the next one picks these up.
		release()
		return
	}
	sess, err := d.sessions.Get(sessionID)
	if err != nil {
		release()
		return
	}
	if limited, err := d.limited(sessionID); err == nil && limited {
		// Leave the events for the next human turn's steer path.
		release()
		return
	}
	// A turn already in flight consumes these through its steer path, so
	// yield to it rather than letting the insert below fail on the active-run
	// index. That conflict is still handled as the race fallback, but taking
	// it as the ordinary path logged the whole notification payload at ERROR
	// on every spawn-plus-await.
	if _, err := d.chatRuns.ActiveForSession(sessionID); err == nil {
		release()
		return
	}

	text := subagent.FormatNotifications(notifications)
	request := map[string]any{"text": text}
	_, err = d.chatRuns.Start(sessionID, sess.ProjectID, store.ChatRunSubagentResume, request, func(ctx context.Context, onDelta func(chat.StreamEvent)) (*chatrun.Result, error) {
		result, runErr := d.pipeline.Run(ctx, sessionID, text, chat.TurnOptions{OnDelta: onDelta, NotificationIDs: ids})
		if result == nil {
			return &chatrun.Result{}, runErr
		}
		var finalMessageID *uint
		if result.Message != nil {
			finalMessageID = &result.Message.ID
		}
		return &chatrun.Result{FinalMessageID: finalMessageID, Response: map[string]any{"message": result.Message}}, runErr
	})
	if err != nil {
		release()
	}
}

// limited reports whether completions must wait for the next other turn.
func (d *Dispatcher) limited(sessionID uint) (bool, error) {
	var runs []store.ChatRun
	if err := d.db.Select("kind", "status").Where("session_id = ?", sessionID).Order("id desc").
		Limit(max(maxFailedResumes, d.maxResumes)).Find(&runs).Error; err != nil {
		return false, fmt.Errorf("resume: count runs: %w", err)
	}
	resumes, failed := 0, 0
	for _, run := range runs {
		if run.Kind != store.ChatRunSubagentResume {
			break
		}
		if failed == resumes && run.Status != store.ChatRunSucceeded {
			failed++
		}
		resumes++
	}
	return failed >= maxFailedResumes || (d.maxResumes > 0 && resumes >= d.maxResumes), nil
}

// Sweep delivers pending completion events for every session. It is intended
// for startup, after Reconcile has rebuilt events for runs interrupted by a
// restart.
func (d *Dispatcher) Sweep() error {
	sessionIDs, err := d.source.PendingSessionIDs()
	if err != nil {
		return fmt.Errorf("resume: list pending sessions: %w", err)
	}
	for _, id := range sessionIDs {
		d.Deliver(id)
	}
	return nil
}
