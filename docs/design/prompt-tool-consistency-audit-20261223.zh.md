# 系统提示词与工具一致性审查（2026-12-23）

目标：Agent 能按提示词准确理解约束、选择功能并使用准确参数。审查对象为 `pkg/agent/prompt_policy.go` 全部系统功能提示词，逐条对照 chagent 内置工具 schema、Server 知识/策略 MCP 工具 schema、项目团队 MCP 工具 schema 与审批错误码。

## 一、发现与修正

> 2026-12-23 后续修订：提交知识/策略不设默认组，Agent 可用 `group` 传自定义分组名（存在则加入、不存在自动创建）。详见 `agent/docs/server/modules/config_management/`。

### 1. 严重：项目团队模式提示词从未生效

| 问题 | 真实实现 | 修正 |
|---|---|---|
| 提示词引用 `chess-team-leader / chess-team-member` 与 `team_*_info/task_list/task_get` | 绑定名为 `chess-project-leader / chess-project-member`，工具为 `project_leader_*`（11 个）/ `project_member_*`（8 个），旧 `team_*` 已删除 | 全文改为 `project_*` |
| 门控 `teamToolsAvailable` 匹配子串 `team_leader / team_member` | 真实扁平名 `mcp_chess-project-member_project_member_task_get` 不含该子串 → 提示词永不注入 | 改为匹配 `project_leader / project_member` |
| 「所有任务操作必须带 task_id」 | 入参为 `run_id` + `step_key`，claim/complete 还需 `attempt_no` | 按真实参数重写 |
| Leader 流程「创建子任务（description、write_scopes、blocked_by）→ external request decide → complete 根任务」 | Leader 无这些工具；拆解经 `project_leader_flow_plan_submit{run_id, plan|plan_patch, note?}`，节点字段 key/type/title/instruction/acceptance/assignee/depends_on | 按 Leader 真实能力重写 |
| Member 流程「update 进度/阻塞，complete(result、expected_revision)」 | `task_update` 仅 `progress(0..100)`/`message(1..512)`，无阻塞参数；`task_complete` 的 `expected_revision` 可选；验收失败 422（result_empty/result_schema_invalid/evidence_required） | 删除「阻塞」，补 attempt_no 与验收失败语义 |
| 字段 `Task.Description / Task.Result`、`judgment_prompt`、取消/根任务 | 返回体为 `instruction / acceptance / output_snapshot / task_revision`；项目 MCP 无外部请求与取消工具 | 改为真实字段；删除不可执行内容 |

### 2. 知识 / 策略（P-24 与 Server MCP 工具）

| 问题 | 修正 |
|---|---|
| `knowledge_submit` 暴露 `trigger/priority/scope`（仅策略），`strategy_submit` 暴露 `confidence/source_type`（仅知识）；两个 `*_review` 同样混装 | schema 按类别差异化 |
| `category` 描述为「分类枚举」 | 改为「可选，≤32 字符，预置或自定义」 |
| `confidence` / `priority` 未说明档位与默认 | 说明档位（0.9/0.75/0.5/0.3；20/10/5/1）与默认（0.5；5） |
| 新建实际要求 `group_id` 与 `title`、≥1 tag，但 schema 仅 `content` 必填，P-24 只说 category 与 tag | `title`/`tags`/策略 `trigger` 描述为必填并前置校验给出明确错误 |
| Agent 无途径得知可写的 `group_id`，且无默认组可用 | `*_search` 响应新增 `groups`（id/name/slug/review_mode/default_group/can_write，可写优先，≤20）；`submit` 新增 `group` 参数（自定义分组名：已存在则加入并成为 write 成员，不存在则自动创建：私有/需审核/提交者为所有者）；`group_id` 指定已有组；两者都不传或同时传返回 `INVALID_ARG`；响应附带 `data.group` |
| 追加版本丢弃 `confidence` | 追加路径透传 |
| P-24「默认待审核」 | 改为「组为需审核时 pending_review；自动生效组直接发布」 |
| P-24 未说明档位、group_id 来源、approve 可给档位 | 按新 schema 重写 |

### 3. 文件 / 记忆 / 检索 / 任务工具

| 提示词原描述 | 真实实现 | 修正 |
|---|---|---|
| `memory_edit` section 用 `upsert/append/delete_section` | 枚举为 `upsert_section/append_section/delete_section` | 写全称 |
| 「每条事实必须有 Why、How to apply、Evidence；frontmatter 写明 type、scope、source」 | `add_fact` 仅 title/content/why/evidence；frontmatter 系统生成 | 按真实参数描述 |
| 「必要时 write_file 覆盖」 | 覆盖已有文件必须 `overwrite=true` | `write_file{"overwrite":true}` |
| 「用 list/read/kill 管理」 | 是 `exec` 的 `action` 枚举值，需 `sessionId` | `exec{action:"list"|"read"|"kill", sessionId}` |
| 文件工具门控任一可用即引用全部工具名 | 与「不可用不得引用」原则矛盾 | read_file/glob/grep/write_file/edit_file 分别门控 |
| 记忆段仅按文件工具门控 | 引用 memory_search/memory_edit | 门控加入两个记忆工具 |
| `ask_user_question` 两条规则、门控不同 | 启用时同时注入 | 合并为一条 |
| `json_query` 未提 `limit` | 数组默认 50、最大 500，超限返回 `{total, returned, items}` | 补充 |
| `task_update{todos}` 缺约束 | todos 与 action 互斥；需先 `start`（仅人类/调度器）；complete 需全部待办完成且 evidence 非空 | 补充 |
| subagent 行无条件提 list_agents/wait_agent | 受 `subagent_control` 独立开关控制 | 按工具门控 |
| 「连续至少 3 轮」 | 取 `no_progress_rounds`（默认 3，1..10） | 「阻塞轮次阈值（默认 3 轮，可配置）」 |
| 完成策略「为该 task_id 写入 Task.Result」 | 经 `project_*_task_complete{result}` 写入 | 同步 |

## 二、验证

- chagent `go test ./...` 52 个包通过；系统提示定稿同步至 `agent-workspace-context-prompts.zh.md` §4.10（新增 4.10.23 P-24、4.10.24 项目团队模式）。
- 真实环境（Server + chagent 新版）MCP 验证 12 项通过：schema 差异化、`groups` 返回、不可写默认组/缺 title/策略缺 trigger 的明确错误、新建与追加版本的置信度写入。
- 自定义分组验证 9 项通过：首次用不存在的名称自动创建分组（私有、需审核、提交者 owner）；另一 Agent 同名加入同一组分（write）；不传或同时传 `group`/`group_id` 均返回 `INVALID_ARG`；`group_id` 指定已有组仍可用；知识与策略一致。
- 真实 Agent 演练：要求用自定义分组「客服话术知识」与自定义分类「客服话术」沉淀 → Agent 先检索确认无该组，只传 `group` 自动创建分组并提交 `KBlWjx`（pending_review，confidence=0.5，my_permission=owner），回复准确说明参数与状态。
- 真实 Agent 演练：要求沉淀「知识提交目标组选择方法」且不告知 group_id → Agent 先 `knowledge_search` 取得 `groups`，选择 `can_write=true` 的自动生效组，`scope=mine` 查重后 `knowledge_submit`；结果 `KBlWu2`：分类「知识沉淀」、source_type procedure、confidence 0.75（较可信档）、`published`。
