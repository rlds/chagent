# MCP 支持矩阵（MCP Support）

> 适用范围：Chagent（chess 基础 agent）的 MCP 客户端能力、协议版本、传输、Skills Beta 扩展与配置字段。
> 关键代码路径：`pkg/mcp/manager.go`、`pkg/mcp/extensions/skills/`、`pkg/tools/integration/mcp_tool.go`、`pkg/config/config.go`（`MCPConfig`）、`pkg/config/access_security.go`（`SecurityConfig`）、`pkg/access/`（WS5 执行点）。
> SDK：官方 `github.com/modelcontextprotocol/go-sdk v1.9.1`（**无 fork、无本地 replace**；T31-020 已移除 `third_party/mcp-go-sdk`）。
> 核对日期：2026-12-17（chagent HEAD `5fa3ad8`：WS5 审批链路已接入 Skills 与工具执行；`exec` 单工具结构化模式（`program`+`args`，无独立 `exec_program` 工具）；审批帧新增 `chat_id`，Server/Client/Web/Mole 已支持任务/项目/会话归属与隔离）。
> 配置权威（B11）：`config.json` 的唯一权威在 Server。Server 生成完整 artifact；Client 只下载→校验 hash→原子覆盖→`/reload`，**不在本地生成/合并/编辑配置**。本文中的配置片段只说明字段语义，实际字段由 Server 按 Agent 版本投影下发。

## 1. 协议版本与 Dual-era 协商

客户端使用 SDK 内置的 **Dual-era** 协商，不自己维护两套握手：

1. 缺省（`tools.mcp.protocol` 为 `auto`/未配置）：先按最新协议版本 `2026-07-28` 发送
   `server/discover`（请求带 `MCP-Protocol-Version` 头与 `_meta` 版本/能力/clientInfo）；
   对端不支持（`-32022`/`-32601`/HTTP 拒绝等）时，SDK 自动回退 `initialize`（按 `2025-11-25`），
   服务端仍可继续协商降级；
2. `legacy`：跳过 Modern 探测，直接 `initialize`（`2025-11-25`）；
3. `modern`：只接受 `2026-07-28`，对端不支持时报错而不静默回退（避免“配置 modern 实际连成 Legacy”）。

| 协议版本 | 支持 | 说明 |
|---|---|---|
| **`2026-07-28`** | ✅ Modern（默认优先） | 无状态模型：无 `initialize`/session；每请求带 `_meta` 与标准头；`server/discover` 返回版本/能力/扩展；结果带 `resultType`。 |
| `2025-11-25` | ✅ Legacy（可协商） | Legacy 最新版本；SDK 回退 initialize 时请求该版本。 |
| `2025-06-18` | ✅ Legacy（可协商） | 引入 `structuredContent`；已透传到模型可见结果。 |
| `2025-03-26` | ✅ Legacy（可协商） | 引入 Streamable HTTP；`type=http` 使用该传输。 |
| `2024-11-05` | ✅ Legacy（可协商） | 旧版 HTTP+SSE 传输；`type=sse` 仅用于兼容旧 server。 |
| `2026-06-30` | ❌ 不再支持 | go-sdk v1.7.0+ 已移除该版本；旧 fork 已删除；对端仅支持该版本时连接失败（兼容矩阵“已知不支持”）。 |
| 其它（如 `2027-01-01`） | ❌ | 客户端以 `unsupported protocol version` 拒绝，不会静默接受。 |

证据链：
- 代码：`pkg/mcp/manager.go` 的 `MCPProtocolVersions`/`LatestMCPProtocolVersion`（与
  `mcp.SupportedProtocolVersions()` 对齐）；`newMCPClient()` 只设置 `ClientSessionOptions.ProtocolVersion`
  （auto 传 nil，交给 SDK 协商），modern 模式额外用发送中间件禁止 `initialize` 回退；`connectServer()`
  记录 `protocol_version/era/protocol_mode/fallback/sessionless` 并写入连接事件。
