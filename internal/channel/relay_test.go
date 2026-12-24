package channel

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/pkg/channels"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

type relayFixture struct {
	t        *testing.T
	db       *gorm.DB
	runs     *chatrun.Service
	service  *Service
	relay    *Relay
	external *recordingChannel
	manager  *interaction.Manager
	session  store.Session
	reply    store.ChatMessage
}

func newRelayFixture(t *testing.T) *relayFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "relay.db")), &gorm.Config{TranslateError: true})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&store.Project{}, &store.Session{}, &store.ChatMessage{}, &store.ChatRun{}, &store.ChatRunEvent{}, &store.SteeringReceipt{}, &store.ChannelBinding{}); err != nil {
		t.Fatal(err)
	}
	f := &relayFixture{t: t, db: db, runs: chatrun.New(db), relay: &Relay{}, manager: interaction.NewManager(),
		external: &recordingChannel{name: "qq", sent: make(chan string, 8)},
		session:  store.Session{ProjectID: 1, LastMessageTime: time.Now()}}
	if err := db.Create(&f.session).Error; err != nil {
		t.Fatal(err)
	}
	f.reply = store.ChatMessage{SessionID: f.session.ID, Role: "assistant", Content: "automatic reply"}
	if err := db.Create(&f.reply).Error; err != nil {
		t.Fatal(err)
	}
	// Deliveries need a project on disk; attachments are not under test here.
	f.service = New(db, nil, session.New(db), nil, f.runs, nil, nil, f.manager, f.external)
	f.service.timeout = 20 * time.Millisecond
	f.relay.Attach(f.service)
	f.runs.SetRelay(f.relay.Wrap)
	if err := f.service.saveBinding("qq", "chat", f.session.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		f.runs.Shutdown()
		_ = sqlDB.Close()
	})
	return f
}

func (f *relayFixture) start(kind store.ChatRunKind, request map[string]any, execute chatrun.Execute) *store.ChatRun {
	f.t.Helper()
	run, err := f.runs.Start(f.session.ID, 1, kind, request, execute)
	if err != nil {
		f.t.Fatal(err)
	}
	return run
}

func (f *relayFixture) wait(run *store.ChatRun) *store.ChatRun {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done, err := f.runs.Wait(ctx, run.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return done
}

func (f *relayFixture) replyTurn(context.Context, func(chat.StreamEvent)) (*chatrun.Result, error) {
	return &chatrun.Result{FinalMessageID: &f.reply.ID}, nil
}

func (f *relayFixture) sent() string {
	select {
	case text := <-f.external.sent:
		return text
	default:
		return ""
	}
}

func fromQQ() map[string]any {
	return chatrun.Origin{Channel: "qq", ChatID: "chat"}.Request("hi")
}

func TestAutomaticTurnsReachOriginatingChat(t *testing.T) {
	f := newRelayFixture(t)
	f.wait(f.start(store.ChatRunMessage, fromQQ(), f.replyTurn))
	if got := f.sent(); got != "" {
		t.Fatalf("the relay repeated an ordinary turn: %q", got)
	}
	// A summarize run does not break the chain, and runs inherit in turn.
	f.wait(f.start(store.ChatRunSummarize, nil, f.replyTurn))
	for _, step := range []struct {
		kind    store.ChatRunKind
		request map[string]any
	}{
		{store.ChatRunGoalContinue, map[string]any{"text": "go on"}},
		{store.ChatRunSubagentResume, nil},
		{store.ChatRunMessage, map[string]any{"steering_fallback": true}},
	} {
		run := f.wait(f.start(step.kind, step.request, f.replyTurn))
		if got := f.sent(); got != "automatic reply" || run.Request.Data()["channel"] != "qq" {
			t.Fatalf("%s: sent %q, request %v", step.kind, got, run.Request.Data())
		}
	}
	f.wait(f.start(store.ChatRunGoalContinue, nil, func(context.Context, func(chat.StreamEvent)) (*chatrun.Result, error) {
		return nil, errors.New("provider down")
	}))
	if got := f.sent(); got != "provider down" {
		t.Fatalf("sent %q, want the error", got)
	}
}

func TestAutomaticTurnsStayOutOfUnrelatedChats(t *testing.T) {
	for name, prepare := range map[string]func(*relayFixture){
		"web turn": func(f *relayFixture) {
			f.wait(f.start(store.ChatRunMessage, map[string]any{"text": "web"}, f.replyTurn))
		},
		"chat switched session": func(f *relayFixture) {
			if err := f.service.saveBinding("qq", "chat", f.session.ID+1); err != nil {
				f.t.Fatal(err)
			}
		},
		"channels stopped": func(f *relayFixture) { f.relay.Detach(f.service) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRelayFixture(t)
			f.wait(f.start(store.ChatRunMessage, fromQQ(), f.replyTurn))
			prepare(f)
			run := f.wait(f.start(store.ChatRunGoalContinue, nil, f.replyTurn))
			if got := f.sent(); got != "" || run.Status != store.ChatRunSucceeded {
				t.Fatalf("sent %q, status %s", got, run.Status)
			}
		})
	}
}

// Approval on timeout is intended for automatic turns too: it favors
// convenience over security.
func TestAutomaticTurnApproval(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		timeout     time.Duration
		want        error
	}{
		{"approved on timeout", "", 20 * time.Millisecond, nil},
		{"denied by reply", "no", time.Minute, interaction.ErrDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRelayFixture(t)
			f.service.timeout = tc.timeout
			f.wait(f.start(store.ChatRunMessage, fromQQ(), f.replyTurn))
			decided := make(chan error, 1)
			run := f.start(store.ChatRunGoalContinue, nil, func(ctx context.Context, onDelta func(chat.StreamEvent)) (*chatrun.Result, error) {
				ctx = interaction.WithReporter(ctx, func(event interaction.Event) {
					request := event.Request
					onDelta(chat.StreamEvent{Type: event.Type, Interaction: &request})
				})
				decided <- f.manager.RequestPermission(ctx, f.session.ID, "Run rm?", "")
				return nil, nil
			})
			select {
			case prompt := <-f.external.sent:
				if !strings.Contains(prompt, "Run rm?") || !strings.Contains(prompt, "automatic after the timeout") {
					t.Fatalf("prompt = %q", prompt)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no approval prompt reached the chat")
			}
			if tc.reply != "" {
				f.service.handleInbound(context.Background(), channels.InboundMessage{Channel: "qq", ChatID: "chat", Content: tc.reply})
			}
			select {
			case err := <-decided:
				if !errors.Is(err, tc.want) {
					t.Fatalf("decision = %v, want %v", err, tc.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the request was never decided")
			}
			f.wait(run)
		})
	}
}
