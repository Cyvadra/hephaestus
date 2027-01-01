# Changelog

本文件记录值得使用者注意的变更，格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

v0.3.3 及更早版本的完整记录见 git tag 与提交历史。

## [Unreleased]

## [0.5.0] - 2027-01-01

### Added

- 「配置管理」新增「系统设置」分组，保存后无需重启即可生效：
  - **Claude Code Profile**：可配置多个 settings 文件与模型组合并指定默认项；`claude_code_run` 新增 `profile` 参数，`claude_code_models` 会列出可用 Profile。会话固定使用创建时的 settings 文件与模型，重启后恢复时也不变；未使用 Profile 的会话跟随 `.env`。
  - **模型服务**：可配置多个模型服务，每种协议（DeepSeek、OpenAI-compatible、Anthropic）启用一个，启用后替代 `.env` 中同协议的设置；进行中的请求不受影响。密钥仍保存在 `.env`，配置中只填写变量名。
- `/fork`：将截至最后一条已完成回复的对话复制为新会话并切换过去。
- `/cd`：在外部 Channel 中返回上一个会话，重复执行可来回切换。
- `/enable`、`/disable`：`/activate`、`/deactivate` 的别名。
- 后台工具调用：`shell`、`claude_code_run` 与 `claude_code_continue` 支持 `async: true`，立即返回任务 ID，完成后自动把结果送回会话并唤醒空闲会话；新增 `tool_task` 工具用于查看、等待与停止任务。需要输入而暂停的后台命令以 `awaiting_input` 状态通知。用 `/tasks` 或 `GET /sessions/{id}/tool-tasks`、`POST /sessions/{id}/tool-tasks/{taskID}/cancel` 可直接查看与停止任务。其他工具实现 `AsyncCapable` 即可接入。
- `/goal <条件>`：持续工作直到条件满足。每轮结束后由评估器依据对话判断，未达成则自动继续，最多 5 轮后暂停等待用户消息；输入框上方显示目标状态。
- 由外部 Channel 消息引发的自动轮次（目标续跑、后台完成通知、未送达的转向指令）现会将回复、文件、提问与权限请求发回原会话；其权限请求与普通轮次一样，30 秒未答复即自动批准。
- 同步接口 `POST /sessions/{id}/messages` 与 `/regenerate` 现以 chat run 执行：会话已有运行中的轮次时返回 409，客户端断开时仍会取消该轮。
- `GET /sessions/{id}/history` 支持 `active_leaf_message_id`，返回所选分支的总结。
- 用户消息新增「从此处开始总结」与「总结到此处」（`POST /sessions/{id}/messages/{messageID}/summarize`），仅压缩发送给模型的上下文。前者在当前会话内进行；后者新建一个截止到该消息之前的会话，并把该消息预填到新会话的输入框，原会话不变。
- 输入框草稿按会话保存，刷新页面后仍在（待上传的文件除外）。未送达服务端的消息、追加指令与编辑重发会回到输入框或编辑框；此时若已输入新内容，则在输入框上方提供恢复按钮。
- 压缩与总结会在发送给模型的上下文中附上所覆盖范围内的用户消息原文；放不下的较早或过长消息改由摘要记录其要求。界面与渠道中显示的摘要不含这些原文。结果同时注明摘要覆盖与原样保留的消息数。
- 编辑重发，或在「总结到此处」新建的会话中发送带附件的消息时，会重新关联原附件（文件仍存在时），图片可再次被模型看到。
- 模型未按格式返回摘要时重试一次，仍不符合则跳过，不再把其他回答存为摘要；过短的选区直接提示，不再调用模型。
- 生成过程中的追加指令带有附件时给出提示，不再静默丢弃附件。
- `/compact` 与上述总结完成后直接显示摘要全文；外部通道执行 `/compact` 时，摘要作为单独一条消息发送。
- `/compact` 与自动压缩改用新的九段式摘要提示词；摘要输出被截断时跳过本次压缩，而非保存残缺摘要。

