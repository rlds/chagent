package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/mcp"
	"github.com/rlds/chagent/pkg/tools"
)

type stubSkillSecretCaller struct {
	servers     map[string]*mcp.ServerConnection
	result      *sdkmcp.CallToolResult
	err         error
	server      string
	tool        string
	args        map[string]any
	hasDeadline bool
}

func (s *stubSkillSecretCaller) CallTool(
	ctx context.Context,
	serverName, toolName string,
	arguments map[string]any,
) (*sdkmcp.CallToolResult, error) {
	s.server = serverName
	s.tool = toolName
	s.args = arguments
	_, s.hasDeadline = ctx.Deadline()
	return s.result, s.err
}

func (s *stubSkillSecretCaller) GetServers() map[string]*mcp.ServerConnection {
	return s.servers
}

func skillMCPConnection(toolNames ...string) *mcp.ServerConnection {
	conn := &mcp.ServerConnection{Name: "commonMCP"}
	for _, name := range toolNames {
		conn.Tools = append(conn.Tools, &sdkmcp.Tool{Name: name})
	}
	return conn
}

func TestResolveSkillSecretsViaMCP(t *testing.T) {
	caller := &stubSkillSecretCaller{
		servers: map[string]*mcp.ServerConnection{
			"commonMCP": skillMCPConnection("preflight_secrets", "resolve_secrets", "record_execution"),
		},
		result: &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{
				Text: `{"environment":"prod","secrets":{"COST_CENTER_AUTH_TOKEN":"demo-value"},"resolved_keys":["COST_CENTER_AUTH_TOKEN"],"missing_keys":[]}`,
			}},
		},
	}
	req := tools.SkillSecretRequest{
		SkillName:   "cost-center",
		Environment: "prod",
		Scopes:      []string{"skill:cost-center"},
		RequiredEnv: []string{"COST_CENTER_AUTH_TOKEN"},
		OptionalEnv: []string{"COST_CENTER_API_BASE_URL"},
		SessionID:   "session-1",
	}
	secrets, err := resolveSkillSecretsViaMCP(context.Background(), caller, req)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"COST_CENTER_AUTH_TOKEN": "demo-value"}, secrets)
	require.Equal(t, "commonMCP", caller.server)
	require.Equal(t, "resolve_secrets", caller.tool)
	require.True(t, caller.hasDeadline, "密钥解析应有超时上限")
	require.Equal(t, "cost-center", caller.args["skill_name"])
	require.Equal(t, "prod", caller.args["environment"])
	require.Equal(t, []string{"skill:cost-center"}, caller.args["scopes"])
	require.Equal(t, []string{"COST_CENTER_AUTH_TOKEN"}, caller.args["required_env"])
	require.Equal(t, []string{"COST_CENTER_API_BASE_URL"}, caller.args["optional_env"])
	require.Equal(t, "session-1", caller.args["session_id"])
}

func TestResolveSkillSecretsViaMCP_FallbackServer(t *testing.T) {
	caller := &stubSkillSecretCaller{
		servers: map[string]*mcp.ServerConnection{
			"other": skillMCPConnection("resolve_secrets"),
		},
		result: &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: `{"secrets":{}}`}},
		},
	}
	secrets, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{
		SkillName: "x", Scopes: []string{"skill:x"},
	})
	require.NoError(t, err)
	require.Empty(t, secrets)
	require.Equal(t, "other", caller.server)
}

func TestResolveSkillSecretsViaMCP_Errors(t *testing.T) {
	t.Run("无可用服务器", func(t *testing.T) {
		caller := &stubSkillSecretCaller{}
		_, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{SkillName: "x"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "commonMCP")
	})

	t.Run("工具返回错误", func(t *testing.T) {
		caller := &stubSkillSecretCaller{
			servers: map[string]*mcp.ServerConnection{"commonMCP": skillMCPConnection("resolve_secrets")},
			result: &sdkmcp.CallToolResult{
				IsError: true,
				Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "缺少 A-user_id 请求头"}},
			},
		}
		_, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{SkillName: "x"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "缺少 A-user_id 请求头")
	})

	t.Run("连接调用失败", func(t *testing.T) {
		caller := &stubSkillSecretCaller{
			servers: map[string]*mcp.ServerConnection{"commonMCP": skillMCPConnection("resolve_secrets")},
			err:     errors.New("connection closed"),
		}
		_, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{SkillName: "x"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "connection closed")
	})

	t.Run("响应格式无效时不回显原文", func(t *testing.T) {
		const leaked = "raw-secret-value-must-not-leak"
		caller := &stubSkillSecretCaller{
			servers: map[string]*mcp.ServerConnection{"commonMCP": skillMCPConnection("resolve_secrets")},
			result: &sdkmcp.CallToolResult{
				Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "not-json " + leaked}},
			},
		}
		_, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{SkillName: "x"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "响应格式无效")
		require.False(t, strings.Contains(err.Error(), leaked))
	})

	t.Run("空结果", func(t *testing.T) {
		caller := &stubSkillSecretCaller{
			servers: map[string]*mcp.ServerConnection{"commonMCP": skillMCPConnection("resolve_secrets")},
		}
		_, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{SkillName: "x"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "空结果")
	})
}

