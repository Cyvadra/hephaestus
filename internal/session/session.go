// Package session implements Session lifecycle, active-path reconstruction
// and the compression-cache validator described in the design doc. Active
// path resolution always walks the full ChatMessage set for a session in
// memory rather than issuing one query per hop.
package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Service provides session lifecycle operations backed by db.
type Service struct {
	db *gorm.DB
}

var (
	// ErrStaleActiveLeaf means another request changed the active branch
	// after this caller assembled its turn.
	ErrStaleActiveLeaf  = errors.New("session: active leaf changed")
	ErrInvalidParent    = errors.New("session: parent message does not belong to session")
	ErrMessageNotFound  = errors.New("session: message not found")
	ErrNotAssistant     = errors.New("session: message is not an assistant message")
	ErrNothingToFork    = errors.New("session: no completed assistant message to fork from")
	ErrToolCallMessage  = errors.New("session: assistant messages with tool calls cannot be edited")
	ErrMessageNotOnPath = errors.New("session: message is not on the selected active path")
	ErrEmptyContent     = errors.New("session: message content cannot be empty")
	ErrSessionBusy      = errors.New("session: background work is active")
	ErrRunOutputFenced  = errors.New("session: run output is no longer accepted")
)

// Patch describes user-editable session metadata. Nil fields are unchanged.
type Patch struct {
	Title           *string
	Archived        *bool
	Pinned          *bool
	ReasoningEffort *string
	EnableWebSearch *bool
}

// ValidationError reports a rejected session metadata change.
type ValidationError string

func (e ValidationError) Error() string { return string(e) }

// New creates a Service backed by db.
func New(db *gorm.DB) *Service { return &Service{db: db} }

// Get loads one Session by id.
func (s *Service) Get(sessionID uint) (*store.Session, error) {
	var sess store.Session
	if err := s.db.First(&sess, sessionID).Error; err != nil {
		return nil, err
	}
	return &sess, nil
}

// ListByProject returns sessions in one Project ordered for chat lists.
func (s *Service) ListByProject(projectID uint) ([]store.Session, error) {
	var sessions []store.Session
	if err := s.db.Where("project_id = ? AND parent_subagent_run_id IS NULL", projectID).Order("last_message_time desc, id desc").Find(&sessions).Error; err != nil {
		return nil, err
	}
	return sessions, nil
}

// Attachment loads one message attachment after validating that it belongs to
// sessionID and that the attachment's Project matches the Session Project.
func (s *Service) Attachment(sessionID, attachmentID uint) (*store.Session, *store.MessageAttachment, error) {
	sess, err := s.Get(sessionID)
	if err != nil {
		return nil, nil, err
	}
	var attachment store.MessageAttachment
	if err := s.db.Where("id = ? AND session_id = ?", attachmentID, sessionID).First(&attachment).Error; err != nil {
		return sess, nil, err
	}
	if attachment.ProjectID != sess.ProjectID {
		return sess, nil, gorm.ErrRecordNotFound
	}
	return sess, &attachment, nil
}

// MessageAttachments returns attachments for one message.
func (s *Service) MessageAttachments(messageID uint) ([]store.MessageAttachment, error) {
	var attachments []store.MessageAttachment
	if err := s.db.Where("message_id = ?", messageID).Find(&attachments).Error; err != nil {
		return nil, err
	}
	return attachments, nil
}

// UploadsByPath returns the newest upload record of each path in the project,
// in the order of paths. Unknown paths are skipped.
func (s *Service) UploadsByPath(projectID uint, paths []string) ([]store.MessageAttachment, error) {
	var rows []store.MessageAttachment
	if err := s.db.Where("project_id = ? AND path IN ? AND kind IN ?", projectID, paths,
		[]string{store.MessageAttachmentUserUpload, store.MessageAttachmentVisualInput}).Order("id").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("session: find uploads: %w", err)
	}
	newest := make(map[string]store.MessageAttachment, len(rows))
	for _, row := range rows {
		newest[row.Path] = row
	}
	var out []store.MessageAttachment
	for _, path := range paths {
		if row, ok := newest[path]; ok {
			delete(newest, path)
			out = append(out, store.MessageAttachment{Path: row.Path, Name: row.Name, Size: row.Size, MIME: row.MIME, Kind: row.Kind})
		}
	}
	return out, nil
}

