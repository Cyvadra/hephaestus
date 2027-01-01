package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cyvadra/ds4"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
	"gorm.io/datatypes"
)

// newDS4Client returns a client for stub servers, which speak Chat Completions.
func newDS4Client(apiKey string) *ds4.Client {
	return NewWithBaseURL(apiKey, ds4.DefaultBaseURL).ds4
}

func TestCallStreamReturnsOnFinishReasonWithoutDoneOrEOF(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n"))
		w.(http.Flusher).Flush()
		<-release
	}))
	defer func() {
		close(release)
		server.Close()
	}()

	client := &Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := time.Now()
	response, err := client.CallStream(ctx, registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil, nil)
	if err != nil {
		t.Fatalf("CallStream() error = %v", err)
	}
	if response.Content() != "done" || response.FinishReason() != ds4.FinishReasonStop {
		t.Fatalf("response = content %q, finish %q", response.Content(), response.FinishReason())
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("CallStream() waited for SSE close after finish_reason: %v", elapsed)
	}
}

func stallingStreamServer(t *testing.T, chunks int, interval time.Duration) (*httptest.Server, chan struct{}) {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < chunks; i++ {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"x\"}}]}\n\n"))
			w.(http.Flusher).Flush()
			time.Sleep(interval)
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	return server, release
}

func TestCallStreamAbortsWhenStreamGoesSilent(t *testing.T) {
	server, _ := stallingStreamServer(t, 1, 0)
	client := (&Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}).WithStreamIdleTimeout(100 * time.Millisecond)
	started := time.Now()
	_, err := client.CallStream(context.Background(), registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil, nil)
	if !errors.Is(err, ErrStreamIdle) {
		t.Fatalf("CallStream() error = %v, want ErrStreamIdle", err)
	}
	var incomplete *IncompleteResponseError
	if !errors.As(err, &incomplete) || incomplete.Message.ReasoningContent != "x" {
		t.Fatalf("partial reasoning not retained: %#v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("idle abort took %v", elapsed)
	}
}

func TestCallStreamRetriesStreamSilentBeforeFirstChunk(t *testing.T) {
	for _, test := range []struct {
		name            string
		retries, silent int
		wantRequests    int32
		wantErr         error
	}{
		{name: "recovers", retries: 2, silent: 2, wantRequests: 3},
		{name: "exhausted", retries: 1, silent: 5, wantRequests: 2, wantErr: ErrStreamIdle},
		{name: "disabled", retries: 0, silent: 5, wantRequests: 1, wantErr: ErrStreamIdle},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
					return
				}
				// Reading the body lets the server notice the client leaving.
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.(http.Flusher).Flush()
				if int(requests.Add(1)) <= test.silent {
					<-r.Context().Done()
					return
				}
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"))
			}))
			defer server.Close()

			client := NewWithBaseURL("test", server.URL).WithStreamIdleTimeout(200 * time.Millisecond).WithMaxRetries(test.retries)
			_, err := client.CallStream(context.Background(), registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil, nil)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("CallStream() error = %v, want %v", err, test.wantErr)
			}
			if got := requests.Load(); got != test.wantRequests {
				t.Fatalf("requests = %d, want %d", got, test.wantRequests)
			}
		})
	}
}

func TestCallStreamIdleTimerResetsOnEachChunk(t *testing.T) {
	// Five chunks 60ms apart outlast a 100ms timeout in total but never go
	// silent for that long, so the stream must only abort after the last one.
	server, _ := stallingStreamServer(t, 5, 60*time.Millisecond)
	client := (&Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}).WithStreamIdleTimeout(100 * time.Millisecond)
	_, err := client.CallStream(context.Background(), registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil, nil)
	var incomplete *IncompleteResponseError
	if !errors.Is(err, ErrStreamIdle) || !errors.As(err, &incomplete) || incomplete.Message.ReasoningContent != "xxxxx" {
		t.Fatalf("CallStream() error = %v, want idle abort after all 5 chunks", err)
	}
}

