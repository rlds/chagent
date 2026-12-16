package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rlds/chagent/pkg/config"
)

// startStreamableHTTPFakeServer 启动一个真实的官方 SDK Streamable HTTP MCP
// 服务端（httptest，非 mock），用于验证 chagent Manager 的 Dual-era 行为：
//   - stateless=true  → Modern（2026-07-28）可用；
//   - stateless=false → Modern 请求被拒绝，客户端应自动回退 Legacy；
//   - opts 可收窄 supported versions 模拟旧 Server（仅 Legacy）。
func startStreamableHTTPFakeServer(
	t *testing.T,
	stateless bool,
	opts *mcp.ServerOptions,
) (string, *handshakeRecorder) {
	t.Helper()

	recorder := &handshakeRecorder{}
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "fake-streamable-server",
		Version: "0.0.1",
	}, opts)
	attachRequestRecorder(server, recorder)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "echo",
		Description: "echo back",
	}, func(_ context.Context, _ *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
		message, _ := args["message"].(string)
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: message}},
		}, nil, nil
	})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		Stateless:    stateless,
		JSONResponse: true,
	})

	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	return httpServer.URL, recorder
}

func connectManagerToURL(
	t *testing.T,
	mcpCfg config.MCPConfig,
	url string,
) (*Manager, *ServerConnection) {
	t.Helper()
	return connectManagerToURLWithType(t, mcpCfg, "http", url)
}

func connectManagerToURLWithType(
	t *testing.T,
	mcpCfg config.MCPConfig,
	transportType string,
	url string,
) (*Manager, *ServerConnection) {
	t.Helper()

	mcpCfg.Servers = map[string]config.MCPServerConfig{
		"fake": {Enabled: true, Type: transportType, URL: url},
	}
	mgr := NewManager()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)

	if err := mgr.LoadFromMCPConfig(ctx, mcpCfg, t.TempDir()); err != nil {
		t.Fatalf("LoadFromMCPConfig() error = %v", err)
	}
	conn, ok := mgr.GetServer("fake")
	if !ok {
		t.Fatalf("server not connected, servers=%v", mgr.GetServers())
	}
	t.Cleanup(func() { _ = mgr.Close() })

	if got := len(conn.Tools); got != 1 {
		t.Fatalf("len(conn.Tools) = %d, want 1", got)
	}
	return mgr, conn
}

// startSSEFakeServer 启动真实的官方 SDK 旧版 HTTP+SSE 服务端（2024-11-05），
// 用于验证 SSE 传输的 Legacy 固定行为（SSE 不支持 Modern server/discover）。
func startSSEFakeServer(t *testing.T, opts *mcp.ServerOptions) (string, *handshakeRecorder) {
	t.Helper()

	recorder := &handshakeRecorder{}
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "fake-sse-server",
		Version: "0.0.1",
	}, opts)
	attachRequestRecorder(server, recorder)
	mcp.AddTool(server, &mcp.Tool{Name: "echo", Description: "echo back"},
		func(_ context.Context, _ *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
			message, _ := args["message"].(string)
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: message}},
			}, nil, nil
		})

	handler := mcp.NewSSEHandler(func(*http.Request) *mcp.Server { return server }, nil)
	mux := http.NewServeMux()
	mux.Handle("/sse", handler)
	httpServer := httptest.NewServer(mux)
	t.Cleanup(httpServer.Close)
	return httpServer.URL + "/sse", recorder
}

