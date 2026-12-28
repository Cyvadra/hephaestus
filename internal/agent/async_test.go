package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Cyvadra/ds4"
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/plugin"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
)

type slowTool struct {
	prepare func(context.Context) *toolkit.ToolResult
	execute func(context.Context, map[string]any)
}

func (slowTool) Name() string        { return "slow" }
func (slowTool) Description() string { return "" }
func (slowTool) AsyncCapable() bool  { return true }
func (slowTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "integer"}}}
}
func (t slowTool) Prepare(ctx context.Context, _ map[string]any) (context.Context, *toolkit.ToolResult) {
	return ctx, t.prepare(ctx)
}
func (t slowTool) Execute(ctx context.Context, args map[string]any) *toolkit.ToolResult {
	t.execute(ctx, args)
	return toolkit.NewToolResult("executed")
}

// heldStarter keeps started calls for the test to run.
type heldStarter struct {
	ctx  context.Context
	call toolkit.AsyncCall
	run  func(context.Context) *toolkit.ToolResult
}

func (s *heldStarter) StartAsync(ctx context.Context, call toolkit.AsyncCall, run func(context.Context) *toolkit.ToolResult) (uint, error) {
	s.ctx, s.call, s.run = ctx, call, run
	return 42, nil
}

func TestRun_AsyncToolCall(t *testing.T) {
	for _, test := range []struct {
		name, arguments, want string
		offer, denied         bool
		started, executed     bool
	}{
		{name: "background", arguments: `{"async":true,"x":1}`, offer: true, want: `"task_id":42`, started: true},
		{name: "foreground", arguments: `{"async":false,"x":1}`, offer: true, want: "executed", executed: true},
		{name: "invalid arguments fail in the turn", arguments: `{"async":true,"x":"no"}`, offer: true, want: "must be a number"},
		{name: "invalid async", arguments: `{"async":"yes"}`, offer: true, want: "must be a boolean"},
		{name: "refused permission fails in the turn", arguments: `{"async":true}`, offer: true, denied: true, want: "denied"},
		{name: "not offered", arguments: `{"async":true}`, want: `unexpected property "async"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			executed := false
			var tool toolkit.Tool = slowTool{
				prepare: func(ctx context.Context) *toolkit.ToolResult {
					if !interaction.HasReporter(ctx) {
						t.Error("Prepare cannot reach the user")
					}
					if test.denied {
						return toolkit.ErrorResult("denied")
					}
					return nil
				},
				execute: func(ctx context.Context, args map[string]any) {
					executed = true
					if _, leaked := args["async"]; leaked {
						t.Error("the tool saw the async argument")
					}
				},
			}
			if test.offer {
				tool = toolkit.AsyncTool{Tool: tool}
			}
			fake := &fakeLLM{responses: []*ds4.ChatResponse{
				respWith([]ds4.ToolCall{toolCall("call-1", "slow", test.arguments)}, ""),
				respWith(nil, "done"),
			}}
			turn := plugin.TurnContext{SessionID: 7, Scope: toolkit.ScopeSession, Messages: []store.ChatMessage{{Role: ds4.RoleUser, Content: "hi"}}, Metadata: map[string]any{}}
			req := sessionRequest(fake, []toolkit.Tool{tool}, turn)
			sessionID := uint(7)
			req.Audit.SessionID = &sessionID
			req.OnInteraction = func(interaction.Event) {}
			runner := testRunner(fake, interaction.NewManager())
			starter := &heldStarter{}
			runner.SetAsyncStarter(starter)
			result, err := runner.Run(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if content := result.Messages[1].Content; !strings.Contains(content, test.want) {
				t.Fatalf("result = %q, want %q", content, test.want)
			}
			if (starter.run != nil) != test.started || executed != test.executed {
				t.Fatalf("started = %v, executed = %v", starter.run != nil, executed)
			}
			if !test.started {
				return
			}
			if starter.call.SessionID != 7 || starter.call.Tool != "slow" || starter.call.ToolCallID != "call-1" {
				t.Fatalf("call = %+v", starter.call)
			}
			if interaction.HasReporter(starter.ctx) || !toolkit.IsAsync(starter.ctx) {
				t.Fatal("background context still reaches the turn's client")
			}
			if out := starter.run(starter.ctx); out.ForLLM != "executed" || !executed {
				t.Fatalf("background result = %+v", out)
			}
		})
	}
}

type noticeTool struct{}

func (noticeTool) Name() string               { return "notice" }
func (noticeTool) Description() string        { return "" }
func (noticeTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (noticeTool) Execute(context.Context, map[string]any) *toolkit.ToolResult {
	return &toolkit.ToolResult{ForLLM: "task result", NotificationIDs: []uint{9}}
}

func TestRun_NoticeReadByToolIsAcknowledgedOnce(t *testing.T) {
	fake := &fakeLLM{responses: []*ds4.ChatResponse{
		respWith([]ds4.ToolCall{toolCall("call-1", "notice", `{}`)}, ""),
		respWith(nil, "done"),
	}}
	turn := plugin.TurnContext{SessionID: 7, Scope: toolkit.ScopeSession, Messages: []store.ChatMessage{{Role: ds4.RoleUser, Content: "hi"}}, Metadata: map[string]any{}}
	req := sessionRequest(fake, []toolkit.Tool{noticeTool{}}, turn)
	claims := 0
	req.ClaimNotifications = func() ([]Notification, error) {
		if claims++; claims == 1 {
			return nil, nil
		}
		// The lease expired during the turn.
		return []Notification{{ID: 9, Text: "task result"}}, nil
	}
	result, err := testRunner(fake, interaction.NewManager()).Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.NotificationIDs) != 1 || result.NotificationIDs[0] != 9 || len(result.Messages) != 3 {
		t.Fatalf("notifications = %v, messages = %d", result.NotificationIDs, len(result.Messages))
	}
}
