package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/auth"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/command"
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/gin-gonic/gin"
)

type fakeOwners struct {
	owner string
	addr  string
}

func (f fakeOwners) RunOwner(model any, id uint) (string, error) {
	if _, ok := model.(*store.WorkflowRun); ok && id == 7 {
		return f.owner, nil
	}
	return "", nil
}

func (f fakeOwners) RemoteAddr(owner string) (string, bool, error) {
	return f.addr, owner == f.owner, nil
}

// localWorkflows records cancellations served by this process.
type localWorkflows struct {
	workflowRunner
	cancelled atomic.Int32
}

func (l *localWorkflows) Cancel(uint) error {
	l.cancelled.Add(1)
	return nil
}

func TestForwardsRunRequestsToOwningPeer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	release := make(chan struct{})
	var hits atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get(forwardedHeader) == "" {
			t.Errorf("peer request lacks %s", forwardedHeader)
		}
		if _, err := r.Cookie(auth.CookieName); err != nil {
			t.Errorf("peer request lacks the auth cookie: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: snapshot\ndata: {}\n\n"))
		w.(http.Flusher).Flush()
		// The client must see the first event before the stream ends.
		<-release
		_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))
	}))
	defer peer.Close()

	svc := newAuthService(t)
	workflows := &localWorkflows{}
	srv := New(svc, nil, nil, nil, nil, nil, nil, nil, workflows, nil, nil, nil)
	srv.SetRunOwners(fakeOwners{owner: "peer", addr: strings.TrimPrefix(peer.URL, "http://")})
	local := httptest.NewServer(srv.engine)
	defer local.Close()

	request, _ := http.NewRequest(http.MethodGet, local.URL+"/api/v1/workflow-runs/7/stream", nil)
	request.AddCookie(loginCookie(t, svc))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	firstLine := make(chan string, 1)
	go func() {
		line, _ := reader.ReadString('\n')
		firstLine <- line
	}()
	select {
	case line := <-firstLine:
		if line != "event: snapshot\n" {
			t.Fatalf("first streamed line = %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("forwarded stream was buffered instead of flushed")
	}
	close(release)
	rest := new(strings.Builder)
	if _, err := bufio.NewReader(reader).WriteTo(rest); err != nil {
		t.Fatalf("read rest: %v", err)
	}
	if !strings.Contains(rest.String(), "event: done") {
		t.Fatalf("rest of stream = %q", rest.String())
	}

	// A request a peer already forwarded is never forwarded again.
	again, _ := http.NewRequest(http.MethodPost, local.URL+"/api/v1/workflow-runs/7/cancel", nil)
	again.AddCookie(loginCookie(t, svc))
	again.Header.Set(forwardedHeader, "1")
	hitsBefore := hits.Load()
	resp, err := http.DefaultClient.Do(again)
	if err != nil {
		t.Fatalf("forwarded cancel: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || workflows.cancelled.Load() != 1 || hits.Load() != hitsBefore {
		t.Fatalf("already-forwarded cancel: status %d, local cancels %d, peer hits %d -> %d",
			resp.StatusCode, workflows.cancelled.Load(), hitsBefore, hits.Load())
	}

	// Unauthenticated requests are rejected locally, never proxied.
	hitsBefore = hits.Load()
	anonymous, err := http.Post(local.URL+"/api/v1/workflow-runs/7/cancel", "application/json", nil)
	if err != nil {
		t.Fatalf("anonymous request: %v", err)
	}
	anonymous.Body.Close()
	if anonymous.StatusCode != http.StatusUnauthorized || hits.Load() != hitsBefore {
		t.Fatalf("anonymous request status = %d, peer hits %d -> %d", anonymous.StatusCode, hitsBefore, hits.Load())
	}
}

func TestHistoryForwardsAuthorizationStateToRunOwner(t *testing.T) {
	db, projects := newTestStore(t, &store.Project{}, &store.Session{}, &store.ChatMessage{}, &store.MessageAttachment{}, &store.ChatRun{}, &store.ChatRunEvent{}, &store.Compression{}, &store.SessionGoal{})
	proj := store.Project{Name: "history-forward"}
	if err := db.Create(&proj).Error; err != nil {
		t.Fatal(err)
	}
	sess := store.Session{ProjectID: proj.ID}
	if err := db.Create(&sess).Error; err != nil {
		t.Fatal(err)
	}
	run := store.ChatRun{SessionID: sess.ID, ProjectID: proj.ID, Status: store.ChatRunRunning, OwnerInstance: "peer"}
	if err := db.Create(&run).Error; err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get(forwardedHeader) == "" {
			t.Error("missing forwarded header")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"auto_approve":true}`))
	}))
	defer peer.Close()
	authSvc := newAuthService(t)
	sessions := session.New(db)
	regs := registry.NewStore(&registry.Registry{Identities: map[string]registry.Identity{"default": {Name: "default"}}})
	commands := command.NewService(regs, nil, nil, sessions, nil, db, projects, interaction.NewManager())
	srv := New(authSvc, regs, sessions, nil, commands, projects, nil, nil, nil, nil, chatrun.New(db), nil)
	srv.SetRunOwners(fakeOwners{owner: "peer", addr: strings.TrimPrefix(peer.URL, "http://")})
	request := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/"+strconv.Itoa(int(sess.ID))+"/history", nil)
	request.AddCookie(loginCookie(t, authSvc))
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	request = request.WithContext(ctx)
	response := httptest.NewRecorder()
	srv.engine.ServeHTTP(response, request)
	var body struct {
		AutoApprove bool `json:"auto_approve"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || !body.AutoApprove || hits.Load() != 1 {
		t.Fatalf("status=%d body=%s hits=%d", response.Code, response.Body.String(), hits.Load())
	}
	// With no active run, history is served locally and retains the local policy.
	if err := db.Model(&run).Update("status", store.ChatRunSucceeded).Error; err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	srv.engine.ServeHTTP(response, request)
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || body.AutoApprove || hits.Load() != 1 {
		t.Fatalf("idle status=%d body=%s hits=%d", response.Code, response.Body.String(), hits.Load())
	}
}
