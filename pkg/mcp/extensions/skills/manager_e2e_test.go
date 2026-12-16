package skills

import (
	"context"
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/config"
	chmcp "github.com/rlds/chagent/pkg/mcp"
	localskills "github.com/rlds/chagent/pkg/skills"
)

// TestManagerEndToEndSkills 覆盖 chagent 真实链路：
// 真实 go-sdk Streamable HTTP server（stateless、Modern 2026-07-28）→
// chagent pkg/mcp.Manager 连接 → NewClients（Endpoint 惰性解析 session）→
// 挂载到真实 pkg/skills.SkillsLoader → 列表/加载/来源标注。
// 这是本地真实 SDK 端到端验证；真实 chess Server（T31-031）的 E2E 仍待联调。
func TestManagerEndToEndSkills(t *testing.T) {
	entry, files := newTestSkill(
		"manager-skill",
		"Manager E2E 技能",
		nil,
		"# Manager E2E\n\n通过真实 HTTP 链路加载。\n",
		map[string]string{"references/note.md": "# note\n"},
	)
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		ttlMs:            60000,
		declared:         true,
		declareResources: true,
	}
	httpServer := srv.startHTTP(t)

	manager := chmcp.NewManager()
	t.Cleanup(func() { _ = manager.Close() })
	mcpConfig := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"chess-team": {Enabled: true, Type: "http", URL: httpServer.URL},
		},
	}
	if err := manager.LoadFromMCPConfig(context.Background(), mcpConfig, ""); err != nil {
		t.Fatalf("Manager 连接测试服务端失败: %v", err)
	}
	conn, ok := manager.GetServer("chess-team")
	if !ok || conn == nil || conn.Session == nil {
		t.Fatal("Manager 未建立 MCP 连接")
	}
	if conn.ProtocolVersion < mcpProtocolVersion20260728 {
		t.Fatalf("期望 Modern 协议，实际 %q", conn.ProtocolVersion)
	}

	clients := NewClients(manager, config.MCPClientSkillsConfig{Enabled: true, CacheTTLSeconds: 60})
	client, ok := clients["chess-team"]
	if !ok {
		t.Fatal("NewClients 未识别声明扩展的 server")
	}

	loader := localskills.NewSkillsLoader(t.TempDir(), "", "")
	loader.SetRemoteSources([]localskills.RemoteSource{client}, true)
	names := make([]string, 0, len(loader.ListSkills()))
	for _, skill := range loader.ListSkills() {
		names = append(names, skill.Name)
	}
	if len(names) != 1 || names[0] != "chess-team:manager-skill" {
		t.Fatalf("真实链路技能列表错误: %#v", names)
	}

	body, ok := loader.LoadSkill("chess-team:manager-skill")
	if !ok {
		t.Fatal("真实链路技能加载失败")
	}
	if !strings.Contains(body, "通过真实 HTTP 链路加载") || !strings.Contains(body, "<mcp_skill_origin") {
		t.Fatalf("真实链路技能正文/来源标注错误: %s", body)
	}

	attachment, _, err := client.ReadSkillFile(
		context.Background(), "chess-team:manager-skill", "skill://manager-skill/references/note.md")
	if err != nil || !strings.Contains(string(attachment), "# note") {
		t.Fatalf("真实链路附件读取失败: %q %v", attachment, err)
	}
}

// TestManagerEndToEndSwitchOffNoRequests 验证开关关闭时零请求、零挂载。
func TestManagerEndToEndSwitchOffNoRequests(t *testing.T) {
	entry, files := newTestSkill("off-skill", "关闭", nil, "# off\n", nil)
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		declared:         true,
		declareResources: true,
	}
	httpServer := srv.startHTTP(t)

	manager := chmcp.NewManager()
	t.Cleanup(func() { _ = manager.Close() })
	mcpConfig := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"chess-team": {Enabled: true, Type: "http", URL: httpServer.URL},
		},
	}
	if err := manager.LoadFromMCPConfig(context.Background(), mcpConfig, ""); err != nil {
		t.Fatalf("Manager 连接失败: %v", err)
	}
	if clients := NewClients(manager, config.MCPClientSkillsConfig{Enabled: false}); clients != nil {
		t.Fatal("开关关闭时不应创建技能客户端")
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.listCalls != 0 || srv.getCalls != 0 || srv.readCalls != 0 {
		t.Fatalf("开关关闭时不得发起 skills 请求: list=%d get=%d read=%d",
			srv.listCalls, srv.getCalls, srv.readCalls)
	}
}

// TestManagerEndToEndExtensionNotDeclared 验证服务端未声明扩展时静默跳过。
func TestManagerEndToEndExtensionNotDeclared(t *testing.T) {
	srv := &testSkillsServer{
		declared:         false,
		declareResources: true,
	}
	httpServer := srv.startHTTP(t)

	manager := chmcp.NewManager()
	t.Cleanup(func() { _ = manager.Close() })
	mcpConfig := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"plain": {Enabled: true, Type: "http", URL: httpServer.URL},
		},
	}
	if err := manager.LoadFromMCPConfig(context.Background(), mcpConfig, ""); err != nil {
		t.Fatalf("Manager 连接失败: %v", err)
	}
	if clients := NewClients(manager, config.MCPClientSkillsConfig{Enabled: true}); len(clients) != 0 {
		t.Fatalf("未声明扩展时不应创建客户端: %#v", clients)
	}
}

// TestManagerEndToEndRequireApprovalFailsClosedWithoutEngine 验证
// require_approval=true 但 WS5 引擎未装配时失败关闭（技能正文不进入上下文）。
func TestManagerEndToEndRequireApprovalFailsClosedWithoutEngine(t *testing.T) {
	access.SetProcessEngine(nil)
	t.Cleanup(func() { access.SetProcessEngine(nil) })

	entry, files := newTestSkill("needs-approval", "需要审批", nil, "# needs-approval\n", nil)
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		declared:         true,
		declareResources: true,
	}
	httpServer := srv.startHTTP(t)

	manager := chmcp.NewManager()
	t.Cleanup(func() { _ = manager.Close() })
	mcpConfig := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"chess-team": {Enabled: true, Type: "http", URL: httpServer.URL},
		},
	}
	if err := manager.LoadFromMCPConfig(context.Background(), mcpConfig, ""); err != nil {
		t.Fatalf("Manager 连接失败: %v", err)
	}

	clients := NewClients(manager, config.MCPClientSkillsConfig{
		Enabled:         true,
		RequireApproval: true,
	})
	client, ok := clients["chess-team"]
	if !ok {
		t.Fatal("声明扩展的 server 应创建技能客户端")
	}
	loader := localskills.NewSkillsLoader(t.TempDir(), "", "")
	loader.SetRemoteSources([]localskills.RemoteSource{client}, true)
	_ = loader.ListSkills() // 列表不触发审批，不应 panic
	if _, ok := loader.LoadSkill("chess-team:needs-approval"); ok {
		t.Fatal("WS5 引擎未装配时 require_approval 必须失败关闭")
	}
}
