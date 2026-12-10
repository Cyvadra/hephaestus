package interaction

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRequestPermissionWaitsForApproval(t *testing.T) {
	manager := NewManager()
	events := make(chan Event, 1)
	ctx := WithReporter(context.Background(), func(event Event) { events <- event })
	done := make(chan error, 1)
	go func() { done <- manager.RequestPermission(ctx, 7, "Allow command?", "rm -rf build") }()

	select {
	case event := <-events:
		if event.Type != EventAskPermission || event.Request.SessionID != 7 {
			t.Fatalf("unexpected event: %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("permission request was not reported")
	}
	if err := manager.Respond(7, true); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("request should be approved, got %v", err)
	}
}

func TestRequestPermissionReturnsDenied(t *testing.T) {
	manager := NewManager()
	events := make(chan Event, 1)
	ctx := WithReporter(context.Background(), func(event Event) { events <- event })
	done := make(chan error, 1)
	go func() { done <- manager.RequestPermission(ctx, 9, "Allow command?", "sudo reboot") }()
	<-events
	if err := manager.Respond(9, false); err != nil {
		t.Fatalf("deny: %v", err)
	}
	if err := <-done; !errors.Is(err, ErrDenied) {
		t.Fatalf("expected denial, got %v", err)
	}
	if err := manager.Respond(9, true); !errors.Is(err, ErrNoPending) {
		t.Fatalf("expected no pending request, got %v", err)
	}
}

func TestAutoApproveCanBeEnabledAndDisabledPerSession(t *testing.T) {
	manager := NewManager()
	if err := manager.SetAutoApprove(7, true); err != nil {
		t.Fatalf("set automatic approval: %v", err)
	}

	if err := manager.RequestPermission(context.Background(), 7, "Allow command?", "rm -rf build"); err != nil {
		t.Fatalf("auto-approved request: %v", err)
	}
	if !manager.AutoApprove(7) {
		t.Fatal("session should have automatic approval enabled")
	}
	if manager.AutoApprove(8) {
		t.Fatal("automatic approval must not affect another session")
	}

	if err := manager.SetAutoApprove(7, false); err != nil {
		t.Fatalf("unset automatic approval: %v", err)
	}
	if manager.AutoApprove(7) {
		t.Fatal("session should have automatic approval disabled")
	}
	events := make(chan Event, 1)
	ctx := WithReporter(context.Background(), func(event Event) { events <- event })
	done := make(chan error, 1)
	go func() { done <- manager.RequestPermission(ctx, 7, "Allow command?", "rm -rf build") }()
	<-events
	if err := manager.Respond(7, true); err != nil {
		t.Fatalf("approve after disabling automatic approval: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("request should be approved: %v", err)
	}
}

func TestEnableAutoApproveApprovesPendingRequest(t *testing.T) {
	manager := NewManager()
	events := make(chan Event, 1)
	ctx := WithReporter(context.Background(), func(event Event) { events <- event })
	done := make(chan error, 1)
	go func() { done <- manager.RequestPermission(ctx, 7, "Allow command?", "rm -rf build") }()
	<-events

	if err := manager.EnableAutoApprove(7); err != nil {
		t.Fatalf("enable automatic approval: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("pending request should be approved: %v", err)
	}
}

func TestSubagentInheritsParentAutomaticApproval(t *testing.T) {
	manager := NewManager()
	manager.RegisterSubagent(8, 7)
	if err := manager.SetAutoApprove(7, true); err != nil {
		t.Fatalf("set automatic approval: %v", err)
	}

	if err := manager.RequestPermission(context.Background(), 8, "Allow command?", "test"); err != nil {
		t.Fatalf("inherited auto-approval: %v", err)
	}
	if !manager.AutoApprove(8) {
		t.Fatal("subagent should reflect its parent's live automatic approval policy")
	}
}

func TestSubagentPermissionAutoApprovesByDefault(t *testing.T) {
	manager := NewManager()
	manager.RegisterSubagent(8, 7)
	ctx := WithReporter(context.Background(), func(event Event) {
		t.Errorf("subagent should not prompt, got %s", event.Type)
	})

	if err := manager.RequestPermission(ctx, 8, "Allow command?", "test"); err != nil {
		t.Fatalf("subagent request should be approved: %v", err)
	}
	if manager.AutoApprove(7) {
		t.Fatal("parent approval policy must not change")
	}
}

// TestRequestPermissionHonorsApprovalRacingCancellation guards against a
// Respond that races the caller's context cancellation: the buffered
// decision channel can hold an approval that select's pseudo-random choice
// would otherwise discard in favor of ctx.Done().
func TestRequestPermissionHonorsApprovalRacingCancellation(t *testing.T) {
	manager := NewManager()
	events := make(chan Event, 1)
	ctx, cancel := context.WithCancel(WithReporter(context.Background(), func(event Event) { events <- event }))
	done := make(chan error, 1)
	go func() { done <- manager.RequestPermission(ctx, 11, "Allow command?", "sudo reboot") }()
	<-events

	if err := manager.Respond(11, true); err != nil {
		t.Fatalf("approve: %v", err)
	}
	cancel()

	if err := <-done; err != nil {
		t.Fatalf("expected the delivered approval to win over cancellation, got %v", err)
	}
}

func TestRequestQuestionsReturnsStructuredAnswers(t *testing.T) {
	manager := NewManager()
	events := make(chan Event, 1)
	ctx := WithReporter(context.Background(), func(event Event) { events <- event })
	questions := []Question{{
		ID: "stack", Prompt: "Choose a stack", MultiSelect: true,
		Options: []Option{{ID: "go", Title: "Go", Description: "Compiled"}, {ID: "ts", Title: "TypeScript", Description: "Typed"}},
	}}
	done := make(chan struct {
		answers []Answer
		err     error
	}, 1)
	go func() {
		answers, err := manager.RequestQuestions(ctx, 7, questions)
		done <- struct {
			answers []Answer
			err     error
		}{answers, err}
	}()

	event := <-events
	if event.Type != EventAskQuestions || event.Request.Kind != "questions" || len(event.Request.Questions) != 1 {
		t.Fatalf("unexpected event: %+v", event)
	}
	answers := []Answer{{QuestionID: "stack", SelectedOptionIDs: []string{"go"}, CustomText: " Also use SQL. "}}
	if err := manager.RespondQuestions(7, event.Request.ID, answers); err != nil {
		t.Fatalf("respond questions: %v", err)
	}
	result := <-done
	if result.err != nil || len(result.answers) != 1 || result.answers[0].CustomText != "Also use SQL." {
		t.Fatalf("unexpected result: %+v, %v", result.answers, result.err)
	}
}

func TestRespondQuestionsRejectsStaleOrInvalidAnswer(t *testing.T) {
	manager := NewManager()
	events := make(chan Event, 1)
	ctx, cancel := context.WithCancel(WithReporter(context.Background(), func(event Event) { events <- event }))
	defer cancel()
	go func() {
		_, _ = manager.RequestQuestions(ctx, 7, []Question{{ID: "q", Prompt: "Pick", Options: []Option{{ID: "a", Title: "A", Description: "First"}, {ID: "b", Title: "B", Description: "Second"}}}})
	}()
	event := <-events
	if err := manager.RespondQuestions(7, event.Request.ID+1, nil); !errors.Is(err, ErrRequestMismatch) {
		t.Fatalf("expected stale id rejection, got %v", err)
	}
	if err := manager.RespondQuestions(7, event.Request.ID, []Answer{{QuestionID: "q", SelectedOptionIDs: []string{"unknown"}}}); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("expected invalid answer rejection, got %v", err)
	}
}
