package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rlds/chagent/pkg/config"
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
