package agent

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/Cyvadra/ds4"
	"github.com/Cyvadra/hephaestus/internal/plugin"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
)

// splitRuneTool streams "你好" cut through the middle of its first rune, as
// a pipe read can.
type splitRuneTool struct{}

func (splitRuneTool) Name() string               { return "split" }
func (splitRuneTool) Description() string        { return "" }
func (splitRuneTool) Parameters() map[string]any { return nil }
func (splitRuneTool) Execute(ctx context.Context, _ map[string]any) *toolkit.ToolResult {
	text := "你好"
	toolkit.ReportOutput(ctx, text[:1])
	toolkit.ReportOutput(ctx, text[1:])
	return toolkit.NewToolResult(text)
}

func TestStreamedToolOutputKeepsRunesSplitAcrossChunks(t *testing.T) {
	fake := &fakeLLM{responses: []*ds4.ChatResponse{respWith([]ds4.ToolCall{toolCall("one", "split", "{}")}, ""), respWith(nil, "done")}}
	req := sessionRequest(fake, []toolkit.Tool{splitRuneTool{}}, plugin.TurnContext{SessionID: 7, Messages: []store.ChatMessage{{Role: "user", Content: "go"}}, Metadata: map[string]any{}})
	var mu sync.Mutex
	var streamed strings.Builder
	req.OnDelta = func(event StreamEvent) {
		if event.Type == "tool_output" {
			mu.Lock()
			streamed.WriteString(event.ToolCall.Result)
			mu.Unlock()
		}
	}
	if _, err := testRunner(fake, nil).Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := streamed.String(); got != "你好" {
		t.Fatalf("streamed %q, want %q", got, "你好")
	}
}
