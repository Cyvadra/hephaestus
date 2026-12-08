package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/command"
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/steering"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/upload"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type startChatRunRequest struct {
	Kind      store.ChatRunKind  `json:"kind"`
	Text      string             `json:"text"`
	MessageID *uint              `json:"message_id"`
	Options   sendMessageRequest `json:"options"`
}

type chatRunResponse struct {
	ID             uint                `json:"id"`
	SessionID      uint                `json:"session_id"`
	ProjectID      uint                `json:"project_id"`
	Kind           store.ChatRunKind   `json:"kind"`
	Status         store.ChatRunStatus `json:"status"`
	InputMessageID *uint               `json:"input_message_id,omitempty"`
	FinalMessageID *uint               `json:"final_message_id,omitempty"`
	Error          string              `json:"error,omitempty"`
	StartedAt      *time.Time          `json:"started_at,omitempty"`
	FinishedAt     *time.Time          `json:"finished_at,omitempty"`
}

type chatRunDone struct {
	Status   store.ChatRunStatus `json:"status"`
	Error    string              `json:"error,omitempty"`
	Response sendMessageResponse `json:"response"`
}

type questionResponseRequest struct {
	Answers []interaction.Answer `json:"answers"`
}

type steeringRequest struct {
	Text string        `json:"text"`
	Mode steering.Mode `json:"mode"`
}

type steeringResponse struct {
	Status string        `json:"status"`
	RunID  uint          `json:"run_id"`
	Text   string        `json:"text,omitempty"`
	Mode   steering.Mode `json:"mode,omitempty"`
}

func newChatRunResponse(run *store.ChatRun) chatRunResponse {
	return chatRunResponse{
		ID: run.ID, SessionID: run.SessionID, ProjectID: run.ProjectID,
		Kind: run.Kind, Status: run.Status, InputMessageID: run.InputMessageID, FinalMessageID: run.FinalMessageID,
		Error: publicRunError(run), StartedAt: run.StartedAt, FinishedAt: run.FinishedAt,
	}
}

func publicRunError(run *store.ChatRun) string {
	switch run.Status {
	case store.ChatRunSucceeded:
		return ""
	case store.ChatRunCancelled:
		return "stopped"
	case store.ChatRunInterrupted:
		return "chat generation interrupted"
	default:
		return "server error: " + run.Error + " " + string(run.Status)
	}
}

