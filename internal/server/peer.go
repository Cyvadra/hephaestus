package server

import (
	"crypto/subtle"
	"errors"
	"net/http"

	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/steering"
	"github.com/gin-gonic/gin"
)

// PeerTokenHeader carries the target instance's control token on
// process-to-process calls under /internal/peer.
const PeerTokenHeader = "X-Hephaestus-Peer-Token"

// Peer error codes let the calling process map a peer's failure back to
// the chatrun sentinel its own callers expect.
const (
	PeerErrNotFound = "not_found"
	PeerErrFinished = "finished"
	PeerErrOther    = "error"
)

// PeerError is the body of a failed peer call.
type PeerError struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// PeerSteeringRequest is the body of the peer steering and steering
// fallback calls.
type PeerSteeringRequest struct {
	Text string        `json:"text"`
	Mode steering.Mode `json:"mode,omitempty"`
}

// PeerSteeringResponse answers a peer PUT steering call.
type PeerSteeringResponse struct {
	Outcome steering.Outcome `json:"outcome"`
	RunID   uint             `json:"run_id"`
}

// PeerCancelSteeringResponse answers a peer DELETE steering call.
type PeerCancelSteeringResponse struct {
	Cancelled bool `json:"cancelled"`
}

// SetPeerToken enables the /internal/peer endpoints, which other API
// processes call on behalf of external channels (which have no user
// session) to reach in-memory state of runs this process owns. Without a
// token every peer call is rejected.
func (s *Server) SetPeerToken(token string) { s.peerToken = token }

// SetSteeringFallbackStarter registers how this process starts the turn
// for steering a draining peer's finished run left unclaimed.
func (s *Server) SetSteeringFallbackStarter(start func(sessionID uint, text string) error) {
	s.startSteeringFallback = start
}

func (s *Server) registerPeerRoutes() {
	peer := s.engine.Group("/internal/peer", s.requirePeer)
	peer.POST("/sessions/:id/chat-run/cancel", s.peerCancelSession)
	peer.PUT("/sessions/:id/chat-run/steering", s.peerPutSteering)
	peer.DELETE("/sessions/:id/chat-run/steering", s.peerCancelSteering)
	peer.POST("/sessions/:id/steering-fallback", s.peerSteeringFallback)
}

func (s *Server) requirePeer(c *gin.Context) {
	token := c.GetHeader(PeerTokenHeader)
	if s.peerToken == "" || subtle.ConstantTimeCompare([]byte(token), []byte(s.peerToken)) != 1 {
		c.AbortWithStatusJSON(http.StatusUnauthorized, PeerError{Error: "peer authentication required", Code: PeerErrOther})
		return
	}
	c.Next()
}

func peerFail(c *gin.Context, err error) {
	switch {
	case errors.Is(err, chatrun.ErrRunNotFound):
		c.JSON(http.StatusNotFound, PeerError{Error: err.Error(), Code: PeerErrNotFound})
	case errors.Is(err, chatrun.ErrRunFinished):
		c.JSON(http.StatusConflict, PeerError{Error: err.Error(), Code: PeerErrFinished})
	default:
		c.JSON(http.StatusInternalServerError, PeerError{Error: err.Error(), Code: PeerErrOther})
	}
}

func (s *Server) peerCancelSession(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	if err := s.chatRuns.CancelSession(sessionID); err != nil {
		peerFail(c, err)
		return
	}
	c.Status(http.StatusAccepted)
}

func (s *Server) peerPutSteering(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	var req PeerSteeringRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, err)
		return
	}
	outcome, runID, err := s.chatRuns.PutSteering(sessionID, req.Text, req.Mode)
	if err != nil {
		peerFail(c, err)
		return
	}
	c.JSON(http.StatusOK, PeerSteeringResponse{Outcome: outcome, RunID: runID})
}

func (s *Server) peerCancelSteering(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	cancelled, err := s.chatRuns.CancelSteering(sessionID)
	if err != nil {
		peerFail(c, err)
		return
	}
	c.JSON(http.StatusOK, PeerCancelSteeringResponse{Cancelled: cancelled})
}

func (s *Server) peerSteeringFallback(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	var req PeerSteeringRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, err)
		return
	}
	if s.startSteeringFallback == nil {
		peerFail(c, errors.New("steering fallback is unavailable"))
		return
	}
	if err := s.startSteeringFallback(sessionID, req.Text); err != nil {
		peerFail(c, err)
		return
	}
	c.Status(http.StatusAccepted)
}
