package session

import (
	"strings"
	"time"

	"github.com/Cyvadra/ds4"
	"github.com/Cyvadra/hephaestus/internal/store"
	"gorm.io/gorm"
)

// AcceptMessageTx persists input in the caller's session-locked acceptance transaction.
func (s *Service) AcceptMessageTx(tx *gorm.DB, sessionID, projectID uint, text string, attachments []store.MessageAttachment, expectedLeaf, selectedLeaf *uint, selectRoot bool) (*store.ChatMessage, error) {
	var sess store.Session
	if err := tx.First(&sess, sessionID).Error; err != nil {
		return nil, err
	}
	if sess.ProjectID != projectID {
		return nil, gorm.ErrRecordNotFound
	}
	if expectedLeaf != nil && (sess.ActiveLeafMessageID == nil || *sess.ActiveLeafMessageID != *expectedLeaf) {
		return nil, ErrStaleActiveLeaf
	}
	parent := sess.ActiveLeafMessageID
	if selectRoot {
		parent = nil
	} else if selectedLeaf != nil {
		parent = selectedLeaf
	}
	messages := []store.ChatMessage{{Role: ds4.RoleUser, Content: text, Timestamp: time.Now(), Attachments: attachments}}
	if err := insertChain(tx, sessionID, parent, messages); err != nil {
		return nil, err
	}
	if err := attachMessageUploads(tx, sessionID, projectID, messages); err != nil {
		return nil, err
	}
	if err := tx.Model(&sess).Updates(map[string]any{"active_leaf_message_id": messages[0].ID, "last_message_time": messages[0].Timestamp}).Error; err != nil {
		return nil, err
	}
	return &messages[0], nil
}

// ReconcileAcceptedInput preserves the accepted identity while applying incoming-hook
// edits and inserting hook-generated messages immediately before that input.
func (s *Service) ReconcileAcceptedInput(sessionID, inputID, runID uint, prefix []store.ChatMessage, edited store.ChatMessage) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		sess, err := store.LockSession(tx, sessionID)
		if err != nil {
			return err
		}
		if runID != 0 {
			if err := lockLiveRun(tx, sessionID, runID, "input_message_id = ?", inputID); err != nil {
				return err
			}
		}
		if sess.ActiveLeafMessageID == nil || *sess.ActiveLeafMessageID != inputID {
			return ErrStaleActiveLeaf
		}
		var input store.ChatMessage
		if err := tx.Where("id = ? AND session_id = ? AND role = ?", inputID, sessionID, ds4.RoleUser).First(&input).Error; err != nil {
			return err
		}
		var children int64
		if err := tx.Model(&store.ChatMessage{}).Where("session_id = ? AND parent_message_id = ?", sessionID, inputID).Count(&children).Error; err != nil {
			return err
		}
		if children != 0 {
			return ErrStaleActiveLeaf
		}
		parent := input.ParentMessageID
		if len(prefix) > 0 {
			if err := insertChain(tx, sessionID, parent, prefix); err != nil {
				return err
			}
			if err := attachMessageUploads(tx, sessionID, sess.ProjectID, prefix); err != nil {
				return err
			}
			parent = &prefix[len(prefix)-1].ID
		}
		return tx.Model(&input).Updates(map[string]any{"parent_message_id": parent, "content": strings.ToValidUTF8(edited.Content, "�"), "reasoning_content": strings.ToValidUTF8(edited.ReasoningContent, "�")}).Error
	})
}