- 测试：`pkg/mcp/protocol_version_test.go`（SDK in-memory fake server 记录实际发出的
  `server/discover`/`initialize`：Modern 协商、Legacy 自动回退、legacy 模式跳过探测、modern 模式拒绝回退、
  服务端降级、未知版本拒绝）；`pkg/mcp/dual_era_http_test.go`（真实 Streamable HTTP 服务端：
  Modern Stateless 成功、非 Stateless 自动回退、仅 Legacy 服务端回退、legacy/modern 模式行为）。

> 说明：`pkg/mcp/dual_era_http_test.go` 使用同版本 SDK 收窄 `ServerOptions.SupportedProtocolVersions`
> 模拟“仅 Legacy 的旧 Server”。**真实旧 Server + 新 chagent 链路（含 `-32022`/HTTP 行为）仍待整体兼容矩阵复测**；
> Server 侧 Modern 端点必须 `Stateless=true`（已实现），否则客户端会静默回退 Legacy。

## 2. 传输

| `type` | 协议 | 状态 | 说明 |
|---|---|---|---|
| `stdio` | 全部 | ✅ | `command`/`args`/`env`/`env_file`；子进程隔离传输。子进程生命周期绑定 MCP session（不是 reload/turn 请求 ctx），reload 或回合结束后 server 不会被误杀；session/manager 关闭时由 transport.Close 回收（含 SIGTERM/SIGKILL 兜底）。 |
| `http` / `streamable-http` | 2025-03-26+，含 Modern | ✅ | Streamable HTTP，`DisableStandaloneSSE=true`（一问一答式 POST，不保持独立 SSE 流）。Modern 需要服务端 Streamable HTTP 以 `Stateless=true` 提供，否则会自动回退 Legacy（见 §1）。 |
| `sse` | 2024-11-05 专用 | ⚠️ 兼容 | 旧版 HTTP+SSE（GET /sse + POST endpoint）。新 server 请用 `http`。SSE 传输固定走 Legacy：`auto` 会规范化为 `legacy`（不发送 Modern `server/discover`，失败探测会断开旧 SSE 会话）；`protocol=modern` + `type=sse` 是非法组合，连接前报错。 |

未显式写 `type` 时按配置自动推断：有 `command` → `stdio`；有 `url` → **`sse`（旧版 HTTP+SSE，兼容语义）**，见 `pkg/config/mcp_transport.go`。**要使用最新 Streamable HTTP，必须显式写 `"type": "http"`（或 `streamable-http`）**。

## 3. 客户端 capability 声明

| capability | 是否声明 | 说明 |
|---|---|---|
| `roots`（`listChanged:true`） | ✅ 声明 | SDK 默认；但 **roots 列表当前为空**（见 §9 已知限制）。Modern 下通过每请求 `_meta.clientCapabilities` 携带。 |
| `sampling` | ❌ 不声明 | chagent 不把自身模型暴露为 MCP sampling 后端；该特性自 2026-07-28 起已弃用（SEP-2577）。 |
| `elicitation` | ❌ 不声明 | 无交互式 UI 可渲染 form/url；不声明是安全默认（服务端会得到“不支持”，而不是永久挂起）。 |
| `extensions`（Skills Beta） | ✅ 已实现，默认关闭 | `tools.mcp.skills.enabled=true` 且服务端在 `server/discover` 声明 `io.modelcontextprotocol/skills` 且连接为 Modern（2026-07-28+）时启用；关闭时零请求、零行为变化。详见 §5。 |

## 4. 协议特性支持表