### Changed

- DeepSeek 默认改用 Anthropic Messages 协议（`https://api.deepseek.com/anthropic`）。获取模型列表与继续生成被中断的回复仍使用原接口。如需改回 Chat Completions，可在「系统设置」中新增地址为 `https://api.deepseek.com` 的 `deepseek` 模型服务；已填写地址的模型服务不受影响。
- 网页聊天记录新增「精简 / 完整」视图：默认以摘要卡片代替被 `/compact`、自动压缩或总结覆盖的消息，可逐段展开原始消息，或切换为显示全部；选择保存在浏览器中。`/compact` 与「从此处开始总结」完成后定位到新摘要，取代底部的结果卡片与原分隔线。
- **`/new` 与 `/clear` 的含义调整（不兼容）**：`/new` 沿用当前会话设置（含思考强度与「联网」），参数改为 `[concierge|project]`，不再支持归档；`/clear [true|false]` 改用 Concierge 的默认设置。
- `/new`、`/clear`、`/fork`、`/cd` 与 `/switch session` 均返回目标会话的 `/status` 信息，网页端切换后也会显示。
- Agent 回复期间也可从已完成的回复创建会话分支，包括最新一条；原会话继续在后台运行。
- 可被「系统设置」覆盖的环境变量统一改用 `HEPHAESTUS_DEFAULT_` 前缀：`DEEPSEEK_API_KEY`、`LOCAL_MODEL_*`、`ANTHROPIC_*` 与 `CLAUDE_CODE_{MODEL,MODELS,SETTINGS}`。旧名称仍可用，启动时会打印提示。
- 后台完成通知自动开启的轮次不再限制为连续 3 次，可用 `HEPHAESTUS_MAX_AUTO_RESUMES` 设置上限；连续 3 次失败或被取消时仍会暂停。

### Fixed

- 创建会话分支时一并复制压缩摘要，不再把全部历史重新发送给模型。
- `/switch identity`、`/switch concierge` 现会同步更新思考强度。
- `/detail` 查询不存在的配置时报错，不再返回空对象；`/activate` 的列表允许逗号后有空格。
- 外部 Channel 中，紧跟在排队的 `/activate`、`/deactivate` 之后的 `/status` 与 `/list` 会等待其生效。
- `POST /sessions/{id}/messages` 与 multipart 消息不再忽略 `/edit`。
- 外部 Channel 在 Agent 回复期间会立即响应 `/status`、`/help`、`/ping`、`/list`、`/detail`、`/last`、`/replay` 与 `/goal`，不再等到当前任务结束；等待授权或提问时发送的斜杠命令不再被当作拒绝或答案，但 `/new`、`/clear`、`/fork`、`/switch` 与 `/cd` 仍会拒绝待处理的授权请求。排队消息过多时会直接提示，不再阻塞后续命令。
- 选择、拖放或粘贴的附件超出大小或数量限制时，输入框内会显示原因，不再静默忽略；移除后可再次选择同一文件。
- 模型流在返回任何数据前触发空闲超时时自动重试（次数同 `HEPHAESTUS_LLM_MAX_RETRIES`），不再直接使对话或子 Agent 失败。
- **模型请求遇到临时网络错误即整轮失败**：建立连接或等待响应头期间遇到连接重置、TLS 握手超时等临时传输错误，或可重试的 HTTP 状态码（429、500、503、529）时，现按 `ds4` 的退避重试机制重试，默认重试 2 次（`HEPHAESTUS_LLM_MAX_RETRIES`，设为 `0` 关闭）；已开始输出的流不会重试。
- 模型流式请求重试时，每次尝试重新计算无数据超时，重试等待不再占用该时间。
- 后台命令运行超过 30 分钟后暂停等待输入时，不再在应答前被清理。
- `shell` 的 `timeout_seconds` 超限时，后台调用在启动与请求授权之前即报错；关闭会话或在前台继续会话时忽略该参数。工具说明重新注明默认值与上限。
- `HEPHAESTUS_CLAUDE_CODE_MAX_TURN_TIMEOUT_SECONDS` 大于 12 小时时，后台回合不再被提前截断。
- **QQ 通道偶发「能发不能收」**：接收连接断开后会持续重连，不再累计失败 4 次即永久放弃；配合 GoQQBot 更新，心跳长时间无应答时主动重连，会话失效时重新鉴权。
- 分叉工具组或插件列表为空的会话后，新会话页面不再崩溃。
- 安装脚本会检查并安装 `flock`（此前在 macOS 上可能漏装，导致 `make deploy` 失败），并要求 Go 1.26.12 及以上版本。
- Swagger 文档补全对话运行、转向、提问应答、Project 与命令帮助接口，并改正鉴权方式（会话 Cookie）与健康检查路径。
- 登录摘要的防重放记录现保留到其时间戳失效为止；此前时间戳超前于服务器时钟的摘要，在记录过期后仍可能被再次使用。

