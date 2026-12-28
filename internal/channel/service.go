// Package channel bridges external channels to the chat and command services.
package channel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/command"
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/media"
	"github.com/Cyvadra/hephaestus/internal/project"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/tools"
	"github.com/Cyvadra/hephaestus/pkg/channels"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	defaultApprovalTimeout = 30 * time.Second
	defaultTextImageWait   = 900 * time.Millisecond

	approvalConfirmedChinese              = "确认"
	automaticApprovalEnableChinese        = "全部同意"
	automaticApprovalEnableSessionChinese = "允许当前会话中所有操作"
	automaticApprovalCancelChinese        = "取消自动授权"
	automaticApprovalEnableEnglish        = "approve all"
	automaticApprovalEnableSessionEnglish = "allow all operations in this session"
	automaticApprovalCancelEnglish        = "cancel automatic approval"

	approvalPrompt                    = "\nReply \"确认\" or \"yes\" to approve; any other reply denies. Approval is automatic after the timeout."
	automaticApprovalPrompt           = "\nReply \"全部同意\" or \"approve all\" to allow later operations in this session; reply \"取消自动授权\" or \"cancel automatic approval\" to turn this off."
	automaticApprovalEnabledResponse  = "已允许当前会话中的后续操作。\nAutomatic approval is enabled for this session."
	automaticApprovalDisabledResponse = "已取消当前会话的自动授权。\nAutomatic approval is disabled for this session."
)

// Service owns external channels and routes each chat through one serialized
// message stack. Approval responses bypass the stack because the active turn
// is blocked waiting for them.
type Service struct {
	db                  *gorm.DB
	registries          *registry.Store
	sessions            *session.Service
	pipeline            *chat.Pipeline
	chatRuns            *chatrun.Service
	commands            *command.Service
	projects            *project.Service
	interactions        *interaction.Manager
	interactionControls interaction.Controls
	channels            []channels.Channel
	timeout             time.Duration
	textImageWait       time.Duration
	imageTextWait       time.Duration

	mu       sync.Mutex
	queues   map[string]chan channels.InboundMessage
	pending  map[string]pendingInteraction
	stopped  bool
	workers  sync.WaitGroup
	stopOnce sync.Once
}

type pendingInteraction struct {
	kind      string
	sessionID uint
	requestID uint64
	questions []interaction.Question
}

// New creates an external-channel runtime.
func New(db *gorm.DB, registries *registry.Store, sessions *session.Service, pipeline *chat.Pipeline, chatRuns *chatrun.Service, commands *command.Service, projects *project.Service, interactions *interaction.Manager, configured ...channels.Channel) *Service {
	return &Service{
		db: db, registries: registries, sessions: sessions, pipeline: pipeline,
		chatRuns: chatRuns,
		commands: commands, projects: projects, interactions: interactions,
		interactionControls: interaction.LocalControls(interactions),
		channels:            configured, timeout: defaultApprovalTimeout,
		textImageWait: defaultTextImageWait, imageTextWait: 30 * time.Second,
		queues: map[string]chan channels.InboundMessage{}, pending: map[string]pendingInteraction{},
	}
}

// SetInteractionControls installs owner-routed runtime controls before serving.
func (s *Service) SetInteractionControls(c interaction.Controls) { s.interactionControls = c }

// SetImageTextWait configures how long an image-only event waits for a
// following text event before the image hint is sent to the model.
func (s *Service) SetImageTextWait(wait time.Duration) {
	if wait > 0 {
		s.imageTextWait = wait
	}
}

// Start starts all configured channels. A channel failure stops those already
// started and is returned to the caller.
func (s *Service) Start(ctx context.Context) error {
	for index, external := range s.channels {
		external.SetHandler(s.handleInbound)
		if err := external.Start(ctx); err != nil {
			for previous := index - 1; previous >= 0; previous-- {
				_ = s.channels[previous].Stop(context.Background())
			}
			return fmt.Errorf("channel %s: start: %w", external.Name(), err)
		}
	}
	return nil
}

// Stop stops accepting channel traffic and waits for message stacks to drain.
func (s *Service) Stop(ctx context.Context) error {
	var joined error
	s.stopOnce.Do(func() {
		for _, external := range s.channels {
			joined = errors.Join(joined, external.Stop(ctx))
		}
		s.mu.Lock()
		s.stopped = true
		for key, queue := range s.queues {
			close(queue)
			delete(s.queues, key)
		}
		s.pending = map[string]pendingInteraction{}
		s.mu.Unlock()
		s.workers.Wait()
	})
	return joined
}