// TestManagerSSEAutoForcesLegacy 验证 type=sse 的 auto 模式固定走 Legacy：
// 不发送 Modern server/discover（旧 SSE 会话会因失败的 discover 直接断开），
// 连接与工具调用保持与既有一致。
func TestManagerSSEAutoForcesLegacy(t *testing.T) {
	url, recorder := startSSEFakeServer(t, nil)
	mgr, conn := connectManagerToURLWithType(t, config.MCPConfig{}, "sse", url)

	if conn.ProtocolVersion != MCPProtocolVersion20251125 {
		t.Fatalf("ProtocolVersion = %q, want %q", conn.ProtocolVersion, MCPProtocolVersion20251125)
	}
	if conn.Era != MCPEraLegacy {
		t.Fatalf("Era = %q, want %q", conn.Era, MCPEraLegacy)
	}
	if conn.ProtocolMode != config.MCPProtocolLegacy {
		t.Fatalf("SSE auto 应规范化为 legacy，ProtocolMode = %q", conn.ProtocolMode)
	}
	if conn.Fallback {
		t.Fatal("SSE 固定 Legacy 不应标记为回退")
	}
	if got := recorder.find("server/discover"); len(got) != 0 {
		t.Fatalf("SSE 传输不应发送 server/discover，got %+v", got)
	}
	if _, err := mgr.CallTool(context.Background(), "fake", "echo", map[string]any{"message": "sse"}); err != nil {
		t.Fatalf("CallTool() over SSE error = %v", err)
	}
}

// TestManagerSSEModernModeRejected 验证 type=sse + protocol=modern 是非法组合，
// 在连接前就给出明确错误。
func TestManagerSSEModernModeRejected(t *testing.T) {
	url, _ := startSSEFakeServer(t, nil)
	mcpCfg := config.MCPConfig{
		Protocol: config.MCPProtocolModern,
		Servers: map[string]config.MCPServerConfig{
			"fake": {Enabled: true, Type: "sse", URL: url},
		},
	}
	mgr := NewManager()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := mgr.LoadFromMCPConfig(ctx, mcpCfg, t.TempDir())
	if err == nil {
		t.Fatal("type=sse + protocol=modern 应报配置错误")
	}
	if !strings.Contains(err.Error(), "modern") || !strings.Contains(err.Error(), "sse") {
		t.Fatalf("错误应说明 modern 不支持 sse, got %v", err)
	}
}

// TestManagerModernStatelessStreamableHTTP 验证 Modern Stateless 服务端：
// 协商 2026-07-28、无 session、era=modern、非回退，且工具调用可用。
func TestManagerModernStatelessStreamableHTTP(t *testing.T) {
	url, recorder := startStreamableHTTPFakeServer(t, true, nil)
	mgr, conn := connectManagerToURL(t, config.MCPConfig{}, url)

	if conn.ProtocolVersion != MCPProtocolVersion20260728 {
		t.Fatalf("ProtocolVersion = %q, want %q", conn.ProtocolVersion, MCPProtocolVersion20260728)
	}
	if conn.Era != MCPEraModern {
		t.Fatalf("Era = %q, want %q", conn.Era, MCPEraModern)
	}
	if conn.Fallback {
		t.Fatal("Modern Stateless 连接不应标记为回退")
	}
	if conn.Session.ID() != "" {
		t.Fatalf("Modern 连接应为无状态（session ID 为空），got %q", conn.Session.ID())
	}
	if got := recorder.find("server/discover"); len(got) != 1 {
		t.Fatalf("server/discover 次数 = %d, want 1", len(got))
	}
	if got := recorder.find("initialize"); len(got) != 0 {
		t.Fatalf("Modern 连接不应发送 initialize，got %+v", got)
	}

	result, err := mgr.CallTool(context.Background(), "fake", "echo", map[string]any{"message": "hello-modern"})
	if err != nil {
		t.Fatalf("CallTool() error = %v", err)
	}
	if len(result.Content) != 1 || result.Content[0].(*mcp.TextContent).Text != "hello-modern" {
		t.Fatalf("CallTool() result = %+v", result)
	}
}

