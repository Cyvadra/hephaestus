package channel

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/command"
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/notify"
	"github.com/Cyvadra/hephaestus/internal/project"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/pkg/channels"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestIsApproval(t *testing.T) {
	for _, input := range []string{approvalConfirmedChinese, "YES", " y ", "1"} {
		if !isApproval(input) {
			t.Errorf("isApproval(%q) = false", input)
		}
	}
	for _, input := range []string{"好的，确认执行", "yes please", "reply: y", "no", "deny", "maybe", "10", ""} {
		if isApproval(input) {
			t.Errorf("isApproval(%q) = true", input)
		}
	}
}

func TestAutomaticApprovalCommand(t *testing.T) {
	for _, input := range []string{
		automaticApprovalEnableChinese,
		" " + automaticApprovalEnableSessionChinese + " ",
		"APPROVE ALL",
		automaticApprovalEnableSessionEnglish,
	} {
		enabled, ok := automaticApprovalCommand(input)
		if !ok || !enabled {
			t.Errorf("automaticApprovalCommand(%q) = (%v, %v), want (true, true)", input, enabled, ok)
		}
	}
	for _, input := range []string{automaticApprovalCancelChinese, "CANCEL AUTOMATIC APPROVAL"} {
		enabled, ok := automaticApprovalCommand(input)
		if !ok || enabled {
			t.Errorf("automaticApprovalCommand(%q) = (%v, %v), want (false, true)", input, enabled, ok)
		}
	}
	if _, ok := automaticApprovalCommand("全部允许吧"); ok {
		t.Error("unexpected automatic approval command match")
	}
}

func TestChannelTurnOptionsPreservesExpectedLeaf(t *testing.T) {
	leaf := uint(42)
	options := channelTurnOptions(&leaf, nil, nil)
	if options.ExpectedLeaf == nil || *options.ExpectedLeaf != leaf {
		t.Fatalf("ExpectedLeaf = %v, want %d", options.ExpectedLeaf, leaf)
	}
	if len(options.DisabledTools) != 0 {
		t.Fatalf("DisabledTools = %v, want empty", options.DisabledTools)
	}
}

func TestCollectInboundCombinesTextThenImage(t *testing.T) {
	queue := make(chan channels.InboundMessage, 1)
	queue <- channels.InboundMessage{Attachments: []channels.Attachment{{Name: "image.png", MIME: "image/png"}}}
	message, deferred, ok := collectInbound(queue, channels.InboundMessage{Content: "describe this"}, time.Second, false)
	if !ok || deferred != nil || message.Content != "describe this" || len(message.Attachments) != 1 {
		t.Fatalf("message = %+v, deferred = %+v, ok = %v", message, deferred, ok)
	}
}

func TestCollectInboundCombinesImageThenText(t *testing.T) {
	queue := make(chan channels.InboundMessage, 1)
	queue <- channels.InboundMessage{Content: "describe this"}
	message, deferred, ok := collectInbound(queue, channels.InboundMessage{Attachments: []channels.Attachment{{Name: "image.png"}}}, time.Second, true)
	if !ok || deferred != nil || message.Content != "describe this" || len(message.Attachments) != 1 {
		t.Fatalf("message = %+v, deferred = %+v, ok = %v", message, deferred, ok)
	}
}

func TestCollectInboundAddsImageHintAfterTimeout(t *testing.T) {
	queue := make(chan channels.InboundMessage)
	message, deferred, ok := collectInbound(queue, channels.InboundMessage{Attachments: []channels.Attachment{{Name: "image.png"}}}, time.Millisecond, true)
	if !ok || deferred != nil || message.Content != "[hint: user just sent this image]" {
		t.Fatalf("message = %+v, deferred = %+v, ok = %v", message, deferred, ok)
	}
}

func TestChannelTurnOptionsClassifiesVisualInputs(t *testing.T) {
	options := channelTurnOptions(nil, []channels.Attachment{{Path: "uploads/a.png", Name: "a.png", MIME: "image/png; charset=binary"}, {Path: "uploads/a.bmp", Name: "a.bmp", MIME: ""}}, nil)
	if len(options.UploadAttachments) != 2 || options.UploadAttachments[0].Kind != store.MessageAttachmentVisualInput || options.UploadAttachments[1].Kind != store.MessageAttachmentUserUpload {
		t.Fatalf("upload attachments = %+v", options.UploadAttachments)
	}
}

