package subagent

import (
	"bytes"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/store"
)

func TestImageSeedPreservesPayloadAndRejectsOversize(t *testing.T) {
	payload := []byte(`[{"data":"aW1hZ2U=","mime":"image/png","width":1,"height":1}]`)
	seed := []store.ChatMessage{{Role: "tool", ToolCallID: "call", ToolImages: payload}}
	encoded, err := marshalSeed(seed)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := store.UnmarshalMessageSnapshot(encoded)
	if err != nil || !bytes.Equal(decoded[0].ToolImages, payload) {
		t.Fatal("seed image lost")
	}
	big := append([]byte(`[{"data":"`), bytes.Repeat([]byte("a"), maxSeedBytes)...)
	big = append(big, []byte(`"}]`)...)
	seed = []store.ChatMessage{
		{Role: "user", Content: "start"},
		{Role: "tool", ToolCallID: "old", ToolImages: big},
		{Role: "user", Content: string(bytes.Repeat([]byte("t"), maxSeedBytes/16))},
		{Role: "tool", ToolCallID: "new", ToolImages: payload},
	}
	encoded, err = marshalSeed(seed)
	if err != nil {
		t.Fatalf("oversized image seed should degrade, not fail: %v", err)
	}
	decoded, err = store.UnmarshalMessageSnapshot(encoded)
	if err != nil {
		t.Fatal(err)
	}
	var sawNote, keptNew bool
	for _, m := range decoded {
		if m.ToolCallID == "old" && len(m.ToolImages) == 0 && bytes.Contains([]byte(m.Content), []byte("image omitted")) {
			sawNote = true
		}
		if m.ToolCallID == "new" && bytes.Equal(m.ToolImages, payload) {
			keptNew = true
		}
	}
	if !sawNote || !keptNew {
		t.Fatalf("want oldest image replaced by a note and newest kept; note=%v kept=%v", sawNote, keptNew)
	}
}