// CreateFromConcierge creates a new Session whose initial Settings are a
// snapshot of concierge's identity/impressions/tool groups/plugins, with
// the initial runtime state (reasoning effort and web-search availability)
// derived from the identity and persisted atomically with the session row.
func (s *Service) CreateFromConcierge(concierge registry.Concierge, projectID uint, reasoningEffort string) (*store.Session, error) {
	return s.CreateFromConciergeWithSettings(concierge, projectID, reasoningEffort, SettingsFromConcierge(concierge))
}

// CreateFromConciergeWithSettings creates a Session using validated settings
// chosen from the Concierge's available capabilities.
func (s *Service) CreateFromConciergeWithSettings(concierge registry.Concierge, projectID uint, reasoningEffort string, settings store.SessionSettings) (*store.Session, error) {
	enableWebSearch := true
	now := time.Now()
	sess := &store.Session{
		SourceConcierge: concierge.Name,
		ProjectID:       projectID,
		Settings:        datatypes.NewJSONType(settings),
		ReasoningEffort: reasoningEffort,
		EnableWebSearch: &enableWebSearch,
		LastMessageTime: now,
	}
	if err := s.db.Create(sess).Error; err != nil {
		return nil, fmt.Errorf("session: create: %w", err)
	}
	return sess, nil
}

// Update applies a validated metadata patch atomically and returns the
// current session row.
func (s *Service) Update(sessionID uint, patch Patch) (*store.Session, error) {
	var updated store.Session
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&updated, sessionID).Error; err != nil {
			return err
		}
		if patch.Title != nil {
			title := strings.TrimSpace(*patch.Title)
			if title == "" {
				return ValidationError("session title cannot be empty")
			}
			if len([]rune(title)) > 64 {
				return ValidationError("session title must be 64 characters or fewer")
			}
			updated.Title = title
		}
		if patch.ReasoningEffort != nil {
			switch *patch.ReasoningEffort {
			case registry.ReasoningNone, registry.ReasoningLow, registry.ReasoningHigh, registry.ReasoningMax:
				updated.ReasoningEffort = *patch.ReasoningEffort
			default:
				return ValidationError("reasoning_effort must be none, low, high, or max")
			}
		}
		if patch.Archived != nil {
			updated.FlagArchived = *patch.Archived
			if updated.FlagArchived {
				updated.FlagPinned = 0
			}
		}
		if patch.Pinned != nil {
			if *patch.Pinned && updated.FlagArchived {
				return ValidationError("an archived session cannot be pinned")
			}
			if *patch.Pinned {
				updated.FlagPinned = 1
			} else {
				updated.FlagPinned = 0
			}
		}
		if patch.EnableWebSearch != nil {
			updated.EnableWebSearch = patch.EnableWebSearch
		}
		// auto_approve is owned by the interaction store; never write back
		// the value read above, or a concurrent toggle would be undone.
		return tx.Omit("auto_approve").Save(&updated).Error
	})
	if err != nil {
		return nil, fmt.Errorf("session: update %d: %w", sessionID, err)
	}
	return &updated, nil
}

// Delete removes a session and its dependent conversation records atomically.
func (s *Service) Delete(sessionID uint) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if _, err := store.LockSession(tx, sessionID); err != nil {
			return err
		}
		return deleteSessionTree(tx, sessionID)
	})
}

