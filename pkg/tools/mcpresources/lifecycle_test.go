package mcpresources

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rlds/chagent/pkg/config"
	picomcp "github.com/rlds/chagent/pkg/mcp"
	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

// -----------------------------------------------------------------------------
// 空 manager 的诊断文案（R-09 C3）
// -----------------------------------------------------------------------------

// TestNoConnectedServersDistinguishesLifecycleStates 验证没有任何已连接 server
// 时按 Manager 状态区分：未配置 / manager 已关闭 / 全部连接失败 / 尚未建立连接，
// 不再把生命周期问题误报为“未配置”。
func TestNoConnectedServersDistinguishesLifecycleStates(t *testing.T) {
	cases := []struct {
		name    string
		status  picomcp.ConnectionStatus
		want    []string
		notWant []string
	}{
		{
			name:    "未配置任何 server",
			status:  picomcp.ConnectionStatus{},
			want:    []string{"请先配置并启用 tools.mcp.servers"},
			notWant: []string{"已关闭", "连接失败"},
		},
		{
			name:    "manager 已关闭（热重载后仍调用旧实例工具）",
			status:  picomcp.ConnectionStatus{Closed: true},
			want:    []string{"已关闭", "热重载", "重试"},
			notWant: []string{"请先配置并启用"},
		},
		{
			name: "已配置但全部连接失败",
			status: picomcp.ConnectionStatus{
				Configured: []string{"alpha", "beta"},
				Failures: map[string]error{
					"alpha": errors.New("connection refused"),
					"beta":  errors.New("dial timeout"),
				},
			},
			want:    []string{"全部连接失败", "alpha: connection refused", "beta: dial timeout"},
			notWant: []string{"请先配置并启用", "已关闭"},
		},
		{
			name:    "已配置但尚未建立连接",
			status:  picomcp.ConnectionStatus{Configured: []string{"alpha"}},
			want:    []string{"尚未建立连接", "alpha"},
			notWant: []string{"连接失败", "请先配置并启用"},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			mgr := &fakeManager{status: tt.status}
			list := NewListResourcesTool(mgr).Execute(context.Background(), map[string]any{})
			templates := NewListResourceTemplatesTool(mgr).Execute(context.Background(), map[string]any{})
			read := NewReadResourceTool(mgr).Execute(context.Background(), map[string]any{"uri": "mem://x"})
			outs := []*toolshared.ToolResult{list, templates, read}
			for i, out := range outs {
				if out == nil || !out.IsError {
					t.Fatalf("tool %d: want error for an empty manager, got %+v", i, out)
				}
			}
			for _, want := range tt.want {
				for _, out := range outs {
					if !strings.Contains(out.ForLLM, want) {
						t.Fatalf("diagnostic = %q, want it to contain %q", out.ForLLM, want)
					}
				}
			}
			for _, notWant := range tt.notWant {
				for _, out := range outs {
					if strings.Contains(out.ForLLM, notWant) {
						t.Fatalf("diagnostic = %q, must not contain %q", out.ForLLM, notWant)
					}
				}
			}
		})
	}
}

// TestUnconnectedServerIncludesFailureReason 指定了未连接的 server 时，错误中附带
// 最近一次连接失败的原因，便于模型/操作者定位。
func TestUnconnectedServerIncludesFailureReason(t *testing.T) {
	session := newFakeSession(t, nil, func(server *sdkmcp.Server) {
		addTextResource(server, "mem://up.txt", "up", "up")
	})
	mgr := managerFromSessions(map[string]*sdkmcp.ClientSession{"up": session})
	mgr.status = picomcp.ConnectionStatus{
		Configured: []string{"up", "down"},
		Failures:   map[string]error{"down": errors.New("connection refused by acl")},
	}

	out := NewReadResourceTool(mgr).Execute(context.Background(), map[string]any{"server": "down", "uri": "mem://x"})
	if out == nil || !out.IsError {
		t.Fatalf("result = %+v, want error for unconnected server", out)
	}
	if !strings.Contains(out.ForLLM, "未连接") || !strings.Contains(out.ForLLM, "connection refused by acl") {
		t.Fatalf("error = %q, want it to include the connection failure reason", out.ForLLM)
	}

	out = NewListResourcesTool(mgr).Execute(context.Background(), map[string]any{"server": "unknown"})
	if out == nil || !out.IsError || !strings.Contains(out.ForLLM, "未连接") {
		t.Fatalf("unknown server result = %+v, want 未连接 error", out)
	}
}

// -----------------------------------------------------------------------------
// 真实 Manager：全部连接失败时的诊断（R-09 C3）
// -----------------------------------------------------------------------------

