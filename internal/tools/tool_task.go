package tools

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolevent"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
	"github.com/Cyvadra/hephaestus/internal/tooltask"
	"github.com/Cyvadra/hephaestus/internal/transform"
)

const (
	defaultToolTaskWait = 300 * time.Second
	// maxToolTaskWait caps a wait call's timeout_seconds.
	maxToolTaskWait        = 3 * time.Hour
	maxToolTaskResultBytes = 64 << 10
	// toolTaskStopWait covers a tool's own grace period for ending a process.
	toolTaskStopWait = 15 * time.Second
)

type toolTaskService interface {
	List(sessionID uint) ([]store.ToolTask, error)
	Get(sessionID, taskID uint) (*store.ToolTask, error)
	Wait(ctx context.Context, sessionID, taskID uint, timeout time.Duration) (*store.ToolTask, error)
	Stop(sessionID, taskID uint) error
}

// ToolTaskTool inspects and controls the session's background tool calls. The
// chat pipeline offers it whenever a tool supports async, so it belongs to no
// tool group.
type ToolTaskTool struct{ service toolTaskService }

func NewToolTaskTool(service toolTaskService) *ToolTaskTool { return &ToolTaskTool{service: service} }

func (ToolTaskTool) Name() string { return "tool_task" }

func (ToolTaskTool) Description() string {
	return "Manages tool calls started in the background with async=true. Results are delivered to you automatically, so use this only to list tasks, read a task's progress or its full result, wait when this response needs the result, or stop a task."
}

func (ToolTaskTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{
		"action":          map[string]any{"type": "string", "enum": []string{"list", "status", "wait", "stop"}, "description": "list: this session's tasks. status: one task's progress or result. wait: block until the task ends or timeout_seconds passes. stop: end a running task."},
		"task_id":         map[string]any{"type": "integer", "minimum": 1, "description": "The task. Required except for list."},
		"timeout_seconds": map[string]any{"type": "integer", "minimum": 1, "description": fmt.Sprintf("Maximum seconds to wait. Default %d, at most %d. The task keeps running afterwards.", int(defaultToolTaskWait.Seconds()), int(maxToolTaskWait.Seconds()))},
	}, "required": []string{"action"}}
}

type toolTaskJSON struct {
	TaskID     uint                 `json:"task_id"`
	Tool       string               `json:"tool"`
	Status     store.ToolTaskStatus `json:"status"`
	Detail     string               `json:"detail,omitempty"`
	StartedAt  time.Time            `json:"started_at"`
	FinishedAt *time.Time           `json:"finished_at,omitempty"`
	Progress   string               `json:"progress,omitempty"`
	Result     string               `json:"result,omitempty"`
}

func newToolTaskJSON(task store.ToolTask) toolTaskJSON {
	out := toolTaskJSON{TaskID: task.ID, Tool: task.Tool, Status: task.Status, Detail: task.Detail, StartedAt: task.StartedAt, FinishedAt: task.FinishedAt}
	if task.Terminal() {
		out.Result = transform.LimitTextBytes(task.Result, maxToolTaskResultBytes)
	} else {
		out.Progress = task.Output
	}
	return out
}

func (t ToolTaskTool) Execute(ctx context.Context, args map[string]any) *toolkit.ToolResult {
	sessionID, ok := toolkit.SessionIDFromContext(ctx)
	if !ok || sessionID == 0 {
		return toolkit.ErrorResult("tool_task: no session in context")
	}
	action, _ := args["action"].(string)
	if action == "list" {
		tasks, err := t.service.List(sessionID)
		if err != nil {
			return toolkit.ErrorResult("tool_task: " + err.Error())
		}
		out := make([]toolTaskJSON, len(tasks))
		for i := range tasks {
			out[i] = newToolTaskJSON(tasks[i])
		}
		return jsonResult("tool_task", map[string]any{"tasks": out})
	}

	id, ok := args["task_id"].(float64)
	if !ok || id < 1 || id != float64(uint(id)) {
		return toolkit.ErrorResult("tool_task: task_id must be a positive integer")
	}
	taskID := uint(id)
	var task *store.ToolTask
	var err error
	switch action {
	case "status":
		task, err = t.service.Get(sessionID, taskID)
	case "wait":
		timeout := defaultToolTaskWait
		if seconds, ok := args["timeout_seconds"].(float64); ok {
			if seconds > maxToolTaskWait.Seconds() {
				return toolkit.ErrorResult(fmt.Sprintf("tool_task: timeout_seconds exceeds the limit of %d for wait", int(maxToolTaskWait.Seconds())))
			}
			timeout = time.Duration(seconds) * time.Second
		}
		task, err = t.service.Wait(ctx, sessionID, taskID, timeout)
	case "stop":
		if err = t.service.Stop(sessionID, taskID); err == nil {
			task, err = t.service.Wait(ctx, sessionID, taskID, toolTaskStopWait)
		}
	default:
		return toolkit.ErrorResult(fmt.Sprintf("tool_task: action must be one of list, status, wait, stop; got %q", action))
	}
	switch {
	case errors.Is(err, tooltask.ErrNotFound):
		return toolkit.ErrorResult(fmt.Sprintf("tool_task: task %d not found in this session", taskID))
	case errors.Is(err, tooltask.ErrFinished):
		return toolkit.ErrorResult(fmt.Sprintf("tool_task: task %d has already finished; use status to read its result", taskID))
	case err != nil:
		return toolkit.ErrorResult("tool_task: " + err.Error())
	}
	result := jsonResult("tool_task", newToolTaskJSON(*task))
	if task.NoticeID != 0 {
		result.NotificationIDs = []uint{toolevent.NotificationID(task.NoticeID)}
	}
	return result
}
