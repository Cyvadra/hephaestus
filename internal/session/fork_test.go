package session

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/store"
)

// Clients read null as a missing list, so a fork must keep empty lists empty.
func TestCopySettingsKeepsEmptyLists(t *testing.T) {
	encoded, err := json.Marshal(copySettings(store.SessionSettings{Impressions: []string{}, ToolGroups: []string{}, Plugins: []string{}}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "null") {
		t.Fatalf("settings = %s", encoded)
	}
}

// A fork must show the model the same summarized context as its source.
func TestForkCopiesSummaries(t *testing.T) {
	db, sess, _ := compressionFixture(t)
	if err := db.AutoMigrate(&store.MessageAttachment{}); err != nil {
		t.Fatal(err)
	}
	service := New(db)
	saved, err := service.AppendMessages(sess.ID, nil, []store.ChatMessage{
		{Role: "user", Content: "1"}, {Role: "assistant", Content: "2"},
		{Role: "user", Content: "3"}, {Role: "assistant", Content: "4"},
		{Role: "user", Content: "5"}, {Role: "assistant", Content: "6"},
		{Role: "user", Content: "7"}, {Role: "assistant", Content: "cut", Status: store.MessageStatusIncomplete},
	})
	if err != nil {
		t.Fatal(err)
	}
	row, err := store.CompressionFromSegments(sess.ID, []store.CompressionSegment{
		{LastMessageID: saved[1].ID, Messages: []byte(`["early"]`)},
		{FirstMessageID: saved[2].ID, LastMessageID: saved[3].ID, Messages: []byte(`["late"]`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.StoreCompressionRow(row); err != nil {
		t.Fatal(err)
	}

	fork, err := service.ForkLatest(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	path, err := service.ActivePath(*fork)
	if err != nil || len(path) != 6 {
		t.Fatalf("fork holds %d messages, %v; want those up to the last completed reply", len(path), err)
	}
	copied, err := service.ResolveCompressionReadOnly(*fork, path)
	if err != nil || copied == nil {
		t.Fatalf("summaries = %+v, %v", copied, err)
	}
	segments, err := copied.Segments()
	if err != nil || len(segments) != 2 {
		t.Fatalf("segments = %+v, %v", segments, err)
	}
	if segments[0].FirstMessageID != 0 || segments[0].LastMessageID != path[1].ID || string(segments[0].Messages) != `["early"]` ||
		segments[1].FirstMessageID != path[2].ID || segments[1].LastMessageID != path[3].ID || string(segments[1].Messages) != `["late"]` {
		t.Fatalf("segments = %+v", segments)
	}

	early, err := service.ForkAt(sess.ID, saved[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	path, err = service.ActivePath(*early)
	if err != nil || early.CompressionLastMessageID == nil || *early.CompressionLastMessageID != path[1].ID {
		t.Fatalf("fork inside the later range = %+v, %v", early, err)
	}
}

func TestDeleteClearsPreviousSession(t *testing.T) {
	db, sess, _ := compressionFixture(t)
	if err := db.AutoMigrate(&store.ChatRun{}, &store.ChatRunEvent{}, &store.SteeringReceipt{}, &store.SubagentRun{}, &store.SubagentEvent{}, &store.ChannelBinding{}, &store.MessageAttachment{}, &store.SessionGoal{}, &store.PluginState{}, &store.ToolAudit{}, &store.ToolEvent{}, &store.ToolTask{}); err != nil {
		t.Fatal(err)
	}
	binding := store.ChannelBinding{Channel: "qq", ChatID: "c", SessionID: sess.ID + 1, PreviousSessionID: &sess.ID}
	if err := db.Create(&binding).Error; err != nil {
		t.Fatal(err)
	}
	if err := New(db).Delete(sess.ID); err != nil {
		t.Fatal(err)
	}
	var reloaded store.ChannelBinding
	if err := db.First(&reloaded, binding.ID).Error; err != nil || reloaded.PreviousSessionID != nil {
		t.Fatalf("binding = %+v, %v", reloaded, err)
	}
}
