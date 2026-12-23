// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/mcp"
	agenttools "github.com/rlds/chagent/pkg/tools"
)

func boolPtr(b bool) *bool { return &b }

func TestMCPRuntimeResetClearsState(t *testing.T) {
	var rt mcpRuntime
	manager := mcp.NewManager()
	rt.setManager(manager)
	rt.setInitErr(errors.New("stale init error"))
	rt.initialized = true

	got := rt.reset()
	if got != manager {
		t.Fatalf("reset() manager = %p, want %p", got, manager)
	}
	if rt.hasManager() {
		t.Fatal("expected manager to be cleared after reset")
	}
	if err := rt.getInitErr(); err != nil {
		t.Fatalf("getInitErr() = %v, want nil", err)
	}

	if rt.initialized {
		t.Fatal("expected MCP initialization state to be reset")
	}
}

func TestReloadProviderAndConfig_ResetsMCPRuntime(t *testing.T) {
	al, cfg, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()
	defer al.Close()

	manager := mcp.NewManager()
	al.mcp.setManager(manager)
	al.mcp.setInitErr(errors.New("stale init error"))
	al.mcp.initialized = true

	if !al.mcp.hasManager() {
		t.Fatal("expected MCP manager to exist before reload")
	}

	if err := al.ReloadProviderAndConfig(context.Background(), &mockProvider{}, cfg); err != nil {
		t.Fatalf("ReloadProviderAndConfig() error = %v", err)
	}

	if al.mcp.hasManager() {
		t.Fatal("expected MCP manager to be cleared when reloaded config has MCP disabled")
	}
	if err := al.mcp.getInitErr(); err != nil {
		t.Fatalf("getInitErr() = %v, want nil", err)
	}

	if al.mcp.initialized {
		t.Fatal("expected MCP initialization state to be reset after reload")
	}
}

func TestServerIsDeferred(t *testing.T) {
	tests := []struct {
		name             string
		discoveryEnabled bool
		serverDeferred   *bool
		want             bool
	}{
		// --- global false always wins: per-server deferred is ignored ---
		{
			name:             "global false: per-server deferred=true is ignored",
			discoveryEnabled: false,
			serverDeferred:   boolPtr(true),
			want:             false,
		},
		{
			name:             "global false: per-server deferred=false stays false",
			discoveryEnabled: false,
			serverDeferred:   boolPtr(false),
			want:             false,
		},
		// --- global true: per-server override applies ---
		{
			name:             "global true: per-server deferred=false opts out",
			discoveryEnabled: true,
			serverDeferred:   boolPtr(false),
			want:             false,
		},
		{
			name:             "global true: per-server deferred=true stays true",
			discoveryEnabled: true,
			serverDeferred:   boolPtr(true),
			want:             true,
		},
		// --- no per-server override: fall back to global ---
		{
			name:             "no per-server field, global discovery enabled",
			discoveryEnabled: true,
			serverDeferred:   nil,
			want:             true,
		},
		{
			name:             "no per-server field, global discovery disabled",
			discoveryEnabled: false,
			serverDeferred:   nil,
			want:             false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serverCfg := config.MCPServerConfig{Deferred: tt.serverDeferred}
			got := serverIsDeferred(tt.discoveryEnabled, serverCfg)
			if got != tt.want {
				t.Errorf("serverIsDeferred(discoveryEnabled=%v, deferred=%v) = %v, want %v",
					tt.discoveryEnabled, tt.serverDeferred, got, tt.want)
			}
		})
	}
}

func TestRegisterMCPServerPromptContributorUsesActualRegisteredToolCount(t *testing.T) {
	cb := NewContextBuilder(t.TempDir())
	agent := &AgentInstance{ContextBuilder: cb}

	registerMCPServerPromptContributor("research", agent, "github", 0, false)
	messages := cb.BuildMessagesFromPrompt(PromptBuildRequest{CurrentMessage: "hello"})
	if prompt := messages[0].Content; strings.Contains(prompt, "MCP 服务器 `github`") {
		t.Fatalf("expected no MCP prompt when no tools were registered, got %q", prompt)
	}

	registerMCPServerPromptContributor("research", agent, "github", 2, false)
	messages = cb.BuildMessagesFromPrompt(PromptBuildRequest{CurrentMessage: "hello"})
	prompt := messages[0].Content
	if !strings.Contains(prompt, "MCP 服务器 `github` 已连接") {
		t.Fatalf("expected MCP prompt for registered tools, got %q", prompt)
	}
	if !strings.Contains(prompt, "提供 2 个工具") {
		t.Fatalf("expected actual registered tool count in prompt, got %q", prompt)
	}
}

