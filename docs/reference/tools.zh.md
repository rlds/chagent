# 工具参考（Tools）

> 适用范围：Chagent chess 基础 agent 的内置工具、启用方式、默认清单与安全边界。
> 关键代码路径：`pkg/agent/instance.go`、`pkg/agent/agent_init.go`、
> `pkg/tools/registry.go`、`pkg/tools/shell.go`、`pkg/tools/session.go`、
> `pkg/tools/fs/`、`pkg/tools/dsh/`、`pkg/tools/integration/`、`pkg/config/config.go`。
> 核对日期：2026-12-10（基线 `feat/integration` 9a2e160）。**以代码为唯一权威**。

工具是否可用由 `config.json` 的 `tools.<group>.<enabled>` 决定；**不写 tools 时使用默认值**。
编译进二进制的工具按默认/显式开关注册；MCP 工具在配置 server 后自动发现并注册。
默认配置加载 **23 个内置工具**（`ask_user_question` 默认关闭、不注册）；定时任务已迁移到
Server，chagent 不再注册本地 `cron` 工具。

## 默认启用的内置工具（23）

| 组 | 工具 | 说明 |
|---|---|---|
| 文件 | `read_file` | 单实现、单一工具：`mode=lines` 输出 `行号\|内容`（`start_line`/`max_lines` 分页）；`mode=bytes` 输出原始字节（`offset`/`length` 分页）。`mode` 省略时用配置默认值（当前 `bytes`）。单次读取上限由 `tools.read_file.max_read_file_size`（默认 64 KiB）与结果限长层共同约束。 |
| 文件 | `write_file` | 写文件；覆盖已存在文件需 `overwrite=true`。 |
| 文件 | `edit_file` | 编辑文件：`mode=replace`（默认）精确替换 `old_text`→`new_text`；`mode=patch` 用一份 `*** Begin Patch / Update File / Add File / Delete File / End Patch` 文本补丁一次修改多文件/多 hunk，路径护栏、memory 路径拒绝、写入失败整份回滚。 |
| 文件 | `append_file` | 追加内容到文件末尾。 |
| 文件搜索 | `glob` | 查找工作区文件**并吸收旧 `list_dir`**：`path` 为目录且省略/`*` pattern 时列举该目录一级条目；其他 pattern 按 glob 递归查找（`**`、`*`、`?`、`[...]`、`{a,b}`）。`max_results` 默认 100。 |
| 文件搜索 | `grep` | 按 Go 正则搜索文件内容，返回 `path:line: 文本`；支持 `ignore_case`/`fixed_strings`/`include`；最多 250 条命中，跳过 `.git`/`node_modules`/二进制/大于 1 MiB 文件。 |
| Shell | `exec` | 执行 shell **并吸收旧 `job_*` 后台命令族**：`action=run/list/poll/read/write/kill/send-keys`；`background=true` 后台运行返回 `sessionId`；`pty=true` 交互；`timeout` 秒（0=不超时，缺省用配置）；后台完成会**投递一次通知，无需轮询**。输出缓冲 1 MiB，后台会话 30 分钟后清理。 |
| 结构化查询 | `json_query` | 读取 JSON 文件并按路径查询（`a.b`、`a[0]`、`a[*].b`，可跳过前置非 JSON 文本）；数组结果默认最多 50、最大 500。恒注册。 |
| 记忆 | `memory_search` | 子串/标签/类型检索长期记忆事实（无 embedding、无 BM25）；返回标题、类型、路径、摘要；默认 5 条、最多 20 条，输出超过 6 KB 截断。恒注册。 |
| 记忆 | `memory_edit` | 编辑 `memory/` 下 Markdown：`list_sections`/`read_section`/`upsert_section`/`append_section`/`delete_section`，以及 `add_fact` 结构化写入事实（自动 frontmatter、写入 `topics/`/`experiences/`、索引只置脏异步重建）。禁止整文件覆盖，禁止用 `exec`/Python 编辑 memory。恒注册。 |
| 任务 | `task_get` | 读取当前会话任务状态：目标、阶段、轮次、待办、证据、阻塞原因。 |
| 任务 | `task_update` | 更新会话任务状态：`action=start/pause/resume/complete/block/defer`；提供 `todos` 时替换整份待办清单（**吸收旧 `todo_write`**）；`defer` 用于等待外部事件后再继续自主执行。 |
| 目标 | `goal` | 跨回合持久目标三合一（**吸收旧 `create_goal`/`get_goal`/`update_goal`**）：`action=create/get/update/list`；durable 文件存 `state/goals/*.json`；`complete`/`blocked` 需 `note` 或 `evidence`。 |
| 技能 | `skill` | 按技能名加载完整指令（渐进披露）。 |
| 会话 | `session_search` | 在 `sessions/*.jsonl` 检索关键词/正则，返回会话、回合、行号、角色、摘要片段；默认当前会话，`session="*"` 全部。 |
| 会话 | `session_trace` | 输出会话/回合时间线摘要（消息数、工具调用数、起止时间、meta 摘要、每回合行号范围与角色计数）。 |
| 子代理 | `subagent` | 委派族唯一入口：`async=false`（默认）同步执行返回结果；`async=true` 后台执行立即返回 `task_id`（**吸收旧 `spawn`**）；`agent_id` 指定目标 agent（**吸收旧 `delegate`**，受 allowlist 限制、禁止委托自身）；`timeout_seconds` 设置最长执行秒数。 |
| 子代理控制 | `list_agents` | 列出当前会话可见的 subagent 任务（id、状态、摘要、创建时间）；可按 `status` 过滤，默认 20 条、最多 50 条（**替代旧 `spawn_status`**）。 |
| 子代理控制 | `wait_agent` | 等待指定 subagent 任务结束并返回最终状态与结果摘要；超时明确报错（不谎报完成）。 |
| 子代理控制 | `interrupt_agent` | 请求中断运行中的 subagent 任务；仅对当前会话可见且支持取消的任务生效。 |
| 消息 | `send_file` | 把本地文件发送给当前聊天通道用户（**替代旧 `message` 的文件/媒体发送**）。 |
| 图片 | `load_image` | 加载本地图片或服务端直链给视觉模型；用户消息中的 `[图片N]` 已自动加载，无需重复调用。 |
| Web | `web_fetch` | 抓取外部网页并转可读文本；默认启用；`web_search` 默认不注册（需 `tools.web_search` 配置外部搜索 API）。 |

