// Hephaestus: a single-user LLM<->human interaction framework.
//
//	@title			Hephaestus API
//	@version		0.4.1
//	@description	Single-user AI agent framework: sessions, chat turns, slash commands. The health check is served outside the base path, at GET /healthz, without authentication.
//	@BasePath		/api/v1
//	@securityDefinitions.apikey	SessionCookie
//	@in			header
//	@name			Cookie
//	@description	Session cookie set by POST /auth/login, sent as hephaestus_session=<token>. Browsers send it automatically; the Authorization header is not read.
package main

import (
	"context"
	"errors"
	"fmt"
	"gorm.io/gorm"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	_ "github.com/Cyvadra/hephaestus/docs/swagger"
	"github.com/Cyvadra/hephaestus/internal/agent"
	"github.com/Cyvadra/hephaestus/internal/auth"
	"github.com/Cyvadra/hephaestus/internal/bootstrap"
	channelruntime "github.com/Cyvadra/hephaestus/internal/channel"
	"github.com/Cyvadra/hephaestus/internal/chat"
	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/command"
	"github.com/Cyvadra/hephaestus/internal/goal"
	"github.com/Cyvadra/hephaestus/internal/instance"
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/job"
	"github.com/Cyvadra/hephaestus/internal/llm"
	"github.com/Cyvadra/hephaestus/internal/netproxy"
	"github.com/Cyvadra/hephaestus/internal/notify"
	"github.com/Cyvadra/hephaestus/internal/plugin"
	"github.com/Cyvadra/hephaestus/internal/plugin/builtin"
	"github.com/Cyvadra/hephaestus/internal/project"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/resume"
	"github.com/Cyvadra/hephaestus/internal/server"
	"github.com/Cyvadra/hephaestus/internal/session"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/subagent"
	"github.com/Cyvadra/hephaestus/internal/subagentexec"
	"github.com/Cyvadra/hephaestus/internal/toolevent"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
	"github.com/Cyvadra/hephaestus/internal/tools"
	"github.com/Cyvadra/hephaestus/internal/tooltask"
	"github.com/Cyvadra/hephaestus/internal/upload"
	"github.com/Cyvadra/hephaestus/internal/workflow"
	"github.com/Cyvadra/hephaestus/pkg/channels"
	channelqq "github.com/Cyvadra/hephaestus/pkg/channels/qq"
	claudecode "github.com/Cyvadra/hephaestus/pkg/claude-code"
	"github.com/Cyvadra/hephaestus/pkg/weather"
	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
)

func loadEnvironment(filename string) error {
	values, err := godotenv.Read(filename)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// Slot identity belongs to the supervisor, not application configuration.
	// Preserve even an explicitly empty supervisor value across dotenv loading.
	slot, supervisorSlot := os.LookupEnv("HEPHAESTUS_INSTANCE_SLOT")
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "HEPHAESTUS_") {
			if err := os.Unsetenv(key); err != nil {
				return err
			}
		}
	}
	for key, value := range values {
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	if supervisorSlot {
		return os.Setenv("HEPHAESTUS_INSTANCE_SLOT", slot)
	}
	return nil
}

