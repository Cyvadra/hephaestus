# Hephaestus

English | [简体中文](./README_zh-cn.md)

> A personal LLM harness built for long-term use: give the model an identity, context, tools, memory, and traceable actions.

Hephaestus is a single-user AI agent platform. Instead of treating a large language model as a one-shot Q&A endpoint, it provides a long-running host environment for agents: persistent sessions, branching history, composable personas and context, controlled tool calls, Project workspaces, natural-language workflows, and background subagents.

Think of it as your own AI console. Chat is only the entry point; the core is an agent runtime that keeps accumulating context, acts within explicit boundaries, and leaves a complete record of its work.

![Session sidebar](./docs/screenshots/session.jpg)

## Why Hephaestus

A model only does the reasoning. A usable agent also has to answer harder questions:

- Who is the model in this turn, and which long-term principles should it follow?
- Which conversation branch does it see, and how does older history stay usable within a limited context window?
- Which tools may it use, and who approves sensitive operations?
- How do results from tools, workflows, and parallel delegation flow back into the conversation without losing context?
- How is the trail of a run preserved when configuration changes, the service restarts, or a reply is interrupted?

Hephaestus folds these questions into one clear runtime model:

```mermaid
flowchart LR
    U[User / Job / Workflow] --> S[Session or execution context]
    S --> C[Context assembly]
    C --> A[Agent Loop]
    A --> L[LLM]
    L -->|Final reply| P[Persistence & streaming]
    L -->|Tool Calls| T[Controlled tool execution]
    T --> A
    T -->|Delegate| SA[Subagent]
    SA -->|Completion event| A

    R[Identity / Impression / Tool Group / Plugin] --> C
    H[Branch history / Compression / Project] --> C
```

## Key features

### Composable agent recipes

Each **Concierge** is a reusable agent recipe, composed in order from:

- **Identity**: system prompt, injected messages, model preference, and generation parameters.
- **Impression**: long-term background, behavioral principles, character settings, or few-shot message sequences.
- **Tool Group**: built-in tools exposed to the model as capability groups.
- **Plugin**: platform extensions that run during the lifecycle of model calls and the tool loop.

A Session created from a Concierge owns its settings from then on. You can switch identities and toggle Impressions, Tool Groups, or Plugins without breaking history.

### A real agent tool loop

Every turn is driven by one Agent Runner: call the model, parse tool calls, execute tools, write results back into the model context, and loop until a final answer is produced. Tool calls get scope filtering, output limits, audit records, and confirmation for sensitive operations. This is not a thin function-calling passthrough.

### Long-term memory, not a single chat log

Each session stores the full message tree; the active branch is determined by `active_leaf_message_id`. Editing, regenerating, and continuing from an older message all create branches you can revisit instead of overwriting records. When context nears the model window, the platform compresses older history while keeping recent raw messages and the key information needed to continue.

Sessions and messages are full-text searchable within a Project: the web UI searches across all of the current Project's sessions, and the model can find and read old conversations itself through the `chat_history` tool group. Search needs no vector database; on PostgreSQL it is accelerated by a `pg_trgm` index, and SQLite works too.

### Steer while running; interruptions lose nothing

While the agent is running a multi-step tool sequence, you don't have to wait or stop the whole turn:

- **Steering**: use `/steer <text>` or the steering control in the UI to add an instruction, injected at the next tool-call boundary. `normal` mode lets the current tool finish; `aggressive` mode skips the pending tool calls and, after a 3-second grace period, interrupts any tool still running (SIGTERM, then SIGKILL for shell commands), so the model reads your new instruction first.
- **Interruption preservation**: on `/stop` or a dropped connection, visible content already generated and completed tool exchanges are saved; the reply is marked incomplete and can be continued later. If the active branch changed meanwhile, the result is kept as an accessible inactive branch.
- **Reliable shutdown**: cancellation cascades down subagent chains; if a run still ignores cancellation after a grace period, the platform force-terminates it so the session never stays stuck in `running`.

### Asks when it needs to

With the `ask_questions` tool group enabled, the model can ask one to five questions at once when key information is missing, each with two to five options and always allowing free-form input, instead of guessing. Sensitive tool calls go through a separate authorization flow, answerable from both the web UI and the QQ Channel.

### Configuration in the UI

The web app includes a configuration workbench for creating, duplicating, editing, and deleting Identities, Impressions, Tool Groups, Concierges, Workflows, and Jobs, with the same full validation used at startup applied before saving. While editing an Identity or Impression you can generate a sample AI reply on the spot to check the effect before saving. The UI supports Simplified Chinese and English, plus light, dark, and system themes.

### Projects are the agent's workspace

A Project groups sessions, uploaded files, and a working directory. Within controlled boundaries, the model can search history, process attachments, access Project files, search the web, or — once explicitly enabled — run local or remote shell commands.

### Workflows, Jobs, and Subagents

- **Workflow**: breaks repeatable work into sequential natural-language steps; each step is an independent, persisted agent tool loop.
- **Job**: triggers Workflows based on time, session activity, and past run state.
- **Subagent**: supports foreground `fork` or background `spawn` delegation; background results flow back to the parent session as durable events, and idle sessions automatically resume a turn to process them.

![Conversation with tool calls](./docs/screenshots/chat.jpg)

## Quick start

### Prerequisites