// startChatRun begins a durable chat turn and returns immediately. The run
// remains active after this request and any later SSE subscriptions close.
func (s *Server) startChatRun(c *gin.Context) {
	var req startChatRunRequest
	if strings.HasPrefix(c.GetHeader("Content-Type"), "multipart/form-data") {
		req.Kind = store.ChatRunMessage
	} else if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, err)
		return
	} else if req.Kind == "" {
		req.Kind = store.ChatRunMessage
	}

	var (
		sessionID uint
		sess      *store.Session
		err       error
	)
	var execute chatrun.Execute
	var request map[string]any
	var uploadResult *upload.Result
	started := false
	defer func() {
		if !started {
			rollbackUpload(uploadResult)
		}
	}()
	switch req.Kind {
	case store.ChatRunMessage:
		var prepared bool
		if strings.HasPrefix(c.GetHeader("Content-Type"), "multipart/form-data") {
			sessionID, req.Options, uploadResult, prepared, request = s.prepareMessageRun(c)
		} else {
			sessionID, req.Options, _, prepared, request = s.prepareMessageRunFromRequest(c, req.Text, req.Options)
		}
		if !prepared {
			return
		}
	case store.ChatRunRegenerate:
		if err := validateGenerationOptions(&req.Options); err != nil {
			badRequest(c, err)
			return
		}
		if err := validateBranchSelection(req.Options); err != nil {
			badRequest(c, err)
			return
		}
		sessionID, err = parseSessionID(c)
		if err != nil {
			badRequest(c, err)
			return
		}
		request = map[string]any{"message_id": req.MessageID, "options": req.Options}
		execute = func(ctx context.Context, onDelta func(chat.StreamEvent)) (*chatrun.Result, error) {
			result, err := s.pipeline.Regenerate(ctx, sessionID, req.Options.turnOptions(onDelta))
			return turnRunResult(result, nil), err
		}
	case store.ChatRunContinue:
		sessionID, err = parseSessionID(c)
		if err != nil {
			badRequest(c, err)
			return
		}
		if req.MessageID == nil || *req.MessageID == 0 {
			badRequestf(c, "message_id is required")
			return
		}
		request = map[string]any{"message_id": req.MessageID, "options": req.Options}
		execute = func(ctx context.Context, onDelta func(chat.StreamEvent)) (*chatrun.Result, error) {
			result, err := s.pipeline.Continue(ctx, sessionID, *req.MessageID, chat.TurnOptions{OnDelta: onDelta})
			return turnRunResult(result, nil), err
		}
	default:
		badRequestf(c, "kind must be message, regenerate, or continue")
		return
	}
	sess, err = s.sessions.Get(sessionID)
	if err != nil {
		notFound(c, "session not found")
		return
	}

	var run *store.ChatRun
	if req.Kind == store.ChatRunMessage {
		opts := turnOptions(req.Options, uploadResult, nil)
		run, err = s.chatRuns.StartAccepted(sessionID, sess.ProjectID, req.Kind, request, func(tx *gorm.DB, run *store.ChatRun) error {
			input, acceptErr := s.sessions.AcceptMessageTx(tx, sessionID, sess.ProjectID, req.Options.Text, opts.UploadAttachments, opts.ExpectedLeaf, opts.SelectedLeaf, opts.SelectRoot)
			if acceptErr != nil {
				return acceptErr
			}
			run.InputMessageID = &input.ID
			opts.AcceptedInputMessageID = &input.ID
			return nil
		}, func(ctx context.Context, onDelta func(chat.StreamEvent)) (*chatrun.Result, error) {
			opts.OnDelta = onDelta
			result, runErr := s.pipeline.Run(ctx, sessionID, req.Options.Text, opts)
			return turnRunResult(result, uploadResult), runErr
		})
	} else {
		run, err = s.chatRuns.Start(sessionID, sess.ProjectID, req.Kind, request, execute)
	}
	switch {
	case errors.Is(err, session.ErrStaleActiveLeaf), errors.Is(err, session.ErrInvalidParent):
		c.JSON(http.StatusConflict, errorResponse{Error: err.Error()})
	case errors.Is(err, chatrun.ErrRunActive):
		c.JSON(http.StatusConflict, errorResponse{Error: "a chat generation is already running for this session"})
	case err != nil:
		internalError(c, err)
	default:
		started = true
		commitUpload(uploadResult)
		c.JSON(http.StatusAccepted, newChatRunResponse(run))
	}
}

func (s *Server) getActiveChatRun(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	run, err := s.chatRuns.ActiveForSession(sessionID)
	if errors.Is(err, chatrun.ErrRunNotFound) {
		notFound(c, "no active chat run")
		return
	}
	if err != nil {
		internalError(c, err)
		return
	}
	c.JSON(http.StatusOK, newChatRunResponse(run))
}

func (s *Server) getSteering(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	pending, ok, err := s.chatRuns.GetSteering(sessionID)
	if errors.Is(err, chatrun.ErrRunNotFound) {
		notFound(c, "no active chat run")
		return
	}
	if err != nil {
		internalError(c, err)
		return
	}
	if !ok {
		c.Status(http.StatusNoContent)
		return
	}
	c.JSON(http.StatusOK, steeringResponse{Status: "queued", RunID: pending.RunID, Text: pending.Text, Mode: pending.Mode})
}