### 默认关闭/按需注册的工具

| 工具 | 注册条件 | 说明 |
|---|---|---|
| `ask_user_question` | 显式 `tools.ask_user_question.enabled=true` | 本轮新增（T-INTERACT-01）。**默认关闭：未配置或显式 false 时不注册，模型不可见、不会询问、不会阻塞**；启用后默认工具数为 24（chess 运行期 23）。问题作为普通 assistant 消息发送，用户回复作为普通用户消息返回，不新增客户端协议/UI。 |
| `reaction` | `tools.reaction.enabled=true` | 表情回应；默认关闭。 |
| `web_search` | `tools.web_search.enabled=true` 且配置 `api_base` | 通用搜索 API；默认不注册。 |
| MCP 工具 | `tools.mcp.servers` 配置后自动注册 | 工具名 `mcp_<server>_<tool>`；`deferred`/discovery 开启后隐藏，需 `tool_search` 发现。 |
| MCP resources 三件套 | MCP 连接成功且 `tools.dsh.mcp_resources` 未关闭 | `list_mcp_resources`、`list_mcp_resource_templates`、`read_mcp_resource`。 |
| `tool_search` | MCP discovery 开启 | **合并旧 `tool_search_tool_bm25`/`tool_search_tool_regex`**：`mode=bm25`（默认）或 `mode=regex`；搜索并临时解锁隐藏工具。 |

### 恒注册内核工具（三路径）

`json_query`、`memory_search`、`memory_edit` 是内核工具：**无 allowlist、有 AGENT.md allowlist、
chess 投影三条路径都恒注册**，并被子代理克隆继承。`ask_user_question` 不属于恒注册集合
（默认关闭，显式启用才注册）。

## 已删除/合并工具与替代映射（15 个旧工具名）

