# chagent 部署与启动规则

## 禁止自行部署启动

- 禁止 Agent 自行构建、部署或启动 chagent。
- 后续任何 chagent 部署、启动、重启，必须由用户明确要求并执行；Agent 不得自行操作。

## chagent 更新后的部署顺序

任何一次 chagent 更新后部署，必须严格按以下顺序：

1. 关闭 client。
2. 确认本地所有 chagent 进程已退出：
   - 检查进程表，确认不存在 `chagent gateway` 或旧版本 chagent 进程。
   - 如未退出，先停止；不得直接覆盖正在运行的二进制。
3. 再部署新的 chagent 二进制。
   - 推荐部署到新路径，或停止全部进程后原子替换。
   - 禁止在 client/Agent 运行期间直接覆盖 `build/bin/chagent`。
4. 更新 client 配置中的 `agent_bin_path`（如使用新路径）。
5. 由用户启动 client/Agent，并确认版本与健康状态。

## 违反后果

未完成“关闭 client → 确认所有 chagent 进程退出 → 部署二进制”的顺序，不得启动或重启 chagent。该顺序用于避免运行中二进制被覆盖后产生不可中断进程、版本检查超时和 Agent 启动失败。
