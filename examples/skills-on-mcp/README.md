# Skills on MCP（内置 MCP 接口技能）示例

本示例说明：**原内置 MCP 在不改变原有工具、协议、权限的前提下，增量支持 Skills on MCP**。

- 内置 MCP 全局端点：`/api/v1/mcp`；分类端点：`/api/v2/:type/mcp`；
- 开启 `mcp.skills.enabled=true` 与 `mcp.skills.service.enabled=true` 后，内置 MCP 额外声明 `io.modelcontextprotocol/skills` 扩展并支持 `skills/list`、`skills/get`、`resources/read`；
- 内置 MCP 的技能只来自**原 Server 已支持的内置工具接口**：每个内置工具自动生成一个技能（`SKILL.md` + `references/schema.json`），不混入 SkillHub 外部技能；
- 独立端点 `/api/v2/skills/mcp` 保留，用于 SkillHub 外部技能（与内置 MCP 技能目录分离）。

## 示例：`agent_list` → 技能 `agent-list`

原内置 MCP 工具 `agent_list`（类别 `agent`）生成：

- 技能 URI：`skill://agent-list/SKILL.md`
- 附件：`skill://agent-list/references/schema.json`
- frontmatter：

```yaml
name: "agent-list"
version: "1.0.0"
description: "列出所有Agent实例。支持按客户端ID、昵称、状态等条件过滤查询。"
category: "agent"
tool: "agent_list"
tags:
  - "internal-mcp"
  - "agent"
```

生成的 `SKILL.md` 包含原工具描述、调用端点、输入参数表、调用示例与权限说明（完整 Schema 在 `references/schema.json`）。
当前内置 MCP 约 172 个工具，对应 172 个内置接口技能（分页返回）。

## 1. curl 探针（内置 `/api/v1/mcp`）

```bash
BASE=http://127.0.0.1:8081/api/v1/mcp
META='"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"curl","version":"1.0.0"},"io.modelcontextprotocol/clientCapabilities":{}'

# 1) server/discover：同时应看到原 tools 能力与 io.modelcontextprotocol/skills 扩展
curl -sS -X POST "$BASE" \
  -H "Authorization: Bearer $JWT" \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -H 'Mcp-Protocol-Version: 2026-07-28' -H 'Mcp-Method: server/discover' \
  -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"server/discover\",\"params\":{\"_meta\":{$META}}}"

# 2) tools/list：原内置工具仍正常返回（约 172 个）
curl -sS -X POST "$BASE" \
  -H "Authorization: Bearer $JWT" \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -H 'Mcp-Protocol-Version: 2026-07-28' -H 'Mcp-Method: tools/list' \
  -d "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\",\"params\":{\"_meta\":{$META}}}"

# 3) skills/list：只返回内置接口技能（agent-list、task-list 等），不含 SkillHub 外部技能
curl -sS -X POST "$BASE" \
  -H "Authorization: Bearer $JWT" \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -H 'Mcp-Protocol-Version: 2026-07-28' -H 'Mcp-Method: skills/list' \
  -d "{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"skills/list\",\"params\":{\"_meta\":{$META}}}"

# 4) 读取 agent-list 的 SKILL.md 与 schema 附件
curl -sS -X POST "$BASE" \
  -H "Authorization: Bearer $JWT" \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -H 'Mcp-Protocol-Version: 2026-07-28' -H 'Mcp-Method: resources/read' \
  -H 'Mcp-Name: skill://agent-list/SKILL.md' \
  -d "{\"jsonrpc\":\"2.0\",\"id\":4,\"method\":\"resources/read\",\"params\":{\"_meta\":{$META},\"uri\":\"skill://agent-list/SKILL.md\"}}"

curl -sS -X POST "$BASE" \
  -H "Authorization: Bearer $JWT" \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -H 'Mcp-Protocol-Version: 2026-07-28' -H 'Mcp-Method: resources/read' \
  -H 'Mcp-Name: skill://agent-list/references/schema.json' \
  -d "{\"jsonrpc\":\"2.0\",\"id\":5,\"method\":\"resources/read\",\"params\":{\"_meta\":{$META},\"uri\":\"skill://agent-list/references/schema.json\"}}"
```

