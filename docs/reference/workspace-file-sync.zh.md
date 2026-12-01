# 工作区文件同步与 syncignore（chagent）

## 1. 职责边界

- 工作区文件由 Chess Client 负责与 Server 双向同步；chagent 只负责在工作区读写文件。
- chagent 写文件时必须区分：
  1. **需要同步**：源码、配置、文档、脚本、最终交付物、需要跨端保留的产物；
  2. **不需要同步**：临时文件、缓存、中间过程文件、运行日志、进程文件、一次性解包目录。

## 2. 不同步的文件加入 .syncignore

工作区根目录 `.syncignore` 使用 gitignore 语法。凡是**不需要同步**的文件/目录，应在写入前把对应规则加入 `.syncignore`，避免上传到 Server 工作区或干扰其他 Agent。

示例：

```gitignore
# 临时文件
*.tmp
*.temp
tmp/
.tmp/
.cache/

# 中间产物
build/
dist/
out/
*.log
```

规则要求：

- 追加而不是覆盖已有 `.syncignore`；不要删除其他规则；
- 路径相对工作区根目录；
- 目录规则以 `/` 结尾，例如 `tmp/`；
- 不要忽略 `config.json`、`.syncignore` 等平台保护文件；
- 不要为了省事忽略整个工作区或大范围无关目录。

## 3. 需要同步的文件不得加入 .syncignore

源码、配置、文档、脚本、最终交付物、需要保留的产物**不要**加入 `.syncignore`。判断标准：该文件是否需要在 Server 工作区、其他 Client 或后续会话中继续可见/可恢复。

## 4. 临时文件与原子写

- 原子写产生的临时文件应使用可被忽略的后缀/目录（如 `*.tmp`、`tmp/`），或显式把该名称加入 `.syncignore`；
- 写完并 rename 到最终文件后，最终文件不得被 `.syncignore` 命中；
- 不要只在代码里清理临时文件而不加 ignore：同步可能发生在删除之前，仍会把临时文件上传。

## 5. 与技能的关系

- `skills/` 属于平台托管目录，Client 侧为 **download-only**：Server→Agent 下载，本地修改不回传；
- 不要通过 .syncignore 排除需要 Agent 读取的技能文件；
- 技能安装/更新由平台工作区链路完成，chagent 本地 `install_skill` 写入的技能不会上传 Server。

## 6. 模型提示

chagent 的系统提示“路径与文件”部分已包含该规则：写工作区文件时区分需要同步与不需要同步的文件；不需要同步的文件加入 `.syncignore`，需要同步的文件不得加入。
