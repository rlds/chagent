package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rlds/chagent/pkg/config"
	agenttools "github.com/rlds/chagent/pkg/tools"
)

const testMCPServerName = "decidesretriage"

var queryAppColocationTool = sdkmcp.Tool{
	Name:        "query_app_colocation",
	Description: "查询一个或多个应用的混部情况（回归用）",
}

// addNoopTool 注册一个只读 MCP 工具，便于断言工具是否被 chagent 注册。
func addNoopTool(server *sdkmcp.Server, tool sdkmcp.Tool) {
	sdkmcp.AddTool(server, &tool, func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "ok"}}}, nil, nil
	})
}

func newTestMCPServer(names ...string) *sdkmcp.Server {
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "sre-mcp-tools-test", Version: "0.0.1"}, nil)
	for _, name := range names {
		addNoopTool(server, sdkmcp.Tool{Name: name, Description: "测试工具 " + name})
	}
	return server
}

func newTestAgentWithSSEMCP(t *testing.T, server *sdkmcp.Server) (*AgentLoop, func()) {
	t.Helper()
	httpServer := httptest.NewServer(sdkmcp.NewSSEHandler(func(*http.Request) *sdkmcp.Server { return server }, nil))
	al, cfg, _, _, cleanup := newTestAgentLoop(t)
	cfg.Tools = config.ToolsConfig{
		MCP: config.MCPConfig{
			ToolConfig: config.ToolConfig{Enabled: true},
			Servers: map[string]config.MCPServerConfig{
				testMCPServerName: {Enabled: true, Type: "sse", URL: httpServer.URL},
			},
		},
	}
	cleanupAll := func() {
		httpServer.Close()
		cleanup()
	}
	return al, cleanupAll
}

func registeredMCPToolName(serverName, toolName string) string {
	return "mcp_" + serverName + "_" + toolName
}

// TestEnsureMCPInitialized_RegistersAllExposedTools 验证：MCP server 首次
// tools/list 暴露的 8 个工具（含 query_app_colocation）全部注册进 agent，
// 不应出现“server 有 8 个、agent 只有 7 个”的静默丢失。
func TestEnsureMCPInitialized_RegistersAllExposedTools(t *testing.T) {
	ctx := context.Background()
	names := []string{
		"query_app_capacity",
		"query_app_colocation",
		"query_cidr_overview",
		"query_cluster_capacity",
		"query_ip_entities",
		"query_ip_info",
		"query_ip_occupancy",
		"query_optimization_inspection",
	}
	server := newTestMCPServer(names...)
	al, cleanup := newTestAgentWithSSEMCP(t, server)
	defer cleanup()
	defer al.Close()

	if err := al.ensureMCPInitialized(ctx); err != nil {
		t.Fatalf("ensureMCPInitialized() error = %v", err)
	}
	manager := al.mcp.getManager()
	if manager == nil {
		t.Fatal("MCP manager is nil after initialization")
	}
	conn, ok := manager.GetServer(testMCPServerName)
	if !ok || conn == nil {
		t.Fatalf("MCP server %q not discovered", testMCPServerName)
	}
	if got := len(conn.Tools); got != len(names) {
		t.Fatalf("MCP server tools = %d, want %d", got, len(names))
	}
	agent := al.registry.GetDefaultAgent()
	if agent == nil {
		t.Fatal("default agent is nil")
	}
	for _, name := range names {
		registered := registeredMCPToolName(testMCPServerName, name)
		if _, ok := agent.Tools.Get(registered); !ok {
			t.Errorf("MCP tool %q (server tool %q) was not registered", registered, name)
		}
	}
}

// TestEnsureMCPInitialized_RegistersToolAddedAfterStartup 验证：agent 初始化
// 之后 MCP server 新增工具并发送 tools/list_changed，chagent 应把新工具注册
// 进 agent；这是生产上 query_app_colocation 后加入 server 时的关键路径。
func TestEnsureMCPInitialized_RegistersToolAddedAfterStartup(t *testing.T) {
	ctx := context.Background()
	initial := []string{
		"query_app_capacity",
		"query_cidr_overview",
		"query_cluster_capacity",
		"query_ip_entities",
		"query_ip_info",
		"query_ip_occupancy",
		"query_optimization_inspection",
	}
	server := newTestMCPServer(initial...)
	al, cleanup := newTestAgentWithSSEMCP(t, server)
	defer cleanup()
	defer al.Close()

	if err := al.ensureMCPInitialized(ctx); err != nil {
		t.Fatalf("ensureMCPInitialized() error = %v", err)
	}
	agent := al.registry.GetDefaultAgent()
	if agent == nil {
		t.Fatal("default agent is nil")
	}
	registered := registeredMCPToolName(testMCPServerName, queryAppColocationTool.Name)
	if _, ok := agent.Tools.Get(registered); ok {
		t.Fatalf("tool %q unexpectedly registered before server exposed it", registered)
	}

	// server 新增工具：SDK 会向已连接 client 发送 notifications/tools/list_changed。
	addNoopTool(server, queryAppColocationTool)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := agent.Tools.Get(registered); ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("tool %q added after startup was not registered via tools/list_changed", registered)
}