## [0.4.1] - 2026-12-10

### Added

- **零停机蓝绿部署**：`make deploy` 在空闲槽位启动新版本，经 `HEPHAESTUS_HANDOFF_SOCKET` 移交监听套接字；旧进程排空，继续完成运行中的对话、子 Agent、Workflow 与 Job（上限 `HEPHAESTUS_DRAIN_TIMEOUT_SECONDS`），针对这些运行的请求由新进程转发。新增 `HEPHAESTUS_INSTANCE_SLOT`。
- 转向（steering）指令持久化：运行结束仍未送达的指令会在后续轮次中交付，进程切换后也能恢复。
- `/btw` 临时追问与 `/compact` 手动压缩。
- `view_image` 工具，以及工具返回可供模型查看的图像。
- Shell 支持通过 PTY 运行交互式命令；硬性拦截扫描根目录等命令；超时上限提高到 900 秒。
- `claude_code` 工具组：把编程任务委派给 Claude Code CLI，配置见 README 的 `HEPHAESTUS_CLAUDE_CODE_*`。
- `HEPHAESTUS_LLM_STREAM_IDLE_TIMEOUT_SECONDS`：模型流长时间无数据即中止（默认 120 秒）。
- 外部通道可回答 `ask_questions` 提问。
- `claude_code_run` / `claude_code_continue` 新增可选 `effort` 参数（`low`/`medium`/`high`/`xhigh`/`max`）：未指定时默认 `low`，`plan` 模式默认 `medium`；显式取值会被 Claude Code 会话记住，后续回合沿用，直到再次指定。续跑时若生效的 effort 与进程启动时不同，会重启 CLI 进程并从磁盘恢复会话。
- `claude_code_models` 工具与 `HEPHAESTUS_CLAUDE_CODE_MODELS`（逗号分隔）：列出可供 Claude Code 会话选用的模型名与默认模型。配置了列表后，`claude_code_run` 的 `model` 只接受列表内的名称。
- `claude_code_run` / `claude_code_continue` 的结果新增 `mode` 与 `effort`，反映该回合实际使用的取值。

### Changed