- macOS or Linux
- Go 1.26.12 or newer (the version in `go.mod`)
- Node.js 22 or newer, with npm
- At least one model provider: the DeepSeek API, an OpenAI-compatible local model server, or an Anthropic Messages API server
- For the managed install: [PM2](https://pm2.keymetrics.io/), `nc`, `curl`, and `flock`

The guided installer below installs all of these automatically (it needs `sudo` on Linux).

Hephaestus depends on a fork of GoQQBot through a `replace` directive, so `go install` is not supported. Clone the repository and build from source.

### Guided install (recommended)

```sh
git clone https://github.com/Cyvadra/hephaestus.git
cd hephaestus
./scripts/install.sh
```

The installer installs anything missing — git, make, curl, nc and flock through your package manager (Homebrew on macOS, which must already be installed), Go and Node.js from their official tarballs on Linux, and PM2 through npm, with mainland China mirrors as a fallback. It also offers to install Chrome or Chromium for local web fetching (optional; installed without asking with `--yes`). It then asks for your settings (login, model provider, web fetch, optional search providers and QQ bot, optional proxy), infers location and timezone from the system timezone, generates `.env` with a random JWT secret and `600` permissions, then builds and starts both services under PM2 and optionally registers them to start at boot.

| Option | Effect |
| --- | --- |
| `--no-start` | Stop after writing `.env`. |
| `--yes` | Install missing dependencies without asking. |
| `--reconfigure` | Regenerate `.env` even if one exists; the old file is backed up. |

When it finishes, open `http://127.0.0.1:5173`.

### Manual setup

Build the server:

```sh
make build-server
```

Create `.env` in the repository root from the template:

```sh
cp .env.example .env
chmod 600 .env
```

At minimum, set authentication, the database, the environment location, and one model source:

```dotenv
HEPHAESTUS_AUTH_USERNAME=your-name
HEPHAESTUS_AUTH_PASSWORD=choose-a-strong-password
HEPHAESTUS_JWT_SECRET=at-least-32-random-bytes
HEPHAESTUS_DATABASE_URL=sqlite://./data/hephaestus.db

# Either DeepSeek or a local OpenAI-compatible server
HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY=your-api-key
# HEPHAESTUS_DEFAULT_LOCAL_MODEL_URL=http://127.0.0.1:11434/v1

# Firecrawl is the default web fetch provider; set to local to use headless Chrome instead
HEPHAESTUS_FIRECRAWL_API_KEY=your-firecrawl-key
# HEPHAESTUS_WEB_FETCH_PROVIDER=local

HEPHAESTUS_ENV_LOCATION=My Workspace
HEPHAESTUS_ENV_LATITUDE=39.9042
HEPHAESTUS_ENV_LONGITUDE=116.4074
HEPHAESTUS_ENV_TIMEZONE=Asia/Shanghai
```

A JWT secret can be generated with `openssl rand -hex 32`.

Start the API:

```sh
go run ./cmd/hephaestus
```

It listens on `http://127.0.0.1:9016` by default; Swagger API docs are at:

```text
http://127.0.0.1:9016/swagger/index.html
```

In another terminal, start the web UI:

```sh
cd frontend
npm install
npm run dev
```

Then open:

```text
http://127.0.0.1:5173
```

## First use

1. Create a Project and a Session.
2. Choose a Concierge, or use the default general assistant.
3. Start chatting; the model acts within the current Session's identity, context, Project, and tool boundaries.
4. Use slash commands to inspect or adjust the current runtime environment.

Commands are handled locally and are not written to the chat history. Most never reach the model; the exceptions are `/goal <condition>`, which starts a turn, `/edit`, which resends the edited message, `/steer`, which adds its text to the running turn, and `/btw`, which asks the model a question that is not saved. In the web composer, typing `/` opens the command list with descriptions (available in a new chat and while a turn is streaming; `/btw` itself needs an existing conversation); matches are highlighted as you type. A `/btw` answer appears as a dismissible card at the bottom of the chat.

Hover a user message to use **Summarize up to here** (continue in a new session that ends just before it, with that history condensed and the message waiting in the input box; the original session is unchanged) or **Summarize from here** (condense it and everything after it, in the same session). Only the context sent to the model is condensed; the messages are kept. In the conversation, each condensed part, including those from `/compact` and automatic compaction, appears as a summary card that can show the original messages in place. Use **Condensed / Full** at the top of the chat to fold or show all of them.

| Command | Purpose |
| --- | --- |
| `/help`, `/ping` | Show command help or check service connectivity. |
| `/status` | Show the current identity, Project, context estimate, and recent warnings. |
| `/compact` | Compact older conversation history now; skipped when the context is already small and a recent compaction covers it. |
| `/goal <condition>` | Keep working until the condition holds: each turn is checked against the conversation, and up to 5 turns are started automatically before pausing for your next message. `/goal` shows the status, `/goal clear` removes the goal, and `/stop` pauses it. |
| `/btw <question>` | Ask an ephemeral side question from the context up to the last completed assistant message. The question and answer are never saved, no tools are available, and it can run while a turn is still streaming. |
| `/tasks`, `/tasks stop <id>` | List the current Session's background tool calls, or stop one. |
| `/list <kind>`, `/detail <kind> <id>` | Browse configuration, sessions, Projects, Workflows, and Jobs. |
| `/switch` | Switch Identity, Concierge, Project, or to another Session. |
| `/activate`, `/deactivate` (aliases `/enable`, `/disable`) | Toggle the current Session's Impressions, Tool Groups, or non-fixed Plugins. |
| `/clear [true\|false]` | Start a new session with the source Concierge's current default settings; `true` archives the current Session. |
| `/new [concierge\|project]` | Start a new session with the current Session's settings. Naming a Concierge uses its defaults in the current Project; naming a Project keeps the current Concierge and settings. Concierges are matched first, by name, nickname, or `#n` from `/list`. |
| `/fork` | Copy the conversation, up to its last completed reply, into a new session and switch to it. |
| `/cd` | Return to the chat's previous session; repeat to toggle. External channels only. |
| `/stop` | Request that the current run stop. |
| `/steer [normal\|aggressive] <text>` | Add an instruction to a running task; `/steer cancel` withdraws one not yet delivered. |
| `/edit [n] <text>` | Edit the `n`-th most recent user message and resend it, keeping the original as a branch; `n` defaults to 1. |
| `/last [count]`, `/replay [count]` | Resend the latest assistant reply or the last few turns, handy for reviewing in external Channels. |
| `/interact approve\|deny` | Explicitly approve or deny a sensitive operation. |
| `/interact auto-approve` | Enable auto-approval for the current Session (saved with the Session, so it survives restarts); `cancel-auto-approve` turns it off. |

Items shown by `/list <kind>` can be referenced by ordinal (e.g. `1` or `#1`); `/switch session <ordinal|#session-id>` switches to another persistent Session.

## Runtime model

### Configuration layer and runtime layer

Identities, Impressions, Tool Groups, Concierges, Workflows, and Jobs in `config/` are readable, version-controllable baseline configuration. At startup these templates are synced to the database; later runtime edits are fully validated and applied atomically to new runs.

Configuration changes never silently alter a Workflow or Job that has already started. Each run captures its own definition, so execution records stay explainable and reviewable.

### Session context

Before every model call, the system assembles the effective context:

```text
Rendered Identity
+ Identity injected messages
+ Ordered Impressions
+ Plugin injections
+ Compression available on the current branch
+ Recent history on the current branch
+ Project and attachment context
+ This turn's user input
+ Currently allowed tool definitions
```

This is what separates Hephaestus from "stuffing the chat log back into the model": the identity, memory, and capabilities the model sees always come from explicit configuration and runtime state.

### Tools, web, and attachments

Built-in tool groups cover chat history search (`chat_history`), Project management (`project`), file delivery and local image inspection (`send_file` and `view_image` in `basic`), asking the user questions (`ask_questions`), web search and fetch (`web`), shell (`shell`), subagent delegation (`subagent`), and delegating coding tasks to the Claude Code CLI (`claude_code`, see [Claude Code](#claude-code)). New Project directories come with an `AGENTS.md` skeleton for recording that workspace's conventions. `web_search` always queries DeepSeek search when `HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY` is set, otherwise DuckDuckGo and Sogou; it adds one of Brave or Tavily when configured, and SerpAPI or SearXNG on about 40% of searches; `web_fetch` goes through Firecrawl by default and can fall back to a local headless browser.

`view_image` takes only a local `path` and supports JPEG, PNG, GIF (first frame composited at its offset on a transparent logical-size canvas), and static WebP. Animated WebP is explicitly rejected; convert it to PNG, JPEG, or GIF first. It always fits images within 1280×768 for landscape/square or 768×1280 for portrait without upscaling, preserves transparency, and never modifies or delivers the source. Processed images remain in model history until normal compression removes their tool messages; model/provider vision support is required. It is unavailable with a remote shell backend.

A user message can carry up to five attachments. Allowed small text files go straight into the prompt; JPEG, PNG, GIF, and WebP can be sent to the current model as vision input; other files are still saved to the Project with a controlled reference.

Shell is off by default. When enabled, high-risk operations require confirmation. `/interact auto-approve` is stored on the Session in the database: it applies to every API process and stays on across restarts until `/interact cancel-auto-approve`.

#### Background tool calls

Tools that may run for minutes (`shell`, `claude_code_run`, `claude_code_continue`) accept `async: true`. The call returns a `task_id` at once and keeps running after the turn ends. Its result is persisted and delivered like a subagent's: a running turn receives it before its next model call, and an idle session starts a new turn to process it. The `tool_task` tool, present whenever such a tool is, lists tasks, reads progress and full results, waits, and stops them.

- Permission is requested before the call moves to the background, while the turn can still show the prompt.
- A session runs at most 8 background calls. Cancelling a turn stops the calls it started; you can also stop one with `/tasks stop <id>`. A stopped call is reported in the Session's next turn without starting one. Calls cut off by a restart are reported as `interrupted`.
- A deploy interrupts background calls still running after `HEPHAESTUS_DRAIN_TIMEOUT_SECONDS` (30 minutes by default). Raise it if longer work must survive a deploy; the replaced process then stays up until that work ends or the limit passes. It survives only one deploy: deploying again while that process is still draining restarts its slot and interrupts what is left.
- A background shell command runs until it exits, times out (15 minutes unless `timeout_seconds` is set, at most 12 hours), or is stopped. If it needs input, the call ends as `awaiting_input` with a `session_id` to answer it.
- `async` is not offered in workflow steps or subagent sessions, which have no later turn to wake.
- To support it in a new tool, implement `AsyncCapable() bool` and honour context cancellation; the runtime does the rest. Add a `Prepare` method if the tool asks for permission, and call `toolkit.ReportDetail` to keep an id needed to resume stopped work.

## Built-in plugins

Plugins run during the lifecycle of model calls and the tool loop. Plugins listed in `HEPHAESTUS_FIXED_PLUGINS` are always on for every Session and cannot be disabled; the rest can be toggled per Concierge or Session.

| Name | Purpose |
| --- | --- |
| `environment` | Injects basic environment info such as time, location, and weather into the first message. |
| `metaphysics` | Injects Chinese almanac, Four Pillars, and Qimen Dunjia information into the first message. |
| `session_summary` | Automatically generates and periodically updates the session title and summary. |
| `storyline_status` | Appends the current storyline state after each assistant reply. |
| `traditional-cc` | Converts the first user message from Simplified to Traditional Chinese. |
| `options` | Suggests possible next user messages after a reply. |

## Configuration reference

The backend reads its configuration from the environment. When a `.env` file exists in the working directory, every inherited `HEPHAESTUS_*` variable is cleared first and only the file's values are used (the supervisor's `HEPHAESTUS_INSTANCE_SLOT` is the one exception), so a shell `export` does not override `.env`. "Required" below means required when the corresponding feature is enabled.

| Variable | Default | Description |
| --- | --- | --- |
| `HEPHAESTUS_AUTH_USERNAME` | required | Single-user login name. |
| `HEPHAESTUS_AUTH_PASSWORD` | required | Single-user login password; stored in plaintext in `.env` by design, so restrict file permissions. |
| `HEPHAESTUS_JWT_SECRET` | required | JWT signing secret of at least 32 bytes; do not reuse the login password. |
| `HEPHAESTUS_DATABASE_URL` | required | Sessions, history, configuration, and run data; `sqlite://./data/hephaestus.db` works locally. |
| `HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY` | required unless a local or Anthropic model is set | Enables DeepSeek models (over the Anthropic Messages API at `https://api.deepseek.com/anthropic`), DeepSeek web search, and DeepSeek as a web fetch provider. |
| `HEPHAESTUS_DEFAULT_LOCAL_MODEL_URL` | none | OpenAI-compatible local model server URL. |
| `HEPHAESTUS_DEFAULT_LOCAL_MODEL_API_KEY` | none | Optional API key for the local model server. |
| `HEPHAESTUS_DEFAULT_ANTHROPIC_URL` | none | Anthropic Messages API server URL without `/v1`, e.g. `https://api.anthropic.com`. |
| `HEPHAESTUS_DEFAULT_ANTHROPIC_API_KEY` | none | API key for the Anthropic backend. |
| `HEPHAESTUS_DEFAULT_ANTHROPIC_WORKSPACE` | none | Optional workspace ID, required for keys not scoped to one workspace. |
| `HEPHAESTUS_DEFAULT_ANTHROPIC_MODELS` | none | Optional comma-separated model names for servers without a models endpoint. |
| `HEPHAESTUS_CONFIG_DIR` | `./config` | Default registry template directory. |
| `HEPHAESTUS_LISTEN_ADDR` | `127.0.0.1:9016` | API listen address. `make deploy` and the frontend proxy expect port `9016`; change `scripts/deploy.sh` and `frontend/vite.config.ts` too if you use another port. |
| `HEPHAESTUS_COOKIE_SECURE` | `false` | Set to `true` when a reverse proxy terminates HTTPS so the session cookie gets `Secure`. |
| `HEPHAESTUS_PROJECTS_ROOT` | `./data/projects` | Root path for Project directories; supports `~`. |
| `HEPHAESTUS_PROJECT_ACCESS_OVERRIDE` | `false` | Allow file tools to access paths outside the Project and system temp directories. |
| `HEPHAESTUS_SHELL_ENABLED` | `false` | Enable the shell tool. |
| `HEPHAESTUS_SHELL_BACKEND` | `local` | Shell target: `local` or `ssh`. |
| `HEPHAESTUS_SHELL_SSH_DESTINATION` | none | Required for SSH shell; an SSH config alias or `user@host`. |
| `HEPHAESTUS_SHELL_SSH_PROJECTS_ROOT` | none | Required for SSH shell; absolute POSIX path of the remote Project root. |
| `HEPHAESTUS_ENV_LOCATION` | required | Location name used in a new Session's first-turn context. |
| `HEPHAESTUS_ENV_LATITUDE` | required | Latitude, `-90` to `90`. |
| `HEPHAESTUS_ENV_LONGITUDE` | required | Longitude, `-180` to `180`. |
| `HEPHAESTUS_ENV_TIMEZONE` | required | IANA timezone, used for time, lunar calendar, and Four Pillars calculations. |
| `HEPHAESTUS_WEATHER_PROVIDERS` | `open_meteo,wttr,met_no` | Fallback order of weather services for first-turn environment context. |
| `HEPHAESTUS_FIXED_PLUGINS` | `environment,session_summary` | Plugins always enabled on every Session. |
| `HEPHAESTUS_PROXY_URL` | none | Used only by `make deploy`: outbound proxy injected into the PM2 processes; nothing is injected when empty. Every outbound request uses it except DeepSeek's official API (`api.deepseek.com`) and the channels (QQ bot API and gateway, the notification webhook), which always connect directly. The local browser fetch tunnels every page, `http://` included, with `CONNECT` to the resolved IP, so an HTTP proxy must allow `CONNECT` to port 80 (Squid's default `deny CONNECT !SSL_ports` refuses it) and domain-based proxy rules do not apply to it; a SOCKS5 proxy has no such port limit. |
| `HEPHAESTUS_NO_PROXY` | `127.0.0.1,localhost` | Used only by `make deploy`: proxy exclusion list. |
| `HEPHAESTUS_DRAIN_TIMEOUT_SECONDS` | `1800` | How long a replaced API process keeps finishing its running sessions after a deploy before interrupting the rest, including background tool calls. |
| `HEPHAESTUS_INSTANCE_SLOT` | none | Fixed name for the process supervisor slot (set by `ecosystem.config.cjs`). A process restarted in the same slot replaces its crashed predecessor's registration, so that predecessor's runs are marked interrupted at once. |
| `HEPHAESTUS_HANDOFF_SOCKET` | `run/api-handoff.sock` | Unix socket through which the running API process hands its listening socket to the process replacing it, so a deploy drops no queued connection. Empty disables the handoff. |
| `HEPHAESTUS_WECOM_WEBHOOK_URL` | none | WeCom webhook that receives warning and error notifications. |
| `HEPHAESTUS_WEB_FETCH_PROVIDER` | `firecrawl` | Web fetch implementation: `firecrawl`, `local` or `deepseek`. DeepSeek is also the last fallback whenever `HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY` is set. |
| `HEPHAESTUS_FIRECRAWL_API_KEY` | required with Firecrawl | Firecrawl API key. |
| `HEPHAESTUS_WEB_FETCH_CHROME_PATH` | auto-detected | Chrome or Chromium path for local fetching. |
| `HEPHAESTUS_WEB_FETCH_MAX_CHARS` | `16000` | Cap on captured page text before it is summarized or truncated. |
| `HEPHAESTUS_WEB_FETCH_SUMMARY_MAX_CHARS` | `4000` | Maximum length of LLM-generated page digests. |
| `HEPHAESTUS_WEB_SEARCH_BRAVE_API_KEYS` | none | Comma-separated Brave Search API keys. |
| `HEPHAESTUS_WEB_SEARCH_TAVILY_API_KEYS` | none | Comma-separated Tavily API keys. |
| `HEPHAESTUS_WEB_SEARCH_SERPAPI_API_KEYS` | none | Comma-separated SerpAPI API keys. |
| `HEPHAESTUS_WEB_SEARCH_SERPAPI_ENGINE` | `google_light` | SerpAPI engine identifier. |
| `HEPHAESTUS_WEB_SEARCH_SEARXNG_BASE_URL` | none | Optional SearXNG instance URL. |
| `HEPHAESTUS_WEB_SEARCH_SUMMARY_MAX_CHARS` | `4000` | Maximum length of LLM-generated search digests. |
| `HEPHAESTUS_QQ_APP_ID` | none | Optional QQ Bot AppID; must be set together with the AppSecret. |
| `HEPHAESTUS_QQ_APP_SECRET` | none | QQ Bot AppSecret. |
| `HEPHAESTUS_QQ_USER_OPENID` | none | OpenID of the one QQ user allowed into this deployment; see [QQ Channel](#qq-channel) if left empty. |
| `HEPHAESTUS_CHANNEL_IMAGE_TEXT_WAIT_SECONDS` | `30` | How long an image-only message waits for a following text message. |
| `HEPHAESTUS_UPLOAD_TEXT_EXTENSIONS` | `md,markdown,txt,csv,json,yaml,yml,toml,xml` | Text extensions that may be included directly in the prompt. |
| `HEPHAESTUS_UPLOAD_IMAGE_EXTENSIONS` | `jpg,jpeg,png,gif,webp` | Extensions sent directly as vision input after MIME validation. |
| `HEPHAESTUS_UPLOAD_INLINE_TEXT_MAX_BYTES` | `10240` | Size cap for a text file injected directly into the prompt. |
| `HEPHAESTUS_UPLOAD_EXCERPT_HEAD_BYTES` | `4096` | Head excerpt bytes for oversized text files; non-text files contribute only path and metadata. |
| `HEPHAESTUS_UPLOAD_EXCERPT_TAIL_BYTES` | `2048` | Tail excerpt bytes for oversized text files. |
| `HEPHAESTUS_UPLOAD_FILE_MAX_BYTES` | `52428800` | Maximum size of one attachment. |
| `HEPHAESTUS_UPLOAD_TOTAL_MAX_BYTES` | `262144000` | Maximum total attachment size per message. |
| `HEPHAESTUS_UPLOAD_MAX_FILES` | `5` | Maximum attachments per message. |

The per-file limit cannot exceed the per-message total.

### Runaway output guard

Models occasionally fall into a degenerate loop, repeating the same text without ever returning a `finish_reason`. `max_tokens` doesn't stop this in time: the stream keeps writing until the 8-hour run timeout. The guard inspects the stream byte by byte, aborts the request once output is judged degenerate, and trims the repeated segment from the message so it is neither persisted nor fed back as context next turn. The truncated message is saved as `incomplete`, keeping the clean prefix from before the degeneration began.

Three checks run in increasing order of cost: single-byte runs, sliding-window compression ratio (which catches repeated phrases, not just repeated characters), and an absolute byte cap. All three apply to the content and the reasoning. Tool-call arguments skip the compression check. The window-ratio default has generous headroom: the worst 4 KB window of real text in this repository compresses to 28–64%, while degenerate output is far lower (0.61% for a repeated character, 1.53% for a repeated phrase, 3.56% for a repeated sentence). The 3.9% default sits above all three and about 7× below real text, so character, phrase, and sentence loops are all caught.

| Variable | Default | Description |
| --- | --- | --- |
| `HEPHAESTUS_LLM_REPETITION_GUARD_DISABLED` | `false` | Set to `true` to disable the guard entirely. |
| `HEPHAESTUS_LLM_REPETITION_MAX_CHAR_RUN` | `1024` | A run of identical bytes this long is judged degenerate. |
| `HEPHAESTUS_LLM_REPETITION_WINDOW_BYTES` | `4096` | Size of the trailing window for the compression check. |
| `HEPHAESTUS_LLM_REPETITION_MIN_BYTES` | `4096` | Channels shorter than this are not checked, so short replies are never affected. |
| `HEPHAESTUS_LLM_REPETITION_RATIO_PERCENT` | `3.9` | A window compressing below this percentage of its size is judged degenerate; decimals allowed. |
| `HEPHAESTUS_LLM_MAX_CHANNEL_BYTES` | `8388608` | Absolute cap per channel, for non-repetitive runaway output. |
| `HEPHAESTUS_LLM_STREAM_IDLE_TIMEOUT_SECONDS` | `120` | Abort a model stream that sends nothing for this long; `0` disables. |
| `HEPHAESTUS_LLM_MAX_RETRIES` | `2` | Retry a model request this many times after a transient connection failure or a retryable HTTP status (429, 500, 503, 529); `0` disables. A stream that hits the idle timeout before delivering any data is retried the same way; one that has delivered data is never retried. |
| `HEPHAESTUS_CHATRUN_MAX_EVENT_BYTES` | `16777216` | Cap on persisted streaming payload per run; exceeding it cancels the run. |
| `HEPHAESTUS_MAX_AUTO_RESUMES` | `0` | How many turns finished background work (subagents and async tool calls) may start in a row without another turn, such as one from you; `0` means no limit. Three failed or cancelled ones in a row always pause until the next other turn. |

The last one is a backstop: every streaming delta writes a `chat_run_events` row, so even an output source that bypasses the guards above cannot grow without bound. Normally the LLM guard fires first.

### System settings (no restart)

Most variables are read once at startup, so changing them needs a restart. Two groups can also be managed under **Configuration → System settings**, stored in the database and applied as soon as they are saved:

- **LLM providers** replace the `.env` backend of the same protocol (`deepseek`, `openai` for `HEPHAESTUS_DEFAULT_LOCAL_MODEL_*`, or `anthropic`) while enabled. One provider per protocol can be enabled; enabling another switches to it, and disabling it returns to `.env`. A saved change takes over once the models of the new backends have been listed, or after at most 10 seconds per backend; until then requests use the previous ones, and requests under way finish there. A `deepseek` provider uses the Anthropic Messages API when its base URL is blank (the official API) or ends in `/anthropic`, and Chat Completions otherwise, so `https://api.deepseek.com` selects Chat Completions on the official API. Model discovery and continuing an interrupted reply always use the URL without `/anthropic`. The base URL must not end in `/v1`, and its server must support the `/beta` route; if that server does not offer `deepseek-flash`, set the provider's default model, which serves internal calls (compression, summaries, job triggers) and identities without a `preferred_model`. An `anthropic` base URL must not end in `/v1` either. A record holds the *name* of the variable containing its key, which must match `HEPHAESTUS_..._API_KEY` and be set in `.env`; adding or changing a key still needs a restart. DeepSeek web search and web fetch keep using `HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY`.
- **Claude Code profiles** pair a settings file with a default model and a model list. New sessions use the profile named in the `profile` argument of `claude_code_run`, else the default profile, else the variables below. A session keeps the settings file and model it was created with, including across restarts, so editing a profile affects new sessions only; once a profile is deleted, its sessions cannot continue. Sessions without a profile follow the variables below: when the settings file there changes, they also switch to the model configured there.

Variables these settings can override start with `HEPHAESTUS_DEFAULT_`; editing one has no effect while a record overrides it. No other variable is affected by System settings.

At least one model backend must still be configured in `.env` for the process to start.

### Claude Code

The `claude_code` Tool Group (`claude_code_run`, `claude_code_continue`, `claude_code_fork`, `claude_code_sessions`, `claude_code_session_get`, `claude_code_stop`, `claude_code_models`) delegates coding tasks to the Claude Code CLI. Every call except `claude_code_models` names an absolute directory, checked against the same boundaries as file tools.

| Variable | Default | Description |
| --- | --- | --- |
| `HEPHAESTUS_CLAUDE_CODE_ENABLED` | `false` | Enable the tools (`.env.example` sets `true`). |
| `HEPHAESTUS_CLAUDE_CODE_ALLOW_SKIP_PERMISSIONS` | `false` | High-risk: run `execute` turns with `bypassPermissions`. When `false`, `execute` uses `acceptEdits`. Workflow runs always skip permissions. |
| `HEPHAESTUS_CLAUDE_CODE_CLI_PATH` | found on `PATH` | Claude Code CLI path. |
| `HEPHAESTUS_DEFAULT_CLAUDE_CODE_MODEL` | none | Default model; must be in `HEPHAESTUS_DEFAULT_CLAUDE_CODE_MODELS` when that is set. |
| `HEPHAESTUS_DEFAULT_CLAUDE_CODE_MODELS` | none | Comma-separated models the LLM may choose; any other name is rejected. Empty allows any name. |
| `HEPHAESTUS_DEFAULT_CLAUDE_CODE_SETTINGS` | none | Settings JSON passed to the CLI as `--settings`; supports `~/`. |
| `HEPHAESTUS_CLAUDE_CODE_IDLE_TIMEOUT_SECONDS` | `900` | Idle Claude Code sessions are evicted after this long. |
| `HEPHAESTUS_CLAUDE_CODE_MAX_SESSIONS` | `8` | Maximum live Claude Code sessions. |
| `HEPHAESTUS_CLAUDE_CODE_MAX_TURN_TIMEOUT_SECONDS` | `1800` | Timeout for a foreground turn. Background (`async`) turns may run for 12 hours, or for this long if it is higher. |

### Deprecated variables

`HEPHAESTUS_UPLOAD_OCR_IMAGE_MAX_BYTES`, `HEPHAESTUS_BAIDU_OCR_API_KEY`, and `HEPHAESTUS_BAIDU_OCR_SECRET_KEY` are deprecated and ignored. `HEPHAESTUS_POSTGRES_DSN` is a deprecated alias of `HEPHAESTUS_DATABASE_URL`; it still works but prints a notice at startup. So do the former names of the `HEPHAESTUS_DEFAULT_*` variables, without `DEFAULT_`.

## Subagents

With the `subagent` Tool Group enabled on a Concierge, the model gets these controlled delegation tools:

- `spawn`: start an independent child Session in the background and return a run ID immediately.
- `fork`: seed an independent child Session from the current conversation and wait for the result.
- `await`: wait for direct background tasks that existed at call time; select tasks with `run_ids` and return early with `timeout_seconds` (unfinished tasks are marked `still_running`).
- `subagent_list`: list tasks it delegated (optionally only running ones).
- `subagent_status`: check a task's state, latest output while running, or result when done, without waiting (partial output is kept on failure or stop).
- `subagent_steer`: send a new instruction to a running task, delivered at the next tool boundary; `interrupt` skips its next tool call.
- `subagent_stop`: stop a running task, keeping partial output.

These tools only operate on tasks the caller delegated directly. Subagent permission requests are auto-approved by default; a single run is capped at 8 hours.

Background results don't live only in memory. Completion events are persisted first; if the parent Session is running, the result is injected at the next model boundary; if the Session is idle, the system automatically resumes a turn so the parent agent can digest it.

## QQ Channel

Set `HEPHAESTUS_QQ_APP_ID` and `HEPHAESTUS_QQ_APP_SECRET` to enable the QQ C2C Channel; both must be provided. With none of the QQ variables set, no external Channel starts.

`HEPHAESTUS_QQ_USER_OPENID` restricts access to a single user. Leave it empty on first deployment: the bot then replies to any sender with their own OpenID and processes nothing, so you can copy the value into the config and restart.

Each QQ conversation processes messages serially and is bound to a persistent Session; when a conversation has no Session yet (its first message, or after its Session was deleted), one is created from the first Concierge by name. While a turn is running, commands that control it or only read (`/stop`, `/steer`, `/tasks`, `/interact`, `/goal`, `/btw`, `/status`, `/help`, `/ping`, `/list`, `/detail`, `/last`, `/replay`) are answered immediately; ordinary messages and all other commands wait for it to end. After a queued `/new`, `/clear`, `/fork`, `/cd`, or `/switch`, commands that depend on the Session (such as `/goal` and `/status`) wait for it too. Up to 16 messages can wait; further ones are rejected with a notice. `/new`, `/clear`, `/fork`, `/cd`, and Session switching update the binding. External Channels wait for the complete reply rather than forwarding model deltas; attachments are copied into the Session's Project, and files delivered by the agent can be sent back to QQ.

Permission requests are sent as separate prompts, and the next QQ reply is taken as the decision. `/new`, `/clear`, `/fork`, `/switch`, and `/cd` deny the request and then run; other slash commands do not answer it. Only a reply that is exactly `确认`, `yes`, `y`, or `1` (case-insensitive) approves; any other reply denies. **A request left unanswered for 30 seconds is approved automatically.** Replying `全部同意` or `approve all` enables auto-approval for the bound Session; `取消自动授权` or `cancel automatic approval` turns it off.

Turns that start automatically after a turn sent from QQ (goal continuations, background subagent and tool completions, and leftover steering) also send their replies, files, questions, and permission requests to that chat while it stays bound to the Session. Their permission requests are also approved automatically after 30 seconds, even if you are away. This is a deliberate trade-off of convenience over security; use tool groups to limit what such a Session can do. Automatic turns that follow a web turn stay in the web UI.

## Remote SSH shell

With `HEPHAESTUS_SHELL_BACKEND=ssh`, the existing `shell` tool runs remotely with the same name and parameters. The service uses the system `ssh` command with `BatchMode=yes`; configure authentication, host keys, ports, and `ProxyJump` via `~/.ssh/config` or an SSH agent before starting.

For the built-in Project `default-workspace`, the local file workspace and the remote shell workspace are intentionally separate:

```text
Local:  <HEPHAESTUS_PROJECTS_ROOT>/default-workspace
Remote: <HEPHAESTUS_SHELL_SSH_PROJECTS_ROOT>/default-workspace
```

Create and prepare the remote directory before enabling this. The SSH shell does not sync local Project files, uploads, or `AGENTS.md`; file tools still access the local Project. A relative `working_directory` is relative to the remote Project, and absolute paths are remote absolute paths. By default only the current remote Project and `/tmp` are allowed; set `HEPHAESTUS_PROJECT_ACCESS_OVERRIDE=true` to allow other remote paths.

## Deployment

In production, the frontend listens on port `5173` on all interfaces; the API stays bound to `127.0.0.1:9016` and is reached through Vite's same-origin `/api` proxy. `./scripts/install.sh` sets all of this up on a fresh machine. To deploy by hand, prepare Go, Node.js, PM2, and the production environment:

```sh
cp .env.example .env
# edit .env, then
make deploy
```

`make deploy` builds the backend and frontend, deploys the API without interrupting running sessions (below), restarts `hephaestus-web` under PM2, saves the PM2 process list, and verifies that local ports `9016` and `5173` are reachable. Re-run it after every `.env` change.

The API runs in two PM2 slots, `hephaestus-api-blue` and `hephaestus-api-green`, which take turns; `bin/active-slot` records the live one. A deploy builds the new version into the idle slot and starts it beside the live one; the new process takes over the old one's listening socket on port `9016` (through `HEPHAESTUS_HANDOFF_SOCKET`), so both accept connections from one queue. Once the new process answers, the old one is told to drain: it stops accepting traffic and hands over the job scheduler and QQ channel, but keeps executing the chat turns, subagents, workflows, and jobs it was running. Requests that touch those runs (live streams, cancel, steering, answers to questions and permission prompts) are forwarded to it by the new process. When its last run finishes, or after `HEPHAESTUS_DRAIN_TIMEOUT_SECONDS`, it exits and is removed from PM2. If a process dies mid-run and PM2 restarts it, its runs are marked interrupted within seconds; if it is not restarted, within about a minute.

Because both versions share the database during a drain, schema migrations must stay additive (backward compatible with the previous release). The first deploy after upgrading from a single `hephaestus-api` app replaces that app outright, interrupting its running sessions once. Deploying again while the previous deploy is still draining restarts that slot and interrupts what it had left.

Known limitations of the handoff:

- Replies to QQ messages whose turn is still running on the draining process are not delivered: the old process disconnects the channel when it hands it over, and the new process does not know about turns it is not running. The turn itself completes and is visible in the web UI.
- Liveness is judged by database heartbeats. If the database is unreachable for longer than 30 seconds, a process that is still running may be treated as dead once it comes back, and its active runs marked interrupted even though they keep executing.
- Outside PM2 (`make run`, systemd), set `HEPHAESTUS_INSTANCE_SLOT` to a fixed name. Without it, a process restarted after a crash cannot tell its dead predecessor's registration apart from a live peer, so that predecessor's runs block their sessions for about 30 seconds before they are marked interrupted.
- If a draining process crashes, PM2 restarts the old build in its slot; the deploy's watcher deletes it within a few seconds (see `bin/deploy-drain-watch.log`).

The `.env` in the repository root is the authoritative source of production configuration. At startup its values override same-named variables left over from PM2 or the parent process, so stale model URLs or keys are never reused. `make deploy-build` only builds, for cases where no restart is needed.

After deploying, `curl -s 127.0.0.1:9016/healthz` confirms the API is alive and shows its build version and process id.

Do not expose the HTTP listeners directly to the internet. Deploy behind a TLS-terminating reverse proxy that forwards `/api` to the frontend, and keep the backend port `9016` private. In that setup you must set `HEPHAESTUS_COOKIE_SECURE=true`, or session cookies won't carry the `Secure` attribute. The frontend uses SPA routing, so a production static host or reverse proxy must fall back to `index.html` for unknown non-`/api` routes.

For private remote access, use SSH forwarding:

```sh
ssh -N -L 5173:127.0.0.1:5173 user@server
```

Then open `http://127.0.0.1:5173`.

## Verification

```sh
make check   # go vet + golangci-lint + go test -race
make build
```

`make check` requires golangci-lint v1.64 or newer. `make test`, `make vet`, and `make lint` are also available individually. With `HEPHAESTUS_TEST_POSTGRES_DSN` set, `make test-integration` runs integration tests against a real Postgres.

Once running, `GET /healthz` returns the service status and build version without authentication; `./hephaestus --version` prints the same version.

## Design boundaries

- Hephaestus serves one trusted long-term user; it is not a multi-tenant collaboration platform.
- Login uses a challenge digest so the password is never sent in plaintext; after repeated failures a proof-of-work is required first. See [`SECURITY.md`](./SECURITY.md).
- A Project is a boundary for work context and file organization, not a multi-user security boundary.
- Chat history search does not depend on a vector database.
- Configuration, message branches, tool calls, and automated runs are preserved by preference, for review, debugging, and picking work back up.
- Files, shell, web fetching, and external Channels can all reach external systems; enable them with care for your deployment environment.

## Documentation

- [`docs/release/Hephaestus.md`](./docs/release/Hephaestus.md): full description of core concepts and the runtime model.
- [`SECURITY.md`](./SECURITY.md): threat model, authentication design, and deployment requirements.
- [`CONTRIBUTING.md`](./CONTRIBUTING.md): development environment, check commands, and configuration file conventions.
- [`CHANGELOG.md`](./CHANGELOG.md): release history.

## Acknowledgements

The initial `pkg/channels` implementation is adapted from PicoClaw's [`pkg/channels`](https://github.com/sipeed/picoclaw/tree/main/pkg/channels), under the MIT License.

Parts of the agent harness implementation reference DeepSeek's [`deepseek-harness`](https://github.com/deepseek-ai/deepseek-harness), under the MIT License.

The QQ Channel uses a fork of [GoQQBot](https://github.com/ProgramCX/GoQQBot), under the MIT License.

Full third-party copyright and license notices are in [`THIRD_PARTY_NOTICES.md`](./THIRD_PARTY_NOTICES.md). Hephaestus itself is released under the GNU GPL v3.