以下工具名不再注册，启动时工具集合中不存在；旧配置键被安全忽略并输出 WARN：

| 旧工具 | 替代 |
|---|---|
| `spawn` | `subagent{async:true}` |
| `spawn_status` | `list_agents` / `wait_agent` |
| `delegate` | `subagent{agent_id}` |
| `job_run` | `exec{action:"run",background:true}` |
| `job_list` | `exec{action:"list"}`（可带 `status`） |
| `job_output` | `exec{action:"read"}`（`tail_lines`/`max_bytes`）/ `exec{action:"poll",wait_seconds}` |
| `job_kill` | `exec{action:"kill"}` |
| `todo_write` | `task_update{todos:[...]}` |
| `list_dir` | `glob{path}`（目录列举模式） |
| `message` | 自动最终回复 + `send_file`（跨会话发送移除） |
| `create_goal` | `goal{action:"create"}` |
| `get_goal` | `goal{action:"get"}`（省略 id 返回列表） |
| `update_goal` | `goal{action:"update"}` |
| `tool_search_tool_bm25` | `tool_search{mode:"bm25"}` |
| `tool_search_tool_regex` | `tool_search{mode:"regex"}` |

## 工具关系与重叠说明

工具名全局唯一，注册表按名称去重；没有同名重复注册。以下工具存在**有意的能力重叠**，按场景选择：

| 工具组 | 重叠点 | 建议 |
|---|---|---|
| `task_update{todos}` / `goal` | 待办清单管会话内步骤，goal 是跨会话 durable 目标 | 默认长任务用 `task_update` 推进阶段与待办；需要跨会话目标时用 `goal`，不要同时维护互相矛盾的状态。 |
| `subagent` / `list_agents` / `wait_agent` | 都能观察子任务；`subagent` 负责派发，控制面负责跟踪 | 派发用 `subagent`；后台任务用 `async=true` 后以 `list_agents`/`wait_agent`/`interrupt_agent` 跟踪，完成会收到通知，不必轮询。 |
| `exec` 后台 / `read_file` | 都能读取文件内容 | 读文件优先 `read_file`/`grep`；`exec` 只执行必要命令，不要用 `awk`/`sed`/`cat` 代替读取工具。 |
| `glob` / `grep` | `glob` 找文件名，`grep` 搜内容 | 找文件用 `glob`（含目录列举），搜内容用 `grep`。 |
| `memory_search` / `read_file` | 都能读记忆内容 | 记忆检索用 `memory_search`；命中后只读取必要片段，不要用 `read_file` 全量遍历 `topics/`。 |
| `read_file` / `load_image` | 都能读取本地内容，但 `load_image` 把图片送入视觉模型 | 文本用 `read_file`；图片交给视觉模型用 `load_image`；用户消息中的 `[图片N]` 已自动进入视觉上下文。 |

## 结果体积治理与执行超时

- **单结果上限**：默认单个工具结果模型可见内容 ≤ **4000 token**，由 `tools.result_limits.max_tokens` 调整。
- 超限时保留 head+tail，并写入明确截断标记；配置了工作区时完整内容落盘到
  `<workspace>/.chagent/spill/<session>/<tool>-<hash>.txt`，标记中给出路径，可用 `read_file` 回读。
  无可用工作区时降级为 head+tail 截断（标记说明无法回读）。
- **首方工具字节上限**在调大 token 上限后仍然生效：`read_file` 单次 64 KiB、`exec` 输出缓冲 1 MiB、
  MCP 内联文本 16 KiB。
- **执行超时**：每个工具默认执行超时 **300 秒**（`tools.execute_timeout_seconds` 可改，0=使用内核默认）；
  工具自身更短的超时（如 `exec.timeout`）仍然生效。超时返回明确错误，不静默成功。
- `read_file` 分页、`exec` 的 `tail_lines`/`max_bytes`、`json_query` 的 `limit` 是主动控制结果体积的首选方式。

## 工具开关

标准形状是 `tools.<group>.<enabled>`（如 `tools.dsh.glob.enabled`），不是 `tools.enabled` 映射。
默认值已是最优，通常不需要写 `tools`。需要显式关闭可选工具时：