func TestCollectInboundDefersFollowingText(t *testing.T) {
	queue := make(chan channels.InboundMessage, 1)
	queue <- channels.InboundMessage{Content: "second"}
	message, deferred, ok := collectInbound(queue, channels.InboundMessage{Content: "first"}, time.Second, false)
	if !ok || message.Content != "first" || deferred == nil || deferred.Content != "second" {
		t.Fatalf("message = %+v, deferred = %+v, ok = %v", message, deferred, ok)
	}
}

func TestIsStopCommand(t *testing.T) {
	for _, input := range []string{"/stop", " /stop ", "/stop now"} {
		if !isStopCommand(input) {
			t.Errorf("isStopCommand(%q) = false", input)
		}
	}
	for _, input := range []string{"stop", "/status", ""} {
		if isStopCommand(input) {
			t.Errorf("isStopCommand(%q) = true", input)
		}
	}
}

func TestIsPriorityCommand(t *testing.T) {
	for _, input := range []string{"/stop", "/steer go on", "/tasks stop 3", "/btw why?", "  /btw   why?", "/status", "/help", "/list session", "/last 2", "/goal", "/goal clear"} {
		if !isPriorityCommand(input) {
			t.Errorf("isPriorityCommand(%q) = false", input)
		}
	}
	for _, input := range []string{"btw", "/btwx why", "/new", "/switch session 1", "/compact", "/edit again", "/activate plugin x", ""} {
		if isPriorityCommand(input) {
			t.Errorf("isPriorityCommand(%q) = true", input)
		}
	}
}

func TestIsReadOnlyCommand(t *testing.T) {
	for _, input := range []string{"/btw", "/btw why?", "  /btw   why?"} {
		if !isReadOnlyCommand(input) {
			t.Errorf("isReadOnlyCommand(%q) = false", input)
		}
	}
	for _, input := range []string{"btw", "/btwx why", "/stop", ""} {
		if isReadOnlyCommand(input) {
			t.Errorf("isReadOnlyCommand(%q) = true", input)
		}
	}
}

// recordingChannel captures outbound text so a test can observe when a
// priority command replies.
type recordingChannel struct {
	name string
	sent chan string
}

func (c *recordingChannel) Name() string                { return c.name }
func (c *recordingChannel) Start(context.Context) error { return nil }
func (c *recordingChannel) Stop(context.Context) error  { return nil }
func (c *recordingChannel) SetHandler(channels.Handler) {}
func (c *recordingChannel) Send(_ context.Context, message channels.OutboundMessage) error {
	c.sent <- message.Content
	return nil
}

// /btw must not hold the inbound loop: the side answer streams for as long as
// a turn, and /stop must still arrive while it runs.
func TestSideQuestionDoesNotBlockInbound(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&store.ChannelBinding{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.ChannelBinding{Channel: "test", ChatID: "chat", SessionID: 7}).Error; err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	commands := command.NewService(nil, nil, nil, nil, nil, nil, nil, nil)
	commands.SetSideQuestioner(func(context.Context, uint, string) (string, error) {
		close(started)
		<-release
		return "side answer", nil
	})

	external := &recordingChannel{name: "test", sent: make(chan string, 1)}
	service := New(db, nil, nil, nil, nil, commands, nil, nil, external)

	returned := make(chan struct{})
	go func() {
		service.handleInbound(context.Background(), channels.InboundMessage{
			Channel: "test", ChatID: "chat", Content: "/btw why?",
		})
		close(returned)
	}()

	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("handleInbound blocked on /btw")
	}

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("/btw never reached the side questioner")
	}

	select {
	case got := <-external.sent:
		t.Fatalf("answer sent before the question finished: %q", got)
	default:
	}

	close(release)
	select {
	case got := <-external.sent:
		if got != "side answer" {
			t.Fatalf("side answer = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("side answer was not sent")
	}
}

func TestStopClosesQueuesAndPreventsNewWorkers(t *testing.T) {
	svc := New(nil, nil, nil, nil, nil, nil, nil, nil)
	queue := make(chan channels.InboundMessage)
	svc.queues["qq\x00chat"] = queue
	svc.workers.Add(1)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		svc.runStack(context.Background(), queue)
	}()

	if err := svc.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}

	select {
	case <-workerDone:
	default:
		t.Fatal("worker did not stop")
	}
	svc.handleInbound(context.Background(), channels.InboundMessage{Channel: "qq", ChatID: "after-stop"})
	if len(svc.queues) != 0 {
		t.Fatalf("queues after stopped handleInbound = %d, want 0", len(svc.queues))
	}
}

