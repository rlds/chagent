package skills

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/config"
	chmcp "github.com/rlds/chagent/pkg/mcp"
	localskills "github.com/rlds/chagent/pkg/skills"
)

// TestRealServerFixture 用真实 chess Server（T31-031 夹具，真实 SetupRouter +
// SQLite + JWT + skillhub 数据）跑 chagent 真实链路：
// 真实 MCP Streamable HTTP 端点 → pkg/mcp.Manager（带 Authorization 头）→
// NewClients → SkillsLoader 列表/加载/附件。
//
// 夹具启动方式（server 仓库，非 mock）：
//
//	SKILLS_MCP_FIXTURE=1 SKILLS_MCP_FIXTURE_TIMEOUT=180 \
//	  go test ./internal/api/router/ -run TestSkillsMCP_ServerFixture -v
//
// 就绪后把打印出的 URL/TOKEN 通过环境变量传入本测试：
//
//	CHAGENT_SKILLS_FIXTURE_URL=... CHAGENT_SKILLS_FIXTURE_TOKEN=... \
//	  CHAGENT_SKILLS_FIXTURE_SKILL=agent-list \
//	  CHAGENT_SKILLS_FIXTURE_ATTACHMENT=references/schema.json \
//	  go test -run TestRealServerFixture -v ./pkg/mcp/extensions/skills
//
// 私有 MCP Proxy 需再传 CHAGENT_SKILLS_FIXTURE_AGENT_ASSERTION（真实 Agent 配置
// 由 Server 自动注入 X-MCP-Agent-Assertion；这里用于测试直连私有代理）。
//
// 未设置环境变量时自动 SKIP，不影响常规测试。
func TestRealServerFixture(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("CHAGENT_SKILLS_FIXTURE_URL"))
	token := strings.TrimSpace(os.Getenv("CHAGENT_SKILLS_FIXTURE_TOKEN"))
	if url == "" || token == "" {
		t.Skip("未设置 CHAGENT_SKILLS_FIXTURE_URL/CHAGENT_SKILLS_FIXTURE_TOKEN，跳过真实 Server 夹具 E2E")
	}
	skillName := strings.TrimSpace(os.Getenv("CHAGENT_SKILLS_FIXTURE_SKILL"))
	if skillName == "" {
		skillName = "fixture-skill"
	}

	manager := chmcp.NewManager()
	t.Cleanup(func() { _ = manager.Close() })
	headers := map[string]string{"Authorization": "Bearer " + token}
	// 私有 MCP Proxy 需要服务端可验证的 Agent 断言；真实 Agent 配置由 Server
	// InjectMCPAgentAssertions 自动注入，测试可用该环境变量显式传入同一断言。
	if assertion := strings.TrimSpace(os.Getenv("CHAGENT_SKILLS_FIXTURE_AGENT_ASSERTION")); assertion != "" {
		headers["X-MCP-Agent-Assertion"] = assertion
	}
	mcpConfig := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"chess-skills": {
				Enabled: true,
				Type:    "http",
				URL:     url,
				Headers: headers,
			},
		},
	}
	if err := manager.LoadFromMCPConfig(context.Background(), mcpConfig, ""); err != nil {
		t.Fatalf("连接真实 Server Skills 端点失败: %v", err)
	}
	conn, ok := manager.GetServer("chess-skills")
	if !ok || conn == nil || conn.Session == nil {
		t.Fatal("真实 Server 未建立 MCP 连接")
	}
	initResult := conn.Session.InitializeResult()
	if !Declared(initResult) {
		t.Fatal("真实 Server 的 server/discover 未声明 io.modelcontextprotocol/skills")
	}
	if !ResourcesCapabilityDeclared(initResult) {
		t.Fatal("真实 Server 未声明 resources 能力")
	}
	if conn.ProtocolVersion < mcpProtocolVersion20260728 {
		t.Fatalf("期望 Modern 协议（2026-07-28+），实际 %q", conn.ProtocolVersion)
	}
	t.Logf("真实 Server discover: protocol=%s era=%s sessionless=%v directoryRead=%v",
		conn.ProtocolVersion, conn.Era, conn.Era == chmcp.MCPEraModern, DirectoryReadDeclared(initResult))

	clients := NewClients(manager, config.MCPClientSkillsConfig{Enabled: true})
	client, ok := clients["chess-skills"]
	if !ok {
		t.Fatal("NewClients 未识别真实 Server 声明的 Skills 扩展")
	}

	loader := localskills.NewSkillsLoader(t.TempDir(), "", "")
	loader.SetRemoteSources([]localskills.RemoteSource{client}, true)

	names := make([]string, 0)
	for _, skill := range loader.ListSkills() {
		names = append(names, skill.Name)
	}
	displayName := "chess-skills:" + skillName
	found := false
	for _, name := range names {
		if name == displayName {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("真实 Server 技能列表中缺少 %q：%#v", displayName, names)
	}
	t.Logf("真实 Server skills/list 通过：%#v", names)

	body, ok := loader.LoadSkill(displayName)
	if !ok {
		diagnoseFrontmatterMismatch(t, client, skillName)
		t.Fatalf("从真实 Server 加载技能 %q 失败", displayName)
	}
	if strings.TrimSpace(body) == "" || !strings.Contains(body, "<mcp_skill_origin") {
		t.Fatalf("真实 Server 技能正文/来源标注异常: %q", body)
	}
	const originEnd = "</mcp_skill_origin>"
	end := strings.Index(body, originEnd)
	if end < 0 {
		t.Fatalf("来源标注未闭合: %q", body)
	}
	if rest := strings.TrimSpace(body[end+len(originEnd):]); strings.HasPrefix(rest, "---") {
		t.Fatal("加载正文应已剥离 YAML frontmatter")
	}
	t.Logf("真实 Server skills/get+resources/read 加载通过：正文 %d 字节", len(body))

	attachmentPath := strings.TrimPrefix(strings.TrimSpace(os.Getenv("CHAGENT_SKILLS_FIXTURE_ATTACHMENT")), "/")
	if attachmentPath == "" {
		attachmentPath = "references/checklist.md"
	}
	attachmentURI := "skill://" + skillName + "/" + attachmentPath
	attachment, _, err := client.ReadSkillFile(context.Background(), displayName, attachmentURI)
	if err != nil {
		t.Fatalf("从真实 Server 读取附件失败: %v", err)
	}
	if len(attachment) == 0 {
		t.Fatal("真实 Server 附件内容为空")
	}
	t.Logf("真实 Server 附件读取通过：%s %d 字节", attachmentURI, len(attachment))
}

// diagnoseFrontmatterMismatch 在加载失败时打印真实 Server frontmatter 与
// SKILL.md 解析结果的差异，便于联调定位（正常路径不产生额外请求）。
func diagnoseFrontmatterMismatch(t *testing.T, client *Client, skillName string) {
	t.Helper()
	ctx := context.Background()
	entry, err := client.Get(ctx, "skill://"+skillName+"/SKILL.md")
	if err != nil || entry == nil {
		t.Logf("frontmatter 诊断不可用：skills/get 失败: %v", err)
		return
	}
	declaredJSON, _ := canonicalJSON(entry.Frontmatter.Fields)
	data, _, readErr := client.ReadResource(ctx, entry.URI)
	if readErr != nil {
		t.Logf("frontmatter 诊断不可用：resources/read 失败: %v", readErr)
		return
	}
	parsed, _, parseErr := splitFrontmatterYAML(data)
	parsedJSON, _ := canonicalJSON(parsed)
	matched, reason := frontmatterMatch(parsed, entry.Frontmatter.Fields)
	t.Logf("frontmatter 诊断: matched=%v reason=%s parseErr=%v\n  declared=%s\n  parsed=%s",
		matched, reason, parseErr, declaredJSON, parsedJSON)
}