```json
{
  "tools": {
    "web": { "enabled": false },
    "send_file": { "enabled": false },
    "reaction": { "enabled": true },
    "ask_user_question": { "enabled": true },
    "result_limits": { "max_tokens": 4000 },
    "execute_timeout_seconds": 300,
    "read_file": { "mode": "bytes", "max_read_file_size": 65536 },
    "dsh": {
      "enabled": true,
      "glob": { "enabled": true },
      "grep": { "enabled": true },
      "goal": { "enabled": true }
    }
  }
}
```

### 扁平工具开关兼容

外部配置界面可能按工具名输出扁平开关（`tools.glob.enabled`、`tools.task_get.enabled` 等）。
加载器接受这些键并归一化到分组配置：

| 扁平开关 | 归一化目标 | 状态 |
|---|---|---|
| `tools.task_get` / `tools.task_update` | `tools.task.enabled` | 现行 |
| `tools.skill` | `tools.skill_load.enabled` | 现行 |
| `tools.glob` / `tools.grep` | `tools.dsh.glob` / `tools.dsh.grep` | 现行 |
| `tools.session_search` / `tools.session_trace` | `tools.dsh.session_query.enabled` | 现行 |
| `tools.list_agents` / `wait_agent` / `interrupt_agent` | `tools.dsh.subagent_control.enabled` | 现行 |
| `tools.list_mcp_resources` / `list_mcp_resource_templates` / `read_mcp_resource` | `tools.dsh.mcp_resources.enabled` | 现行 |
| `tools.create_goal` / `get_goal` / `update_goal` | `tools.dsh.goal.enabled` | 兼容（工具已合并为 `goal`，新配置用 `tools.dsh.goal`） |
| `tools.todo_write` / `tools.todo` | `tools.todo.enabled` | 已废弃（工具已合并为 `task_update{todos}`，键被忽略并 WARN） |
| `tools.job_run` / `job_list` / `job_output` / `job_kill` | `tools.dsh.jobs.enabled` | 已废弃（工具已合并为 `exec`，键被忽略并 WARN） |
| `tools.list_dir` | — | 已废弃（工具已合并为 `glob`，键被忽略并 WARN） |
| `tools.message` / `tools.message.media_enabled` | — | 已废弃（自动回复 + `send_file`，键被忽略并 WARN） |
| `tools.spawn` / `spawn_status` / `delegate` | — | 已废弃（委派族统一为 `subagent`，键被忽略并 WARN） |
| `tools.tool_search_tool_bm25` / `tool_search_tool_regex` | — | 已废弃（合并为 `tool_search{mode}`，键被忽略并 WARN） |
| `tools.dsh.jobs` | — | 已废弃（后台命令并入 `exec`，键被忽略并 WARN） |
| `tools.mcp.discovery.use_bm25` / `use_regex` | `tools.mcp.discovery` 内 `tool_search{mode}` | 已废弃（键被忽略并 WARN） |

规则：

- 同一分组内任一扁平开关为 `false` 时关闭该分组；显式 `true` 不覆盖嵌套配置中的显式关闭。
- 旧工具键**不阻断启动**：加载时安全忽略并输出一次 WARN，日志给出替代写法。
- 标准写法仍优先，新配置请使用分组字段。

## MCP 工具

MCP server 的地址/鉴权必须外部提供；配置后 MCP 自动启用，不需要再写 `tools.mcp.enabled=true`：

```json
{
  "tools": {
    "mcp": {
      "servers": {
        "chess": {
          "type": "http",
          "url": "https://mcp.example.invalid/mcp",
          "enabled": true,
          "headers": { "Authorization": "Bearer YOUR_MCP_TOKEN" }
        }
      }
    }
  }
}
```

MCP 工具名为 `mcp_<server>_<tool>`；连接成功后还会注册 MCP resources 三件套。
工具发现默认关闭（`tools.mcp.discovery.enabled=false`）；开启后隐藏工具可通过
`tool_search{mode:"bm25"}` / `tool_search{mode:"regex"}` 按需发现。
显式写 `"tools.mcp.enabled": false` 可关闭 MCP（即使配置了 servers）；省略则按 servers 自动启用。
协议/传输/特性支持矩阵见 [MCP 支持矩阵](mcp-support.zh.md)。

