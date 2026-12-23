package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// timeoutCaptureTool 记录实际收到的参数，验证通用超时参数不会泄漏给工具。
type timeoutCaptureTool struct {
	delay    time.Duration
	received map[string]any
	calls    int
}

func (t *timeoutCaptureTool) Name() string        { return "timeout_capture" }
func (t *timeoutCaptureTool) Description() string { return "测试用超时参数探针" }
func (t *timeoutCaptureTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"value": map[string]any{"type": "string", "description": "测试值"},
		},
	}
}
func (t *timeoutCaptureTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	t.calls++
	t.received = args
	select {
	case <-time.After(t.delay):
		return SilentResult("done")
	case <-ctx.Done():
		return ErrorResult("canceled by context").WithError(ctx.Err())
	}
}

func TestToolTimeoutParamExtendsDefaultTimeout(t *testing.T) {
	registry := NewToolRegistry()
	probe := &timeoutCaptureTool{delay: 150 * time.Millisecond}
	registry.Register(probe)
	registry.SetExecuteTimeout(50 * time.Millisecond)

	start := time.Now()
	result := registry.Execute(context.Background(), probe.Name(), map[string]any{
		ToolTimeoutParam: float64(1),
		"value":          "x",
	})
	elapsed := time.Since(start)
	if result == nil || result.IsError {
		t.Fatalf("显式设置更长超时后应执行成功，实际 %+v", result)
	}
	if elapsed < 120*time.Millisecond {
		t.Fatalf("执行耗时应超过默认 50ms，实际 %v", elapsed)
	}
	if _, leaked := probe.received[ToolTimeoutParam]; leaked {
		t.Fatalf("通用超时参数不应传给工具，实际参数 %+v", probe.received)
	}
	if probe.received["value"] != "x" {
		t.Fatalf("工具自身参数应原样保留，实际 %+v", probe.received)
	}
}

func TestToolTimeoutParamFeedbackWhenCustomTimeoutFires(t *testing.T) {
	registry := NewToolRegistry()
	probe := &timeoutCaptureTool{delay: 2500 * time.Millisecond}
	registry.Register(probe)
	registry.SetExecuteTimeout(50 * time.Millisecond)

	start := time.Now()
	result := registry.Execute(context.Background(), probe.Name(), map[string]any{
		ToolTimeoutParam: 1,
	})
	elapsed := time.Since(start)
	if result == nil || !result.IsError {
		t.Fatalf("显式超时到期应返回错误，实际 %+v", result)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("应按显式 1 秒预算截断，实际耗时 %v", elapsed)
	}
	for _, want := range []string{"超时", ToolTimeoutParam, "1-3600"} {
		if !strings.Contains(result.ForLLM, want) {
			t.Fatalf("超时反馈应包含 %q，实际 %q", want, result.ForLLM)
		}
	}
}

func TestToolTimeoutParamValidatesRangeAndType(t *testing.T) {
	registry := NewToolRegistry()
	probe := &timeoutCaptureTool{delay: time.Second}
	registry.Register(probe)
	registry.SetExecuteTimeout(50 * time.Millisecond)
	registry.SetMaxExecuteTimeout(2 * time.Second)

	for _, args := range []map[string]any{
		{ToolTimeoutParam: 3},
		{ToolTimeoutParam: float64(1.5)},
		{ToolTimeoutParam: "10"},
		{ToolTimeoutParam: 0},
		{ToolTimeoutParam: -1},
	} {
		result := registry.Execute(context.Background(), probe.Name(), args)
		if result == nil || !result.IsError {
			t.Fatalf("非法超时参数应被拒绝：%+v", args)
		}
		if !strings.Contains(result.ForLLM, ToolTimeoutParam) {
			t.Fatalf("错误应指明参数名：%q", result.ForLLM)
		}
	}
	if probe.calls != 0 {
		t.Fatalf("非法参数不应触发工具执行，实际调用 %d 次", probe.calls)
	}
}

func TestToolTimeoutParamDefaultTimeoutFeedbackAndUnchangedBehavior(t *testing.T) {
	registry := NewToolRegistry()
	probe := &timeoutCaptureTool{delay: time.Second}
	registry.Register(probe)
	registry.SetExecuteTimeout(50 * time.Millisecond)

	result := registry.Execute(context.Background(), probe.Name(), nil)
	if result == nil || !result.IsError {
		t.Fatalf("默认超时应返回错误，实际 %+v", result)
	}
	for _, want := range []string{"超时", ToolTimeoutParam, "系统默认上限"} {
		if !strings.Contains(result.ForLLM, want) {
			t.Fatalf("默认超时反馈应包含 %q，实际 %q", want, result.ForLLM)
		}
	}
}

