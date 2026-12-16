package mcp

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rlds/chagent/pkg/config"
)

// handshakeObservation 记录 fake SDK server 收到的请求，用于断言客户端走的握手路径
// （Modern server/discover 还是 Legacy initialize）与请求自报的协议版本。
type handshakeObservation struct {
	Method          string
	ProtocolVersion string
	ClientInfoName  string
}

type handshakeRecorder struct {
	mu       sync.Mutex
	requests []handshakeObservation
}

func (r *handshakeRecorder) record(method string, req mcp.Request) {
	obs := handshakeObservation{Method: method}
	switch params := req.GetParams().(type) {
	case *mcp.DiscoverParams:
		if v, ok := params.Meta[mcp.MetaKeyProtocolVersion].(string); ok {
			obs.ProtocolVersion = v
		}
		switch ci := params.Meta[mcp.MetaKeyClientInfo].(type) {
		case *mcp.Implementation:
			if ci != nil {
				obs.ClientInfoName = ci.Name
			}
		case map[string]any:
			obs.ClientInfoName, _ = ci["name"].(string)
		}
	case *mcp.InitializeParams:
		obs.ProtocolVersion = params.ProtocolVersion
		if params.ClientInfo != nil {
			obs.ClientInfoName = params.ClientInfo.Name
		}
	}

	r.mu.Lock()
	r.requests = append(r.requests, obs)
	r.mu.Unlock()
}

// sendingMiddleware 返回一个客户端发送中间件：记录客户端实际发出的请求。
// 相比服务端接收中间件，它还能记录被服务端在协议校验阶段直接拒绝的请求
// （例如旧 Server 对 server/discover 返回 -32022 的情况）。
func (r *handshakeRecorder) sendingMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			r.record(method, req)
			return next(ctx, method, req)
		}
	}
}

func (r *handshakeRecorder) snapshot() []handshakeObservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]handshakeObservation, len(r.requests))
	copy(out, r.requests)
	return out
}

func (r *handshakeRecorder) methods() []string {
	requests := r.snapshot()
	methods := make([]string, 0, len(requests))
	for _, req := range requests {
		methods = append(methods, req.Method)
	}
	return methods
}

func (r *handshakeRecorder) find(method string) []handshakeObservation {
	requests := r.snapshot()
	var found []handshakeObservation
	for _, req := range requests {
		if req.Method == method {
			found = append(found, req)
		}
	}
	return found
}

// attachRequestRecorder 给 fake server 安装接收中间件，记录所有入站请求。
func attachRequestRecorder(server *mcp.Server, recorder *handshakeRecorder) {
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			recorder.record(method, req)
			return next(ctx, method, req)
		}
	})
}