func TestToolRegistryIncludesReportsOnlyRegisteredTools(t *testing.T) {
	registry := agenttools.NewToolRegistry()
	registry.SetAllowlist([]string{"mcp_github_search"})

	registry.RegisterHidden(&allowlistTestTool{name: "mcp_github_search"})
	registry.RegisterHidden(&allowlistTestTool{name: "mcp_github_create_issue"})

	if !toolRegistryIncludes(registry, "mcp_github_search") {
		t.Fatal("expected hidden registered MCP tool to be included")
	}
	if toolRegistryIncludes(registry, "mcp_github_create_issue") {
		t.Fatal("blocked MCP tool should not be included")
	}
}

func TestFilterMCPConfigServersCaseInsensitivePreservesOriginalKeys(t *testing.T) {
	mcpCfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"GitHub":     {Enabled: true},
			"filesystem": {Enabled: true},
			"Slack":      {Enabled: true},
		},
	}
	allowed := map[string]struct{}{
		"github":     {},
		"FILESYSTEM": {},
	}

	filtered := filterMCPConfigServers(mcpCfg, allowed)

	if len(filtered.Servers) != 2 {
		t.Fatalf("filtered.Servers = %v, want 2 entries", filtered.Servers)
	}
	if _, ok := filtered.Servers["GitHub"]; !ok {
		t.Fatal("expected original GitHub config key to be preserved")
	}
	if _, ok := filtered.Servers["filesystem"]; !ok {
		t.Fatal("expected filesystem config key to be preserved")
	}
	if _, ok := filtered.Servers["github"]; ok {
		t.Fatal("did not expect normalized github key to replace original config key")
	}
	if _, ok := filtered.Servers["Slack"]; ok {
		t.Fatal("did not expect unallowed Slack server")
	}
}

