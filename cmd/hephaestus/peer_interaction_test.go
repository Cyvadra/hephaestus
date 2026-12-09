package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/instance"
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/server"
	"github.com/Cyvadra/hephaestus/internal/store"
)

func TestPeerInteractionRoutesOwnerAndLocalFallback(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "interaction.db"))
	if err := store.StampOwner(db, "owner"); err != nil {
		t.Fatal(err)
	}
	runs := chatrun.New(db)
	defer runs.Shutdown()
	project := store.Project{Name: "interaction"}
	if err := db.Create(&project).Error; err != nil {
		t.Fatal(err)
	}
	session := store.Session{ProjectID: project.ID}
	if err := db.Create(&session).Error; err != nil {
		t.Fatal(err)
	}
	owner, local := interaction.NewManager(), interaction.NewManager()
	srv := server.New(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, runs, nil)
	srv.SetPeerToken("secret")
	srv.SetPeerInteractions(owner)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { _ = srv.Serve(ctx, listener, nil) }()
	ready := make(chan interaction.Request, 1)
	done := make(chan error, 1)
	_, err = runs.Start(session.ID, project.ID, store.ChatRunMessage, nil, func(ctx context.Context, _ func(chat.StreamEvent)) (*chatrun.Result, error) {
		err := owner.RequestPermission(interaction.WithReporter(ctx, func(e interaction.Event) { ready <- e.Request }), session.ID, "Allow", "details")
		done <- err
		return nil, err
	})
	if err != nil {
		t.Fatal(err)
	}
	req := <-ready
	router := newPeerRouter(fakePeers{owner: "owner", peer: instance.Peer{ID: "owner", Addr: listener.Addr().String(), Token: "secret"}}, runs)
	controls := router.InteractionControls(local)
	snapshot, ok, err := controls.Pending(session.ID)
	if err != nil || !ok || snapshot.ID != req.ID {
		t.Fatalf("pending %+v %v %v", snapshot, ok, err)
	}
	if err := controls.EnableAutoApprove(session.ID); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !owner.AutoApprove(session.ID) || local.AutoApprove(session.ID) {
		t.Fatal("wrong manager updated")
	}
	// Idle sessions use the local manager.
	if err := controls.SetAutoApprove(session.ID+100, true); err != nil {
		t.Fatal(err)
	}
	if !local.AutoApprove(session.ID + 100) {
		t.Fatal("idle policy not local")
	}
	// Sentinel codes from a remote owner remain matchable.
	err = router.call(instance.Peer{ID: "owner", Addr: listener.Addr().String(), Token: "secret"}, http.MethodPost, sessionPath(session.ID, "interaction"), server.PeerInteractionRequest{Operation: "questions", RequestID: req.ID}, nil)
	if !errors.Is(err, interaction.ErrNoPending) {
		t.Fatalf("sentinel lost: %v", err)
	}
}
