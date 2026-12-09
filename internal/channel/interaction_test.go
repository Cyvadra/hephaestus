package channel

import (
	"context"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/pkg/channels"
	"github.com/glebarez/sqlite"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func TestRecoverOwnerQuestionsAndRetry(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sql, _ := db.DB()
	defer sql.Close()
	if err := db.AutoMigrate(&store.ChannelBinding{}, &store.ChatRun{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.ChannelBinding{Channel: "qq", ChatID: "chat", SessionID: 7}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.ChatRun{SessionID: 7, ProjectID: 1, Kind: store.ChatRunMessage, Status: store.ChatRunRunning, Request: datatypes.NewJSONType(map[string]any{"channel": "qq"})}).Error; err != nil {
		t.Fatal(err)
	}
	owner, local := interaction.NewManager(), interaction.NewManager()
	external := &recordingChannel{name: "qq", sent: make(chan string, 8)}
	s := New(db, nil, nil, nil, nil, nil, nil, local, external)
	controls := interaction.LocalControls(owner)
	var receivedID uint64
	respond := controls.RespondQuestions
	controls.RespondQuestions = func(id uint, rid uint64, a []interaction.Answer) error { receivedID = rid; return respond(id, rid, a) }
	s.SetInteractionControls(controls)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ready := make(chan interaction.Request, 1)
	done := make(chan error, 1)
	questions := sampleMultiQuestions()
	for i := range questions {
		for j := range questions[i].Options {
			questions[i].Options[j].Description = "description"
		}
	}
	go func() {
		_, err := owner.RequestQuestions(interaction.WithReporter(ctx, func(e interaction.Event) { ready <- e.Request }), 7, questions)
		done <- err
	}()
	req := <-ready
	// Invalid selection leaves the owner waiting and restores reply routing.
	s.handleInbound(ctx, channels.InboundMessage{Channel: "qq", ChatID: "chat", Content: "1: 1"})
	if _, ok := owner.Pending(7); !ok {
		t.Fatal("invalid answer consumed question")
	}
	s.handleInbound(ctx, channels.InboundMessage{Channel: "qq", ChatID: "chat", Content: "1"})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if receivedID != req.ID {
		t.Fatalf("request ID = %d, want %d", receivedID, req.ID)
	}
	if len(s.queues) != 0 {
		t.Fatal("answer became a new turn")
	}
}

func TestRecoverIgnoresNonChannelRun(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sql, _ := db.DB()
	defer sql.Close()
	if err := db.AutoMigrate(&store.ChannelBinding{}, &store.ChatRun{}); err != nil {
		t.Fatal(err)
	}
	db.Create(&store.ChannelBinding{Channel: "qq", ChatID: "chat", SessionID: 7})
	db.Create(&store.ChatRun{SessionID: 7, ProjectID: 1, Kind: store.ChatRunMessage, Status: store.ChatRunRunning, Request: datatypes.NewJSONType(map[string]any{"text": "web"})})
	owner := interaction.NewManager()
	s := New(db, nil, nil, nil, nil, nil, nil, interaction.NewManager(), &recordingChannel{name: "qq", sent: make(chan string, 8)})
	s.SetInteractionControls(interaction.LocalControls(owner))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ready := make(chan struct{}, 1)
	questions := sampleMultiQuestions()
	for i := range questions {
		for j := range questions[i].Options {
			questions[i].Options[j].Description = "description"
		}
	}
	go func() {
		_, _ = owner.RequestQuestions(interaction.WithReporter(ctx, func(interaction.Event) { ready <- struct{}{} }), 7, questions)
	}()
	<-ready
	if err := s.recoverPending(channels.InboundMessage{Channel: "qq", ChatID: "chat", Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.pending[bindingKey("qq", "chat")]; ok {
		t.Fatal("recovered a prompt raised by a non-channel turn")
	}
}

func TestStalePermissionReplyIsQueued(t *testing.T) {
	s := New(nil, nil, nil, nil, nil, nil, nil, interaction.NewManager(), &recordingChannel{name: "qq", sent: make(chan string, 8)})
	key := bindingKey("qq", "chat")
	s.pending[key] = pendingInteraction{kind: interaction.EventAskPermission, sessionID: 7, requestID: 1}
	s.mu.Lock()
	s.stopped = true // enqueue path returns without starting a worker
	s.mu.Unlock()
	s.handleInbound(context.Background(), channels.InboundMessage{Channel: "qq", ChatID: "chat", Content: "hello"})
	if _, ok := s.pending[key]; ok {
		t.Fatal("stale permission entry was restored")
	}
}