// rejectingChannel refuses one text, as a platform does with an overlong message.
type rejectingChannel struct {
	recordingChannel
	reject string
}

func (c *rejectingChannel) Send(ctx context.Context, message channels.OutboundMessage) error {
	if message.Content == c.reject {
		return errors.New("message too long")
	}
	return c.recordingChannel.Send(ctx, message)
}

func TestCompactSendsSummary(t *testing.T) {
	for _, tc := range []struct {
		name, summary, reject string
		want                  []string
	}{
		{"sent after the outcome", "the summary", "", []string{"outcome", "the summary"}},
		{"skipped", "", "", []string{"outcome"}},
		{"rejected", "the summary", "the summary", []string{"outcome", "The summary could not be sent here. Open the session in the web app to read it."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.AutoMigrate(&store.ChannelBinding{}); err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&store.ChannelBinding{Channel: "test", ChatID: "chat", SessionID: 7}).Error; err != nil {
				t.Fatal(err)
			}
			commands := command.NewService(nil, nil, nil, nil, nil, nil, nil, nil)
			commands.SetCompactor(func(context.Context, uint) (string, string, error) { return "outcome", tc.summary, nil })
			external := &rejectingChannel{recordingChannel{name: "test", sent: make(chan string, 4)}, tc.reject}
			New(db, nil, nil, nil, nil, commands, nil, nil, external).
				process(context.Background(), channels.InboundMessage{Channel: "test", ChatID: "chat", Content: "/compact"})
			close(external.sent)
			var got []string
			for text := range external.sent {
				got = append(got, text)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("sent %q, want %q", got, tc.want)
			}
		})
	}
}

func newBusyChat(t *testing.T, commands *command.Service, manager *interaction.Manager) (*Service, *recordingChannel) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "channel.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&store.ChannelBinding{}, &store.ChatRun{}); err != nil {
		t.Fatal(err)
	}
	external := &recordingChannel{name: "test", sent: make(chan string, 32)}
	service := New(db, nil, nil, nil, nil, commands, nil, manager, external)
	if err := service.saveBinding("test", "chat", 7); err != nil {
		t.Fatal(err)
	}
	// A queue without a worker stands for a chat whose turn is still running.
	service.queues[bindingKey("test", "chat")] = make(chan channels.InboundMessage, maxQueuedMessages)
	return service, external
}

func receive(t *testing.T, external *recordingChannel) string {
	t.Helper()
	select {
	case got := <-external.sent:
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("nothing was sent")
		return ""
	}
}

type fakeGoals struct {
	running bool
	stored  string
}

func (*fakeGoals) Get(uint) (*store.SessionGoal, error) { return nil, nil }
func (*fakeGoals) Clear(uint) (bool, error)             { return true, nil }
func (*fakeGoals) Stop(uint) (bool, error)              { return false, nil }
func (g *fakeGoals) Set(_ uint, condition string) (string, func(*gorm.DB) error, error) {
	if !g.running {
		return "start", func(*gorm.DB) error { return nil }, nil
	}
	g.stored = condition
	return "", nil, nil
}

func TestCommandsAnswerDuringTurn(t *testing.T) {
	commands := command.NewService(nil, nil, nil, nil, nil, nil, nil, nil)
	goals := &fakeGoals{running: true}
	commands.SetGoals(goals)
	service, external := newBusyChat(t, commands, nil)
	queue := service.queues[bindingKey("test", "chat")]
	send := func(text string) {
		service.handleInbound(context.Background(), channels.InboundMessage{Channel: "test", ChatID: "chat", Content: text})
	}

	send("/ping")
	if got := receive(t, external); got != "pong" {
		t.Fatalf("/ping = %q", got)
	}
	send("/goal clear")
	if got := receive(t, external); got != "Goal cleared." {
		t.Fatalf("/goal clear = %q", got)
	}
	send("/goal tests pass")
	if got := receive(t, external); goals.stored != "tests pass" {
		t.Fatalf("goal = %q, reply = %q", goals.stored, got)
	}
	if len(queue) != 0 {
		t.Fatalf("queued %d commands, want none", len(queue))
	}

	// With nothing running, a goal starts a turn and so joins the queue.
	goals.running = false
	send("/goal tests pass")
	if len(queue) != 1 || len(external.sent) != 0 {
		t.Fatalf("queued %d, sent %d; want 1 and 0", len(queue), len(external.sent))
	}
}

