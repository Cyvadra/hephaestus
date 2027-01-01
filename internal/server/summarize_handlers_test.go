package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/command"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func TestSummarizeAtMessageRejectsInvalidRequests(t *testing.T) {
	server := newSessionTestServer(t)
	sess := server.createTestSession(t, `{"concierge":"`+authorizationTestConcierge+`","project":"`+authorizationTestProject+`"}`)
	stored, err := server.sessions.AppendMessages(sess.ID, nil, []store.ChatMessage{{Role: "user", Content: "a"}, {Role: "assistant", Content: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body string
		messageID  uint
		want       int
	}{
		{"missing direction", `{}`, stored[0].ID, http.StatusBadRequest},
		{"unknown direction", `{"direction":"sideways"}`, stored[0].ID, http.StatusBadRequest},
		{"assistant message", `{"direction":"from"}`, stored[1].ID, http.StatusConflict},
		{"other branch", `{"direction":"from"}`, 999, http.StatusConflict},
		{"unknown leaf", `{"direction":"from","active_leaf_message_id":999}`, stored[0].ID, http.StatusConflict},
	} {
		params := append(sessionParams(sess.ID), gin.Param{Key: "messageID", Value: fmt.Sprint(tc.messageID)})
		ctx, recorder := newRunContext(http.MethodPost, "/", tc.body, params)
		server.summarizeAtMessage(ctx)
		if recorder.Code != tc.want {
			t.Errorf("%s: status %d body %s, want %d", tc.name, recorder.Code, recorder.Body.String(), tc.want)
		}
	}
}

func TestHistoryReportsSummaries(t *testing.T) {
	server := newSessionTestServer(t)
	sess := server.createTestSession(t, `{"concierge":"`+authorizationTestConcierge+`","project":"`+authorizationTestProject+`"}`)
	stored, err := server.sessions.AppendMessages(sess.ID, nil, []store.ChatMessage{{Role: "user", Content: "a"}, {Role: "assistant", Content: "b"}, {Role: "user", Content: "c"}, {Role: "assistant", Content: "d"}})
	if err != nil {
		t.Fatal(err)
	}
	encoded := func(text string) datatypes.JSON {
		raw, err := json.Marshal([]map[string]string{{"role": "user", "content": "preamble\n\n<compacted-summary>\n" + text + "\n</compacted-summary>"}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	row, err := store.CompressionFromSegments(sess.ID, []store.CompressionSegment{
		{LastMessageID: stored[1].ID, Messages: encoded("one")},
		{FirstMessageID: stored[2].ID, LastMessageID: stored[3].ID, Messages: encoded("two")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.sessions.StoreCompressionRow(row); err != nil {
		t.Fatal(err)
	}
	ctx, recorder := newRunContext(http.MethodGet, "/", "", sessionParams(sess.ID))
	server.getHistory(ctx)
	want := fmt.Sprintf(`"summaries":[{"first_message_id":0,"last_message_id":%d,"content":"one"},{"first_message_id":%d,"last_message_id":%d,"content":"two"}]`, stored[1].ID, stored[2].ID, stored[3].ID)
	if !strings.Contains(recorder.Body.String(), want) {
		t.Fatalf("history = %s, want it to contain %s", recorder.Body.String(), want)
	}
}

// startingGoals is an idle session's goal controller.
type startingGoals struct {
	command.Goals
	accept func(*gorm.DB) error
}

func (g startingGoals) Set(uint, string) (string, func(*gorm.DB) error, error) {
	return "start", g.accept, nil
}

// A goal set through the synchronous endpoint needs a chat run, whose end
// triggers the check, and must not survive a run that cannot start.
func TestSendMessageStartsGoalAsChatRun(t *testing.T) {
	server := newSessionTestServer(t)
	sess := server.createTestSession(t, `{"concierge":"`+authorizationTestConcierge+`","project":"`+authorizationTestProject+`"}`)
	refused := errors.New("refused")
	accepted := 0
	server.commands.SetGoals(startingGoals{accept: func(*gorm.DB) error {
		accepted++
		return refused
	}})
	ctx, recorder := newRunContext(http.MethodPost, "/", `{"text":"/goal x"}`, sessionParams(sess.ID))
	server.sendMessage(ctx)
	if accepted != 1 || recorder.Code != http.StatusInternalServerError {
		t.Fatalf("accepted %d times, status %d body %s", accepted, recorder.Code, recorder.Body.String())
	}
	if messages, err := server.sessions.ActivePath(mustGetSession(t, server, sess.ID)); err != nil || len(messages) != 0 {
		t.Fatalf("a refused start left %d messages, err = %v", len(messages), err)
	}
}

func mustGetSession(t *testing.T, server *Server, id uint) store.Session {
	t.Helper()
	sess, err := server.sessions.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return *sess
}

func TestCompactResponseCarriesSummary(t *testing.T) {
	server := newSessionTestServer(t)
	sess := server.createTestSession(t, `{"concierge":"`+authorizationTestConcierge+`","project":"`+authorizationTestProject+`"}`)
	server.commands.SetCompactor(func(context.Context, uint) (string, string, error) { return "outcome", "the summary", nil })
	ctx, recorder := newRunContext(http.MethodPost, "/", `{"text":"/compact"}`, sessionParams(sess.ID))
	server.sendMessage(ctx)
	if want := `{"command_response":"outcome","summary":"the summary"}`; recorder.Code != http.StatusOK || recorder.Body.String() != want {
		t.Fatalf("status %d body %s, want %s", recorder.Code, recorder.Body.String(), want)
	}
}

func TestPrepareMessageAppliesEdit(t *testing.T) {
	server := newSessionTestServer(t)
	sess := server.createTestSession(t, `{"concierge":"`+authorizationTestConcierge+`","project":"`+authorizationTestProject+`"}`)
	saved, err := server.sessions.AppendMessages(sess.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "one"}, {Role: "assistant", Content: "1"}, {Role: "user", Content: "two"}, {Role: "assistant", Content: "2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for body, root := range map[string]bool{`{"text":"/edit again"}`: false, `{"text":"/edit 2 again"}`: true} {
		ctx, recorder := newRunContext(http.MethodPost, "/", body, sessionParams(sess.ID))
		_, req, _, ok := server.prepareMessage(ctx)
		if !ok || req.Text != "again" || req.SelectRoot != root {
			t.Fatalf("%s: %+v, %v, body %s", body, req, ok, recorder.Body.String())
		}
		if !root && (req.ActiveLeafMessageID == nil || *req.ActiveLeafMessageID != saved[1].ID) {
			t.Fatalf("%s resends from %v", body, req.ActiveLeafMessageID)
		}
	}
}