| 特性 | 协议版本 | 状态 | 说明 / 原因 / 后续建议 |
|---|---|---|---|
| `server/discover` | 2026-07-28 | ✅ | SDK 内置；连接事件携带协商版本/era/fallback，便于可观测。 |
| `_meta`（protocolVersion/clientInfo/clientCapabilities） | 2026-07-28 | ✅ 自动 | SDK 对每个出站请求自动注入；chagent 不手工拼装。 |
| 标准头（`MCP-Protocol-Version`/`Mcp-Method`/`Mcp-Name`） | 2026-07-28 | ✅ 自动 | SDK 自动生成；`-32020 HeaderMismatch` 由 SDK 处理（CallTool 会刷新工具定义重试）。 |
| `resultType` / `input_required`（MRTR） | 2026-07-28 | ⚠️ 部分 | SDK 默认启用 MRTR 中间件；工具层对 `NeedsInput()` 目前按失败处理（`pkg/tools/integration/mcp_tool.go`），无交互输入的场景不阻塞。 |
| tools（`tools/list`、`tools/call`） | 2024-11-05+ | ✅ 已支持 | 连接后列出工具并包装为 `mcp_<server>_<tool>`；支持分页。 |
| `structuredContent` | 2025-06-18+ | ✅ 已支持 | `CallToolResult.StructuredContent` 非空时以紧凑 JSON 追加到模型可见结果（标记 `[MCP 结构化内容]`），纳入大文本 artifact/spill 机制；与 Content 重复时去重。 |
| `tools/list_changed` 自动刷新 | 2025-06-18+（Modern 走 `subscriptions/listen`） | ✅ 已支持（Manager + agent 重注册） | Legacy 由 `ClientOptions.ToolListChangedHandler` 收通知后异步 `tools/list` 刷新；Modern 由 SDK 在 `subscriptions/listen` 长请求上分发。刷新后经 `WithToolListChangedHandler`/`SetToolListChangedHandler` 回调，`pkg/agent/agent_mcp.go` 对 agent registry 增量注册/注销。单测：`pkg/mcp/tool_list_changed_test.go`。 |
| Skills Beta（`skills/list`/`skills/get`/`resources/read`） | 2026-07-28+ | ✅ 已支持（默认关闭） | 见 §5；仅 Modern 且服务端声明扩展时可用。 |
| roots 实际值 | 2024-11-05+ | ⚠️ 能力已声明、列表为空（已知限制） | 未给 SDK client 注册 `file://` workspace root，filesystem 类 server 拿不到工作区路径（`roots/list` 返回空数组）。接线点：`connectServer` 前 `client.AddRoots(...)`。 |
| elicitation（form/url） | 2025-06-18（url 2025-11-25） | ❌ 不支持 | chess/pico 无交互 UI；不声明 capability 避免 server 等待永不返回的请求。 |
| sampling / logging | 2024-11-05+ | ❌ 不主动使用 | 不声明/不实现；2026-07-28 起协议层已弃用（SEP-2577），保留兼容窗口。 |
| resources / prompts | 2024-11-05+ | ⚠️ resources 部分支持（扩展工具）；prompts 未暴露 | resources 通过扩展工具 `pkg/tools/mcpresources` 暴露三件套：`list_mcp_resources`、`list_mcp_resource_templates`、`read_mcp_resource`（只读，大文本/二进制落 `.artifacts/mcp-resources/`，带大小/数量上限）；`resources/list_changed` 与 `resources/subscribe` 尚未处理。Skills 的 `resources/read` 由 Skills 客户端内部调用，不经过该扩展工具。 |
| tasks | 2025-11-25 新增 | ❌ 不支持 | v1.9.1 SDK 仍未提供 `tasks/*` 客户端 API；后续单独评估。 |

## 5. Skills Beta 扩展（`io.modelcontextprotocol/skills`）

> 状态：**已实现（Beta，默认关闭）**；Server 侧服务与 chagent 客户端均已提交（`ff741cc`）。规范依据 ext-skills / SEP-2640，base 协议 `2026-07-28`+。

### 5.1 生效条件（全部满足才启用）

1. `tools.mcp.skills.enabled=true`（默认 false）；
2. 连接协商为 Modern（`2026-07-28`+）；
3. 服务端 `server/discover` 同时声明 `resources` 与 `extensions["io.modelcontextprotocol/skills"]`；
4. 该 MCP server 在 Agent 的 `mcpServers` 白名单内。

不满足时：不发起任何 `skills/*` 请求、不挂载远端技能源，本地 Skills 行为逐字节不变。

### 5.2 行为

