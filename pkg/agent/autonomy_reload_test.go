// Chagent - 超轻量级个人 AI agent
//
// R-09 回归测试：autonomy 延迟轮次跨越配置热重载时，必须在轮次开始时从
// 当前 registry 重新解析 agent，而不是沿用调度时捕获的旧实例（其 MCP
// manager 已随旧 registry 退役而关闭）。

package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/taskstate"
)

// newAutonomyMCPServer 启动一个带 ping 工具与 resource 的真实 HTTP MCP server，
// 用于验证热重载前后 autonomy 轮次使用的 MCP manager 均为当前实例。
func newAutonomyMCPServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "autonomy-reload-test", Version: "1.0.0"}, nil)
	sdkmcp.AddTool(server, &sdkmcp.Tool{Name: "ping", Description: "ping"}, func(
		context.Context, *sdkmcp.CallToolRequest, map[string]any,
	) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "mcp-pong"}}}, nil, nil
	})
	server.AddResource(
		&sdkmcp.Resource{URI: "mem://doc.txt", Name: "doc", MIMEType: "text/plain"},
		func(context.Context, *sdkmcp.ReadResourceRequest) (*sdkmcp.ReadResourceResult, error) {
			return &sdkmcp.ReadResourceResult{Contents: []*sdkmcp.ResourceContents{
				{URI: "mem://doc.txt", MIMEType: "text/plain", Text: "mcp-resource"},
			}}, nil
		},
	)
	srv := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server {
		return server
	}, &sdkmcp.StreamableHTTPOptions{JSONResponse: true}))
	t.Cleanup(srv.Close)
	return srv
}

// newAutonomyReloadConfig 构造启用了 autonomy 与 HTTP MCP server 的配置；
// RoundDelayMS 让轮次在热重载完成之后才触发。
func newAutonomyReloadConfig(t *testing.T, mcpURL string) *config.Config {
	t.Helper()
	return &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:         t.TempDir(),
				ModelName:         "test-model",
				MaxTokens:         4096,
				MaxToolIterations: 10,
				Autonomy: config.AutonomyConfig{
					Enabled:          true,
					MaxRounds:        5,
					RoundDelayMS:     40,
					NoProgressRounds: 3,
				},
			},
		},
		Tools: config.ToolsConfig{
			MCP: config.MCPConfig{
				ToolConfig: config.ToolConfig{Enabled: true},
				Servers: map[string]config.MCPServerConfig{
					"team": {Enabled: true, Type: "http", URL: mcpURL},
				},
			},
		},
	}
}

func autonomyToolCall(name string) providers.ToolCall {
	return providers.ToolCall{ID: "call-" + name, Name: name, Arguments: map[string]any{}}
}

