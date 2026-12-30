// Package bootstrap loads process-level configuration from the environment.
package bootstrap

import (
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Cyvadra/hephaestus/internal/fsutil"
	"github.com/Cyvadra/hephaestus/internal/sshutil"
)

// Config holds environment-derived settings needed to start the process.
// Static domain configuration (identity, concierge, constants, etc.) lives under
// ConfigDir and is loaded separately by internal/registry.
type Config struct {
	// AuthUsername and AuthPassword are the single-user login credentials.
	AuthUsername string
	AuthPassword string
	// JWTSecret signs browser session tokens.
	JWTSecret string
	// ConfigDir holds the flat directory of identity/impression/toolgroup/
	// concierge/workflow/job/constant static config files.
	ConfigDir string
	// DatabaseURL connects to the runtime database (session, chat history,
	// compression). Use sqlite:// for SQLite or a PostgreSQL DSN/URL.
	DatabaseURL string
	// DeepSeekAPIKey authenticates outbound calls via github.com/Cyvadra/ds4.
	DeepSeekAPIKey string
	// LocalModelURL and LocalModelAPIKey configure an optional OpenAI-compatible
	// endpoint. When set, ds4 routes identities by their preferred model name.
	LocalModelURL    string
	LocalModelAPIKey string
	// Anthropic* configure an optional Anthropic Messages API backend
	// (api.anthropic.com or a compatible server). AnthropicModels registers
	// model names statically for servers without GET /v1/models.
	AnthropicURL       string
	AnthropicAPIKey    string
	AnthropicWorkspace string
	AnthropicModels    []string
	// QQ credentials and recipient configure optional proactive notifications.
	QQAppID      string
	QQAppSecret  string
	QQUserOpenID string
	// ChannelImageTextWait bounds how long an image-only channel message waits
	// for the user's accompanying text before it is sent with an image hint.
	ChannelImageTextWait time.Duration
	// WeComWebhookURL receives Warn/Error notifications; empty disables delivery.
	WeComWebhookURL string
	// ListenAddr is the address the Gin HTTP server binds to.
	ListenAddr string
	// DrainTimeout bounds how long a process told to drain (SIGUSR2, sent by
	// scripts/deploy.sh once its successor is up) waits for its runs to
	// finish before interrupting the rest.
	DrainTimeout time.Duration
	// HandoffSocket is the Unix socket through which a running process
	// hands its listening socket to the process replacing it, so a deploy
	// drops no queued connection. Empty disables the handoff.
	HandoffSocket string
	// InstanceSlot names the supervisor slot (PM2 app) running this
	// process. A process starting in a slot replaces the registration a
	// crashed predecessor left there, so its runs are recovered at once.
	InstanceSlot string
	// CookieSecure issues the session cookie with the Secure attribute even
	// when Hephaestus itself serves plain HTTP. Set it when HTTPS is
	// terminated by a reverse proxy in front of the process.
	CookieSecure bool
	// ProjectsRoot is the directory under which each Project gets its own
	// named subdirectory; created on startup if missing.
	ProjectsRoot string
	// ProjectAccessOverride allows filesystem tools to access paths outside
	// the bound Project and the system temporary directory.
	ProjectAccessOverride bool
	// ShellEnabled defaults to false.
	ShellEnabled bool
	// ClaudeCode* configure the claude_code_* tools backed by the Claude
	// Code CLI. ClaudeCodeEnabled defaults to false; skipping permissions
	// (--dangerously-skip-permissions) additionally needs
	// ClaudeCodeAllowSkipPermissions. ClaudeCodeSettings is an optional
	// settings JSON file passed to the CLI with --settings. ClaudeCodeModels
	// are the model names the claude_code_models tool offers; when set,
	// claude_code_run accepts no others.
	ClaudeCodeEnabled               bool
	ClaudeCodeAllowSkipPermissions  bool
	ClaudeCodeCLIPath               string
	ClaudeCodeModel                 string
	ClaudeCodeModels                []string
	ClaudeCodeSettings              string
	ClaudeCodeIdleTimeoutSeconds    int
	ClaudeCodeMaxSessions           int
	ClaudeCodeMaxTurnTimeoutSeconds int
	// ShellBackend selects local execution or the system OpenSSH client.
	ShellBackend string
	// ShellSSHDestination is an SSH config host alias or user@host.
	ShellSSHDestination string
	// ShellSSHProjectsRoot is the absolute POSIX root containing remote Projects.
	ShellSSHProjectsRoot     string
	WebFetchProvider         string
	FirecrawlAPIKey          string
	WebFetchChromePath       string
	WebFetchMaxChars         int
	WebFetchSummaryMaxChars  int
	WebSearchBraveAPIKeys    []string
	WebSearchTavilyAPIKeys   []string
	WebSearchSerpAPIKeys     []string
	WebSearchSerpAPIEngine   string
	WebSearchSearXNGBaseURL  string
	WebSearchSummaryMaxChars int
	UploadTextExtensions     []string
	UploadImageExtensions    []string
	UploadInlineTextMaxBytes int64
	UploadExcerptHeadBytes   int64
	UploadExcerptTailBytes   int64
	UploadFileMaxBytes       int64
	UploadTotalMaxBytes      int64
	UploadMaxFiles           int
	// LLMGuardDisabled turns off the runaway-output guard that aborts a
	// streaming response once the model stops making progress.
	LLMGuardDisabled bool
	// LLMGuardMaxCharRun aborts a channel on a run of this many identical
	// bytes; LLMGuardWindowBytes/RatioPercent abort it when that trailing
	// window compresses below the ratio (catching repeated phrases, not just
	// repeated characters); LLMGuardMinBytes is the size below which no check
	// arms; LLMGuardMaxChannelBytes is the absolute per-channel cap.
	LLMGuardMaxCharRun      int
	LLMGuardWindowBytes     int
	LLMGuardMinBytes        int
	LLMGuardRatioPercent    float64
	LLMGuardMaxChannelBytes int
	// LLMStreamIdleTimeoutSeconds aborts a streamed model response that
	// delivers no data for this long; 0 or less disables the watchdog.
	LLMStreamIdleTimeoutSeconds int
	// LLMMaxRetries is how many additional attempts a model request gets after
	// a retryable HTTP status or a transient failure while establishing the
	// connection. Zero disables retries. An opened stream is never retried.
	LLMMaxRetries int
	// ChatRunMaxEventBytes caps the streamed payload persisted for one chat
	// run, as a backstop for emitters that bypass the LLM guard.
	ChatRunMaxEventBytes int64
	// MaxAutoResumes caps how many turns background completions may start
	// back to back without a user message; 0 means no limit.
	MaxAutoResumes       int
	EnvironmentLocation  string
	EnvironmentLatitude  float64
	EnvironmentLongitude float64
	EnvironmentTimezone  string
	WeatherProviders     []string
	// FixedPlugins run for every session and cannot be disabled through
	// mutable session settings.
	FixedPlugins []string
}

