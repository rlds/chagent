# 变更摘要（2026-12-10）

> 范围：工具合并/删除/新增（T-TOOL-06 + T-MERGE-06 文档/契约部分）、记忆域落地对齐（T-MEM-07）、
> 默认 prompt、旧配置键兼容、token/结果上限策略。
> 基线：`feat/integration @ 9a2e160`（工具合并 + 记忆/并发/非阻断能力已合并）
> 核对口径：**以代码为唯一权威**；本文只记录本轮文档/契约/prompt 侧变更与需要上游知晓的行为变化。

## 1. 工具集合：33 → 23（默认）

默认注册 23 个内置工具（`pkg/agent/tool_contract_test.go:TestDefaultToolContract`）：

```text
append_file edit_file exec glob goal grep interrupt_agent json_query list_agents
load_image memory_edit memory_search read_file send_file session_search
session_trace skill subagent task_get task_update wait_agent web_fetch write_file
```

- chess 投影运行期可见 **22**（默认 23 减去 `web_fetch`；`json_query`/`memory_search`/`memory_edit`
  为恒注册内核工具，三路径都注册）。
- `ask_user_question` **默认关闭、不注册**；显式 `tools.ask_user_question.enabled=true` 后才注册，
  启用后为第 24 项（chess 运行期 23）。问题/回答复用普通 assistant/user 消息，零协议改动。
- 工具定义 token 实测约 **7.24k**（23 tools；契约门禁 ≤7,250；启用 ask 约 7,706 ≤7,750）。

### 1.1 删除/合并（15 个旧工具名，不再注册）

| 旧工具 | 替代 |
|---|---|
| `spawn` | `subagent{async:true}` |
| `spawn_status` | `list_agents` / `wait_agent` |
| `delegate` | `subagent{agent_id}` |
| `job_run` / `job_list` / `job_output` / `job_kill` | `exec{action:"run",background:true}` / `list` / `read` / `kill` |
| `todo_write` | `task_update{todos:[...]}` |
| `list_dir` | `glob{path}`（目录列举模式） |
| `message` | 自动最终回复 + `send_file`（跨会话发送移除） |
| `create_goal` / `get_goal` / `update_goal` | `goal{action:"create"/"get"/"update"/"list"}` |
| `tool_search_tool_bm25` / `tool_search_tool_regex` | `tool_search{mode:"bm25"/"regex"}` |

### 1.2 新增/强化

- `goal` 三合一（durable goal，`state/goals/*.json`）。
- `subagent` 统一委派入口：`async` / `agent_id` / `timeout_seconds`。
- `exec` 吸收旧 jobs：`action=run/list/poll/read/write/kill/send-keys`，`background`/`pty`/`timeout`，
  后台完成投递一次通知（无需轮询），输出缓冲 1 MiB、会话 30 分钟清理。
- `read_file` 单实现 + `mode`（`lines`/`bytes`，`tools.read_file.mode` 决定缺省）。
- `glob` 吸收 `list_dir`（`path` 为目录且省略/`*` pattern 时列举一级条目）。
- `tool_search{mode}` 合并旧 BM25/regex 两个发现工具。

## 2. 配置兼容：旧键安全忽略 + WARN

- 旧工具配置键（`tools.spawn`、`tools.job_run`、`tools.todo_write`、`tools.message`、
  `tools.list_dir`、`tools.create_goal`、`tools.dsh.jobs`、`tools.mcp.discovery.use_bm25` 等）
  **不阻断启动**：加载时忽略并输出一次 WARN，日志给出替代写法
  （`pkg/config/deprecated_tool_keys.go`）。
- 扁平开关归一化保留：`tools.glob`/`grep`、`task_get`/`task_update`、`session_search`/`trace`、
  `list_agents`/`wait_agent`/`interrupt_agent`、MCP resources 三键、旧 goal 三键等。
- 已删除工具的旧键不再作为现行能力断言，但仍保留在工具键契约中供外部界面安全迁移
  （`cmd/gen-tools-contract` 输出 `group_keys`/`flat_keys`）。