// toolResultText 提取一次 LLM 调用收到的所有 tool 角色消息文本。
func toolResultText(messages []providers.Message) string {
	var b strings.Builder
	for _, msg := range messages {
		if msg.Role == "tool" {
			b.WriteString(msg.Content)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// scheduleAutonomyRoundBeforeReload 在旧 agent 上调度一个延迟轮次，随后执行
// 热重载并断言旧 agent/旧 MCP manager 已被替换。它返回被调度的会话键。
func scheduleAutonomyRoundBeforeReload(
	t *testing.T,
	al *AgentLoop,
	cfg *config.Config,
	provider providers.LLMProvider,
	suffix string,
) string {
	t.Helper()
	oldAgent := al.GetRegistry().GetDefaultAgent()
	if oldAgent == nil {
		t.Fatal("expected a default agent before reload")
	}
	store, ok := oldAgent.Sessions.(taskstate.Store)
	if !ok {
		t.Fatal("default agent session store does not implement taskstate.Store")
	}
	sessionKey := autonomySessionKey(oldAgent, suffix)
	seedAutonomyState(t, store, sessionKey, newAutonomyState(t, "热重载后继续使用 MCP", 3))
	ts := autonomyTurnState(al, oldAgent, sessionKey, "pico", "chat-"+suffix, autonomyTurnSource)
	al.maybeScheduleAutonomyRound(context.Background(), oldAgent, ts, turnResult{status: TurnEndStatusCompleted})
	if !al.hasPendingAutonomyRound(sessionKey) {
		t.Fatal("expected a pending autonomy round before reload")
	}

	oldManager := al.mcp.getManager()
	if err := al.ReloadProviderAndConfig(context.Background(), provider, cfg); err != nil {
		t.Fatalf("ReloadProviderAndConfig: %v", err)
	}
	if current := al.GetRegistry().GetDefaultAgent(); current == nil || current == oldAgent {
		t.Fatal("reload did not replace the agent instance")
	}
	// 旧 registry 无租约：热重载后旧 MCP manager 应被关闭。
	if !waitForCondition(t, 3*time.Second, func() bool { return oldManager.Status().Closed }) {
		t.Fatal("old MCP manager was not closed after reload")
	}
	return sessionKey
}

// TestAutonomyRoundAfterReloadUsesCurrentAgentAndMCPManager 复现 R-09：
// 轮次已调度（旧实现闭包捕获旧 agent）→ 热重载关闭旧 MCP manager → 轮次触发并调用
// MCP 工具。修复前工具结果为 “manager is closed”；修复后应使用新 registry 的 agent
// 与新 manager。
func TestAutonomyRoundAfterReloadUsesCurrentAgentAndMCPManager(t *testing.T) {
	mcpServer := newAutonomyMCPServer(t)
	cfg := newAutonomyReloadConfig(t, mcpServer.URL)
	provider := &scriptedAutonomyProvider{steps: []autonomyLLMStep{
		{toolCalls: []providers.ToolCall{autonomyToolCall("mcp_team_ping")}},
		{content: "已完成核验"},
	}}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), provider)
	t.Cleanup(func() {
		al.cancelAllAutonomyRounds(AutonomyRoundReasonUserStop)
		al.Close()
	})

	if err := al.ensureMCPInitialized(context.Background()); err != nil {
		t.Fatalf("ensureMCPInitialized: %v", err)
	}
	sessionKey := scheduleAutonomyRoundBeforeReload(t, al, cfg, provider, "reload-round")

	waitUntil(t, 5*time.Second, "autonomy round to finish the MCP tool call", func() bool {
		return provider.callCount() >= 2
	})
	toolResult := toolResultText(provider.callMessages(1))
	if strings.Contains(toolResult, "manager is closed") {
		t.Fatalf("autonomy round used the closed MCP manager; tool result = %q", toolResult)
	}
	if !strings.Contains(toolResult, "mcp-pong") {
		t.Fatalf("tool result = %q, want a successful call on the current MCP manager", toolResult)
	}
	waitAutonomyTaskTerminal(t, al, sessionKey)
}

// TestAutonomyRoundAfterReloadUsesCurrentResourceTools 验证热重载后
// list_mcp_resources 同样走当前 manager，而不是旧 manager 的空 server 列表
// （修复前误报“当前没有已连接的 MCP server”）。
func TestAutonomyRoundAfterReloadUsesCurrentResourceTools(t *testing.T) {
	mcpServer := newAutonomyMCPServer(t)
	cfg := newAutonomyReloadConfig(t, mcpServer.URL)
	provider := &scriptedAutonomyProvider{steps: []autonomyLLMStep{
		{toolCalls: []providers.ToolCall{autonomyToolCall("list_mcp_resources")}},
		{content: "已读取资源"},
	}}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), provider)
	t.Cleanup(func() {
		al.cancelAllAutonomyRounds(AutonomyRoundReasonUserStop)
		al.Close()
	})

	if err := al.ensureMCPInitialized(context.Background()); err != nil {
		t.Fatalf("ensureMCPInitialized: %v", err)
	}
	sessionKey := scheduleAutonomyRoundBeforeReload(t, al, cfg, provider, "reload-resources")

	waitUntil(t, 5*time.Second, "autonomy round to call list_mcp_resources", func() bool {
		return provider.callCount() >= 2
	})
	toolResult := toolResultText(provider.callMessages(1))
	if strings.Contains(toolResult, "没有已连接的 MCP server") || strings.Contains(toolResult, "manager is closed") {
		t.Fatalf("list_mcp_resources used the retired manager; tool result = %q", toolResult)
	}
	if !strings.Contains(toolResult, "mem://doc.txt") {
		t.Fatalf("tool result = %q, want resources from the current MCP manager", toolResult)
	}
	waitAutonomyTaskTerminal(t, al, sessionKey)
}

