// Package store_test exercises the store+session packages against a real
// Postgres instance. It is skipped unless HEPHAESTUS_TEST_POSTGRES_DSN is
// set, e.g.:
//
//	HEPHAESTUS_TEST_POSTGRES_DSN="host=127.0.0.1 user=hephaestus password=... dbname=hephaestus port=5432 sslmode=disable" go test ./internal/store/...
package store_test

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/store"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("HEPHAESTUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("HEPHAESTUS_TEST_POSTGRES_DSN not set; skipping Postgres integration test")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	return db
}

// newTestSession creates a Session tagged with a unique SourceConcierge so
// it (and everything chained under it) can be identified and cleaned up.
func newTestSession(t *testing.T, db *gorm.DB, marker string) *store.Session {
	t.Helper()
	var project store.Project
	if err := db.Where("name = ?", store.DefaultProjectName).First(&project).Error; err != nil {
		t.Fatalf("load default project: %v", err)
	}
	sess := &store.Session{
		ProjectID:       project.ID,
		SourceConcierge: marker,
		Settings: datatypes.NewJSONType(store.SessionSettings{
			Identity: "test-identity",
		}),
	}
	if err := db.Create(sess).Error; err != nil {
		t.Fatalf("create session: %v", err)
	}
	t.Cleanup(func() {
		db.Where("session_id = ?", sess.ID).Delete(&store.ChatMessage{})
		db.Where("session_id = ?", sess.ID).Delete(&store.Compression{})
		db.Where("session_id = ?", sess.ID).Delete(&store.PluginState{})
		db.Where("session_id = ?", sess.ID).Delete(&store.ToolAudit{})
		db.Delete(&store.Session{}, sess.ID)
	})
	return sess
}

func TestIntegration_AppendMessagesAndActivePath(t *testing.T) {
	db := openTestDB(t)
	svc := session.New(db)
	sess := newTestSession(t, db, "hephaestus-it-active-path")

	saved, err := svc.AppendMessages(sess.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "hi there"},
	})
	if err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
	if len(saved) != 2 {
		t.Fatalf("expected 2 saved messages, got %d", len(saved))
	}

	var reloaded store.Session
	if err := db.First(&reloaded, sess.ID).Error; err != nil {
		t.Fatalf("reload session: %v", err)
	}
	if reloaded.ActiveLeafMessageID == nil || *reloaded.ActiveLeafMessageID != saved[1].ID {
		t.Fatalf("expected active_leaf_message_id %d, got %v", saved[1].ID, reloaded.ActiveLeafMessageID)
	}

	path, err := svc.ActivePath(reloaded)
	if err != nil {
		t.Fatalf("ActivePath: %v", err)
	}
	if len(path) != 2 || path[0].Content != "hello" || path[1].Content != "hi there" {
		t.Fatalf("unexpected active path: %+v", path)
	}

	// A second AppendMessages call parented at the first message creates
	// a sibling branch; the original path must remain reachable.
	branch, err := svc.AppendMessages(sess.ID, &saved[0].ID, []store.ChatMessage{
		{Role: "assistant", Content: "a different reply"},
	})
	if err != nil {
		t.Fatalf("AppendMessages (branch): %v", err)
	}

	db.First(&reloaded, sess.ID)
	if *reloaded.ActiveLeafMessageID != branch[0].ID {
		t.Fatalf("expected active leaf to move to branch message %d", branch[0].ID)
	}
	branchPath, err := svc.ActivePath(reloaded)
	if err != nil {
		t.Fatalf("ActivePath (branch): %v", err)
	}
	if len(branchPath) != 2 || branchPath[1].Content != "a different reply" {
		t.Fatalf("unexpected branch path: %+v", branchPath)
	}
}