func deleteSessionTree(tx *gorm.DB, sessionID uint) error {
	var active int64
	if err := tx.Model(&store.ChatRun{}).Where("session_id = ? AND status IN ?", sessionID, []store.ChatRunStatus{store.ChatRunPending, store.ChatRunRunning}).Count(&active).Error; err != nil {
		return err
	}
	if active == 0 {
		if err := tx.Model(&store.SubagentRun{}).Where("parent_session_id = ? AND status IN ?", sessionID, []store.SubagentRunStatus{store.SubagentRunPending, store.SubagentRunRunning}).Count(&active).Error; err != nil {
			return err
		}
	}
	if active == 0 {
		if err := tx.Model(&store.ToolTask{}).Where("session_id = ? AND status = ?", sessionID, store.ToolTaskRunning).Count(&active).Error; err != nil {
			return err
		}
	}
	if active > 0 {
		return ErrSessionBusy
	}

	var runs []store.SubagentRun
	if err := tx.Where("parent_session_id = ?", sessionID).Find(&runs).Error; err != nil {
		return err
	}
	for _, run := range runs {
		if run.ChildSessionID != nil {
			if err := deleteSessionTree(tx, *run.ChildSessionID); err != nil {
				return err
			}
		}
	}
	subagentRunIDs := tx.Model(&store.SubagentRun{}).Select("id").Where("parent_session_id = ?", sessionID)
	if err := tx.Where("run_id IN (?)", subagentRunIDs).Delete(&store.SubagentEvent{}).Error; err != nil {
		return err
	}
	if err := tx.Where("parent_session_id = ?", sessionID).Delete(&store.SubagentRun{}).Error; err != nil {
		return err
	}
	if err := tx.Where("session_id = ?", sessionID).Delete(&store.ChannelBinding{}).Error; err != nil {
		return fmt.Errorf("session: delete channel bindings: %w", err)
	}
	if err := tx.Model(&store.ChannelBinding{}).Where("previous_session_id = ?", sessionID).Update("previous_session_id", nil).Error; err != nil {
		return fmt.Errorf("session: clear previous session of channel bindings: %w", err)
	}
	chatRunIDs := tx.Model(&store.ChatRun{}).Select("id").Where("session_id = ?", sessionID)
	if err := tx.Where("run_id IN (?)", chatRunIDs).Delete(&store.ChatRunEvent{}).Error; err != nil {
		return err
	}
	for _, model := range []any{&store.SteeringReceipt{}, &store.ChatRun{}, &store.MessageAttachment{}, &store.ChatMessage{}, &store.Compression{}, &store.SessionGoal{}, &store.PluginState{}, &store.ToolAudit{}, &store.ToolEvent{}, &store.ToolTask{}} {
		if err := tx.Where("session_id = ?", sessionID).Delete(model).Error; err != nil {
			return err
		}
	}
	return tx.Delete(&store.Session{}, sessionID).Error
}

// SettingsFromConcierge copies a concierge's default-enabled session settings.
func SettingsFromConcierge(concierge registry.Concierge) store.SessionSettings {
	return store.SessionSettings{
		Identity:    concierge.Identity,
		Impressions: append([]string(nil), concierge.Impressions...),
		ToolGroups:  append([]string(nil), concierge.DefaultToolGroups...),
		Plugins:     append([]string(nil), concierge.DefaultPlugins...),
	}
}

// AppendMessages inserts msgs in order as a single chain, the first msg
// becoming a child of parentID, each subsequent one a child of the
// previous, then advances the session's active leaf to the last one. All
// inserts and the leaf update happen in a single transaction: either the
// whole turn is recorded or none of it is, so completed and incomplete turn
// snapshots remain internally consistent.
func (s *Service) AppendMessages(sessionID uint, parentID *uint, msgs []store.ChatMessage) ([]store.ChatMessage, error) {
	return s.appendMessagesWithDeliveries(sessionID, 0, parentID, nil, true, false, msgs, nil, nil)
}

// AppendMessagesAtLeafWithDeliveries is AppendMessagesAtLeaf with explicit
// assistant file deliveries and an optional transaction commit hook.
func (s *Service) AppendMessagesAtLeafWithDeliveries(sessionID, projectID uint, parentID, expectedLeaf *uint, msgs []store.ChatMessage, deliveries []toolkit.FileDelivery, commit func(*gorm.DB) error) ([]store.ChatMessage, error) {
	return s.appendMessagesWithDeliveries(sessionID, projectID, parentID, expectedLeaf, true, true, msgs, deliveries, commit)
}

// AppendMessagesDetachedWithDeliveries persists an inactive branch and its
// final-message attachments without changing the active leaf.
func (s *Service) AppendMessagesDetachedWithDeliveries(sessionID, projectID uint, parentID *uint, msgs []store.ChatMessage, deliveries []toolkit.FileDelivery, commit func(*gorm.DB) error) ([]store.ChatMessage, error) {
	return s.appendMessagesWithDeliveries(sessionID, projectID, parentID, nil, false, false, msgs, deliveries, commit)
}

