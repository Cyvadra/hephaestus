// Package server exposes the platform over HTTP using Gin, with Swagger
// documentation generated from the handler annotations below (run
// `make swagger` to regenerate).
package server

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/Cyvadra/hephaestus/internal/auth"
	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/command"
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/project"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/subagent"
	"github.com/Cyvadra/hephaestus/internal/upload"
	"github.com/gin-gonic/gin"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
)

// Server exposes Hephaestus sessions, chat turns, and workflow/job runs over HTTP.
type Server struct {
	engine     *gin.Engine
	auth       *auth.Service
	registries *registry.Store
	sessions   *session.Service
	pipeline   *chat.Pipeline
	commands   *command.Service
	projects   *project.Service
	uploads    *upload.Processor
	configs    *registry.Service
	workflows  workflowRunner
	jobs       jobRunner
	chatRuns   *chatrun.Service
	subagents  subagentRunner
	toolTasks  toolTaskService
	goals      command.Goals
	// streamDoneGrace keeps a workflow-run SSE connection open after the
	// done event so the client can close its EventSource instead of the
	// browser auto-reconnecting. Zero disables the grace (tests).
	streamDoneGrace time.Duration
	// secureCookies issues session cookies with the Secure attribute even
	// when this process serves plain HTTP, for deployments that terminate
	// HTTPS in a reverse proxy.
	secureCookies bool
	// version is reported by the health endpoint.
	version string
	// owners locates the process executing a run; nil serves everything
	// locally.
	owners runOwners
	// peerToken authenticates calls to /internal/peer; empty rejects them.
	peerToken        string
	peerInteractions *interaction.Manager
	// startSteeringFallback accepts a durable steering receipt a draining
	// peer handed over; nil rejects such handovers.
	startSteeringFallback func(sourceRunID, sessionID uint) error

	// publicMu guards the public server and listener, which StopPublic
	// closes while the control listener keeps serving.
	publicMu       sync.Mutex
	public         *http.Server
	publicListener net.Listener
}

// SetSecureCookies forces the Secure attribute on session cookies. Use it
// when HTTPS is terminated in front of Hephaestus, where the request this
// process sees is plain HTTP and cannot be detected as secure.
func (s *Server) SetSecureCookies(secure bool) { s.secureCookies = secure }

// SetToolTasks registers the background tool call service before serving.
func (s *Server) SetToolTasks(tasks toolTaskService) { s.toolTasks = tasks }

// SetVersion records the build version reported by GET /healthz.
func (s *Server) SetVersion(version string) { s.version = version }

// cookieSecure reports whether session cookies should carry the Secure
// attribute: either this connection is TLS, or a proxy terminated it.
func (s *Server) cookieSecure(c *gin.Context) bool {
	return s.secureCookies || c.Request.TLS != nil
}

