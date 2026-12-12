# 扩展工具（按功能类别）

> 日期：2026-12-10。实现：`pkg/tools/{fssearch,goal,mcpresources,sessionquery,subagentctl}`；
> 注册：`pkg/agent/instance.go`（文件/会话/目标）、`pkg/agent/agent_mcp.go`（MCP 资源）、
> `pkg/agent/agent_init.go`（子代理控制与 `subagent`）；配置：`pkg/config/config.go`。
> 扩展工具按功能类别注册（文件搜索、会话查询、子代理控制、MCP 资源、持久化目标），
> 默认启用，可整组或按类别开关；不体现任何工具来源。

## 1. 配置

```json
{
  "tools": {
    "glob": { "enabled": true },
    "grep": { "enabled": true },
    "session_query": { "enabled": true },
    "subagent_control": { "enabled": true },
    "mcp_resources": { "enabled": true },
    "goal": { "enabled": true }
  }
}
```

- 省略 `enabled` = 启用；显式 `false` 关闭该组/子组。
- 组工具遵守 agent 的 `tools` allowlist（与原有工具一致）。
- `glob`/`grep` 独立键优先，`fs_search` 是两者共享的 legacy 回退键。
- `jobs` 子组已随 T-MERGE-02 废弃（后台命令并入 `exec`）；旧键 `tools.jobs` 被忽略并 WARN。
- 关闭 MCP 或未配置 server 时，`mcp_resources` 子组不会注册工具；关闭 subagent 时
  `subagent_control` 不注册。
- 兼容外部界面的扁平开关：`tools.glob`/`tools.grep`、`tools.session_search`/`session_trace`、
  `tools.list_agents`/`wait_agent`/`interrupt_agent`、
  `tools.list_mcp_resources`/`list_mcp_resource_templates`/`read_mcp_resource`、
  `tools.goal` 控制目标工具的注册（`goal` 单工具）。
  加载时归一化到上表分组；同一分组任一扁平开关为 `false` 即关闭该分组，标准分组写法仍优先。

## 2. 扩展工具清单（默认 8 个 + 按需 MCP resources）

| 子组 | 工具 | 行为/上限 | 安全边界 |
|---|---|---|---|
| 文件搜索 | `glob`、`grep` | `glob` 支持 `**` 等通配，返回 workspace 相对路径；**`path` 为目录且省略/`*` pattern 时列举一级条目**；`max_results` 默认 100。`grep` 支持 Go 正则、大小写/文件过滤，返回 `path:line: text`，最多 250 条命中 | 仅 workspace（沿用 `restrict_to_workspace`/`allow_read_paths`）；不跟随符号链接；只读、无 shell |
| 会话检索 | `session_search`、`session_trace` | `search` 字面/正则检索 `sessions/*.jsonl`，返回 session/turn/`path:line`/role/snippet；`trace` 输出会话与回合时间线摘要 | 仅 `<workspace>/sessions` 只读；Lstat 拒绝符号链接；路径穿越防护；文件/字节/超时上限；片段密钥遮罩 |
| 子代理控制 | `list_agents`、`wait_agent`、`interrupt_agent` | 列举/等待/取消 `subagent{async:true}` 产生的后台任务；真实取消才报“已中断”，不可中断明确报错 | 按 channel/chat 可见性过滤；结果截断；超时 |
| 目标 | `goal` | durable goal 存 `<ws>/state/goals/<id>.json`（0700/0600 原子写）；`action=create/get/update/list`；状态 active/complete/blocked；complete/blocked 需 note/evidence | 仅 workspace；损坏文件跳过并诊断；并发安全 |
| MCP 资源（按需） | `list_mcp_resources`、`list_mcp_resource_templates`、`read_mcp_resource` | 读取已连接 MCP server 的 resources；分页；大文本/二进制落 `<ws>/.artifacts/mcp-resources/`，二进制不进上下文 | 只读；server 未连接/歧义/超限可诊断；URI/大小上限 |

## 3. 生命周期与清理

- 后台 shell/PTY 会话由 `pkg/tools/session.go` 的 `SessionManager` 管理：完成/超时/进程退出
  即回收，30 分钟后清理；父进程死亡由孤儿看护管道处理。旧的后台任务管理器已删除，没有独立 jobs manager。
- goal 使用原子文件写；session/glob/grep 只读；MCP resources 使用已连接 session；
  subagent control 复用 `SubagentManager` 生命周期（`async=true` 任务注册后可见）。
- 关闭 gateway/reload 时，`AgentInstance.Close()` 关闭会话存储；后台 exec 会话按上述策略回收。

## 4. 测试与证据

```bash
go test ./pkg/tools/... -count=1
go test -race ./pkg/tools/sessionquery/... -count=1
go test ./pkg/agent -run TestExtendedTools -count=1
go test ./pkg/tools -run 'TestExec|TestBackground' -count=1
```

- 各子包单测：fssearch（通配/忽略/越界/符号链接/目录列举）、mcpresources（fake manager + SDK
  in-memory session）、sessionquery（损坏行/遮罩/超时）、subagentctl（可中断/不可中断语义）、
  goal（create/get/update/list/持久化/并发/损坏）。
- Agent 集成测试 `pkg/agent/extended_tools_test.go` 锁定组开关行为；工具契约见
  `pkg/agent/tool_contract_test.go`。

## 5. 已知限制 / 后续

1. `exec` 后台会话支持 list/poll/read/write/kill/send-keys 与一次完成通知；模型仍可显式
   `poll`/`read` 读取，但没有跨进程的持久任务队列。
2. `session_search/trace` 仅覆盖已持久化 JSONL，不支持 event surface/lineage/cursor 分页。
3. `subagent{async:true}` 任务登记到控制面；同步（`async=false`）任务不登记，执行期间不可 list/wait。
4. MCP resources 仅暴露为工具，未接入 MCP `notifications/resources/list_changed` 自动刷新；
   MCP 工具侧 `tools/list_changed` 目前为 Manager 层刷新+回调。
5. Windows 上后台进程树终止不可完全可移植（仅直接子进程），Linux/macOS 已用进程组验证。