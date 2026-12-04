package session

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/media"
	"github.com/Cyvadra/hephaestus/internal/store"
)

func TestToolImagesSaveReloadForkAndSnapshot(t *testing.T) {
	db := newSearchTestDB(t)
	if err := db.AutoMigrate(&store.Compression{}); err != nil {
		t.Fatal(err)
	}
	project := newSearchTestProject(t, db, "images")
	sess := newSearchTestSession(t, db, project.ID, "images", "")
	svc := New(db)
	payload, _ := json.Marshal([]media.ToolImage{{Data: []byte("immutable processed image"), MIME: "image/png", Width: 1, Height: 1}})
	saved, err := svc.AppendMessages(sess.ID, nil, []store.ChatMessage{{Role: "assistant", ToolCalls: []byte(`[{"id":"call"}]`)}, {Role: "tool", ToolCallID: "call", ToolImages: payload}, {Role: "assistant", Content: "seen"}})
	if err != nil {
		t.Fatal(err)
	}
	fork, err := svc.ForkAt(sess.ID, saved[2].ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []uint{sess.ID, fork.ID} {
		var messages []store.ChatMessage
		if err := db.Where("session_id = ? AND role = ?", id, "tool").Find(&messages).Error; err != nil {
			t.Fatal(err)
		}
		if len(messages) != 1 || !bytes.Equal(messages[0].ToolImages, payload) {
			t.Fatal("persisted image lost")
		}
		public, _ := json.Marshal(messages)
		if bytes.Contains(public, []byte("ToolImages")) || bytes.Contains(public, []byte("aW1tdXRhYmxl")) {
			t.Fatal("public leak")
		}
	}
	snapshot, err := store.MarshalMessageSnapshot(saved)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := store.UnmarshalMessageSnapshot(snapshot)
	if err != nil || !bytes.Equal(restored[1].ToolImages, payload) {
		t.Fatal("snapshot lost image")
	}
}
