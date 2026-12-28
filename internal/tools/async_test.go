package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
)

func TestAsyncCapableTools(t *testing.T) {
	registry := toolkit.NewRegistry()
	registry.Register(NewShellTool(true, 0))
	for _, tool := range NewClaudeCodeTools(nil, ClaudeCodeConfig{}) {
		registry.Register(tool)
	}
	for name := range registry.KnownNames() {
		tool, _ := registry.Get(name)
		capable, ok := tool.(toolkit.AsyncCapable)
		got := ok && capable.AsyncCapable()
		want := name == "shell" || name == "claude_code_run" || name == "claude_code_continue"
		if got != want {
			t.Errorf("%s async = %v, want %v", name, got, want)
		}
	}
}

func TestShellAsksPermissionBeforeDetaching(t *testing.T) {
	workspace := t.TempDir()
	manager := interaction.NewManager()
	tool := NewShellTool(true, 0)
	t.Cleanup(tool.Close)
	tool.SetInteractionManager(manager)
	base := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), workspace), 7)
	args := map[string]any{"command": "echo approved", "requires_confirmation": true}

	for _, approve := range []bool{false, true} {
		asked := 0
		ctx := interaction.WithReporter(base, func(event interaction.Event) {
			asked++
			go func() { _ = manager.RespondPermission(7, event.Request.ID, approve) }()
		})
		prepared, failure := toolkit.PrepareAsync(ctx, tool, args)
		if asked != 1 || (failure == nil) != approve {
			t.Fatalf("approve=%v: asked %d times, failure %+v", approve, asked, failure)
		}
		if !approve {
			continue
		}
		result := toolkit.RunTool(interaction.WithReporter(prepared, nil), tool, args)
		if result.IsError || !strings.Contains(result.ForLLM, "approved") {
			t.Fatalf("result = %+v", result)
		}
		// The approval covers that command only.
		other := toolkit.RunTool(interaction.WithReporter(prepared, nil), tool, map[string]any{"command": "echo other", "requires_confirmation": true})
		if !other.IsError {
			t.Fatalf("another command reused the approval: %+v", other)
		}
	}
	if _, failure := toolkit.PrepareAsync(base, tool, map[string]any{"command": "find / -name x"}); failure == nil {
		t.Fatal("a forbidden command was not refused before detaching")
	}
}

func TestShellAsyncDefaultTimeout(t *testing.T) {
	tool := NewShellTool(true, 300*time.Millisecond)
	t.Cleanup(tool.Close)
	ctx := toolkit.WithSessionID(toolkit.WithWorkspace(context.Background(), t.TempDir()), 7)
	args := map[string]any{"command": "sleep 1; echo finished"}
	if result := toolkit.RunTool(ctx, tool, args); !result.IsError {
		t.Fatalf("foreground call ignored its timeout: %+v", result)
	}
	prepared, failure := toolkit.PrepareAsync(ctx, tool, args)
	if failure != nil {
		t.Fatal(failure.ForLLM)
	}
	if result := toolkit.RunTool(prepared, tool, args); result.IsError || !strings.Contains(result.ForLLM, "finished") {
		t.Fatalf("background call = %+v", result)
	}
}