| 能力 | 说明 |
|---|---|
| `skills/list` | 分页（上限 20 页）+ 目录缓存：优先使用服务端 `ttlMs`（钳制 1s–1h，缺省 300s），`cache_ttl_seconds` 可覆盖/禁用；过期后台刷新，失败 30s 退避。 |
| `skills/get` | 加载单个技能前刷新 entry（内容绑定）；前端展示的名称空间为 `<server>:<skill>`。 |
| `resources/read` | 读取 `skill://<slug>/SKILL.md` 与清单内附件；校验 size/`sha256` digest/frontmatter 一致性（不一致拒绝加载并输出诊断）。 |
| `resources/directory/read` | 客户端已支持但**服务端固定 `directoryRead=false`**，未声明时绝不请求。 |
| 与本地 Skills 合并 | 远端名带 `<server>:` 前缀；默认本地优先（`local_first` 可配置）；同名冲突保留优先者、不静默丢弃；远端不可用/失败时静默回退本地。 |
| 内容安全 | SKILL.md 正文前注入来源与“不可信、不得扩大权限/绕过策略”标注；内容只做内存缓存，**不写工作区/磁盘**；附件仅允许读取清单内 URI。 |
| 审计 | 结构化审计事件 `mcp.skill.list/get/read/load/denied/fallback`（caller/server/uri/digest/结果/耗时/协议）；默认写结构化日志。 |
| 内置 MCP 接入 | Server 启动时若 `mcp.skills.enabled` 与 `mcp.skills.service.enabled` 同时开启，`skills.AttachRuntime` 会把 Skills 扩展增量挂载到原内置 MCP 全局 `/api/v1/mcp` 与分类 `/api/v2/:type/mcp` Runtime：原工具、协议、权限不变，额外声明 `io.modelcontextprotocol/skills` 并提供 `skills/list`/`skills/get`/`resources/read`。技能只由**原内置 MCP 工具接口**自动生成（每个工具一个 `agent-list` 形式的 SKILL.md + `references/schema.json`；分类端点只含本分类工具技能），不混入 SkillHub 外部技能；独立服务 `/api/v2/skills/mcp` 保留用于 SkillHub 外部技能。Web `/mcp` 保留原工具管理并新增内置接口 Skills 面板。 |
| 审批 | `require_approval=true` 时，`NewClients` 注入 `NewAccessApprover()`：技能正文进入上下文前经 WS5 `ApproveSkillAccess` → 审批 Broker/租约/审计，明确放行才加载；拒绝、超时、无审批通道、租约无效一律失败关闭（内容不进入上下文）。默认 `require_approval=false`（仅审计后放行）。 |

### 5.3 配置字段（`tools.mcp.skills`，全部可选、零值不落盘）

| 字段 | 默认 | 说明 |
|---|---|---|
| `enabled` | `false` | 是否消费服务端 Skills 扩展。 |
| `cache_ttl_seconds` | `0` | `0`=用服务端 `ttlMs`；`>0`=固定时长；`<0`=不缓存目录。 |
| `local_first` | `true` | 与本地同名技能的优先级（远端始终带 `<server>:` 前缀，默认不遮蔽本地）。 |
| `request_timeout_seconds` | `15` | 单次 `skills/list`/`skills/get`/`resources/read` 超时；非法值回退默认。 |
| `require_approval` | `false` | 为 true 时必须有 WS5 审批放行（绑定技能 URI、SKILL.md digest 与文件清单）；审批不可用/拒绝/超时/租约无效均失败关闭。 |

## 6. 配置字段

### 6.1 MCP（`tools.mcp`）

| 字段 | 默认 | 说明 |
|---|---|---|
| `enabled` | 省略=按 servers 自动启用 | 显式 `false` 关闭 MCP（即使配了 servers）；只配 `servers` 时自动启用。 |
| `servers.<name>.type` | 按 `url`→`sse`、`command`→`stdio` 推断 | 新 server 请显式 `http`/`streamable-http`。 |
| `protocol` | 缺省=`auto`（不写回配置） | `auto`/`modern`/`legacy`；非法值加载期报错。 |
| `keepalive_interval` | `30`（秒） | `0`=默认 30s；负数=关闭。**Modern 协议已移除 ping，仅 Legacy 生效**。 |
| `max_inline_text_chars` | `16384` | MCP 文本内联上限（超出落 `.artifacts/mcp/`）。 |
| `discovery.enabled` | 关闭 | MCP 工具发现/隐藏。 |
| `skills.*` | 见 §5.3 | Skills Beta 扩展。 |

MCP 工具调用超时说明：

- `Manager.CallTool` 直接把调用方 `ctx` 传给 SDK `Session.CallTool`，自身不额外写死单次请求超时；
  模型侧工具请求统一由工具注册表的单次执行超时约束。
