package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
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
//
//	@Summary		Start a chat run
//	@Description	Starts a durable chat turn and returns immediately; follow it at /chat-runs/{id}/stream. kind is message (default), regenerate, or continue, which requires message_id. A message may also be sent as multipart/form-data, like POST /sessions/{id}/messages, to attach files. A slash command that starts no turn is answered with 200 and its response.
//	@Tags			chat-runs
//	@Accept			json
//	@Produce		json
//	@Param			id	path	int	true	"Session ID"
//	@Param			request	body	startChatRunRequest	true	"Turn to start"
//	@Success		200	{object}	sendMessageResponse
//	@Success		202	{object}	chatRunResponse
//	@Failure		400	{object}	errorResponse
//	@Failure		404	{object}	errorResponse
//	@Failure		409	{object}	errorResponse
//	@Failure		413	{object}	errorResponse
//	@Failure		500	{object}	errorResponse
//	@Failure		503	{object}	errorResponse
//	@Security		SessionCookie
//	@Router			/sessions/{id}/chat-runs [post]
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
		run, err = s.startMessageRun(sess, req.Options, uploadResult, request)
	} else {
		run, err = s.chatRuns.Start(sessionID, sess.ProjectID, req.Kind, request, execute)
	}
	if err != nil {
		writeRunStartError(c, err)
		return
	}
	started = true
	commitUpload(uploadResult)
	c.JSON(http.StatusAccepted, newChatRunResponse(run))
}

// startMessageRun persists the user message and starts the run answering it.
func (s *Server) startMessageRun(sess *store.Session, req sendMessageRequest, uploadResult *upload.Result, request map[string]any) (*store.ChatRun, error) {
	opts, err := s.messageTurnOptions(sess.ID, req, uploadResult, nil)
	if err != nil {
		return nil, err
	}
	return s.chatRuns.StartAccepted(sess.ID, sess.ProjectID, store.ChatRunMessage, request, func(tx *gorm.DB, run *store.ChatRun) error {
		input, err := s.sessions.AcceptMessageTx(tx, sess.ID, sess.ProjectID, req.Text, opts.UploadAttachments, opts.ExpectedLeaf, opts.SelectedLeaf, opts.SelectRoot)
		if err != nil {
			return err
		}
		run.InputMessageID = &input.ID
		opts.AcceptedInputMessageID = &input.ID
		if req.accept != nil {
			return req.accept(tx)
		}
		return nil
	}, func(ctx context.Context, onDelta func(chat.StreamEvent)) (*chatrun.Result, error) {
		opts.OnDelta = onDelta
		result, err := s.pipeline.Run(ctx, sess.ID, req.Text, opts)
		return turnRunResult(result, uploadResult), err
	})
}

func writeRunStartError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, session.ErrStaleActiveLeaf), errors.Is(err, session.ErrInvalidParent):
		c.JSON(http.StatusConflict, errorResponse{Error: err.Error()})
	case errors.Is(err, chatrun.ErrRunActive):
		c.JSON(http.StatusConflict, errorResponse{Error: "a chat generation is already running for this session"})
	default:
		internalError(c, err)
	}
}

// abandonedRunWait bounds how long a disconnected request waits for its
// cancelled run. It exceeds the run service's cancel grace period.
const abandonedRunWait = 30 * time.Second

// runTurnAndWait executes one synchronous turn as a chat run, so that it
// excludes other turns of the session and its end is seen by goals. Unlike
// background runs, it is cancelled when the client disconnects. It writes the
// error response itself and then returns false.
func (s *Server) runTurnAndWait(c *gin.Context, sessionID uint, kind store.ChatRunKind, request map[string]any, turn func(context.Context, func(chat.StreamEvent)) (*chat.TurnResult, error)) (*chat.TurnResult, bool) {
	sess, err := s.sessions.Get(sessionID)
	if err != nil {
		notFound(c, "session not found")
		return nil, false
	}
	type outcome struct {
		result *chat.TurnResult
		err    error
	}
	outcomes := make(chan outcome, 1)
	run, err := s.chatRuns.Start(sessionID, sess.ProjectID, kind, request, func(ctx context.Context, onDelta func(chat.StreamEvent)) (*chatrun.Result, error) {
		result, err := turn(ctx, onDelta)
		outcomes <- outcome{result, err}
		return turnRunResult(result, nil), err
	})
	if err != nil {
		writeRunStartError(c, err)
		return nil, false
	}
	// Answer only once the run is terminal: the client may send again at once.
	finished, err := s.chatRuns.Wait(c.Request.Context(), run.ID)
	if err != nil && c.Request.Context().Err() != nil {
		if cancelErr := s.chatRuns.Cancel(run.ID); cancelErr != nil && !errors.Is(cancelErr, chatrun.ErrRunFinished) {
			log.Printf("server: cancel abandoned chat run %d: %v", run.ID, cancelErr)
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), abandonedRunWait)
		defer cancel()
		finished, err = s.chatRuns.Wait(ctx, run.ID)
	}
	if err != nil {
		internalError(c, err)
		return nil, false
	}
	select {
	case done := <-outcomes:
		if done.result != nil {
			return done.result, true
		}
		if finished.Status != store.ChatRunCancelled && done.err != nil {
			writeTurnError(c, done.err)
			return nil, false
		}
	default: // Finalized without its executor.
	}
	if finished.Status == store.ChatRunCancelled {
		c.JSON(http.StatusRequestTimeout, errorResponse{Error: "stopped"})
	} else {
		c.JSON(http.StatusInternalServerError, errorResponse{Error: publicRunError(finished)})
	}
	return nil, false
}

