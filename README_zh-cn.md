# Hephaestus

[English](./README.md) | 简体中文

> 为长期使用而生的个人 LLM Harness：让模型拥有身份、上下文、工具、记忆与可追溯的行动。

Hephaestus 是一个单用户 AI Agent 平台。它不把大语言模型当作一次性问答接口，而是提供一套可长期运行的 Agent 宿主环境：持久会话、分支历史、可组合的人格与上下文、受控工具调用、Project 工作区、自然语言工作流，以及后台子 Agent。

你可以把它当作自己的 AI 操作台：聊天只是入口；真正的核心是一个能够持续积累上下文、在明确边界内采取行动、并留下完整工作痕迹的 Agent runtime。

![会话侧栏](./docs/screenshots/session.jpg)

## 为什么是 Hephaestus

大模型本身只完成推理；实际可用的 Agent 还需要回答一组更难的问题：

- 这一轮模型是谁，它应遵循哪些长期原则？
- 它看见的是哪条对话分支，旧历史如何在窗口有限时继续可用？
- 它可以使用哪些工具，敏感操作谁来确认？
- 工具、工作流和并发委派的结果如何回到对话，而不丢失上下文？
- 当配置被修改、服务重启或回复中断时，运行痕迹如何保留？

Hephaestus 将这些问题收敛为一套清晰的运行模型：

```mermaid
flowchart LR
    U[用户 / Job / Workflow] --> S[Session 或执行上下文]
    S --> C[上下文组装]
    C --> A[Agent Loop]
    A --> L[LLM]
    L -->|最终回复| P[持久化与流式输出]
    L -->|Tool Calls| T[受控工具执行]
    T --> A
    T -->|委派| SA[Subagent]
    SA -->|完成事件| A

    R[Identity / Impression / Tool Group / Plugin] --> C
    H[分支历史 / Compression / Project] --> C
```

## 关键能力

### 可组合的 Agent 配方

每个 **Concierge** 是一个可复用的 Agent 配方，由以下部分按顺序组合：

- **Identity**：系统提示、注入消息、模型偏好与生成参数。
- **Impression**：长期背景、行为原则、角色设定或 few-shot 消息序列。
- **Tool Group**：以能力组形式向模型开放内置工具。
- **Plugin**：在模型调用和工具循环的生命周期中运行的平台扩展。

Session 从 Concierge 创建后拥有独立设置。你可以在不中断历史的前提下切换身份、启停 Impression、工具组或 Plugin。

### 真正的 Agent Tool Loop

每轮执行都由统一的 Agent Runner 驱动：调用模型、解析工具调用、执行工具、将结果写回模型上下文，再持续循环直至生成最终回答。工具调用具备作用域过滤、输出限额、审计记录与敏感操作确认，不是简单的 Function Calling 透传。

### 长期记忆，而非单线聊天记录

会话保存完整消息树，当前活跃分支由 `active_leaf_message_id` 决定。编辑、重新生成和从旧消息继续对话都会形成可回看的分支，而非覆盖原记录。上下文接近模型窗口时，平台压缩较早历史，同时保留近期原始消息和可继续对话的关键信息。

会话与消息可在 Project 内全文检索：网页界面可搜索当前 Project 的全部会话，模型也可通过 `chat_history` 工具组自行查找和读取旧对话。检索不依赖向量数据库，PostgreSQL 下由 `pg_trgm` 索引加速，SQLite 同样可用。

### 运行中可转向，中断不丢失

Agent 正在执行多步工具调用时，你不必等它跑完或整轮停止：

- **Steering**：用 `/steer <text>` 或界面中的转向控件追加指令，指令会在下一个工具调用边界注入。`normal` 模式让当前工具照常完成；`aggressive` 模式跳过即将执行的工具调用，并在 3 秒宽限期后中断仍在运行的工具（Shell 命令先发送 SIGTERM，再发送 SIGKILL），让模型先读到你的新指令。
- **中断保留**：`/stop` 或连接中断时，已生成的可见内容和已完成的工具交换都会保存，回复标记为未完成，之后可从该位置继续。若期间活跃分支已变化，结果会保留为可访问的非活跃分支。
- **可靠收尾**：取消会沿子 Agent 链路级联；若某次运行在宽限期后仍未响应取消，平台会强制结束该运行，避免会话一直卡在 `running`。

### 需要时主动提问

启用 `ask_questions` 工具组后，模型在缺少关键信息时可以一次提出一至五个问题，每个问题提供二至五个选项并始终允许自由输入，而不是自行猜测。敏感工具调用则走独立的授权确认流程，网页界面与 QQ Channel 中都可答复。

### 在界面中维护配置

网页端内置配置工作台，可直接新建、复制、编辑和删除 Identity、Impression、Tool Group、Concierge、Workflow 与 Job，保存前经过与启动时相同的完整校验。编辑 Identity 或 Impression 时，可以即时生成一条 AI 回复作为参考，确认效果后再保存。界面支持简体中文与英文，以及日间、夜间和跟随系统主题。

### Project 是 Agent 的工作现场

Project 将会话、上传文件和工作目录组织在一起。模型可以在受控范围内检索历史、处理附件、访问 Project 文件、搜索网页，或在显式启用后执行本地或远程 Shell 命令。

### Workflow、Job 与 Subagent

- **Workflow**：将一项可重复工作拆成顺序执行的自然语言步骤；每一步都是独立、可持久化的 Agent Tool Loop。
- **Job**：根据时间、会话活跃度和历史运行状态触发 Workflow。
- **Subagent**：支持前台 `fork` 或后台 `spawn` 委派；后台任务完成后以持久事件回流父会话，空闲会话也能自动恢复一轮处理结果。

![带工具调用的对话](./docs/screenshots/chat.jpg)

## 快速开始