// Load reads configuration from environment variables, applying defaults
// where safe to do so, and validates required fields.
func Load() (*Config, error) {
	projectsRoot, err := fsutil.ExpandHome(getenvDefault("HEPHAESTUS_PROJECTS_ROOT", "./data/projects"))
	if err != nil {
		return nil, fmt.Errorf("bootstrap: projects root: %w", err)
	}
	claudeCodeSettings, err := fsutil.ExpandHome(strings.TrimSpace(overridableEnv("CLAUDE_CODE_SETTINGS")))
	if err != nil {
		return nil, fmt.Errorf("bootstrap: claude code settings: %w", err)
	}
	handoffSocket, configured := os.LookupEnv("HEPHAESTUS_HANDOFF_SOCKET")
	if !configured {
		handoffSocket = "run/api-handoff.sock"
	}
	env := &envValues{}
	cfg := &Config{
		AuthUsername:                    strings.TrimSpace(os.Getenv("HEPHAESTUS_AUTH_USERNAME")),
		AuthPassword:                    os.Getenv("HEPHAESTUS_AUTH_PASSWORD"),
		JWTSecret:                       strings.TrimSpace(os.Getenv("HEPHAESTUS_JWT_SECRET")),
		ConfigDir:                       getenvDefault("HEPHAESTUS_CONFIG_DIR", "./config"),
		DatabaseURL:                     databaseURL(),
		DeepSeekAPIKey:                  overridableEnv("DEEPSEEK_API_KEY"),
		LocalModelURL:                   strings.TrimRight(strings.TrimSpace(overridableEnv("LOCAL_MODEL_URL")), "/"),
		LocalModelAPIKey:                strings.TrimSpace(overridableEnv("LOCAL_MODEL_API_KEY")),
		AnthropicURL:                    strings.TrimRight(strings.TrimSpace(overridableEnv("ANTHROPIC_URL")), "/"),
		AnthropicAPIKey:                 strings.TrimSpace(overridableEnv("ANTHROPIC_API_KEY")),
		AnthropicWorkspace:              strings.TrimSpace(overridableEnv("ANTHROPIC_WORKSPACE")),
		AnthropicModels:                 splitCommaSeparated(overridableEnv("ANTHROPIC_MODELS")),
		QQAppID:                         strings.TrimSpace(os.Getenv("HEPHAESTUS_QQ_APP_ID")),
		QQAppSecret:                     strings.TrimSpace(os.Getenv("HEPHAESTUS_QQ_APP_SECRET")),
		QQUserOpenID:                    strings.TrimSpace(os.Getenv("HEPHAESTUS_QQ_USER_OPENID")),
		ChannelImageTextWait:            time.Duration(env.int("HEPHAESTUS_CHANNEL_IMAGE_TEXT_WAIT_SECONDS", 30)) * time.Second,
		WeComWebhookURL:                 os.Getenv("HEPHAESTUS_WECOM_WEBHOOK_URL"),
		ListenAddr:                      getenvDefault("HEPHAESTUS_LISTEN_ADDR", "127.0.0.1:9016"),
		DrainTimeout:                    time.Duration(env.int("HEPHAESTUS_DRAIN_TIMEOUT_SECONDS", 1800)) * time.Second,
		HandoffSocket:                   handoffSocket,
		InstanceSlot:                    os.Getenv("HEPHAESTUS_INSTANCE_SLOT"),
		CookieSecure:                    env.bool("HEPHAESTUS_COOKIE_SECURE"),
		ProjectsRoot:                    projectsRoot,
		ProjectAccessOverride:           env.bool("HEPHAESTUS_PROJECT_ACCESS_OVERRIDE"),
		ShellEnabled:                    env.bool("HEPHAESTUS_SHELL_ENABLED"),
		ClaudeCodeEnabled:               env.bool("HEPHAESTUS_CLAUDE_CODE_ENABLED"),
		ClaudeCodeAllowSkipPermissions:  env.bool("HEPHAESTUS_CLAUDE_CODE_ALLOW_SKIP_PERMISSIONS"),
		ClaudeCodeCLIPath:               strings.TrimSpace(os.Getenv("HEPHAESTUS_CLAUDE_CODE_CLI_PATH")),
		ClaudeCodeModel:                 strings.TrimSpace(overridableEnv("CLAUDE_CODE_MODEL")),
		ClaudeCodeModels:                splitCommaSeparated(overridableEnv("CLAUDE_CODE_MODELS")),
		ClaudeCodeSettings:              claudeCodeSettings,
		ClaudeCodeIdleTimeoutSeconds:    env.int("HEPHAESTUS_CLAUDE_CODE_IDLE_TIMEOUT_SECONDS", 900),
		ClaudeCodeMaxSessions:           env.int("HEPHAESTUS_CLAUDE_CODE_MAX_SESSIONS", 8),
		ClaudeCodeMaxTurnTimeoutSeconds: env.int("HEPHAESTUS_CLAUDE_CODE_MAX_TURN_TIMEOUT_SECONDS", 1800),
		ShellBackend:                    strings.ToLower(strings.TrimSpace(getenvDefault("HEPHAESTUS_SHELL_BACKEND", "local"))),
		ShellSSHDestination:             strings.TrimSpace(os.Getenv("HEPHAESTUS_SHELL_SSH_DESTINATION")),
		ShellSSHProjectsRoot:            strings.TrimSpace(os.Getenv("HEPHAESTUS_SHELL_SSH_PROJECTS_ROOT")),
		WebFetchProvider:                strings.ToLower(strings.TrimSpace(getenvDefault("HEPHAESTUS_WEB_FETCH_PROVIDER", "firecrawl"))),
		FirecrawlAPIKey:                 strings.TrimSpace(os.Getenv("HEPHAESTUS_FIRECRAWL_API_KEY")),
		WebFetchChromePath:              strings.TrimSpace(os.Getenv("HEPHAESTUS_WEB_FETCH_CHROME_PATH")),
		WebFetchMaxChars:                env.int("HEPHAESTUS_WEB_FETCH_MAX_CHARS", 16_000),
		WebFetchSummaryMaxChars:         env.int("HEPHAESTUS_WEB_FETCH_SUMMARY_MAX_CHARS", 4_000),
		WebSearchBraveAPIKeys:           splitCommaSeparated(os.Getenv("HEPHAESTUS_WEB_SEARCH_BRAVE_API_KEYS")),
		WebSearchTavilyAPIKeys:          splitCommaSeparated(os.Getenv("HEPHAESTUS_WEB_SEARCH_TAVILY_API_KEYS")),
		WebSearchSerpAPIKeys:            splitCommaSeparated(os.Getenv("HEPHAESTUS_WEB_SEARCH_SERPAPI_API_KEYS")),
		WebSearchSerpAPIEngine:          getenvDefault("HEPHAESTUS_WEB_SEARCH_SERPAPI_ENGINE", "google_light"),
		WebSearchSearXNGBaseURL:         os.Getenv("HEPHAESTUS_WEB_SEARCH_SEARXNG_BASE_URL"),
		WebSearchSummaryMaxChars:        env.int("HEPHAESTUS_WEB_SEARCH_SUMMARY_MAX_CHARS", 4_000),
		UploadTextExtensions:            splitExtensions(getenvDefault("HEPHAESTUS_UPLOAD_TEXT_EXTENSIONS", "md,markdown,txt,csv,json,yaml,yml,toml,xml")),
		UploadImageExtensions:           splitExtensions(getenvDefault("HEPHAESTUS_UPLOAD_IMAGE_EXTENSIONS", "jpg,jpeg,png,gif,webp")),
		UploadInlineTextMaxBytes:        env.int64("HEPHAESTUS_UPLOAD_INLINE_TEXT_MAX_BYTES", 10<<10),
		UploadExcerptHeadBytes:          env.int64("HEPHAESTUS_UPLOAD_EXCERPT_HEAD_BYTES", 4<<10),
		UploadExcerptTailBytes:          env.int64("HEPHAESTUS_UPLOAD_EXCERPT_TAIL_BYTES", 2<<10),
		UploadFileMaxBytes:              env.int64("HEPHAESTUS_UPLOAD_FILE_MAX_BYTES", 50<<20),
		UploadTotalMaxBytes:             env.int64("HEPHAESTUS_UPLOAD_TOTAL_MAX_BYTES", 250<<20),
		UploadMaxFiles:                  env.int("HEPHAESTUS_UPLOAD_MAX_FILES", 5),
		LLMGuardDisabled:                env.bool("HEPHAESTUS_LLM_REPETITION_GUARD_DISABLED"),
		LLMGuardMaxCharRun:              env.int("HEPHAESTUS_LLM_REPETITION_MAX_CHAR_RUN", 1024),
		LLMGuardWindowBytes:             env.int("HEPHAESTUS_LLM_REPETITION_WINDOW_BYTES", 4096),
		LLMGuardMinBytes:                env.int("HEPHAESTUS_LLM_REPETITION_MIN_BYTES", 4096),
		LLMGuardRatioPercent:            env.float("HEPHAESTUS_LLM_REPETITION_RATIO_PERCENT", 3.9),
		LLMGuardMaxChannelBytes:         env.int("HEPHAESTUS_LLM_MAX_CHANNEL_BYTES", 8<<20),
		LLMStreamIdleTimeoutSeconds:     env.int("HEPHAESTUS_LLM_STREAM_IDLE_TIMEOUT_SECONDS", 120),
		LLMMaxRetries:                   env.int("HEPHAESTUS_LLM_MAX_RETRIES", 2),
		MaxAutoResumes:                  env.int("HEPHAESTUS_MAX_AUTO_RESUMES", 0),
		ChatRunMaxEventBytes:            env.int64("HEPHAESTUS_CHATRUN_MAX_EVENT_BYTES", 16<<20),
		EnvironmentLocation:             strings.TrimSpace(os.Getenv("HEPHAESTUS_ENV_LOCATION")),
		EnvironmentTimezone:             strings.TrimSpace(os.Getenv("HEPHAESTUS_ENV_TIMEZONE")),
		WeatherProviders:                splitCommaSeparated(getenvDefault("HEPHAESTUS_WEATHER_PROVIDERS", "open_meteo,wttr,met_no")),
		FixedPlugins:                    splitCommaSeparated(getenvDefault("HEPHAESTUS_FIXED_PLUGINS", "environment,session_summary")),
	}
	var errLatitude, errLongitude error
	cfg.EnvironmentLatitude, errLatitude = requiredFloat("HEPHAESTUS_ENV_LATITUDE")
	cfg.EnvironmentLongitude, errLongitude = requiredFloat("HEPHAESTUS_ENV_LONGITUDE")

	if len(env.problems) > 0 {
		return nil, errors.Join(env.problems...)
	}
	if cfg.AuthUsername == "" || cfg.AuthPassword == "" {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_AUTH_USERNAME and HEPHAESTUS_AUTH_PASSWORD are required")
	}
	if len(cfg.JWTSecret) < 32 {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_JWT_SECRET must be at least 32 bytes")
	}
	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_DATABASE_URL is required")
	}
	if cfg.DeepSeekAPIKey == "" && cfg.LocalModelURL == "" && cfg.AnthropicURL == "" {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY, HEPHAESTUS_DEFAULT_LOCAL_MODEL_URL or HEPHAESTUS_DEFAULT_ANTHROPIC_URL is required")
	}
	if cfg.EnvironmentLocation == "" {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_ENV_LOCATION is required")
	}
	if errLatitude != nil {
		return nil, errLatitude
	}
	if errLongitude != nil {
		return nil, errLongitude
	}
	if cfg.EnvironmentLatitude < -90 || cfg.EnvironmentLatitude > 90 {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_ENV_LATITUDE must be between -90 and 90")
	}
	if cfg.EnvironmentLongitude < -180 || cfg.EnvironmentLongitude > 180 {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_ENV_LONGITUDE must be between -180 and 180")
	}
	if cfg.EnvironmentTimezone == "" {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_ENV_TIMEZONE is required")
	}
	if _, err := time.LoadLocation(cfg.EnvironmentTimezone); err != nil {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_ENV_TIMEZONE: %w", err)
	}
	if len(cfg.WeatherProviders) == 0 {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_WEATHER_PROVIDERS cannot be empty")
	}
	for _, provider := range cfg.WeatherProviders {
		if provider != "open_meteo" && provider != "wttr" && provider != "met_no" {
			return nil, fmt.Errorf("bootstrap: unsupported weather provider %q", provider)
		}
	}
	qqConfigured := cfg.QQAppID != "" || cfg.QQAppSecret != "" || cfg.QQUserOpenID != ""
	if qqConfigured && (cfg.QQAppID == "" || cfg.QQAppSecret == "") {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_QQ_APP_ID and HEPHAESTUS_QQ_APP_SECRET must be set together")
	}
	if cfg.DrainTimeout <= 0 {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_DRAIN_TIMEOUT_SECONDS must be positive")
	}
	if cfg.LLMMaxRetries < 0 {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_LLM_MAX_RETRIES cannot be negative")
	}
	if cfg.ChannelImageTextWait <= 0 {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_CHANNEL_IMAGE_TEXT_WAIT_SECONDS must be positive")
	}
	if cfg.WebFetchProvider != "firecrawl" && cfg.WebFetchProvider != "local" && cfg.WebFetchProvider != "deepseek" {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_WEB_FETCH_PROVIDER must be firecrawl, local or deepseek")
	}
	if cfg.WebFetchProvider == "deepseek" && cfg.DeepSeekAPIKey == "" {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY is required when web fetch provider is deepseek")
	}
	if cfg.ClaudeCodeModel != "" && len(cfg.ClaudeCodeModels) > 0 && !slices.Contains(cfg.ClaudeCodeModels, cfg.ClaudeCodeModel) {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_DEFAULT_CLAUDE_CODE_MODEL %q must be one of HEPHAESTUS_DEFAULT_CLAUDE_CODE_MODELS", cfg.ClaudeCodeModel)
	}
	if cfg.ShellBackend != "local" && cfg.ShellBackend != "ssh" {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_SHELL_BACKEND must be local or ssh")
	}
	if cfg.ShellEnabled && cfg.ShellBackend == "ssh" {
		if !sshutil.ValidDestination(cfg.ShellSSHDestination) {
			return nil, fmt.Errorf("bootstrap: HEPHAESTUS_SHELL_SSH_DESTINATION is required and must not start with - or contain whitespace")
		}
		if !strings.HasPrefix(cfg.ShellSSHProjectsRoot, "/") {
			return nil, fmt.Errorf("bootstrap: HEPHAESTUS_SHELL_SSH_PROJECTS_ROOT must be an absolute POSIX path")
		}
	}
	if cfg.WebFetchProvider == "firecrawl" && cfg.FirecrawlAPIKey == "" {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_FIRECRAWL_API_KEY is required when web fetch provider is firecrawl")
	}
	if cfg.UploadInlineTextMaxBytes <= 0 || cfg.UploadFileMaxBytes <= 0 || cfg.UploadTotalMaxBytes <= 0 || cfg.UploadMaxFiles <= 0 {
		return nil, fmt.Errorf("bootstrap: upload limits must be positive")
	}
	if cfg.UploadFileMaxBytes > cfg.UploadTotalMaxBytes {
		return nil, fmt.Errorf("bootstrap: HEPHAESTUS_UPLOAD_FILE_MAX_BYTES cannot exceed HEPHAESTUS_UPLOAD_TOTAL_MAX_BYTES")
	}

	return cfg, nil
}