## 2. chagent 配置示例

Agent 配置中加入指向**内置 MCP** 的 server，并开启 Skills 扩展：

```json
{
  "tools": {
    "mcp": {
      "enabled": true,
      "skills": { "enabled": true },
      "servers": {
        "chess-builtin": {
          "type": "http",
          "url": "http://127.0.0.1:8081/api/v1/mcp",
          "headers": { "Authorization": "Bearer <用户 JWT>" }
        }
      }
    }
  }
}
```

Agent 的技能目录会出现 `chess-builtin:agent-list`、`chess-builtin:task-list` 等内置接口技能，Agent 按需用 `skill` 工具加载 `SKILL.md` 与 `references/schema.json`；原内置 MCP 工具调用与权限不变。

## 3. 自动化验证

chagent 真实联调测试（`TestRealServerFixture`）直连内置 `/api/v1/mcp`：

```bash
cd chagent
CHAGENT_SKILLS_FIXTURE_URL=http://127.0.0.1:8081/api/v1/mcp \
CHAGENT_SKILLS_FIXTURE_TOKEN="$JWT" \
CHAGENT_SKILLS_FIXTURE_SKILL=agent-list \
CHAGENT_SKILLS_FIXTURE_ATTACHMENT=references/schema.json \
go test ./pkg/mcp/extensions/skills -run TestRealServerFixture -v -count=1
```

验证内容：真实 MCP 客户端连接内置 `/api/v1/mcp` → `server/discover` 发现 Skills 扩展 → `NewClients` 识别扩展 → `SkillsLoader` 列出 `chess-builtin:agent-list` → 加载 `SKILL.md`（frontmatter 一致、正文带来源标注）→ 读取 `references/schema.json` 附件。

## 4. Web `/mcp` 页面

原 `/mcp` 页面保持“MCP 服务”工具目录、调用调试、导出不变；新增“Skills on MCP（内置 MCP 扩展）”面板：
- 展示内置 MCP 端点、Skills 扩展声明与目录（仅内置接口技能）；
- 支持搜索、详情、读取 `SKILL.md`/附件与复制接入示例。

## 5. 私有 MCP Proxy 场景

若通过 **私有** MCP Proxy 暴露 Skills on MCP：

1. MCP Server 的 `visibility=private`，配置 `allowed_list`（允许的 `users` / `agents`）；`public` 仅校验 MCP `access_token`。
2. Agent 配置指向 `/api/v1/mcp-proxy/<name>/mcp`，`Authorization` 填 MCP Proxy 的 `access_token`；
3. Server 投影 Agent 配置时会自动为平台代理 URL 注入 `X-MCP-Agent-Assertion`（绑定 Agent 昵称与所属用户），无需手写；
4. `A-agentname` / `A-username` 自报头不参与授权；仅有 MCP token 没有可验证身份会被 403 拒绝。

真实客户端直连私有代理测试（显式传入与 Server 投影等价的断言）：

```bash
CHAGENT_SKILLS_FIXTURE_URL=http://127.0.0.1:8081/api/v1/mcp-proxy/<name>/mcp \
CHAGENT_SKILLS_FIXTURE_TOKEN="<mcp access_token>" \
CHAGENT_SKILLS_FIXTURE_AGENT_ASSERTION="<v1.Agent断言>" \
CHAGENT_SKILLS_FIXTURE_SKILL=agent-list \
CHAGENT_SKILLS_FIXTURE_ATTACHMENT=references/schema.json \
go test ./pkg/mcp/extensions/skills -run TestRealServerFixture -v -count=1
```

不带断言时同一私有代理会失败关闭（Forbidden），用于验证私有权限控制生效。