// OutputCommit fences executor output against terminal run transitions and composes
// the notification acknowledgement in the same transaction. Append callers invoke
// it after locking the session, preserving session-before-run lock order used by
// lifecycle operations. The run lock remains held through the output write.
// A cancelling run may still commit cooperative partial output; a finalized run
// must never append output, attachments, or acknowledge notifications.
func OutputCommit(sessionID, runID uint, commit func(*gorm.DB) error) func(*gorm.DB) error {
	if runID == 0 {
		return commit
	}
	return func(tx *gorm.DB) error {
		if err := lockLiveRun(tx, sessionID, runID); err != nil {
			return err
		}
		if commit != nil {
			return commit(tx)
		}
		return nil
	}
}

// lockLiveRun locks runID for update and fences output once the run is terminal
// or no longer matches the given predicate.
func lockLiveRun(tx *gorm.DB, sessionID, runID uint, extra ...any) error {
	q := store.ForUpdate(tx).Where("id = ? AND session_id = ?", runID, sessionID)
	if len(extra) > 0 {
		q = q.Where(extra[0], extra[1:]...)
	}
	var run store.ChatRun
	err := q.First(&run).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrRunOutputFenced
	}
	if err != nil {
		return err
	}
	if run.Terminal() {
		return ErrRunOutputFenced
	}
	return nil
}