// TestManagerNonStatelessStreamableHTTPFallsBackToLegacy 验证 v1.9.1 SDK
// 服务端未开启 Stateless 时（Modern 请求被拒绝），客户端自动回退 Legacy：
// 有 session、era=legacy、fallback=true，工具调用仍可用。
func TestManagerNonStatelessStreamableHTTPFallsBackToLegacy(t *testing.T) {
	url, recorder := startStreamableHTTPFakeServer(t, false, nil)
	mgr, conn := connectManagerToURL(t, config.MCPConfig{}, url)

	if conn.ProtocolVersion != MCPProtocolVersion20251125 {
		t.Fatalf("ProtocolVersion = %q, want %q", conn.ProtocolVersion, MCPProtocolVersion20251125)
	}
	if conn.Era != MCPEraLegacy {
		t.Fatalf("Era = %q, want %q", conn.Era, MCPEraLegacy)
	}
	if !conn.Fallback {
		t.Fatal("auto 模式连接非 Stateless Modern 服务端应标记 fallback=true")
	}
	if conn.Session.ID() == "" {
		t.Fatal("Legacy 回退后应建立有 session 的连接")
	}
	// 非 Stateless 服务端会在协议校验阶段直接拒绝 Modern 请求，服务端接收
	// 中间件不一定能看到该请求；关键断言是回退后的 initialize 与连接可用。
	if got := recorder.find("initialize"); len(got) != 1 {
		t.Fatalf("initialize 次数 = %d, want 1（继承回退）", len(got))
	}

	result, err := mgr.CallTool(context.Background(), "fake", "echo", map[string]any{"message": "hello-legacy"})
	if err != nil {
		t.Fatalf("CallTool() error = %v", err)
	}
	if len(result.Content) != 1 || result.Content[0].(*mcp.TextContent).Text != "hello-legacy" {
		t.Fatalf("CallTool() result = %+v", result)
	}
}

// TestManagerLegacyOnlyStreamableHTTPFallsBack 验证“旧 Server 能力”场景：
// 服务端只支持 Legacy 版本（模拟 v1.6.1 旧 Server，真实旧 Server 链路需
// T31-011 完成后复测），auto 模式应回退 initialize 并正常工作。
func TestManagerLegacyOnlyStreamableHTTPFallsBack(t *testing.T) {
	url, recorder := startStreamableHTTPFakeServer(t, false, legacyOnlyServerOptions())
	_, conn := connectManagerToURL(t, config.MCPConfig{}, url)

	if conn.ProtocolVersion != MCPProtocolVersion20251125 {
		t.Fatalf("ProtocolVersion = %q, want %q", conn.ProtocolVersion, MCPProtocolVersion20251125)
	}
	if conn.Era != MCPEraLegacy || !conn.Fallback {
		t.Fatalf("Era/Fallback = %q/%v, want legacy/true", conn.Era, conn.Fallback)
	}
	if got := recorder.find("initialize"); len(got) != 1 {
		t.Fatalf("initialize 次数 = %d, want 1", len(got))
	}
}

// TestManagerProtocolLegacySkipsDiscovery 验证 tools.mcp.protocol=legacy：
// 不发送 server/discover，直接 initialize，且不标记为回退。
func TestManagerProtocolLegacySkipsDiscovery(t *testing.T) {
	url, recorder := startStreamableHTTPFakeServer(t, false, nil)
	mgr, conn := connectManagerToURL(t, config.MCPConfig{Protocol: config.MCPProtocolLegacy}, url)

	if conn.ProtocolVersion != MCPProtocolVersion20251125 {
		t.Fatalf("ProtocolVersion = %q, want %q", conn.ProtocolVersion, MCPProtocolVersion20251125)
	}
	if conn.Era != MCPEraLegacy {
		t.Fatalf("Era = %q, want %q", conn.Era, MCPEraLegacy)
	}
	if conn.ProtocolMode != config.MCPProtocolLegacy {
		t.Fatalf("ProtocolMode = %q, want %q", conn.ProtocolMode, config.MCPProtocolLegacy)
	}
	if conn.Fallback {
		t.Fatal("显式 legacy 模式不应标记为回退")
	}
	if got := recorder.find("server/discover"); len(got) != 0 {
		t.Fatalf("legacy 模式不应发送 server/discover，got %+v", got)
	}
	if conn.Session.ID() == "" {
		t.Fatal("legacy 连接应有 session ID")
	}
	if _, err := mgr.CallTool(context.Background(), "fake", "echo", map[string]any{"message": "x"}); err != nil {
		t.Fatalf("CallTool() error = %v", err)
	}
}

