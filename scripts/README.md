# 门禁脚本使用说明（scripts/README.md）

本目录下的门禁脚本对应任务书：

- **T-CONC-06**：并发 / 非阻断门禁（`-race` 分批 + 压测脚本，3 次 0 异常）；
- **T-CROSS-01**：测试矩阵与脚本（工具契约、非阻断、自主轮、ask、§11.5 配置开关矩阵）；
- **§11 测试要求**：契约 / 竞态 / token / 非阻断 / 自主 / §11.5 配置开关的证据入口；
- **§12 最终真实链路验收**的前置门禁与辅助（真实进程链路本身仍需按 §12 执行）。

脚本只做**可重复、无上游依赖**的门禁与证据收集：不启动 server/client、不依赖模型服务、
不使用任何 mock 启动开关；需要重启 client 的步骤只打印提示，不自动执行。

---

## 一、通用约定

所有脚本遵循同一套约定，便于在任意 worktree / CI 中直接运行：

1. `set -euo pipefail`，中文注释；失败时输出**失败摘要**并以非 0 退出。
2. **仓库根由脚本自身目录推导**（`$(dirname "${BASH_SOURCE[0]}")/..`），
   因此可在 `chagent` 主仓或 `.worktrees/<name>` 中直接执行，不依赖当前目录。
3. **临时目录 + 临时 HOME**：每个脚本创建 `mktemp -d` 临时目录并覆盖 `HOME` / `TMPDIR`，
   不污染用户真实的 `~/.chagent`、`~/.cache` 等路径；退出时自动清理（`GATE_KEEP_TMP=1` 可保留排查）。
4. **Go 缓存复用**：脚本在覆盖 HOME 前取回 `GOCACHE` / `GOMODCACHE` / `GOPATH` 的真实值并显式导出，
   重复执行不需要冷编译、也不会因临时 HOME 重新下载依赖（`GATE_GOCACHE` 可单独指定构建缓存）。
5. **TMPDIR 归一化**：macOS 的 `TMPDIR` 以 `/` 结尾，直接拼 `mktemp` 模板会产生 `//` 路径，
   导致个别测试（如 `TestWrite_LockTimeoutIsDiagnostic`）的路径断言假失败；脚本已去掉尾部斜杠。
6. **证据目录**：默认写入 `build/gates/<UTC>/...`（`build/` 已在 `.gitignore` 中，不提交仓库）；
   `GATE_EVIDENCE_ROOT` / `GATE_EVIDENCE_DIR` 可覆盖。每个脚本的 `summary.txt`、`env.txt`
   （git HEAD / Go 版本 / 平台 / 参数）可用于复算。
7. **动态匹配测试名**：涉及测试名单的脚本先执行 `go test <pkg> -list '^Test'` 再用 ERE 过滤，
   测试命名变化时无需改脚本主体；无匹配时输出明确的 **SKIP** 提示而不是静默通过；
   关键契约（工具契约）缺失则按 **FAIL** 处理，避免“测试被删后脚本假绿”。
8. **兼容 macOS 自带 bash 3.2**（无关联数组 / 无 `mapfile`）；CI 上可用 bash 4+ / 5+。

通用可覆盖环境变量：

| 变量 | 含义 | 默认值 |
|---|---|---|
| `GATE_EVIDENCE_ROOT` | 证据根目录 | `<repo>/build/gates` |
| `GATE_EVIDENCE_DIR` | 直接指定证据目录 | `<GATE_EVIDENCE_ROOT>/<UTC>` |
| `GATE_TEST_TIMEOUT` | `go test -timeout` | 契约/非阻断/自主/ask 600s；并发 900s |
| `GATE_KEEP_TMP=1` | 保留临时目录便于排查 | 关闭 |
| `GATE_GOCACHE` | Go 构建缓存目录 | 当前环境的 `GOCACHE` |
| `GATE_UTC_STAMP` | 自定义证据 UTC 目录名 | 当前 UTC 时间 |