// version is the build version, set with -ldflags at build time. It is
// reported by `hephaestus --version` and by GET /healthz.
var version = "dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		fmt.Println(version)
		return
	}
	if err := loadEnvironment(".env"); err != nil {
		log.Fatalf("dotenv: %v", err)
	}

	cfg, err := bootstrap.Load()
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	if os.Getenv(gin.EnvGinMode) == "" {
		gin.SetMode(gin.ReleaseMode)
	}
	warnIfExposed(cfg.ListenAddr, cfg.CookieSecure)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	notifier := notify.New(cfg.WeComWebhookURL)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := notifier.Shutdown(shutdownCtx); err != nil {
			log.Printf("notify shutdown: %v", err)
		}
	}()

	toolReg := toolkit.NewRegistry()

	db, err := store.Open(cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	// Peers forward requests for runs this process owns to its loopback
	// control listener; it keeps serving after a newer process takes over
	// the public address.
	controlListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatalf("control listener: %v", err)
	}
	inst, err := instance.Register(db, instance.Options{ControlAddr: controlListener.Addr().String(), Version: version, Slot: cfg.InstanceSlot})
	if err != nil {
		log.Fatalf("%v", err)
	}
	log.Printf("instance: registered %s (control %s)", inst.ID(), controlListener.Addr())
	projects, err := project.New(db, cfg.ProjectsRoot)
	if err != nil {
		log.Fatalf("project: %v", err)
	}
	if _, err := projects.EnsureDefault(); err != nil {
		log.Fatalf("project: ensure default: %v", err)
	}
	// Clients built on http.DefaultTransport (web tools, weather, webhooks,
	// QQ) follow the same proxy policy as the LLM client.
	netproxy.Install()
	llmClient := llm.NewWithLocalModel(cfg.DeepSeekAPIKey, cfg.LocalModelURL, cfg.LocalModelAPIKey).
		WithAnthropic(cfg.AnthropicURL, cfg.AnthropicAPIKey, cfg.AnthropicWorkspace, cfg.AnthropicModels).
		WithGuard(llm.GuardConfig{
			Disabled:        cfg.LLMGuardDisabled,
			MaxCharRun:      cfg.LLMGuardMaxCharRun,
			WindowBytes:     cfg.LLMGuardWindowBytes,
			MinBytes:        cfg.LLMGuardMinBytes,
			RatioPercent:    cfg.LLMGuardRatioPercent,
			MaxChannelBytes: cfg.LLMGuardMaxChannelBytes,
		}).
		WithStreamIdleTimeout(streamIdleTimeout(cfg.LLMStreamIdleTimeoutSeconds)).
		WithMaxRetries(cfg.LLMMaxRetries)
	// Tools read system settings through the store when they run; the
	// registry itself is loaded further down, once every tool is known.
	registryStore := registry.NewStore(&registry.Registry{})
	registryStore.OnPublish(func(reg *registry.Registry) { llmClient.UseProviders(reg.EnabledLLMProviders()) })
	sessions := session.New(db)
	subagentSvc := subagent.New(db)
	toolReg.Register(tools.NewChatHistorySearchTool(db, sessions))
	toolReg.Register(tools.NewChatHistoryReadTool(db, sessions))
	toolReg.Register(tools.NewCreateProjectTool(projects))
	toolReg.Register(tools.NewListProjectsTool(projects))
	toolReg.Register(tools.NewSpawnTool(db, subagentSvc))
	toolReg.Register(tools.NewForkTool(db, subagentSvc))
	toolReg.Register(tools.NewSubagentAwaitTool(subagentSvc))
	toolReg.Register(tools.NewSubagentListTool(subagentSvc))
	toolReg.Register(tools.NewSubagentStatusTool(subagentSvc))
	toolReg.Register(tools.NewSubagentSteerTool(subagentSvc))
	toolReg.Register(tools.NewSubagentStopTool(subagentSvc))
	fileAccess := tools.FileAccessConfig{AllowOutsideProject: cfg.ProjectAccessOverride}
	interactions := interaction.NewManager()
	interactions.SetStore(autoApproveStore{db})
	toolReg.Register(tools.NewAskQuestionsTool(interactions))
	webFetch, err := tools.NewWebFetchTool(tools.WebFetchConfig{
		Provider:        cfg.WebFetchProvider,
		FirecrawlAPIKey: cfg.FirecrawlAPIKey,
		DeepSeekAPIKey:  cfg.DeepSeekAPIKey,
		ChromePath:      cfg.WebFetchChromePath,
		MaxChars:        cfg.WebFetchMaxChars,
		SummaryMaxChars: cfg.WebFetchSummaryMaxChars,
		LLMClient:       llmClient,
	})
	if err != nil {
		log.Fatalf("web fetch: %v", err)
	}
	toolReg.Register(webFetch)
	webSearch := tools.NewWebSearchTool(tools.WebSearchConfig{DeepSeekAPIKey: cfg.DeepSeekAPIKey, BraveAPIKeys: cfg.WebSearchBraveAPIKeys, TavilyAPIKeys: cfg.WebSearchTavilyAPIKeys, SerpAPIKeys: cfg.WebSearchSerpAPIKeys, SerpAPIEngine: cfg.WebSearchSerpAPIEngine, SearXNGBaseURL: cfg.WebSearchSearXNGBaseURL, LLMClient: llmClient, SummaryMaxChars: cfg.WebSearchSummaryMaxChars, Notifier: notifier})
	toolReg.Register(webSearch)
	shellTool, err := tools.NewShellToolWithConfig(tools.ShellConfig{
		Enabled:         cfg.ShellEnabled,
		Access:          fileAccess,
		Backend:         cfg.ShellBackend,
		SSHDestination:  cfg.ShellSSHDestination,
		SSHProjectsRoot: cfg.ShellSSHProjectsRoot,
	})
	if err != nil {
		log.Fatalf("shell: %v", err)
	}
	defer shellTool.Close()
	shellTool.SetInteractionManager(interactions)
	toolReg.Register(shellTool)
	toolReg.Register(tools.NewSendFileTool(cfg.ShellBackend == "local" || cfg.ShellBackend == ""))
	toolReg.Register(tools.NewViewImageTool(cfg.ShellBackend == "local" || cfg.ShellBackend == "", fileAccess))
	// The claude_code_* tools are always registered so tool groups validate;
	// they are only available to the LLM when enabled.
	var claudeCodeSvc tools.ClaudeCodeService
	if cfg.ClaudeCodeEnabled {
		claudeCode, err := claudecode.NewManager(claudecode.Config{
			CLIPath:  cfg.ClaudeCodeCLIPath,
			Model:    cfg.ClaudeCodeModel,
			Settings: cfg.ClaudeCodeSettings,
			ProfileSettings: func(name string) (string, error) {
				profile, ok := registryStore.Current().ClaudeCodeProfiles[name]
				if !ok {
					return "", errors.New("it no longer exists; recreate it, or start a new session")
				}
				return profile.ExpandedSettingsPath()
			},
			Sessions:    claudeCodeSessions{db},
			IdleTimeout: time.Duration(cfg.ClaudeCodeIdleTimeoutSeconds) * time.Second,
			MaxSessions: cfg.ClaudeCodeMaxSessions,
			MaxTurnTime: time.Duration(cfg.ClaudeCodeMaxTurnTimeoutSeconds) * time.Second,
		})
		if err != nil {
			log.Fatalf("claude code: %v", err)
		}
		defer claudeCode.Close()
		claudeCodeSvc = claudeCode
	}
	for _, tool := range tools.NewClaudeCodeTools(claudeCodeSvc, tools.ClaudeCodeConfig{
		Enabled:              cfg.ClaudeCodeEnabled,
		Access:               fileAccess,
		AllowSkipPermissions: cfg.ClaudeCodeAllowSkipPermissions,
		Models:               cfg.ClaudeCodeModels,
		DefaultModel:         cfg.ClaudeCodeModel,
		Profiles: func() []registry.ClaudeCodeProfile {
			return registryStore.Current().SortedClaudeCodeProfiles()
		},
		MaxTurnTime: time.Duration(cfg.ClaudeCodeMaxTurnTimeoutSeconds) * time.Second,
	}) {
		toolReg.Register(tool)
	}

	pluginReg := plugin.NewRegistry(notifier)
	weatherClient, err := weather.NewClient(nil, cfg.WeatherProviders)
	if err != nil {
		log.Fatalf("weather: %v", err)
	}
	pluginReg.Register(builtin.NewEnvironmentPlugin(builtin.EnvironmentConfig{
		Location:    cfg.EnvironmentLocation,
		Coordinates: weather.Location{Latitude: cfg.EnvironmentLatitude, Longitude: cfg.EnvironmentLongitude},
		Timezone:    cfg.EnvironmentTimezone,
		Weather:     weatherClient,
	}))
	pluginReg.Register(builtin.NewMetaphysicsPlugin(builtin.MetaphysicsConfig{
		Timezone: cfg.EnvironmentTimezone,
	}))
	traditionalCCPlugin, err := builtin.NewTraditionalCCPlugin()
	if err != nil {
		log.Fatalf("plugin: initialize traditional-cc: %v", err)
	}
	pluginReg.Register(traditionalCCPlugin)
	pluginReg.Register(builtin.NewSessionSummaryPlugin(db, llmClient, 5*time.Minute))
	pluginReg.Register(builtin.NewStorylineStatusPlugin(db, llmClient))
	pluginReg.Register(builtin.NewOptionsPlugin(llmClient))
	if err := pluginReg.SetFixedPlugins(cfg.FixedPlugins); err != nil {
		log.Fatalf("plugin: configure fixed plugins: %v", err)
	}

	_, templates, err := registry.LoadTemplates(cfg.ConfigDir)
	if err != nil {
		log.Fatalf("registry: %v", err)
	}
	reg, syncResult, err := registry.SyncTemplates(db, templates, toolReg.KnownNames(), pluginReg.KnownNames())
	if err != nil {
		log.Fatalf("registry: %v", err)
	}
	registryStore.Publish(reg)
	configs, err := registry.NewService(db, registryStore, toolReg.KnownNames(), pluginReg.KnownNames(), pluginReg.Descriptions())
	if err != nil {
		log.Fatalf("registry: configuration service: %v", err)
	}
	log.Printf("registry: synchronized templates (created=%d updated=%d preserved=%d)", syncResult.Created, syncResult.Updated, syncResult.Preserved)
	if len(reg.Workflows) > 0 || len(reg.Jobs) > 0 {
		log.Printf("registry: loaded %d workflow(s) and %d job(s)", len(reg.Workflows), len(reg.Jobs))
	}

	agentRunner := agent.NewRunner(llmClient, pluginReg, interactions, db, notifier)
	// Tool calls abandoned by a force steer report back when they finish.
	toolEvents := toolevent.New(db)
	agentRunner.SetLateToolRecorder(toolEvents)
	// Async tool calls run here and report back through the same outbox.
	toolTasks := tooltask.New(db)
	agentRunner.SetAsyncStarter(toolTasks)
	notificationSource := toolevent.Combined{Subagents: subagentSvc, Tools: toolEvents}
	workflowSvc := workflow.NewService(db, registryStore, toolReg, agentRunner, projects, notifier)
	jobSvc := job.NewService(db, registryStore, workflowSvc, notifier)

	pipeline := chat.NewPipeline(db, registryStore, toolReg, pluginReg, llmClient, agentRunner, sessions, notifier, projects, interactions)
	pipeline.SetNotificationSource(notificationSource)
	pipeline.SetAsyncControl(tools.NewToolTaskTool(toolTasks))
	chatRunSvc := chatrun.New(db).WithMaxEventBytes(cfg.ChatRunMaxEventBytes)
	pipeline.SetSteeringSource(chatRunSvc)
	channelRelay := &channelruntime.Relay{}
	chatRunSvc.SetRelay(channelRelay.Wrap)
	subagentExecutor := subagentexec.NewPipelineExecutor(db, sessions, pipeline, chatRunSvc, interactions)
	subagentSvc.SetExecutor(subagentExecutor)
	subagentSvc.SetLiveChild(subagentExecutor)
	dispatcher := resume.New(db, sessions, notificationSource, chatRunSvc, pipeline)
	dispatcher.SetMaxResumes(cfg.MaxAutoResumes)
	// A draining process must not start fresh turns for completions; the
	// leader's periodic sweep delivers them from the durable outbox instead.
	var draining atomic.Bool
	deliver := func(sessionID uint) {
		if !draining.Load() {
			dispatcher.Deliver(sessionID)
		}
	}
	subagentSvc.SetOnCompletion(deliver)
	toolEvents.SetOnRecorded(deliver)
	toolTasks.SetOnCompletion(deliver)
	steeringFallback := func(sessionID uint) func(string) chatrun.Execute {
		return func(text string) chatrun.Execute {
			return func(turnCtx context.Context, onDelta func(chat.StreamEvent)) (*chatrun.Result, error) {
				result, runErr := pipeline.Run(turnCtx, sessionID, text, chat.TurnOptions{OnDelta: onDelta})
				if result == nil || result.Message == nil {
					return nil, runErr
				}
				return &chatrun.Result{FinalMessageID: &result.Message.ID, Response: map[string]any{"content": result.Message.Content}}, runErr
			}
		}
	}
	peers := newPeerRouter(inst, chatRunSvc)
	// startSteeringTurn starts the follow-up turn for the durable steering
	// receipt a run left unclaimed.
	startSteeringTurn := func(sourceRunID, sessionID uint) error {
		sessionRow, err := sessions.Get(sessionID)
		if err != nil {
			return fmt.Errorf("load session %d: %w", sessionID, err)
		}
		_, err = chatRunSvc.AcceptSteeringFallback(sourceRunID, sessionID, sessionRow.ProjectID, map[string]any{"steering_fallback": true}, steeringFallback(sessionID))
		return err
	}
	goals := goal.New(db, chatRunSvc, pipeline.EvaluateGoal, goal.PipelineExecute(pipeline), draining.Load)
	// A cancelled subagent, or one past the resume limit, starts no turn whose
	// end would check the goal.
	subagentSvc.SetOnBackgroundEnded(goals.CheckIdle)
	toolTasks.SetOnEnded(goals.CheckIdle)
	chatRunSvc.SetOnRunEnded(func(chatRunID, sessionID uint, status store.ChatRunStatus) {
		if status == store.ChatRunCancelled || status == store.ChatRunInterrupted {
			subagentSvc.CancelByParentChatRun(chatRunID)
			toolTasks.CancelByChatRun(chatRunID)
		}
		if draining.Load() {
			// Like completions, a draining process hands new turns to the
			// leader so it can exit; it keeps the turn only when no other
			// process leads.
			handSteeringToLeader(peers, chatRunSvc, chatRunID, sessionID, startSteeringTurn)
		} else if sessionRow, err := sessions.Get(sessionID); err != nil {
			log.Printf("steering: load session %d for fallback: %v", sessionID, err)
		} else if _, _, err := chatRunSvc.StartSteeringFallback(chatRunID, sessionID, sessionRow.ProjectID, map[string]any{"steering_fallback": true}, steeringFallback(sessionID)); err != nil {
			log.Printf("steering: start fallback for run %d: %v", chatRunID, err)
		}
		deliver(sessionID)
		// Last: steering and completions take precedence over a goal turn.
		goals.OnRunEnded(chatRunID, sessionID, status)
	})
	commands := command.NewService(registryStore, toolReg, pluginReg, sessions, notifier, db, projects, interactions)
	// Commands also arrive from external channels, which only the leader
	// runs, so they reach runs a draining peer owns through peers.
	interactionControls := peers.InteractionControls(interactions)
	commands.SetInteractionControls(interactionControls)
	commands.SetRunCanceler(peers.CancelSession)
	commands.SetSteeringController(peers.PutSteering, peers.CancelSteering)
	commands.SetGoals(goals)
	commands.SetTasks(toolTasks)
	commands.SetCompactor(func(ctx context.Context, sessionID uint) (string, string, error) {
		if _, err := chatRunSvc.ActiveForSession(sessionID); err == nil {
			return "", "", fmt.Errorf("command: a run is active for this session; stop it before compacting")
		} else if !errors.Is(err, chatrun.ErrRunNotFound) {
			return "", "", err
		}
		result, err := pipeline.Compact(ctx, sessionID)
		if err != nil {
			return "", "", err
		}
		return result.Message(), result.Summary, nil
	})
	commands.SetSideQuestioner(func(ctx context.Context, sessionID uint, question string) (string, error) {
		return pipeline.SideQuestion(ctx, sessionID, question, nil, false, nil)
	})
	// Each leadership term gets fresh channel clients: a stopped channel
	// service cannot be started again.
	newChannels := func() (*channelruntime.Service, error) {
		var configured []channels.Channel
		if cfg.QQAppID != "" {
			qqChannel, err := channels.New("qq", channelqq.Config{
				AppID: cfg.QQAppID, AppSecret: cfg.QQAppSecret, UserOpenID: cfg.QQUserOpenID,
			})
			if err != nil {
				return nil, fmt.Errorf("configure qq: %w", err)
			}
			configured = append(configured, qqChannel)
		}
		service := channelruntime.New(db, registryStore, sessions, pipeline, chatRunSvc, commands, projects, interactions, configured...)
		service.SetInteractionControls(interactionControls)
		service.SetImageTextWait(cfg.ChannelImageTextWait)
		return service, nil
	}
	// Build the first term's service now so a bad channel configuration
	// fails at startup rather than when leadership is acquired.
	firstChannels, err := newChannels()
	if err != nil {
		log.Fatalf("channel: %v", err)
	}
	var channelsTaken atomic.Bool
	channelsForTerm := func() (*channelruntime.Service, error) {
		if !channelsTaken.Swap(true) {
			return firstChannels, nil
		}
		return newChannels()
	}
	uploads, err := upload.New(upload.Config{
		TextExtensions:     cfg.UploadTextExtensions,
		ImageExtensions:    cfg.UploadImageExtensions,
		InlineTextMaxBytes: cfg.UploadInlineTextMaxBytes,
		ExcerptHeadBytes:   cfg.UploadExcerptHeadBytes,
		ExcerptTailBytes:   cfg.UploadExcerptTailBytes,
		FileMaxBytes:       cfg.UploadFileMaxBytes,
		TotalMaxBytes:      cfg.UploadTotalMaxBytes,
		MaxFiles:           cfg.UploadMaxFiles,
	})
	if err != nil {
		log.Fatalf("upload: %v", err)
	}

	authService, err := auth.New(auth.Config{Username: cfg.AuthUsername, Password: cfg.AuthPassword, Secret: cfg.JWTSecret})
	if err != nil {
		log.Fatalf("auth: %v", err)
	}
	srv := server.New(authService, registryStore, sessions, pipeline, commands, projects, uploads, configs, workflowSvc, jobSvc, chatRunSvc, subagentSvc)
	srv.SetSecureCookies(cfg.CookieSecure)
	srv.SetGoals(goals)
	srv.SetToolTasks(toolTasks)
	srv.SetVersion(version)
	srv.SetRunOwners(inst)
	srv.SetPeerToken(inst.ControlToken())
	srv.SetPeerInteractions(interactions)
	srv.SetSteeringFallbackStarter(startSteeringTurn)
	scheduler := job.NewScheduler(jobSvc, registryStore, db, notifier)
	// Process-wide singletons run only in the leader. During a deploy the
	// old process holds leadership until it starts draining, then the new
	// one takes over.
	leaderCtx, stopLeader := context.WithCancel(ctx)
	defer stopLeader()
	recoverSteering := func(recoveryCtx context.Context) error {
		return chatRunSvc.RecoverSteeringFallbacks(recoveryCtx, func(receipt store.SteeringReceipt) error {
			return deliverSteeringReceipt(peers, receipt, startSteeringTurn)
		})
	}
	leader := &leaderServices{
		inst: inst, scheduler: scheduler, newChannels: channelsForTerm, channelRelay: channelRelay, dispatcher: dispatcher,
		reconcile: func() error {
			return errors.Join(
				workflowSvc.Reconcile(), jobSvc.Reconcile(),
				chatRunSvc.Reconcile(), subagentSvc.Reconcile(chatRunSvc),
				toolTasks.Reconcile(),
				goals.Reconcile(),
			)
		},
		reconcileGoals:  goals.Reconcile,
		orphans:         func() (bool, error) { return store.HasOrphanedRuns(db) },
		recoverSteering: recoverSteering,
	}
	leader.start(leaderCtx)
	drained := make(chan struct{})
	// stopListenerHandoff is set once the public listener is up; a drain
	// stops offering the socket to successors before closing it.
	var stopListenerHandoff atomic.Pointer[func()]
	go drainOnSignal(ctx, drainSignal(), cfg.DrainTimeout, func() {
		draining.Store(true)
		log.Printf("drain: handing traffic and leadership to the new process")
		if stopHandoff := stopListenerHandoff.Load(); stopHandoff != nil {
			(*stopHandoff)()
		}
		srv.StopPublic()
		inst.MarkDraining()
		stopLeader()
		leader.wait()
		inst.ReleaseLeadership()
		// Delivery can wait on a peer. Keep it off the drain deadline loop.
		go func() {
			retryCtx, cancel := context.WithTimeout(ctx, cfg.DrainTimeout)
			defer cancel()
			ticker := time.NewTicker(orphanCheckInterval)
			defer ticker.Stop()
			for {
				leader.recover(retryCtx)
				select {
				case <-retryCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}, func() int {
		pending, err := chatRunSvc.PendingSteeringFallbacks()
		if err != nil {
			log.Printf("drain: count pending steering: %v", err)
			pending = 1 // Do not mistake an unavailable database for an empty queue.
		}
		return chatRunSvc.Active() + subagentSvc.Active() + toolTasks.Active() + workflowSvc.Active() + jobSvc.Active() + pipeline.ActiveSideQuestions() + int(pending)
	}, func() {
		close(drained)
		stop()
	})
	var shutdownOnce sync.Once
	shutdownWorkers := func() {
		shutdownOnce.Do(func() {
			workflowSvc.Shutdown()
			goals.Shutdown()
			// Before the chat runs: ending those would mark the background
			// calls they started as cancelled, and their sessions would
			// never hear of them.
			toolTasks.Shutdown()
			chatRunSvc.Shutdown()
			subagentSvc.Shutdown()
			jobSvc.Shutdown()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := pipeline.Shutdown(shutdownCtx); err != nil {
				log.Printf("chat post-send shutdown: %v", err)
			}
		})
	}
	go func() {
		<-ctx.Done()
		shutdownWorkers()
	}()

	publicListener, err := server.ListenShared(cfg.ListenAddr, cfg.HandoffSocket)
	if err != nil {
		log.Fatalf("server: listen %s: %v", cfg.ListenAddr, err)
	}
	if cfg.HandoffSocket != "" {
		stopHandoff, err := server.ServeHandoff(publicListener, cfg.HandoffSocket)
		if err != nil {
			log.Fatalf("server: %v", err)
		}
		stopListenerHandoff.Store(&stopHandoff)
	}
	serveErr := srv.Serve(ctx, publicListener, controlListener)
	if serveErr != nil {
		log.Printf("server: %v", serveErr)
	}
	// Remove this process's handoff socket, unless a successor owns the path,
	// so a later deploy never dials a dead socket.
	if stopHandoff := stopListenerHandoff.Load(); stopHandoff != nil {
		(*stopHandoff)()
	}
	// The server returned after ctx was canceled: all worker cancellation has
	// completed, so stop the remaining transport and scheduler infrastructure.
	shutdownWorkers()
	stop()
	stopLeader()
	leader.wait()
	inst.Close()
	select {
	case <-drained:
		log.Printf("drain: complete")
	default:
	}
	if err := store.Close(db); err != nil {
		log.Printf("store shutdown: %v", err)
	}
	if serveErr != nil {
		// Exit non-zero so PM2 (stop_exit_codes: [0]) restarts the slot;
		// only an intentional stop or drain exits 0.
		os.Exit(1)
	}
}

// warnIfExposed logs a warning when the API binds to a non-loopback
// address, because exposing a process that can execute local shell commands
// requires TLS and trusted network boundaries even when login is enabled.
func warnIfExposed(addr string, cookieSecure bool) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return
	}
	switch strings.Trim(host, "[]") {
	case "", "127.0.0.1", "::1", "localhost":
		return
	}
	log.Printf("warning: HEPHAESTUS_LISTEN_ADDR %q is not loopback; serve the authenticated API through TLS", addr)
	if !cookieSecure {
		log.Printf("warning: HEPHAESTUS_COOKIE_SECURE is false; set it to true so session cookies require HTTPS")
	}
}