- 默认上限为 `tools.execute_timeout_seconds`（缺省 **300 秒**）；模型可在每次工具调用中传入
  通用可选参数 `tool_timeout_seconds`（整数秒，`1` 到系统常量上限 **3600 秒**）
  自主调整本次 MCP 工具/普通工具的执行预算。无需外部配置，该参数由框架消费，
  不会出现在发往 MCP 服务端的 `arguments` 中；也不改写 MCP 服务端原始 `inputSchema`。
  为让严格遵循工具 schema 的模型可靠传入，注册表会在**发送给模型的 MCP 工具定义**中
  追加该可选参数（仅在定义副本上追加，服务端原始 schema 不变）。
- 超时错误反馈会说明本次生效上限与可调范围，模型可依据反馈调大后重试；工具自身更短的超时仍生效。
- `tools.mcp.skills.request_timeout_seconds`（默认 15 秒）只约束 `skills/list` 等扩展内部请求；
  `notifications/tools/list_changed` 后的列表刷新由后台 `15` 秒超时兜底，均不占用模型工具调用预算。

### 6.2 安全访问（`security`，WS5；Server 版本感知投影）

> 重要：`security` 段由 Server 通过 artifact 投影（阈值 `security.agent.min_version`，默认 `1.7.0`，可 `system_configs` 覆盖）。**旧版本/未知版本不会收到该段**；chagent 侧所有字段可选、零值不落盘、默认不改变既有行为。

| 字段 | 默认（未配置/旧配置） | 说明 |
|---|---|---|
| `access_control.mode` | `shadow` | `off`（恢复旧行为）/`shadow`（只审计不拦截）/`enforce`（按策略拦截）。 |
| `external_access.default` | `deny` | 工作区外/外部程序默认决策：`deny`/`ask`（代码缺省 `deny`；当前 Server 投影配置为 `ask`）。MCP 工具已配置并启用时默认 `allow`（显式 deny 仍优先）。 |
| `external_access.max_lease_ttl_seconds` | `3600` | 租约时长上限。 |
| `grants[]` | 空 | 配置授权：`{id,kind(path/program/mcp),path/program/server/tool,ops,mode,source,expires_at,note}`；Server 投影的授权 `source=server`。 |
| `fs.deny_paths[]` | 空 | 工作区敏感目录拒绝清单（由 Server 设置投影，默认空）。 |
| `exec.mode` | 兼容旧语义 | `allowlist`/`deny`（有 `allow_programs` 时强制 allowlist）；旧 `exec` 护栏保留为 UX 层。 |
| `exec.allow_programs[]` / `deny_programs[]` | 空 | 结构化程序白名单/黑名单（Server 策略投影）。 |
| `approval.mode` | `chat` | `server`/`chat`/`off`；代码缺省 `chat`（聊天降级为预留），当前 Server 投影配置为 `server`，以 Server 审批中心 + 失败关闭为主。 |
| `approval.timeout_seconds` | `120` | 审批阻塞超时。 |
| `approval.lease_key` | 空（旧版本不投影） | Server 每 Agent 派生密钥（base64 32 字节）；用于校验审批租约。**chagent 必须使用 artifact 中的该值**，不得自行推导。 |
| `approval.require_two_person` | `false` | 双人审批预留。 |
| `audit.local` / `audit.server` | 本地开启 / 服务端上传需显式注入 | 本地 JSONL 默认开启；Server 已提供 `/api/v1/agent-access/events` 接收端点与审批/决策/租约账本写入；chagent 经 `WithAccessAuditUploader` 注入 Client 上报通道，当前默认未注入，不能视为已双写。 |
| `revision` | `0` | Server 开关+策略的稳定哈希；revision 变化会使旧租约失效。 |
| `desktop` / `mcp_tools` / `external_tools` | 占位 | 电脑操作（仅设计预留，**无 GUI 实现**）、MCP 工具策略、外部工具策略。 |

配置约束：
- 未知字段：WARN + 忽略（B12），已知字段继续生效；旧二进制（v1.6）仍严格，靠 Server 版本感知投影避免收到新字段。
- 非法枚举/相对 grant 路径/越界 ops/短 `lease_key` 等：加载期显式报错（失败关闭），不静默降级。
- Client 不写配置：以上字段由 Server artifact 下发，Client 只下载覆盖（B11）。

