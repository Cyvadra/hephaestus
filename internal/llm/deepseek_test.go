package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Cyvadra/ds4"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
)

func TestDeepSeekProtocolFollowsBaseURL(t *testing.T) {
	var path, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"deepseek-flash"}]}`)
			return
		}
		data, _ := io.ReadAll(r.Body)
		path, body = r.URL.Path, string(data)
		if strings.HasSuffix(path, "/messages") {
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	// The first call was cut off while its arguments were generated.
	messages := []store.ChatMessage{
		{Role: ds4.RoleUser, Content: "q"},
		{Role: ds4.RoleAssistant, ReasoningContent: "because", ToolCalls: []byte(`[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":"}}]`)},
		{Role: ds4.RoleTool, ToolCallID: "c", Content: "invalid arguments"},
	}
	for suffix, want := range map[string]string{"": "/chat/completions", "/anthropic": "/anthropic/v1/messages"} {
		client := NewWithBaseURL("k", server.URL+suffix)
		resp, err := client.Call(context.Background(), registry.Identity{ReasoningEffort: "high"}, messages, nil)
		if err != nil || resp.Content() != "ok" {
			t.Fatalf("suffix %q: %v", suffix, err)
		}
		if path != want || !strings.Contains(body, "because") || !strings.Contains(body, "invalid_arguments") {
			t.Errorf("suffix %q: path = %q, body = %s", suffix, path, body)
		}
	}
	if got := New("k").ds4.Protocols()["official"]; got != ds4.ProtocolAnthropic {
		t.Errorf("default protocol = %v", got)
	}
}

type liveTool struct{}

func (liveTool) Name() string        { return "get_code" }
func (liveTool) Description() string { return "Returns the code." }
func (liveTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (liveTool) Execute(context.Context, map[string]any) *toolkit.ToolResult { return nil }

// TestDeepSeekLive runs a tool call and a continuation against DeepSeek:
// HEPHAESTUS_RUN_LIVE_TESTS=1 go test ./internal/llm -run DeepSeekLive -v
func TestDeepSeekLive(t *testing.T) {
	key := os.Getenv("HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY")
	if os.Getenv("HEPHAESTUS_RUN_LIVE_TESTS") == "" || key == "" {
		t.Skip("set HEPHAESTUS_RUN_LIVE_TESTS=1 and HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY")
	}
	client, ctx := New(key), context.Background()
	temperature := 0.5
	identity := registry.Identity{SystemPrompt: "Be brief.", ReasoningEffort: "high", Temperature: &temperature}
	messages := []store.ChatMessage{{Role: ds4.RoleUser, Content: "Call get_code, then tell me the code."}}
	resp, err := client.CallStream(ctx, identity, messages, []toolkit.Tool{liveTool{}}, nil)
	if err != nil || len(resp.ToolCalls()) != 1 || resp.FinishReason() != ds4.FinishReasonToolCalls {
		t.Fatalf("tool call: %+v, %v", resp, err)
	}
	calls, _ := json.Marshal(resp.ToolCalls())
	messages = append(messages,
		store.ChatMessage{Role: ds4.RoleAssistant, Content: resp.Content(), ReasoningContent: resp.ReasoningContent(), ToolCalls: calls},
		store.ChatMessage{Role: ds4.RoleTool, ToolCallID: resp.ToolCalls()[0].ID, Content: "PLUM-7"})
	resp, err = client.CallStream(ctx, identity, messages, []toolkit.Tool{liveTool{}}, nil)
	if err != nil || !strings.Contains(resp.Content(), "PLUM-7") {
		t.Fatalf("after tool result: %+v, %v", resp, err)
	}
	resp, err = client.ContinueStream(ctx, identity, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Count from 1 to 8 on one line, separated by spaces."}},
		store.ChatMessage{Role: ds4.RoleAssistant, Content: "1 2 3 4"}, nil)
	if err != nil || strings.Contains(resp.Content(), "3") || !strings.Contains(resp.Content(), "8") {
		t.Fatalf("continuation: %+v, %v", resp, err)
	}
	if text, err := client.RawCall(ctx, "Reply with one word.", "Say yes.", 20); err != nil || text == "" {
		t.Fatalf("raw call: %q, %v", text, err)
	}
}
