package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/store"
	"gorm.io/datatypes"
)

type syncTurn = func(context.Context, func(chat.StreamEvent)) (*chat.TurnResult, error)

// Synchronous turns must be visible to goals: they hold the session's run slot
// while they work and report their end.
func TestSynchronousTurnIsAChatRun(t *testing.T) {
	server := newSessionTestServer(t)
	sess := server.createTestSession(t, `{"concierge":"`+authorizationTestConcierge+`","project":"`+authorizationTestProject+`"}`)
	ended := make(chan store.ChatRunStatus, 8)
	server.chatRuns.SetOnRunEnded(func(_, _ uint, status store.ChatRunStatus) { ended <- status })
	t.Cleanup(server.chatRuns.Shutdown)
	send := func(ctx context.Context, turn syncTurn) (*chat.TurnResult, bool, *httptest.ResponseRecorder) {
		c, recorder := newRunContext(http.MethodPost, "/", "", sessionParams(sess.ID))
		c.Request = c.Request.WithContext(ctx)
		result, ok := server.runTurnAndWait(c, sess.ID, store.ChatRunMessage, nil, turn)
		return result, ok, recorder
	}
	want := func(status store.ChatRunStatus) {
		t.Helper()
		select {
		case got := <-ended:
			if got != status {
				t.Fatalf("run ended %s, want %s", got, status)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the run's end was not reported")
		}
	}

	reply := &store.ChatMessage{Content: "reply"}
	result, ok, _ := send(context.Background(), func(context.Context, func(chat.StreamEvent)) (*chat.TurnResult, error) {
		if _, err := server.chatRuns.ActiveForSession(sess.ID); err != nil {
			t.Errorf("no active run during the turn: %v", err)
		}
		_, ok, recorder := send(context.Background(), nil)
		if ok || recorder.Code != http.StatusConflict {
			t.Errorf("concurrent turn: status %d", recorder.Code)
		}
		return &chat.TurnResult{Message: reply}, nil
	})
	if !ok || result.Message != reply {
		t.Fatalf("result = %+v, ok = %v", result, ok)
	}
	want(store.ChatRunSucceeded)

	_, ok, recorder := send(context.Background(), func(context.Context, func(chat.StreamEvent)) (*chat.TurnResult, error) {
		return nil, session.ErrStaleActiveLeaf
	})
	if ok || recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), staleLeafMessage) {
		t.Fatalf("typed error: status %d body %s", recorder.Code, recorder.Body.String())
	}
	want(store.ChatRunFailed)

	client, disconnect := context.WithCancel(context.Background())
	_, ok, _ = send(client, func(ctx context.Context, _ func(chat.StreamEvent)) (*chat.TurnResult, error) {
		disconnect()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			return nil, errors.New("the turn outlived its client")
		}
	})
	if ok {
		t.Fatal("a disconnected turn succeeded")
	}
	want(store.ChatRunCancelled)
}

func TestHistorySummariesFollowSelectedBranch(t *testing.T) {
	server := newSessionTestServer(t)
	sess := server.createTestSession(t, `{"concierge":"`+authorizationTestConcierge+`","project":"`+authorizationTestProject+`"}`)
	first, err := server.sessions.AppendMessages(sess.ID, nil, []store.ChatMessage{{Role: "user", Content: "a"}, {Role: "assistant", Content: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.sessions.AppendMessages(sess.ID, &first[0].ID, []store.ChatMessage{{Role: "assistant", Content: "b2"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := server.sessions.StoreCompression(sess.ID, 0, first[1].ID, datatypes.JSON(`[{"role":"user","content":"condensed"}]`)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		code  int
		shown bool
	}{
		{"", http.StatusOK, false},
		{fmt.Sprintf("?active_leaf_message_id=%d", first[1].ID), http.StatusOK, true},
		{"?active_leaf_message_id=999", http.StatusBadRequest, false},
		{"?active_leaf_message_id=x", http.StatusBadRequest, false},
	} {
		ctx, recorder := newRunContext(http.MethodGet, "/"+tc.query, "", sessionParams(sess.ID))
		server.getHistory(ctx)
		if recorder.Code != tc.code || strings.Contains(recorder.Body.String(), "condensed") != tc.shown {
			t.Errorf("%q: status %d body %s", tc.query, recorder.Code, recorder.Body.String())
		}
	}
}