全新的 macOS 或 Linux 机器可直接运行 `./scripts/install.sh`：它会自动安装缺失的依赖（Go、Node.js、PM2 等；macOS 需已安装 Homebrew，Linux 需 sudo），询问是否安装用于本地网页抓取的 Chrome/Chromium（可选；使用 `--yes` 时直接安装），交互式生成 `.env`，并通过 PM2 启动服务。完成后访问 `http://127.0.0.1:5173`。

| 选项 | 作用 |
| --- | --- |
| `--no-start` | 写完 `.env` 后停止。 |
| `--yes` | 不询问，直接安装缺失依赖。 |
| `--reconfigure` | 即使已有 `.env` 也重新生成，旧文件会备份。 |

以下为手动步骤。

### 前置条件

- Go 1.26.12 或更高（以 `go.mod` 为准）
- Node.js 22 或更高，以及 npm
- SQLite 或 PostgreSQL
- 至少一个可用模型提供方：DeepSeek API、OpenAI 兼容的本地模型服务，或 Anthropic Messages API 服务
- 托管部署（`make deploy`）另需 PM2、`nc`、`curl` 与 `flock`

Hephaestus 依赖一个带 `replace` 指令的 GoQQBot 分支，因此不支持 `go install`。请克隆仓库后构建：

```sh
git clone https://github.com/Cyvadra/hephaestus.git
cd hephaestus
make build-server
```

从仓库根目录配置环境变量。可以从 `.env.example` 开始：

```sh
cp .env.example .env
```

至少设置认证、数据库、环境位置，以及一个模型来源：

```dotenv
HEPHAESTUS_AUTH_USERNAME=your-name
HEPHAESTUS_AUTH_PASSWORD=choose-a-strong-password
HEPHAESTUS_JWT_SECRET=at-least-32-random-bytes
HEPHAESTUS_DATABASE_URL=sqlite://./data/hephaestus.db

# 二选一：DeepSeek 或本地 OpenAI-compatible 服务
HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY=your-api-key
# HEPHAESTUS_DEFAULT_LOCAL_MODEL_URL=http://127.0.0.1:11434/v1

# 网页抓取默认使用 Firecrawl；设为 local 则改用本地无头 Chrome
HEPHAESTUS_FIRECRAWL_API_KEY=your-firecrawl-key
# HEPHAESTUS_WEB_FETCH_PROVIDER=local

HEPHAESTUS_ENV_LOCATION=My Workspace
HEPHAESTUS_ENV_LATITUDE=39.9042
HEPHAESTUS_ENV_LONGITUDE=116.4074
HEPHAESTUS_ENV_TIMEZONE=Asia/Shanghai
```

JWT 密钥可用 `openssl rand -hex 32` 生成。

启动 API：

```sh
go run ./cmd/hephaestus
```

默认监听 `http://127.0.0.1:9016`，Swagger API 文档位于：

```text
http://127.0.0.1:9016/swagger/index.html
```

在另一个终端启动网页界面：

```sh
cd frontend
npm install
npm run dev
```

默认访问地址：

```text
http://127.0.0.1:5173
```

## 首次使用

1. 创建一个 Project 和 Session。
2. 选择 Concierge，或直接使用默认通用助理。
3. 开始对话；模型会在当前 Session 的身份、上下文、Project 和工具边界内执行。
4. 用斜杠命令查看或调整当前运行环境。

命令在本地处理，不会写入聊天记录。多数命令不会发送给模型，例外是：`/goal <条件>` 会启动一轮对话，`/edit` 会重新发送编辑后的消息，`/steer` 会把内容追加到运行中的任务，`/btw` 会向模型临时提问但不保存。在 Web 输入框中键入 `/` 即可弹出带说明的命令列表（新会话或主任务流式输出期间同样可用；`/btw` 本身需要已有对话），继续输入会高亮匹配项。`/btw` 的回答以可关闭卡片的形式显示在对话最底部。

悬停在用户消息上可使用「总结到此处」（新建一个截止到该消息之前的会话并压缩其历史，该消息预填到输入框，原会话不变）或「从此处开始总结」（在当前会话中压缩该消息及其后的全部内容）。仅压缩发送给模型的上下文；消息仍完整保留。对话中每段被压缩的内容（包括 `/compact` 与自动压缩产生的）显示为一张摘要卡片，可就地展开原始消息；聊天顶部的「精简 / 完整」可统一折叠或显示全部消息。

| 命令 | 作用 |
| --- | --- |
| `/help`、`/ping` | 查看命令帮助或服务连通性。 |
| `/status` | 查看当前身份、Project、上下文估算和近期告警。 |
| `/compact` | 立即压缩较早的对话上下文；若上下文已较小且最近已压缩过，则跳过。 |
| `/goal <条件>` | 持续工作直到条件满足：每轮结束后依据对话内容检查，最多自动继续 5 轮，随后暂停并等待你的下一条消息。`/goal` 查看状态，`/goal clear` 清除目标，`/stop` 暂停目标。 |
| `/btw <问题>` | 基于截至上一条已完成 assistant message 的上下文追问一次，问答均不落盘、不启用工具，并可在主任务流式输出期间并行执行。 |
| `/tasks`、`/tasks stop <id>` | 列出当前 Session 的后台工具调用，或停止其中一个。 |
| `/list <kind>`、`/detail <kind> <id>` | 浏览配置、会话、Project、Workflow 与 Job。 |
| `/switch` | 切换 Identity、Concierge、Project 或其他 Session。 |
| `/activate`、`/deactivate`（别名 `/enable`、`/disable`） | 调整当前 Session 的 Impression、Tool Group 或非固定 Plugin。 |
| `/clear [true\|false]` | 以源 Concierge 当前的默认设置新建会话；`true` 同时归档当前会话。 |
| `/new [concierge\|project]` | 沿用当前 Session 设置新建会话。指定 Concierge 时，在当前 Project 使用其默认设置；指定 Project 时，沿用当前 Concierge 与设置。优先匹配 Concierge，可用名称、昵称或 `/list` 中的 `#序号`。 |
| `/fork` | 将截至最后一条已完成回复的对话复制为新会话，并切换过去。 |
| `/cd` | 返回该聊天的上一个会话，重复执行可来回切换；仅限外部 Channel。 |
| `/stop` | 请求停止当前运行。 |
| `/steer [normal\|aggressive] <text>` | 向运行中的任务追加指令；`/steer cancel` 撤回尚未送达的指令。 |
| `/edit [n] <text>` | 编辑倒数第 `n` 条用户消息并重新发送，原记录保留为分支；`n` 默认为 1。 |
| `/last [count]`、`/replay [count]` | 重新发送最近的助手回复或最近几轮对话，便于在外部 Channel 中回看。 |
| `/interact approve\|deny` | 对敏感操作给出明确授权或拒绝。 |
| `/interact auto-approve` | 为当前 Session 开启自动授权（随 Session 保存，重启后仍生效）；`cancel-auto-approve` 关闭。 |