// TestManagerProtocolModernFailsOnLegacyServer 验证 tools.mcp.protocol=modern：
// 对端不支持 Modern 时连接失败（不静默回退）。
func TestManagerProtocolModernFailsOnLegacyServer(t *testing.T) {
	url, _ := startStreamableHTTPFakeServer(t, false, legacyOnlyServerOptions())
	mcpCfg := config.MCPConfig{
		Protocol: config.MCPProtocolModern,
		Servers: map[string]config.MCPServerConfig{
			"fake": {Enabled: true, Type: "http", URL: url},
		},
	}
	mgr := NewManager()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	err := mgr.LoadFromMCPConfig(ctx, mcpCfg, t.TempDir())
	if err == nil {
		t.Fatal("modern 模式连接仅 Legacy 服务端应失败")
	}
	if !strings.Contains(err.Error(), "modern") && !strings.Contains(err.Error(), "拒绝回退") {
		t.Fatalf("错误应说明 modern 模式拒绝回退, got %v", err)
	}
	if got := len(mgr.GetServers()); got != 0 {
		t.Fatalf("失败时不应保留连接, got %d", got)
	}
}

// TestMCPServerEventAttrsIncludeProtocol 验证连接事件属性包含统一可观测字段。
func TestMCPServerEventAttrsIncludeProtocol(t *testing.T) {
	attrs := mcpServerEventAttrs(ServerEventPayload{
		Server:          "fake",
		ProtocolVersion: MCPProtocolVersion20260728,
		Era:             MCPEraModern,
		ProtocolMode:    config.MCPProtocolAuto,
		Sessionless:     true,
	})
	for key, want := range map[string]any{
		"protocol_version": MCPProtocolVersion20260728,
		"era":              MCPEraModern,
		"protocol_mode":    config.MCPProtocolAuto,
		"sessionless":      true,
	} {
		if got := attrs[key]; got != want {
			t.Fatalf("attrs[%q] = %v, want %v (all attrs: %v)", key, got, want, attrs)
		}
	}

	fallbackAttrs := mcpServerEventAttrs(ServerEventPayload{
		Server:       "fake",
		Era:          MCPEraLegacy,
		ProtocolMode: config.MCPProtocolAuto,
		Fallback:     true,
	})
	if fallbackAttrs["fallback"] != true {
		t.Fatalf("fallback attr = %v, want true", fallbackAttrs["fallback"])
	}
	if got := fallbackAttrs["fallback_reason"]; got != "modern_discover_unsupported" {
		t.Fatalf("fallback_reason = %v", got)
	}
}

// TestListServerToolsToleratesMissingCapabilities 验证 Modern 可选
// capabilities 的 nil 防御：初始化结果为空/能力为空时按“无工具”处理而非 panic。
func TestListServerToolsToleratesMissingCapabilities(t *testing.T) {
	cases := map[string]*mcp.InitializeResult{
		"nil-init-result":            nil,
		"nil-capabilities":           {},
		"capabilities-without-tools": {Capabilities: &mcp.ServerCapabilities{}},
	}
	for name, initResult := range cases {
		t.Run(name, func(t *testing.T) {
			tools, err := listServerTools(context.Background(), "fake", nil, initResult)
			if err != nil {
				t.Fatalf("listServerTools() error = %v", err)
			}
			if len(tools) != 0 {
				t.Fatalf("listServerTools() = %v, want empty", tools)
			}
		})
	}
}