---

## 二、脚本一览

| 脚本 | 对应任务 | 覆盖内容 | 证据子目录 |
|---|---|---|---|
| `tool-contract.sh` | §11.3 工具/token、§11.5 CFG-08 | 工具集合契约（默认 23 / chess 22）、工具定义 token 预算、恒注册内核工具、旧工具键 WARN | `build/gates/<UTC>/tool-contract/` |
| `nonblocking-gate.sh` | §3.6 非阻断、§11.3 | system 通知/通知队列不阻塞用户入站、维护调度非阻断、事件非阻塞发布、慢通道隔离、ask/btw 提问隔离 | `build/gates/<UTC>/nonblocking-gate/` |
| `concurrency-stress.sh` | §10 T-CONC-06、§11.1 竞态压测 | 对 agent/tools/memory/session/memorywrite/tools/fs 分批 `go test -race`，默认重复 3 次，汇总 0 race / 0 fail | `build/gates/<UTC>/` |
| `autonomy-e2e.sh` | §9 自主执行、§11.3 | 自主轮调度/停止条件、defer 与下一轮延迟、进展判定、taskstate 持久化 | `build/gates/<UTC>/autonomy-e2e/` |
| `ask-e2e.sh` | §9 交互、§11.5、§12.5 E2E-03~06 入口 | ask/Question 动态匹配；默认关闭/显式启用两态说明；默认关闭态工具契约断言 | `build/gates/<UTC>/ask-e2e/` |
| `config-toggle-matrix.sh` | §11.5 CFG-01~09、§12.5 E2E-11 | workspace `config.json` 的备份 / 按用例修改 / 重启提示 / 恢复；只做安全校验，不自动重启 | `build/gates/<UTC>/config-toggle-matrix/` |

---

## 三、各脚本用法

### 1) `tool-contract.sh` —— 工具契约 / token / 旧键

```bash
./scripts/tool-contract.sh
```

- 运行 `./pkg/agent` 的 `ToolContract|ToolDefinitionTokenBudget|KernelTools|RemovedTool` 用例；
- 运行 `./pkg/config` 的 `RemovedTool` 用例（旧键安全忽略 + WARN）；
- 契约测试匹配不到时**直接失败**（不允许静默跳过）。

### 2) `nonblocking-gate.sh` —— 主流程 / 维护非阻断

```bash
./scripts/nonblocking-gate.sh
# 追加/覆盖包列表：
GATE_NONBLOCKING_PACKAGES="./pkg/agent ./pkg/events" ./scripts/nonblocking-gate.sh
```

- 默认包与匹配 pattern：
  - `./pkg/agent`：`Notify|Notification|Maintenance|NonBlocking|Ask|Question` 等；
  - `./pkg/events`：非阻塞发布 / 背压 / Drop；
  - `./pkg/channels`：慢通道隔离（`SlowChannel|DoesNotBlock`）；
  - `./pkg/commands`：btw 提问命令（`Question|Ask`）。
- 某个包无匹配时输出 SKIP 说明（测试未合入或命名变化），不影响其他包；
- 全部包均无失败才通过，SKIP 会汇总在 `summary.txt`。

### 3) `concurrency-stress.sh` —— `-race` 并发压测

```bash
./scripts/concurrency-stress.sh                       # 默认 3 次
STRESS_RUNS=5 ./scripts/concurrency-stress.sh         # 覆盖重复次数
STRESS_PACKAGES="./pkg/memorywrite ./pkg/tools/fs" STRESS_RUNS=1 ./scripts/concurrency-stress.sh
STRESS_FAIL_FAST=1 ./scripts/concurrency-stress.sh    # 首次失败即停止后续批次
```

