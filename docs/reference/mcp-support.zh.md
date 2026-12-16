# MCP 支持矩阵（MCP Support）

> 适用范围：Chagent chess 基础 agent 的 MCP 客户端能力、协议版本、传输与最新协议特性支持。
> 关键代码路径：`pkg/mcp/manager.go`、`pkg/tools/integration/mcp_tool.go`、`pkg/config/config.go`（`MCPConfig`）。
> SDK：官方 `github.com/modelcontextprotocol/go-sdk v1.9.1`（无 fork、无本地 replace；T31-020 已移除 `third_party/mcp-go-sdk`）。
> 核对日期：2026-12-16（协议版本常量见 `pkg/mcp/manager.go`）。

## 1. 协议版本与 Dual-era 协商

客户端使用 SDK 内置的 **Dual-era** 协商，不自己维护两套握手：

1. 缺省（`tools.mcp.protocol` 为 `auto`/未配置）：先按最新协议版本 `2026-07-28` 发送
   `server/discover`（请求带 `MCP-Protocol-Version` 头与 `_meta` 版本/能力/clientInfo）；
   对端不支持（`-32022`/`-32601`/HTTP 拒绝等）时，SDK 自动回退 `initialize`（固定按 `2025-11-25`），
   服务端仍可继续协商降级；
2. `legacy`：跳过 Modern 探测，直接 `initialize`（`2025-11-25`）；
3. `modern`：只接受 `2026-07-28`，对端不支持时报错而不静默回退（避免“配置 modern 实际连成 Legacy”）。

| 协议版本 | 支持 | 说明 |
|---|---|---|
| **`2026-07-28`** | ✅ Modern（默认优先） | 无状态模型：无 `initialize`/session；每请求带 `_meta` 与标准头；`server/discover` 返回版本/能力/扩展；结果带 `resultType`。 |
| `2025-11-25` | ✅ Legacy（可协商） | Legacy 最新版本；SDK 回退 initialize 时请求该版本。 |
| `2025-06-18` | ✅ Legacy（可协商） | 引入 `structuredContent`；本项目已透传到模型可见结果。 |
| `2025-03-26` | ✅ Legacy（可协商） | 引入 Streamable HTTP；本项目 `type=http` 使用该传输。 |
| `2024-11-05` | ✅ Legacy（可协商） | 旧版 HTTP+SSE 传输；`type=sse` 仅用于兼容旧 server。 |
| `2026-06-30` | ❌ 不再支持 | go-sdk v1.7.0+ 已移除该版本；旧 chagent 的 fork 已删除，对端仅支持该版本时连接失败（兼容矩阵“已知不支持”）。 |
| 其它（如 `2027-01-01`） | ❌ | 客户端以 `unsupported protocol version` 拒绝，不会静默接受。 |

证据链：
- 代码：`pkg/mcp/manager.go` 的 `MCPProtocolVersions`/`LatestMCPProtocolVersion`（与
  `mcp.SupportedProtocolVersions()` 对齐）；`newMCPClient()` 只设置 `ClientSessionOptions.ProtocolVersion`
  （auto 传 nil，交给 SDK 协商），modern 模式额外用发送中间件禁止 `initialize` 回退；`connectServer()`
  记录 `protocol/era/protocol_mode/fallback` 并写入连接事件。
- 测试：`pkg/mcp/protocol_version_test.go`（SDK in-memory fake server 记录实际发出的
  `server/discover`/`initialize`：Modern 协商、Legacy 自动回退、legacy 模式跳过探测、modern 模式拒绝回退、
  服务端降级、未知版本拒绝）；`pkg/mcp/dual_era_http_test.go`（真实 Streamable HTTP 服务端：
  Modern Stateless 成功、非 Stateless 自动回退、仅 Legacy 服务端回退、legacy/modern 模式行为）。

> 说明：`pkg/mcp/dual_era_http_test.go` 使用同版本 SDK 收窄 `ServerOptions.SupportedProtocolVersions`
> 模拟“仅 Legacy 的旧 Server”。**真实 v1.6.1 旧 Server ↔ 新 chagent 链路（含 `-32022`/HTTP 行为）需在
> Server T31-011/T31-012 完成后按 T31-050 兼容矩阵复测**。

## 2. 传输

| `type` | 协议 | 状态 | 说明 |
|---|---|---|---|
| `stdio` | 全部 | ✅ | `command`/`args`/`env`/`env_file`；子进程隔离传输。子进程生命周期绑定 MCP session（不是 reload/turn 请求 ctx），reload 或回合结束后 server 不会被误杀；session/manager 关闭时由 transport.Close 回收（含 SIGTERM/SIGKILL 兜底）。 |
| `http` / `streamable-http` | 2025-03-26+，含 Modern | ✅ | Streamable HTTP，`DisableStandaloneSSE=true`（一问一答式 POST，不保持独立 SSE 流）。Modern 需要服务端 Streamable HTTP 以 `Stateless=true` 提供，否则会自动回退 Legacy（见 §4）。 |
| `sse` | 2024-11-05 专用 | ⚠️ 兼容 | 旧版 HTTP+SSE（GET /sse + POST endpoint）。新 server 请用 `http`。SSE 传输固定走 Legacy：`auto` 会规范化为 `legacy`（不发送 Modern `server/discover`，失败探测会断开旧 SSE 会话）；`protocol=modern` + `type=sse` 是非法组合，连接前报错。 |

