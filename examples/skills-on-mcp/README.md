# Skills on MCP 示例

本目录展示如何把能力以 **Skills on MCP**（MCP Skills Beta 扩展）方式提供给 Agent：
原内置 MCP（`/api/v1/mcp` 与分类端点 `/api/v2/:type/mcp`）增量支持 Skills Beta 扩展，同时保留原有 MCP 工具；chagent 通过 `tools.mcp.skills.enabled=true` 消费技能目录，并按需加载 `SKILL.md` 与附件。独立端点 `/api/v2/skills/mcp` 保留兼容。

## 1. 示例技能

- `SKILL.md`：技能定义（frontmatter + 使用说明）；
- `references/checklist.md`：附件资源。

技能标识：`skills-on-mcp-demo`，版本 `1.0.0`。

## 2. 前置配置

Server 需同时开启（修改后重启 Server）：

```text
mcp.skills.enabled=true
mcp.skills.service.enabled=true
```

接入端点为原内置 MCP：`http://<server>/api/v1/mcp`（分类端点同样支持 Skills 扩展），MCP 协议 `2026-07-28`（Modern Streamable HTTP，Stateless）。
Web 端 `/mcp` 页面保留原“MCP 服务”工具目录、调用调试与导出，并新增 **Skills on MCP（内置 MCP 扩展）** 面板：展示端点、扩展声明、技能目录、`SKILL.md` 预览与接入示例。

## 3. 发布示例技能

```bash
tar czf /tmp/skills-on-mcp-demo.tgz -C examples/skills-on-mcp SKILL.md references
curl -sS -X POST "http://127.0.0.1:8081/api/v2/wolverine/skillhub/publish" \
  -H "Authorization: Bearer $JWT" \
  -F visibility=public \
  -F user_id=$USER_ID \
  -F tarball=@/tmp/skills-on-mcp-demo.tgz
```

## 4. 手工探针

```bash
BASE=http://127.0.0.1:8081/api/v1/mcp
META='"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"curl","version":"1.0.0"},"io.modelcontextprotocol/clientCapabilities":{}'

# 1) 发现 Skills 扩展
curl -sS -X POST "$BASE" \
  -H "Authorization: Bearer $JWT" \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -H 'Mcp-Protocol-Version: 2026-07-28' -H 'Mcp-Method: server/discover' \
  -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"server/discover\",\"params\":{\"_meta\":{$META}}}"

# 2) 技能目录（分页返回 nextCursor）
curl -sS -X POST "$BASE" \
  -H "Authorization: Bearer $JWT" \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -H 'Mcp-Protocol-Version: 2026-07-28' -H 'Mcp-Method: skills/list' \
  -d "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"skills/list\",\"params\":{\"_meta\":{$META}}}"

# 3) 读取示例技能 SKILL.md
curl -sS -X POST "$BASE" \
  -H "Authorization: Bearer $JWT" \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -H 'Mcp-Protocol-Version: 2026-07-28' -H 'Mcp-Method: resources/read' \
  -H 'Mcp-Name: skill://skills-on-mcp-demo/SKILL.md' \
  -d "{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"resources/read\",\"params\":{\"_meta\":{$META},\"uri\":\"skill://skills-on-mcp-demo/SKILL.md\"}}"
```

## 5. chagent 配置示例

在 Agent 的 `config.json` 中加入 Skills MCP server，并开启 Skills 扩展：

```json
{
  "tools": {
    "mcp": {
      "enabled": true,
      "skills": { "enabled": true },
      "servers": {
        "chess-skills": {
          "type": "http",
          "url": "http://127.0.0.1:8081/api/v1/mcp",
          "headers": { "Authorization": "Bearer <用户 JWT>" }
        }
      }
    }
  }
}
```

注意：`headers.Authorization` 使用用户 JWT（不是 MCP Server 的 `access_token`）。修改配置后需重启或 `/reload` Agent；远程技能会出现在技能目录中，名称为 `chess-builtin:skills-on-mcp-demo`（MCP server 名称为 `chess-builtin`），Agent 按需用 `skill` 工具加载正文与附件。

## 6. 自动化验证

chagent 提供真实 Server 联调测试 `TestRealServerFixture`：

```bash
cd chagent
CHAGENT_SKILLS_FIXTURE_URL=http://127.0.0.1:8081/api/v1/mcp \
CHAGENT_SKILLS_FIXTURE_TOKEN="$JWT" \
CHAGENT_SKILLS_FIXTURE_SKILL=skills-on-mcp-demo \
go test ./pkg/mcp/extensions/skills -run TestRealServerFixture -v -count=1
```

验证内容：真实 MCP Manager 连接 → `server/discover` → `NewClients` 识别 Skills 扩展 → `SkillsLoader` 列出 `chess-builtin:skills-on-mcp-demo` → 加载 `SKILL.md` 正文（剥离 frontmatter、带来源标注）→ 读取 `references/checklist.md` 附件。

Web 端验证：打开 `/mcp` → 原 MCP 工具目录保持不变 → 在“Skills on MCP（内置 MCP 扩展）”面板查看内置 MCP 端点 → 搜索并查看 `skills-on-mcp-demo` 详情 → 点击“查看 SKILL.md”读取正文 → 点击“接入示例”查看配置。