- 默认包：`./pkg/agent ./pkg/tools ./pkg/memory ./pkg/session ./pkg/memorywrite ./pkg/tools/fs`；
- 每个批次独立日志 `run-<n>-<pkg>.log`，`batches.txt` 记录逐批结果；
- 通过条件：**0 失败批次 + 0 `WARNING: DATA RACE`**；
- 失败时输出失败批次、`--- FAIL` 用例名与日志末尾，便于直接定位；
- 默认 3 次完整执行耗时较长（本机约 10 分钟量级），建议在最终门禁阶段**独占运行**，
  避免与其他定时任务争抢 CPU 影响时序断言。

### 4) `autonomy-e2e.sh` —— 自主轮 / defer / 进展判定

```bash
./scripts/autonomy-e2e.sh
# 追加/覆盖额外包：
AUTONOMY_PACKAGES="./pkg/taskstate ./pkg/tools/integration" ./scripts/autonomy-e2e.sh
```

- `./pkg/agent` 动态匹配 `Autonomy|Defer|Progress|TaskState`；
- 额外动态匹配 `./pkg/taskstate`、`./pkg/tools/integration`、`./pkg/session`、`./pkg/memory`；
- 若 `./pkg/agent` 无匹配，回退执行整个 `./pkg/agent` 测试包（任务书允许的“必要时”），
  并在 summary 记录 `FALLBACK`；长期回退说明测试命名需要更新。
- 说明：本脚本是**包级 E2E 入口**（进程内 agent loop）；真实进程 + 真实模型的自主轮
  验收属于任务书 §12，需要本地 server/client 运行环境，不在本脚本内启动上游服务；
  真实链路辅助入口见 `scripts/agent-e2e-scenario.py`。

### 5) `ask-e2e.sh` —— ask_user_question 测试入口

```bash
./scripts/ask-e2e.sh                      # 默认关闭态
ASK_MODE=enabled ./scripts/ask-e2e.sh     # 启用态（真实链路仍需按 §12.2.1 操作）
ASK_STRICT=1 ./scripts/ask-e2e.sh         # 最终集成门禁：无实现/无用例即失败
```

- **两态说明**：
  - 默认关闭（`tools.ask_user_question.enabled` 缺省 / false）：ask 不注册，
    默认 23 工具（chess 运行期 22），模型不询问、不阻塞；脚本会运行默认关闭态工具契约断言
    （`TestDefaultToolContract`）。
  - 显式启用（`tools.ask_user_question.enabled=true` + 重启 client/agent）：
    ask 注册，24 工具（chess 23）；工具结果为 `answered/timeout/canceled/error` 四态；
    真实问答闭环见任务书 §12.5 E2E-03~06。
- 动态匹配 `Ask|Question|ask_user_question|AskUserQuestion`（`./pkg/agent ./pkg/tools ./pkg/config`）；
- 当前 `feat/integration` 基线可能尚未合入 `ask_user_question` 实现/主体用例（INTERACT-01）：
  脚本会打印提示并明确 SKIP；合入后无需修改脚本即可自动纳入。
- 本脚本**不修改 config、不重启 client、不依赖上游服务**；开关操作请用 `config-toggle-matrix.sh`。

### 6) `config-toggle-matrix.sh` —— CFG-01~09 配置开关矩阵辅助

> 只允许对**测试 agent 的** `workspace/config.json` 操作；禁止修改配置格式、禁止提交测试配置；
> 配置默认 `gateway.hot_reload=false`，改完必须**重启 client/agent** 才生效。

```bash
# 查看矩阵说明
./scripts/config-toggle-matrix.sh list

# 只读查看相关配置项现值与未恢复备份
./scripts/config-toggle-matrix.sh show --config <WS>/config.json

# 备份 + 按用例修改（不自动重启）：先确认，再按提示重启生效
./scripts/config-toggle-matrix.sh apply --config <WS>/config.json --case CFG-02
./scripts/config-toggle-matrix.sh apply --config <WS>/config.json --case CFG-05 --value 200
./scripts/config-toggle-matrix.sh apply --config <WS>/config.json --case CFG-09 --value type --dry-run

# 恢复（单用例 / 恢复到测试前最早基线）
./scripts/config-toggle-matrix.sh restore --config <WS>/config.json --case CFG-02
./scripts/config-toggle-matrix.sh restore --config <WS>/config.json --case all
```