func TestIntegration_LastMessageTimeTracksActiveLeaf(t *testing.T) {
	db := openTestDB(t)
	svc := session.New(db)
	sess := newTestSession(t, db, "hephaestus-it-last-message-time")

	firstTime := time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC)
	lastTime := firstTime.Add(time.Minute)
	saved, err := svc.AppendMessages(sess.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "hello", Timestamp: firstTime},
		{Role: "assistant", Content: "hi", Timestamp: lastTime},
	})
	if err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	var reloaded store.Session
	if err := db.First(&reloaded, sess.ID).Error; err != nil {
		t.Fatalf("reload session: %v", err)
	}
	if !reloaded.LastMessageTime.Equal(lastTime) {
		t.Fatalf("LastMessageTime = %s, want final active message time %s", reloaded.LastMessageTime, lastTime)
	}

	detachedTime := lastTime.Add(time.Hour)
	if _, err := svc.AppendMessagesDetachedWithDeliveries(sess.ID, sess.ProjectID, &saved[0].ID, []store.ChatMessage{{Role: "assistant", Content: "detached", Timestamp: detachedTime}}, nil, nil); err != nil {
		t.Fatalf("AppendMessagesDetached: %v", err)
	}
	if err := db.First(&reloaded, sess.ID).Error; err != nil {
		t.Fatalf("reload after detached append: %v", err)
	}
	if !reloaded.LastMessageTime.Equal(lastTime) {
		t.Fatalf("detached append changed LastMessageTime to %s, want %s", reloaded.LastMessageTime, lastTime)
	}

	if _, err := svc.AppendMessagesAtLeafWithDeliveries(sess.ID, sess.ProjectID, &saved[1].ID, &saved[0].ID, []store.ChatMessage{{Role: "user", Content: "stale", Timestamp: detachedTime}}, nil, nil); !errors.Is(err, session.ErrStaleActiveLeaf) {
		t.Fatalf("expected ErrStaleActiveLeaf, got %v", err)
	}
	if err := db.First(&reloaded, sess.ID).Error; err != nil {
		t.Fatalf("reload after stale append: %v", err)
	}
	if !reloaded.LastMessageTime.Equal(lastTime) {
		t.Fatalf("stale append changed LastMessageTime to %s, want %s", reloaded.LastMessageTime, lastTime)
	}

	title := "renamed"
	if _, err := svc.Update(sess.ID, session.Patch{Title: &title}); err != nil {
		t.Fatalf("Update title: %v", err)
	}
	if err := db.First(&reloaded, sess.ID).Error; err != nil {
		t.Fatalf("reload after title update: %v", err)
	}
	if !reloaded.LastMessageTime.Equal(lastTime) {
		t.Fatalf("metadata update changed LastMessageTime to %s, want %s", reloaded.LastMessageTime, lastTime)
	}
}

func TestIntegration_DeleteSessionRemovesChannelBindings(t *testing.T) {
	db := openTestDB(t)
	svc := session.New(db)
	sess := newTestSession(t, db, "hephaestus-it-delete-binding")
	binding := store.ChannelBinding{Channel: "test-channel", ChatID: "delete-binding", SessionID: sess.ID}
	if err := db.Create(&binding).Error; err != nil {
		t.Fatalf("create channel binding: %v", err)
	}

	if err := svc.Delete(sess.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	var count int64
	if err := db.Model(&store.ChannelBinding{}).Where("id = ?", binding.ID).Count(&count).Error; err != nil {
		t.Fatalf("count channel bindings: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected deleted session binding to be removed, found %d", count)
	}
}

func TestIntegration_EditAssistantAtLeaf(t *testing.T) {
	db := openTestDB(t)
	svc := session.New(db)
	sess := newTestSession(t, db, "hephaestus-it-edit-assistant")

	saved, err := svc.AppendMessages(sess.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "question"},
		{Role: "assistant", Content: "original", ReasoningContent: "old reasoning"},
		{Role: "user", Content: "follow-up"},
		{Role: "assistant", Content: "later reply"},
	})
	if err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	edited, err := svc.EditAssistantAtLeaf(sess.ID, saved[1].ID, saved[3].ID, "edited")
	if err != nil {
		t.Fatalf("EditAssistantAtLeaf: %v", err)
	}
	if edited.ID == saved[1].ID || edited.ParentMessageID == nil || *edited.ParentMessageID != saved[0].ID {
		t.Fatalf("expected a sibling of message %d, got %+v", saved[1].ID, edited)
	}
	if edited.Content != "edited" || edited.ReasoningContent != "old reasoning" {
		t.Fatalf("unexpected edited fields: %+v", edited)
	}

	var original store.ChatMessage
	if err := db.First(&original, saved[1].ID).Error; err != nil {
		t.Fatalf("reload original: %v", err)
	}
	if original.Content != "original" || original.ReasoningContent != "old reasoning" {
		t.Fatalf("original message changed: %+v", original)
	}

	var reloaded store.Session
	if err := db.First(&reloaded, sess.ID).Error; err != nil {
		t.Fatalf("reload session: %v", err)
	}
	if reloaded.ActiveLeafMessageID == nil || *reloaded.ActiveLeafMessageID != edited.ID {
		t.Fatalf("expected edited message %d to be active leaf, got %v", edited.ID, reloaded.ActiveLeafMessageID)
	}
	path, err := svc.ActivePath(reloaded)
	if err != nil {
		t.Fatalf("ActivePath: %v", err)
	}
	if len(path) != 2 || path[0].ID != saved[0].ID || path[1].ID != edited.ID {
		t.Fatalf("expected edited path to end at new sibling, got %+v", path)
	}

	var descendants int64
	if err := db.Model(&store.ChatMessage{}).Where("id IN ?", []uint{saved[2].ID, saved[3].ID}).Count(&descendants).Error; err != nil {
		t.Fatalf("count original descendants: %v", err)
	}
	if descendants != 2 {
		t.Fatalf("expected original descendants to remain, got %d", descendants)
	}
}

