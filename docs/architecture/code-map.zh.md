# 代码地图（Code Map）

> 适用范围：Chagent chess 基础 agent 仓库；面向开发者快速定位模块与关键文件。
> 关键代码路径：`cmd/chagent/`、`pkg/` 下各子包。
> 核对日期：2026-12-10（基线 `feat/integration` 9a2e160）。

本仓库是 [chess](https://github.com/sipeed/chess) 项目的命令行基础 agent：只保留
`gateway` 进程、`pico` 通道、模型 provider、工作区上下文与自主任务执行所需的最小子集。
多通道、Web 管理界面、硬件/设备/迁移/自更新等无关功能已裁剪。

## 目录总览

```text
cmd/
  chagent/               入口（cobra CLI）
    internal/gateway/    gateway 子命令
    internal/version/    version 子命令
  gen-tools-contract/    从 config 结构导出工具键契约（server/web/mole 共用）
  memory-capture/        记忆捕获命令（维护任务复用）
  memory-consolidate/    记忆整理命令
  memory-migrate/        旧版 memory 迁移命令
pkg/
  agent/                 agent loop、上下文、自主、记忆、维护、工具注册
  agent/workspacecontext/ 工作区指令发现/渲染/组合
  agent/adapters/        消息总线/通道管理器适配
  agent/interfaces/      agent loop 依赖的窄接口
  channels/              通道抽象 + pico 协议通道
  config/                配置加载与默认值
  credential/            敏感凭据加密存储
  events/                运行时事件总线
  gateway/               HTTP gateway 服务（health/ready/reload）
  heartbeat/             心跳服务
  identity/              agent 身份
  isolation/             进程隔离（平台相关）
  logger/                日志
  mcp/                   MCP server 管理与工具发现
  media/                 媒体文件存储与清理
  memory/                append-only JSONL 会话/任务持久化
  memorywrite/           memory 写入统一护栏（锁/原子写/revision/密钥/体积）
  netbind/               监听地址与端口绑定
  pid/                   pid 文件与单例
  providers/             模型 provider（OpenAI 兼容 / Anthropic Messages）
  routing/               入站路由
  session/               会话抽象、canonical key/alias、JSONL 适配
  skills/                技能加载
  state/                 进程级状态
  taskstate/             会话任务状态（状态机/轮次/待办）
  tokenizer/             token 估算
  tools/                 工具注册表与全部工具
    dsh/                 DSH 移植工具组（fssearch/goal/mcpresources/sessionquery/subagentctl）
    fs/                  文件与图片/发送文件工具
    integration/         任务/技能/Web/MCP 等集成工具
    shared/              工具结果与 diff 公共结构
scripts/                 构建、测试、测量、文档检查脚本
docs/                    本文档集（只保留有效中文文档）
```

## 入口：cmd/chagent

- `cmd/chagent/main.go`：cobra 根命令，只注册 `gateway` 与 `version` 两个子命令；
  支持全局 `--no-color`；在 Linux/Android 上检测 Termux 环境并设置 `SSL_CERT_FILE`。
- `cmd/chagent/internal/gateway/command.go`：`gateway` 子命令；唯一 flag 是 `--name`
  （config 使用 pico token 占位符时用于推导 token）。其余行为全部来自 `config.json`。
- `cmd/chagent/internal/version/command.go`：`version` 子命令（别名 `v`）。
- `cmd/gen-tools-contract/main.go`：从 `config.ToolsConfig`（分组键）与
  `config.FlatToolAliases`（扁平键）生成工具键契约 JSON/TS/JS，供 server/web/mole 共用。
- `cmd/memory-capture`、`cmd/memory-consolidate`、`cmd/memory-migrate`：记忆维护/迁移的独立命令，
  供维护调度与离线迁移复用。

## 进程与单例：pkg/pid

- `pkg/pid/pidfile.go`：pid 文件写入/校验/清理；文件名为 `.chagent.pid`，
  写入**网关实际工作区**（`cfg.WorkspacePath()`）根目录。
- `PidFileData`：JSON 结构 `{pid, token, version, port, host}`。
- 单例语义：已存在有效 pid 文件且进程存活（`isProcessRunning` + `isChagentProcess`）时，
  拒绝再次启动；pid == 1（容器内 init）视为陈旧；陈旧 pid 文件自动清理后继续启动。
- `pkg/pid/process_name.go`：检测 pid 对应进程是否为本仓库二进制。
- `port=0` 时由系统分配端口，pid 文件记录实际端口。

## 通道：pkg/channels 与 pkg/channels/pico

- `pkg/channels/`：通道抽象（`base.go`、`manager.go`、`registry.go`、`webhook.go`），
  工厂注册、消息总线（`pkg/bus`）、媒体上传下载。
- `pkg/channels/pico/`：
  - `pico.go`：`PicoChannel` 实现 `/pico/ws` WebSocket 端点；Bearer token 鉴权；
    会话由 `?session_id=` 指定，缺省时生成 uuid；支持 `ping`/`pong`、`typing`、
    媒体下载、并发连接上限。
  - `client.go`：`PicoClientChannel` 作为客户端主动连接远端 `/pico/ws`。
  - `protocol.go`：Pico 协议消息类型与字段定义（`message.send`/`message.create`/
    `typing.*`/`ping`/`pong`/`error`）。
  - `init.go`：注册 `pico` 与 `pico_client` 两种通道工厂。
- 鉴权头：`Authorization: Bearer <pico token>`；pico 内置，token = `md5(--name)`，不读配置。

## 配置：pkg/config

- `config.go`：`Config` 结构，`CurrentVersion = 2`；`Channels` 使用 `channels` JSON key。
  只支持 v2 JSON 一种配置方式，无迁移层（见 [chess-config](../guides/chess-config.zh.md)）。
- `config_loader.go`：唯一的 `loadConfig`，将 v2 JSON 解码到 `DefaultConfig` 之上。
- `minimal.go`：`model_list[*].api_key` 单数形式校验与归一；workspace 回退链；
  默认模型/推断。
- `envkeys.go`：进程发现环境变量（`CHAGENT_HOME`、`CHAGENT_CONFIG`、
  `CHAGENT_WORKSPACE`）与 `GetHome()`。
- `defaults.go`：`DefaultConfig()`，内含各子系统默认值。
- `context_config.go`：工作区上下文 / 运行时上下文 / 自主配置的默认值与校验
  （见 [workspace-context](workspace-context.zh.md)、[runtime-context](runtime-context.zh.md)、
  [taskstate-autonomy](taskstate-autonomy.zh.md)）。
- `dsh_tools_config.go`：`tools.dsh.*` 工具组配置（glob/grep/goal/session_query 等）。
- `flat_tool_aliases.go`：兼容外部界面的扁平工具开关归一化。
- `deprecated_tool_keys.go`：已删除/合并工具键 → 替代映射；加载时输出 WARN、不阻断启动。
- `gateway.go` / `config_channel.go` / `security.go`：gateway 配置、通道设置、敏感值安全存储。
- 工作区回退：`CHAGENT_WORKSPACE` 未设置时，默认 `$CHAGENT_HOME/workspace`
  （`pkg.WorkspaceName`）。加载配置**不写回**原文件；pico token 只在内存中由 `--name` 派生。

## Gateway 服务：pkg/gateway

- `pkg/gateway/gateway.go`：`gateway.Run` 组装 services（heartbeat、media、channel manager、
  health server），注册 `GET /health`、`GET /ready`、`POST /reload`；监听 `SIGTERM` 后
  超时（`serviceShutdownTimeout=30s`、`gracefulShutdownTimeout=15s`）内退出并清理 pid。
  本地 cron 已移除，定时任务由 Server 负责。
- `pkg/gateway/listen.go`：监听地址解析与端口分配（port=0 场景）。
- `pkg/gateway/events.go`：gateway 事件绑定。
- `pkg/health/`：`/health`、`/ready` 的实现（`StatusResponse`、`Server`），
  `/ready` 未就绪返回 503。

## 模型 provider：pkg/providers

- `pkg/providers/factory_provider.go` + `legacy_provider.go`：按配置创建 provider；
  对外入口为 `CreateProvider`/`CreateProviderFromConfig`。
- 只保留两类通用协议：OpenAI Chat Completions 兼容（`openai` + 预设别名，
  统一走 `httpapi.HTTPProvider`）与 Anthropic Messages 兼容
  （`anthropic`/`anthropic-messages`/`anthropic-bearer`，走 `anthropic_messages/`）。
- 目录：`anthropic_messages/`、`common/`、`httpapi/`、`openai_compat/`、
  `messageutil/`、`protocoltypes/`；`provider_metadata.go`、`provider_catalog.go`、
  `model_ref.go`、`fallback.go`、`cooldown.go`、`ratelimiter.go`、`error_classifier.go`
  维护协议元数据、模型引用、回退与限流。
- 自定义 OpenAI 兼容服务用 `provider: "openai"` + `api_base` 接入。

## Agent 与上下文：pkg/agent

- `pkg/agent/agent.go`、`agent_init.go`：`AgentLoop`/`AgentInstance` 初始化，
  共享工具注册（web/send_file/load_image/subagent 控制面等），
  每 agent 的工具可用 `tools.<group>.enabled` 控制。
- `pkg/agent/instance.go`：agent 实例装配；文件/搜索/任务/goal/技能/记忆工具在实例级注册；
  会话存储初始化（`initSessionStore`，JSONL 单后端、无回退）。
- `pkg/agent/agent_message.go`、`agent_utils.go`：入站消息处理、路由会话分配
  （`AllocateRouteSession`）、`resolveScopeKey`/`ensureSessionMetadata`。
- `pkg/agent/pipeline*.go`、`turn_coord.go`、`turn_state.go`、`prestep.go`：
  回合流水线、工具执行、上下文/历史构建。
- `pkg/agent/context*.go`、`prompt*.go`、`prompt_policy.go`、`prompt_contributors.go`：
  system prompt 构建、策略片段（P-01/P-02/P-11/P-21/P-22/P-23）、持久上下文来源注册。
- `pkg/agent/memory.go`：`MemoryStore`（索引 `memory/MEMORY.md`、事实 `topics/`/`experiences/`、
  日记 `YYYYMM/YYYYMMDD.md`）、子串检索、写入计数。
- `pkg/agent/memory_tool.go`：`memory_search`/`memory_edit` 工具（含 `add_fact`）。
- `pkg/agent/memory_audit.go`：exec 回合末审计 memory 指纹/密钥/体积。
- `pkg/agent/memory_consolidate_wiring.go`：consolidate 的 Snapshot/Generate/Apply 接线（可选 LLM）。
- `pkg/agent/memory_index.go`：索引脏标记 + 去抖惰性重建、读缓存、自适应注入预算
  （`DefaultMemoryInjectMaxTokens=4096`、8% 窗口比例、超限“已省略”提示）。
- `pkg/agent/memory_context_source.go`：把记忆索引 + 今日日记作为持久上下文消息注入
  （移出静态 system prompt，保持静态前缀哈希稳定）。
- `pkg/agent/memory_capture.go` / `memory_capture_runtime.go`：回合结束记忆捕获
  （O_APPEND 快路径、无 LLM）。
- `pkg/agent/memory_consolidate.go` / `memory_consolidate_runtime.go`：冷通道记忆整理。
- `pkg/agent/memory_migrate.go`：旧版 memory 迁移。
- `pkg/agent/maintenance.go`：非阻断维护调度器（hot/cold 分离、空闲阈值、单飞、deadline）。
- `pkg/agent/notify_queue.go`：system/异步通知有界队列（容量 64），主循环不阻塞。
- `pkg/agent/spill.go`：超大工具结果落盘 `<workspace>/.chagent/spill/`，返回可回读定位符。
- `pkg/agent/tool_result_prune.go`：历史工具结果裁剪。
- `pkg/agent/tool_batch.go`：并行工具批调度。
- `pkg/agent/workspacecontext/`：工作区指令发现（`discovery.go`）、渲染（`render.go`）、
  组合（`compose.go`）、摘要（`digest.go`）、投影（`projector.go`），
  见 [workspace-context](workspace-context.zh.md)。
- `pkg/agent/workspace_context_runtime.go`：文件工具触碰记录（context touch）、
  运行时上下文持久化、工作区指令注入与失效。
- `pkg/agent/runtime_context.go`：P-08 运行时快照渲染与摘要，
  见 [runtime-context](runtime-context.zh.md)。
- `pkg/agent/autonomy_runtime.go`：自主续跑驱动、P-10 轮次 prompt、P-18 进程守卫、
  进展判定，见 [taskstate-autonomy](taskstate-autonomy.zh.md)。
- `pkg/agent/taskstate_context.go`：TaskState 作为 durable context 注入。
- 其他：`thinking.go`、`steering.go`、`subturn.go`、`context_manager.go`、
  `hooks.go`/`hook_mount.go`（hook 系统）、`discovery.go`（对等 agent 发现）。

## 任务状态：pkg/taskstate

- `pkg/taskstate/types.go`：`State`（目标/阶段/轮次/无进展计数）、`Todo`、
  `BlockedReason`；常量 `DefaultMaxRounds=20`、`MaxRoundsLimit=200`、
  `DefaultNoProgressRounds=3`、`DefaultBlockedThreshold=3`。
- `pkg/taskstate/transitions.go`：状态机转换（active/paused/blocked/complete）。
- 相关工具：`pkg/tools/integration/task_get.go`、`task_update.go`（`todos` 吸收旧 `todo_write`）；
  `pkg/agent/taskstate_context.go`、`pkg/agent/autonomy_runtime.go`。
- 持久目标：`pkg/tools/dsh/goal/`（`goal` 工具，`state/goals/*.json`）。

## 记忆写入护栏：pkg/memorywrite

- `memorywrite.go`：允许路径与体积上限（`IndexMaxBytes=8 KiB`、`FactMaxBytes=32 KiB`）、
  `Update`/`Write` 原子写 + `.bak`、revision。
- `lock.go` / `lock_file_unix.go` / `lock_file_other.go`：进程级 flock（跨进程串行）。
- `validate.go`：密钥/凭据扫描与体积校验。
- `path.go`：memory 路径解析与 symlink 逃逸防护。

## 工具：pkg/tools

- `pkg/tools/registry.go`：工具注册表、启停、结果限长/执行超时注入。
- `pkg/tools/resultlimit.go`：工具结果默认 4000 token 上限、head+tail 截断、spill 定位符。
- `pkg/tools/toolloop.go`：legacy 子代理回退循环；工具按 `ConcurrencySafe` 分批（安全批并行、独占串行）。
- `pkg/tools/shell.go`：`exec` 工具（run/list/poll/read/write/kill/send-keys、后台/PTY）。
- `pkg/tools/session.go`：后台 shell/PTY 会话管理、输出缓冲与完成通知。
- `pkg/tools/subagent.go`：委派族统一入口 `subagent`（async/agent_id/timeout）。
- `pkg/tools/search_tool.go`：`tool_search{mode}`（合并旧 BM25/regex 发现工具）。
- `pkg/tools/fs/`：`read_file`（lines/bytes 单实现）、`write_file`、`edit_file`
  （`mode=replace` 单文件替换 / `mode=patch` 多文件多 hunk 原子补丁，`patch.go`）、
  `append_file`、`load_image`、`send_file`、memory 写入护栏接线。
- `pkg/tools/dsh/fssearch/`：`glob`（含目录列举）、`grep`。
- `pkg/tools/dsh/goal/`：`goal`（create/get/update/list；旧 `create_goal`/`get_goal`/
  `update_goal` 类型保留并委托）。
- `pkg/tools/dsh/sessionquery/`：`session_search`、`session_trace`。
- `pkg/tools/dsh/subagentctl/`：`list_agents`、`wait_agent`、`interrupt_agent`。
- `pkg/tools/dsh/mcpresources/`：MCP resources 三件套。
- `pkg/tools/integration/`：任务（`task_get`/`task_update`）、技能（`skill`）、
  Web（`web_fetch`/`web_search`）、MCP 工具、`reaction`。
- `pkg/tools/shared/`：工具结果、diff 公共结构。
- 工具详细清单见 [参考：工具](../reference/tools.zh.md)。

## 脚本

- `scripts/chess-e2e.sh`：启动→health→pico ping/pong→SIGTERM→pid 清理的端到端验证。
- `scripts/live-agent-test.py`：真实模型功能测试（pico 鉴权、真实对话、工作区注入、
  `/context`、task/todo 工具、TaskState 持久化、SIGTERM/pid 清理）。
- `scripts/measure-startup.sh`：体积/启动时间/内存测量。
- `scripts/lint-docs.sh`：文档命名与目录约定 lint。
- `scripts/run-integration-tests.sh`：集成测试。
- `scripts/check-model-visible-chinese.py`：模型可见文本语言审计。

## 相关文档

- [工作区上下文](workspace-context.zh.md)
- [运行时上下文](runtime-context.zh.md)
- [任务状态与自主](taskstate-autonomy.zh.md)
- [Chess 最小配置](../guides/chess-config.zh.md)
- [Chess Pico 端到端](../guides/chess-pico-e2e.zh.md)
- [工具参考](../reference/tools.zh.md)

## 启动命令与 pico token

`gateway` 只保留可选 `--name` 参数；`--debug`/`--no-truncate`/`--allow-empty`/`--host`
已删除，行为全部由 `config.json` 决定。pico 是内置通道：`channels` 可省略，
token 固定为 `md5(--name)`（空 name 用 `default`），源码见
`pkg/config/agent_name.go`；token 不写入 config。