// databaseURL prefers HEPHAESTUS_DATABASE_URL and falls back to the
// deprecated HEPHAESTUS_POSTGRES_DSN.
func databaseURL() string {
	return strings.TrimSpace(renamedEnv("HEPHAESTUS_DATABASE_URL", "HEPHAESTUS_POSTGRES_DSN"))
}

// overridableEnv reads HEPHAESTUS_DEFAULT_<name>. The prefix marks settings that
// a database record under Configuration > System settings can override. The
// former name lacks DEFAULT_.
func overridableEnv(name string) string {
	return renamedEnv("HEPHAESTUS_DEFAULT_"+name, "HEPHAESTUS_"+name)
}

// renamedEnv reads the variable name, falling back to its deprecated former
// name so existing installations keep working.
func renamedEnv(name, former string) string {
	if value := os.Getenv(name); strings.TrimSpace(value) != "" {
		return value
	}
	legacy := os.Getenv(former)
	if strings.TrimSpace(legacy) != "" {
		log.Printf("bootstrap: %s is deprecated; rename it to %s", former, name)
	}
	return legacy
}

// envValues parses numeric/boolean environment variables, recording a
// descriptive error for every value that is set but unparsable instead of
// silently falling back to the default.
type envValues struct {
	problems []error
}

// int returns the integer value of key, or fallback when unset. A set but
// unparsable value is recorded as a problem and falls back.
func (v *envValues) int(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil {
		v.problems = append(v.problems, fmt.Errorf("bootstrap: %s must be an integer, got %q", key, raw))
		return fallback
	}
	return parsed
}

