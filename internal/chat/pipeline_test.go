package chat

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Cyvadra/ds4"
	"github.com/Cyvadra/hephaestus/internal/agent"
	"github.com/Cyvadra/hephaestus/internal/llm"
	"github.com/Cyvadra/hephaestus/internal/plugin"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
	"github.com/Cyvadra/hephaestus/internal/transform"
	"gorm.io/datatypes"
)

func TestLastUserMessage_ReturnsTrailingUserMessage(t *testing.T) {
	messages := []store.ChatMessage{
		{Role: ds4.RoleAssistant, Content: "earlier"},
		{Role: ds4.RoleUser, Content: "pending"},
	}
	got, err := lastUserMessage(messages)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Content != "pending" {
		t.Fatalf("expected trailing user message, got %+v", got)
	}
}

func TestLastUserMessage_RejectsNonUserTrailingMessage(t *testing.T) {
	messages := []store.ChatMessage{
		{Role: ds4.RoleUser, Content: "pending"},
		{Role: ds4.RoleAssistant, Content: "a plugin appended this after the user turn"},
	}
	if _, err := lastUserMessage(messages); err == nil {
		t.Fatal("expected error when trailing message is not role user")
	}
}

func TestLastUserMessage_RejectsEmpty(t *testing.T) {
	if _, err := lastUserMessage(nil); err == nil {
		t.Fatal("expected error for empty messages")
	}
}

func TestIncomingMessagesToPersistReturnsMessagesInsertedBeforePendingUser(t *testing.T) {
	messages := []store.ChatMessage{
		{Role: ds4.RoleSystem, Content: "identity"},
		{Role: ds4.RoleSystem, Content: "environment"},
		{Role: ds4.RoleUser, Content: "pending"},
	}

	got, err := incomingMessagesToPersist(messages, 1)
	if err != nil {
		t.Fatalf("incomingMessagesToPersist: %v", err)
	}
	if len(got) != 1 || got[0].Content != "environment" {
		t.Fatalf("expected inserted environment message, got %+v", got)
	}
	got[0].Content = "mutated"
	if messages[1].Content != "environment" {
		t.Fatal("expected returned messages to be copied")
	}
}

func TestIncomingMessagesToPersistRejectsMissingTrailingUser(t *testing.T) {
	messages := []store.ChatMessage{
		{Role: ds4.RoleUser, Content: "pending"},
		{Role: ds4.RoleSystem, Content: "appended after user"},
	}
	if _, err := incomingMessagesToPersist(messages, 0); err == nil {
		t.Fatal("expected error when pending user is not trailing")
	}
}

func TestApplyTurnOptionsOverridesReasoningAndFiltersOnlyDisabledTools(t *testing.T) {
	identity := registry.Identity{ReasoningEffort: registry.ReasoningLow}
	webSearch := namedTool{name: "web_search"}
	webFetch := namedTool{name: "web_fetch"}
	shell := namedTool{name: "shell"}

	gotIdentity, gotTools := applyTurnOptions(identity, []toolkit.Tool{webSearch, webFetch, shell}, TurnOptions{
		ReasoningEffort: registry.ReasoningMax,
		DisabledTools:   []string{"web_search", "web_fetch"},
	})

	if gotIdentity.ReasoningEffort != registry.ReasoningMax {
		t.Fatalf("expected max reasoning effort, got %q", gotIdentity.ReasoningEffort)
	}
	if identity.ReasoningEffort != registry.ReasoningLow {
		t.Fatalf("expected original identity to stay unchanged, got %q", identity.ReasoningEffort)
	}
	if len(gotTools) != 1 || gotTools[0].Name() != "shell" {
		t.Fatalf("expected only shell to remain, got %+v", gotTools)
	}
}

func TestApplyTurnOptionsWithoutOverridesPreservesDefaults(t *testing.T) {
	identity := registry.Identity{ReasoningEffort: registry.ReasoningHigh}
	tools := []toolkit.Tool{namedTool{name: "web_search"}}

	gotIdentity, gotTools := applyTurnOptions(identity, tools, TurnOptions{})

	if gotIdentity.ReasoningEffort != registry.ReasoningHigh || len(gotTools) != 1 || gotTools[0].Name() != "web_search" {
		t.Fatalf("expected defaults to remain unchanged, got identity=%+v tools=%+v", gotIdentity, gotTools)
	}
}

