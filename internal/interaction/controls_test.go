package interaction

import (
	"context"
	"testing"
	"time"
)

func TestPendingSnapshotDetached(t *testing.T) {
	m := NewManager()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ready := make(chan Request, 1)
	done := make(chan error, 1)
	go func() {
		_, err := m.RequestQuestions(WithReporter(ctx, func(e Event) { ready <- e.Request }), 7, []Question{{ID: "q", Prompt: "Choose", Options: []Option{{ID: "a", Title: "A", Description: "first"}, {ID: "b", Title: "B", Description: "second"}}}})
		done <- err
	}()
	original := <-ready
	r, ok := m.Pending(7)
	if !ok || r.ID != original.ID {
		t.Fatalf("snapshot = %+v, %v", r, ok)
	}
	r.Questions[0].Options[0].ID = "changed"
	r.Questions[0].Prompt = "changed"
	next, _ := m.Pending(7)
	if next.Questions[0].Options[0].ID != "a" || next.Questions[0].Prompt != "Choose" {
		t.Fatal("snapshot aliases manager")
	}
	if err := m.RespondQuestions(7, original.ID, []Answer{{QuestionID: "q", SelectedOptionIDs: []string{"a"}}}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Pending(7); ok {
		t.Fatal("completed request still pending")
	}
}

func TestPermissionResponseRejectsStaleRequest(t *testing.T) {
	m := NewManager()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ready := make(chan Request, 1)
	done := make(chan error, 1)
	go func() {
		done <- m.RequestPermission(WithReporter(ctx, func(e Event) { ready <- e.Request }), 7, "Allow", "details")
	}()
	req := <-ready
	if err := m.RespondPermission(7, req.ID+1, true); err != ErrRequestMismatch {
		t.Fatalf("stale response: %v", err)
	}
	if err := m.RespondPermission(7, req.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
