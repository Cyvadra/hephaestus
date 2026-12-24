package channel

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync/atomic"

	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/pkg/channels"
)

// Relay delivers automatic turns to external chats through whichever Service
// is running. Channels run only in the leader and are replaced every
// leadership term, while chat runs outlive them.
type Relay struct {
	current atomic.Pointer[Service]
}

// Attach installs the running service.
func (r *Relay) Attach(service *Service) { r.current.Store(service) }

// Detach removes service unless another one has replaced it.
func (r *Relay) Detach(service *Service) { r.current.CompareAndSwap(service, nil) }

// Wrap implements chatrun.Relay.
func (r *Relay) Wrap(sessionID uint, origin chatrun.Origin, execute chatrun.Execute) chatrun.Execute {
	return func(ctx context.Context, onDelta func(chat.StreamEvent)) (*chatrun.Result, error) {
		// Resolved per message: channels may stop, or the chat may switch to
		// another session, while the turn runs.
		target := func() (*Service, channels.Channel) {
			service := r.current.Load()
			if service == nil {
				return nil, nil
			}
			external := service.findChannel(origin.Channel)
			if external == nil || !service.chatBoundTo(origin, sessionID) {
				return nil, nil
			}
			return service, external
		}
		chatMessage := channels.InboundMessage{Channel: origin.Channel, ChatID: origin.ChatID}
		defer func() {
			if service := r.current.Load(); service != nil {
				service.clearPending(bindingKey(origin.Channel, origin.ChatID), sessionID)
			}
		}()
		result, runErr := execute(ctx, func(event chat.StreamEvent) {
			onDelta(event)
			if event.Interaction == nil {
				return
			}
			service, external := target()
			if service == nil {
				return
			}
			switch event.Type {
			case interaction.EventAskPermission:
				service.beginApproval(ctx, external, chatMessage, *event.Interaction)
			case interaction.EventAskQuestions:
				service.beginQuestions(ctx, external, chatMessage, *event.Interaction)
			}
		})
		service, external := target()
		if service == nil {
			return result, runErr
		}
		if runErr != nil {
			if !errors.Is(runErr, context.Canceled) {
				_ = external.Send(ctx, channels.OutboundMessage{ChatID: origin.ChatID, Content: runErr.Error()})
			}
			return result, runErr
		}
		if result != nil && result.FinalMessageID != nil {
			if err := service.sendReply(ctx, external, origin.ChatID, sessionID, *result.FinalMessageID); err != nil {
				log.Printf("channel: relay automatic turn of session %d: %v", sessionID, err)
			}
		}
		return result, nil
	}
}

// chatBoundTo reports whether the chat still shows sessionID.
func (s *Service) chatBoundTo(origin chatrun.Origin, sessionID uint) bool {
	var count int64
	err := s.db.Model(&store.ChannelBinding{}).
		Where("channel = ? AND chat_id = ? AND session_id = ?", origin.Channel, origin.ChatID, sessionID).Count(&count).Error
	if err != nil {
		log.Printf("channel: check binding of session %d: %v", sessionID, err)
	}
	return count > 0
}

// sendReply sends a stored assistant message and the files it delivers.
func (s *Service) sendReply(ctx context.Context, external channels.Channel, chatID string, sessionID, messageID uint) error {
	var message store.ChatMessage
	if err := s.db.First(&message, messageID).Error; err != nil {
		return fmt.Errorf("load message %d: %w", messageID, err)
	}
	if message.Content != "" {
		if err := external.Send(ctx, channels.OutboundMessage{ChatID: chatID, Content: message.Content}); err != nil {
			return err
		}
	}
	s.sendAttachments(ctx, external, chatID, sessionID, messageID)
	return nil
}