// newTestAgentWithMCPServerConfig 使用给定的 MCP 配置（discovery/deferred 开关）
// 启动一个真实 SSE MCP server 的 agent loop，用于断言发现工具的注册行为。
func newTestAgentWithMCPServerConfig(
	t *testing.T,
	server *sdkmcp.Server,
	mcpCfg config.MCPConfig,
) (*AgentLoop, func()) {
	t.Helper()
	httpServer := httptest.NewServer(sdkmcp.NewSSEHandler(func(*http.Request) *sdkmcp.Server { return server }, nil))
	al, cfg, _, _, cleanup := newTestAgentLoop(t)
	mcpCfg.ToolConfig.Enabled = true
	mcpCfg.Servers = map[string]config.MCPServerConfig{
		testMCPServerName: {Enabled: true, Type: "sse", URL: httpServer.URL},
	}
	cfg.Tools = config.ToolsConfig{MCP: mcpCfg}
	return al, func() {
		httpServer.Close()
		cleanup()
	}
}

// TestEnsureMCPInitialized_RegistersUnifiedToolSearchAndBothModesPromote
// 验证发现族合并后的注册契约：
//   - 只注册统一的 tool_search（旧 bm25/regex 名与 message 均不再注册）；
//   - 延迟加载的 MCP 工具初始隐藏；
//   - bm25（默认模式）与 regex 两种 mode 都能把隐藏工具提升为可见工具。
func TestEnsureMCPInitialized_RegistersUnifiedToolSearchAndBothModesPromote(t *testing.T) {
	ctx := context.Background()
	server := newTestMCPServer("alpha_search_tool", "beta_search_tool")
	al, cleanup := newTestAgentWithMCPServerConfig(t, server, config.MCPConfig{
		Discovery: config.ToolDiscoveryConfig{Enabled: true},
	})
	defer cleanup()
	defer al.Close()

	if err := al.ensureMCPInitialized(ctx); err != nil {
		t.Fatalf("ensureMCPInitialized() error = %v", err)
	}
	agent := al.registry.GetDefaultAgent()
	if agent == nil {
		t.Fatal("default agent is nil")
	}

	if _, ok := agent.Tools.Get(agenttools.ToolSearchToolName); !ok {
		t.Fatalf("unified discovery tool %q is not registered", agenttools.ToolSearchToolName)
	}
	for _, legacy := range []string{"tool_search_tool_bm25", "tool_search_tool_regex", "message"} {
		if _, ok := agent.Tools.Get(legacy); ok {
			t.Fatalf("legacy tool %q must not be registered", legacy)
		}
		if agent.Tools.HasRegistered(legacy) {
			t.Fatalf("legacy tool %q must not exist in the registry", legacy)
		}
	}

	alpha := registeredMCPToolName(testMCPServerName, "alpha_search_tool")
	beta := registeredMCPToolName(testMCPServerName, "beta_search_tool")
	for _, name := range []string{alpha, beta} {
		if !agent.Tools.HasRegistered(name) {
			t.Fatalf("deferred MCP tool %q was not registered as hidden", name)
		}
		if _, ok := agent.Tools.Get(name); ok {
			t.Fatalf("deferred MCP tool %q must start hidden", name)
		}
	}

	// 默认 mode=bm25：按自然语言/名称匹配并提升隐藏工具。
	if res := agent.Tools.Execute(ctx, agenttools.ToolSearchToolName, map[string]any{
		"query": "alpha_search_tool",
	}); res == nil || res.IsError {
		t.Fatalf("bm25 tool_search failed: %+v", res)
	}
	if _, ok := agent.Tools.Get(alpha); !ok {
		t.Fatal("bm25 mode did not promote hidden tool alpha_search_tool")
	}

	// mode=regex：按正则匹配工具名并提升另一个隐藏工具。
	if res := agent.Tools.Execute(ctx, agenttools.ToolSearchToolName, map[string]any{
		"mode":  agenttools.ToolSearchModeRegex,
		"query": "beta_search",
	}); res == nil || res.IsError {
		t.Fatalf("regex tool_search failed: %+v", res)
	}
	if _, ok := agent.Tools.Get(beta); !ok {
		t.Fatal("regex mode did not promote hidden tool beta_search_tool")
	}
}

// TestEnsureMCPInitialized_DoesNotRegisterToolSearchWhenDiscoveryDisabled
// 验证 MCP discovery 关闭时不注册 tool_search，且 MCP 工具按核心工具直接可见。
func TestEnsureMCPInitialized_DoesNotRegisterToolSearchWhenDiscoveryDisabled(t *testing.T) {
	ctx := context.Background()
	server := newTestMCPServer("alpha_search_tool")
	al, cleanup := newTestAgentWithMCPServerConfig(t, server, config.MCPConfig{
		Discovery: config.ToolDiscoveryConfig{Enabled: false},
	})
	defer cleanup()
	defer al.Close()

	if err := al.ensureMCPInitialized(ctx); err != nil {
		t.Fatalf("ensureMCPInitialized() error = %v", err)
	}
	agent := al.registry.GetDefaultAgent()
	if agent == nil {
		t.Fatal("default agent is nil")
	}
	if agent.Tools.HasRegistered(agenttools.ToolSearchToolName) {
		t.Fatalf("tool %q must not be registered when MCP discovery is disabled",
			agenttools.ToolSearchToolName)
	}
	registered := registeredMCPToolName(testMCPServerName, "alpha_search_tool")
	if _, ok := agent.Tools.Get(registered); !ok {
		t.Fatalf("MCP tool %q should be registered as a visible core tool", registered)
	}
}