- 新增配置项（缺省可用、不新增必填键）：`tools.result_limits.max_tokens`、
  `tools.execute_timeout_seconds`、`tools.read_file.mode`、`tools.ask_user_question.enabled`；
  记忆域新增 `memory.inject_max_tokens` 与 `memory.maintenance.*`（enabled/idle_seconds/
  job_timeout_seconds/data_threshold/capture_max_bytes/consolidate_enabled/
  consolidate_interval_minutes/consolidate_fact_threshold/consolidate_max_input_tokens/
  consolidate_llm）。数值缺省自动套用；显式负值/越界按配置校验失败（CFG-09）。

## 3. Token / 结果上限策略

- **单结果上限**：默认 ≤4000 token（`tools.result_limits.max_tokens` 可改）；超限 head+tail 截断，
  完整内容落 `<workspace>/.chagent/spill/` 并给出可回读路径。
- **首方工具字节上限**仍生效：`read_file` 64 KiB、`exec` 输出缓冲 1 MiB、MCP 内联文本 16 KiB。
- **执行超时**：工具层默认 300s（`tools.execute_timeout_seconds`，0=内核默认）；工具自身更短超时生效。
- 工具定义 token 约 7,23x（≤7,250 契约门禁；启用 ask ≈7,706 ≤7,750）；固定开销实测 11211（≤11400 门禁）。

## 3.1 多文件补丁（T-AUTO-04）

- `edit_file{mode:"patch"}`：一次调用多文件/多 hunk；格式与 DSH apply_patch 同构
  （`*** Begin Patch`/`Update File`/`Add File`/`Delete File`/`End Patch`，行首 ` `/`-`/`+`，`@@` 分隔）。
- 所有文件先在内存应用并校验，再按顺序写入；任一写入失败回滚已写文件；old 行不匹配/重复匹配、
  Add 已存在、同一文件多次操作均整份拒绝。memory 路径必须走 `memory_edit`（patch 模式拒绝）。
- 默认 `mode=replace` 行为不变；多文件场景相比多次 replace 调用 token 更省（单测对比 102 vs 118 tokens）。

## 4. 记忆域落地对齐

- 统一写入护栏 `pkg/memorywrite`：workspace 锁、原子写 + `.bak`、revision、密钥扫描、
  体积上限（`MEMORY.md` 8 KiB、事实 32 KiB、日记 64 KiB）。
- 检索为**子串 + 加权评分**（标题 +8 / 正文 +4 / 标签 +6），无 BM25/embedding/时间衰减；
  默认 5 条、最多 20 条，输出 6 KB 截断。
- 运行期维护：`memory.maintenance.enabled`（缺省 true）控制非阻断调度器；capture 为 O_APPEND/短锁
  追加当日笔记（保留最新滚动）；consolidate 默认确定性索引重建，显式 `consolidate_llm:true` 时
  每次触发至多 1 次有界 LLM（输入 token 上限、20s 超时、CAS 应用）；`enabled:false` 时不创建调度器，
  回合结束只做内存置脏 no-op。
- 索引写路径只置脏、读路径 200ms 去抖惰性重建；记忆索引 + 今日日记改为持久上下文消息
  （不再进静态 system prompt，静态前缀哈希稳定）。
- 注入预算：索引 4 KiB + 最近日记 2 KiB；token 预算 4096 或 8% 窗口（取小），10 KiB 字节硬护栏，
  超限写“已省略”提示。
- `memory_edit{action:"add_fact"}` 结构化写入事实（自动 frontmatter、topics/experiences、索引置脏）。
- 非阻断维护：hot path 只入队/置脏；capture 为 O_APPEND 无 LLM 日记快路径；
  consolidate 默认确定性重复标题合并 + 索引重建；维护单飞、有界、空闲触发、失败告警。

## 5. Prompt 与文档对齐

