package toolkit

import (
	"context"
	"fmt"
	"maps"
)

// AsyncParam is the argument the runtime adds to every AsyncCapable tool. The
// runtime consumes it; a tool never sees it.
const AsyncParam = "async"

// AsyncCapable is an optional Tool capability. A tool that implements it can
// run in the background: the runtime offers the async argument, returns a
// task id at once, and delivers the result to the session when the call
// ends, waking the session if it is idle. The tool itself only has to honour
// context cancellation, which is how a background call is stopped.
type AsyncCapable interface {
	AsyncCapable() bool
}

// Preparer is an optional Tool capability for work that must happen while the
// calling turn is still there, such as asking the user for permission. The
// runtime calls it before a call moves to the background, and passes the
// returned context on to Execute. A non-nil result ends the call.
type Preparer interface {
	Prepare(ctx context.Context, args map[string]any) (context.Context, *ToolResult)
}

// AsyncCall identifies a tool call moving to the background.
type AsyncCall struct {
	SessionID  uint
	ChatRunID  *uint
	ToolCallID string
	Tool       string
	Arguments  string
}

// AsyncStarter runs tool calls in the background and returns their task id.
// The call outlives ctx, whose values it keeps.
type AsyncStarter interface {
	StartAsync(ctx context.Context, call AsyncCall, run func(context.Context) *ToolResult) (uint, error)
}

// AsyncTool offers Tool together with the async argument. Execute runs the
// tool in the foreground; the agent runtime handles async calls.
type AsyncTool struct{ Tool }

const asyncDescription = "Set true to run this call in the background. It returns a task_id at once, and the result is delivered to you automatically when the call ends, starting a new turn if yours is over. Use it for work that may take minutes; omit it when you need the result before you can go on."

func (t AsyncTool) Parameters() map[string]any {
	schema := maps.Clone(t.Tool.Parameters())
	if schema == nil {
		schema = map[string]any{"type": "object"}
	}
	properties, _ := schema["properties"].(map[string]any)
	properties = maps.Clone(properties)
	if properties == nil {
		properties = map[string]any{}
	}
	properties[AsyncParam] = map[string]any{"type": "boolean", "description": asyncDescription}
	schema["properties"] = properties
	return schema
}

// Example forwards the wrapped tool's Example.
func (t AsyncTool) Example() string {
	if example, ok := t.Tool.(Example); ok {
		return example.Example()
	}
	return ""
}

// Scopes forwards the wrapped tool's Scoped restriction.
func (t AsyncTool) Scopes() []Scope {
	if scoped, ok := t.Tool.(Scoped); ok {
		return scoped.Scopes()
	}
	return []Scope{ScopeSession, ScopeWorkflow}
}

// OfferAsync wraps the async-capable tools of toolset and, when there are
// any, appends control, the tool that manages background calls.
func OfferAsync(toolset []Tool, control Tool) []Tool {
	out := make([]Tool, 0, len(toolset)+1)
	offered := false
	for _, tool := range toolset {
		if isAsyncCapable(tool) {
			tool = AsyncTool{Tool: tool}
			offered = true
		}
		out = append(out, tool)
	}
	if offered {
		out = append(out, control)
	}
	return out
}

func isAsyncCapable(tool Tool) bool {
	capable, ok := tool.(AsyncCapable)
	return ok && capable.AsyncCapable()
}

// TakeAsync removes the async argument from args and reports its value.
func TakeAsync(args map[string]any) (bool, error) {
	raw, ok := args[AsyncParam]
	if !ok {
		return false, nil
	}
	delete(args, AsyncParam)
	if raw == nil {
		return false, nil
	}
	async, ok := raw.(bool)
	if !ok {
		return false, fmt.Errorf("property %q must be a boolean", AsyncParam)
	}
	return async, nil
}

// PrepareAsync validates args and runs the tool's Prepare hook, so a call that
// cannot start fails in the calling turn. A non-nil result ends the call.
func PrepareAsync(ctx context.Context, tool Tool, args map[string]any) (prepared context.Context, failure *ToolResult) {
	if err := validateArgs(tool.Parameters(), args); err != nil {
		return ctx, ErrorResult(fmt.Sprintf("invalid arguments for tool %q: %s", tool.Name(), err))
	}
	ctx = context.WithValue(ctx, asyncContextKey{}, true)
	preparer, ok := tool.(Preparer)
	if !ok {
		return ctx, nil
	}
	defer func() {
		if r := recover(); r != nil {
			failure = ErrorResult(fmt.Sprintf("tool %q panicked: %v", tool.Name(), r))
		}
	}()
	return preparer.Prepare(ctx, args)
}

type asyncContextKey struct{}

// IsAsync reports whether the current tool call runs in the background.
func IsAsync(ctx context.Context) bool {
	async, _ := ctx.Value(asyncContextKey{}).(bool)
	return async
}

type detailReporterContextKey struct{}

// WithDetailReporter attaches a sink for ReportDetail.
func WithDetailReporter(ctx context.Context, reporter func(string)) context.Context {
	return context.WithValue(ctx, detailReporterContextKey{}, reporter)
}

// ReportDetail records a short fact that must survive the call being stopped,
// such as the id needed to resume its work. The latest one replaces earlier
// ones. It does nothing for foreground calls.
func ReportDetail(ctx context.Context, detail string) {
	if reporter, ok := ctx.Value(detailReporterContextKey{}).(func(string)); ok && reporter != nil {
		reporter(detail)
	}
}