func TestChildSessionToolsetExcludesSubagentTools(t *testing.T) {
	tools := []toolkit.Tool{
		namedTool{name: "shell"},
		delegatingTool{namedTool{name: "spawn"}},
		delegatingTool{namedTool{name: "subagent_steer"}},
	}

	if got := filterChildSessionTools(store.Session{}, tools); len(got) != len(tools) {
		t.Fatalf("root session tools = %+v, want all tools", got)
	}
	parentRunID := uint(1)
	got := filterChildSessionTools(store.Session{ParentSubagentRunID: &parentRunID}, tools)
	if len(got) != 1 || got[0].Name() != "shell" {
		t.Fatalf("child session tools = %+v, want shell only", got)
	}
}

func TestRenderSessionIdentityRendersSwitchedIdentity(t *testing.T) {
	reg := &registry.Registry{
		Identities: map[string]registry.Identity{
			"default": {Name: "default", SystemPrompt: "default prompt"},
			"Rose":    {Name: "Rose", SystemPrompt: "You know {{user_name}}."},
		},
		Constants: map[string]registry.Constant{
			"user_name": {Name: "user_name", Value: "Jason"},
		},
	}

	identity, err := reg.RenderIdentity(reg.Identities["Rose"])
	if err != nil {
		t.Fatalf("RenderIdentity: %v", err)
	}
	if identity.Name != "Rose" || identity.SystemPrompt != "You know Jason." {
		t.Fatalf("rendered switched identity = %+v", identity)
	}
	if reg.Identities["Rose"].SystemPrompt != "You know {{user_name}}." {
		t.Fatal("rendering mutated the registry snapshot")
	}
}

func TestStaticContextRendersActiveImpressionMessages(t *testing.T) {
	reg := &registry.Registry{
		Impressions: map[string]registry.Impression{
			"relationship": {Name: "relationship", Enabled: true, Messages: []registry.Message{{Role: "system", Content: "{{project}}: {{session_title}} belongs to {{user_name}}."}}},
		},
		Constants: map[string]registry.Constant{
			"user_name": {Name: "user_name", Value: "Jason"},
		},
	}

	messages, err := (&Pipeline{}).staticContext(reg, store.SessionSettings{Impressions: []string{"relationship"}}, registry.PromptVars{"project": "default-workspace", "session_title": "Planning"})
	if err != nil {
		t.Fatalf("staticContext: %v", err)
	}
	if len(messages) != 1 || messages[0].Content != "default-workspace: Planning belongs to Jason." {
		t.Fatalf("rendered static context = %+v", messages)
	}
}

type delegatingTool struct{ namedTool }

func (delegatingTool) Delegating() {}

type namedTool struct {
	name string
}

func (tool namedTool) Name() string          { return tool.name }
func (namedTool) Description() string        { return "" }
func (namedTool) Parameters() map[string]any { return nil }
func (namedTool) Execute(context.Context, map[string]any) *toolkit.ToolResult {
	return &toolkit.ToolResult{}
}

func TestNewTurnContextPreservesFirstTurnMetadata(t *testing.T) {
	turn := newTurnContext(7, []store.ChatMessage{{Role: ds4.RoleUser, Content: "first"}}, true, "first")
	if !turn.IsFirstTurn || turn.FirstUserMessage != "first" || turn.Metadata == nil {
		t.Fatalf("unexpected turn context: %+v", turn)
	}
}

func TestStreamToolCall_JSONIncludesStableIdentityAndStatus(t *testing.T) {
	toolCall := StreamToolCall{
		CallIndex: 2,
		Index:     1,
		ID:        "call-123",
		Name:      "shell",
		Arguments: `{}`,
		Status:    "calling",
	}

	data, err := json.Marshal(toolCall)
	if err != nil {
		t.Fatalf("marshal stream tool call: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal stream tool call: %v", err)
	}
	if got["call_index"] != float64(2) || got["index"] != float64(1) {
		t.Fatalf("expected stable call identity, got %s", data)
	}
	if got["name"] != "shell" || got["status"] != "calling" {
		t.Fatalf("expected tool name and status, got %s", data)
	}
}