安全设计：

- 只允许白名单内的配置项（`version` 永不被修改）；
- 修改前强制 `cp -p` 备份为 `<config>.bak.<case-id>` 并 `cmp` 校验；已存在未恢复备份时拒绝再次 apply；
- 使用“临时文件 + 同目录原子 rename”写入；修改后校验仍是合法 JSON，失败则自动从备份恢复；
- 恢复前校验备份是合法 JSON，恢复后 `cmp` 校验，再删除该备份；
- 拒绝修改 **git 跟踪**的配置文件（防止测试配置提交仓库）；
- 证据只记录目标配置项片段（不含 `api_key` 等敏感信息）；
- **不自动重启 client**：apply 后打印任务书 §12.3 的重启要点与 restore 命令；
- `restore --case all` 取**最早**的备份作为测试前基线恢复（中间态备份保留并列出，可手动删除）。

最小 CFG 矩阵（详细期望见 `list` 输出或任务书 §11.5）：

| 编号 | 配置项 | 取值 | 期望 |
|---|---|---|---|
| CFG-01 | `tools.ask_user_question.enabled` | 缺省/false | ask 不注册、不阻塞 |
| CFG-02 | 同上 | true | ask 注册，有效 session 可提问/回答 |
| CFG-03 | 同上 | true→false + 重启 | ask 消失，pending 清理 |
| CFG-04 | `memory.maintenance.enabled` | false/true | 维护开关行为正确、不阻塞回合 |
| CFG-05 | `tools.result_limits.max_tokens` | 小值如 200 | 结果截断 + spill 定位符 |
| CFG-06 | `tools.read_file.mode` | lines/bytes | 输出形状与配置一致 |
| CFG-07 | `memory.inject_max_tokens` | 小值 | 注入受预算限制并出现“已省略” |
| CFG-08 | 旧工具键（`tools.spawn` 等） | 写入旧键 | 启动成功 + 旧键 WARN |
| CFG-09 | 未知字段 / 错误类型 | 探针 | 未知键忽略；类型错误按配置校验失败（需立即恢复） |

---

## 四、证据目录

```text
build/gates/<UTC>/
├── tool-contract/
│   ├── env.txt
│   ├── summary.txt
│   ├── agent-tool-contract.log
│   └── config-removed-tool-keys.log
├── nonblocking-gate/
│   ├── env.txt / summary.txt
│   └── <pkg 标签>.log
├── autonomy-e2e/
│   ├── env.txt / summary.txt
│   └── <包标签>.log
├── ask-e2e/
│   ├── env.txt / summary.txt
│   └── <包标签>.log
├── config-toggle-matrix/
│   ├── CFG-02/{meta-before.txt, value-before.txt, value-after.txt, meta-after.txt, apply-output.txt}
│   └── restore-CFG-02/meta.txt
├── env.txt                # 并发压测
├── batches.txt            # 并发压测逐批结果
├── summary.txt            # 并发压测汇总（总批次/失败/race）
└── run-<n>-<pkg>.log      # 并发压测逐批日志
```

`build/` 已在 `.gitignore` 中，证据不进入仓库；需要归档时把 `<UTC>` 目录整体拷贝到
`build/e2e-evidence-<date>/`（任务书 §12.7）即可。

---

## 五、已知限制

1. **ask_user_question 主体尚未合入时**：`ask-e2e.sh` 默认对主体用例 SKIP（当前基线只匹配到
   btw side-question 相关用例），如需在最终集成门禁强制要求 ask 已合入，请加 `ASK_STRICT=1`。
2. **并发压测耗时**：默认 6 包 × 3 次 `-race`，本机约 10 分钟量级；CI 可按需用
   `STRESS_RUNS` / `STRESS_PACKAGES` 缩小，但最终门禁应保留默认 3 次。