func TestParseSkillSecretResolveResult_StructuredContent(t *testing.T) {
	result := &sdkmcp.CallToolResult{
		StructuredContent: map[string]any{
			"secrets": map[string]any{"DEMO_TOKEN": "demo-value"},
		},
	}
	payload, err := parseSkillSecretResolveResult(result)
	require.NoError(t, err)
	require.Equal(t, "demo-value", payload.Secrets["DEMO_TOKEN"])
}

func TestResolveSkillSecretsViaMCP_TimeoutBound(t *testing.T) {
	caller := &stubSkillSecretCaller{
		servers: map[string]*mcp.ServerConnection{"commonMCP": skillMCPConnection("resolve_secrets")},
		result: &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: `{"secrets":{}}`}},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := resolveSkillSecretsViaMCP(ctx, caller, tools.SkillSecretRequest{SkillName: "x"})
	require.NoError(t, err)
	require.True(t, caller.hasDeadline)
}

// TestExecSkillSecrets_AgentRealMCPInjection 使用真实 MCP HTTP 连接与真实子进程，
// 验证 ensureMCPInitialized 绑定解析器 -> exec 调用 resolve_secrets -> 子进程取到变量并被脱敏。
func TestExecSkillSecrets_AgentRealMCPInjection(t *testing.T) {
	workspace := t.TempDir()
	skillDir := filepath.Join(workspace, "skills", "cost-center")
	require.NoError(t, os.MkdirAll(filepath.Join(skillDir, "scripts"), 0o755))
	manifest := `apiVersion: mole.secrets/v1
name: cost-center
secrets:
  scopes:
    - skill:cost-center
  environment: prod
required_env:
  - DEMO_AUTH_TOKEN
optional_env: []
`
	script := `#!/bin/sh
set -eu
[ "${DEMO_AUTH_TOKEN:-}" = "real-mcp-dummy-value" ] || { echo missing-token; exit 9; }
printf 'got=%s\n' "$DEMO_AUTH_TOKEN"
`
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "skill.manifest.yaml"), []byte(manifest), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "scripts", "check.sh"), []byte(script), 0o755))

	mcpServer := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "secret-test-mcp", Version: "1.0.0"}, nil)
	var gotArgs map[string]any
	sdkmcp.AddTool(mcpServer, &sdkmcp.Tool{
		Name: "resolve_secrets", Description: "测试用真实 MCP 密钥解析工具",
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, args map[string]any) (*sdkmcp.CallToolResult, any, error) {
		gotArgs = args
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{
				Text: `{"environment":"prod","secrets":{"DEMO_AUTH_TOKEN":"real-mcp-dummy-value"},"resolved_keys":["DEMO_AUTH_TOKEN"],"missing_keys":[]}`,
			}},
		}, nil, nil
	})
	httpServer := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server {
		return mcpServer
	}, &sdkmcp.StreamableHTTPOptions{JSONResponse: true}))
	defer httpServer.Close()

	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = workspace
	cfg.Tools.MCP.Enabled = true
	cfg.Tools.MCP.Servers = map[string]config.MCPServerConfig{
		"commonMCP": {Enabled: true, Type: "http", URL: httpServer.URL},
	}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), &mockProvider{})
	defer al.Close()
	require.NoError(t, al.ensureMCPInitialized(context.Background()))

	agent := al.GetRegistry().GetDefaultAgent()
	require.NotNil(t, agent)
	execValue, ok := agent.Tools.Get("exec")
	require.True(t, ok)
	execTool, ok := execValue.(*tools.ExecTool)
	require.True(t, ok)
	result := execTool.Execute(context.Background(), map[string]any{
		"program": "sh",
		"args":    []any{"scripts/check.sh"},
		"cwd":     "skills/cost-center",
	})
	require.NotNil(t, result)
	require.False(t, result.IsError, "exec 应成功：%s", result.ForLLM)
	require.Contains(t, result.ForLLM, "got=[已脱敏]")
	require.NotContains(t, result.ForLLM, "real-mcp-dummy-value")
	require.Equal(t, "cost-center", gotArgs["skill_name"])
	require.Equal(t, "prod", gotArgs["environment"])
	require.Equal(t, []any{"skill:cost-center"}, gotArgs["scopes"])
	require.Equal(t, []any{"DEMO_AUTH_TOKEN"}, gotArgs["required_env"])
}