// New builds the Gin engine and registers every route.
func New(authService *auth.Service, registries *registry.Store, sessions *session.Service, pipeline *chat.Pipeline, commands *command.Service, projects *project.Service, uploads *upload.Processor, configs *registry.Service, workflows workflowRunner, jobs jobRunner, chatRuns *chatrun.Service, subagents subagentRunner) *Server {
	s := &Server{
		engine:          gin.Default(),
		auth:            authService,
		registries:      registries,
		sessions:        sessions,
		pipeline:        pipeline,
		commands:        commands,
		projects:        projects,
		uploads:         uploads,
		configs:         configs,
		workflows:       workflows,
		jobs:            jobs,
		chatRuns:        chatRuns,
		subagents:       subagents,
		streamDoneGrace: 3 * time.Second,
	}

	// Requests that touch a live run's in-memory state are proxied to the
	// process executing it while an older process drains after a deploy.
	bySession := s.forwardTo(s.ownerBySessionRun)

	s.engine.GET("/healthz", s.health)
	s.registerPeerRoutes()

	public := s.engine.Group("/api/v1")
	public.POST("/auth/login", s.login)

	api := s.engine.Group("/api/v1")
	api.Use(s.requireAuthentication)
	api.GET("/auth/session", s.authSession)
	api.POST("/auth/logout", s.logout)
	api.GET("/sessions", s.listSessions)
	api.GET("/search/sessions", s.searchSessions)
	api.GET("/search/messages", s.searchMessages)
	api.POST("/sessions", s.createSession)
	api.PATCH("/sessions/:id", s.updateSession)
	api.DELETE("/sessions/:id", s.deleteSession)
	api.GET("/sessions/:id/history", bySession, s.getHistory)
	api.POST("/sessions/:id/btw", bySession, s.sideQuestion)
	api.GET("/sessions/:id/chat-run", s.getActiveChatRun)
	api.GET("/sessions/:id/chat-run/steering", bySession, s.getSteering)
	api.PUT("/sessions/:id/chat-run/steering", bySession, s.putSteering)
	api.DELETE("/sessions/:id/chat-run/steering", bySession, s.cancelSteering)
	api.POST("/sessions/:id/chat-runs", bySession, s.startChatRun)
	api.POST("/sessions/:id/chat-runs/cancel", bySession, s.cancelActiveChatRun)
	api.GET("/sessions/:id/attachments/:attachmentID/download", s.downloadAttachment)
	api.POST("/sessions/:id/messages", bySession, s.sendMessage)
	api.POST("/sessions/:id/interactions/:requestID/responses", bySession, s.respondToQuestions)
	api.POST("/sessions/:id/messages/:messageID/fork", s.forkSessionAtMessage)
	api.POST("/sessions/:id/messages/:messageID/edit", s.editAssistantMessage)
	api.POST("/sessions/:id/messages/:messageID/summarize", bySession, s.summarizeAtMessage)
	api.GET("/sessions/:id/goal", s.getGoal)
	api.DELETE("/sessions/:id/goal", s.clearGoal)
	api.POST("/sessions/:id/regenerate", bySession, s.regenerate)
	api.GET("/chat-runs/:id", s.getChatRun)
	api.GET("/chat-runs/:id/stream", s.forwardTo(s.ownerByID(chatRunModel)), s.streamChatRun)
	api.POST("/chat-runs/:id/cancel", s.forwardTo(s.ownerByID(chatRunModel)), s.cancelChatRun)
	api.GET("/sessions/:id/tool-tasks", s.listToolTasks)
	api.POST("/sessions/:id/tool-tasks/:taskID/cancel", s.cancelToolTask)
	api.GET("/sessions/:id/subagent-runs", s.listSubagentRuns)
	api.GET("/subagent-runs/:id", s.getSubagentRun)
	api.POST("/subagent-runs/:id/cancel", s.forwardTo(s.ownerByID(subagentRunModel)), s.cancelSubagentRun)
	api.GET("/commands/help", s.commandHelp)
	api.GET("/concierges", s.listConcierges)
	api.GET("/projects", s.listProjects)
	api.POST("/projects", s.createProject)
	api.DELETE("/projects/:name", s.deleteProject)
	api.GET("/configurations/catalog", s.configurationCatalog)
	api.POST("/configurations/complete", s.completeConfiguration)
	api.POST("/configurations/jobs/trigger", s.generateJobTrigger)
	api.GET("/configurations/:kind", s.listConfigurations)
	api.POST("/configurations/:kind", s.createConfiguration)
	api.GET("/configurations/:kind/:name", s.getConfiguration)
	api.PUT("/configurations/:kind/:name", s.replaceConfiguration)
	api.DELETE("/configurations/:kind/:name", s.deleteConfiguration)
	api.POST("/workflows/:name/runs", s.startWorkflowRun)
	api.GET("/workflow-runs", s.listWorkflowRuns)
	api.GET("/workflow-runs/:id", s.getWorkflowRun)
	api.GET("/workflow-runs/:id/stream", s.forwardTo(s.ownerByID(workflowRunModel)), s.streamWorkflowRun)
	api.POST("/workflow-runs/:id/cancel", s.forwardTo(s.ownerByID(workflowRunModel)), s.cancelWorkflowRun)
	api.GET("/job-runs", s.listJobRuns)
	api.GET("/job-runs/:id", s.getJobRun)
	api.POST("/job-runs/:id/cancel", s.forwardTo(s.ownerByID(jobRunModel)), s.cancelJobRun)

	s.engine.GET("/swagger/*any", s.requireAuthentication, ginSwagger.WrapHandler(swaggerFiles.Handler))

	return s
}

// health reports process liveness and build version.
//
//	@Summary		Health check
//	@Description	Reports process liveness, build version, and process id. This endpoint is public and touches no database.
//	@Tags			meta
//	@Produce		json
//	@Success		200	{object}	map[string]string
//	@Router			/healthz [get]
func (s *Server) health(c *gin.Context) {
	version := s.version
	if version == "" {
		version = "dev"
	}
	// pid lets scripts/deploy.sh tell the new process from the old one while
	// both share the listen address.
	c.JSON(http.StatusOK, gin.H{"status": "ok", "version": version, "pid": strconv.Itoa(os.Getpid())})
}

var _ subagentRunner = (*subagent.Service)(nil)

// Run listens on addr and serves until ctx is canceled.
func (s *Server) Run(ctx context.Context, addr string) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.Serve(ctx, listener, nil)
}

// Serve serves the public listener and, when non-nil, the control listener
// until ctx is canceled, then drains in-flight requests. Peers forward
// requests for runs this process owns to the control listener, which keeps
// serving after StopPublic hands the public address to a newer process.
func (s *Server) Serve(ctx context.Context, public, control net.Listener) error {
	newServer := func() *http.Server {
		return &http.Server{
			Handler:           s.engine,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       2 * time.Minute,
		}
	}
	servers := []*http.Server{newServer()}
	listeners := []net.Listener{public}
	if control != nil {
		servers = append(servers, newServer())
		listeners = append(listeners, control)
	}
	s.publicMu.Lock()
	s.public, s.publicListener = servers[0], public
	s.publicMu.Unlock()

	serveErr := make(chan error, len(servers))
	for index := range servers {
		go func() { serveErr <- servers[index].Serve(listeners[index]) }()
	}

	for {
		select {
		case err := <-serveErr:
			// StopPublic closes the public listener on purpose; keep serving
			// the control listener and open connections until ctx ends.
			if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
				continue
			}
			return err
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var joined error
			for _, server := range servers {
				joined = errors.Join(joined, server.Shutdown(shutdownCtx))
			}
			return joined
		}
	}
}

// StopPublic stops accepting connections on the public listener and stops
// reusing keep-alive connections, so a frontend proxy's next request lands
// on the newer process sharing the address. Open requests, including live
// streams, keep running.
func (s *Server) StopPublic() {
	s.publicMu.Lock()
	defer s.publicMu.Unlock()
	if s.public == nil {
		return
	}
	s.public.SetKeepAlivesEnabled(false)
	if err := s.publicListener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Printf("server: close public listener: %v", err)
	}
}
