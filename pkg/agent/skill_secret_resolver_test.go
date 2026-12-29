package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/mcp"
	"github.com/rlds/chagent/pkg/tools"
)

// stubSkillSecretCall 描述一次 CallTool 的预设返回。
type stubSkillSecretCall struct {
	result *sdkmcp.CallToolResult
	err    error
	// blockUntilDone 为 true 时阻塞到 ctx 结束并返回 ctx 错误，模拟真实的调用超时。
	blockUntilDone bool
}

type stubSkillSecretCaller struct {
	servers     map[string]*mcp.ServerConnection
	result      *sdkmcp.CallToolResult
	err         error
	server      string
	tool        string
	args        map[string]any
	hasDeadline bool
	// script 按调用顺序给出返回；用尽后回退到 result/err。
	script []stubSkillSecretCall
	calls  int
	// remaining 记录每次调用时 ctx 的剩余时长，用于校验预算切分。
	remaining []time.Duration
}

func (s *stubSkillSecretCaller) CallTool(
	ctx context.Context,
	serverName, toolName string,
	arguments map[string]any,
) (*sdkmcp.CallToolResult, error) {
	s.calls++
	s.server = serverName
	s.tool = toolName
	s.args = arguments
	var deadline time.Time
	deadline, s.hasDeadline = ctx.Deadline()
	if s.hasDeadline {
		s.remaining = append(s.remaining, time.Until(deadline))
	}
	if s.calls <= len(s.script) {
		step := s.script[s.calls-1]
		if step.blockUntilDone {
			<-ctx.Done()
			return nil, fmt.Errorf("failed to call tool: %w", ctx.Err())
		}
		return step.result, step.err
	}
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

// secretResolveOKResult 构造一次成功的 resolve_secrets 文本结果。
func secretResolveOKResult(secrets string) *sdkmcp.CallToolResult {
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: `{"secrets":` + secrets + `}`}},
	}
}

// useSecretRetryBackoff 在测试内缩短重试退避，避免单测真实等待 500ms。
func useSecretRetryBackoff(t *testing.T, backoff time.Duration) {
	t.Helper()
	old := skillSecretRetryBackoff
	skillSecretRetryBackoff = backoff
	t.Cleanup(func() { skillSecretRetryBackoff = old })
}