func TestToolTimeoutParamDoesNotExpandToolSchemas(t *testing.T) {
	registry := NewToolRegistry()
	registry.SetExecuteTimeout(42 * time.Second)
	registry.SetMaxExecuteTimeout(600 * time.Second)
	probe := &timeoutCaptureTool{delay: time.Millisecond}
	registry.Register(probe)

	schema := probe.Parameters()
	params := schema["properties"].(map[string]any)
	if _, exists := params[ToolTimeoutParam]; exists {
		t.Fatalf("工具原始 schema 不应包含通用参数")
	}

	defs := registry.ToProviderDefs()
	if len(defs) != 1 {
		t.Fatalf("工具定义数量 = %d，期望 1", len(defs))
	}
	props, ok := defs[0].Function.Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("工具定义缺少 properties")
	}
	// 通用参数由系统提示统一说明，不写入每个工具定义，避免工具定义 token 预算膨胀。
	if _, injected := props[ToolTimeoutParam]; injected {
		t.Fatalf("不应把通用超时参数注入每个工具定义")
	}
}

// fakeMCPManager 模拟 MCP 管理器并记录收到的参数。
type fakeMCPManager struct {
	delay    time.Duration
	received map[string]any
	calls    int
}

func (f *fakeMCPManager) CallTool(
	ctx context.Context,
	_, _ string,
	arguments map[string]any,
) (*mcp.CallToolResult, error) {
	f.calls++
	f.received = arguments
	select {
	case <-time.After(f.delay):
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestToolTimeoutParamAppliesToMCPToolsAndIsStripped(t *testing.T) {
	registry := NewToolRegistry()
	registry.SetExecuteTimeout(50 * time.Millisecond)
	manager := &fakeMCPManager{delay: 150 * time.Millisecond}
	mcpTool := NewMCPTool(manager, "demo", &mcp.Tool{
		Name:        "slow_tool",
		Description: "模拟慢 MCP 工具",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"query": map[string]any{"type": "string"}},
		},
	})
	registry.Register(mcpTool)

	// MCP 服务端原始 schema 不应被框架改写，且保留原始参数。
	props := mcpTool.Parameters()["properties"].(map[string]any)
	if _, ok := props["query"]; !ok {
		t.Fatalf("MCP 工具原始参数应保留")
	}
	if _, mutated := mcpTool.Parameters()["properties"].(map[string]any)[ToolTimeoutParam]; mutated {
		t.Fatalf("不应修改 MCP 服务端返回的原始 schema")
	}
	defs := registry.ToProviderDefs()
	if len(defs) != 1 || defs[0].Function.Name != mcpTool.Name() {
		t.Fatalf("未找到 MCP 工具定义 %q", mcpTool.Name())
	}

	result := registry.Execute(context.Background(), mcpTool.Name(), map[string]any{
		ToolTimeoutParam: float64(1),
		"query":          "hello",
	})
	if result == nil || result.IsError {
		t.Fatalf("显式延长超时后 MCP 工具应执行成功，实际 %+v", result)
	}
	if _, leaked := manager.received[ToolTimeoutParam]; leaked {
		t.Fatalf("通用超时参数不应传给 MCP 服务端，实际 %+v", manager.received)
	}
	if manager.received["query"] != "hello" {
		t.Fatalf("MCP 工具参数应原样传递，实际 %+v", manager.received)
	}
}

func TestToolRegistryCloneInheritsMaxExecuteTimeout(t *testing.T) {
	registry := NewToolRegistry()
	registry.SetExecuteTimeout(42 * time.Second)
	registry.SetMaxExecuteTimeout(600 * time.Second)
	clone := registry.Clone()
	if got := clone.ExecuteTimeout(); got != 42*time.Second {
		t.Fatalf("clone ExecuteTimeout = %v，期望 42s", got)
	}
	if got := clone.MaxExecuteTimeout(); got != 600*time.Second {
		t.Fatalf("clone MaxExecuteTimeout = %v，期望 600s", got)
	}
}

func TestToolRegistryDefaultMaxTimeout(t *testing.T) {
	registry := NewToolRegistry()
	if got := registry.MaxExecuteTimeout(); got != DefaultMaxExecuteTimeout {
		t.Fatalf("默认 MaxExecuteTimeout = %v，期望 %v", got, DefaultMaxExecuteTimeout)
	}
	registry.SetMaxExecuteTimeout(0)
	if got := registry.MaxExecuteTimeout(); got != DefaultMaxExecuteTimeout {
		t.Fatalf("<=0 应恢复默认上限，实际 %v", got)
	}
	registry.SetExecuteTimeout(7200 * time.Second)
	if got := registry.MaxExecuteTimeout(); got < 7200*time.Second {
		t.Fatalf("上限不应低于默认超时，实际 %v", got)
	}
}