func TestCommandsDoNotAnswerPendingPrompt(t *testing.T) {
	for _, kind := range []string{interaction.EventAskPermission, interaction.EventAskQuestions} {
		t.Run(kind, func(t *testing.T) {
			manager := interaction.NewManager()
			service, external := newBusyChat(t, command.NewService(nil, nil, nil, nil, nil, nil, nil, manager), manager)
			key := bindingKey("test", "chat")
			service.pending[key] = pendingInteraction{kind: kind, sessionID: 7, requestID: 1}
			for _, text := range []string{"/ping", "/compact"} {
				service.handleInbound(context.Background(), channels.InboundMessage{Channel: "test", ChatID: "chat", Content: text})
			}
			if got := receive(t, external); got != "pong" {
				t.Fatalf("/ping = %q", got)
			}
			if _, ok := service.pending[key]; !ok {
				t.Fatal("a command consumed the pending prompt")
			}
			if queued := len(service.queues[key]); queued != 1 {
				t.Fatalf("queued %d messages, want only /compact", queued)
			}
		})
	}
}

func TestFullQueueRejectsWithoutBlocking(t *testing.T) {
	service, external := newBusyChat(t, nil, interaction.NewManager())
	service.db = nil
	for range maxQueuedMessages + 1 {
		service.handleInbound(context.Background(), channels.InboundMessage{Channel: "test", ChatID: "chat", Content: "hello"})
	}
	if got := receive(t, external); got != queueFullResponse {
		t.Fatalf("reply = %q", got)
	}
}

func inbound(text string, attachments ...channels.Attachment) channels.InboundMessage {
	return channels.InboundMessage{Channel: "test", ChatID: "chat", Content: text, Attachments: attachments}
}