未显式写 `type` 时按配置自动推断：有 `command` → `stdio`；有 `url` → **`sse`（旧版 HTTP+SSE，兼容语义）**，见 `pkg/config/mcp_transport.go:21-32`（URL→sse 分支在 :25-26）。**要使用最新 Streamable HTTP，必须显式写 `"type": "http"`（或 `streamable-http`）**。

## 3. 客户端 capability 声明

| capability | 是否声明 | 说明 |
|---|---|---|
| `roots`（`listChanged:true`） | ✅ 声明 | SDK 默认；但 **roots 列表当前为空**（见 §4 已知限制）。Modern 下通过每请求 `_meta.clientCapabilities` 携带。 |
| `sampling` | ❌ 不声明 | chagent 不把自身模型暴露为 MCP sampling 后端；该特性自 2026-07-28 起已弃用（SEP-2577）。 |
| `elicitation` | ❌ 不声明 | 无交互式 UI 可渲染 form/url；不声明是安全默认（服务端会得到“不支持”，而不是永久挂起）。 |
| `extensions`（Skills Beta） | 预留 | `tools.mcp.skills.enabled` 占位默认关闭，由 T31-032 消费 `io.modelcontextprotocol/skills`。 |

## 4. 协议特性支持表

| 特性 | 协议版本 | 状态 | 说明 / 原因 / 后续建议 |
|---|---|---|---|
| `server/discover` | 2026-07-28 | ✅ | SDK 内置；连接事件携带协商版本/era/fallback，便于可观测。 |
| `_meta`（protocolVersion/clientInfo/clientCapabilities） | 2026-07-28 | ✅ 自动 | SDK 对每个出站请求自动注入；chagent 不手工拼装。 |
| 标准头（`MCP-Protocol-Version`/`Mcp-Method`/`Mcp-Name`） | 2026-07-28 | ✅ 自动 | SDK 自动生成；`-32020 HeaderMismatch` 由 SDK 处理（CallTool 会刷新工具定义重试）。 |
| `resultType` / `input_required`（MRTR） | 2026-07-28 | ⚠️ 部分 | SDK 默认启用 MRTR 中间件；工具层对 `NeedsInput()` 目前按失败处理（见 `pkg/tools/integration/mcp_tool.go`），无交互输入的场景不阻塞。 |
| tools（`tools/list`、`tools/call`） | 2024-11-05+ | ✅ 已支持 | 连接后列出工具并包装为 `mcp_<server>_<tool>`；支持分页。 |
| `structuredContent` | 2025-06-18+ | ✅ 已支持 | `CallToolResult.StructuredContent` 非空时以紧凑 JSON 追加到模型可见结果（标记 `[MCP 结构化内容]`），纳入大文本 artifact/spill 机制；与 Content 重复时去重。 |
| `tools/list_changed` 自动刷新 | 2025-06-18+（Modern 走 `subscriptions/listen`） | ✅ 已支持（Manager + agent 重注册） | Legacy 由 `ClientOptions.ToolListChangedHandler` 收通知后异步 `tools/list` 刷新；Modern 由 SDK 在 `subscriptions/listen` 长请求上分发。刷新后经 `WithToolListChangedHandler`/`SetToolListChangedHandler` 回调，`pkg/agent/agent_mcp.go` 对 agent registry 增量注册/注销。单测：`pkg/mcp/tool_list_changed_test.go`。 |
| roots 实际值 | 2024-11-05+ | ⚠️ 能力已声明、列表为空（已知限制） | 未给 SDK client 注册 `file://` workspace root，filesystem 类 server 拿不到工作区路径（`roots/list` 返回空数组）。接线点：`connectServer` 前 `client.AddRoots(...)`。 |
| elicitation（form/url） | 2025-06-18（url 2025-11-25） | ❌ 不支持 | chess/pico 无交互 UI；不声明 capability 避免 server 等待永不返回的请求。 |
| sampling / logging | 2024-11-05+ | ❌ 不主动使用 | 不声明/不实现；2026-07-28 起协议层已弃用（SEP-2577），保留兼容窗口。 |
| resources / prompts | 2024-11-05+ | ⚠️ resources 部分支持（扩展工具）；prompts 未暴露 | resources 通过扩展工具 `pkg/tools/mcpresources` 暴露三件套：`list_mcp_resources`、`list_mcp_resource_templates`、`read_mcp_resource`（只读，大文本/二进制落 `.artifacts/mcp-resources/`，带大小/数量上限）；`resources/list_changed` 与 `resources/subscribe` 尚未处理。 |
| tasks | 2025-11-25 新增 | ❌ 不支持 | v1.9.1 SDK 仍未提供 `tasks/*` 客户端 API；后续单独评估。 |