func TestResolveSkillSecretsViaMCP(t *testing.T) {
	caller := &stubSkillSecretCaller{
		servers: map[string]*mcp.ServerConnection{
			"skillruntime": skillMCPConnection("preflight_secrets", "resolve_secrets", "record_execution"),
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
	require.Equal(t, "skillruntime", caller.server)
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

func TestSelectSecretResolverServer_PrefersSkillRuntimeWithCommonMCPFallback(t *testing.T) {
	t.Run("同时存在时优先 skillruntime", func(t *testing.T) {
		caller := &stubSkillSecretCaller{
			servers: map[string]*mcp.ServerConnection{
				"commonMCP":    skillMCPConnection("resolve_secrets"),
				"skillruntime": skillMCPConnection("resolve_secrets"),
			},
		}
		selected, err := selectSecretResolverServer(caller)
		require.NoError(t, err)
		require.Equal(t, "skillruntime", selected)
	})

	t.Run("仅旧 commonMCP 时兼容回退", func(t *testing.T) {
		caller := &stubSkillSecretCaller{
			servers: map[string]*mcp.ServerConnection{
				"commonMCP": skillMCPConnection("resolve_secrets"),
			},
		}
		selected, err := selectSecretResolverServer(caller)
		require.NoError(t, err)
		require.Equal(t, "commonMCP", selected)
	})

	t.Run("skillruntime 无 resolve_secrets 时回退到可用连接", func(t *testing.T) {
		caller := &stubSkillSecretCaller{
			servers: map[string]*mcp.ServerConnection{
				"skillruntime": skillMCPConnection("record_execution"),
				"commonMCP":    skillMCPConnection("resolve_secrets"),
			},
		}
		selected, err := selectSecretResolverServer(caller)
		require.NoError(t, err)
		require.Equal(t, "commonMCP", selected)
	})
}

func TestResolveSkillSecretsViaMCP_Errors(t *testing.T) {
	t.Run("无可用服务器", func(t *testing.T) {
		caller := &stubSkillSecretCaller{}
		_, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{SkillName: "x"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "skillruntime")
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

// TestResolveSkillSecretsViaMCP_RetryTimeoutThenSuccess 首次超时、第二次成功 → 返回成功。
func TestResolveSkillSecretsViaMCP_RetryTimeoutThenSuccess(t *testing.T) {
	useSecretRetryBackoff(t, time.Millisecond)
	caller := &stubSkillSecretCaller{
		servers: map[string]*mcp.ServerConnection{"commonMCP": skillMCPConnection("resolve_secrets")},
		script: []stubSkillSecretCall{
			{err: fmt.Errorf("failed to call tool: %w", context.DeadlineExceeded)},
			{result: secretResolveOKResult(`{"DEMO_TOKEN":"demo-value"}`)},
		},
	}
	secrets, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{
		SkillName: "x", Scopes: []string{"skill:x"},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"DEMO_TOKEN": "demo-value"}, secrets)
	require.Equal(t, 2, caller.calls, "首次超时后应重试一次")
}

// TestResolveSkillSecretsViaMCP_RetryGatewayThenSuccess 首次网关 5xx、第二次成功 → 返回成功。
func TestResolveSkillSecretsViaMCP_RetryGatewayThenSuccess(t *testing.T) {
	cases := map[string]string{
		"rejected by transport": "failed to call tool: rejected by transport: upstream connect error",
		"Bad Gateway":           "failed to call tool: http error: non-2xx status code 502: Bad Gateway",
		"503":                   "failed to call tool: http error: non-2xx status code 503",
		"504 Gateway Timeout":   "failed to call tool: http error: 504 Gateway Timeout",
		"Service Unavailable":   "failed to call tool: 503 Service Unavailable",
	}
	for name, firstErr := range cases {
		t.Run(name, func(t *testing.T) {
			useSecretRetryBackoff(t, time.Millisecond)
			caller := &stubSkillSecretCaller{
				servers: map[string]*mcp.ServerConnection{"commonMCP": skillMCPConnection("resolve_secrets")},
				script: []stubSkillSecretCall{
					{err: errors.New(firstErr)},
					{result: secretResolveOKResult(`{"DEMO_TOKEN":"demo-value"}`)},
				},
			}
			secrets, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{
				SkillName: "x", Scopes: []string{"skill:x"},
			})
			require.NoError(t, err)
			require.Equal(t, map[string]string{"DEMO_TOKEN": "demo-value"}, secrets)
			require.Equal(t, 2, caller.calls, "首次网关错误后应重试一次")
		})
	}
}

// TestResolveSkillSecretsViaMCP_RetryServerTimeoutResultThenSuccess 服务端以 IsError 返回的超时同样重试一次。
func TestResolveSkillSecretsViaMCP_RetryServerTimeoutResultThenSuccess(t *testing.T) {
	useSecretRetryBackoff(t, time.Millisecond)
	caller := &stubSkillSecretCaller{
		servers: map[string]*mcp.ServerConnection{"commonMCP": skillMCPConnection("resolve_secrets")},
		script: []stubSkillSecretCall{
			{result: &sdkmcp.CallToolResult{
				IsError: true,
				Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "context deadline exceeded"}},
			}},
			{result: secretResolveOKResult(`{"DEMO_TOKEN":"demo-value"}`)},
		},
	}
	secrets, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{
		SkillName: "x", Scopes: []string{"skill:x"},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"DEMO_TOKEN": "demo-value"}, secrets)
	require.Equal(t, 2, caller.calls)
}

// TestResolveSkillSecretsViaMCP_RetryExhausted 两次均失败 → 返回带重试次数与错误类型的清晰错误。
func TestResolveSkillSecretsViaMCP_RetryExhausted(t *testing.T) {
	cases := map[string]struct {
		first, second, wantType string
	}{
		"两次超时": {
			first:    "failed to call tool: context deadline exceeded",
			second:   "failed to call tool: context deadline exceeded",
			wantType: secretResolveErrTypeTimeout,
		},
		"超时后网关错误": {
			first:    "failed to call tool: context deadline exceeded",
			second:   "failed to call tool: rejected by transport: 502 Bad Gateway",
			wantType: secretResolveErrTypeGateway,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			useSecretRetryBackoff(t, time.Millisecond)
			caller := &stubSkillSecretCaller{
				servers: map[string]*mcp.ServerConnection{"commonMCP": skillMCPConnection("resolve_secrets")},
				script: []stubSkillSecretCall{
					{err: errors.New(tc.first)},
					{err: errors.New(tc.second)},
				},
			}
			_, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{
				SkillName: "x", Scopes: []string{"skill:x"},
			})
			require.Error(t, err)
			require.Equal(t, 2, caller.calls, "最多尝试两次")
			require.Contains(t, err.Error(), "已重试 1 次")
			require.Contains(t, err.Error(), "错误类型："+tc.wantType)
			require.Contains(t, err.Error(), tc.second, "错误应保留最后一次的原始错误")
		})
	}
}