func (s *Server) putSteering(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	var req steeringRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, err)
		return
	}
	req.Text = strings.TrimSpace(req.Text)
	if req.Mode == "" {
		req.Mode = steering.ModeNormal
	}
	outcome, runID, err := s.chatRuns.PutSteering(sessionID, req.Text, req.Mode)
	if err != nil {
		if errors.Is(err, chatrun.ErrRunNotFound) {
			notFound(c, "no active chat run")
			return
		}
		if errors.Is(err, chatrun.ErrRunFinished) || strings.Contains(err.Error(), "already claimed") {
			c.JSON(http.StatusConflict, errorResponse{Error: err.Error()})
			return
		}
		badRequest(c, err)
		return
	}
	c.JSON(http.StatusOK, steeringResponse{Status: string(outcome), RunID: runID, Text: req.Text, Mode: req.Mode})
}

func (s *Server) cancelSteering(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	cancelled, err := s.chatRuns.CancelSteering(sessionID)
	if errors.Is(err, chatrun.ErrRunNotFound) {
		notFound(c, "no active chat run")
		return
	}
	if err != nil {
		internalError(c, err)
		return
	}
	if !cancelled {
		c.JSON(http.StatusConflict, errorResponse{Error: "no replaceable steering is pending"})
		return
	}
	c.JSON(http.StatusOK, steeringResponse{Status: "cancelled"})
}

func (s *Server) getChatRun(c *gin.Context) {
	runID, err := parseUintParam(c, "id", "chat run id")
	if err != nil {
		badRequest(c, err)
		return
	}
	run, err := s.chatRuns.Get(runID)
	if errors.Is(err, chatrun.ErrRunNotFound) {
		notFound(c, err.Error())
		return
	}
	if err != nil {
		internalError(c, err)
		return
	}
	c.JSON(http.StatusOK, newChatRunResponse(run))
}

func (s *Server) cancelChatRun(c *gin.Context) {
	runID, err := parseUintParam(c, "id", "chat run id")
	if err != nil {
		badRequest(c, err)
		return
	}
	err = s.chatRuns.Cancel(runID)
	switch {
	case errors.Is(err, chatrun.ErrRunNotFound):
		notFound(c, err.Error())
	case errors.Is(err, chatrun.ErrRunFinished):
		c.JSON(http.StatusConflict, errorResponse{Error: err.Error()})
	case err != nil:
		internalError(c, err)
	default:
		c.JSON(http.StatusAccepted, gin.H{"status": "cancelling"})
	}
}

func (s *Server) cancelActiveChatRun(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	err = s.chatRuns.CancelSession(sessionID)
	switch {
	case errors.Is(err, chatrun.ErrRunNotFound):
		notFound(c, "no active chat run")
	case errors.Is(err, chatrun.ErrRunFinished):
		c.JSON(http.StatusConflict, errorResponse{Error: err.Error()})
	case err != nil:
		internalError(c, err)
	default:
		c.JSON(http.StatusAccepted, gin.H{"status": "cancelling"})
	}
}

func (s *Server) streamChatRun(c *gin.Context) {
	runID, err := parseUintParam(c, "id", "chat run id")
	if err != nil {
		badRequest(c, err)
		return
	}
	run, events, sub, err := s.chatRuns.Subscribe(runID)
	if errors.Is(err, chatrun.ErrRunNotFound) {
		notFound(c, err.Error())
		return
	}
	if err != nil {
		internalError(c, err)
		return
	}
	defer sub.Close()

	emit := beginSSE(c)
	emit("snapshot", newChatRunResponse(run))
	for index, event := range events {
		// Interactive requests block generation. If replay contains a later
		// event, this request was already resolved and must not be shown again.
		if (event.Type == interaction.EventAskPermission || event.Type == interaction.EventAskQuestions) && index != len(events)-1 {
			continue
		}
		emit(event.Type, json.RawMessage(event.Payload))
	}
	if run.Status.IsTerminal() {
		emitRunDone(emit, run)
		return
	}
	for {
		select {
		case <-c.Request.Context().Done():
			return
		case event, ok := <-sub.Events:
			if !ok {
				return
			}
			if event.Type == "done" {
				if event.Run != nil {
					emitRunDone(emit, event.Run)
				}
				return
			}
			emit(event.Type, json.RawMessage(event.Payload))
		}
	}
}