func (s *Service) handleInbound(ctx context.Context, message channels.InboundMessage) {
	key := bindingKey(message.Channel, message.ChatID)
	if autoApproval, ok := automaticApprovalCommand(message.Content); ok {
		s.processAutomaticApproval(ctx, message, autoApproval)
		return
	}
	if !isPriorityCommand(message.Content) {
		if err := s.recoverPending(message); err != nil {
			if external := s.findChannel(message.Channel); external != nil {
				_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: "Could not check pending interaction: " + err.Error()})
			}
			return
		}
	}
	s.mu.Lock()
	if isPriorityCommand(message.Content) {
		if isStopCommand(message.Content) {
			delete(s.pending, key)
		}
		s.mu.Unlock()
		// /btw answers from committed context and writes nothing, so it runs
		// off the inbound loop: a slow side answer must not delay /stop or the
		// next message. /stop and /steer stay inline to keep their ordering
		// relative to the queued turn.
		if isSideQuestionCommand(message.Content) {
			s.startSideQuestion(ctx, message)
			return
		}
		s.processPriorityCommand(ctx, message)
		return
	}
	if pending, ok := s.pending[key]; ok {
		if pending.kind == interaction.EventAskQuestions {
			if strings.TrimSpace(message.Content) == "" {
				s.mu.Unlock()
				return
			}
			delete(s.pending, key)
			s.mu.Unlock()
			answers := parseQuestionAnswers(pending.questions, message.Content)
			err := s.interactionControls.RespondQuestions(pending.sessionID, pending.requestID, answers)
			if err == nil {
				return
			}
			if errors.Is(err, interaction.ErrNoPending) || errors.Is(err, interaction.ErrRequestMismatch) {
				// The question was already answered or cancelled elsewhere;
				// this is an ordinary chat message, so queue it normally.
				s.mu.Lock()
				goto enqueue
			}
			// The reply did not form valid answers. The tool is still
			// waiting, so keep routing replies to it and tell the user why.
			s.mu.Lock()
			if _, taken := s.pending[key]; !taken {
				s.pending[key] = pending
			}
			s.mu.Unlock()
			if external := s.findChannel(message.Channel); external != nil {
				_ = external.Send(ctx, channels.OutboundMessage{
					ChatID:  message.ChatID,
					Content: "Could not use that answer (" + err.Error() + "). Please reply again.\n\n" + formatQuestionsPrompt(pending.questions),
				})
			}
			return
		}
		delete(s.pending, key)
		s.mu.Unlock()
		if err := s.interactionControls.RespondPermission(pending.sessionID, pending.requestID, isApproval(message.Content)); err != nil {
			if errors.Is(err, interaction.ErrNoPending) || errors.Is(err, interaction.ErrRequestMismatch) {
				// Already answered (e.g. via /interact) or cancelled: this is
				// an ordinary chat message, so queue it normally.
				s.mu.Lock()
				goto enqueue
			}
			s.mu.Lock()
			if _, exists := s.pending[key]; !exists {
				s.pending[key] = pending
			}
			s.mu.Unlock()
			if external := s.findChannel(message.Channel); external != nil {
				_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: "Could not deliver approval: " + err.Error()})
			}
		}
		return
	}
enqueue:
	if s.stopped {
		s.mu.Unlock()
		return
	}
	queue := s.queues[key]
	if queue == nil {
		queue = make(chan channels.InboundMessage, 16)
		s.queues[key] = queue
		s.workers.Add(1)
		go s.runStack(ctx, queue)
	}
	s.mu.Unlock()
	select {
	case queue <- message:
	case <-ctx.Done():
	}
}

func isStopCommand(text string) bool {
	fields := strings.Fields(text)
	return len(fields) > 0 && fields[0] == "/stop"
}

// isPriorityCommand reports whether text must bypass the per-chat queue.
// /stop, /steer and /tasks control work already running; /btw is an
// ephemeral read-only question that should answer while the run continues.
func isPriorityCommand(text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "/stop", "/steer", "/tasks", "/btw", "/interact":
		return true
	default:
		return false
	}
}

// isSideQuestionCommand reports whether text is a /btw aside. It runs outside
// the priority path's inline execution because its answer may take as long as
// a turn.
func isSideQuestionCommand(text string) bool {
	fields := strings.Fields(text)
	return len(fields) > 0 && fields[0] == "/btw"
}