// TestResolveSkillSecretsViaMCP_NoRetryForNonRetryableErrors 不可重试的错误只调用一次，且保持原错误形态。
func TestResolveSkillSecretsViaMCP_NoRetryForNonRetryableErrors(t *testing.T) {
	useSecretRetryBackoff(t, time.Millisecond)
	newCaller := func(first stubSkillSecretCall) *stubSkillSecretCaller {
		return &stubSkillSecretCaller{
			servers: map[string]*mcp.ServerConnection{"commonMCP": skillMCPConnection("resolve_secrets")},
			script:  []stubSkillSecretCall{first, {result: secretResolveOKResult(`{"DEMO_TOKEN":"demo-value"}`)}},
		}
	}

	t.Run("连接关闭", func(t *testing.T) {
		caller := newCaller(stubSkillSecretCall{err: errors.New("connection closed")})
		_, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{SkillName: "x"})
		require.Error(t, err)
		require.Equal(t, 1, caller.calls)
		require.Equal(t, "调用密钥服务失败：connection closed", err.Error())
	})

	t.Run("服务端业务错误", func(t *testing.T) {
		caller := newCaller(stubSkillSecretCall{result: &sdkmcp.CallToolResult{
			IsError: true,
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "缺少 A-user_id 请求头"}},
		}})
		_, err := resolveSkillSecretsViaMCP(context.Background(), caller, tools.SkillSecretRequest{SkillName: "x"})
		require.Error(t, err)
		require.Equal(t, 1, caller.calls)
		require.Contains(t, err.Error(), "缺少 A-user_id 请求头")
		require.NotContains(t, err.Error(), "已重试")
	})

	t.Run("上层取消", func(t *testing.T) {
		caller := newCaller(stubSkillSecretCall{err: fmt.Errorf("failed to call tool: %w", context.Canceled)})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := resolveSkillSecretsViaMCP(ctx, caller, tools.SkillSecretRequest{SkillName: "x"})
		require.Error(t, err)
		require.Equal(t, 1, caller.calls)
		require.ErrorIs(t, err, context.Canceled)
		require.NotContains(t, err.Error(), "已重试")
	})
}

// TestResolveSkillSecretsViaMCP_RetryStaysWithinParentBudget 真实阻塞超时后重试：
// 首次只使用约一半预算，总耗时不突破上层 ctx 的上限。
func TestResolveSkillSecretsViaMCP_RetryStaysWithinParentBudget(t *testing.T) {
	const (
		backoff      = 20 * time.Millisecond
		parentBudget = 600 * time.Millisecond
	)
	useSecretRetryBackoff(t, backoff)
	caller := &stubSkillSecretCaller{
		servers: map[string]*mcp.ServerConnection{"commonMCP": skillMCPConnection("resolve_secrets")},
		script: []stubSkillSecretCall{
			{blockUntilDone: true}, // 首次阻塞到单次尝试上限，模拟真实超时
			{result: secretResolveOKResult(`{"DEMO_TOKEN":"demo-value"}`)},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), parentBudget)
	defer cancel()
	start := time.Now()
	secrets, err := resolveSkillSecretsViaMCP(ctx, caller, tools.SkillSecretRequest{
		SkillName: "x", Scopes: []string{"skill:x"},
	})
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"DEMO_TOKEN": "demo-value"}, secrets)
	require.Equal(t, 2, caller.calls)
	require.Len(t, caller.remaining, 2)
	wantFirst := (parentBudget - backoff) / 2
	require.InDelta(t, wantFirst.Milliseconds(), caller.remaining[0].Milliseconds(), 50,
		"首次尝试应只使用约一半预算，为重试预留时间")
	require.Greater(t, caller.remaining[1], time.Duration(0), "重试时应仍有剩余预算")
	require.Less(t, elapsed, parentBudget, "总耗时不应突破上层预算")
}

