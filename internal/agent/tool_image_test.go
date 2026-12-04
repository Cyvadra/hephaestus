package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Cyvadra/ds4"
	"github.com/Cyvadra/hephaestus/internal/media"
	"github.com/Cyvadra/hephaestus/internal/plugin"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
)

type imageTestTool struct{ name string }

func (t imageTestTool) Name() string             { return t.name }
func (imageTestTool) Description() string        { return "" }
func (imageTestTool) Parameters() map[string]any { return nil }
func (t imageTestTool) Execute(context.Context, map[string]any) *toolkit.ToolResult {
	return &toolkit.ToolResult{ForLLM: strings.Repeat("text", 20000), Images: []media.ToolImage{{Data: []byte("private-" + t.name), MIME: "image/png", Width: 1, Height: 1}}}
}
func TestToolImagesContextPersistenceAndEvents(t *testing.T) {
	fake := &fakeLLM{responses: []*ds4.ChatResponse{respWith([]ds4.ToolCall{toolCall("one", "image1", "{}"), toolCall("two", "image2", "{}")}, ""), respWith(nil, "done")}}
	req := sessionRequest(fake, []toolkit.Tool{imageTestTool{"image1"}, imageTestTool{"image2"}}, plugin.TurnContext{SessionID: 7, Messages: []store.ChatMessage{{Role: "user", Content: "go"}}, Metadata: map[string]any{}})
	req.OnDelta = func(event StreamEvent) {
		raw, _ := json.Marshal(event)
		if bytes.Contains(raw, []byte("private")) {
			t.Error("image leaked to event")
		}
	}
	result, err := testRunner(fake, nil).Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	for _, messages := range [][]store.ChatMessage{result.Messages, fake.calls[1].messages} {
		count := 0
		for _, m := range messages {
			if m.Role != "tool" {
				continue
			}
			count++
			var images []media.ToolImage
			if err := json.Unmarshal(m.ToolImages, &images); err != nil {
				t.Fatal(err)
			}
			want := "private-image1"
			if m.ToolCallID == "two" {
				want = "private-image2"
			}
			if len(images) != 1 || string(images[0].Data) != want {
				t.Fatal("image association lost")
			}
			raw, _ := json.Marshal(m)
			if bytes.Contains(raw, []byte("ToolImages")) || bytes.Contains(raw, []byte("cHJpdmF0Z")) {
				t.Fatal("public payload leak")
			}
		}
		if count != 2 {
			t.Fatalf("got %d tool results", count)
		}
	}
}