func TestCallStreamCallerCancelIsNotReportedAsIdle(t *testing.T) {
	server, _ := stallingStreamServer(t, 1, 0)
	client := (&Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}).WithStreamIdleTimeout(time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := client.CallStream(ctx, registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil, nil)
	if err == nil || errors.Is(err, ErrStreamIdle) {
		t.Fatalf("CallStream() error = %v, want caller cancellation", err)
	}
}

// exampleTool exercises the toolkit.Example capability: buildChat must append
// the example to the tool's description when it is registered to a request.
type exampleTool struct{}

func (exampleTool) Name() string        { return "example_tool" }
func (exampleTool) Description() string { return "A tool with a usage example." }
func (exampleTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (exampleTool) Example() string {
	return `{"action": "run", "command": "uname -a"}` + "\n\u2192 Linux test 6.8.0 x86_64"
}
func (exampleTool) Execute(context.Context, map[string]any) *toolkit.ToolResult {
	return toolkit.NewToolResult("ok")
}

func TestCallAttachesToolExampleToDescription(t *testing.T) {
	var captured ds4.ChatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()

	client := &Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}
	if _, err := client.Call(context.Background(), registry.Identity{}, []store.ChatMessage{}, []toolkit.Tool{exampleTool{}}); err != nil {
		t.Fatalf("Call() error = %v", err)
	}

	description, found := "", false
	for i := range captured.Tools {
		if captured.Tools[i].Function.Name == "example_tool" {
			description, found = captured.Tools[i].Function.Description, true
		}
	}
	if !found {
		t.Fatal("expected example_tool in request tools")
	}
	if !strings.Contains(description, "Example:") || !strings.Contains(description, "uname -a") || !strings.Contains(description, "Linux test") {
		t.Errorf("expected example attached to description, got %q", description)
	}
}

func TestCallRoutesLocalModelAlias(t *testing.T) {
	official := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Fatalf("official request path = %q, want /models", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
	}))
	defer official.Close()

	var localRequest ds4.ChatRequest
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"local-model"}]}`))
		case "/chat/completions":
			if got := r.Header.Get("Authorization"); got != "Bearer local-key" {
				t.Fatalf("local authorization = %q, want local key", got)
			}
			if err := json.NewDecoder(r.Body).Decode(&localRequest); err != nil {
				t.Fatalf("decode local request: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`))
		default:
			t.Fatalf("local request path = %q", r.URL.Path)
		}
	}))
	defer local.Close()

	client := NewWithLocalModel("official-key", local.URL, "local-key")
	client.ds4.WithBaseURL(official.URL)
	response, err := client.Call(context.Background(), registry.Identity{PreferredModel: "local-model"}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil)
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if response.Content() != "done" {
		t.Fatalf("response content = %q, want done", response.Content())
	}
	if localRequest.Model != "local-model" {
		t.Fatalf("local request model = %q, want local-model", localRequest.Model)
	}
}

func TestCallOmitsOrphanToolResultsFromLegacyInterruptedTurn(t *testing.T) {
	var request ds4.ChatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"recovered"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()

	client := &Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}
	messages := []store.ChatMessage{
		{Role: ds4.RoleUser, Content: "run it"},
		{Role: ds4.RoleAssistant, Content: "calling tool"},
		{Role: ds4.RoleTool, Content: "orphaned output", ToolCallID: "call-1"},
		{Role: ds4.RoleUser, Content: "continue"},
	}
	if _, err := client.Call(context.Background(), registry.Identity{}, messages, nil); err != nil {
		t.Fatalf("Call() error = %v", err)
	}

	for _, message := range request.Messages {
		if message.Role == ds4.RoleTool {
			t.Fatalf("expected orphan tool result omitted, got %+v", request.Messages)
		}
	}
}

func TestWithoutOrphanToolResultsPreservesMatchedBatch(t *testing.T) {
	messages := []store.ChatMessage{
		{Role: ds4.RoleAssistant, ToolCalls: datatypes.JSON(`[{"id":"call-1"},{"id":"call-2"}]`)},
		{Role: ds4.RoleTool, Content: "one", ToolCallID: "call-1"},
		{Role: ds4.RoleTool, Content: "two", ToolCallID: "call-2"},
	}

	got := withoutOrphanToolResults(messages)
	if !reflect.DeepEqual(got, messages) {
		t.Fatalf("matched tool exchange changed: got %+v, want %+v", got, messages)
	}
}

