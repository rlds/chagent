# /cron 定时任务命令（已移除）

chagent 已移除本地 cron 工具和 `/cron` 命令，`pkg/cron`、`pkg/tools/cron.go`、
`pkg/commands/cmd_cron.go` 均不再存在。

定时任务现在由 Server 的 `cron_jobs` / `cron_runs` 模块负责调度；chagent 只通过
Agent 任务执行 Server 下发的任务。不要在本仓库继续使用 `/cron` 或 `tools.cron` 配置。
