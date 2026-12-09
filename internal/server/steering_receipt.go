package server

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
)

// PeerSteeringReceiptRequest refers to input already persisted in the shared DB.
type PeerSteeringReceiptRequest struct {
	SourceRunID uint `json:"source_run_id" binding:"required"`
}

// SetSteeringFallbackStarter registers how this process accepts the durable
// steering receipt a draining peer's finished run left unclaimed. The
// callback must use chatrun.AcceptSteeringFallback, which loads the text
// from the receipt rather than trusting the peer.
func (s *Server) SetSteeringFallbackStarter(start func(sourceRunID, sessionID uint) error) {
	s.startSteeringFallback = start
}

func (s *Server) peerSteeringFallback(c *gin.Context) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		badRequest(c, err)
		return
	}
	var req PeerSteeringReceiptRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, err)
		return
	}
	if s.startSteeringFallback == nil {
		peerFail(c, errors.New("steering fallback is unavailable"))
		return
	}
	if err := s.startSteeringFallback(req.SourceRunID, sessionID); err != nil {
		peerFail(c, err)
		return
	}
	c.Status(http.StatusAccepted)
}
