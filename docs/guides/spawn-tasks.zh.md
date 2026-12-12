# 🔄 异步任务与后台执行（Subagent / Exec）

> 返回 [README](../README.md)

Chagent 支持两类“不阻塞主回合”的异步执行：

1. `subagent{async:true}`：派生独立子 agent（独立上下文、独立工具集），立即返回 `task_id`，
   用 `list_agents`/`wait_agent`/`interrupt_agent` 跟踪与中断。
2. `exec{background:true}`：后台 shell / PTY 会话，立即返回 `sessionId`，
   用 `exec{action:"list"/"poll"/"read"/"write"/"kill"/"send-keys"}` 管理。

两者完成后都会投递一次系统通知，**无需轮询**。旧委派与后台命令工具已删除，
分别由上述两个入口吸收。

## Heartbeat（心跳）

心跳系统会定期检查工作区 `HEARTBEAT.md` 中的计划任务。**心跳默认关闭**：未显式配置
`heartbeat.enabled=true` 时不启动心跳，也不会自动创建 `HEARTBEAT.md`（缺失时仅跳过本轮）。
启用后可自定义快速任务（内联处理）和长任务（用 `subagent{async:true}` 或 `exec{background:true}` 委派）。

**`HEARTBEAT.md` 示例：**

```markdown
## Quick Tasks (respond directly)

- Report current time

## 长任务（委派，非阻塞）

- Search the web for AI news and summarize
- Check email and report important messages
```

**关键行为：**

| 特性 | 描述 |
|---|---|
| 异步执行 | `subagent{async:true}` / `exec{background:true}` 立即返回，不阻塞后续心跳任务 |
| 独立上下文 | 子 agent 拥有独立上下文，无父会话历史（`agent_id` 可指定目标 agent） |
| 完成通知 | 后台任务完成会投递一次系统通知，模型无需空转轮询 |
| 非阻塞 | 派发后心跳继续处理下一个任务 |
| 结果回传 | 子 agent 结果通过工具结果/通知回到父回合；文件用 `send_file` 发送 |

#### 子 Agent 执行原理

```text
心跳触发 (Heartbeat triggers)
    ↓
Agent 读取 HEARTBEAT.md
    ↓
对于长任务: subagent{async:true} / exec{background:true}
    ↓                           ↓
继续下一个任务               子 Agent / 后台命令独立工作
    ↓                           ↓
所有任务完成                 完成通知回到会话；文件用 send_file
    ↓                           ↓
响应 HEARTBEAT_OK            用户收到结果
```

**配置：**

```json
{
  "heartbeat": {
    "enabled": true,
    "interval": 30
  }
}
```

心跳间隔单位是分钟（默认 30，最小 5）。配置文件是唯一来源：开启用
`"heartbeat": {"enabled": true}`；不写或写 `false` 即关闭。不存在逐字段环境变量覆盖。

## Subagent 异步执行

```json
{"task": "检查服务器日志并总结异常", "async": true, "label": "log-check"}
```

- 返回 `task_id`（如 `subagent-1`）；同一次派发可带 `agent_id`（受 allowlist 限制、禁止委托自身）
  与 `timeout_seconds`。
- `list_agents`：列出本会话可见任务（可按 `status` 过滤）。
- `wait_agent`：等待结束并返回结果摘要；超时明确报错。
- `interrupt_agent`：请求中断；仅对支持取消的运行中任务生效。
- 同步模式（`async:false`，默认）直接返回结果，不登记控制面。

## Exec 后台会话

```json
{"action": "run", "command": "go test ./...", "background": true}
```

- 返回 `sessionId`；用 `list` 查看、`poll`（`wait_seconds`）等待新输出/完成、
  `read`（`tail_lines`/`max_bytes`）读取、`write`/`send-keys` 输入、`kill` 终止。
- `pty:true` 支持交互式命令。
- 输出缓冲 1 MiB；会话 30 分钟后清理；后台完成会投递一次通知。

## 选择建议

| 场景 | 入口 |
|---|---|
| 需要独立 agent 上下文/模型/工具集的复杂子任务 | `subagent{async:true}` |
| 单 agent 内部并行、需要跨回合跟踪的任务 | `subagent{async:true}` + `list_agents`/`wait_agent` |
| 长命令、构建、测试、需要 PTY 的交互 | `exec{background:true}`（交互加 `pty:true`） |
| 想同步拿结果、不值得独立上下文的短任务 | `subagent`（默认同步） |

工具清单与开关见 [工具参考](../reference/tools.zh.md)。