// waitAutonomyTaskTerminal 等待任务被无进展守卫终止并释放会话槽位。后续轮次
// 的脚本响应不再产生进展，因此任务必然到达终态；在此之前结束测试会让仍在
// 运行的轮次与 t.TempDir 的清理竞争。
func waitAutonomyTaskTerminal(t *testing.T, al *AgentLoop, sessionKey string) {
	t.Helper()
	agent := al.GetRegistry().GetDefaultAgent()
	if agent == nil {
		t.Fatal("expected a default agent while waiting for the task to finish")
	}
	store, ok := agent.Sessions.(taskstate.Store)
	if !ok {
		t.Fatal("default agent session store does not implement taskstate.Store")
	}
	waitUntil(t, 5*time.Second, "task to reach a terminal state", func() bool {
		state, ok := store.GetTaskState(sessionKey)
		return ok && state.Phase != taskstate.PhaseActive
	})
	waitUntil(t, 5*time.Second, "session slot to be released", func() bool {
		return al.getActiveTurnState(sessionKey) == nil && !al.hasPendingAutonomyRound(sessionKey)
	})
}

// TestAutonomyRoundSkipsWhenAgentMissingAfterReload 覆盖不可解析的情形：
// 热重载后当前配置中不再有该 agent，轮次不得退回旧实例（其资源已关闭），
// 而是以 agent-unavailable 结束并发出事件，且不消耗 LLM 调用。
func TestAutonomyRoundSkipsWhenAgentMissingAfterReload(t *testing.T) {
	cfg := newAutonomyReloadConfig(t, "http://127.0.0.1:1/mcp")
	cfg.Tools = config.ToolsConfig{}
	cfg.Agents.List = []config.AgentConfig{{ID: "sre", Default: true}}

	provider := &scriptedAutonomyProvider{steps: []autonomyLLMStep{{content: "不应被调用"}}}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), provider)
	t.Cleanup(func() {
		al.cancelAllAutonomyRounds(AutonomyRoundReasonUserStop)
		al.Close()
	})

	agent, ok := al.GetRegistry().GetAgent("sre")
	if !ok || agent == nil {
		t.Fatal("expected agent sre before reload")
	}
	store, ok := agent.Sessions.(taskstate.Store)
	if !ok {
		t.Fatal("session store does not implement taskstate.Store")
	}
	sessionKey := autonomySessionKey(agent, "missing-agent")
	seedAutonomyState(t, store, sessionKey, newAutonomyState(t, "重载后 agent 被移除", 3))
	events, stop := subscribeAutonomyEvents(t, al)
	defer stop()

	ts := autonomyTurnState(al, agent, sessionKey, "pico", "chat-missing", autonomyTurnSource)
	al.maybeScheduleAutonomyRound(context.Background(), agent, ts, turnResult{status: TurnEndStatusCompleted})
	if !al.hasPendingAutonomyRound(sessionKey) {
		t.Fatal("expected a pending autonomy round before reload")
	}

	// 重载为不含 sre 的配置：旧 registry/会话存储随之关闭。
	reloaded := *cfg
	reloaded.Agents.List = []config.AgentConfig{{ID: "other", Default: true}}
	reloaded.Agents.Defaults.Workspace = t.TempDir()
	if err := al.ReloadProviderAndConfig(context.Background(), provider, &reloaded); err != nil {
		t.Fatalf("ReloadProviderAndConfig: %v", err)
	}

	sawUnavailable := false
	for !sawUnavailable {
		payload, ok := receiveAutonomyEvent(t, events, 5*time.Second)
		if !ok {
			t.Fatal("expected an ended autonomy round with reason agent-unavailable")
		}
		if payload.Phase == AutonomyRoundPhaseEnded && payload.Reason == AutonomyRoundReasonAgentUnavailable {
			sawUnavailable = true
		}
	}
	if al.getActiveTurnState(sessionKey) != nil {
		t.Fatal("session slot must be released after the skipped round")
	}
	if al.hasPendingAutonomyRound(sessionKey) {
		t.Fatal("skipped round must not leave a pending slot behind")
	}
	if got := provider.callCount(); got != 0 {
		t.Fatalf("provider calls = %d, want 0 for a round without a resolvable agent", got)
	}
}
