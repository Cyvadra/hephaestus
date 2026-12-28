package toolkit

import (
	"context"
	"testing"
)

type asyncStub struct {
	name   string
	async  bool
	schema map[string]any
}

func (s asyncStub) Name() string               { return s.name }
func (asyncStub) Description() string          { return "" }
func (s asyncStub) Parameters() map[string]any { return s.schema }
func (s asyncStub) AsyncCapable() bool         { return s.async }
func (asyncStub) Example() string              { return "example" }
func (asyncStub) Execute(context.Context, map[string]any) *ToolResult {
	return NewToolResult("ok")
}

func TestOfferAsyncWrapsOnlyCapableTools(t *testing.T) {
	control := asyncStub{name: "control"}
	properties := map[string]any{"text": map[string]any{"type": "string"}}
	capable := asyncStub{name: "capable", async: true, schema: map[string]any{"type": "object", "properties": properties}}
	plain := asyncStub{name: "plain"}

	if got := OfferAsync([]Tool{plain}, control); len(got) != 1 {
		t.Fatalf("control offered without an async tool: %v", got)
	}
	got := OfferAsync([]Tool{plain, capable}, control)
	if len(got) != 3 || got[2].Name() != "control" {
		t.Fatalf("toolset = %v", got)
	}
	if _, wrapped := got[0].(AsyncTool); wrapped {
		t.Fatal("plain tool was wrapped")
	}
	offered := got[1].Parameters()["properties"].(map[string]any)
	if offered[AsyncParam] == nil || offered["text"] == nil {
		t.Fatalf("offered properties = %v", offered)
	}
	if properties[AsyncParam] != nil {
		t.Fatal("the tool's own schema was modified")
	}
	if example, ok := got[1].(Example); !ok || example.Example() != "example" {
		t.Fatal("wrapped tool lost its example")
	}
	if !ScopeAllows(got[1], ScopeSession) || !ScopeAllows(got[1], ScopeWorkflow) {
		t.Fatal("wrapping restricted an unscoped tool")
	}
	if (AsyncTool{asyncStub{}}).Parameters()["properties"].(map[string]any)[AsyncParam] == nil {
		t.Fatal("a tool without a schema gained no async argument")
	}
}

func TestTakeAsync(t *testing.T) {
	args := map[string]any{"async": true, "x": 1}
	if async, err := TakeAsync(args); !async || err != nil || len(args) != 1 {
		t.Fatalf("TakeAsync = %v, %v, args %v", async, err, args)
	}
	if async, err := TakeAsync(args); async || err != nil {
		t.Fatalf("absent async = %v, %v", async, err)
	}
	if _, err := TakeAsync(map[string]any{"async": "yes"}); err == nil {
		t.Fatal("a non-boolean async was accepted")
	}
}

func TestRegisterRejectsOwnAsyncArgument(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("conflicting async argument was accepted")
		}
	}()
	NewRegistry().Register(asyncStub{name: "x", async: true, schema: map[string]any{"properties": map[string]any{"async": map[string]any{}}}})
}
