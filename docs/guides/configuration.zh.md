# ⚙️ 配置指南

> 适用范围：Chagent（chess 基础 agent）的运行时配置。
> 核对日期：2026-12-12
> 完整的最小配置与标准样例见 [Chess 配置指南](chess-config.zh.md)；本页补充环境变量、
> 默认值、工作区布局与校验规则。

---

## 1. 配置文件位置

只有一种配置方式：**`version: 2` 的 JSON 配置文件**（默认 `config.json`）。

| 变量 | 描述 | 默认值 |
|---|---|---|
| `CHAGENT_CONFIG` | 配置文件的完整路径 | `$CHAGENT_HOME/config.json` |
| `CHAGENT_HOME` | Chagent 数据根目录 | `~/.chagent` |
| `CHAGENT_WORKSPACE` | 覆盖工作区路径（优先于配置里的 `agents.defaults.workspace`） | 配置文件所在目录 / 当前目录 |

```bash
# 使用显式配置与工作区启动 gateway
CHAGENT_CONFIG=/srv/chess/config.json \
CHAGENT_WORKSPACE=/srv/chess \
./chagent gateway --name chess-agent
```

已不再支持的旧方式（启动即报错或忽略）：v0/v1/v3 版本、YAML 主配置、`.security.yml`、
`channel_list`、`api_keys` 复数、`CHAGENT_*` 环境变量别名、逐字段环境变量覆盖。
配置文件是唯一来源，启动与运行都不会重写它。

---

## 2. 必需配置

`model_list`（每个模型必须有单数 `api_key`）是唯一必须外部提供的内容：

```json
{
  "version": 2,
  "model_list": [
    {
      "model_name": "glm",
      "model": "glm-5.3",
      "provider": "zhipu",
      "api_base": "https://example.invalid/v1",
      "api_key": "YOUR_KEY"
    }
  ]
}
```

pico 通道内置：`config.json` 不需要 `channels` 与 token。网关与外部调用方约定
`pico token = md5(--name)`（省略 `--name` 时按 `default` 计算）；token 只在内存中使用，
不写入配置文件。外部 pico 客户端用同一个 md5 值做 `Authorization: Bearer <md5>`。

其余配置节（`agents.defaults`、`tools`、`hooks`、`gateway` 等）全部有内置默认值，
不写即可运行。标准部署建议显式写明工作区/上下文/工具/Hook，见
[Chess 配置指南](chess-config.zh.md)。

---

## 3. 关键默认值

### 3.1 Agent 与循环

| 配置 | 默认 | 说明 |
|---|---|---|
| `agents.defaults.max_tool_iterations` | 300 | 单 turn 工具迭代安全阀（不是正常终止条件） |
| `agents.defaults.max_tokens` | 32768 | 输出预留 |
| `agents.defaults.context_window` | `max_tokens * 4` | 未显式配置时按输出预留 4 倍估算 |
| `agents.defaults.steering_mode` | `all` | 运行中插入用户消息的策略 |
| `agents.defaults.max_parallel_turns` | 100 | 并发 turn 上限：显式 `1..800` 严格生效（含 1 的串行语义）；`>800` 收敛到硬上限 800 并 WARN；`0` 回落默认 100，负数回落默认并 WARN |
| `agents.defaults.turn_timeout_secs` | 0 | 单个用户回合的 wall-clock 上限（秒）；`0` 表示不限制，负值加载期报错。超时硬中止在途回合、回滚会话并返回明确错误 |
| `agents.defaults.max_llm_retries` | 8 | 同路由瞬时错误重试次数（总请求次数为 1+8） |
| `agents.defaults.llm_retry_backoff_secs` | 2 | 重试退避基数（秒，线性） |

心跳配置在顶层 `heartbeat`（不是 `agents.defaults`）：`heartbeat.enabled` 默认
`false`，未显式设为 `true` 时不启动心跳、也不自动创建 `HEARTBEAT.md`；
`heartbeat.interval` 默认 30 分钟，仅开启后生效。

### 3.2 上下文（workspace / runtime / autonomy）