// streamIdleTimeout maps the configured seconds onto llm's convention, where
// a negative duration disables the watchdog.
func streamIdleTimeout(seconds int) time.Duration {
	if seconds <= 0 {
		return -1
	}
	return time.Duration(seconds) * time.Second
}

// autoApproveStore keeps the per-session auto-approve policy in the
// database, so it survives deploys and is shared by every instance.
type autoApproveStore struct{ db *gorm.DB }

func (s autoApproveStore) AutoApprove(sessionID uint) (bool, error) {
	return store.SessionAutoApprove(s.db, sessionID)
}

func (s autoApproveStore) SetAutoApprove(sessionID uint, enabled bool) error {
	return store.SetSessionAutoApprove(s.db, sessionID, enabled)
}

// claudeCodeSessions persists what Claude Code sessions were created with.
type claudeCodeSessions struct{ db *gorm.DB }

func (s claudeCodeSessions) LoadSession(id string) (claudecode.SessionRecord, bool, error) {
	row, err := store.LoadClaudeCodeSession(s.db, id)
	if err != nil || row == nil {
		return claudecode.SessionRecord{}, false, err
	}
	return claudecode.SessionRecord{Profile: row.Profile, Settings: row.Settings, Model: row.Model}, true, nil
}

func (s claudeCodeSessions) SaveSession(id string, r claudecode.SessionRecord) error {
	return store.SaveClaudeCodeSession(s.db, id, r.Profile, r.Settings, r.Model)
}