func TestCallAttachesOnlyFinalUserVisualUploads(t *testing.T) {
	var request struct {
		Model    string            `json:"model"`
		Messages []json.RawMessage `json:"messages"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()

	workspace := t.TempDir()
	directory := filepath.Join(workspace, "uploads", "2026-08-22")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	image := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
	if err := os.WriteFile(filepath.Join(directory, "scan.png"), image, 0o644); err != nil {
		t.Fatal(err)
	}
	visual := store.MessageAttachment{Path: "uploads/2026-08-22/scan.png", Name: "scan.png", MIME: "image/png", Kind: store.MessageAttachmentVisualInput}
	client := &Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}

	ctx := toolkit.WithWorkspace(context.Background(), workspace)
	if _, err := client.Call(ctx, registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "describe", Attachments: []store.MessageAttachment{visual}}}, nil); err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if request.Model != ds4.ModelDeepSeekV4FlashVisionExp {
		t.Fatalf("model = %q, want %q", request.Model, ds4.ModelDeepSeekV4FlashVisionExp)
	}
	var final []struct {
		Type     string `json:"type"`
		ImageURL struct {
			URL    string `json:"url"`
			Detail string `json:"detail"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(request.Messages[len(request.Messages)-1], &struct {
		Content *[]struct {
			Type     string `json:"type"`
			ImageURL struct {
				URL    string `json:"url"`
				Detail string `json:"detail"`
			} `json:"image_url"`
		} `json:"content"`
	}{Content: &final}); err != nil {
		t.Fatalf("decode final user content: %v", err)
	}
	if len(final) != 2 || final[1].Type != "image_url" || !strings.HasPrefix(final[1].ImageURL.URL, "data:image/png;base64,") || final[1].ImageURL.Detail != ds4.ImageDetailOriginal {
		t.Fatalf("final user content = %+v", final)
	}

	if _, err := client.Call(ctx, registry.Identity{}, []store.ChatMessage{
		{Role: ds4.RoleUser, Content: "describe", Attachments: []store.MessageAttachment{visual}},
		{Role: ds4.RoleAssistant, Content: "image description"},
		{Role: ds4.RoleUser, Content: "follow-up"},
	}, nil); err != nil {
		t.Fatalf("follow-up Call() error = %v", err)
	}
	if request.Model != ds4.ModelDeepSeekV4Flash {
		t.Fatalf("follow-up model = %q, want %q", request.Model, ds4.ModelDeepSeekV4Flash)
	}
}

func TestCallWithoutThinkingReusesIdentityAndFullContext(t *testing.T) {
	var request ds4.ChatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"custom-model"}]}`))
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{}"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()

	temperature := 0.3
	topP := 0.8
	identity := registry.Identity{
		PreferredModel:  "custom-model",
		ReasoningEffort: registry.ReasoningHigh,
		MaxTokens:       321,
		Temperature:     &temperature,
		TopP:            &topP,
		SystemPrompt:    "system prompt",
		InjectedMessages: []registry.Message{
			{Role: ds4.RoleSystem, Content: "injected"},
		},
	}
	messages := []store.ChatMessage{
		{Role: ds4.RoleUser, Content: "first"},
		{Role: ds4.RoleAssistant, Content: "answer"},
		{Role: ds4.RoleUser, Content: "summary instruction"},
	}

	client := &Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}
	if _, err := client.CallWithoutThinking(context.Background(), identity, messages); err != nil {
		t.Fatalf("CallWithoutThinking() error = %v", err)
	}

	if request.Model != identity.PreferredModel || request.MaxTokens != identity.MaxTokens {
		t.Fatalf("model/max tokens = %q/%d, want %q/%d", request.Model, request.MaxTokens, identity.PreferredModel, identity.MaxTokens)
	}
	if request.Temperature == nil || *request.Temperature != temperature || request.TopP == nil || *request.TopP != topP {
		t.Fatalf("temperature/top_p = %v/%v, want %v/%v", request.Temperature, request.TopP, temperature, topP)
	}
	if request.Thinking == nil || request.Thinking.Type != "disabled" || request.ReasoningEffort != "" {
		t.Fatalf("thinking = %+v, reasoning_effort = %q", request.Thinking, request.ReasoningEffort)
	}
	wantContents := []string{"system prompt", "injected", "first", "answer", "summary instruction"}
	if len(request.Messages) != len(wantContents) {
		t.Fatalf("message count = %d, want %d: %+v", len(request.Messages), len(wantContents), request.Messages)
	}
	for index, want := range wantContents {
		if request.Messages[index].Content != want {
			t.Fatalf("message %d content = %q, want %q", index, request.Messages[index].Content, want)
		}
	}
}

func TestContinueStreamUsesAssistantPrefixCompletion(t *testing.T) {
	var request ds4.ChatRequest
	var requestPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
			return
		}
		requestPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\" continued\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n"))
	}))
	defer server.Close()

	client := &Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}
	response, err := client.ContinueStream(
		context.Background(),
		registry.Identity{MaxTokens: 256000},
		[]store.ChatMessage{
			{Role: ds4.RoleUser, Content: "Tell a story"},
			{Role: ds4.RoleAssistant, Content: "", ToolCalls: datatypes.JSON(`[{"id":"call-1","type":"function","function":{"name":"shell","arguments":"{}"}}]`)},
			{Role: ds4.RoleTool, Content: "tool output", ToolCallID: "call-1"},
		},
		store.ChatMessage{Role: ds4.RoleAssistant, Content: "Once upon", ReasoningContent: "original reasoning"},
		nil,
	)
	if err != nil {
		t.Fatalf("ContinueStream() error = %v", err)
	}
	if requestPath != "/beta/chat/completions" {
		t.Fatalf("request path = %q, want beta prefix endpoint", requestPath)
	}
	last := request.Messages[len(request.Messages)-1]
	if last.Role != ds4.RoleAssistant || last.Content != "Once upon" || last.ReasoningContent != "original reasoning" || !last.Prefix {
		t.Fatalf("expected final assistant prefix, got %+v", last)
	}
	if request.Thinking == nil || request.Thinking.Type != "disabled" || request.ReasoningEffort != "" {
		t.Fatalf("thinking = %+v, reasoning_effort = %q", request.Thinking, request.ReasoningEffort)
	}
	if request.MaxTokens != continuationMaxTokens {
		t.Fatalf("max_tokens = %d, want %d", request.MaxTokens, continuationMaxTokens)
	}
	beforePrefix := request.Messages[len(request.Messages)-2]
	if beforePrefix.Role != ds4.RoleUser || beforePrefix.Content != "Tell a story" {
		t.Fatalf("message before prefix = %+v, want original user history", beforePrefix)
	}
	if len(request.Tools) != 0 {
		t.Fatalf("expected continuation request to disable tools, got %+v", request.Tools)
	}
	for _, message := range request.Messages {
		if message.Role == ds4.RoleTool || len(message.ToolCalls) > 0 {
			t.Fatalf("expected continuation request to exclude tool-call history, got %+v", message)
		}
	}
	if response.Content() != " continued" {
		t.Fatalf("response content = %q", response.Content())
	}
}

func TestRawCallRetriesWithProviderMaxTokens(t *testing.T) {
	var received []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
			return
		}
		var request ds4.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		received = append(received, request.MaxTokens)
		w.Header().Set("Content-Type", "application/json")

		if request.MaxTokens > 100 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Invalid max_tokens value, the valid range of max_tokens is [1, 100]","param":"max_tokens"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"compressed"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()

	client := &Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}
	content, err := client.RawCall(context.Background(), "system", "user", 101)
	if err != nil {
		t.Fatalf("RawCall() error = %v", err)
	}
	if content != "compressed" {
		t.Errorf("RawCall() content = %q, want %q", content, "compressed")
	}
	if want := []int{101, 100}; !reflect.DeepEqual(received, want) {
		t.Errorf("max_tokens requests = %v, want %v", received, want)
	}
}

func TestMaxTokensUpperBoundRejectsUnrelatedErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{"non-range message", &ds4.APIError{StatusCode: http.StatusBadRequest, Message: "invalid request"}},
		{"non-client error", &ds4.APIError{StatusCode: http.StatusInternalServerError, Message: "valid range of max_tokens is [1, 100]"}},
		{"non-lowering bound", &ds4.APIError{StatusCode: http.StatusBadRequest, Message: "valid range of max_tokens is [1, 200]"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, ok := maxTokensUpperBound(test.err, 100); ok {
				t.Fatal("maxTokensUpperBound() unexpectedly accepted error")
			}
		})
	}
}

// TestCallStreamAbortsDegenerateReasoning reproduces the session 758 failure:
// the model loops in its reasoning channel and never sends finish_reason. The
// stream must abort on its own, keep the clean prefix, and leave the visible
// content channel untouched.
func TestCallStreamAbortsDegenerateReasoning(t *testing.T) {
	const prefix = "Wait, let me re-read: "
	release := make(chan struct{})
	var served int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Answer.\",\"reasoning_content\":\"" + prefix + "\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		// Never send finish_reason: only the guard can end this stream.
		for {
			select {
			case <-release:
				return
			default:
			}
			zeros := strings.Repeat("0", 256)
			if _, err := w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"" + zeros + "\"}}]}\n\n")); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			atomic.AddInt64(&served, 256)
		}
	}))
	defer func() {
		close(release)
		server.Close()
	}()

	client := &Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var gotContent, gotReasoning strings.Builder
	started := time.Now()
	response, err := client.CallStream(ctx, registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil, func(d StreamDelta) {
		gotContent.WriteString(d.Content)
		gotReasoning.WriteString(d.ReasoningContent)
	})
	if response != nil {
		t.Fatalf("expected no response, got %+v", response)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("guard took %v to abort", elapsed)
	}

	var incomplete *IncompleteResponseError
	if !errors.As(err, &incomplete) {
		t.Fatalf("error = %v, want *IncompleteResponseError", err)
	}
	var degen *DegenerateOutputError
	if !errors.As(err, &degen) {
		t.Fatalf("error = %v, want a wrapped *DegenerateOutputError", err)
	}
	if degen.Channel != channelReasoning {
		t.Fatalf("channel = %q, want %q", degen.Channel, channelReasoning)
	}

	// The partial message keeps the clean prefix and drops the zeros.
	if incomplete.Message.ReasoningContent != prefix {
		t.Fatalf("reasoning = %q, want the clean prefix %q", incomplete.Message.ReasoningContent, prefix)
	}
	if incomplete.Message.Content != "Answer." {
		t.Fatalf("content = %q, want the untouched visible channel", incomplete.Message.Content)
	}
	// Deltas already emitted are not retracted, but the stream must have
	// stopped far short of what the server was willing to send.
	if emitted := int64(gotReasoning.Len()); emitted > 64*1024 {
		t.Fatalf("emitted %d reasoning bytes before aborting", emitted)
	}
	if total := atomic.LoadInt64(&served); total == 0 {
		t.Fatal("server never streamed the degenerate run")
	}
}

// TestCallStreamGuardDisabledHonoursConfig checks the escape hatch: with the
// guard off, the same stream runs until the context deadline instead.
func TestCallStreamGuardDisabledHonoursConfig(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			select {
			case <-release:
				return
			default:
			}
			if _, err := w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"" + strings.Repeat("0", 256) + "\"}}]}\n\n")); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	defer func() {
		close(release)
		server.Close()
	}()

	client := (&Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}).WithGuard(GuardConfig{Disabled: true})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := client.CallStream(ctx, registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil, nil)
	var degen *DegenerateOutputError
	if errors.As(err, &degen) {
		t.Fatalf("disabled guard still aborted the stream: %v", degen)
	}
	// The stream ends only because the deadline cut the connection; ds4 may
	// surface that as either the context error or a truncated final chunk.
	if err == nil {
		t.Fatal("expected the stream to end on the context deadline")
	}
}

// resetConnection resets the client's TCP connection without sending a
// response, producing the "connection reset by peer" error seen when the
// provider's network drops a request before headers arrive.
func resetConnection(w http.ResponseWriter) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		return
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close()
}

func writeModelList(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
}

func TestCallStreamRetriesTransientSendFailureBeforeHeaders(t *testing.T) {
	var chatRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			writeModelList(w)
			return
		}
		if chatRequests.Add(1) == 1 {
			resetConnection(w)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()

	client := &Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}
	response, err := client.CallStream(context.Background(), registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil, nil)
	if err != nil {
		t.Fatalf("CallStream() error = %v", err)
	}
	if response.Content() != "done" {
		t.Fatalf("response content = %q, want done", response.Content())
	}
	if got := chatRequests.Load(); got != 2 {
		t.Fatalf("chat requests = %d, want 2 (one reset attempt plus the retry)", got)
	}
}

func TestCallStreamDoesNotRetryAfterStreamOpens(t *testing.T) {
	var chatRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			writeModelList(w)
			return
		}
		chatRequests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		resetConnection(w)
	}))
	defer server.Close()

	client := &Client{ds4: newDS4Client("test").WithBaseURL(server.URL)}
	_, err := client.CallStream(context.Background(), registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil, nil)
	var incomplete *IncompleteResponseError
	if !errors.As(err, &incomplete) {
		t.Fatalf("CallStream() error = %v, want *IncompleteResponseError", err)
	}
	if incomplete.Message.Content != "partial" {
		t.Fatalf("partial content = %q, want partial", incomplete.Message.Content)
	}
	if got := chatRequests.Load(); got != 1 {
		t.Fatalf("chat requests = %d, want 1: an opened stream must not be retried", got)
	}
}

func TestCallStreamRetryWaitDoesNotCountAsIdle(t *testing.T) {
	var chatRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			writeModelList(w)
			return
		}
		if chatRequests.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n"))
	}))
	defer server.Close()

	client := NewWithBaseURL("test", server.URL).WithStreamIdleTimeout(500 * time.Millisecond)
	resp, err := client.CallStream(context.Background(), registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil, nil)
	if err != nil || resp.Content() != "done" {
		t.Fatalf("CallStream() = %v, %v, want done", resp, err)
	}
}

func TestCallStreamSilentRetryStillAborts(t *testing.T) {
	var chatRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			writeModelList(w)
			return
		}
		if chatRequests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := NewWithBaseURL("test", server.URL).WithStreamIdleTimeout(200 * time.Millisecond)
	_, err := client.CallStream(ctx, registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil, nil)
	if !errors.Is(err, ErrStreamIdle) {
		t.Fatalf("CallStream() error = %v, want ErrStreamIdle", err)
	}
}

func TestCallRetriesRetryableHTTPStatus(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retries   int
		status    int
		wantCalls int32
		wantErr   bool
	}{
		{name: "service unavailable then success", retries: 1, status: http.StatusServiceUnavailable, wantCalls: 2},
		{name: "retries disabled", retries: 0, status: http.StatusServiceUnavailable, wantCalls: 1, wantErr: true},
		{name: "bad request is not retried", retries: 2, status: http.StatusBadRequest, wantCalls: 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var chatRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					writeModelList(w)
					return
				}
				if chatRequests.Add(1) == 1 || tc.wantErr {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"error":{"message":"try again"}}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`))
			}))
			defer server.Close()

			client := NewWithBaseURL("test", server.URL).WithMaxRetries(tc.retries)
			_, err := client.Call(context.Background(), registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Call() error = %v, wantErr %v", err, tc.wantErr)
			}
			if got := chatRequests.Load(); got != tc.wantCalls {
				t.Fatalf("chat requests = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

func TestModelDiscoveryIsRetried(t *testing.T) {
	for _, retries := range []int{0, 1} {
		var lists atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/models" {
				if lists.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				writeModelList(w)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`))
		}))
		client := NewWithBaseURL("test", server.URL).WithMaxRetries(retries)
		_, err := client.Call(context.Background(), registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "Hello"}}, nil)
		server.Close()
		if (err != nil) != (retries == 0) || lists.Load() != int32(retries+1) {
			t.Fatalf("retries %d: err = %v, model requests = %d", retries, err, lists.Load())
		}
	}
}