func TestIncompleteMessages_AppendsPartialResponseAndMarksItIncomplete(t *testing.T) {
	partialErr := &llm.IncompleteResponseError{
		Message: ds4.Message{Role: ds4.RoleAssistant, Content: "partial reply"},
		Err:     errors.New("stream stopped"),
	}

	messages := incompleteMessages([]store.ChatMessage{{Role: ds4.RoleAssistant, Content: "tool request", Status: store.MessageStatusComplete}}, partialErr)
	if len(messages) != 2 {
		t.Fatalf("expected prior and partial assistant messages, got %+v", messages)
	}
	if messages[0].Status != store.MessageStatusComplete {
		t.Fatalf("expected prior message to stay complete, got %q", messages[0].Status)
	}
	if messages[1].Content != "partial reply" || messages[1].Status != store.MessageStatusIncomplete {
		t.Fatalf("expected incomplete partial response, got %+v", messages[1])
	}
}

func TestIncompleteMessages_StripsDanglingToolCallsFromInterruptedAssistantMessage(t *testing.T) {
	// Simulates the trackConsecutiveToolCall/limit failure path: the
	// assistant message requesting tool calls is already in toPersist, but
	// no matching tool-result messages were appended before the error.
	messages := []store.ChatMessage{
		{Role: ds4.RoleAssistant, Content: "visible reply", ReasoningContent: "reasoning", ToolCalls: []byte(`[{"id":"call-1"}]`), Status: store.MessageStatusComplete},
	}

	got := incompleteMessages(messages, errors.New("too many consecutive tool calls"))
	if len(got) != 1 {
		t.Fatalf("expected converse's already-collected messages to survive, got %+v", got)
	}
	if got[0].Status != store.MessageStatusIncomplete {
		t.Fatalf("expected message marked incomplete, got %q", got[0].Status)
	}
	if got[0].ToolCalls != nil {
		t.Fatalf("expected dangling tool_calls to be dropped, got %s", got[0].ToolCalls)
	}
	if got[0].Content != "visible reply" || got[0].ReasoningContent != "reasoning" {
		t.Fatalf("expected assistant content to survive, got %+v", got[0])
	}
}

func TestIncompleteMessages_PreservesToolCallsWithMatchingResults(t *testing.T) {
	messages := []store.ChatMessage{
		{Role: ds4.RoleAssistant, ToolCalls: []byte(`[{"id":"call-1","type":"function","function":{"name":"shell","arguments":"{}"}}]`), Status: store.MessageStatusComplete},
		{Role: ds4.RoleTool, Content: "tool output", ToolCallID: "call-1", Status: store.MessageStatusComplete},
	}

	got := incompleteMessages(messages, context.Canceled)
	if len(got[0].ToolCalls) == 0 {
		t.Fatal("expected completed tool_calls to remain replayable")
	}
}

func TestMaybeCompress_SkipsWhenContextWindowUnset(t *testing.T) {
	// A missing context window must not fire compression on every turn.
	pipeline := &Pipeline{}
	turn := plugin.TurnContext{
		SessionID: 1,
		Messages: []store.ChatMessage{
			{Role: ds4.RoleAssistant, Content: strings.Repeat("x", 10_000)},
			{Role: ds4.RoleUser, Content: "hello"},
		},
		Metadata: map[string]any{},
	}
	activePath := []store.ChatMessage{{ID: 1, Role: ds4.RoleAssistant, Content: strings.Repeat("x", 10_000)}}

	out, err := pipeline.maybeCompress(context.Background(), store.Session{ID: 1}, registry.Identity{ContextWindowTokens: 0}, activePath, nil, turn, 0, len(activePath))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out.Messages) != len(turn.Messages) {
		t.Fatalf("expected messages untouched when context window is unset, got %d", len(out.Messages))
	}
}

func TestMaybeCompress_DoesNotFireBelowThreshold(t *testing.T) {
	pipeline := &Pipeline{}
	turn := plugin.TurnContext{
		SessionID: 1,
		Messages:  []store.ChatMessage{{Role: ds4.RoleUser, Content: "short"}},
		Metadata:  map[string]any{},
	}
	activePath := []store.ChatMessage{{ID: 1, Role: ds4.RoleAssistant, Content: "hi"}}

	out, err := pipeline.maybeCompress(context.Background(), store.Session{ID: 1}, registry.Identity{ContextWindowTokens: 1000}, activePath, nil, turn, 0, len(turn.Messages)-1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out.Messages) != 1 || out.Messages[0].Content != "short" {
		t.Fatalf("expected messages untouched below threshold, got %+v", out.Messages)
	}
}

