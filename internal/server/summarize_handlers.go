package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/command"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/transform"
	"github.com/gin-gonic/gin"
)

type summarizeRequest struct {
	Direction           chat.SummarizeDirection `json:"direction" binding:"required"`
	ActiveLeafMessageID *uint                   `json:"active_leaf_message_id"`
}

// historySummary describes one condensed span. A zero FirstMessageID means it
// begins at the start of the branch.
type historySummary struct {
	FirstMessageID uint   `json:"first_message_id"`
	LastMessageID  uint   `json:"last_message_id"`
	Content        string `json:"content"`
}

// historySummaries lists the summaries that apply to the branch ending at leaf.
func (s *Server) historySummaries(sess store.Session, leaf *uint) ([]historySummary, error) {
	path, err := s.sessions.PathAtLeaf(sess, leaf)
	if err != nil {
		return nil, err
	}
	row, err := s.sessions.ResolveCompressionReadOnly(sess, path)
	if err != nil || row == nil {
		return []historySummary{}, err
	}
	segments, err := row.Segments()
	if err != nil {
		return nil, err
	}
	out := make([]historySummary, 0, len(segments))
	for _, segment := range segments {
		var messages []transform.Message
		if err := json.Unmarshal(segment.Messages, &messages); err != nil {
			return nil, err
		}
		contents := make([]string, len(messages))
		for i, m := range messages {
			contents[i] = transform.CheckpointText(m.Content)
		}
		out = append(out, historySummary{FirstMessageID: segment.FirstMessageID, LastMessageID: segment.LastMessageID, Content: strings.Join(contents, "\n\n")})
	}
	return out, nil
}

// summarizeAtMessage godoc
//
//	@Summary		Summarize one side of a user message
//	@Description	Starts a run that condenses part of the branch for the model. "up_to" creates a session that ends just before the selected user message, with its history condensed, and leaves this one unchanged; the run's response names it in session_target. "from" condenses the message and everything after it in this session, whose transcript is kept.
//	@Tags			sessions
//	@Accept			json
//	@Produce		json
//	@Param			id			path		int					true	"Session ID"
//	@Param			messageID	path		int					true	"User message ID"
//	@Param			request		body		summarizeRequest	true	"Direction and branch"
//	@Success		202			{object}	chatRunResponse
//	@Failure		400			{object}	errorResponse
//	@Failure		404			{object}	errorResponse
//	@Failure		409			{object}	errorResponse
//	@Security		SessionCookie
//	@Router			/sessions/{id}/messages/{messageID}/summarize [post]
func (s *Server) summarizeAtMessage(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	messageID, err := parseUintParam(c, "messageID", "message id")
	if err != nil {
		badRequest(c, err)
		return
	}
	var req summarizeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, err)
		return
	}
	if !req.Direction.Valid() {
		badRequestf(c, "direction must be from or up_to")
		return
	}
	sess, err := s.sessions.Get(sessionID)
	if err != nil {
		notFound(c, "session not found")
		return
	}
	if sess.ParentSubagentRunID != nil {
		badRequestf(c, "subagent sessions cannot be summarized")
		return
	}
	leaf := req.ActiveLeafMessageID
	if leaf == nil {
		leaf = sess.ActiveLeafMessageID
	}
	path, err := s.sessions.PathAtLeaf(*sess, leaf)
	if err == nil {
		if _, ok := chat.SummarizeAnchor(path, messageID); !ok {
			err = chat.ErrSummarizeTarget
		}
	}
	if err != nil {
		c.JSON(http.StatusConflict, errorResponse{Error: err.Error()})
		return
	}

	project, err := s.projects.Get(sess.ProjectID)
	if err != nil {
		internalError(c, err)
		return
	}

	request := map[string]any{"message_id": messageID, "direction": req.Direction, "active_leaf_message_id": leaf}
	run, err := s.chatRuns.Start(sessionID, sess.ProjectID, store.ChatRunSummarize, request, func(ctx context.Context, _ func(chat.StreamEvent)) (*chatrun.Result, error) {
		result, err := s.pipeline.Summarize(ctx, sessionID, messageID, leaf, req.Direction)
		if err != nil {
			return nil, err
		}
		response := sendMessageResponse{CommandResponse: result.Message(), Summary: result.Summary}
		if result.Fork != nil {
			response.SessionTarget = &command.SessionTarget{ID: result.Fork.ID, ProjectName: project.Name}
			response.Draft = result.Draft
		}
		return &chatrun.Result{Response: response}, nil
	})
	switch {
	case errors.Is(err, chatrun.ErrRunActive):
		c.JSON(http.StatusConflict, errorResponse{Error: "a chat generation is already running for this session"})
	case err != nil:
		internalError(c, err)
	default:
		c.JSON(http.StatusAccepted, newChatRunResponse(run))
	}
}

// SetGoals installs the goal controller before serving.
func (s *Server) SetGoals(goals command.Goals) { s.goals = goals }

func (s *Server) sessionGoal(sessionID uint) (*store.SessionGoal, error) {
	if s.goals == nil {
		return nil, nil
	}
	return s.goals.Get(sessionID)
}

type goalResponse struct {
	Goal *store.SessionGoal `json:"goal"`
}

// getGoal godoc
//
//	@Summary	Get the session goal
//	@Tags		sessions
//	@Produce	json
//	@Param		id	path		int	true	"Session ID"
//	@Success	200	{object}	goalResponse
//	@Security		SessionCookie
//	@Router		/sessions/{id}/goal [get]
func (s *Server) getGoal(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	goal, err := s.sessionGoal(sessionID)
	if err != nil {
		internalError(c, err)
		return
	}
	c.JSON(http.StatusOK, goalResponse{Goal: goal})
}

// clearGoal godoc
//
//	@Summary	Clear the session goal
//	@Tags		sessions
//	@Param		id	path	int	true	"Session ID"
//	@Success	204
//	@Security		SessionCookie
//	@Router		/sessions/{id}/goal [delete]
func (s *Server) clearGoal(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	if s.goals != nil {
		if _, err := s.goals.Clear(sessionID); err != nil {
			internalError(c, err)
			return
		}
	}
	c.Status(http.StatusNoContent)
}
