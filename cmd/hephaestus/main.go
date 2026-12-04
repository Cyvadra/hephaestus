// Hephaestus: a single-user LLM<->human interaction framework.
//
//	@title			Hephaestus API
//	@version		0.4.0
//	@description	Single-user AI agent framework: sessions, chat turns, slash commands.
//	@BasePath		/api/v1
//	@securityDefinitions.apikey	BearerAuth
//	@in			header
//	@name			Authorization
//	@description	JWT bearer token. Browser clients may also authenticate with the HttpOnly session cookie.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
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
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/job"
	"github.com/Cyvadra/hephaestus/internal/llm"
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
	projects, err := project.New(db, cfg.ProjectsRoot)
	if err != nil {
		log.Fatalf("project: %v", err)
	}
	if _, err := projects.EnsureDefault(); err != nil {
		log.Fatalf("project: ensure default: %v", err)
	}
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
		WithStreamIdleTimeout(streamIdleTimeout(cfg.LLMStreamIdleTimeoutSeconds))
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
			CLIPath:     cfg.ClaudeCodeCLIPath,
			Model:       cfg.ClaudeCodeModel,
			Settings:    cfg.ClaudeCodeSettings,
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
	registryStore := registry.NewStore(reg)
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
	notificationSource := toolevent.Combined{Subagents: subagentSvc, Tools: toolEvents}
	workflowSvc := workflow.NewService(db, registryStore, toolReg, agentRunner, projects, notifier)
	jobSvc := job.NewService(db, registryStore, workflowSvc, notifier)
	if err := workflowSvc.Reconcile(); err != nil {
		log.Fatalf("workflow: reconcile stale runs: %v", err)
	}
	if err := jobSvc.Reconcile(); err != nil {
		log.Fatalf("job: reconcile stale runs: %v", err)
	}

	pipeline := chat.NewPipeline(db, registryStore, toolReg, pluginReg, llmClient, agentRunner, sessions, notifier, projects, interactions)
	pipeline.SetNotificationSource(notificationSource)
	chatRunSvc := chatrun.New(db).WithMaxEventBytes(cfg.ChatRunMaxEventBytes)
	pipeline.SetSteeringSource(chatRunSvc)
	if err := chatRunSvc.Reconcile(); err != nil {
		log.Fatalf("chat runs: reconcile stale runs: %v", err)
	}
	if err := subagentSvc.Reconcile(chatRunSvc); err != nil {
		log.Fatalf("subagents: reconcile stale runs: %v", err)
	}
	subagentExecutor := subagentexec.NewPipelineExecutor(db, sessions, pipeline, chatRunSvc, interactions)
	subagentSvc.SetExecutor(subagentExecutor)
	subagentSvc.SetLiveChild(subagentExecutor)
	// Deliver any completions that finished while their parent session was
	// idle (or that were rebuilt by subagent Reconcile above).
	dispatcher := resume.New(db, sessions, notificationSource, chatRunSvc, pipeline)
	subagentSvc.SetOnCompletion(dispatcher.Deliver)
	toolEvents.SetOnRecorded(dispatcher.Deliver)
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
	chatRunSvc.SetOnRunEnded(func(chatRunID, sessionID uint, status store.ChatRunStatus) {
		if status == store.ChatRunCancelled || status == store.ChatRunInterrupted {
			subagentSvc.CancelByParentChatRun(chatRunID)
		}
		if sessionRow, err := sessions.Get(sessionID); err != nil {
			log.Printf("steering: load session %d for fallback: %v", sessionID, err)
		} else if _, _, err := chatRunSvc.StartSteeringFallback(chatRunID, sessionID, sessionRow.ProjectID, map[string]any{"steering_fallback": true}, steeringFallback(sessionID)); err != nil {
			log.Printf("steering: start fallback for run %d: %v", chatRunID, err)
		}
		dispatcher.Deliver(sessionID)
	})
	if err := dispatcher.Sweep(); err != nil {
		log.Fatalf("subagents: sweep pending completions: %v", err)
	}
	commands := command.NewService(registryStore, toolReg, pluginReg, sessions, notifier, db, projects, interactions)
	commands.SetRunCanceler(chatRunSvc.CancelSession)
	commands.SetSteeringController(chatRunSvc.PutSteering, chatRunSvc.CancelSteering)
	commands.SetCompactor(func(ctx context.Context, sessionID uint) (string, error) {
		if _, err := chatRunSvc.ActiveForSession(sessionID); err == nil {
			return "", fmt.Errorf("command: a run is active for this session; stop it before compacting")
		} else if !errors.Is(err, chatrun.ErrRunNotFound) {
			return "", err
		}
		result, err := pipeline.Compact(ctx, sessionID)
		if err != nil {
			return "", err
		}
		return result.Message(), nil
	})
	commands.SetSideQuestioner(func(ctx context.Context, sessionID uint, question string) (string, error) {
		return pipeline.SideQuestion(ctx, sessionID, question, nil, false, nil)
	})
	var configuredChannels []channels.Channel
	if cfg.QQAppID != "" {
		qqChannel, err := channels.New("qq", channelqq.Config{
			AppID: cfg.QQAppID, AppSecret: cfg.QQAppSecret, UserOpenID: cfg.QQUserOpenID,
		})
		if err != nil {
			log.Fatalf("channel: configure qq: %v", err)
		}
		configuredChannels = append(configuredChannels, qqChannel)
	}
	channelService := channelruntime.New(db, registryStore, sessions, pipeline, chatRunSvc, commands, projects, interactions, configuredChannels...)
	channelService.SetImageTextWait(cfg.ChannelImageTextWait)
	if err := channelService.Start(ctx); err != nil {
		log.Fatalf("channel: %v", err)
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
	srv.SetVersion(version)
	scheduler := job.NewScheduler(jobSvc, registryStore, db, notifier)
	var schedulerWG sync.WaitGroup
	schedulerWG.Add(1)
	go func() {
		defer schedulerWG.Done()
		scheduler.Run(ctx)
	}()
	var shutdownOnce sync.Once
	shutdownWorkers := func() {
		shutdownOnce.Do(func() {
			workflowSvc.Shutdown()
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

	if err := srv.Run(ctx, cfg.ListenAddr); err != nil {
		log.Printf("server: %v", err)
	}
	// The server returned after ctx was canceled: all worker cancellation has
	// completed, so stop the remaining transport and scheduler infrastructure.
	shutdownWorkers()
	stop()
	if err := channelService.Stop(context.Background()); err != nil {
		log.Printf("channel shutdown: %v", err)
	}
	schedulerWG.Wait()
	if err := store.Close(db); err != nil {
		log.Printf("store shutdown: %v", err)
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