// sendMessageAsRun answers a synchronous request through a chat run, whose end
// triggers the goal check. The run outlives a client that disconnects.
func (s *Server) sendMessageAsRun(c *gin.Context, sessionID uint, req sendMessageRequest) {
	sess, err := s.sessions.Get(sessionID)
	if err != nil {
		notFound(c, "session not found")
		return
	}
	run, err := s.startMessageRun(sess, req, nil, map[string]any{"text": req.Text, "options": req})
	if err != nil {
		writeRunStartError(c, err)
		return
	}
	run, err = s.chatRuns.Wait(c.Request.Context(), run.ID)
	if err != nil {
		if c.Request.Context().Err() == nil {
			internalError(c, err)
		}
		return
	}
	switch run.Status {
	case store.ChatRunSucceeded:
		var response sendMessageResponse
		if len(run.Result) > 0 {
			if err := json.Unmarshal(run.Result, &response); err != nil {
				internalError(c, err)
				return
			}
		}
		c.JSON(http.StatusOK, response)
	case store.ChatRunCancelled:
		c.JSON(http.StatusRequestTimeout, errorResponse{Error: "stopped"})
	default:
		c.JSON(http.StatusInternalServerError, errorResponse{Error: publicRunError(run)})
	}
}

// getActiveChatRun godoc
//
//	@Summary		Get the active chat run
//	@Description	Returns the run in progress for a session.
//	@Tags			chat-runs
//	@Produce		json
//	@Param			id	path	int	true	"Session ID"
//	@Success		200	{object}	chatRunResponse
//	@Failure		400	{object}	errorResponse
//	@Failure		404	{object}	errorResponse
//	@Failure		500	{object}	errorResponse
//	@Security		SessionCookie
//	@Router			/sessions/{id}/chat-run [get]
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

// getSteering godoc
//
//	@Summary		Get pending steering
//	@Description	Returns the instruction waiting for the active run, or 204 when there is none.
//	@Tags			chat-runs
//	@Produce		json
//	@Param			id	path	int	true	"Session ID"
//	@Success		200	{object}	steeringResponse
//	@Success		204
//	@Failure		400	{object}	errorResponse
//	@Failure		404	{object}	errorResponse
//	@Failure		500	{object}	errorResponse
//	@Security		SessionCookie
//	@Router			/sessions/{id}/chat-run/steering [get]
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

// putSteering godoc
//
//	@Summary		Steer the active chat run
//	@Description	Queues an instruction for the active run, delivered at the next tool-call boundary. mode is normal (default) or aggressive, which skips the tool calls about to run.
//	@Tags			chat-runs
//	@Accept			json
//	@Produce		json
//	@Param			id	path	int	true	"Session ID"
//	@Param			request	body	steeringRequest	true	"Instruction"
//	@Success		200	{object}	steeringResponse
//	@Failure		400	{object}	errorResponse
//	@Failure		404	{object}	errorResponse
//	@Failure		409	{object}	errorResponse
//	@Security		SessionCookie
//	@Router			/sessions/{id}/chat-run/steering [put]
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
		if errors.Is(err, chatrun.ErrRunFinished) || errors.Is(err, chatrun.ErrNotSteerable) || strings.Contains(err.Error(), "already claimed") {
			c.JSON(http.StatusConflict, errorResponse{Error: err.Error()})
			return
		}
		badRequest(c, err)
		return
	}
	c.JSON(http.StatusOK, steeringResponse{Status: string(outcome), RunID: runID, Text: req.Text, Mode: req.Mode})
}