// startSideQuestion runs /btw on its own goroutine so the inbound loop keeps
// processing /stop and later messages. The goroutine is tracked by workers so
// Stop still drains it.
func (s *Service) startSideQuestion(ctx context.Context, message channels.InboundMessage) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.workers.Go(func() {
		s.processPriorityCommand(ctx, message)
	})
	s.mu.Unlock()
}

// processPriorityCommand bypasses the per-chat message queue so live run
// controls can affect the turn currently occupying that queue. /btw also
// lands here because it must not wait for the queued turn, but it is invoked
// from startSideQuestion's goroutine so the inbound loop stays responsive.
func (s *Service) processPriorityCommand(ctx context.Context, message channels.InboundMessage) {
	external := s.findChannel(message.Channel)
	if external == nil {
		return
	}
	sessionID, err := s.boundSession(message.Channel, message.ChatID)
	if err != nil {
		_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: err.Error()})
		return
	}
	result, err := s.commands.ExecuteResultContext(ctx, sessionID, message.Content)
	response := result.Response
	if err != nil {
		response = err.Error()
	}
	_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: response})
}

func (s *Service) runStack(ctx context.Context, queue <-chan channels.InboundMessage) {
	defer s.workers.Done()
	var pending *channels.InboundMessage
	for {
		var message channels.InboundMessage
		var open bool
		if pending != nil {
			message = *pending
		} else {
			message, open = <-queue
			if !open {
				return
			}
		}
		message, pending, open = s.collectMessage(queue, message)
		if !open {
			return
		}
		s.process(ctx, message)
	}
}

func (s *Service) collectMessage(queue <-chan channels.InboundMessage, first channels.InboundMessage) (channels.InboundMessage, *channels.InboundMessage, bool) {
	if strings.TrimSpace(first.Content) == "" && len(first.Attachments) > 0 {
		return collectInbound(queue, first, s.imageTextWait, true)
	}
	if strings.TrimSpace(first.Content) != "" {
		return collectInbound(queue, first, s.textImageWait, false)
	}
	return first, nil, true
}

// collectInbound combines attachments arriving adjacent to a text event. For
// image-first traffic, text is required until timeout; for text-first traffic,
// only attachment-only events within the short grace period are combined.
func collectInbound(queue <-chan channels.InboundMessage, first channels.InboundMessage, wait time.Duration, imageFirst bool) (channels.InboundMessage, *channels.InboundMessage, bool) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	message := first
	for {
		select {
		case next, ok := <-queue:
			if !ok {
				return channels.InboundMessage{}, nil, false
			}
			if imageFirst {
				message.Attachments = append(message.Attachments, next.Attachments...)
				if strings.TrimSpace(next.Content) != "" {
					message.Content = next.Content
					return message, nil, true
				}
				continue
			}
			if strings.TrimSpace(next.Content) == "" && len(next.Attachments) > 0 {
				message.Attachments = append(message.Attachments, next.Attachments...)
				continue
			}
			return message, &next, true
		case <-timer.C:
			if imageFirst {
				message.Content = "[hint: user just sent this image]"
			}
			return message, nil, true
		}
	}
}

