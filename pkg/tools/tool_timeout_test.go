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
	name     string
	delay    time.Duration
	received map[string]any
	calls    int
}

func (t *timeoutCaptureTool) Name() string {
	if t.name != "" {
		return t.name
	}
	return "timeout_capture"
}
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

func TestToolTimeoutParamAdvertisedOnlyForLongRunningTools(t *testing.T) {
	registry := NewToolRegistry()
	registry.SetExecuteTimeout(42 * time.Second)
	registry.SetMaxExecuteTimeout(600 * time.Second)
	probe := &timeoutCaptureTool{delay: time.Millisecond}
	registry.Register(probe)
	// 同一探针以长耗时工具名再注册一份，验证 schema 注入只按工具类别生效。
	advertised := &timeoutCaptureTool{delay: time.Millisecond}
	advertised.name = "web_fetch"
	registry.Register(advertised)

	defs := registry.ToProviderDefs()
	if len(defs) != 2 {
		t.Fatalf("工具定义数量 = %d，期望 2", len(defs))
	}
	for _, def := range defs {
		props := def.Function.Parameters["properties"].(map[string]any)
		_, injected := props[ToolTimeoutParam]
		switch def.Function.Name {
		case "timeout_capture":
			if injected {
				t.Fatalf("瞬时工具不应为通用超时参数支付 schema 开销")
			}
		case "web_fetch":
			if !injected {
				t.Fatalf("长耗时工具应在 schema 中声明 %s", ToolTimeoutParam)
			}
			raw := props[ToolTimeoutParam].(map[string]any)
			if raw["maximum"] != int64(600) {
				t.Fatalf("%s maximum = %v，期望 600", ToolTimeoutParam, raw["maximum"])
			}
			desc, _ := raw["description"].(string)
			if !strings.Contains(desc, "1-600") || !strings.Contains(desc, "调大重试") {
				t.Fatalf("参数说明应包含范围与重试引导，实际 %q", desc)
			}
		}
	}

	// 注入不得反向污染工具自身持有的 schema map。
	for _, tool := range []Tool{probe, advertised} {
		if _, mutated := tool.Parameters()["properties"].(map[string]any)[ToolTimeoutParam]; mutated {
			t.Fatalf("工具 %q 原始 schema 被注入修改", tool.Name())
		}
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
	defProps := defs[0].Function.Parameters["properties"].(map[string]any)
	if _, ok := defProps["query"]; !ok {
		t.Fatalf("MCP 工具定义应保留服务端原始参数")
	}
	if _, ok := defProps[ToolTimeoutParam]; !ok {
		t.Fatalf("MCP 工具定义应声明 %s，否则严格遵循 schema 的模型不会传入", ToolTimeoutParam)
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

// timeoutHintTool 模拟自身已带参数调整提示的网络类工具（如 web_fetch）。
type timeoutHintTool struct{}

func (t *timeoutHintTool) Name() string        { return "web_fetch" }
func (t *timeoutHintTool) Description() string { return "模拟带超时提示的工具" }
func (t *timeoutHintTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{
		"url": map[string]any{"type": "string"},
	}}
}

func (t *timeoutHintTool) Execute(ctx context.Context, _ map[string]any) *ToolResult {
	<-ctx.Done()
	return ErrorResult("请求失败：context deadline exceeded（如确需更久，可设置 tool_timeout_seconds 后重试）")
}

func TestToolTimeoutFeedbackNotDuplicated(t *testing.T) {
	registry := NewToolRegistry()
	registry.Register(&timeoutHintTool{})
	registry.SetExecuteTimeout(30 * time.Millisecond)
	result := registry.Execute(context.Background(), "web_fetch", nil)
	if result == nil || !result.IsError {
		t.Fatalf("应返回超时错误，实际 %+v", result)
	}
	if !strings.Contains(result.ForLLM, ToolTimeoutParam) {
		t.Fatalf("反馈应包含参数名 %q：%q", ToolTimeoutParam, result.ForLLM)
	}
	if strings.Count(result.ForLLM, "可设置 tool_timeout_seconds") > 1 ||
		strings.Contains(result.ForLLM, "请求失败：context deadline exceeded") {
		t.Fatalf("工具自身提示与注册表提示不应重复拼接：%q", result.ForLLM)
	}
}