// startFakeSDKServer 启动一个官方 Go SDK MCP server（内存 transport），返回
// 客户端侧 transport。它使用真实 SDK 服务端实现（非 mock），因此可以覆盖
// Modern（server/discover）与 Legacy（initialize）两条路径。
func startFakeSDKServer(
	t *testing.T,
	opts *mcp.ServerOptions,
	configure func(*mcp.Server),
) *mcp.InMemoryTransport {
	t.Helper()

	server := mcp.NewServer(&mcp.Implementation{
		Name:    "fake-sdk-mcp-server",
		Version: "0.0.1",
	}, opts)
	if configure != nil {
		configure(server)
	}

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	session, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("fake server Connect() error = %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	return clientTransport
}

// connectFake 用指定协议模式连接 fake server，返回 session 与请求记录。
func connectFake(
	t *testing.T,
	opts *mcp.ServerOptions,
	protocolMode string,
	customize func(*mcp.Server),
) (*mcp.ClientSession, *handshakeRecorder) {
	t.Helper()

	clientTransport := startFakeSDKServer(t, opts, customize)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	client, _ := newMCPClient(0, "fake", protocolMode, nil)
	recorder := &handshakeRecorder{}
	client.AddSendingMiddleware(recorder.sendingMiddleware())
	session, err := client.Connect(ctx, clientTransport, clientSessionOptions(protocolMode))
	if err != nil {
		t.Fatalf("client.Connect() mode=%s error = %v", protocolMode, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, recorder
}

// legacyOnlyServerOptions 返回仅支持 Legacy 版本的服务端选项，用于模拟
// 尚未升级到 v1.9.1 旧 Server 的协议能力（真实 v1.6.1 旧 Server 的链路
// 回归依赖 T31-011 完成后复测，这里用同版本 SDK 收窄支持版本模拟）。
func legacyOnlyServerOptions() *mcp.ServerOptions {
	return &mcp.ServerOptions{
		SupportedProtocolVersions: []string{
			MCPProtocolVersion20251125,
			MCPProtocolVersion20250618,
			MCPProtocolVersion20250326,
			MCPProtocolVersion20241105,
		},
	}
}

// TestMCPProtocolVersionsMatchSDK 锁定 chagent 声明的协议版本矩阵与 SDK 一致：
// latest=2026-07-28、5 个版本、且不包含已移除的 2026-06-30。
func TestMCPProtocolVersionsMatchSDK(t *testing.T) {
	if got := LatestMCPProtocolVersion; got != MCPProtocolVersion20260728 {
		t.Fatalf("LatestMCPProtocolVersion = %q, want %q", got, MCPProtocolVersion20260728)
	}
	if len(MCPProtocolVersions) != 5 || MCPProtocolVersions[0] != LatestMCPProtocolVersion {
		t.Fatalf("MCPProtocolVersions = %v, want 5 versions with latest first", MCPProtocolVersions)
	}
	for _, version := range MCPProtocolVersions {
		if version == "2026-06-30" {
			t.Fatalf("MCPProtocolVersions must not include the removed 2026-06-30 draft: %v", MCPProtocolVersions)
		}
	}

	sdkVersions := mcp.SupportedProtocolVersions()
	if strings.Join(sdkVersions, ",") != strings.Join(MCPProtocolVersions, ",") {
		t.Fatalf("MCPProtocolVersions = %v, SDK SupportedProtocolVersions = %v", MCPProtocolVersions, sdkVersions)
	}
}

// TestClientNegotiatesModernProtocolVersion 验证 auto 模式优先 Modern：
// 首先发送 server/discover（带 2026-07-28 与 clientInfo），协商结果 2026-07-28，
// 不发送 initialize。
func TestClientNegotiatesModernProtocolVersion(t *testing.T) {
	session, recorder := connectFake(t, nil, config.MCPProtocolAuto, nil)

	initResult := session.InitializeResult()
	if initResult == nil {
		t.Fatal("client session has no initialization result")
	}
	if got := initResult.ProtocolVersion; got != MCPProtocolVersion20260728 {
		t.Fatalf("negotiated protocolVersion = %q, want %q", got, MCPProtocolVersion20260728)
	}

	methods := recorder.methods()
	if len(methods) == 0 || methods[0] != "server/discover" {
		t.Fatalf("first observed method = %v, want server/discover", methods)
	}
	if got := recorder.find("initialize"); len(got) != 0 {
		t.Fatalf("Modern 协商不应发送 initialize，got %+v", got)
	}

	discover := recorder.find("server/discover")
	if len(discover) != 1 {
		t.Fatalf("server/discover 次数 = %d, want 1", len(discover))
	}
	if discover[0].ProtocolVersion != MCPProtocolVersion20260728 {
		t.Fatalf("server/discover _meta protocolVersion = %q, want %q",
			discover[0].ProtocolVersion, MCPProtocolVersion20260728)
	}
	if discover[0].ClientInfoName != "chagent" {
		t.Fatalf("server/discover clientInfo.name = %q, want chagent", discover[0].ClientInfoName)
	}
}

// TestClientAutoFallsBackToLegacyInitialize 验证 Dual-era 回退：对端不支持
// Modern 时 SDK 自动改发 initialize（2025-11-25），连接仍可正常使用。
func TestClientAutoFallsBackToLegacyInitialize(t *testing.T) {
	session, recorder := connectFake(t, legacyOnlyServerOptions(), config.MCPProtocolAuto, nil)

	initResult := session.InitializeResult()
	if initResult == nil {
		t.Fatal("client session has no initialization result")
	}
	if got := initResult.ProtocolVersion; got != MCPProtocolVersion20251125 {
		t.Fatalf("negotiated protocolVersion = %q, want %q", got, MCPProtocolVersion20251125)
	}
	if got := mcpEra(initResult.ProtocolVersion); got != MCPEraLegacy {
		t.Fatalf("era = %q, want %q", got, MCPEraLegacy)
	}

	methods := recorder.methods()
	var seenDiscover, seenInitialize bool
	for _, method := range methods {
		switch method {
		case "server/discover":
			seenDiscover = true
		case "initialize":
			seenInitialize = true
		}
	}
	if !seenDiscover || !seenInitialize {
		t.Fatalf("methods = %v, want server/discover then initialize", methods)
	}

	initialize := recorder.find("initialize")
	if len(initialize) != 1 || initialize[0].ProtocolVersion != MCPProtocolVersion20251125 {
		t.Fatalf("initialize requests = %+v, want one with %s", initialize, MCPProtocolVersion20251125)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := session.ListTools(ctx, nil); err != nil {
		t.Fatalf("ListTools() after Legacy 回退 error = %v", err)
	}
}

// TestClientLegacyModeSkipsModernDiscovery 验证显式 legacy 模式不再发送
// server/discover，直接按 2025-11-25 initialize。
func TestClientLegacyModeSkipsModernDiscovery(t *testing.T) {
	session, recorder := connectFake(t, nil, config.MCPProtocolLegacy, nil)

	initResult := session.InitializeResult()
	if initResult == nil {
		t.Fatal("client session has no initialization result")
	}
	if got := initResult.ProtocolVersion; got != MCPProtocolVersion20251125 {
		t.Fatalf("negotiated protocolVersion = %q, want %q", got, MCPProtocolVersion20251125)
	}
	if got := recorder.find("server/discover"); len(got) != 0 {
		t.Fatalf("legacy 模式不应发送 server/discover，got %+v", got)
	}
	initialize := recorder.find("initialize")
	if len(initialize) != 1 || initialize[0].ProtocolVersion != MCPProtocolVersion20251125 {
		t.Fatalf("initialize requests = %+v, want one with %s", initialize, MCPProtocolVersion20251125)
	}
}

// TestClientModernModeAgainstModernServer 验证显式 modern 模式对 Modern 对端
// 走 server/discover 并协商到 2026-07-28。
func TestClientModernModeAgainstModernServer(t *testing.T) {
	session, recorder := connectFake(t, nil, config.MCPProtocolModern, nil)

	initResult := session.InitializeResult()
	if initResult == nil {
		t.Fatal("client session has no initialization result")
	}
	if got := initResult.ProtocolVersion; got != MCPProtocolVersion20260728 {
		t.Fatalf("negotiated protocolVersion = %q, want %q", got, MCPProtocolVersion20260728)
	}
	if got := recorder.find("server/discover"); len(got) != 1 {
		t.Fatalf("server/discover 次数 = %d, want 1", len(got))
	}
}

// TestClientModernModeRejectsLegacyFallback 验证显式 modern 模式不会静默
// 回退 Legacy：对端仅支持旧协议时连接失败且错误可诊断。
func TestClientModernModeRejectsLegacyFallback(t *testing.T) {
	recorder := &handshakeRecorder{}
	clientTransport := startFakeSDKServer(t, legacyOnlyServerOptions(), func(server *mcp.Server) {
		attachRequestRecorder(server, recorder)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, _ := newMCPClient(0, "fake", config.MCPProtocolModern, nil)
	session, err := client.Connect(ctx, clientTransport, clientSessionOptions(config.MCPProtocolModern))
	if session != nil {
		_ = session.Close()
	}
	if err == nil {
		t.Fatal("modern 模式连接旧协议对端应失败，但连接成功")
	}
	if !strings.Contains(err.Error(), "modern") && !strings.Contains(err.Error(), "拒绝回退") {
		t.Fatalf("modern 模式错误信息应说明拒绝回退, got %v", err)
	}
	if got := recorder.find("initialize"); len(got) != 0 {
		t.Fatalf("modern 严格模式不应把 initialize 发到对端，got %+v", got)
	}
}

// TestClientLegacyModeAcceptsServerDowngrade 验证 Legacy initialize 仍允许
// 服务端协商降到更旧版本（此处 2024-11-05），保持既有降级兼容能力。
func TestClientLegacyModeAcceptsServerDowngrade(t *testing.T) {
	opts := &mcp.ServerOptions{
		SupportedProtocolVersions: []string{MCPProtocolVersion20241105},
	}
	session, _ := connectFake(t, opts, config.MCPProtocolLegacy, nil)

	initResult := session.InitializeResult()
	if initResult == nil {
		t.Fatal("client session has no initialization result")
	}
	if got := initResult.ProtocolVersion; got != MCPProtocolVersion20241105 {
		t.Fatalf("negotiated protocolVersion = %q, want server downgrade %q",
			got, MCPProtocolVersion20241105)
	}
}

// TestClientRejectsUnsupportedNegotiatedProtocolVersion 验证 Legacy 路径下
// 服务端返回 SDK 不认识的版本时客户端拒绝（不会静默接受）。
func TestClientRejectsUnsupportedNegotiatedProtocolVersion(t *testing.T) {
	const unsupported = "2027-01-01"
	customize := func(server *mcp.Server) {
		server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				res, err := next(ctx, method, req)
				if err == nil && method == "initialize" {
					if initResult, ok := res.(*mcp.InitializeResult); ok {
						initResult.ProtocolVersion = unsupported
					}
				}
				return res, err
			}
		})
	}

	recorder := &handshakeRecorder{}
	clientTransport := startFakeSDKServer(t, nil, func(server *mcp.Server) {
		attachRequestRecorder(server, recorder)
		customize(server)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, _ := newMCPClient(0, "fake", config.MCPProtocolLegacy, nil)
	_, err := client.Connect(ctx, clientTransport, clientSessionOptions(config.MCPProtocolLegacy))
	if err == nil {
		t.Fatalf("client.Connect() accepted unsupported protocol version %q", unsupported)
	}
	if !strings.Contains(err.Error(), "unsupported protocol version") {
		t.Fatalf("client.Connect() error = %v, want it to mention unsupported protocol version", err)
	}
}