## 7. 配置示例

> 以下仅说明字段语义；实际 `config.json` 由 Server 生成并下发（Client 只读下载）。旧配置不包含这些字段时行为与升级前一致。

```json
{
  "tools": {
    "mcp": {
      "protocol": "auto",
      "keepalive_interval": 30,
      "max_inline_text_chars": 16384,
      "servers": {
        "chess": {
          "type": "http",
          "url": "https://mcp.example.invalid/mcp",
          "enabled": true,
          "headers": { "Authorization": "Bearer YOUR_MCP_TOKEN" }
        },
        "local-fs": {
          "type": "stdio",
          "command": "npx",
          "args": ["-y", "@modelcontextprotocol/server-filesystem", "/workspace"],
          "env": { "LOG_LEVEL": "info" },
          "enabled": true
        }
      },
      "skills": {
        "enabled": false,
        "cache_ttl_seconds": 0,
        "local_first": true,
        "request_timeout_seconds": 15,
        "require_approval": false
      }
    }
  },
  "security": {
    "access_control": { "mode": "shadow" },
    "external_access": { "default": "deny", "max_lease_ttl_seconds": 3600 },
    "grants": [],
    "fs": { "deny_paths": [] },
    "exec": { "mode": "allowlist", "allow_programs": [], "deny_programs": [] },
    "approval": { "mode": "chat", "timeout_seconds": 120, "lease_key": "<Server 投影的 base64 密钥>" },
    "audit": { "local": true, "server": false },
    "revision": 0
  }
}
```

语义补充：
- 省略 `enabled` + 配了 `servers` → 自动启用（servers-only）；**显式** `"tools.mcp.enabled": false` → 关闭 MCP。
- 单个 server 的 `"enabled": false` 只跳过该 server；全部 disabled 时不连接、不报错。
- `protocol` 缺省值不写回 config.json（旧版本 chagent 读取时不出现未知字段）；非法值加载期报错。
- `skills.enabled` / `security` 为零值时**不参与序列化**，保证旧版本可读；`security` 是否出现取决于 Server 版本门控。
- `keepalive_interval` 对 Modern 无效；`max_inline_text_chars` 超出落 `.artifacts/mcp/`；`discovery.enabled` 控制工具发现。

## 8. 安全访问（WS5）与 MCP 工具调用

> 状态（2026-12-17，chagent HEAD `5fa3ad8`）：WS5 引擎/租约/审批 Broker/审计/pico 帧、VFS/grant roots、`exec` 工作区化 + `program`/`args` 结构化模式均已实现并完成真实联调；审批链路（chagent → Client → Server → Web/Mole → Client → chagent）已贯通，支持按 `task_id` / `project_id` / `conversation_id` 归属与隔离。当前运行配置为 `enforce / server / ask`。**未新增独立 `exec_program` 工具**，仍统一为 `exec` 单工具结构化模式（工具名 `exec`，结构化参数 `program` + `args`）。
> 契约：`agent/docs/contracts/access-control-ws5.md`；审批 UI：Web `/access`；Client 转发：`client/internal/connection/access_forwarder.go`。
> 内置接口 Skills 示例与联调命令见 `examples/skills-on-mcp/README.md`（`agent-list` 对应原 `agent_list`；2026-12-17 真实 Server 验证：原内置 `/api/v1/mcp` 同时返回 172 个原工具 + 172 个内置接口技能，分类 `/api/v2/agent/mcp` 返回 22 个工具 + 22 个本分类技能；技能目录不含 SkillHub 外部技能；chagent 真实 Manager 直连内置 `/api/v1/mcp` 加载 `agent-list` 的 SKILL.md 与 `references/schema.json` 通过）。