- `pkg/agent/prompt_policy.go`：长期记忆改用 `memory_edit{action:"add_fact"}`，明确不手工写
  `MEMORY.md`；`read_file` 说明 `mode` 分页；`exec` 说明后台会话 + 完成通知；补充
  `task_update{todos}`、`goal`、`subagent` 使用边界；`ask_user_question` 仅在显式启用（tools.ask_user_question.enabled=true）时
  引用（不硬编码）；修正 memory 维护策略为“独立维护任务执行清理”。
- 模型可见的旧工具引用清理：`pkg/agent/discovery.go`（spawn→subagent agent_id）、
  `pkg/tools/dsh/subagentctl`（list_agents 描述）、`pkg/heartbeat/service.go` 默认 HEARTBEAT 模板
  （spawn→subagent async / exec background）。
- 文档刷新：
  - `docs/reference/tools.zh.md`（重写：23 工具、参数、删除映射、配置兼容、结果/超时策略）；
  - `docs/architecture/code-map.zh.md`（目录/模块/文件、`.chagent.pid`、移除 cron/threading/manager）；
  - `docs/architecture/session-system.zh.md`（移除 `manager.go`/`loop*.go` 旧引用，JSONL 单后端 fail-fast）；
  - `docs/design/chagent-memory-management-task-book.zh.md`、`chagent-memory-prompt.zh.md`
    （目标态 vs 落地态、子串检索/20 条 6 KB/add_fact/异步索引/非阻断维护）；
  - `docs/reference/dsh-tools.zh.md`、`dsh-parity.zh.md`、`taskstate-autonomy.zh.md`、
    `guides/{configuration,chess-config,spawn-tasks}.zh.md`、`reference/model-facing-text.zh.md`。
- 契约测试 `cmd/gen-tools-contract/main_test.go`：现行键断言去除 `job_run`/`todo_write`，
  新增 `goal`（`tools.dsh.goal`）与旧键→新工具替代映射断言。

## 6. 验证

```bash
./scripts/lint-docs.sh
go test ./pkg/agent ./cmd/gen-tools-contract -count=1
```

- `pkg/agent`：PASS（含工具契约 23/22、token ≤7,250、prompt golden、预算/压缩回归）。
- `cmd/gen-tools-contract`：PASS。
- 文档引用的 `pkg/` 路径做存在性校验（见本轮提交说明）。

## 7. 已知残留（不阻塞本轮）

- `pkg/agent/loop_guard.go` 的重复工具排除名单仍含旧 `todo_write`（行为无影响，可后续清理）。
- `pkg/config` 仍保留部分旧工具字段与扁平别名（只为安全忽略 + WARN，不影响注册）。
- 子代理消息 steer（DSH `send_message`）仍为后续候选；结构化 patch 已实现 `edit_file{mode:"patch"}`。
- `memory.maintenance.*` / `memory.inject_max_tokens` 已接线（默认维护开启、注入 4096 token /
  8% 窗口；consolidate LLM 显式 `consolidate_llm:true` 才启用）。
- 后台 exec 在回合结束后才完成的写入，回合末审计无法在本次回合捕获（下一回合首次 exec 基线可覆盖；
  仍由 memorywrite 写锁/原子写与 prompt 禁令兜底）。

## 8. 回滚步骤

- **整体回滚**：`git revert <本轮提交>`（v3 上主要提交：`5757b9e` 并发、`f6cceb1` 记忆配置、
  `255303f` 工具来源、`95f375e` patch；更早的合并提交见 `git log f9ec5c1..v3`），然后
  `./scripts/build.sh && ./cp.sh`，按“先停 client → cp.sh → 启动 client”重启验证。
- **单任务回滚**：按任务提交/合并提交 revert，重跑受影响包 `go test`；若涉及 schema/工具集，
  重跑 `scripts/tool-contract.sh` 与 `cmd/gen-tools-contract` 测试。
- **配置回滚**：删除新增 `memory` 段或把 `memory.maintenance.enabled`/`consolidate_llm` 设为 false
  即恢复默认；旧工具键仍可加载（忽略 + WARN），删除即可。测试期备份 `config.json.bak.*` 用
  `scripts/config-toggle-matrix.sh restore --case all` 或手工恢复，并重启生效。