| 配置 | 默认 | 说明 |
|---|---|---|
| `workspace_context.enabled` | true | 扫描 CLAUDE.md 与子目录 AGENTS.md 作为持久上下文（根 AGENTS.md 例外，见下） |
| `workspace_context.max_bytes` | 32768 | 每链预算；超出截断并附中文 notice |
| `workspace_context.user_global` | false | chess 只扫描工作区，避免多 agent 串扰 |
| `runtime_context.mode` | `snapshot` | 运行时事实作为变化才追加的 context 消息（`system` 为旧回退） |
| `runtime_context.refresh_interval_seconds` | 600 | 时间等易变事实的刷新粒度 |
| `autonomy.enabled` | true | 自主续跑开关 |
| `autonomy.max_rounds` | 20 | 自主回合上限（1–200） |
| `autonomy.no_progress_rounds` | 3 | 连续无进展阻断阈值（1–10） |
| `autonomy.round_delay_ms` | 1000 | 回合间延迟 |
| `autonomy.resume_on_start` | false | 进程启动时不自动恢复 active 任务（需显式 resume） |
| `autonomy.send_intermediate` | false | 中间自主轮不向聊天窗口推送 |
| `tools.skills.catalog_mode` | `context` | 技能目录作为 durable context（`system` 为旧回退；skill_load 关闭时自动回退 system） |

根 `AGENTS.md` 的身份：工作区根目录的 `AGENTS.md`（或新格式 `AGENT.md`）由
`pkg/agent/definition.go` 作为 **agent definition** 解析并进入 system prompt
（frontmatter 可配置 name/tools/model/skills 等）；它同时被
`workspacecontext` 以 `excludePath` 排除，**不会重复作为 workspace-context
消息注入**，避免同一份指令出现两次。`CLAUDE.md`、`AGENTS.local.md` 以及
子目录（如 `packages/app/AGENTS.md`）中的指令仍按持久上下文注入，并在文件
被工具触碰修改后按 delta 更新。

> `AGENT.md` frontmatter 的 `tools`（或 `tools: []`）语义：显式空数组/空值表示
> **不限制工具（全部允许）**并输出 WARN，而非“禁用全部工具”；需要限制工具时
> 显式列出 allowlist。该规则避免 Agent 因空列表静默失去全部工具。

上下文压缩：先按 Turn 边界裁剪，裁剪前先对超大工具输出做确定性裁剪
（8192 字符阈值，保留头 4096 + 尾 1024）；被裁剪的中间内容会落盘到
`<workspace>/.chagent/spill/`（目录 0700、文件 0600、默认保留 30 天），
裁剪标记里带完整输出路径。摘要/压缩提示均为中文。

### 3.3 安全与权限

| 配置 | 默认 | 说明 |
|---|---|---|
| `agents.defaults.restrict_to_workspace` | true | 文件工具默认限制在工作区 |
| `tools.allow_read_paths` | [] | 工作区外读取的必要显式授权（glob） |
| `tools.allow_write_paths` | [] | 工作区外写入的必要显式授权（glob） |
| `tools.exec.enable_deny_patterns` | true | 危险命令模式拦截 |

网络访问安全（S-04，默认关闭校验）：

- `tools.web.private_host_guard_enabled` 默认 `false`：**关闭私网/域名白名单校验，允许任意 http/https 目标请求通过，不拦截**（包括回环、私网、链路本地、云元数据地址）。`web_fetch`、`load_image` 远程 URL、pico 入站图片/文件下载与正文链接下载均遵循该开关。
- 如需恢复原有 SSRF 基线，在运行 Agent 的 chagent 本地配置中显式设置 `tools.web.private_host_guard_enabled: true`：此时 `web_fetch`、`load_image`、pico 入站统一切换为 `BlockPrivateTargets`，先校验 URL，再在 DNS 解析与每次重定向时阻断回环/私网/链路本地/云元数据地址。
- 白名单仅在开启校验后生效，且只接受显式 IP/CIDR：`tools.web.private_host_whitelist`；pico 入站还会叠加 `channels.pico.media_download.allowed_hosts`。白名单配置非法时降级为“无白名单”（开启校验时公网可下载、私网全阻断）。
- pico 入站 WebSocket 单帧读取上限为 16MiB（`PicoMaxInboundFrameBytes`）；超过上限的帧由连接层直接拒绝。

MCP 工具不需要 `tools.mcp.enabled=true`：只要配置 `tools.mcp.servers` 就自动激活；
显式 `"tools.mcp.enabled": false` 可关闭 MCP；server 地址/鉴权仍是必要的外部配置。
MCP 协议协商为可选配置（缺省值不会写回磁盘）：