## 5. 配置示例

仅配置 server 即自动启用 MCP（`tools.mcp.enabled` 可省略）：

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
      "skills": { "enabled": false }
    }
  }
}
```

语义：
- 省略 `enabled` + 配了 `servers` → 自动启用（servers-only）。
- **显式** `"tools.mcp.enabled": false` → 关闭 MCP（即使配了 servers；见 `MCPConfig.ExplicitDisabled`）。
- 单个 server 的 `"enabled": false` 只跳过该 server；全部 server disabled 时不连接、不报错。
- `protocol`：`auto`（缺省，Modern 优先 + 自动回退）/`modern`（仅 Modern，不回退）/`legacy`（直接 Legacy）。
  缺省值不会写回 config.json（旧版本 chagent 读取时不出现未知字段）；非法值在加载期报错。
- `skills.enabled`：MCP Skills Beta 扩展开关占位，默认 `false`，T31-032 实现；关闭时零行为变化。
- `keepalive_interval`：秒；`0`=默认 30s；负数=关闭 keepalive。**Modern 协议已移除 ping，该配置仅对 Legacy 连接生效**。
- `max_inline_text_chars`：MCP 文本内联上限（超出落 `.artifacts/mcp/`）。
- `discovery.enabled`：MCP 工具发现/隐藏（默认关闭）。

## 6. 已知限制汇总（按优先级）

1. **Modern 服务端必须开启 Stateless**：go-sdk v1.9.1 的 Streamable HTTP 只在
   `StreamableHTTPOptions.Stateless=true` 时接受 `2026-07-28` 请求；否则客户端会自动回退 Legacy
   （连接可用但不走 Modern）。Server 侧（T31-011）必须显式开启，并在验收中断言实际协商版本。
2. **roots 列表为空**：能力已声明，filesystem server 无法自动定位工作区；接线点见 §4。
3. **resources/list_changed 未处理**：`resources/list_changed` / `resources/subscribe` 未接线，
   `list_mcp_resources` 读到的是调用时快照；`tools/list_changed` 已完整支持。
4. **elicitation / sampling / prompts / tasks 不支持**：原因与后续见 §4，不假装支持。
5. **Modern 无 keepalive**：协议移除 ping，长连接失活依赖传输错误/请求超时；前端 UI 不应假设有 30s ping。
6. **SSE 只支持 Legacy**：`type=sse` 的 auto 模式固定按 `legacy` 处理（跳过 Modern 探测，避免失败探测断开旧 SSE 会话）；
   需要 Modern 必须使用 `type=http` + Stateless 服务端（或 stdio）。
7. **stdio 子进程生命周期**（已修复，保留说明）：实现曾用请求 ctx 作为 `exec.CommandContext`
   的 context，导致 `/reload` 或回合结束后 stdio MCP server 被误杀。现改为 session 绑定：
   `context.WithoutCancel` + transport.Close 显式 cancel/回收；回归测试 `pkg/mcp/stdio_lifecycle_test.go`。
8. **MCP 工具重名冲突**：不同 server/内核注册同名工具时保留既有注册并输出 WARN，后注册者
   不静默覆盖；同一 server 通过 `tools/list_changed` 更新自身工具时允许原位更新。

## 7. 测试与校验

```bash
go build ./...
go test ./pkg/mcp/... ./pkg/tools/integration/... ./pkg/config/... -count=1
go test -tags=integration ./pkg/mcp -run TestIntegration_StreamableHTTPCompatibility -count=1
```

- `pkg/mcp/protocol_version_test.go`：Dual-era 协商断言（Modern 2026-07-28、Legacy 自动回退、
  legacy 模式跳过 discover、modern 模式拒绝回退、服务端降级、未知版本拒绝）。
- `pkg/mcp/dual_era_http_test.go`：真实 Streamable HTTP 服务端矩阵（Modern Stateless 成功 /
  非 Stateless 自动回退 / 仅 Legacy 回退 / legacy 模式 / modern 模式失败）与连接事件属性。
- `pkg/mcp/manager_test.go`：连接生命周期、显式关闭、servers-only 自动启用、重连等。
- `pkg/mcp/tool_list_changed_test.go`：`tools/list_changed` → Manager 刷新 + 回调。
- `pkg/mcp/stdio_lifecycle_test.go`：stdio 子进程生命周期绑定 MCP session。
- `pkg/mcp/manager_integration_test.go`（`-tags=integration`）：Streamable HTTP 请求/响应模式与
  Authorization header 透传（当前对端为非 Stateless，自动走 Legacy 回退）。
- live E2E（真实模型，待 T31-011/T31-012 完成后复测）：`python3 scripts/agent-e2e-scenario.py --phases P0,P11`，
  验收“协商版本/工具发现/动态工具/reload”与 Server Modern 链路；旧 v1.6.1 Server 组合纳入 T31-050 兼容矩阵。