// TestResourceManagerReportsAllServersFailed 使用真实 *mcp.Manager：所有已配置
// server 都连接失败时，资源工具返回“全部连接失败”并列出原因，而不是“未配置”。
func TestResourceManagerReportsAllServersFailed(t *testing.T) {
	mgr := picomcp.NewManager()
	t.Cleanup(func() { _ = mgr.Close() })
	mcpCfg := config.MCPConfig{
		ToolConfig: config.ToolConfig{Enabled: true},
		Servers: map[string]config.MCPServerConfig{
			"down": {Enabled: true, Type: "http", URL: "http://127.0.0.1:1/mcp"},
		},
	}
	if err := mgr.LoadFromMCPConfig(context.Background(), mcpCfg, t.TempDir()); err == nil {
		t.Fatal("LoadFromMCPConfig() error = nil, want connection failure")
	}

	status := mgr.Status()
	if len(status.Configured) != 1 || status.Configured[0] != "down" {
		t.Fatalf("Status().Configured = %v, want [down]", status.Configured)
	}
	if len(status.Connected) != 0 {
		t.Fatalf("Status().Connected = %v, want none", status.Connected)
	}
	if err, ok := status.Failures["down"]; !ok || err == nil {
		t.Fatalf("Status().Failures[down] = %v, want the connection error", status.Failures["down"])
	}

	out := NewListResourcesTool(mgr).Execute(context.Background(), map[string]any{})
	if out == nil || !out.IsError {
		t.Fatalf("result = %+v, want error", out)
	}
	for _, want := range []string{"全部连接失败", "down"} {
		if !strings.Contains(out.ForLLM, want) {
			t.Fatalf("error = %q, want it to contain %q", out.ForLLM, want)
		}
	}
	if strings.Contains(out.ForLLM, "请先配置并启用") {
		t.Fatalf("error = %q, must not misreport configured servers as unconfigured", out.ForLLM)
	}
}

// -----------------------------------------------------------------------------
// 真实 Manager：会话失效后自动重连（R-09 C2）
// -----------------------------------------------------------------------------

// newResourceHTTPServer 启动带 resource 的真实 HTTP MCP server。
func newResourceHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "resource-reconnect-test", Version: "1.0.0"}, nil)
	server.AddResource(
		&sdkmcp.Resource{URI: "mem://doc.txt", Name: "doc", MIMEType: "text/plain"},
		func(context.Context, *sdkmcp.ReadResourceRequest) (*sdkmcp.ReadResourceResult, error) {
			return &sdkmcp.ReadResourceResult{Contents: []*sdkmcp.ResourceContents{
				{URI: "mem://doc.txt", MIMEType: "text/plain", Text: "mcp-resource-body"},
			}}, nil
		},
	)
	srv := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server {
		return server
	}, &sdkmcp.StreamableHTTPOptions{JSONResponse: true}))
	t.Cleanup(srv.Close)
	return srv
}

// TestResourceToolsReconnectWhenSessionLost 复现 R-09 C2：09:00 connection closed
// 后资源列表失败，直到别的工具调用触发重连才恢复。修复后资源工具自身复用
// Manager 的重连逻辑，会话失效时自动重连一次并成功返回。
func TestResourceToolsReconnectWhenSessionLost(t *testing.T) {
	ctx := context.Background()
	httpServer := newResourceHTTPServer(t)

	mgr := picomcp.NewManager()
	t.Cleanup(func() { _ = mgr.Close() })
	if err := mgr.ConnectServer(ctx, "srv", config.MCPServerConfig{
		Enabled: true, Type: "http", URL: httpServer.URL,
	}); err != nil {
		t.Fatalf("ConnectServer: %v", err)
	}
	stale, ok := mgr.GetServer("srv")
	if !ok || stale == nil || stale.Session == nil {
		t.Fatal("expected a connected server with an active session")
	}

	// 正常路径：会话健康时直接读取。
	out := NewReadResourceTool(mgr).Execute(ctx, map[string]any{"uri": "mem://doc.txt"})
	if out == nil || out.IsError || !strings.Contains(out.ForLLM, "mcp-resource-body") {
		t.Fatalf("healthy session read = %+v, want the resource body", out)
	}

	// 关闭客户端会话，模拟服务端/网络侧 connection closed。
	if err := stale.Session.Close(); err != nil {
		t.Fatalf("closing the client session: %v", err)
	}

	// 修复前：直接使用失效会话 → connection closed；修复后：自动重连一次后成功。
	out = NewListResourcesTool(mgr).Execute(ctx, map[string]any{})
	if out == nil || out.IsError || !strings.Contains(out.ForLLM, "mem://doc.txt") {
		t.Fatalf("list after session loss = %+v, want a successful call on the reconnected session", out)
	}
	out = NewReadResourceTool(mgr).Execute(ctx, map[string]any{"uri": "mem://doc.txt"})
	if out == nil || out.IsError || !strings.Contains(out.ForLLM, "mcp-resource-body") {
		t.Fatalf("read after session loss = %+v, want a successful call on the reconnected session", out)
	}
	out = NewListResourceTemplatesTool(mgr).Execute(ctx, map[string]any{})
	if out == nil || out.IsError {
		t.Fatalf("templates after session loss = %+v, want a successful call", out)
	}

	fresh, ok := mgr.GetServer("srv")
	if !ok || fresh == nil || fresh == stale {
		t.Fatal("expected the manager to have replaced the stale connection with a reconnected one")
	}
	if fresh.Session == nil || fresh.Session == stale.Session {
		t.Fatal("expected a fresh client session after reconnect")
	}
}