func TestIntegration_EditAssistantAtLeafValidation(t *testing.T) {
	db := openTestDB(t)
	svc := session.New(db)
	sess := newTestSession(t, db, "hephaestus-it-edit-assistant-validation")

	saved, err := svc.AppendMessages(sess.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "question"},
		{Role: "assistant", Content: "answer"},
		{Role: "assistant", Content: "tool caller", ToolCalls: datatypes.JSON(`[{"id":"call-1"}]`)},
	})
	if err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	if _, err := svc.EditAssistantAtLeaf(sess.ID, saved[0].ID, saved[2].ID, "edited"); !errors.Is(err, session.ErrNotAssistant) {
		t.Fatalf("expected ErrNotAssistant, got %v", err)
	}
	if _, err := svc.EditAssistantAtLeaf(sess.ID, saved[2].ID, saved[2].ID, "edited"); !errors.Is(err, session.ErrToolCallMessage) {
		t.Fatalf("expected ErrToolCallMessage, got %v", err)
	}
	if _, err := svc.EditAssistantAtLeaf(sess.ID, saved[1].ID, saved[2].ID, "  "); !errors.Is(err, session.ErrEmptyContent) {
		t.Fatalf("expected ErrEmptyContent, got %v", err)
	}
	branch, err := svc.AppendMessages(sess.ID, nil, []store.ChatMessage{{Role: "assistant", Content: "other root"}})
	if err != nil {
		t.Fatalf("AppendMessages branch: %v", err)
	}
	if _, err := svc.EditAssistantAtLeaf(sess.ID, saved[1].ID, branch[0].ID, "edited"); !errors.Is(err, session.ErrMessageNotOnPath) {
		t.Fatalf("expected ErrMessageNotOnPath, got %v", err)
	}

	edited, err := svc.EditAssistantAtLeaf(sess.ID, saved[1].ID, saved[2].ID, "edited inactive branch")
	if err != nil {
		t.Fatalf("edit locally selected inactive branch: %v", err)
	}
	if edited.ParentMessageID == nil || *edited.ParentMessageID != saved[0].ID {
		t.Fatalf("expected edited sibling on selected branch, got %+v", edited)
	}
}

func TestIntegration_ContinueAssistantAtLeafCreatesExpandedSibling(t *testing.T) {
	db := openTestDB(t)
	svc := session.New(db)
	sess := newTestSession(t, db, "hephaestus-it-continue-assistant")

	saved, err := svc.AppendMessages(sess.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "question"},
		{Role: "assistant", Content: "prefix", ReasoningContent: "original reasoning"},
	})
	if err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
	attachment := store.MessageAttachment{SessionID: sess.ID, MessageID: saved[1].ID, ProjectID: sess.ProjectID, Path: "result.txt"}
	if err := db.Create(&attachment).Error; err != nil {
		t.Fatalf("create attachment: %v", err)
	}

	continued, err := svc.ContinueAssistantAtLeaf(sess.ID, saved[1].ID, saved[1].ID, "prefix suffix", store.MessageStatusComplete)
	if err != nil {
		t.Fatalf("ContinueAssistantAtLeaf: %v", err)
	}
	if continued.ParentMessageID == nil || *continued.ParentMessageID != saved[0].ID {
		t.Fatalf("expected continuation sibling under user %d, got %+v", saved[0].ID, continued)
	}
	if continued.Content != "prefix suffix" || continued.ReasoningContent != "original reasoning" || len(continued.Attachments) != 1 {
		t.Fatalf("unexpected continued message: %+v", continued)
	}

	again, err := svc.ContinueAssistantAtLeaf(sess.ID, continued.ID, continued.ID, "prefix suffix again", store.MessageStatusIncomplete)
	if err != nil {
		t.Fatalf("continue expanded sibling: %v", err)
	}
	if again.ParentMessageID == nil || *again.ParentMessageID != saved[0].ID || again.Status != store.MessageStatusIncomplete {
		t.Fatalf("expected repeated continuation sibling marked incomplete, got %+v", again)
	}
}