func (s *Service) process(ctx context.Context, message channels.InboundMessage) {
	external := s.findChannel(message.Channel)
	if external == nil {
		return
	}
	sessionID, err := s.boundSession(message.Channel, message.ChatID)
	if err != nil {
		_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: err.Error()})
		return
	}
	message.Attachments = s.persistInboundAttachments(sessionID, message.Attachments)
	if len(message.Attachments) > 0 {
		visualCount := 0
		for _, attachment := range message.Attachments {
			if media.SupportedVisual(normalizedMIME(attachment.MIME, attachment.Name)) {
				visualCount++
			}
		}
		log.Printf("channel: received %d attachment(s) for %s/%s (%d visual input(s))", len(message.Attachments), message.Channel, message.ChatID, visualCount)
	}

	text := message.Content
	for _, attachment := range message.Attachments {
		text += fmt.Sprintf("\n[received file: %s, path: %s]", attachment.Name, attachment.Path)
	}
	var editParentLeafID *uint
	isEdit := false
	var accept func(*gorm.DB, *store.ChatRun) error
	if command.IsCommand(text) {
		commandCtx := interaction.WithReporter(ctx, func(event interaction.Event) {
			switch event.Type {
			case interaction.EventAskPermission:
				s.beginApproval(ctx, external, message, event.Request)
			case interaction.EventAskQuestions:
				s.beginQuestions(ctx, external, message, event.Request)
			}
		})
		result, executeErr := s.commands.ExecuteResultContext(commandCtx, sessionID, text)
		if executeErr == nil && result.Edit != nil {
			text = result.Edit.Text
			editParentLeafID = result.Edit.ParentLeafID
			isEdit = true
		} else if executeErr == nil && result.StartText != "" {
			text = result.StartText
			if storeGoal := result.StartAccept; storeGoal != nil {
				accept = func(tx *gorm.DB, _ *store.ChatRun) error { return storeGoal(tx) }
			}
		} else {
			response := result.Response
			if executeErr == nil && result.SessionTarget != nil {
				executeErr = s.saveBinding(message.Channel, message.ChatID, result.SessionTarget.ID)
			}
			if executeErr != nil {
				response = executeErr.Error()
			}
			if response != "" {
				_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: response})
			}
			if executeErr == nil && result.Summary != "" {
				// Sent on its own: a summary the channel rejects as too long must
				// not take the outcome with it.
				if err := external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: result.Summary}); err != nil {
					log.Printf("channel: send summary to %s/%s: %v", message.Channel, message.ChatID, err)
					_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: "The summary could not be sent here. Open the session in the web app to read it."})
				}
			}
			if executeErr == nil {
				for _, replayed := range result.ReplayedMessages {
					if replayed.Content != "" {
						_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: formatReplayedMessage(replayed)})
					}
					if replayed.Role == "assistant" && replayed.MessageID != 0 {
						s.sendAttachments(ctx, external, message.ChatID, sessionID, replayed.MessageID)
					}
				}
			}
			return
		}
	}

	sessionRow, err := s.sessions.Get(sessionID)
	if err != nil {
		_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: fmt.Sprintf("channel: load active session: %v", err)})
		return
	}
	done := make(chan struct{})
	key := bindingKey(message.Channel, message.ChatID)
	_, err = s.chatRuns.StartAccepted(sessionID, sessionRow.ProjectID, store.ChatRunMessage, chatrun.Origin{Channel: message.Channel, ChatID: message.ChatID}.Request(text), accept, func(turnCtx context.Context, onDelta func(chat.StreamEvent)) (*chatrun.Result, error) {
		defer close(done)
		defer s.clearPending(key, sessionID)
		turnOptions := channelTurnOptions(sessionRow.ActiveLeafMessageID, message.Attachments, func(event chat.StreamEvent) {
			onDelta(event)
			if event.Interaction != nil {
				switch event.Type {
				case interaction.EventAskPermission:
					s.beginApproval(ctx, external, message, *event.Interaction)
				case interaction.EventAskQuestions:
					s.beginQuestions(ctx, external, message, *event.Interaction)
				}
			}
			// Reasoning, deltas and tool events intentionally become "_" at the
			// external-channel boundary and are not sent.
		})
		if isEdit {
			turnOptions.SelectedLeaf = editParentLeafID
			turnOptions.SelectRoot = editParentLeafID == nil
		}
		result, runErr := s.pipeline.Run(turnCtx, sessionID, text, turnOptions)
		if runErr != nil {
			if !errors.Is(runErr, context.Canceled) {
				_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: runErr.Error()})
			}
			return nil, runErr
		}
		if result == nil || result.Message == nil {
			return nil, nil
		}
		_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: result.Message.Content})
		s.sendAttachments(ctx, external, message.ChatID, sessionID, result.Message.ID)
		return &chatrun.Result{FinalMessageID: &result.Message.ID, Response: map[string]any{"content": result.Message.Content}}, nil
	})
	if err != nil {
		response := err.Error()
		if errors.Is(err, chatrun.ErrRunActive) {
			response = "A task is already running for this session."
		}
		_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: response})
		return
	}
	<-done
}

func formatReplayedMessage(message command.ReplayedMessage) string {
	if message.Role == "user" {
		return "User: " + message.Content
	}
	return message.Content
}

func channelTurnOptions(expectedLeaf *uint, attachments []channels.Attachment, onDelta func(chat.StreamEvent)) chat.TurnOptions {
	options := chat.TurnOptions{ExpectedLeaf: expectedLeaf, OnDelta: onDelta}
	for _, attachment := range attachments {
		attachment.MIME = normalizedMIME(attachment.MIME, attachment.Name)
		kind := store.MessageAttachmentUserUpload
		if media.SupportedVisual(attachment.MIME) {
			kind = store.MessageAttachmentVisualInput
		}
		options.UploadAttachments = append(options.UploadAttachments, store.MessageAttachment{
			Path: attachment.Path, Name: attachment.Name, MIME: attachment.MIME, Kind: kind,
		})
	}
	return options
}

