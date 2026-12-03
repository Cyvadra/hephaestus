package chat

import (
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/store"
	"gorm.io/datatypes"
	"testing"
)

func TestCompressionUsesPathOrderWithLateInsertedAncestors(t *testing.T) {
	pipeline, _, _, _ := compressionFixture(t, "unused")
	path := []store.ChatMessage{{ID: 10, Content: "old"}, {ID: 30, Content: "hook prefix"}, {ID: 20, Role: "user", Content: "prompt"}, {ID: 40, Content: "reply"}}
	for _, tc := range []struct {
		boundary uint
		want     []uint
	}{
		{10, []uint{30, 20, 40}}, {30, []uint{20, 40}}, {20, []uint{40}}, {0, []uint{10, 30, 20, 40}}, {99, []uint{10, 30, 20, 40}},
	} {
		row := &store.Compression{LastMessageID: tc.boundary, Messages: datatypes.JSON(`[{"role":"user","content":"checkpoint"}]`)}
		_, messages, err := pipeline.buildContextParts(&registry.Registry{}, store.SessionSettings{}, path, row)
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) != len(tc.want)+1 {
			t.Fatalf("boundary %d: %+v", tc.boundary, messages)
		}
		for i, id := range tc.want {
			if messages[i+1].ID != id {
				t.Fatalf("boundary %d: message %d ID=%d want=%d", tc.boundary, i, messages[i+1].ID, id)
			}
		}
	}
	promptPath := path[:3]
	for _, boundary := range []uint{30, 20, 40} {
		row := &store.Compression{LastMessageID: boundary}
		got := compressionForRegenerate(row, promptPath)
		if got.LastMessageID != 30 {
			t.Fatalf("boundary %d: clamped to %d want hook predecessor 30", boundary, got.LastMessageID)
		}
		if boundary == 30 && got != row {
			t.Fatal("earlier high-ID ancestor must remain unchanged")
		}
	}
}
