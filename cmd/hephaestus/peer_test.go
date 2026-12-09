package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/instance"
	"github.com/Cyvadra/hephaestus/internal/server"
	"github.com/Cyvadra/hephaestus/internal/steering"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type fakePeers struct {
	owner  string
	peer   instance.Peer
	leader bool
}

func (f fakePeers) RemotePeer(owner string) (instance.Peer, bool, error) {
	return f.peer, owner == f.owner, nil
}

func (f fakePeers) LeaderPeer() (instance.Peer, bool, error) { return f.peer, f.leader, nil }

func openStore(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := store.Open("sqlite://" + path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close(db) })
	return db
}

// TestPeerRouterReachesRunOnDrainingOwner covers a channel's /steer and
// /stop arriving at the leader while the run executes in another process:
// both must act on the owner's in-memory state.
func TestPeerRouterReachesRunOnDrainingOwner(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "peer.db")
	ownerDB := openStore(t, path)
	if err := store.StampOwner(ownerDB, "owner"); err != nil {
		t.Fatal(err)
	}
	ownerRuns := chatrun.New(ownerDB)
	t.Cleanup(ownerRuns.Shutdown)
	srv := server.New(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, ownerRuns, nil)
	srv.SetPeerToken("secret")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx, listener, nil) }()

	project := store.Project{Name: "peer-test"}
	if err := ownerDB.Create(&project).Error; err != nil {
		t.Fatalf("seed project: %v", err)
	}
	session := store.Session{ProjectID: project.ID}
	if err := ownerDB.Create(&session).Error; err != nil {
		t.Fatalf("seed session: %v", err)
	}
	sessionID := session.ID
	started := make(chan struct{})
	stopped := make(chan struct{})
	if _, err := ownerRuns.Start(sessionID, project.ID, store.ChatRunMessage, nil, func(ctx context.Context, _ func(chat.StreamEvent)) (*chatrun.Result, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	}); err != nil {
		t.Fatalf("start owner run: %v", err)
	}
	<-started

	leaderRuns := chatrun.New(openStore(t, path))
	peer := instance.Peer{ID: "owner", Addr: listener.Addr().String(), Token: "secret"}
	router := newPeerRouter(fakePeers{owner: "owner", peer: peer}, leaderRuns)

	outcome, _, err := router.PutSteering(sessionID, "look left", steering.ModeNormal)
	if err != nil || outcome != steering.OutcomeQueued {
		t.Fatalf("PutSteering = %q, %v", outcome, err)
	}
	if pending, ok, err := ownerRuns.GetSteering(sessionID); err != nil || !ok || pending.Text != "look left" {
		t.Fatalf("owner steering = %+v ok=%v err=%v", pending, ok, err)
	}
	if cancelled, err := router.CancelSteering(sessionID); err != nil || !cancelled {
		t.Fatalf("CancelSteering = %v, %v", cancelled, err)
	}

	if err := router.CancelSession(sessionID); err != nil {
		t.Fatalf("CancelSession: %v", err)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("owner run was not cancelled")
	}

	// A wrong token is rejected.
	wrong := peer
	wrong.Token = "wrong"
	if err := router.call(wrong, "PUT", sessionPath(sessionID, "chat-run/steering"), server.PeerSteeringRequest{Text: "x"}, nil); err == nil {
		t.Fatal("call with a wrong token succeeded")
	}

	// An idle session is handled locally with the usual error.
	if err := router.CancelSession(sessionID + 1); !errors.Is(err, chatrun.ErrRunNotFound) {
		t.Fatalf("idle CancelSession err = %v, want ErrRunNotFound", err)
	}
}

// TestHandSteeringClassifiesLeaderFailures checks that only failures after
// which the leader may have started the turn report an unknown outcome, so
// the draining process never starts the same instruction twice.
func TestHandSteeringClassifiesLeaderFailures(t *testing.T) {
	hang := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-hang }))
	defer slow.Close()
	// Runs before slow.Close, which waits for the hung handler.
	defer close(hang)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"session busy"}`))
	}))
	defer failing.Close()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := closed.Addr().String()
	_ = closed.Close()

	cases := []struct {
		name    string
		addr    string
		unknown bool
	}{
		{"timeout", strings.TrimPrefix(slow.URL, "http://"), true},
		{"error response", strings.TrimPrefix(failing.URL, "http://"), false},
		{"refused", refused, false},
	}
	for _, tc := range cases {
		router := newPeerRouter(fakePeers{peer: instance.Peer{ID: "leader", Addr: tc.addr}, leader: true}, nil)
		router.client.Timeout = 200 * time.Millisecond
		handed, err := router.HandSteeringFallbackToLeader(17, 1)
		if handed || err == nil {
			t.Fatalf("%s: handed=%v err=%v, want a failure", tc.name, handed, err)
		}
		if got := errors.Is(err, errOutcomeUnknown); got != tc.unknown {
			t.Fatalf("%s: outcome unknown = %v (%v), want %v", tc.name, got, err, tc.unknown)
		}
	}
}

func TestSteeringReceiptDeliveryNeverFallsBackAfterPeerError(t *testing.T) {
	for _, status := range []int{http.StatusConflict, http.StatusInternalServerError} {
		remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/steering-fallback-receipt") {
				t.Errorf("path=%s", r.URL.Path)
			}
			w.WriteHeader(status)
		}))
		router := newPeerRouter(fakePeers{peer: instance.Peer{ID: "leader", Addr: strings.TrimPrefix(remote.URL, "http://")}, leader: true}, nil)
		local := false
		err := deliverSteeringReceipt(router, store.SteeringReceipt{SourceRunID: 7, SessionID: 9}, func(uint, uint) error { local = true; return nil })
		remote.Close()
		if err == nil || local {
			t.Fatalf("status=%d err=%v local=%v", status, err, local)
		}
	}
}

func TestSteeringReceiptDeliveryUsesSameKeyLocally(t *testing.T) {
	router := newPeerRouter(fakePeers{}, nil)
	called := false
	err := deliverSteeringReceipt(router, store.SteeringReceipt{SourceRunID: 7, SessionID: 9, Text: "retained"}, func(source, session uint) error {
		called = true
		if source != 7 || session != 9 {
			t.Fatalf("delivery identity=%d %d", source, session)
		}
		return nil
	})
	if err != nil || !called {
		t.Fatalf("called=%v err=%v", called, err)
	}
}