func TestAgentHasDiscoverableMCPServers(t *testing.T) {
	deferredFalse := false
	cfg := &config.Config{
		Tools: config.ToolsConfig{
			MCP: config.MCPConfig{
				ToolConfig: config.ToolConfig{Enabled: true},
				Discovery: config.ToolDiscoveryConfig{
					Enabled:  true,
					UseBM25:  true,
					UseRegex: false,
				},
				Servers: map[string]config.MCPServerConfig{
					"github":     {Enabled: true},
					"filesystem": {Enabled: true, Deferred: &deferredFalse},
				},
			},
		},
	}

	tests := []struct {
		name    string
		allowed map[string]struct{}
		want    bool
	}{
		{
			name: "nil allowlist includes discoverable enabled server",
			want: true,
		},
		{
			name:    "empty allowlist denies all servers",
			allowed: map[string]struct{}{},
			want:    false,
		},
		{
			name: "selected server discoverable",
			allowed: map[string]struct{}{
				"github": {},
			},
			want: true,
		},
		{
			name: "selected server opted out of discovery",
			allowed: map[string]struct{}{
				"filesystem": {},
			},
			want: false,
		},
		{
			name: "unknown allowlist server matches nothing",
			allowed: map[string]struct{}{
				"slack": {},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := agentHasDiscoverableMCPServers(cfg, tt.allowed); got != tt.want {
				t.Fatalf("agentHasDiscoverableMCPServers() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEnsureMCPInitialized_LoadFailureSetsInitErr(t *testing.T) {
	al, cfg, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()
	defer al.Close()

	cfg.Tools = config.ToolsConfig{
		MCP: config.MCPConfig{
			ToolConfig: config.ToolConfig{Enabled: true},
			Servers: map[string]config.MCPServerConfig{
				"broken": {
					Enabled: true,
					Command: "chagent-command-that-does-not-exist-for-mcp-tests",
				},
			},
		},
	}

	err := al.ensureMCPInitialized(context.Background())
	if err == nil {
		t.Fatal("ensureMCPInitialized() error = nil, want load failure")
	}
	if !strings.Contains(err.Error(), "failed to load MCP servers") {
		t.Fatalf("ensureMCPInitialized() error = %q, want wrapped load failure", err.Error())
	}

	initErr := al.mcp.getInitErr()
	if initErr == nil {
		t.Fatal("getInitErr() = nil, want cached load failure")
	}
	if !strings.Contains(initErr.Error(), "failed to load MCP servers") {
		t.Fatalf("getInitErr() = %q, want wrapped load failure", initErr.Error())
	}
	if al.mcp.getManager() != nil {
		t.Fatal("expected MCP manager to remain nil after load failure")
	}

	err = al.ensureMCPInitialized(context.Background())
	if err == nil {
		t.Fatal("second ensureMCPInitialized() error = nil, want cached load failure")
	}
	if !strings.Contains(err.Error(), "failed to load MCP servers") {
		t.Fatalf("second ensureMCPInitialized() error = %q, want wrapped load failure", err.Error())
	}
}

func TestEnsureMCPInitialized_HTTPRegistersTeamToolAndExecutes(t *testing.T) {
	ctx := context.Background()
	mcpServer := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "team-test", Version: "1.0.0"}, nil)
	sdkmcp.AddTool(mcpServer, &sdkmcp.Tool{
		Name: "team_member_task_list", Description: "list team tasks",
	}, func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "task-list-ok"}}}, nil, nil
	})
	sdkmcp.AddTool(mcpServer, &sdkmcp.Tool{
		Name: "team_member_task_get", Description: "get team task",
	}, func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "task-get-ok"}}}, nil, nil
	})
	httpServer := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server {
		return mcpServer
	}, &sdkmcp.StreamableHTTPOptions{JSONResponse: true}))
	defer httpServer.Close()

	al, cfg, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()
	defer al.Close()
	cfg.Tools = config.ToolsConfig{
		MCP: config.MCPConfig{
			ToolConfig: config.ToolConfig{Enabled: true},
			Servers: map[string]config.MCPServerConfig{
				"team": {Enabled: true, Type: "http", URL: httpServer.URL},
			},
		},
	}

	if err := al.ensureMCPInitialized(ctx); err != nil {
		t.Fatalf("ensureMCPInitialized() error = %v", err)
	}
	manager := al.mcp.getManager()
	if manager == nil {
		t.Fatal("MCP manager is nil after initialization")
	}
	conn, ok := manager.GetServer("team")
	if !ok || conn == nil || len(conn.Tools) != 2 {
		t.Fatalf("team MCP server/tools not discovered: %+v", conn)
	}
	agent := al.registry.GetDefaultAgent()
	if agent == nil {
		t.Fatal("default agent is nil")
	}
	wantResults := map[string]string{"team_member_task_list": "task-list-ok", "team_member_task_get": "task-get-ok"}
	for _, toolDef := range conn.Tools {
		toolName := toolDef.Name
		resultText, ok := wantResults[toolName]
		if !ok {
			continue
		}
		tool := agenttools.NewMCPTool(manager, "team", toolDef)
		tool.SetWorkspace(t.TempDir())
		if _, exists := agent.Tools.Get(tool.Name()); !exists {
			t.Fatalf("registered agent tool %q not found", tool.Name())
		}
		for i := 0; i < 3; i++ {
			result := tool.Execute(ctx, map[string]any{})
			if result == nil || result.IsError || !strings.Contains(result.ForLLM, resultText) {
				t.Fatalf("MCP tool %s call %d failed: %+v", toolName, i, result)
			}
		}
	}
}

func TestEnsureMCPInitialized_HTTPToolErrorIsPropagated(t *testing.T) {
	ctx := context.Background()
	mcpServer := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "team-error-test", Version: "1.0.0"}, nil)
	sdkmcp.AddTool(mcpServer, &sdkmcp.Tool{Name: "team_member_task_claim", Description: "fail claim"}, func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{IsError: true, Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "claim rejected"}}}, nil, nil
	})
	httpServer := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return mcpServer }, &sdkmcp.StreamableHTTPOptions{JSONResponse: true}))
	defer httpServer.Close()

	al, cfg, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()
	defer al.Close()
	cfg.Tools = config.ToolsConfig{MCP: config.MCPConfig{ToolConfig: config.ToolConfig{Enabled: true}, Servers: map[string]config.MCPServerConfig{
		"team": {Enabled: true, Type: "http", URL: httpServer.URL},
	}}}
	if err := al.ensureMCPInitialized(ctx); err != nil {
		t.Fatal(err)
	}
	manager := al.mcp.getManager()
	conn, ok := manager.GetServer("team")
	if !ok || conn == nil || len(conn.Tools) != 1 {
		t.Fatalf("tool not discovered: %+v", conn)
	}
	tool := agenttools.NewMCPTool(manager, "team", conn.Tools[0])
	result := tool.Execute(ctx, map[string]any{})
	if result == nil || !result.IsError || !strings.Contains(result.ForLLM, "claim rejected") {
		t.Fatalf("MCP error result not propagated: %+v", result)
	}
}