func TestEstimateMessageLengthCountsReasoningAndToolCalls(t *testing.T) {
	m := store.ChatMessage{
		Content:          "aaaa",
		ReasoningContent: "aaaa",
		ToolCalls:        []byte(`{"x":"aaaa"}`),
	}
	want := transform.EstimateLength(m.Content) + transform.EstimateLength(m.ReasoningContent) + transform.EstimateLength(string(m.ToolCalls))
	if got := estimateMessageLength(m); got != want {
		t.Fatalf("estimateMessageLength() = %d, want %d", got, want)
	}
	if transform.EstimateLength(m.ReasoningContent) == 0 || transform.EstimateLength(string(m.ToolCalls)) == 0 {
		t.Fatal("test requires non-zero reasoning/tool-call estimates to be meaningful")
	}
}

func TestResolveSettings_ValidSettingsUntouched(t *testing.T) {
	reg := registry.NewStore(&registry.Registry{
		Identities:  map[string]registry.Identity{"default": {Name: "default"}},
		Impressions: map[string]registry.Impression{"imp": {Name: "imp"}},
		ToolGroups:  map[string]registry.ToolGroup{"tg": {Name: "tg"}},
	})
	pipeline := &Pipeline{registries: reg}
	sess := &store.Session{
		Settings: datatypes.NewJSONType(store.SessionSettings{
			Identity:    "default",
			Impressions: []string{"imp"},
			ToolGroups:  []string{"tg"},
			Plugins:     []string{},
		}),
	}

	got, err := pipeline.resolveSettings(sess)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Identity != "default" || len(got.Impressions) != 1 || len(got.ToolGroups) != 1 {
		t.Fatalf("expected valid settings untouched, got %+v", got)
	}
	if sess.Settings.Data().Identity != "default" {
		t.Fatalf("expected no persistence for valid settings, got %+v", sess.Settings.Data())
	}
}

func TestKeepRegisteredDropsUnknownNames(t *testing.T) {
	dirty := false
	got := keepRegistered([]string{"known", "missing", "known2"}, map[string]struct{}{
		"known":  {},
		"known2": {},
	}, &dirty)
	if !dirty {
		t.Fatal("expected dirty to be set when a name is dropped")
	}
	if len(got) != 2 || got[0] != "known" || got[1] != "known2" {
		t.Fatalf("expected only known names kept in order, got %v", got)
	}
}

func TestTruncateAtLastCompleteAssistant(t *testing.T) {
	toolCalls := datatypes.JSON(`[{"id":"call_1","type":"function"}]`)
	complete := store.ChatMessage{Role: ds4.RoleAssistant, Content: "done", Status: store.MessageStatusComplete}
	legacy := store.ChatMessage{Role: ds4.RoleAssistant, Content: "legacy"}
	incomplete := store.ChatMessage{Role: ds4.RoleAssistant, Content: "cut off", Status: store.MessageStatusIncomplete}
	user := store.ChatMessage{Role: ds4.RoleUser, Content: "ask"}
	toolResult := store.ChatMessage{Role: ds4.RoleTool, Content: "result", ToolCallID: "call_1"}

	tests := []struct {
		name string
		path []store.ChatMessage
		want []string
	}{
		{
			name: "nil input",
			path: nil,
			want: nil,
		},
		{
			name: "no assistant message",
			path: []store.ChatMessage{user},
			want: nil,
		},
		{
			name: "complete tail unchanged",
			path: []store.ChatMessage{user, complete},
			want: []string{"ask", "done"},
		},
		{
			name: "dangling user dropped",
			path: []store.ChatMessage{user, complete, {Role: ds4.RoleUser, Content: "pending"}},
			want: []string{"ask", "done"},
		},
		{
			name: "incomplete assistant dropped",
			path: []store.ChatMessage{user, complete, {Role: ds4.RoleUser, Content: "again"}, incomplete},
			want: []string{"ask", "done"},
		},
		{
			name: "legacy empty status treated as complete",
			path: []store.ChatMessage{user, legacy},
			want: []string{"ask", "legacy"},
		},
		{
			name: "tool result after final assistant excluded",
			path: []store.ChatMessage{user, complete, toolResult},
			want: []string{"ask", "done"},
		},
		{
			name: "matched tool call and result kept inside the prefix",
			path: []store.ChatMessage{
				user,
				{Role: ds4.RoleAssistant, ToolCalls: toolCalls},
				toolResult,
				complete,
			},
			want: []string{"ask", "", "result", "done"},
		},
		{
			name: "tool-call-only endpoint dropped",
			path: []store.ChatMessage{user, {Role: ds4.RoleAssistant, ToolCalls: toolCalls}},
			want: []string{"ask"},
		},
		{
			name: "tool-call-with-text endpoint stripped",
			path: []store.ChatMessage{
				user,
				{Role: ds4.RoleAssistant, Content: "checking", ToolCalls: toolCalls},
			},
			want: []string{"ask", "checking"},
		},
		{
			name: "tool result after tool-call endpoint dropped",
			path: []store.ChatMessage{
				user,
				{Role: ds4.RoleAssistant, Content: "checking", ToolCalls: toolCalls},
				toolResult,
			},
			want: []string{"ask", "checking"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncateAtLastCompleteAssistant(tt.path)
			if len(got) != len(tt.want) {
				t.Fatalf("truncateAtLastCompleteAssistant() returned %d messages, want %d: %+v", len(got), len(tt.want), got)
			}
			for i, want := range tt.want {
				if got[i].Content != want {
					t.Fatalf("message %d content = %q, want %q", i, got[i].Content, want)
				}
			}
			if tt.name == "tool-call-with-text endpoint stripped" {
				if len(got[len(got)-1].ToolCalls) != 0 {
					t.Fatalf("expected tool calls stripped from the endpoint, got %s", got[len(got)-1].ToolCalls)
				}
			}
		})
	}
}