| 配置 | 默认 | 说明 |
|---|---|---|
| `tools.mcp.protocol` | `auto`（缺省） | `auto`=Modern（2026-07-28）优先、对端不支持时自动回退 Legacy；`modern`=仅 Modern、不回退；`legacy`=直接 Legacy initialize。注意：`type=sse` 固定 Legacy（`auto` 会降级为 legacy，`modern` 为非法组合） |
| `tools.mcp.skills` | 关闭 | MCP Skills（Beta）扩展（已实现，默认关闭）：`enabled`、`cache_ttl_seconds`、`local_first`、`request_timeout_seconds`、`require_approval`；关闭时不发起任何 `skills/*` 请求、零行为变化 |

MCP 协议版本、传输与最新协议特性（`structuredContent` 透传、roots、list_changed、
elicitation、tasks）的支持矩阵详见 [MCP 支持矩阵](../reference/mcp-support.zh.md)。

WS5 安全访问（`security.*`：`access_control.mode`、`grants`、`fs.deny_paths`、`exec`、
`approval`、`audit`、`revision`）由 Server 按 Agent 版本投影下发；**代码缺省为 `shadow`（只审计不拦截），但当前平台配置为 `enforce / server / ask`，以 Server 投影为准**；
Client 只下载覆盖、不在本地生成/编辑。审批由 Server 审批中心处理，外部程序/工作区外访问需等待批准，拒绝、超时、取消均失败关闭；MCP 启用后默认放行（公开/私有权限由 MCP 代理控制）。字段语义与已知限制见
[MCP 支持矩阵](../reference/mcp-support.zh.md) §6.2/§8，契约见 `agent/docs/contracts/access-control-ws5.md`。
Hook 不配置时不生效，默认超时值内置；
需要扩展时写 `hooks.builtins` / `hooks.processes`。详见 [工具参考](../reference/tools.zh.md)。

### 3.4 工具执行上报（execution.report）

Pico 通道会在每次工具执行完成后，向同一会话发送一条 `execution.report` 帧
（`TypeExecutionReport`，载荷 `kind=execution_report`）。它**默认开启**，
且只有显式写成 `false` 才关闭：

```json
{
  "execution_report": {
    "enabled": true
  }
}
```

| 写法 | 行为 |
|---|---|
| 不写 `execution_report` | 开启（默认） |
| `"execution_report": {}` | 开启 |
| `"execution_report": {"enabled": true}` | 开启 |
| `"execution_report": {"enabled": false}` | **关闭**：不构建载荷、不入队、不发送 |

载荷字段（snake_case）：`event_id`、`agent_nickname`、`session_id`、`chat_id`、
`user_id`、`tool_name`、`tool_call_id`、`execution_type`（`skill`/`mcp`/`tool`）、
`skill_name`、`mcp_server`、`mcp_tool`、`status`（`success`/`error`）、`started_at`、
`ended_at`（RFC3339Nano）、`duration_ms`、`trigger`、`error`、`metadata`
（`model`/`turn`/`iteration`/`agent_id`/`channel`），以及只含摘要的
`arguments`（`keys`/`count`/`digest`）与 `result`（`chars`/`digest`/`error`）。

行为约定：

- `event_id = "exec-" + sha256(session_id + "|" + tool_call_id)[:24]`，同一次工具调用
  恒定，Server 可按它幂等去重；`tool_call_id` 缺失时退回 UUID。
- 上报异步进行（有界队列 256 + 单 goroutine 发送，超时 2s）。队列满、通道未连接、
  通道不支持上报都只记日志，**不影响工具结果或主循环**。
- 只有当前回合的通道能上报时才实际发送：`pico`（gateway）与 `pico_client`（客户端）
  实现了上报；CLI 等通道会被跳过。
- 参数与结果**只上报摘要**（键名/数量/长度/哈希），不上报完整结果或大参数明文；
  `error` 字段会截断到 500 字符并经过敏感数据过滤。
- 走 `AfterTool` hook 中止的回合不上报（由 hook 决定）；被 turn-profile 拒绝或批次
  中止而未执行的调用也不上报。

> 无废弃项：该配置是新增键，旧配置无需修改；`hooks` 不是替代路径（挂载 hook 会关闭
> 并发批次工具路径，故内建上报刻意不经过 hook）。

---

## 4. 工作区布局