func TestSessionChangeDeniesPendingPermission(t *testing.T) {
	for _, text := range []string{"/new", "/clear", "/fork", "/cd", "/switch session 1"} {
		t.Run(text, func(t *testing.T) {
			manager := interaction.NewManager()
			service, external := newBusyChat(t, nil, manager)
			ctx := interaction.WithReporter(context.Background(), func(event interaction.Event) {
				service.beginApproval(context.Background(), external, inbound(""), event.Request)
			})
			decision := make(chan error, 1)
			go func() { decision <- manager.RequestPermission(ctx, 7, "delete files", "") }()
			receive(t, external)
			service.handleInbound(context.Background(), inbound(text))
			select {
			case err := <-decision:
				if !errors.Is(err, interaction.ErrDenied) {
					t.Fatalf("decision = %v, want ErrDenied", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the request is still pending")
			}
			if queued := len(service.queues[bindingKey("test", "chat")]); queued != 1 {
				t.Fatalf("queued %d messages, want the command", queued)
			}
		})
	}
}

func TestCommandsFollowQueuedSessionChange(t *testing.T) {
	commands := command.NewService(nil, nil, nil, nil, nil, nil, nil, nil)
	goals := &fakeGoals{running: true}
	commands.SetGoals(goals)
	service, external := newBusyChat(t, commands, interaction.NewManager())
	key := bindingKey("test", "chat")
	for _, text := range []string{"/new", "/goal tests pass", "/status"} {
		service.handleInbound(context.Background(), inbound(text))
	}
	if queued := len(service.queues[key]); queued != 3 || goals.stored != "" {
		t.Fatalf("queued %d, stored goal %q; want 3 and none", queued, goals.stored)
	}
	service.finishChange(service.sessionChanges, key)
	service.handleInbound(context.Background(), inbound("/goal tests pass"))
	receive(t, external)
	if goals.stored != "tests pass" {
		t.Fatalf("stored goal %q after the change finished", goals.stored)
	}
}

func TestFirstCommandsShareOneSession(t *testing.T) {
	service, _ := newBusyChat(t, nil, nil)
	if err := service.db.AutoMigrate(&store.Session{}, &store.Project{}); err != nil {
		t.Fatal(err)
	}
	projects, err := project.New(service.db, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service.projects = projects
	service.sessions = session.New(service.db)
	service.registries = registry.NewStore(&registry.Registry{Concierges: map[string]registry.Concierge{"a": {Name: "a"}}})
	ids := make(chan uint, 4)
	for range cap(ids) {
		go func() {
			id, err := service.boundSession("test", "new chat")
			if err != nil {
				t.Error(err)
			}
			ids <- id
		}()
	}
	first := <-ids
	for range cap(ids) - 1 {
		if id := <-ids; id != first {
			t.Errorf("session %d, want %d", id, first)
		}
	}
}

func TestUnusedAttachmentsAreRemoved(t *testing.T) {
	service, external := newBusyChat(t, command.NewService(nil, nil, nil, nil, nil, nil, nil, nil), interaction.NewManager())
	send := func(text string) string {
		path := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		service.handleInbound(context.Background(), inbound(text, channels.Attachment{Path: path}))
		return path
	}
	path := send("/ping")
	if got := receive(t, external); got != "pong" {
		t.Fatalf("/ping = %q", got)
	}
	if got := receive(t, external); got != attachmentsIgnored {
		t.Fatalf("notice = %q", got)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file sent with a command: %v", err)
	}
	for range maxQueuedMessages {
		service.enqueue(context.Background(), inbound("hello"))
	}
	path = send("hello")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file of a rejected message: %v", err)
	}
}

func TestReadOnlyCommandsKeepOrder(t *testing.T) {
	service, external := newBusyChat(t, command.NewService(nil, nil, nil, nil, nil, nil, nil, nil), nil)
	for range 10 {
		service.handleInbound(context.Background(), inbound("/help"))
		service.handleInbound(context.Background(), inbound("/ping"))
	}
	for i := range 20 {
		if got := receive(t, external); (got == "pong") != (i%2 == 1) {
			t.Fatalf("reply %d = %q, out of order", i, got)
		}
	}
}

func TestStatusFollowsQueuedActivate(t *testing.T) {
	commands := command.NewService(nil, nil, nil, nil, nil, nil, nil, nil)
	service, external := newBusyChat(t, commands, interaction.NewManager())
	key := bindingKey("test", "chat")
	for _, text := range []string{"/enable plugin x", "/status", "/ping"} {
		service.handleInbound(context.Background(), inbound(text))
	}
	if got := receive(t, external); got != "pong" {
		t.Fatalf("reply = %q, want only /ping answered", got)
	}
	if queued := len(service.queues[key]); queued != 2 {
		t.Fatalf("queued %d, want /enable and /status", queued)
	}
	service.finishChange(service.settingsChanges, key)
	if len(service.settingsChanges) != 0 {
		t.Fatal("the finished change is still counted")
	}
}

func TestBindingRemembersPreviousSession(t *testing.T) {
	service, _ := newBusyChat(t, nil, nil)
	previous := func(want uint) {
		t.Helper()
		if got, err := service.previousSession("test", "chat"); err != nil || got != want {
			t.Fatalf("previous = %d, %v; want %d", got, err, want)
		}
	}
	previous(0)
	for _, step := range []struct{ bind, previous uint }{{7, 0}, {8, 7}, {8, 7}, {7, 8}} {
		if err := service.saveBinding("test", "chat", step.bind); err != nil {
			t.Fatal(err)
		}
		previous(step.previous)
		if id, err := service.boundSession("test", "chat"); err != nil || id != step.bind {
			t.Fatalf("bound = %d, %v; want %d", id, err, step.bind)
		}
	}
}

func TestCdTogglesSessions(t *testing.T) {
	service, external := newBusyChat(t, nil, nil)
	if err := service.db.AutoMigrate(&store.Session{}, &store.Project{}, &store.ChatMessage{}); err != nil {
		t.Fatal(err)
	}
	projects, err := project.New(service.db, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bound, err := projects.Create("p", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []uint{7, 8} {
		if err := service.db.Create(&store.Session{ID: id, ProjectID: bound.ID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	service.sessions, service.projects = session.New(service.db), projects
	service.commands = command.NewService(registry.NewStore(&registry.Registry{}), nil, nil, service.sessions, notify.New(""), service.db, projects, nil)
	service.process(context.Background(), inbound("/cd"))
	if got := receive(t, external); !strings.Contains(got, "no previous session") {
		t.Fatalf("first /cd = %q", got)
	}
	if err := service.saveBinding("test", "chat", 8); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"session: 7 ", "session: 8 "} {
		service.process(context.Background(), inbound("/cd"))
		if got := receive(t, external); !strings.HasPrefix(got, want) {
			t.Fatalf("/cd = %q, want status of %q", got, want)
		}
	}
}
