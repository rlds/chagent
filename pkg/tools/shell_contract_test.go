package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestExecArgsSchema_BackgroundPTYAreBoolean 锁定 exec 的 background/pty
// schema 类型为 boolean，并验证校验层容忍 BeforeTool hook 改写产生的
// "true"/"false" 字符串（工具执行侧 getBoolArg 保持同样的字符串兼容）。
func TestExecArgsSchema_BackgroundPTYAreBoolean(t *testing.T) {
	tool, err := NewExecTool(t.TempDir(), false)
	require.NoError(t, err)

	params := tool.Parameters()
	props, ok := params["properties"].(map[string]any)
	require.True(t, ok, "parameters must declare properties")
	for _, name := range []string{"background", "pty"} {
		prop, ok := props[name].(map[string]any)
		require.True(t, ok, "%s property must exist", name)
		require.Equal(t, "boolean", prop["type"], "%s must be a boolean property", name)
	}

	valid := []map[string]any{
		{"action": "run", "command": "echo ok", "background": true, "pty": false},
		{"action": "run", "command": "echo ok", "background": "true", "pty": "false"},
	}
	for _, args := range valid {
		require.NoError(t, validateToolArgs(tool.Parameters(), args), "args %v should validate", args)
	}

	err = validateToolArgs(tool.Parameters(), map[string]any{
		"action": "run", "command": "echo ok", "background": "yes",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "expected boolean")
}

// TestExecBackground_BoolAndStringBothExecute 验证 bool 与 "true" 字符串两种
// background 写法都能通过校验并实际进入后台执行路径。
func TestExecBackground_BoolAndStringBothExecute(t *testing.T) {
	for _, background := range []any{true, "true"} {
		t.Run(execArgCaseName(background), func(t *testing.T) {
			tool, err := NewExecTool(t.TempDir(), false)
			require.NoError(t, err)

			sm := NewSessionManager()
			t.Cleanup(sm.Stop)
			tool.sessionManager = sm

			ctx := WithToolContext(context.Background(), "cli", "test")
			args := map[string]any{
				"action":     "run",
				"command":    "sleep 5",
				"background": background,
			}
			require.NoError(t, validateToolArgs(tool.Parameters(), args))

			start := time.Now()
			result := tool.Execute(ctx, args)
			require.Less(t, time.Since(start), time.Second, "background run should return immediately")
			require.False(t, result.IsError, "background run failed: %s", result.ForLLM)
			require.Contains(t, result.ForLLM, "sessionId")
		})
	}
}

// TestExecTimeoutParameter_OverridesConfig 验证 timeout 参数（JSON 数字会解码为
// float64）覆盖配置的超时：timeout:1 对 sleep 5 约 1 秒超时。
func TestExecTimeoutParameter_OverridesConfig(t *testing.T) {
	tool, err := NewExecTool(t.TempDir(), false)
	require.NoError(t, err)
	tool.SetTimeout(30 * time.Second) // 配置值应被参数覆盖

	start := time.Now()
	result := tool.Execute(context.Background(), map[string]any{
		"action":  "run",
		"command": "sleep 5",
		"timeout": float64(1),
	})
	elapsed := time.Since(start)

	require.True(t, result.IsError, "expected timeout error, got: %s", result.ForLLM)
	require.Contains(t, result.ForLLM, "命令超时")
	require.GreaterOrEqual(t, elapsed, 900*time.Millisecond, "should not time out early")
	require.Less(t, elapsed, 4*time.Second, "should time out around 1s, got %v", elapsed)
}

// TestExecTimeoutParameter_ZeroDisablesTimeout 验证 timeout:0 表示不超时，
// 即使配置的超时很短。
func TestExecTimeoutParameter_ZeroDisablesTimeout(t *testing.T) {
	tool, err := NewExecTool(t.TempDir(), false)
	require.NoError(t, err)
	tool.SetTimeout(100 * time.Millisecond)

	start := time.Now()
	result := tool.Execute(context.Background(), map[string]any{
		"action":  "run",
		"command": "sleep 1; echo finished",
		"timeout": int(0), // 直接调用（非 JSON 解码）时的 int 形式
	})
	elapsed := time.Since(start)

	require.False(t, result.IsError, "timeout:0 must disable the timeout: %s", result.ForLLM)
	require.Contains(t, result.ForLLM, "finished")
	require.GreaterOrEqual(t, elapsed, 800*time.Millisecond, "command should run to completion")
}

// TestExecTimeoutParameter_AbsentUsesConfig 验证不传 timeout 时沿用配置超时。
func TestExecTimeoutParameter_AbsentUsesConfig(t *testing.T) {
	tool, err := NewExecTool(t.TempDir(), false)
	require.NoError(t, err)
	tool.SetTimeout(200 * time.Millisecond)

	start := time.Now()
	result := tool.Execute(context.Background(), map[string]any{
		"action":  "run",
		"command": "sleep 5",
	})

	require.True(t, result.IsError, "expected config timeout error, got: %s", result.ForLLM)
	require.Contains(t, result.ForLLM, "命令超时")
	require.Contains(t, result.ForLLM, "200ms", "timeout message should report the configured duration")
	require.Less(t, time.Since(start), 4*time.Second)
}

// TestExecTimeoutParameter_BackgroundUnaffected 验证 background 分支语义不变：
// background 命令立即返回 sessionId，不会被 timeout 参数拦截。
func TestExecTimeoutParameter_BackgroundUnaffected(t *testing.T) {
	tool, err := NewExecTool(t.TempDir(), false)
	require.NoError(t, err)

	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm

	ctx := WithToolContext(context.Background(), "cli", "test")
	start := time.Now()
	result := tool.Execute(ctx, map[string]any{
		"action":     "run",
		"command":    "sleep 5",
		"background": true,
		"timeout":    float64(1),
	})

	require.Less(t, time.Since(start), time.Second, "background run should return immediately")
	require.False(t, result.IsError, "background run failed: %s", result.ForLLM)
	require.Contains(t, result.ForLLM, "sessionId")
}

// TestExecTimeoutParameter_InvalidValuesRejected 验证非法 timeout 给出明确错误。
func TestExecTimeoutParameter_InvalidValuesRejected(t *testing.T) {
	tool, err := NewExecTool(t.TempDir(), false)
	require.NoError(t, err)

	err = validateToolArgs(tool.Parameters(), map[string]any{
		"action": "run", "command": "echo ok", "timeout": "five",
	})
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "expected integer"))

	// 负数在 schema 层（minimum:0）即被拒绝。
	err = validateToolArgs(tool.Parameters(), map[string]any{
		"action": "run", "command": "echo ok", "timeout": float64(-1),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "minimum")

	// 直接调用工具（绕过注册表校验）时也必须给出明确错误。
	result := tool.Execute(context.Background(), map[string]any{
		"action": "run", "command": "echo ok", "timeout": "five",
	})
	require.True(t, result.IsError)
	require.Contains(t, result.ForLLM, "timeout 参数必须是数字")
}

func execArgCaseName(v any) string {
	if s, ok := v.(string); ok {
		return "string_" + s
	}
	return "bool_true"
}