func TestTruncateAtLastCompleteAssistantDoesNotMutateInput(t *testing.T) {
	toolCalls := datatypes.JSON(`[{"id":"call_1","type":"function"}]`)
	path := []store.ChatMessage{
		{Role: ds4.RoleUser, Content: "ask"},
		{Role: ds4.RoleAssistant, Content: "checking", ToolCalls: toolCalls},
	}
	truncateAtLastCompleteAssistant(path)
	if len(path[1].ToolCalls) == 0 {
		t.Fatal("truncation mutated the caller's message slice")
	}
}

func TestAnnounceSteeringClaimEmitsOnlyWhenClaimed(t *testing.T) {
	var events []StreamEvent
	onDelta := func(event StreamEvent) { events = append(events, event) }
	var gotRunID uint
	claimed := announceSteeringClaim(func(runID uint) (*agent.Steering, error) {
		gotRunID = runID
		return &agent.Steering{Token: 1, Text: "focus"}, nil
	}, 42, onDelta)
	if value, err := claimed(); err != nil || value == nil || value.Text != "focus" {
		t.Fatalf("claim = %+v, %v", value, err)
	}
	if gotRunID != 42 {
		t.Fatalf("run id = %d, want 42", gotRunID)
	}
	if len(events) != 1 || events[0].Type != agent.StreamSteeringUpdated {
		t.Fatalf("events = %+v, want one %q", events, agent.StreamSteeringUpdated)
	}

	events = nil
	empty := announceSteeringClaim(func(uint) (*agent.Steering, error) { return nil, nil }, 42, onDelta)
	if value, err := empty(); value != nil || err != nil {
		t.Fatalf("empty claim = %+v, %v", value, err)
	}
	failing := announceSteeringClaim(func(uint) (*agent.Steering, error) { return nil, errors.New("boom") }, 42, onDelta)
	if _, err := failing(); err == nil {
		t.Fatal("expected claim error to propagate")
	}
	if len(events) != 0 {
		t.Fatalf("events = %+v, want none", events)
	}
	if _, err := announceSteeringClaim(func(uint) (*agent.Steering, error) { return &agent.Steering{}, nil }, 42, nil)(); err != nil {
		t.Fatalf("nil onDelta: %v", err)
	}
}

type asyncNamedTool struct{ namedTool }

func (asyncNamedTool) AsyncCapable() bool { return true }

func TestOfferAsyncSkipsSubagentSessions(t *testing.T) {
	p := &Pipeline{}
	toolset := []toolkit.Tool{asyncNamedTool{namedTool{"slow"}}}
	if got := p.offerAsync(store.Session{}, toolset); len(got) != 1 {
		t.Fatalf("async offered without a control tool: %v", got)
	}
	p.SetAsyncControl(namedTool{"tool_task"})
	if got := p.offerAsync(store.Session{}, toolset); len(got) != 2 || got[1].Name() != "tool_task" {
		t.Fatalf("root session toolset = %v", got)
	}
	run := uint(1)
	if got := p.offerAsync(store.Session{ParentSubagentRunID: &run}, toolset); len(got) != 1 {
		t.Fatalf("subagent session toolset = %v", got)
	}
}