func normalizedMIME(mediaType, name string) string {
	if parsed, _, err := mime.ParseMediaType(mediaType); err == nil && parsed != "" {
		return strings.ToLower(parsed)
	}
	if extensionMIME := mime.TypeByExtension(filepath.Ext(name)); extensionMIME != "" {
		parsed, _, _ := mime.ParseMediaType(extensionMIME)
		return strings.ToLower(parsed)
	}
	return "application/octet-stream"
}

func (s *Service) persistInboundAttachments(sessionID uint, attachments []channels.Attachment) []channels.Attachment {
	if len(attachments) == 0 {
		return nil
	}
	sessionRow, err := s.sessions.Get(sessionID)
	if err != nil {
		log.Printf("channel: load session %d for inbound attachments: %v", sessionID, err)
		return nil
	}
	projectRow, err := s.projects.Get(sessionRow.ProjectID)
	if err != nil {
		log.Printf("channel: load project %d for inbound attachments: %v", sessionRow.ProjectID, err)
		return nil
	}
	directory := filepath.Join(s.projects.Path(*projectRow), "uploads", time.Now().Format("2006-01-02"))
	if err := os.MkdirAll(directory, 0o755); err != nil {
		log.Printf("channel: create inbound attachment directory %q: %v", directory, err)
		return nil
	}
	persisted := make([]channels.Attachment, 0, len(attachments))
	for _, attachment := range attachments {
		name := filepath.Base(attachment.Name)
		if name == "." || name == "" {
			name = filepath.Base(attachment.Path)
		}
		target := availablePath(directory, name)
		if err := copyFile(attachment.Path, target); err != nil {
			log.Printf("channel: persist inbound attachment %q: %v", name, err)
			continue
		}
		_ = os.Remove(attachment.Path)
		attachment.Path = filepath.ToSlash(filepath.Join("uploads", filepath.Base(directory), filepath.Base(target)))
		attachment.Name = filepath.Base(target)
		persisted = append(persisted, attachment)
	}
	return persisted
}

func availablePath(directory, name string) string {
	extension := filepath.Ext(name)
	stem := strings.TrimSuffix(name, extension)
	for index := 0; ; index++ {
		candidateName := name
		if index > 0 {
			candidateName = fmt.Sprintf("%s (%d)%s", stem, index, extension)
		}
		candidate := filepath.Join(directory, candidateName)
		if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate
		}
	}
}

func copyFile(sourcePath, targetPath string) error {
	source, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenFile(targetPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(target, source); err != nil {
		target.Close()
		_ = os.Remove(targetPath)
		return err
	}
	return target.Close()
}

// beginApproval asks the chat to decide request and approves it when no reply
// arrives in time. That is a deliberate trade of security for convenience, and
// it applies to automatic turns too.
func (s *Service) beginApproval(ctx context.Context, external channels.Channel, message channels.InboundMessage, request interaction.Request) {
	key := bindingKey(message.Channel, message.ChatID)
	s.mu.Lock()
	s.pending[key] = pendingInteraction{
		kind:      interaction.EventAskPermission,
		sessionID: request.SessionID,
		requestID: request.ID,
	}
	s.mu.Unlock()
	prompt := request.Title
	if request.Details != "" {
		prompt += "\n" + request.Details
	}
	prompt += approvalPrompt
	prompt += automaticApprovalPrompt
	_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: prompt})
	time.AfterFunc(s.timeout, func() {
		s.mu.Lock()
		pending, ok := s.pending[key]
		if ok && pending.requestID == request.ID {
			delete(s.pending, key)
		}
		s.mu.Unlock()
		if ok && pending.requestID == request.ID {
			_ = s.interactionControls.RespondPermission(request.SessionID, request.ID, true)
		}
	})
}

func (s *Service) beginQuestions(ctx context.Context, external channels.Channel, message channels.InboundMessage, request interaction.Request) {
	key := bindingKey(message.Channel, message.ChatID)
	s.mu.Lock()
	s.pending[key] = pendingInteraction{
		kind:      interaction.EventAskQuestions,
		sessionID: request.SessionID,
		requestID: request.ID,
		questions: request.Questions,
	}
	s.mu.Unlock()
	prompt := formatQuestionsPrompt(request.Questions)
	_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: prompt})
}

func (s *Service) clearPending(key string, sessionID uint) {
	s.mu.Lock()
	if pending, ok := s.pending[key]; ok && pending.sessionID == sessionID {
		delete(s.pending, key)
	}
	s.mu.Unlock()
}