- **自动授权改为持久化**：`/interact auto-approve`、界面中的「全部允许」与 `POST /sessions` 的 `auto_approve` 现保存在 `sessions.auto_approve` 列中，对所有进程生效且重启后仍然有效（此前仅存在于当前进程）。
- **`claude_code_*` 工具改为面向「业务方」调用者的精简接口（不兼容）**：
  - `mode` 只剩 `plan` 与 `execute`，原先的 `default` / `acceptEdits` / `bypassPermissions` 以及 `dangerously_skip_permissions` 参数已移除。`execute` 是否跳过授权完全由运维配置决定：`HEPHAESTUS_CLAUDE_CODE_ALLOW_SKIP_PERMISSIONS=true`（或工作流运行）时为 `bypassPermissions`，否则为 `acceptEdits`。
  - 模式、effort 与模型归属于 Claude Code 会话：续跑时省略即沿用。处于 `plan` 的会话会一直停留在 `plan`，直到显式传入 `mode=execute`（此前省略 `mode` 会直接退出 plan 并执行）。这些设置保存在服务进程内存中，进程重启后回到默认值。
  - `claude_code_run` 只负责新建会话，移除 `resume_session_id` 与 `fork` 参数；续跑用 `claude_code_continue`，分支用 `claude_code_fork`（分支会继承原会话的设置）。
  - `claude_code_session_get` 返回消息的纯文本（工具调用以 `[tool: 名称]` 标记），不再是 Go 结构的原始打印。
  - 工具与参数描述重写：提示调用方说明目标、背景、约束与验收标准，把实现方式交给 Claude Code。

### Fixed

- **Claude Code 会话续跑的若干生命周期问题**：续跑不再继承上一轮的 `bypassPermissions`（未再次声明跳过授权时回落到 `default`）；改变 effort 触发的重启会沿用原会话的模型；并发续跑同一会话时返回「会话忙」，不再中断进行中的回合；CLI 进程与会话存储使用同一个配置目录；首个回合尚未结束的新会话也计入 `MaxSessions`，并在关闭时一并清理。

## [0.4.0] - 2026-10-20

### Added

- `scripts/install.sh` 引导式安装脚本：自动安装缺失的依赖、生成 `.env` 并通过 PM2 启动服务；新增英文 README。
- 子 Agent 的列表、状态、转向与停止控制工具，并可在子会话中转向或停止运行中的子 Agent。
- 大文本附件以首尾摘录形式加入上下文；历史检索支持多关键词，并可互相匹配简繁体中文。
- `/replay` 与 `/last` 会重新发送已交付的文件。

### Changed

- `web_search` 以 DeepSeek 搜索 API 作为始终可用的来源；`web_fetch` 在其他来源失败时回退到 DeepSeek。
- 子 Agent 的权限请求自动批准，并延长运行超时；`fork` 中断时保留部分结果。

## [0.3.4] - 2026-09-26

首个面向外部开发者的公开版本，主要是发布前的整理。

### Added

- `GET /healthz` 健康检查端点：公开、不访问数据库，返回运行状态与构建版本。
- `hephaestus --version` 输出构建版本；`make build-server` 通过 `git describe` 注入。
- `HEPHAESTUS_COOKIE_SECURE`：在反向代理终止 HTTPS 的部署中，为会话 Cookie 强制加上 `Secure` 属性。
- 会话与消息的历史检索（`/api/v1/search/sessions`、`/api/v1/search/messages`），Postgres 下由 pg_trgm GIN 索引支持。
- 对话运行的转向（steering）控制，可在生成过程中追加指令。
- 编辑 Identity / Impression 时可生成并参考 AI 回复。
- GitHub Actions CI：Go 构建、vet、race 测试、golangci-lint、govulncheck、Swagger 新鲜度检查，Postgres 集成测试，以及前端 lint / 类型检查 / 测试 / 构建。
- `CONTRIBUTING.md`、`SECURITY.md`、`THIRD_PARTY_NOTICES.md` 与本变更日志。
- `make lint` 与 `make check`，配套 `.golangci.yml` 固定 lint 规则集。
- `POST /sessions` 接受 `auto_approve`：可在会话创建时即开启「全部允许」，无需创建后再改一次。该策略与 `/interact auto-approve` 一样只属于当前服务进程。
- 失控输出守卫：流式响应中检测模型退化（重复字符、重复短语或重复整句，且不返回 `finish_reason`），及时中止请求并截去重复片段，避免其被持久化并在下一轮回灌为上下文；被截断的消息以 `incomplete` 状态保留干净前缀，中止原因写入日志。作用于 content、reasoning 与工具调用参数三类通道（参数不做压缩率检测），阈值由 `HEPHAESTUS_LLM_REPETITION_*` 与 `HEPHAESTUS_LLM_MAX_CHANNEL_BYTES` 配置，详见 README。
- `HEPHAESTUS_CHATRUN_MAX_EVENT_BYTES`：单次对话运行可持久化的流式载荷上限，超出即取消运行，防止 `chat_run_events` 无限增长。