## 文件路径与权限

默认安全边界：

| 项 | 默认 | 说明 |
|---|---|---|
| `agents.defaults.restrict_to_workspace` | `true` | 文件/exec 只能访问工作区 |
| `agents.defaults.allow_read_outside_workspace` | `false` | 不允许越界读 |
| `tools.allow_read_paths` | 空 | 仅在工作区外读取时显式列出的正则路径 |
| `tools.allow_write_paths` | 空 | 仅在工作区外写入时显式列出的正则路径 |

结论：**工作区内不需要任何外部路径配置**；只有在确实需要访问工作区外文件时，
才必须显式配置 `allow_read_paths` / `allow_write_paths`（安全敏感，属于必要外部配置）。
越界访问返回 `access denied: path is outside the workspace`。

## 当前运行约束

- 唯一通道为 pico；工具没有 `allow_remote` 或 channel 开关。
- 默认内置工具清单为 **23 个**；`reaction`、`web_search`、`ask_user_question` 默认关闭。
- 15 个旧工具名已删除；旧配置键忽略并 WARN（见上表）。
- `exec` 默认启用，保留工作区路径限制、deny patterns 与可配置超时（配置缺省 60s，工具层默认执行超时 300s）。
- 工作区外的文件读取/写入必须通过 `allow_read_paths` / `allow_write_paths` 显式允许。
- 未知 `config.json` 字段会被忽略；已知字段类型错误仍会报错。
- 本地 cron 已移除；定时任务由 Server 的 `cron_jobs` / `cron_runs` 负责。
- MCP 工具仅在配置 `tools.mcp.servers` 后动态注册。

## Hook 配置

Hook 是可选能力：不配置 hooks 时无需任何外部配置，也不会挂载任何 hook。
需要扩展时再在 `config.json` 写 `hooks.builtins` / `hooks.processes`；
`hooks.defaults` 的超时时间有默认值（observer 500ms / interceptor 5000ms /
approval 60000ms）。`hooks.enabled` 默认 true，但没有定义 hook 时无副作用。

## 注册位置

- 文件/任务/技能/DSH 常驻工具（`read_file`/`write_file`/`edit_file`/`append_file`/`exec`/`json_query`/
  `glob`/`grep`/`session_*`/`goal`/`task_*`/`memory_*`/`skill`）：`pkg/agent/instance.go`；
- 共享工具（`web_fetch`/`web_search`/`reaction`/`send_file`/`load_image`/`subagent`/控制面）：
  `pkg/agent/agent_init.go`；
- `memory_search`/`memory_edit`：`pkg/agent/memory_tool.go`（注册于 `pkg/agent/instance.go`）；
- MCP 动态工具与 resources：`pkg/agent/agent_mcp.go` + `pkg/tools/integration/mcp_tool.go`；
- 工具结果限长与 spill：`pkg/tools/resultlimit.go` + `pkg/agent/spill.go`。

## 工具缺口与后续候选

当前默认清单已覆盖文件、搜索、Shell/后台任务、任务/目标、技能、会话检索、子代理及控制面、
消息、Web、MCP tools/resources；定时任务由 Server 负责，chagent 不再提供本地 cron。仍可评估的缺口：

- 子代理消息 steer（DSH `send_message`）：当前只有 list/wait/interrupt，没有向运行中子代理追加消息的能力；
- 结构化 patch 编辑器（DSH `str_replace_editor`）：已由 `edit_file{mode:"patch"}` 覆盖（多文件/多 hunk、原子回滚、token 更省）；
- 持久 PTY shell：`exec{pty:true}` + 后台会话已覆盖多数长任务场景。

上述候选需单独评估，不属于当前默认工具缺口。

## 相关文档

- [Chess 配置](../guides/chess-config.zh.md)
- [工作区上下文](../architecture/workspace-context.zh.md)
- [任务状态与自主](../architecture/taskstate-autonomy.zh.md)
- [DSH 工具组](dsh-tools.zh.md)