// TestSecretResolveAttemptBudget 单次尝试预算应为重试预留时间，且不超过总预算。
func TestSecretResolveAttemptBudget(t *testing.T) {
	useSecretRetryBackoff(t, 500*time.Millisecond)

	require.Equal(t, (30*time.Second-500*time.Millisecond)/2,
		secretResolveAttemptBudget(context.Background()), "无上层 deadline 时按 30s 总预算对半切分")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	budget := secretResolveAttemptBudget(ctx)
	require.LessOrEqual(t, budget, (10*time.Second-500*time.Millisecond)/2, "单次预算不超过总预算的一半")
	require.Greater(t, budget, 4*time.Second)

	tightCtx, tightCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer tightCancel()
	tight := secretResolveAttemptBudget(tightCtx)
	require.LessOrEqual(t, tight, 200*time.Millisecond)
	require.Greater(t, tight, 150*time.Millisecond, "预算不足以重试时全部留给首次尝试")
}

// TestClassifySecretResolveError 错误归类覆盖 ctx 超时/取消、网关 5xx 文本及不应误判的情况。
func TestClassifySecretResolveError(t *testing.T) {
	cases := map[string]struct {
		err  error
		text string
		want string
	}{
		"ctx 超时":                {err: fmt.Errorf("failed to call tool: %w", context.DeadlineExceeded), want: secretResolveErrTypeTimeout},
		"ctx 取消":                {err: context.Canceled, want: secretResolveErrTypeCanceled},
		"rejected by transport": {text: "failed to call tool: rejected by transport: 502", want: secretResolveErrTypeGateway},
		"Bad Gateway":           {text: "Bad Gateway", want: secretResolveErrTypeGateway},
		"503":                   {text: "http error: non-2xx status code 503", want: secretResolveErrTypeGateway},
		"504 Gateway Timeout":   {text: "504 Gateway Timeout", want: secretResolveErrTypeGateway},
		"超时文本":                  {text: "Lock wait timeout exceeded", want: secretResolveErrTypeTimeout},
		"业务错误":                  {text: "缺少 A-user_id 请求头", want: secretResolveErrTypeOther},
		"长数字不误判":                {text: "request id 5021 not found", want: secretResolveErrTypeOther},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := tc.err
			if err == nil {
				err = errors.New(tc.text)
			}
			require.Equal(t, tc.want, classifySecretResolveError(err))
		})
	}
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
		"skillruntime": {Enabled: true, Type: "http", URL: httpServer.URL},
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

// TestExecSkillSecrets_AgentRealMCPRetryAfterTimeout 使用真实 MCP HTTP 连接验证重试链路：
// 服务端首次调用阻塞到客户端超时，客户端按 context deadline exceeded 归类并重试一次后成功。
func TestExecSkillSecrets_AgentRealMCPRetryAfterTimeout(t *testing.T) {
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
`
	script := `#!/bin/sh
set -eu
[ "${DEMO_AUTH_TOKEN:-}" = "real-mcp-dummy-value" ] || { echo missing-token; exit 9; }
printf 'got=%s\n' "$DEMO_AUTH_TOKEN"
`
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "skill.manifest.yaml"), []byte(manifest), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "scripts", "check.sh"), []byte(script), 0o755))

	var calls int32
	mcpServer := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "secret-retry-test-mcp", Version: "1.0.0"}, nil)
	sdkmcp.AddTool(mcpServer, &sdkmcp.Tool{
		Name: "resolve_secrets", Description: "测试用真实 MCP 密钥解析工具（首次阻塞）",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args map[string]any) (*sdkmcp.CallToolResult, any, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			// 首次调用：等待客户端放弃（请求 ctx 结束），最多等 3s 兜底避免拖住测试服务端关闭。
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
				return nil, nil, errors.New("测试服务端等待客户端超时失败")
			}
			return nil, nil, ctx.Err()
		}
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

	execValue, ok := al.GetRegistry().GetDefaultAgent().Tools.Get("exec")
	require.True(t, ok)
	execTool, ok := execValue.(*tools.ExecTool)
	require.True(t, ok)

	// 单次尝试约 (1500ms - 20ms) / 2，首次超时后仍有足够预算完成重试。
	useSecretRetryBackoff(t, 20*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	result := execTool.Execute(ctx, map[string]any{
		"program": "sh",
		"args":    []any{"scripts/check.sh"},
		"cwd":     "skills/cost-center",
	})
	require.NotNil(t, result)
	require.False(t, result.IsError, "首次超时后重试应成功：%s", result.ForLLM)
	require.Contains(t, result.ForLLM, "got=[已脱敏]")
	require.NotContains(t, result.ForLLM, "real-mcp-dummy-value")
	require.Equal(t, int32(2), atomic.LoadInt32(&calls), "真实链路应恰好调用两次")
}