func TestIntegration_EditAssistantInvalidatesCoveredCompression(t *testing.T) {
	db := openTestDB(t)
	svc := session.New(db)
	sess := newTestSession(t, db, "hephaestus-it-edit-assistant-compression")

	saved, err := svc.AppendMessages(sess.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "question"},
		{Role: "assistant", Content: "original"},
	})
	if err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
	compressionRow, err := svc.StoreCompression(
		sess.ID,
		saved[0].ID,
		saved[1].ID,
		datatypes.JSON(`[{"role":"user","content":"question"},{"role":"assistant","content":"original"}]`),
	)
	if err != nil {
		t.Fatalf("StoreCompression: %v", err)
	}

	edited, err := svc.EditAssistantAtLeaf(sess.ID, saved[1].ID, saved[1].ID, "edited")
	if err != nil {
		t.Fatalf("EditAssistantAtLeaf: %v", err)
	}
	var reloaded store.Session
	if err := db.First(&reloaded, sess.ID).Error; err != nil {
		t.Fatalf("reload session: %v", err)
	}
	path, err := svc.ActivePath(reloaded)
	if err != nil {
		t.Fatalf("ActivePath: %v", err)
	}
	resolved, err := svc.ResolveCompression(&reloaded, path)
	if err != nil {
		t.Fatalf("ResolveCompression: %v", err)
	}
	if resolved != nil || reloaded.CompressionID != nil || reloaded.CompressionLastMessageID != nil {
		t.Fatalf("expected covered compression to be invalidated, got row=%+v session=%+v", resolved, reloaded)
	}
	if path[len(path)-1].ID != edited.ID {
		t.Fatalf("expected edited message %d at active leaf, got %+v", edited.ID, path)
	}
	var count int64
	if err := db.Model(&store.Compression{}).Where("id = ?", compressionRow.ID).Count(&count).Error; err != nil {
		t.Fatalf("count stored compression: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected historical compression row to remain, got count %d", count)
	}
}

func TestIntegration_ResolveCompression(t *testing.T) {
	db := openTestDB(t)
	svc := session.New(db)
	sess := newTestSession(t, db, "hephaestus-it-compression")

	saved, err := svc.AppendMessages(sess.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "second"},
		{Role: "user", Content: "third"},
	})
	if err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	var reloaded store.Session
	db.First(&reloaded, sess.ID)

	// Case 3: no compression yet.
	path, _ := svc.ActivePath(reloaded)
	comp, err := svc.ResolveCompression(&reloaded, path)
	if err != nil || comp != nil {
		t.Fatalf("expected no compression, got %+v, err=%v", comp, err)
	}

	// Manually attach a compression covering up to the second message.
	compressionRow := &store.Compression{
		SessionID:      sess.ID,
		FirstMessageID: saved[0].ID,
		LastMessageID:  saved[1].ID,
		Messages:       []byte(`[{"role":"user","content":"first"},{"role":"assistant","content":"second"}]`),
		CreatedAt:      time.Now(),
	}
	if err := db.Create(compressionRow).Error; err != nil {
		t.Fatalf("create compression: %v", err)
	}
	reloaded.CompressionID = &compressionRow.ID
	reloaded.CompressionLastMessageID = &saved[1].ID
	db.Save(&reloaded)

	// Case 1: cache hit (compression's last message is still on the active path).
	comp, err = svc.ResolveCompression(&reloaded, path)
	if err != nil {
		t.Fatalf("ResolveCompression (hit): %v", err)
	}
	if comp == nil || comp.ID != compressionRow.ID {
		t.Fatalf("expected cache hit on compression %d, got %+v", compressionRow.ID, comp)
	}

	// Case 2: switch to a branch that no longer includes the compressed
	// message; with no other compression covering it, pointers must clear.
	branch, err := svc.AppendMessages(sess.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "a whole new branch from the root"},
	})
	if err != nil {
		t.Fatalf("AppendMessages (new root branch): %v", err)
	}
	db.First(&reloaded, sess.ID)
	branchPath, _ := svc.ActivePath(reloaded)

	comp, err = svc.ResolveCompression(&reloaded, branchPath)
	if err != nil {
		t.Fatalf("ResolveCompression (miss): %v", err)
	}
	if comp != nil {
		t.Fatalf("expected compression cache to clear on branch switch, got %+v", comp)
	}
	if reloaded.CompressionID != nil {
		t.Fatalf("expected CompressionID cleared, got %v", reloaded.CompressionID)
	}
	_ = branch
}