### Changed

- API 默认以 Gin release 模式运行；`GIN_MODE` 仍可覆盖。
- `.env.example` 默认使用 SQLite，并移除与特定主机相关的取值。
- PM2 配置不再内置代理地址：仅在设置 `HEPHAESTUS_PROXY_URL` 时注入代理环境变量。
- Swagger 文档重新生成，补上缺失的 `/configurations/complete` 与鉴权声明。
- `HEPHAESTUS_POSTGRES_DSN` 标记为废弃别名，使用时会打印提示；请改用 `HEPHAESTUS_DATABASE_URL`。
- **`/workflow-runs/:id/stream` 的事件序号改为从 0 开始**（此前从 1 开始），与 `/chat-runs/:id/stream`、`/configurations/complete` 及前端的校验保持一致。依赖序号从 1 连续递增的外部消费方需相应调整。
- **新建会话的思考强度与「联网」不再沿用上一个会话的取值**：选定 Concierge 后，思考强度取该 Identity 的默认值；「联网」按 Concierge 分别记住上次的选择（未选过时，跟随该 Concierge 是否默认启用 `web` 工具组），并在 Concierge 无法提供 web 工具时置灰。
- 思考强度标签支持单击开关：处于「适度 / 深度 / 极度」任一时单击即关闭思考（回到「即答」），处于「即答」时单击开启到默认的「深度」；「适度」与「极度」仍由悬停菜单选择（英文界面档位名同步更正为 Max / High / Low / Direct）。
- **授权改为两态开关**：高亮代表「全部允许」，未高亮代表「每次询问」，单击即切换；原先的「超时拒绝」后端并不支持，已连同会话内的 Project 偏好记忆一并删除。草稿阶段的「全部允许」随会话创建一并下发；生成进行中也可切换（`/interact` 命令在会话消息入口处理，不受进行中的运行影响）。

### Fixed

- **首次连接空 PostgreSQL 数据库时无法启动**：全文检索索引在创建 `sessions` 表之前建立，报错 `relation "sessions" does not exist`。已有数据库不受影响，因此此前未被发现。
- **通过界面或 API 修改配置后，重启可能被静态模板静默覆盖**：写回记录时未更新 `updated_at`，而模板同步正是依据「文件是否比记录更新」来决定是否覆盖。
- 工具调用密集的运行在生成快照时耗时可达数十分钟，并使会话长时间处于 `running`：快照构建改为合并流式片段后一次序列化，复杂度从平方级降为线性。
- 流式响应在收到 finish reason 后未及时结束。
- 持久化工具审计结果时未剥离 NUL 字节。
- 子 Agent 运行失败时 `finish` 的错误被丢弃，失败无从追溯。
- **Concierge 提供 `web` 工具组时「联网」却无法开启**：可用性此前要求 Concierge 为会话默认勾选该工具组，导致像 `pure` 这样「提供但不默认启用」的 Concierge 永远置灰。现在只要 Concierge 提供该工具组就可切换，且开启时会一并激活会话的 `web` 工具组，使联网真正生效；「联网」的显示也改为反映实际生效状态（工具组已存在且未被 `EnableWebSearch` 关闭）。
- 配置列表过长时无法滚动。

### Removed

- 未被引用的 `pkg/baidu` OCR 包，以及 `HEPHAESTUS_BAIDU_OCR_*`、`HEPHAESTUS_UPLOAD_OCR_IMAGE_MAX_BYTES` 三个已废弃变量（设置后会被忽略）。
- 仓库内的 PicoClaw 调研笔记与草稿文档，内容合并至 `docs/release/Hephaestus.md`。
