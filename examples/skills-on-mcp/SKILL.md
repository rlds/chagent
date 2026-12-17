---
name: skills-on-mcp-demo
version: 1.0.0
description: Skills on MCP 端到端示例技能：演示技能目录发现、SKILL.md 加载、附件读取与清单校验。
category: common
tags:
  - skills
  - mcp
  - demo
---

# Skills on MCP 示例技能

本技能用于验证 **Skills on MCP**（MCP Skills Beta 扩展）的完整链路：

1. `server/discover` 声明 `io.modelcontextprotocol/skills` 扩展；
2. `skills/list` 返回技能目录与资源清单；
3. `skills/get` 与 `resources/read` 加载本文件与参考附件；
4. Agent 按需加载技能正文，不把全部技能常驻上下文。

## 使用步骤

1. 阅读 `references/checklist.md` 中的核对清单；
2. 在回复中给出本技能的名称、版本与两个资源文件；
3. 如附件校验失败，应报告具体摘要或大小不一致，不要忽略错误；
4. 不要修改本技能文件，不要在回复中泄露访问令牌。

## 示例输出

```text
skills-on-mcp-demo@1.0.0
resources: SKILL.md, references/checklist.md
checklist: 已读取
```