func TestIntegration_StoreCompression(t *testing.T) {
	db := openTestDB(t)
	svc := session.New(db)
	sess := newTestSession(t, db, "hephaestus-it-store-compression")

	saved, err := svc.AppendMessages(sess.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "second"},
	})
	if err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	row, err := svc.StoreCompression(sess.ID, saved[0].ID, saved[1].ID,
		[]byte(`[{"role":"user","content":"first"},{"role":"assistant","content":"second"}]`))
	if err != nil {
		t.Fatalf("StoreCompression: %v", err)
	}

	var reloaded store.Session
	if err := db.First(&reloaded, sess.ID).Error; err != nil {
		t.Fatalf("reload session: %v", err)
	}
	if reloaded.CompressionID == nil || *reloaded.CompressionID != row.ID {
		t.Fatalf("expected CompressionID %d, got %v", row.ID, reloaded.CompressionID)
	}
	if reloaded.CompressionLastMessageID == nil || *reloaded.CompressionLastMessageID != saved[1].ID {
		t.Fatalf("expected CompressionLastMessageID %d, got %v", saved[1].ID, reloaded.CompressionLastMessageID)
	}

	path, err := svc.ActivePath(reloaded)
	if err != nil {
		t.Fatalf("ActivePath: %v", err)
	}
	resolved, err := svc.ResolveCompression(&reloaded, path)
	if err != nil {
		t.Fatalf("ResolveCompression: %v", err)
	}
	if resolved == nil || resolved.ID != row.ID {
		t.Fatalf("expected stored compression %d, got %+v", row.ID, resolved)
	}
}

func TestIntegration_PluginState(t *testing.T) {
	db := openTestDB(t)
	sess := newTestSession(t, db, "hephaestus-it-plugin-state")

	type state struct {
		Count int `json:"count"`
	}

	found, err := store.LoadPluginState(db, sess.ID, "test_plugin", &state{})
	if err != nil {
		t.Fatalf("LoadPluginState (empty): %v", err)
	}
	if found {
		t.Fatal("expected no state before first save")
	}

	if err := store.SavePluginState(db, sess.ID, "test_plugin", state{Count: 1}); err != nil {
		t.Fatalf("SavePluginState: %v", err)
	}
	var loaded state
	found, err = store.LoadPluginState(db, sess.ID, "test_plugin", &loaded)
	if err != nil || !found || loaded.Count != 1 {
		t.Fatalf("expected count=1, got %+v found=%v err=%v", loaded, found, err)
	}

	// Upsert path.
	if err := store.SavePluginState(db, sess.ID, "test_plugin", state{Count: 2}); err != nil {
		t.Fatalf("SavePluginState (update): %v", err)
	}
	found, err = store.LoadPluginState(db, sess.ID, "test_plugin", &loaded)
	if err != nil || !found || loaded.Count != 2 {
		t.Fatalf("expected count=2 after update, got %+v found=%v err=%v", loaded, found, err)
	}
}

// TestOpenSurvivesConcurrentAddColumn reproduces a blue/green deploy: a pooled
// connection has already run SELECT * on a table when another instance adds a
// column. With pgx's default statement cache the next query fails with
// SQLSTATE 0A000 ("cached plan must not change result type").
func TestOpenSurvivesConcurrentAddColumn(t *testing.T) {
	db := openTestDB(t)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1) // force reuse of the same connection

	const table = "plan_cache_probe"
	db.Exec("DROP TABLE IF EXISTS " + table)
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS " + table) })
	if err := db.Exec("CREATE TABLE " + table + " (id int)").Error; err != nil {
		t.Fatalf("create table: %v", err)
	}
	if err := db.Exec("INSERT INTO " + table + " VALUES (1)").Error; err != nil {
		t.Fatalf("insert: %v", err)
	}
	query := func() error {
		var rows []map[string]any
		return db.Raw("SELECT * FROM "+table+" WHERE id = ?", 1).Scan(&rows).Error
	}
	if err := query(); err != nil {
		t.Fatalf("first select: %v", err)
	}

	other, err := store.Open(os.Getenv("HEPHAESTUS_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatalf("open second instance: %v", err)
	}
	if err := other.Exec("ALTER TABLE " + table + " ADD COLUMN extra bool NOT NULL DEFAULT false").Error; err != nil {
		t.Fatalf("alter table: %v", err)
	}
	if otherDB, err := other.DB(); err == nil {
		otherDB.Close()
	}

	if err := query(); err != nil {
		t.Fatalf("select after concurrent ADD COLUMN: %v", err)
	}
}