// TestMCPDynamicRefreshConcurrentWithReloadAndToolCalls 覆盖 T-CONC-03 的 MCP
// 生命周期并发：初始化（initMu 串行化）、reload（reset + 重新初始化并关闭旧
// manager）与在途 MCP 工具调用同时发生。要求不 panic、无 data race；旧 manager
// 关闭后工具调用只返回错误结果，绝不崩溃。
func TestMCPDynamicRefreshConcurrentWithReloadAndToolCalls(t *testing.T) {
	ctx := context.Background()
	mcpServer := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "dynamic-refresh-test", Version: "1.0.0"}, nil)
	const toolName = "team_member_task_list"
	sdkmcp.AddTool(mcpServer, &sdkmcp.Tool{
		Name: toolName, Description: "list team tasks",
	}, func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "task-list-ok"}}}, nil, nil
	})
	httpServer := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server {
		return mcpServer
	}, &sdkmcp.StreamableHTTPOptions{JSONResponse: true}))
	defer httpServer.Close()

	al, cfg, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()
	defer al.Close()
	cfg.Tools = config.ToolsConfig{
		MCP: config.MCPConfig{
			ToolConfig: config.ToolConfig{Enabled: true},
			Servers: map[string]config.MCPServerConfig{
				"team": {Enabled: true, Type: "http", URL: httpServer.URL},
			},
		},
	}

	if err := al.ensureMCPInitialized(ctx); err != nil {
		t.Fatalf("initial ensureMCPInitialized: %v", err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if err := al.ensureMCPInitialized(ctx); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				reloaded := *cfg
				if err := al.ReloadProviderAndConfig(ctx, &mockProvider{}, &reloaded); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	// 在途工具调用：反复用当前 manager 上的 MCP 工具执行；reload 关闭旧
	// manager 后调用应返回错误结果而不是 panic。
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				manager := al.mcp.getManager()
				if manager == nil {
					continue
				}
				conn, ok := manager.GetServer("team")
				if !ok || conn == nil {
					continue
				}
				for _, toolDef := range conn.Tools {
					tool := agenttools.NewMCPTool(manager, "team", toolDef)
					if result := tool.Execute(ctx, map[string]any{}); result == nil {
						errCh <- errors.New("MCP tool returned nil result during reload")
						return
					}
				}
			}
		}()
	}

	time.Sleep(600 * time.Millisecond)
	stop.Store(true)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent MCP refresh/call failed: %v", err)
	}

	// 最终状态必须可用：manager 非 nil，默认 agent 能看到当前 manager 注册的
	// 全部 MCP 工具（避免“新 registry 工具集合分叉/丢失”）。
	manager := al.mcp.getManager()
	if manager == nil {
		t.Fatal("MCP manager is nil after concurrent reloads")
	}
	conn, ok := manager.GetServer("team")
	if !ok || conn == nil || len(conn.Tools) == 0 {
		t.Fatalf("MCP server connection missing after concurrent reloads: %+v", conn)
	}
	agent := al.GetRegistry().GetDefaultAgent()
	if agent == nil || agent.Tools == nil {
		t.Fatal("default agent missing after concurrent reloads")
	}
	for _, toolDef := range conn.Tools {
		want := agenttools.NewMCPTool(manager, "team", toolDef).Name()
		if _, ok := agent.Tools.Get(want); !ok {
			t.Fatalf("MCP tool %q missing from current registry after concurrent reloads", want)
		}
	}
}

func TestMCPToolAllowedByDenyAndAllowLists(t *testing.T) {
	cfg := config.MCPServerConfig{DenyTools: []string{"knowledge_review"}}
	if mcpToolAllowed(cfg, "knowledge_review") {
		t.Fatal("deny_tools 命中的工具不应注册")
	}
	if !mcpToolAllowed(cfg, "knowledge_search") {
		t.Fatal("未命中的工具应允许注册")
	}
	cfg = config.MCPServerConfig{AllowTools: []string{"knowledge_search", "knowledge_get"}, DenyTools: []string{"knowledge_get"}}
	if !mcpToolAllowed(cfg, "knowledge_search") {
		t.Fatal("allow_tools 内的工具应允许")
	}
	if mcpToolAllowed(cfg, "knowledge_get") {
		t.Fatal("deny_tools 优先于 allow_tools")
	}
	if mcpToolAllowed(cfg, "knowledge_submit") {
		t.Fatal("allow_tools 非空时列表外工具不应注册")
	}
}