// cancelSteering godoc
//
//	@Summary		Withdraw pending steering
//	@Description	Withdraws an instruction that has not been delivered yet.
//	@Tags			chat-runs
//	@Produce		json
//	@Param			id	path	int	true	"Session ID"
//	@Success		200	{object}	steeringResponse
//	@Failure		400	{object}	errorResponse
//	@Failure		404	{object}	errorResponse
//	@Failure		409	{object}	errorResponse
//	@Failure		500	{object}	errorResponse
//	@Security		SessionCookie
//	@Router			/sessions/{id}/chat-run/steering [delete]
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

// getChatRun godoc
//
//	@Summary		Get a chat run
//	@Description	Returns the status of a chat run.
//	@Tags			chat-runs
//	@Produce		json
//	@Param			id	path	int	true	"Chat run ID"
//	@Success		200	{object}	chatRunResponse
//	@Failure		400	{object}	errorResponse
//	@Failure		404	{object}	errorResponse
//	@Failure		500	{object}	errorResponse
//	@Security		SessionCookie
//	@Router			/chat-runs/{id} [get]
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

// cancelChatRun godoc
//
//	@Summary		Cancel a chat run
//	@Description	Requests cancellation of an active chat run.
//	@Tags			chat-runs
//	@Produce		json
//	@Param			id	path	int	true	"Chat run ID"
//	@Success		202	{object}	map[string]string
//	@Failure		400	{object}	errorResponse
//	@Failure		404	{object}	errorResponse
//	@Failure		409	{object}	errorResponse
//	@Failure		500	{object}	errorResponse
//	@Security		SessionCookie
//	@Router			/chat-runs/{id}/cancel [post]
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

// cancelActiveChatRun godoc
//
//	@Summary		Cancel a session's active chat run
//	@Description	Requests cancellation of the run in progress for a session.
//	@Tags			chat-runs
//	@Produce		json
//	@Param			id	path	int	true	"Session ID"
//	@Success		202	{object}	map[string]string
//	@Failure		400	{object}	errorResponse
//	@Failure		404	{object}	errorResponse
//	@Failure		409	{object}	errorResponse
//	@Failure		500	{object}	errorResponse
//	@Security		SessionCookie
//	@Router			/sessions/{id}/chat-runs/cancel [post]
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

// streamChatRun godoc
//
//	@Summary		Stream a chat run
//	@Description	Streams a chat run over SSE: a snapshot event, the events recorded so far, then live ones. Ends with a "done" event when the run reaches a terminal status.
//	@Tags			chat-runs
//	@Produce		text/event-stream
//	@Param			id	path	int	true	"Chat run ID"
//	@Success		200
//	@Failure		400	{object}	errorResponse
//	@Failure		404	{object}	errorResponse
//	@Failure		500	{object}	errorResponse
//	@Security		SessionCookie
//	@Router			/chat-runs/{id}/stream [get]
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

// respondToQuestions godoc
//
//	@Summary		Answer pending questions
//	@Description	Answers the questions an active run asked through ask_questions.
//	@Tags			chat-runs
//	@Accept			json
//	@Produce		json
//	@Param			id	path	int	true	"Session ID"
//	@Param			requestID	path	int	true	"Interaction request ID"
//	@Param			request	body	questionResponseRequest	true	"Answers"
//	@Success		204
//	@Failure		400	{object}	errorResponse
//	@Failure		409	{object}	errorResponse
//	@Failure		500	{object}	errorResponse
//	@Security		SessionCookie
//	@Router			/sessions/{id}/interactions/{requestID}/responses [post]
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
		} else if result.StartText != "" {
			req.Text, req.accept = result.StartText, result.StartAccept
			return sessionID, req, nil, true, map[string]any{"text": req.Text, "options": req}
		} else if result.Edit == nil {
			c.JSON(http.StatusOK, sendMessageResponse{CommandResponse: result.Response, Summary: result.Summary, SessionTarget: result.SessionTarget, ReplayedMessages: result.ReplayedMessages})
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
//
//	@Summary		List slash commands
//	@Description	Returns the slash-command help text. It needs no session.
//	@Tags			meta
//	@Produce		json
//	@Success		200	{object}	map[string]string
//	@Security		SessionCookie
//	@Router			/commands/help [get]
func (s *Server) commandHelp(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"help": command.HelpText()})
}
