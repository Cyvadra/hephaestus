package channel

import (
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/pkg/channels"
)

// recoverPending only looks up an existing binding: receiving a reply must
// never create a session or turn while the old owner awaits an answer.
func (s *Service) recoverPending(message channels.InboundMessage) error {
	key := bindingKey(message.Channel, message.ChatID)
	s.mu.Lock()
	_, exists := s.pending[key]
	s.mu.Unlock()
	if exists || s.db == nil {
		return nil
	}
	var binding store.ChannelBinding
	result := s.db.Where("channel = ? AND chat_id = ?", message.Channel, message.ChatID).Limit(1).Find(&binding)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return nil
	}
	// Only recover prompts raised by a turn this channel started: a web-UI
	// turn on the same session must not have its approval decided by an
	// unrelated chat message.
	var run store.ChatRun
	result = s.db.Where("session_id = ? AND status IN ?", binding.SessionID,
		[]store.ChatRunStatus{store.ChatRunPending, store.ChatRunRunning, store.ChatRunCancelling}).Limit(1).Find(&run)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 || run.Request.Data()["channel"] != message.Channel {
		return nil
	}
	req, ok, err := s.interactionControls.Pending(binding.SessionID)
	if err != nil || !ok {
		return err
	}
	kind := interaction.EventAskPermission
	if req.Kind == "questions" {
		kind = interaction.EventAskQuestions
	}
	s.mu.Lock()
	if _, exists := s.pending[key]; !exists {
		s.pending[key] = pendingInteraction{kind: kind, sessionID: req.SessionID, requestID: req.ID, questions: req.Questions}
	}
	s.mu.Unlock()
	return nil
}