| 环节 | 行为 |
|---|---|
| 决策 | 工具执行前经 `pkg/access.Engine.Check`：优先级 `deny > lease > grant > default`；工作区内 `fs` 默认 `allow`，工作区外 `fs`/外部程序默认 `deny`（当前配置 `ask` 触发审批）；MCP 工具已配置并启用默认 `allow`（显式 `deny` 仍优先）；`off` 恢复旧行为，`shadow` 恒放行但写 `would_be` 审计。 |
| 授权来源 | 配置 grant（Server 授权管理投影）、审批租约（Server 审批中心签发）、命令授权（`/allow` 预留）。 |
| 租约 | canonical JSON + HMAC-SHA256 + base64；绑定 agent/session/turn/resource/ops/参数摘要；TTL/once/max_uses/revision；Server 与 chagent 使用同一规范与每 Agent 派生密钥。 |
| 审批链路 | chagent `access.request`（携带 `chat_id`、具体 `args`）→ Client 解析 `task_id`/`project_id`/`conversation_id` 并转发 → Server 审批中心（Web `/access`、Mole `/access` 与 `/chat`）→ `access.decision`/`access.revoke` → chagent Broker → 放行/失败关闭；超时/断连/撤销/租约无效一律失败关闭。审批人可看到程序与实际参数；任务详情仅展示本任务审批，Agent 直聊聚合展示全部并标归属。 |
| 审计 | 本地 `<ws>/state/access/audit-YYYYMM.jsonl`（0600、按月轮转）；Server 账本由审批/决策/租约链路写入并可接收 `/agent-access/events`；chagent 跨进程上传需显式注入 `WithAccessAuditUploader`，当前默认未注入。 |
| 文件/执行 | 工作区 + grant roots 使用 `os.Root`；`exec` 在 enforce 下仅工作区，并支持 `program`/`args` 结构化模式（argv、无 shell、程序白名单、默认 ask，命中 grant/租约/审批后允许）；**不新增独立工具**；越界需 grant/租约/审批。模型提示词明确：外部程序审批参数会展示给审批人，拒绝/超时/取消后不得重试、换工具或绕过。 |
| 配置来源 | `security.*` 由 Server artifact 投影（版本感知）；Client 只下载覆盖（B11）。 |

## 9. 已知限制汇总（按优先级）

1. **Modern 服务端必须开启 Stateless**：go-sdk v1.9.1 的 Streamable HTTP 只在
   `StreamableHTTPOptions.Stateless=true` 时接受 `2026-07-28` 请求；否则客户端会自动回退 Legacy
   （连接可用但不走 Modern）。Server 已开启，验收需断言实际协商版本。
2. **roots 列表为空**：能力已声明，filesystem server 无法自动定位工作区；接线点见 §4。
3. **resources/list_changed 未处理**：`resources/list_changed` / `resources/subscribe` 未接线，
   `list_mcp_resources` 读到的是调用时快照；`tools/list_changed` 已完整支持。
4. **elicitation / sampling / prompts / tasks 不支持**：原因与后续见 §4，不假装支持。
5. **Modern 无 keepalive**：协议移除 ping，长连接失活依赖传输错误/请求超时；前端 UI 不应假设有 30s ping。
6. **SSE 只支持 Legacy**：`type=sse` 的 auto 模式固定按 `legacy` 处理；Modern 必须 `type=http` + Stateless 服务端（或 stdio）。
7. **Skills Beta 限制**：仅 Modern + 服务端声明扩展时可用；Server `directoryRead=false`；附件暂无模型可见读取工具；`require_approval=true` 已接入 WS5 审批（`NewAccessApprover`，绑定技能 URI/digest/文件清单，失败关闭）；默认 `require_approval=false` 仅审计放行。
8. **WS5 enforce 注意事项**：`pkg/access`、VFS/grant roots、`exec` 工作区化/结构化模式已实现；未新增独立 `exec_program` 工具。当前配置 `enforce / server / ask`，真实任务、审批通过/拒绝/超时、MCP 公开/私有权限与跨端隔离已验证；无法字面量化的旧正则白名单在 `enforce` 下显式拒绝（失败关闭）而非静默放行；旧 `exec` 配置迁移仍需按环境核对。
9. **stdio 子进程生命周期**（已修复，保留说明）：实现曾用请求 ctx 作为 `exec.CommandContext`
   的 context，导致 `/reload` 或回合结束后 stdio MCP server 被误杀。现改为 session 绑定：
   `context.WithoutCancel` + transport.Close 显式 cancel/回收；回归测试 `pkg/mcp/stdio_lifecycle_test.go`。