默认工作区为 `~/.chagent/workspace`（或配置的 `agents.defaults.workspace`）：

```text
workspace/
├── sessions/          # 会话 JSONL 历史（唯一历史来源）
├── memory/            # 长期记忆（MEMORY.md 等）
├── state/             # 持久化状态（最近通道等）
├── skills/            # 技能（skills/<name>/SKILL.md）
├── .chagent/spill/   # 大工具输出落盘（自动清理）
├── AGENTS.md          # 工作区指令（也可用 CLAUDE.md / *.local.md）
├── HEARTBEAT.md       # 周期任务提示
└── config.json        # 也可显式放在工作区
```

`AGENTS.md` / `CLAUDE.md` 与技能文件的变更会在下一轮请求时自动生效，无需重启 gateway。

---

## 5. 校验规则（加载即失败）

- `version` 必须为 `2`；
- `model_list[].api_key` 必须是单数字段（出现 `api_keys` 直接报错）；
- 显式配置的数值型 context/autonomy 字段必须是正数：`autonomy.max_rounds`（1–200）、
  `autonomy.no_progress_rounds`（1–10）、`workspace_context.max_bytes`、
  `workspace_context.max_source_bytes`（> 0）；显式写 `0`/负数会在加载期报错，
  不会被静默替换为默认值；省略字段（或写 `null`）才使用默认值；
  `autonomy.round_delay_ms=0` 是合法值（不延迟），负数非法；
- `runtime_context.mode` 只允许 `system` / `snapshot`；
- `tools.skills.catalog_mode` 只允许 `context` / `system`；
- `tools.mcp.protocol` 只允许 `auto` / `modern` / `legacy`（缺省=auto，不写回配置）；
- 候选指令文件名不能含 `/`、`\`、`..`。
- 未知配置字段保持“忽略”的向后兼容语义，但启动/重载时会输出一次聚合 WARN（仅告警，不阻断启动）；已知字段类型错误仍直接报错。

非法值不会被静默降级为危险行为：加载阶段直接返回错误。

---

## 6. 延伸阅读

- [Chess 配置指南（唯一配置方式与标准样例）](chess-config.zh.md)
- [工具参考](../reference/tools.zh.md)
- [Chess Pico E2E](chess-pico-e2e.zh.md)
- [代码地图](../architecture/code-map.zh.md)
- [工作区上下文](../architecture/workspace-context.zh.md)
- [运行时上下文](../architecture/runtime-context.zh.md)
- [任务状态与自主续跑](../architecture/taskstate-autonomy.zh.md)


## 扩展工具（tools）

参考实现 原生、但 Chagent 原先缺失的工具已用 Go 重写为独立工具组（默认启用）：

```json
{
  "tools": {
    "tooling": {
      "enabled": true,
      "fs_search": { "enabled": true },
      "glob": { "enabled": true },
      "grep": { "enabled": true },
      "mcp_resources": { "enabled": true },
      "session_query": { "enabled": true },
      "subagent_control": { "enabled": true },
      "goal": { "enabled": true }
    }
  }
}
```

工具清单、能力与安全边界见 [扩展工具](../reference/extended-tools.zh.md)；整组默认启用，可整组或按子组关闭。

外部配置界面可能写出按工具名的扁平开关（`tools.glob.enabled`、`tools.task_get.enabled`、
`tools.skill.enabled` 等）。加载器会接受这些键并归一化到
`tools.*` / `tools.task` / `tools.skill_load`；同一分组内任一扁平开关为
`false` 会关闭该分组，标准嵌套写法仍优先。
完整映射见
[工具参考](../reference/tools.zh.md#扁平工具开关兼容)。


## 环境变量前缀（重命名后不兼容旧名称）

Chagent 的环境变量统一使用 **`CHAGENT_`** 前缀（例如 `CHAGENT_HOME`、`CHAGENT_WORKSPACE`、
`CHAGENT_CONFIG`、`CHAGENT_LOG_LEVEL`）。项目由 `picoclaw` 重命名为 `chagent` 时已明确
**不保留旧名称兼容**：`PICOCLAW_*` / `DDMCCLAW_*` 环境变量、旧 `picoclaw` 二进制和 `~/.picoclaw`
home 不再被识别；外部对接（chess 等）需同步改用新名称（`bin/chagent`、`CHAGENT_*`、`~/.chagent`、
`.chagent.pid`）。