func (s *Server) respondToQuestions(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	requestID, err := parseUintParam(c, "requestID", "interaction request id")
	if err != nil || requestID == 0 {
		badRequestf(c, "invalid interaction request id")
		return
	}
	var request questionResponseRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		badRequest(c, err)
		return
	}
	err = s.pipeline.RespondQuestions(sessionID, uint64(requestID), request.Answers)
	switch {
	case err == nil:
		c.Status(http.StatusNoContent)
	case errors.Is(err, interaction.ErrNoPending), errors.Is(err, interaction.ErrRequestMismatch):
		c.JSON(http.StatusConflict, errorResponse{Error: err.Error()})
	case errors.Is(err, interaction.ErrInvalidResponse):
		badRequest(c, err)
	default:
		internalError(c, err)
	}
}

func (s *Server) prepareMessageRun(c *gin.Context) (uint, sendMessageRequest, *upload.Result, bool, map[string]any) {
	sessionID, req, uploadResult, ok := s.prepareMessage(c)
	if !ok {
		return 0, sendMessageRequest{}, nil, false, nil
	}
	return sessionID, req, uploadResult, true, map[string]any{"text": req.Text, "options": req}
}

func (s *Server) prepareMessageRunFromRequest(c *gin.Context, text string, req sendMessageRequest) (uint, sendMessageRequest, *upload.Result, bool, map[string]any) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return 0, sendMessageRequest{}, nil, false, nil
	}
	if !validateMessageRequest(c, &req, text) {
		return 0, sendMessageRequest{}, nil, false, nil
	}
	if command.IsCommand(text) {
		result, err := s.commands.ExecuteResultContext(c.Request.Context(), sessionID, text)
		if err != nil {
			badRequest(c, err)
		} else if result.Edit == nil {
			c.JSON(http.StatusOK, sendMessageResponse{CommandResponse: result.Response, SessionTarget: result.SessionTarget, ReplayedMessages: result.ReplayedMessages})
		} else {
			req.Text = result.Edit.Text
			req.ActiveLeafMessageID = result.Edit.ParentLeafID
			req.SelectRoot = result.Edit.ParentLeafID == nil
			return sessionID, req, nil, true, map[string]any{"text": req.Text, "options": req}
		}
		return 0, sendMessageRequest{}, nil, false, nil
	}
	req.Text = text
	return sessionID, req, nil, true, map[string]any{"text": req.Text, "options": req}
}

func turnRunResult(result *chat.TurnResult, uploadResult *upload.Result) *chatrun.Result {
	if result == nil {
		return nil
	}
	response := sendMessageResponse{
		Message:            result.Message,
		Metadata:           mergeMetadata(result.Metadata, uploadResult),
		BranchNotActivated: result.Metadata["stale_active_leaf"] == true,
	}
	var finalMessageID *uint
	if result.Message != nil {
		finalMessageID = &result.Message.ID
	}
	return &chatrun.Result{FinalMessageID: finalMessageID, Response: response}
}

func emitRunDone(emit func(string, any), run *store.ChatRun) {
	done := chatRunDone{Status: run.Status, Error: publicRunError(run)}
	if len(run.Result) == 0 {
		emit("done", done)
		return
	}
	var response sendMessageResponse
	if err := json.Unmarshal(run.Result, &response); err != nil {
		emit("error", "invalid chat run result")
		return
	}
	done.Response = response
	emit("done", done)
}

// commandHelp serves the static slash-command listing; it needs no session,
// so the web composer can show it in a new chat or while a turn streams.
func (s *Server) commandHelp(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"help": command.HelpText()})
}