10. **MCP 工具重名冲突**：不同 server/内核注册同名工具时保留既有注册并输出 WARN，后注册者
    不静默覆盖；同一 server 通过 `tools/list_changed` 更新自身工具时允许原位更新。
11. **旧版本兼容依赖 Server 投影**：旧 v1.6 严格二进制不会收到 `tools.mcp.protocol`/`tools.mcp.skills`/`security`；若手工把新字段写进旧配置会启动失败（预期）。
12. **真实环境验证范围**：2026-12-17 已完成 Server+MySQL+Client+chagent+Web/Mole 真实联调（普通任务、审批通过/拒绝/超时、任务/项目归属隔离、MCP 公开/私有权限、5 端全量测试与 QA 全门禁）；旧/新二进制完整矩阵、性能/混沌/安全专项测试未在本轮范围内。

## 10. 测试与校验

```bash
# 构建
(cd chagent && go build ./... && go vet ./pkg/mcp/... ./pkg/config ./pkg/agent ./pkg/access ./pkg/channels/pico)

# MCP 协议/Dual-era/传输
(cd chagent && go test ./pkg/mcp/... ./pkg/tools/integration/... ./pkg/config/... -count=1)
(cd chagent && go test -race ./pkg/mcp ./pkg/config -count=1)
(cd chagent && go test -tags=integration ./pkg/mcp -run TestIntegration_StreamableHTTPCompatibility -count=1)

# Skills Beta（真实 SDK 服务端；关闭时零请求）
(cd chagent && go test -count=1 ./pkg/mcp/extensions/skills ./pkg/skills ./pkg/config)
(cd chagent && go test -run TestManagerEndToEnd -v ./pkg/mcp/extensions/skills)

# WS5 访问控制（默认 shadow 零行为变化；enforce 需 T31-085 后再开）
(cd chagent && go test -count=1 ./pkg/access ./pkg/config ./pkg/channels/pico ./pkg/agent)
(cd chagent && go test -race -count=1 ./pkg/agent ./pkg/access)

# 全量短测
(cd chagent && go test -short ./...)
```

- `pkg/mcp/protocol_version_test.go`：Dual-era 协商断言（Modern 2026-07-28、Legacy 自动回退、
  legacy 模式跳过 discover、modern 模式拒绝回退、服务端降级、未知版本拒绝）。
- `pkg/mcp/dual_era_http_test.go`：真实 Streamable HTTP 服务端矩阵（Modern Stateless 成功 /
  非 Stateless 自动回退 / 仅 Legacy 回退 / legacy 模式 / modern 模式失败）与连接事件属性。
- `pkg/mcp/manager_test.go`：连接生命周期、显式关闭、servers-only 自动启用、重连等。
- `pkg/mcp/tool_list_changed_test.go`：`tools/list_changed` → Manager 刷新 + 回调。
- `pkg/mcp/stdio_lifecycle_test.go`：stdio 子进程生命周期绑定 MCP session。
- `pkg/mcp/extensions/skills/{types,e2e,manager_e2e,real_server_fixture}_test.go`：Skills 线格式、
  真实 SDK 端到端、开关关闭零请求、真实 Server 夹具 E2E（未设环境变量自动 SKIP）。
- `pkg/config/{mcp_protocol_test,mcp_skills_test,access_security_test,unknown_fields_test}.go`：
  协议/技能字段默认不落盘、非法值拒绝、security 解析、未知字段 WARN+忽略。
- live E2E（真实模型/真实 Server）：待整体测试统一执行；旧 v1.6 Server 组合纳入兼容矩阵。

## 11. 参考

- 契约与索引（chess 仓库）：`agent/docs/contracts/README.md`、`mcp-2026-07-28.md`、`mcp-skills-beta.md`、`access-control-ws5.md`、`mcp-migration-rollback-deprecation.md`
- 任务书：`task/TASK-031-MCP-2026-07-28与SkillsBeta统一升级任务书.md`（v1.1）
- 实现证据：`task/TASK-031-evidence/`（T31-031/032/082/083/084 等）
- 兼容基线：`qa/mcp/baseline/`