func (s *Service) boundSession(channelName, chatID string) (uint, error) {
	var binding store.ChannelBinding
	result := s.db.Where("channel = ? AND chat_id = ?", channelName, chatID).Limit(1).Find(&binding)
	if result.Error != nil {
		return 0, fmt.Errorf("channel: load session binding: %w", result.Error)
	}
	if result.RowsAffected > 0 {
		return binding.SessionID, nil
	}

	reg := s.registries.Current()
	names := make([]string, 0, len(reg.Concierges))
	for name := range reg.Concierges {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return 0, errors.New("channel: no concierge is configured")
	}
	defaultProject, err := s.projects.EnsureDefault()
	if err != nil {
		return 0, err
	}
	concierge := reg.Concierges[names[0]]
	identity := reg.Identities[concierge.Identity]
	created, err := s.sessions.CreateFromConcierge(concierge, defaultProject.ID, identity.ReasoningEffort)
	if err != nil {
		return 0, err
	}
	if err := s.saveBinding(channelName, chatID, created.ID); err != nil {
		return 0, err
	}
	return created.ID, nil
}

func (s *Service) saveBinding(channelName, chatID string, sessionID uint) error {
	return s.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "channel"}, {Name: "chat_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"session_id", "updated_at"}),
	}).Create(&store.ChannelBinding{Channel: channelName, ChatID: chatID, SessionID: sessionID}).Error
}

func (s *Service) sendAttachments(ctx context.Context, external channels.Channel, chatID string, sessionID, messageID uint) {
	fileChannel, ok := external.(channels.FileChannel)
	if !ok {
		return
	}
	sessionRow, err := s.sessions.Get(sessionID)
	if err != nil {
		return
	}
	projectRow, err := s.projects.Get(sessionRow.ProjectID)
	if err != nil {
		return
	}
	attachments, err := s.sessions.MessageAttachments(messageID)
	if err != nil {
		return
	}
	for _, attachment := range attachments {
		if attachment.Kind != store.MessageAttachmentAssistantDelivery {
			continue
		}
		// Re-resolve on every send so moved or deleted files are skipped.
		resolved, delivery, err := tools.ResolveProjectFile(s.projects.Path(*projectRow), attachment.Path)
		if err == nil {
			_ = fileChannel.SendFile(ctx, chatID, channels.Attachment{Path: resolved, Name: delivery.Name, MIME: delivery.MIME})
		}
	}
}

func (s *Service) findChannel(name string) channels.Channel {
	for _, external := range s.channels {
		if external.Name() == name {
			return external
		}
	}
	return nil
}

func bindingKey(channelName, chatID string) string { return channelName + "\x00" + chatID }

func isApproval(text string) bool {
	normalized := strings.ToLower(strings.TrimSpace(text))
	switch normalized {
	case approvalConfirmedChinese, "yes", "y", "1":
		return true
	default:
		return false
	}
}

func automaticApprovalCommand(text string) (enabled bool, ok bool) {
	normalized := strings.ToLower(strings.TrimSpace(text))
	switch normalized {
	case automaticApprovalEnableChinese, automaticApprovalEnableSessionChinese,
		automaticApprovalEnableEnglish, automaticApprovalEnableSessionEnglish:
		return true, true
	case automaticApprovalCancelChinese, automaticApprovalCancelEnglish:
		return false, true
	default:
		return false, false
	}
}

func (s *Service) processAutomaticApproval(ctx context.Context, message channels.InboundMessage, enabled bool) {
	external := s.findChannel(message.Channel)
	if external == nil {
		return
	}
	sessionID, err := s.boundSession(message.Channel, message.ChatID)
	if err != nil {
		_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: err.Error()})
		return
	}
	if enabled {
		key := bindingKey(message.Channel, message.ChatID)
		s.mu.Lock()
		if pending, ok := s.pending[key]; ok && pending.kind == interaction.EventAskPermission {
			delete(s.pending, key)
		}
		s.mu.Unlock()
		err = s.interactionControls.EnableAutoApprove(sessionID)
	} else {
		err = s.interactionControls.SetAutoApprove(sessionID, false)
	}
	if err != nil {
		_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: err.Error()})
		return
	}
	response := automaticApprovalEnabledResponse
	if !enabled {
		response = automaticApprovalDisabledResponse
	}
	_ = external.Send(ctx, channels.OutboundMessage{ChatID: message.ChatID, Content: response})
}
