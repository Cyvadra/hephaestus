package server

import (
	"errors"
	"net/http"

	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/gin-gonic/gin"
)

const (
	PeerErrInteractionNoPending       = "interaction_no_pending"
	PeerErrInteractionInvalidResponse = "interaction_invalid_response"
	PeerErrInteractionRequestMismatch = "interaction_request_mismatch"
)

type PeerInteractionRequest struct {
	Operation string               `json:"operation"`
	Approved  bool                 `json:"approved"`
	Enabled   bool                 `json:"enabled"`
	RequestID uint64               `json:"request_id"`
	Answers   []interaction.Answer `json:"answers"`
}
type PeerPendingInteraction struct {
	Request interaction.Request `json:"request"`
	Pending bool                `json:"pending"`
}

// SetPeerInteractions supplies the local manager, deliberately bypassing routing.
func (s *Server) SetPeerInteractions(m *interaction.Manager) { s.peerInteractions = m }

func (s *Server) peerPendingInteraction(c *gin.Context) {
	id, ok := s.peerInteractionSession(c)
	if !ok {
		return
	}
	req, pending := s.peerInteractions.Pending(id)
	c.JSON(http.StatusOK, PeerPendingInteraction{Request: req, Pending: pending})
}

func (s *Server) peerRespondInteraction(c *gin.Context) {
	id, ok := s.peerInteractionSession(c)
	if !ok {
		return
	}
	var req PeerInteractionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, err)
		return
	}
	var err error
	switch req.Operation {
	case "respond":
		err = s.peerInteractions.RespondPermission(id, req.RequestID, req.Approved)
	case "questions":
		err = s.peerInteractions.RespondQuestions(id, req.RequestID, req.Answers)
	case "enable":
		err = s.peerInteractions.EnableAutoApprove(id)
	case "set":
		err = s.peerInteractions.SetAutoApprove(id, req.Enabled)
	default:
		badRequest(c, errors.New("unknown interaction operation"))
		return
	}
	if err != nil {
		peerFail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) peerInteractionSession(c *gin.Context) (uint, bool) {
	id, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return 0, false
	}
	if s.peerInteractions == nil {
		peerFail(c, errors.New("interactions unavailable"))
		return 0, false
	}
	return id, true
}
