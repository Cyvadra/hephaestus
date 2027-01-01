package server

import (
	"errors"
	"net/http"
	"time"

	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/tooltask"
	"github.com/gin-gonic/gin"
)

type toolTaskService interface {
	List(sessionID uint) ([]store.ToolTask, error)
	Stop(sessionID, taskID uint) error
}

type toolTaskResponse struct {
	ID         uint                 `json:"id"`
	Tool       string               `json:"tool"`
	Arguments  string               `json:"arguments"`
	Status     store.ToolTaskStatus `json:"status"`
	Detail     string               `json:"detail,omitempty"`
	StartedAt  time.Time            `json:"started_at"`
	FinishedAt *time.Time           `json:"finished_at,omitempty"`
}

// listToolTasks godoc
//
//	@Summary		List a session's newest background tool calls
//	@Tags			tool-tasks
//	@Produce		json
//	@Param			id path int true "Session ID"
//	@Success		200 {array} toolTaskResponse
//	@Failure		400 {object} errorResponse
//	@Security		SessionCookie
//	@Router			/sessions/{id}/tool-tasks [get]
func (s *Server) listToolTasks(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	tasks, err := s.toolTasks.List(sessionID)
	if err != nil {
		internalError(c, err)
		return
	}
	response := make([]toolTaskResponse, len(tasks))
	for i, task := range tasks {
		response[i] = toolTaskResponse{ID: task.ID, Tool: task.Tool, Arguments: task.Arguments, Status: task.Status, Detail: task.Detail, StartedAt: task.StartedAt, FinishedAt: task.FinishedAt}
	}
	c.JSON(http.StatusOK, response)
}

// cancelToolTask godoc
//
//	@Summary		Stop a background tool call
//	@Description	The task ends once its tool has returned. The session learns of it in its next turn.
//	@Tags			tool-tasks
//	@Produce		json
//	@Param			id path int true "Session ID"
//	@Param			taskID path int true "Task ID"
//	@Success		202 {object} map[string]string
//	@Failure		404 {object} errorResponse
//	@Failure		409 {object} errorResponse
//	@Security		SessionCookie
//	@Router			/sessions/{id}/tool-tasks/{taskID}/cancel [post]
func (s *Server) cancelToolTask(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	taskID, err := parseUintParam(c, "taskID", "task id")
	if err != nil {
		badRequest(c, err)
		return
	}
	err = s.toolTasks.Stop(sessionID, taskID)
	switch {
	case errors.Is(err, tooltask.ErrNotFound):
		notFound(c, err.Error())
	case errors.Is(err, tooltask.ErrFinished):
		c.JSON(http.StatusConflict, errorResponse{Error: err.Error()})
	case err != nil:
		internalError(c, err)
	default:
		c.JSON(http.StatusAccepted, gin.H{"status": "cancelling"})
	}
}