func (s *Service) appendMessagesWithDeliveries(sessionID, projectID uint, parentID, expectedLeaf *uint, advanceActiveLeaf, checkActiveLeaf bool, msgs []store.ChatMessage, deliveries []toolkit.FileDelivery, commit func(*gorm.DB) error) ([]store.ChatMessage, error) {
	if len(msgs) == 0 {
		return nil, nil
	}

	out := make([]store.ChatMessage, len(msgs))
	copy(out, msgs)

	err := s.db.Transaction(func(tx *gorm.DB) error {
		if _, err := store.LockSession(tx, sessionID); err != nil {
			return err
		}
		if commit != nil {
			if err := commit(tx); err != nil {
				return err
			}
		}
		if err := insertChain(tx, sessionID, parentID, out); err != nil {
			return err
		}
		if err := attachMessageUploads(tx, sessionID, projectID, out); err != nil {
			return err
		}
		if len(deliveries) > 0 {
			final := &out[len(out)-1]
			if final.Role != "assistant" {
				return fmt.Errorf("session: final message must be an assistant to attach files")
			}
			attachments := make([]store.MessageAttachment, 0, len(deliveries))
			for _, delivery := range deliveries {
				attachments = append(attachments, store.MessageAttachment{
					SessionID: sessionID, MessageID: final.ID, ProjectID: projectID,
					Path: delivery.Path, Name: delivery.Name, Size: delivery.Size, MIME: delivery.MIME, Kind: store.MessageAttachmentAssistantDelivery,
				})
			}
			if err := tx.Create(&attachments).Error; err != nil {
				return fmt.Errorf("session: attach files: %w", err)
			}
			final.Attachments = attachments
		}
		if advanceActiveLeaf {
			result := tx.Model(&store.Session{}).Where("id = ?", sessionID)
			if checkActiveLeaf {
				if expectedLeaf == nil {
					result = result.Where("active_leaf_message_id IS NULL")
				} else {
					result = result.Where("active_leaf_message_id = ?", *expectedLeaf)
				}
			}
			updated := result.Updates(map[string]any{
				"active_leaf_message_id": out[len(out)-1].ID,
				"last_message_time":      out[len(out)-1].Timestamp,
			})
			if updated.Error != nil {
				return updated.Error
			}
			if updated.RowsAffected != 1 {
				return ErrStaleActiveLeaf
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func attachMessageUploads(tx *gorm.DB, sessionID, projectID uint, messages []store.ChatMessage) error {
	for index := range messages {
		message := &messages[index]
		if len(message.Attachments) == 0 {
			continue
		}
		if message.Role != "user" {
			return fmt.Errorf("session: uploaded attachments require a user message")
		}
		attachments := make([]store.MessageAttachment, len(message.Attachments))
		copy(attachments, message.Attachments)
		for attachmentIndex := range attachments {
			attachment := &attachments[attachmentIndex]
			attachment.ID = 0
			attachment.SessionID = sessionID
			attachment.MessageID = message.ID
			attachment.ProjectID = projectID
			if attachment.Kind == "" {
				attachment.Kind = store.MessageAttachmentUserUpload
			}
		}
		if err := tx.Create(&attachments).Error; err != nil {
			return fmt.Errorf("session: attach uploaded files: %w", err)
		}
		message.Attachments = attachments
	}
	return nil
}

// insertChain persists msgs as a chain whose first element is a child of
// parentID (nil for the first message of a session), assigning each row's
// id in place. It does not advance the session's active leaf, so callers
// that need atomicity must wrap it in their own transaction.
func insertChain(tx *gorm.DB, sessionID uint, parentID *uint, msgs []store.ChatMessage) error {
	if parentID != nil {
		var count int64
		if err := tx.Model(&store.ChatMessage{}).Where("id = ? AND session_id = ?", *parentID, sessionID).Count(&count).Error; err != nil {
			return fmt.Errorf("session: validate parent: %w", err)
		}
		if count == 0 {
			return ErrInvalidParent
		}
	}
	parent := parentID
	for i := range msgs {
		msgs[i].SessionID = sessionID
		msgs[i].ParentMessageID = parent
		// Postgres rejects text that is not valid UTF-8, and tool output
		// (e.g. a command printing Latin-1, or a byte-truncated buffer)
		// can contain it; one bad row would otherwise fail the whole turn.
		msgs[i].Content = strings.ToValidUTF8(msgs[i].Content, "\uFFFD")
		msgs[i].ReasoningContent = strings.ToValidUTF8(msgs[i].ReasoningContent, "\uFFFD")
		if msgs[i].Status == "" {
			msgs[i].Status = store.MessageStatusComplete
		}
		if msgs[i].Timestamp.IsZero() {
			msgs[i].Timestamp = time.Now()
		}
		attachments := msgs[i].Attachments
		msgs[i].Attachments = nil
		if err := tx.Create(&msgs[i]).Error; err != nil {
			return fmt.Errorf("session: append message %d/%d: %w", i+1, len(msgs), err)
		}
		msgs[i].Attachments = attachments
		parent = &msgs[i].ID
	}
	return nil
}

// EditAssistantAtLeaf creates an edited sibling of messageID and makes it
// the active leaf. Reasoning and attachments are inherited from the source;
// only the user-visible content is editable.
func (s *Service) EditAssistantAtLeaf(sessionID, messageID, expectedLeaf uint, content string) (*store.ChatMessage, error) {
	return s.cloneAssistantAtLeaf(sessionID, messageID, expectedLeaf, content, store.MessageStatusComplete)
}

// ContinueAssistantAtLeaf creates an expanded sibling of messageID and makes
// it the active leaf. The caller supplies the complete expanded content, not
// only the generated suffix.
func (s *Service) ContinueAssistantAtLeaf(sessionID, messageID, expectedLeaf uint, content, status string) (*store.ChatMessage, error) {
	return s.cloneAssistantAtLeaf(sessionID, messageID, expectedLeaf, content, status)
}

func (s *Service) cloneAssistantAtLeaf(sessionID, messageID, expectedLeaf uint, content, status string) (*store.ChatMessage, error) {
	if strings.TrimSpace(content) == "" {
		return nil, ErrEmptyContent
	}

	cloned := store.ChatMessage{
		SessionID: sessionID,
		Timestamp: time.Now(),
		Role:      "assistant",
		Content:   content,
		Status:    status,
	}

	err := s.db.Transaction(func(tx *gorm.DB) error {
		var sess store.Session
		if err := tx.First(&sess, sessionID).Error; err != nil {
			return fmt.Errorf("session: load for assistant edit: %w", err)
		}
		previousLeaf := sess.ActiveLeafMessageID

		var target store.ChatMessage
		if err := tx.Where("id = ? AND session_id = ?", messageID, sessionID).First(&target).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrMessageNotFound
			}
			return fmt.Errorf("session: load assistant message for edit: %w", err)
		}
		if target.Role != "assistant" {
			return ErrNotAssistant
		}
		if hasToolCalls(target.ToolCalls) {
			return ErrToolCallMessage
		}
		cloned.ReasoningContent = target.ReasoningContent

		all, err := loadMessages(tx, sessionID)
		if err != nil {
			return err
		}
		path, err := walkActivePath(all, &expectedLeaf)
		if err != nil {
			return ErrMessageNotOnPath
		}
		onPath := false
		for _, message := range path {
			if message.ID == messageID {
				onPath = true
				break
			}
		}
		if !onPath {
			return ErrMessageNotOnPath
		}

		cloned.ParentMessageID = target.ParentMessageID
		if err := tx.Create(&cloned).Error; err != nil {
			return fmt.Errorf("session: create assistant sibling: %w", err)
		}
		var attachments []store.MessageAttachment
		if err := tx.Where("message_id = ?", target.ID).Find(&attachments).Error; err != nil {
			return fmt.Errorf("session: load assistant attachments for edit: %w", err)
		}
		for index := range attachments {
			attachments[index].ID = 0
			attachments[index].MessageID = cloned.ID
			attachments[index].CreatedAt = time.Now()
		}
		if len(attachments) > 0 {
			if err := tx.Create(&attachments).Error; err != nil {
				return fmt.Errorf("session: copy assistant attachments for edit: %w", err)
			}
			cloned.Attachments = attachments
		}
		updated := tx.Model(&store.Session{}).Where("id = ?", sessionID)
		if previousLeaf == nil {
			updated = updated.Where("active_leaf_message_id IS NULL")
		} else {
			updated = updated.Where("active_leaf_message_id = ?", *previousLeaf)
		}
		updated = updated.Updates(map[string]any{
			"active_leaf_message_id": cloned.ID,
			"last_message_time":      cloned.Timestamp,
		})
		if updated.Error != nil {
			return fmt.Errorf("session: activate edited assistant message: %w", updated.Error)
		}
		if updated.RowsAffected != 1 {
			return ErrStaleActiveLeaf
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &cloned, nil
}

func hasToolCalls(raw datatypes.JSON) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var calls []json.RawMessage
	if err := json.Unmarshal(raw, &calls); err != nil {
		return true
	}
	return len(calls) > 0
}

// Replace creates next as the successor of sessionID and optionally archives
// sessionID in one transaction.
func (s *Service) Replace(sessionID uint, next store.Session, archive bool) (*store.Session, error) {
	next.LastMessageTime = time.Now()
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		var previous store.Session
		if err := tx.First(&previous, sessionID).Error; err != nil {
			return err
		}
		if archive {
			if err := tx.Model(&previous).Update("flag_archived", true).Error; err != nil {
				return err
			}
		}
		return tx.Create(&next).Error
	}); err != nil {
		return nil, fmt.Errorf("session: replace %d: %w", sessionID, err)
	}
	return &next, nil
}

// ForkLatest is ForkAt for the last completed assistant reply on the active
// branch. It returns ErrNothingToFork when there is none.
func (s *Service) ForkLatest(sessionID uint) (*store.Session, error) {
	sess, err := s.Get(sessionID)
	if err != nil {
		return nil, err
	}
	path, err := s.ActivePath(*sess)
	if err != nil {
		return nil, err
	}
	for _, message := range slices.Backward(path) {
		// A reply that calls tools is not the end of its turn.
		if message.Role == "assistant" && message.Status != store.MessageStatusIncomplete && !hasToolCalls(message.ToolCalls) {
			return s.ForkAt(sessionID, message.ID)
		}
	}
	return nil, ErrNothingToFork
}

// ForkAt creates an independent session from the path ending at assistant
// messageID. The message must belong to sessionID and can be on any retained
// branch, not only the session's currently active one.
func (s *Service) ForkAt(sessionID, messageID uint) (*store.Session, error) {
	return s.fork(sessionID, &messageID, nil)
}

// ForkSummarized is ForkAt for a path that the model sees only as checkpoint, a
// compression's messages. The path may end on a message of any role.
func (s *Service) ForkSummarized(sessionID, messageID uint, checkpoint datatypes.JSON) (*store.Session, error) {
	return s.fork(sessionID, &messageID, checkpoint)
}

func (s *Service) fork(sessionID uint, leafID *uint, checkpoint datatypes.JSON) (*store.Session, error) {
	var fork store.Session
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var source store.Session
		if err := tx.First(&source, sessionID).Error; err != nil {
			return err
		}

		path, err := forkPath(tx, source, leafID, checkpoint == nil)
		if err != nil {
			return fmt.Errorf("session: load fork path: %w", err)
		}

		fork = store.Session{
			ProjectID:       source.ProjectID,
			SourceConcierge: source.SourceConcierge,
			Settings:        datatypes.NewJSONType(copySettings(source.Settings.Data())),
			ReasoningEffort: source.ReasoningEffort,
			EnableWebSearch: copyBool(source.EnableWebSearch),
			Title:           forkTitle(source.Title),
			LastMessageTime: time.Now(),
		}
		if err := tx.Create(&fork).Error; err != nil {
			return fmt.Errorf("session: create fork: %w", err)
		}

		var parentID *uint
		copies := make(map[uint]uint, len(path))
		for _, sourceMessage := range path {
			message := store.ChatMessage{
				SessionID:        fork.ID,
				ParentMessageID:  parentID,
				Timestamp:        sourceMessage.Timestamp,
				Role:             sourceMessage.Role,
				Content:          sourceMessage.Content,
				Status:           sourceMessage.Status,
				ReasoningContent: sourceMessage.ReasoningContent,
				ToolCalls:        append(datatypes.JSON(nil), sourceMessage.ToolCalls...),
				ToolImages:       append(datatypes.JSON(nil), sourceMessage.ToolImages...),
				Steering:         append([]string(nil), sourceMessage.Steering...),
				ToolCallID:       sourceMessage.ToolCallID,
			}
			if err := tx.Create(&message).Error; err != nil {
				return fmt.Errorf("session: copy fork message %d: %w", sourceMessage.ID, err)
			}

			if len(sourceMessage.Attachments) > 0 {
				attachments := make([]store.MessageAttachment, 0, len(sourceMessage.Attachments))
				for _, sourceAttachment := range sourceMessage.Attachments {
					attachments = append(attachments, store.MessageAttachment{
						SessionID: fork.ID,
						MessageID: message.ID,
						ProjectID: fork.ProjectID,
						Path:      sourceAttachment.Path,
						Name:      sourceAttachment.Name,
						Size:      sourceAttachment.Size,
						MIME:      sourceAttachment.MIME,
						Kind:      sourceAttachment.Kind,
					})
				}
				if err := tx.Create(&attachments).Error; err != nil {
					return fmt.Errorf("session: copy fork attachments for message %d: %w", sourceMessage.ID, err)
				}
			}

			parentID = &message.ID
			copies[sourceMessage.ID] = message.ID
		}
		if parentID != nil {
			if err := tx.Model(&fork).Update("active_leaf_message_id", *parentID).Error; err != nil {
				return fmt.Errorf("session: set fork active leaf: %w", err)
			}
			fork.ActiveLeafMessageID = parentID
		}
		var compression *store.Compression
		if checkpoint != nil && parentID != nil {
			compression = &store.Compression{SessionID: fork.ID, LastMessageID: *parentID, Messages: checkpoint}
		} else if checkpoint == nil {
			if compression, err = forkCompression(tx, source, path, fork.ID, copies); err != nil {
				return err
			}
		}
		if compression != nil {
			row, err := New(tx).StoreCompressionRow(compression)
			if err != nil {
				return err
			}
			fork.CompressionID, fork.CompressionLastMessageID = &row.ID, &row.LastMessageID
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("session: fork %d: %w", sessionID, err)
	}
	return &fork, nil
}

// forkCompression returns the unsaved copy, for session forkID, of the summaries
// that apply to path, or nil when there are none. copies maps the id of each
// message on path to that of its copy.
func forkCompression(tx *gorm.DB, source store.Session, path []store.ChatMessage, forkID uint, copies map[uint]uint) (*store.Compression, error) {
	if len(path) == 0 {
		return nil, nil
	}
	row, err := New(tx).ResolveCompressionReadOnly(source, path)
	if err != nil || row == nil {
		return nil, err
	}
	segments, err := row.Segments()
	if err != nil {
		return nil, fmt.Errorf("session: %w", err)
	}
	for i := range segments {
		segment := &segments[i]
		last, ok := copies[segment.LastMessageID]
		first := uint(0)
		if ok && segment.FirstMessageID != 0 {
			first, ok = copies[segment.FirstMessageID]
		}
		if !ok {
			// The fork is complete without the summary, only longer.
			return nil, nil
		}
		segment.FirstMessageID, segment.LastMessageID = first, last
	}
	return store.CompressionFromSegments(forkID, segments)
}

func forkPath(db *gorm.DB, sess store.Session, leafID *uint, assistantOnly bool) ([]store.ChatMessage, error) {
	if leafID == nil {
		return nil, nil
	}
	var leaf store.ChatMessage
	if err := db.Where("id = ? AND session_id = ?", *leafID, sess.ID).First(&leaf).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrMessageNotFound
		}
		return nil, err
	}
	if assistantOnly && leaf.Role != "assistant" {
		return nil, ErrNotAssistant
	}
	all, err := loadMessages(db, sess.ID)
	if err != nil {
		return nil, err
	}
	return walkActivePath(all, leafID)
}

// copySettings keeps empty lists empty: clients read null as a missing list and
// fail on it.
func copySettings(settings store.SessionSettings) store.SessionSettings {
	return store.SessionSettings{
		Identity:    settings.Identity,
		Impressions: slices.Clone(settings.Impressions),
		ToolGroups:  slices.Clone(settings.ToolGroups),
		Plugins:     slices.Clone(settings.Plugins),
		Project:     settings.Project,
	}
}

func copyBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func forkTitle(sourceTitle string) string {
	if sourceTitle == "" {
		return ""
	}
	const suffix = " (fork)"
	const maxRunes = 64
	runes := []rune(sourceTitle)
	if len(runes) > maxRunes-len([]rune(suffix)) {
		runes = runes[:maxRunes-len([]rune(suffix))]
	}
	return string(runes) + suffix
}

// Messages returns every ChatMessage of sessionID in ascending id order.
func (s *Service) Messages(sessionID uint) ([]store.ChatMessage, error) {
	return loadMessages(s.db, sessionID)
}

// ActivePath loads every ChatMessage belonging to sessionID and walks
// ParentMessageID from session.ActiveLeafMessageID back to the root,
// returning messages in root-to-leaf order. It returns an empty slice for a
// session with no messages yet.
func (s *Service) ActivePath(sess store.Session) ([]store.ChatMessage, error) {
	if sess.ActiveLeafMessageID == nil {
		return nil, nil
	}

	all, err := loadMessages(s.db, sess.ID)
	if err != nil {
		return nil, err
	}
	return walkActivePath(all, sess.ActiveLeafMessageID)
}

// PathAtLeaf returns the root-to-leaf path for leafID after confirming that
// the message belongs to sess. It does not change the session's active leaf.
func (s *Service) PathAtLeaf(sess store.Session, leafID *uint) ([]store.ChatMessage, error) {
	if leafID == nil {
		return nil, nil
	}
	all, err := loadMessages(s.db, sess.ID)
	if err != nil {
		return nil, err
	}
	path, err := walkActivePath(all, leafID)
	if err != nil {
		return nil, ErrInvalidParent
	}
	return path, nil
}

// loadMessages loads every ChatMessage of sessionID in ascending id order.
// Used by ActivePath, the edit path, and HTTP history: message trees are
// walked in memory rather than queried hop-by-hop.
func loadMessages(db *gorm.DB, sessionID uint) ([]store.ChatMessage, error) {
	var all []store.ChatMessage
	if err := db.Preload("Attachments").Where("session_id = ?", sessionID).Order("id").Find(&all).Error; err != nil {
		return nil, fmt.Errorf("session: load messages for session %d: %w", sessionID, err)
	}
	return all, nil
}

// walkActivePath is the pure part of ActivePath: given every message of a
// session and its active leaf id, it walks ParentMessageID back to the root
// in memory and returns messages in root-to-leaf order.
func walkActivePath(all []store.ChatMessage, leafID *uint) ([]store.ChatMessage, error) {
	if leafID == nil {
		return nil, nil
	}

	byID := make(map[uint]store.ChatMessage, len(all))
	for _, m := range all {
		byID[m.ID] = m
	}

	var reversed []store.ChatMessage
	visited := make(map[uint]bool, len(all))
	currentID := leafID
	for currentID != nil {
		if visited[*currentID] {
			return nil, fmt.Errorf("session: cycle detected at message %d", *currentID)
		}
		visited[*currentID] = true
		m, ok := byID[*currentID]
		if !ok {
			return nil, fmt.Errorf("session: active_leaf_message_id %d not found among provided messages", *currentID)
		}
		reversed = append(reversed, m)
		currentID = m.ParentMessageID
	}

	path := make([]store.ChatMessage, len(reversed))
	for i, m := range reversed {
		path[len(reversed)-1-i] = m
	}
	return path, nil
}