func (v *envValues) int64(key string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		v.problems = append(v.problems, fmt.Errorf("bootstrap: %s must be an integer, got %q", key, raw))
		return fallback
	}
	return parsed
}

// float returns the floating-point value of key, or fallback when unset. A
// set but unparsable value is recorded as a problem and falls back.
func (v *envValues) float(key string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		v.problems = append(v.problems, fmt.Errorf("bootstrap: %s must be a number, got %q", key, raw))
		return fallback
	}
	return parsed
}

func (v *envValues) bool(key string) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return false
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		v.problems = append(v.problems, fmt.Errorf("bootstrap: %s must be true or false, got %q", key, raw))
		return false
	}
	return parsed
}

func requiredFloat(key string) (float64, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return 0, fmt.Errorf("bootstrap: %s is required", key)
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, fmt.Errorf("bootstrap: %s must be a number", key)
	}
	return parsed, nil
}

func getenvDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func splitCommaSeparated(value string) []string {
	var values []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			values = append(values, item)
		}
	}
	return values
}

func splitExtensions(value string) []string {
	seen := make(map[string]struct{})
	var extensions []string
	for _, item := range strings.Split(value, ",") {
		item = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(item, ".")))
		if item == "" {
			continue
		}
		if _, exists := seen[item]; exists {
			continue
		}
		seen[item] = struct{}{}
		extensions = append(extensions, item)
	}
	return extensions
}