3. **真实进程链路不在本目录脚本内**：§12 需要重启 client 与真实模型/上游环境，本目录脚本
   只提供包级/契约级门禁与配置开关辅助；真实链路仍按 §12.2~§12.7 执行。
4. **config-toggle-matrix.sh 不自动重启**：apply/restore 只改文件并提示；必须人工按 §12.3 重启后
   才能下结论（配置 `hot_reload=false` 时文件变更不自动生效）。
5. **动态匹配依赖测试命名**：若测试被重命名且不含约定关键字，脚本会显式 SKIP（或契约缺失时 FAIL）；
   合入新测试后建议检查 `summary.txt`，必要时更新脚本内的 pattern。
6. **仅 macOS bash 3.2 兼容实现**：脚本未使用关联数组等新特性；在 Linux CI（bash 4+/5+）同样可用。

---

## 六、自测记录（2026-12-10，基于 `feat/qa` @ `9a2e160`）

| 脚本 | 命令 | 结果 | 证据目录（`build/gates/` 下） |
|---|---|---|---|
| tool-contract.sh | `./scripts/tool-contract.sh` | PASS（2/2 步） | `20261210T062016Z/tool-contract/` |
| nonblocking-gate.sh | `./scripts/nonblocking-gate.sh` | PASS（4/4 项，22+4+1+3 个测试） | `20261210T062017Z/nonblocking-gate/` |
| autonomy-e2e.sh | `./scripts/autonomy-e2e.sh` | PASS（5/5 项，37+10+4+4+4 个测试） | `20261210T061957Z/autonomy-e2e/` |
| ask-e2e.sh | `./scripts/ask-e2e.sh` | PASS（默认关闭态；主体用例按当前基线 SKIP） | `20261210T061810Z/ask-e2e/` |
| ask-e2e.sh | `ASK_MODE=enabled ASK_STRICT=1 ./scripts/ask-e2e.sh` | 预期 FAIL（当前基线无 ask 实现，严格模式生效） | `20261210T062007Z/ask-e2e/` |
| concurrency-stress.sh | `./scripts/concurrency-stress.sh`（默认 6 包 × 3 次） | **PASS（18 批次，0 race / 0 fail）** | `20261210T062023Z/` |
| concurrency-stress.sh | `STRESS_RUNS=1 STRESS_PACKAGES="./pkg/memorywrite ./pkg/session ./pkg/tools/fs" ./scripts/concurrency-stress.sh` | PASS（3 批次，0 race/0 fail 冒烟） | `20261210T061729Z/` |
| config-toggle-matrix.sh | 临时 workspace 冒烟：CFG-02/CFG-08/CFG-09 apply→restore、非法 JSON/tracked 文件拒绝 | PASS（不改真实 workspace） | `20261210T061929Z/config-toggle-matrix/` |

> 完整默认 3 次并发压测（6 包 × 3 次）已通过：`build/gates/20261210T062023Z/summary.txt`
> 记录 `总批次数: 18 / 失败批次: 0 / 数据竞争: 0`。最终全局门禁阶段建议独占重跑一次，
> 结果看 `build/gates/<UTC>/summary.txt` 的 `总批次数/失败批次/数据竞争` 三行。

---

## 七、维护提示

- 新增/重命名测试时，尽量让名称包含脚本 pattern 中的关键字（如 `Notify`、`Maintenance`、
  `Autonomy`、`Defer`、`Progress`、`Ask`、`Question`），即可被自动纳入；
- 工具契约测试（`tool_contract_test.go`）是强门禁，改名后需同步更新 `tool-contract.sh` 的 pattern；
- 证据目录与临时目录不要提交；`config-toggle-matrix.sh` 的备份文件位于 workspace 内，
  测试结束务必 `restore --case all` 并按 §12.3 重启复验默认行为。