`/list <kind>` 显示的条目可以使用序号（如 `1` 或 `#1`）引用；`/switch session <ordinal|#session-id>` 可切换到另一条持久 Session。

## 运行模型

### 配置层与运行层

`config/` 中的 Identity、Impression、Tool Group、Concierge、Workflow 和 Job 是可读、可版本管理的基线配置。启动时，这些模板会同步至数据库；之后的运行时修改会被完整校验，并原子地用于新一轮执行。

配置变更不会悄悄改变已经开始的 Workflow 或 Job。运行会捕获自己的定义，保证执行记录可以解释和回看。

### Session 上下文

每次模型调用前，系统会构建当前有效上下文：

```text
渲染后的 Identity
+ Identity 注入消息
+ 有序 Impression
+ Plugin 注入内容
+ 当前分支可用的 Compression
+ 当前分支近期历史
+ Project 与附件上下文
+ 本轮用户输入
+ 当前允许的工具定义
```

这也是 Hephaestus 与“把聊天记录原样塞回模型”的区别：模型看见的身份、记忆与能力始终来自明确的配置与运行状态。

### 工具、网页与附件

内置工具组覆盖聊天历史检索（`chat_history`）、Project 管理（`project`）、文件交付与本地图像查看（`basic` 中的 `send_file` 和 `view_image`）、向用户提问（`ask_questions`）、网页搜索与获取（`web`）、Shell（`shell`）、子 Agent 委派（`subagent`），以及把编程任务委派给 Claude Code CLI（`claude_code`，见 [Claude Code](#claude-code)）。新建的 Project 目录会附带一份 `AGENTS.md` 骨架，用于记录该工作区的约定。`web_search` 在设置了 `HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY` 时固定查询 DeepSeek 搜索，否则查询 DuckDuckGo 与 Sogou；配置后会再加入 Brave 或 Tavily 之一，并在约 40% 的搜索中加入 SerpAPI 或 SearXNG；`web_fetch` 默认经由 Firecrawl，并可回退到本地无头浏览器。

`view_image` 仅接受本地 `path`，支持 JPEG、PNG、GIF（将首帧按原始偏移绘制到透明的逻辑尺寸画布上）和静态 WebP。动画 WebP 会被明确拒绝；请先转换为 PNG、JPEG 或 GIF。图像会在不放大的前提下缩放至横向/正方形 1280×768 或纵向 768×1280 范围内，保留透明度，不修改或交付源文件。处理后的图像会保留在模型历史中，直到常规压缩移除相应工具消息；需要模型及提供商支持视觉输入。远程 Shell 后端不可使用此工具。

一条用户消息最多可附带五个附件。允许的小文本文件会直接进入本轮提示词；JPEG、PNG、GIF、WebP 可作为视觉输入发送给当前模型；其他文件仍会保存在 Project 中并保留受控引用。

Shell 默认关闭。启用后，高风险操作会要求确认。`/interact auto-approve` 保存在数据库中的 Session 上：对所有 API 进程生效，重启后仍然保持，直到执行 `/interact cancel-auto-approve`。

#### 后台工具调用

可能运行数分钟的工具（`shell`、`claude_code_run`、`claude_code_continue`）支持 `async: true`：调用立即返回 `task_id`，并在本轮结束后继续运行。结果会持久化，并以与子 Agent 相同的方式回流：运行中的轮次在下一次模型调用前收到，空闲会话则自动开启一轮来处理。只要存在此类工具，就会附带 `tool_task` 工具，用于列出任务、读取进度与完整结果、等待或停止任务。

- 需要授权的调用会在转入后台之前请求授权，此时当前轮次仍能显示提示。
- 每个会话最多同时运行 8 个后台调用。取消某一轮会停止该轮启动的调用，也可用 `/tasks stop <id>` 停止单个调用；被停止的调用会在会话的下一轮中告知，但不会为此开启新一轮。因重启而中断的调用会以 `interrupted` 状态通知会话。
- 部署时，超过 `HEPHAESTUS_DRAIN_TIMEOUT_SECONDS`（默认 30 分钟）仍在运行的后台调用会被中断。若需让更长的任务在部署后继续运行，请调大该值；被替换的进程会保留到任务结束或达到上限。任务只能安全度过一次部署：若该进程仍在排空时再次部署，其槽位会被重启，剩余任务将被中断。
- 后台 shell 命令会一直运行到退出、超时（未设置 `timeout_seconds` 时为 15 分钟，最长 12 小时）或被停止；若需要输入，则以 `awaiting_input` 状态结束，并附带用于应答的 `session_id`。
- 工作流步骤与子 Agent 会话没有可供唤醒的后续轮次，因此不提供 `async`。
- 新工具接入时，实现 `AsyncCapable() bool` 并响应 context 取消即可，其余由运行时处理。需要请求授权的工具再实现 `Prepare`；如需保留恢复工作所用的 ID，可调用 `toolkit.ReportDetail`。

## 内置 Plugin

Plugin 在模型调用与工具循环的生命周期中运行。`HEPHAESTUS_FIXED_PLUGINS` 列出的 Plugin 对每个 Session 固定启用且不可停用，其余可在 Concierge 或 Session 中按需开关。

| 名称 | 作用 |
| --- | --- |
| `environment` | 在首条消息中注入时间、地点和天气等基础环境信息。 |
| `metaphysics` | 在首条消息中注入黄历、四柱和奇门遁甲等玄学信息。 |
| `session_summary` | 自动生成并定期更新会话标题和摘要。 |
| `storyline_status` | 在每条助手回复后追加当前剧情状态。 |
| `traditional-cc` | 将首条用户消息的简体中文转换为繁体中文。 |
| `options` | 在回复后生成可选的下一条用户消息建议。 |

## 配置参考

后端从环境变量读取配置。工作目录中存在 `.env` 时，会先清空继承来的全部 `HEPHAESTUS_*` 变量，只使用文件中的值（唯一例外是进程管理器提供的 `HEPHAESTUS_INSTANCE_SLOT`），因此 shell 中的 `export` 不会覆盖 `.env`。下表中“必需”代表对应功能启用时必须提供。

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `HEPHAESTUS_AUTH_USERNAME` | 必需 | 单用户登录名。 |
| `HEPHAESTUS_AUTH_PASSWORD` | 必需 | 单用户登录密码；按设计以明文保存在 `.env`，请限制文件权限。 |
| `HEPHAESTUS_JWT_SECRET` | 必需 | 至少 32 字节的 JWT 签名密钥；不要复用登录密码。 |
| `HEPHAESTUS_DATABASE_URL` | 必需 | 会话、历史、配置和运行数据；本地可用 `sqlite://./data/hephaestus.db`。 |
| `HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY` | 未配置本地模型或 Anthropic 时必需 | 启用 DeepSeek 模型（经由 `https://api.deepseek.com/anthropic` 的 Anthropic Messages API）、DeepSeek 网页搜索，以及以 DeepSeek 作为网页抓取实现。 |
| `HEPHAESTUS_DEFAULT_LOCAL_MODEL_URL` | 无 | OpenAI-compatible 本地模型服务地址。 |
| `HEPHAESTUS_DEFAULT_LOCAL_MODEL_API_KEY` | 无 | 本地模型服务的可选 API Key。 |
| `HEPHAESTUS_DEFAULT_ANTHROPIC_URL` | 无 | Anthropic Messages API 服务地址（不含 `/v1`），如 `https://api.anthropic.com`。 |
| `HEPHAESTUS_DEFAULT_ANTHROPIC_API_KEY` | 无 | Anthropic 后端的 API Key。 |
| `HEPHAESTUS_DEFAULT_ANTHROPIC_WORKSPACE` | 无 | 可选 workspace ID，未限定单一 workspace 的 Key 需要设置。 |
| `HEPHAESTUS_DEFAULT_ANTHROPIC_MODELS` | 无 | 可选，逗号分隔的模型名，用于不提供 models 接口的服务。 |
| `HEPHAESTUS_CONFIG_DIR` | `./config` | 默认 Registry 模板目录。 |
| `HEPHAESTUS_LISTEN_ADDR` | `127.0.0.1:9016` | API 监听地址。`make deploy` 与前端代理固定使用 `9016` 端口；改用其他端口时，需同时修改 `scripts/deploy.sh` 与 `frontend/vite.config.ts`。 |
| `HEPHAESTUS_COOKIE_SECURE` | `false` | 由反向代理终止 HTTPS 时设为 `true`，会话 Cookie 才会带上 `Secure`。 |
| `HEPHAESTUS_PROJECTS_ROOT` | `./data/projects` | Project 目录根路径，支持 `~`。 |
| `HEPHAESTUS_PROJECT_ACCESS_OVERRIDE` | `false` | 允许文件工具访问 Project 与系统临时目录外的路径。 |
| `HEPHAESTUS_SHELL_ENABLED` | `false` | 是否启用 Shell 工具。 |
| `HEPHAESTUS_SHELL_BACKEND` | `local` | Shell 目标：`local` 或 `ssh`。 |
| `HEPHAESTUS_SHELL_SSH_DESTINATION` | 无 | SSH Shell 启用时必需；可为 SSH config 别名或 `user@host`。 |
| `HEPHAESTUS_SHELL_SSH_PROJECTS_ROOT` | 无 | SSH Shell 启用时必需；远端 Project 根目录的绝对 POSIX 路径。 |
| `HEPHAESTUS_ENV_LOCATION` | 必需 | 新 Session 首轮上下文中的位置名称。 |
| `HEPHAESTUS_ENV_LATITUDE` | 必需 | 环境纬度，范围 `-90` 至 `90`。 |
| `HEPHAESTUS_ENV_LONGITUDE` | 必需 | 环境经度，范围 `-180` 至 `180`。 |
| `HEPHAESTUS_ENV_TIMEZONE` | 必需 | IANA 时区，用于时间、农历与四柱计算。 |
| `HEPHAESTUS_WEATHER_PROVIDERS` | `open_meteo,wttr,met_no` | 首轮环境上下文使用的天气服务回退顺序。 |
| `HEPHAESTUS_FIXED_PLUGINS` | `environment,session_summary` | 每个 Session 固定启用、不可停用的 Plugin。 |
| `HEPHAESTUS_PROXY_URL` | 无 | 仅供 `make deploy`：为 PM2 进程注入出站代理；留空则不注入。除 DeepSeek 官方 API（`api.deepseek.com`）与 Channel（QQ 机器人 API 及网关、通知 webhook）始终直连外，所有出站请求都走该代理。本地浏览器抓取对每个页面（包括 `http://`）都以 `CONNECT` 连接解析出的 IP，因此 HTTP 代理须允许 `CONNECT` 到 80 端口（Squid 默认的 `deny CONNECT !SSL_ports` 会拒绝），且按域名的代理规则对其不生效；SOCKS5 代理没有端口限制。 |
| `HEPHAESTUS_NO_PROXY` | `127.0.0.1,localhost` | 仅供 `make deploy`：代理排除列表。 |
| `HEPHAESTUS_DRAIN_TIMEOUT_SECONDS` | `1800` | 部署后被替换的 API 进程继续完成运行中会话的最长时间，超时后中断剩余任务（包括后台工具调用）。 |
| `HEPHAESTUS_INSTANCE_SLOT` | 无 | 进程管理器槽位的固定名称（由 `ecosystem.config.cjs` 设置）。在同一槽位重启的进程会替换崩溃前任的注册，使前任的运行立即被标记为已中断。 |
| `HEPHAESTUS_HANDOFF_SOCKET` | `run/api-handoff.sock` | 运行中的 API 进程通过该 Unix 套接字把监听套接字移交给接替它的进程，使部署不丢弃任何排队中的连接。留空则禁用移交。 |
| `HEPHAESTUS_WECOM_WEBHOOK_URL` | 无 | 接收警告和错误通知的企业微信 Webhook。 |
| `HEPHAESTUS_WEB_FETCH_PROVIDER` | `firecrawl` | 网页抓取实现：`firecrawl`、`local` 或 `deepseek`。设置了 `HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY` 时，DeepSeek 也会作为最后的备用。 |
| `HEPHAESTUS_FIRECRAWL_API_KEY` | 使用 Firecrawl 时必需 | Firecrawl API Key。 |
| `HEPHAESTUS_WEB_FETCH_CHROME_PATH` | 自动检测 | 本地抓取使用的 Chrome 或 Chromium 路径。 |
| `HEPHAESTUS_WEB_FETCH_MAX_CHARS` | `16000` | 页面捕获文本上限，之后会摘要或截断。 |
| `HEPHAESTUS_WEB_FETCH_SUMMARY_MAX_CHARS` | `4000` | LLM 生成页面摘要的最大长度。 |
| `HEPHAESTUS_WEB_SEARCH_BRAVE_API_KEYS` | 无 | 逗号分隔的 Brave Search API Key。 |
| `HEPHAESTUS_WEB_SEARCH_TAVILY_API_KEYS` | 无 | 逗号分隔的 Tavily API Key。 |
| `HEPHAESTUS_WEB_SEARCH_SERPAPI_API_KEYS` | 无 | 逗号分隔的 SerpAPI API Key。 |
| `HEPHAESTUS_WEB_SEARCH_SERPAPI_ENGINE` | `google_light` | SerpAPI 搜索引擎标识。 |
| `HEPHAESTUS_WEB_SEARCH_SEARXNG_BASE_URL` | 无 | 可选 SearXNG 服务地址。 |
| `HEPHAESTUS_WEB_SEARCH_SUMMARY_MAX_CHARS` | `4000` | LLM 生成搜索摘要的最大长度。 |
| `HEPHAESTUS_QQ_APP_ID` | 无 | 可选 QQ Bot AppID；必须与 AppSecret 同时设置。 |
| `HEPHAESTUS_QQ_APP_SECRET` | 无 | QQ Bot AppSecret。 |
| `HEPHAESTUS_QQ_USER_OPENID` | 无 | 被允许接入此单用户部署的 QQ 用户 OpenID；留空时见下方 QQ Channel 一节。 |
| `HEPHAESTUS_CHANNEL_IMAGE_TEXT_WAIT_SECONDS` | `30` | 纯图片消息等待随后文字消息的时长。 |
| `HEPHAESTUS_UPLOAD_TEXT_EXTENSIONS` | `md,markdown,txt,csv,json,yaml,yml,toml,xml` | 可直接纳入提示词的文本扩展名。 |
| `HEPHAESTUS_UPLOAD_IMAGE_EXTENSIONS` | `jpg,jpeg,png,gif,webp` | 经 MIME 校验后可直接作为视觉输入的扩展名。 |
| `HEPHAESTUS_UPLOAD_INLINE_TEXT_MAX_BYTES` | `10240` | 可直接注入提示词的单个文本文件大小上限。 |
| `HEPHAESTUS_UPLOAD_EXCERPT_HEAD_BYTES` | `4096` | 超过上限的文本文件注入的开头摘录字节数；非文本文件只注入路径与元数据。 |
| `HEPHAESTUS_UPLOAD_EXCERPT_TAIL_BYTES` | `2048` | 超过上限的文本文件注入的结尾摘录字节数。 |
| `HEPHAESTUS_UPLOAD_FILE_MAX_BYTES` | `52428800` | 单个附件最大大小。 |
| `HEPHAESTUS_UPLOAD_TOTAL_MAX_BYTES` | `262144000` | 单条消息全部附件最大大小。 |
| `HEPHAESTUS_UPLOAD_MAX_FILES` | `5` | 单条消息最多附件数。 |

单文件上限不能超过单条消息附件总上限。

### 失控输出保护

模型偶尔会陷入退化循环，不断重复同一段字符且不返回 `finish_reason`。此时 `max_tokens`
无法及时止损：流式响应会一直写入，直到 8 小时的运行超时。守卫在流式读取过程中逐字节检测，
一旦判定为退化即中止请求，并把重复片段从消息中截去，使其不会被持久化、也不会在下一轮作为
上下文回灌给模型。被截断的消息以 `incomplete` 状态保存，保留退化开始之前的干净前缀。

三重检测按开销从低到高依次执行：单字节重复、滑动窗口压缩率（可捕获重复短语，而非仅重复
字符）、以及绝对字节上限。content 与 reasoning 执行全部三项；工具调用的参数不做压缩率检测。窗口压缩率的默认
阈值有较大余量：本仓库真实文本的最差 4KB 窗口压缩率为 28%~64%，而退化输出远低于此
（重复单字符 0.61%、重复短语 1.53%、重复整句 3.56%）。默认 3.9% 高于全部三者、
又距真实文本约 7 倍余量，因此单字符、短语与整句三种循环都能捕获。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `HEPHAESTUS_LLM_REPETITION_GUARD_DISABLED` | `false` | 设为 `true` 完全关闭守卫。 |
| `HEPHAESTUS_LLM_REPETITION_MAX_CHAR_RUN` | `1024` | 连续相同字节达到该长度即判定退化。 |
| `HEPHAESTUS_LLM_REPETITION_WINDOW_BYTES` | `4096` | 压缩率检测所用的尾部窗口大小。 |
| `HEPHAESTUS_LLM_REPETITION_MIN_BYTES` | `4096` | 低于该长度的通道不做任何检测，短回复不会误伤。 |
| `HEPHAESTUS_LLM_REPETITION_RATIO_PERCENT` | `3.9` | 窗口压缩后小于原大小该百分比即判定退化，可用小数。 |
| `HEPHAESTUS_LLM_MAX_CHANNEL_BYTES` | `8388608` | 单个通道的绝对上限，用于非重复型的失控输出。 |
| `HEPHAESTUS_LLM_STREAM_IDLE_TIMEOUT_SECONDS` | `120` | 模型流在该时长内没有任何数据即中止；`0` 表示关闭。 |
| `HEPHAESTUS_LLM_MAX_RETRIES` | `2` | 模型请求遇到临时连接失败或可重试的 HTTP 状态码（429、500、503、529）时最多重试的次数；`0` 表示不重试。流在收到任何数据前触发空闲超时，同样会重试；已经收到数据的流不会重试。 |
| `HEPHAESTUS_CHATRUN_MAX_EVENT_BYTES` | `16777216` | 单次运行持久化的流式载荷上限；超出即取消该运行。 |
| `HEPHAESTUS_MAX_AUTO_RESUMES` | `0` | 后台工作（子 Agent 与异步工具调用）完成后，在没有其他轮次（如你的消息）的情况下最多连续自动开启的轮次数；`0` 表示不限。连续三次失败或被取消时总会暂停，直到出现其他轮次。 |

最后一项是兜底：每个流式增量都会写入一行 `chat_run_events`，因此即使有绕过上述守卫的
输出源，也不会无限增长。正常情况下 LLM 守卫会先触发。

### 系统设置（无需重启）

大多数变量只在启动时读取一次，修改后需要重启。以下两类也可在 **配置管理 → 系统设置** 中管理，保存在数据库中，保存后立即生效：

- **模型服务**：启用后替代 `.env` 中同一协议的设置（`deepseek`、对应 `HEPHAESTUS_DEFAULT_LOCAL_MODEL_*` 的 `openai`，或 `anthropic`）。每种协议只能启用一个；启用另一个即完成切换，停用则恢复使用 `.env`。保存后先获取新服务的模型列表（每个服务最多等待 10 秒）再切换，此前的请求仍使用原服务，进行中的请求也在原服务上完成。`deepseek` 的地址留空（官方 API）或以 `/anthropic` 结尾时使用 Anthropic Messages API，否则使用 Chat Completions；因此填写 `https://api.deepseek.com` 即可在官方 API 上改用 Chat Completions。获取模型列表与继续生成被中断的回复始终使用去掉 `/anthropic` 的地址。地址不能以 `/v1` 结尾，且服务须支持 `/beta` 路径；若该服务不提供 `deepseek-flash`，须填写默认模型，用于内部调用（压缩、总结、Job 触发器生成）及未设置 `preferred_model` 的身份。`anthropic` 的地址同样不能以 `/v1` 结尾。记录中只保存密钥所在的**变量名**，须形如 `HEPHAESTUS_..._API_KEY` 并已在 `.env` 中设置；新增或更换密钥仍需重启。DeepSeek 网页搜索与抓取始终使用 `HEPHAESTUS_DEFAULT_DEEPSEEK_API_KEY`。
- **Claude Code Profile**：由 settings 文件、默认模型与模型列表组成。新会话依次采用 `claude_code_run` 的 `profile` 参数、默认 Profile、下文的环境变量。会话始终使用创建时的 settings 文件与模型，重启后也不变，因此修改 Profile 只影响新会话；Profile 删除后，其会话无法继续。未使用 Profile 的会话跟随下文的环境变量：其中的 settings 文件变更后，会话也改用环境变量中的模型。

可被上述设置覆盖的变量统一以 `HEPHAESTUS_DEFAULT_` 开头；有记录覆盖时，修改这些变量不会生效。其他变量不受系统设置影响。

`.env` 中仍须至少配置一个模型后端，进程才能启动。

### Claude Code

`claude_code` 工具组（`claude_code_run`、`claude_code_continue`、`claude_code_fork`、`claude_code_sessions`、`claude_code_session_get`、`claude_code_stop`、`claude_code_models`）把编程任务委派给 Claude Code CLI。除 `claude_code_models` 外，每次调用都要指定一个绝对目录，并按文件工具相同的边界校验。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `HEPHAESTUS_CLAUDE_CODE_ENABLED` | `false` | 启用这些工具（`.env.example` 中为 `true`）。 |
| `HEPHAESTUS_CLAUDE_CODE_ALLOW_SKIP_PERMISSIONS` | `false` | 高风险：`execute` 回合以 `bypassPermissions` 运行；为 `false` 时使用 `acceptEdits`。工作流运行总是跳过授权。 |
| `HEPHAESTUS_CLAUDE_CODE_CLI_PATH` | 从 `PATH` 查找 | Claude Code CLI 路径。 |
| `HEPHAESTUS_DEFAULT_CLAUDE_CODE_MODEL` | 无 | 默认模型；设置了 `HEPHAESTUS_DEFAULT_CLAUDE_CODE_MODELS` 时必须在其中。 |
| `HEPHAESTUS_DEFAULT_CLAUDE_CODE_MODELS` | 无 | 逗号分隔、可供 LLM 选择的模型，其他名称会被拒绝；留空则不限制。 |
| `HEPHAESTUS_DEFAULT_CLAUDE_CODE_SETTINGS` | 无 | 以 `--settings` 传给 CLI 的配置 JSON，支持 `~/`。 |
| `HEPHAESTUS_CLAUDE_CODE_IDLE_TIMEOUT_SECONDS` | `900` | 空闲 Claude Code 会话的回收时间。 |
| `HEPHAESTUS_CLAUDE_CODE_MAX_SESSIONS` | `8` | 同时存活的 Claude Code 会话上限。 |
| `HEPHAESTUS_CLAUDE_CODE_MAX_TURN_TIMEOUT_SECONDS` | `1800` | 前台单回合超时。后台（`async`）回合最长可运行 12 小时；若此值更大，则以此值为准。 |

### 已废弃变量

`HEPHAESTUS_UPLOAD_OCR_IMAGE_MAX_BYTES`、`HEPHAESTUS_BAIDU_OCR_API_KEY` 与 `HEPHAESTUS_BAIDU_OCR_SECRET_KEY` 已废弃并会被忽略。`HEPHAESTUS_POSTGRES_DSN` 是 `HEPHAESTUS_DATABASE_URL` 的废弃别名，仍可用但启动时会打印提示；`HEPHAESTUS_DEFAULT_*` 变量不带 `DEFAULT_` 的旧名称同样如此。

## Subagent

在 Concierge 中启用 `subagent` Tool Group 后，模型可以获得以下受控委派工具：

- `spawn`：后台启动独立 Child Session，并立即返回运行 ID。
- `fork`：从当前对话播种独立 Child Session，并等待结果。
- `await`：等待调用时已存在的直属后台任务；可用 `run_ids` 指定任务，用 `timeout_seconds` 提前返回（未完成的任务标记 `still_running`）。
- `subagent_list`：列出自己委派的任务（可只看运行中的）。
- `subagent_status`：不等待地查看任务状态、运行中的最新输出，或完成后的结果（失败或停止时保留部分输出）。
- `subagent_steer`：向运行中的任务发送新指令，于下一个工具边界送达；`interrupt` 会跳过其下一次工具调用。
- `subagent_stop`：停止运行中的任务，部分输出保留。

以上工具只能操作调用者直接委派的任务。Subagent 的权限请求默认自动批准；单轮运行上限为 8 小时。

后台任务的结果不会只停留在临时内存。完成事件会先持久化；若父 Session 正在运行，结果会在下一次模型边界注入；若 Session 空闲，系统会自动恢复一轮，让父 Agent 消化这项新信息。

## QQ Channel

设置 `HEPHAESTUS_QQ_APP_ID` 与 `HEPHAESTUS_QQ_APP_SECRET` 即可启用 QQ C2C Channel，两者必须同时提供。三项都不设置时，应用不会启动外部 Channel。

`HEPHAESTUS_QQ_USER_OPENID` 限定唯一允许接入的用户。首次部署时可以留空：此时 Bot 会向任何发信人回复其自己的 OpenID 且不处理消息，便于取得该值后填回配置并重启。

每个 QQ 会话会串行处理消息并绑定一个持久 Session；尚未绑定 Session 时（首次消息，或所绑定的 Session 已被删除），使用按名称排序的第一个 Concierge 创建。任务运行期间，控制任务或只读的命令（`/stop`、`/steer`、`/tasks`、`/interact`、`/goal`、`/btw`、`/status`、`/help`、`/ping`、`/list`、`/detail`、`/last`、`/replay`）会立即响应；普通消息与其他命令则等待任务结束。若已有 `/new`、`/clear`、`/fork`、`/cd` 或 `/switch` 在排队，之后发送的依赖 Session 的命令（如 `/goal`、`/status`）也会等待其完成。最多可有 16 条消息排队，超出时会提示并拒收。`/new`、`/clear`、`/fork`、`/cd` 和 Session 切换会更新该绑定。外部 Channel 等待完整回复而不转发模型增量；附件会复制到 Session 的 Project，Agent 交付的文件也可回传到 QQ。

权限请求作为独立提示发送，下一条 QQ 回复将作为决定。`/new`、`/clear`、`/fork`、`/switch` 与 `/cd` 会拒绝请求，随后执行；其他斜杠命令不会答复请求。只有恰好为 `确认`、`yes`、`y` 或 `1`（不区分大小写）的回复会批准请求，其他回复一律拒绝。**30 秒内未答复的请求会被自动批准。** 回复 `全部同意` 或 `approve all` 会为绑定的 Session 开启自动授权，回复 `取消自动授权` 或 `cancel automatic approval` 将其关闭。

由 QQ 消息引发的后续自动轮次（目标续跑、后台子 Agent 与工具完成通知、未送达的转向指令）也会把回复、文件、提问与权限请求发送到该 QQ 会话，前提是它仍绑定同一 Session。这些轮次的权限请求同样会在 30 秒未答复后自动批准，即使你不在场。这是有意的取舍：便利优先于安全；如需限制此类 Session 的能力，请通过工具组控制。由网页轮次引发的自动轮次只在网页界面中显示。

## 远程 SSH Shell

设置 `HEPHAESTUS_SHELL_BACKEND=ssh` 后，既有的 `shell` 工具会在远端执行，工具名称和参数不变。服务通过系统 `ssh` 命令并使用 `BatchMode=yes`；请在启动前通过 `~/.ssh/config` 或 SSH agent 配置认证、主机密钥、端口和 `ProxyJump`。

对于内置的 `default-workspace` Project，本地文件工作区与远端 Shell 工作区是有意分离的：

```text
本地：<HEPHAESTUS_PROJECTS_ROOT>/default-workspace
远端：<HEPHAESTUS_SHELL_SSH_PROJECTS_ROOT>/default-workspace
```

请在启用前创建并准备远端目录。SSH Shell 不同步本地 Project 文件、上传内容或 `AGENTS.md`；文件工具仍然访问本地 Project。相对 `working_directory` 相对于远端 Project，绝对路径代表远端绝对路径。默认仅允许当前远端 Project 与 `/tmp`；设置 `HEPHAESTUS_PROJECT_ACCESS_OVERRIDE=true` 才允许其他远端路径。

## 部署

生产环境中，前端监听所有接口的 `5173` 端口；API 保持绑定在 `127.0.0.1:9016`，由 Vite 的同源 `/api` 代理访问。部署前请准备 Go、Node.js、PM2 和生产环境变量：

```sh
cp .env.example .env
# 编辑 .env 后继续
make deploy
```

`make deploy` 会构建后端和前端、在不中断运行中会话的前提下部署 API（见下文）、通过 PM2 重启 `hephaestus-web`、保存 PM2 进程列表，并验证本机 `9016` 和 `5173` 端口可连接。每次修改 `.env` 后都应重新执行该命令。

API 运行在两个轮换的 PM2 槽位 `hephaestus-api-blue` 与 `hephaestus-api-green` 中，`bin/active-slot` 记录当前在线的槽位。部署时新版本构建到空闲槽位，并与在线进程同时启动，新进程通过 `HEPHAESTUS_HANDOFF_SOCKET` 接管旧进程在 `9016` 端口上的监听套接字，二者从同一队列接受连接。新进程可响应后，旧进程进入排空（drain）状态：不再接收新流量，并移交任务调度器与 QQ 渠道，但会继续执行其正在运行的对话轮次、子代理、工作流和任务。涉及这些运行的请求（实时流、取消、引导、问题与权限确认的回复）由新进程转发给它。最后一个运行结束后，或超过 `HEPHAESTUS_DRAIN_TIMEOUT_SECONDS` 后，旧进程退出并从 PM2 中移除。若某个进程在运行中意外退出并由 PM2 重启，其运行会在数秒内被标记为已中断；若未被重启，则在约一分钟内。

由于排空期间新旧两个版本共享同一数据库，数据库迁移必须保持增量（向前一版本兼容）。从单一 `hephaestus-api` 应用升级后的第一次部署会直接替换该应用，其运行中的会话会被中断一次。在上一次部署仍在排空时再次部署，会重启该槽位并中断其剩余运行。

交接的已知限制：

- 仍在排空进程上运行的轮次，其 QQ 回复不会送达：旧进程移交渠道时即断开连接，新进程不了解非自身执行的轮次。轮次本身会正常完成，可在网页界面中查看。
- 进程存活依赖数据库心跳判断。若数据库不可达超过 30 秒，恢复后仍在运行的进程可能被视为已退出，其活动运行会被标记为已中断，尽管实际仍在执行。
- 在 PM2 之外运行（`make run`、systemd）时，请将 `HEPHAESTUS_INSTANCE_SLOT` 设为固定名称。否则崩溃后重启的进程无法区分已退出前任的注册与存活的对等进程，前任的运行会使其会话阻塞约 30 秒后才被标记为已中断。
- 若排空中的进程崩溃，PM2 会在原槽位重启旧版本；部署的监视脚本会在数秒内将其删除（见 `bin/deploy-drain-watch.log`）。

仓库根目录的 `.env` 是生产配置的权威来源。服务启动时会用其中的值覆盖 PM2 或父进程遗留的同名变量，因此不会继续使用旧的模型地址或密钥。`make deploy-build` 仍只负责构建，适用于不需要重启服务的场景。

部署后可用 `curl -s 127.0.0.1:9016/healthz` 确认 API 存活及其构建版本与进程 ID。

不要将 HTTP 监听器直接暴露到互联网。请在 TLS 终止的反向代理后部署，并将 `/api` 转发到前端；后端 `9016` 端口应保持私有。此时必须设置 `HEPHAESTUS_COOKIE_SECURE=true`，否则会话 Cookie 不会带上 `Secure` 属性。前端采用 SPA 路由，生产静态主机或反向代理需要将未知的非 `/api` 路由回退至 `index.html`。

需要私有远程访问时，可使用 SSH 转发：

```sh
ssh -N -L 5173:127.0.0.1:5173 user@server
```

然后访问 `http://127.0.0.1:5173`。

## 验证

```sh
make check   # go vet + golangci-lint + go test -race
make build
```

`make check` 需要 golangci-lint v1.64 或更高。单独的 `make test`、`make vet`、`make lint` 仍然可用。设置 `HEPHAESTUS_TEST_POSTGRES_DSN` 后可用 `make test-integration` 在真实 Postgres 上运行集成测试。

服务运行后，`GET /healthz` 返回运行状态与构建版本，无需认证；`./hephaestus --version` 输出同一版本号。

## 设计边界

- Hephaestus 面向一个受信任的长期使用者，不是多租户协作平台。
- 登录采用挑战摘要，密码不以明文传输；连续失败后需先完成工作量证明，详见 [`SECURITY.md`](./SECURITY.md)。
- Project 是工作上下文与文件组织边界，不是多用户安全隔离边界。
- 聊天历史检索不依赖向量数据库。
- 配置、消息分支、工具调用和自动化运行优先保留，以便复盘、调试和继续工作。
- 文件、Shell、网页抓取和外部 Channel 都可能触及外部系统；请结合部署环境审慎启用。

## 文档

- [`docs/release/Hephaestus.md`](./docs/release/Hephaestus.md)：核心概念与运行模型的完整说明。
- [`SECURITY.md`](./SECURITY.md)：威胁模型、认证设计与部署要求。
- [`CONTRIBUTING.md`](./CONTRIBUTING.md)：开发环境、检查命令与配置文件约定。
- [`CHANGELOG.md`](./CHANGELOG.md)：版本变更记录。

## 致谢

初始 `pkg/channels` 实现改编自 PicoClaw 的 [`pkg/channels`](https://github.com/sipeed/picoclaw/tree/main/pkg/channels)，遵循 MIT License。

部分 Agent Harness 实现参考 DeepSeek 的 [`deepseek-harness`](https://github.com/deepseek-ai/deepseek-harness)，遵循 MIT License。

QQ Channel 使用 [GoQQBot](https://github.com/ProgramCX/GoQQBot) 的分支，遵循 MIT License。

完整的第三方版权与许可声明见 [`THIRD_PARTY_NOTICES.md`](./THIRD_PARTY_NOTICES.md)。Hephaestus 自身以 GNU GPL v3 发布。