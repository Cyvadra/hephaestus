package server

import (
	"errors"
	"net/http/httputil"
	"net/url"

	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/gin-gonic/gin"
)

// forwardedHeader marks a request proxied from a peer so the owner serves it
// locally instead of forwarding it again.
const forwardedHeader = "X-Hephaestus-Forwarded"

// runOwners resolves which API process executes a run. During a deploy the
// old process keeps executing its runs while the new one serves traffic;
// cancellation, steering, interaction answers, and live streams are
// in-memory state of the owner, so requests touching them are proxied there.
type runOwners interface {
	RunOwner(model any, id uint) (string, error)
	RemoteAddr(owner string) (string, bool, error)
}

// SetRunOwners enables forwarding of run-scoped requests to the owning peer.
// Without it every request is served locally (single-process deployments
// and tests).
func (s *Server) SetRunOwners(owners runOwners) { s.owners = owners }

// ownerResolver returns the owner instance of the run a request targets, or
// "" when the request should be served locally.
type ownerResolver func(*gin.Context) (string, error)

func (s *Server) forwardTo(resolve ownerResolver) gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.owners == nil || c.GetHeader(forwardedHeader) != "" {
			return
		}
		owner, err := resolve(c)
		if err != nil || owner == "" {
			// Unparseable ids and missing runs get the handler's usual error.
			return
		}
		addr, remote, err := s.owners.RemoteAddr(owner)
		if err != nil {
			internalError(c, err)
			c.Abort()
			return
		}
		if !remote {
			return
		}
		proxy := &httputil.ReverseProxy{
			Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(&url.URL{Scheme: "http", Host: addr})
				r.Out.Host = r.In.Host
				r.Out.Header.Set(forwardedHeader, "1")
			},
			// Stream SSE events as they arrive.
			FlushInterval: -1,
		}
		proxy.ServeHTTP(c.Writer, c.Request)
		c.Abort()
	}
}

// ownerByID resolves the owner of the row with the :id path parameter.
func (s *Server) ownerByID(model any) ownerResolver {
	return func(c *gin.Context) (string, error) {
		id, err := parseUintParam(c, "id", "run id")
		if err != nil {
			return "", err
		}
		return s.owners.RunOwner(model, id)
	}
}

// ownerBySessionRun resolves the owner of the :id session's active chat run.
// A session with no active run is served locally.
func (s *Server) ownerBySessionRun(c *gin.Context) (string, error) {
	sessionID, err := parseSessionID(c)
	if err != nil {
		return "", err
	}
	run, err := s.chatRuns.ActiveForSession(sessionID)
	if errors.Is(err, chatrun.ErrRunNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return run.OwnerInstance, nil
}

var (
	chatRunModel     = &store.ChatRun{}
	subagentRunModel = &store.SubagentRun{}
	workflowRunModel = &store.WorkflowRun{}
	jobRunModel      = &store.JobRun{}
)
