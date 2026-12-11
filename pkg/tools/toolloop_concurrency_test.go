package tools

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/providers"
)

// scriptedToolLoopProvider 第一次返回 4 个工具调用，第二次返回最终文本。
type scriptedToolLoopProvider struct {
	calls int
	names []string
}

func (p *scriptedToolLoopProvider) Chat(
	_ context.Context,
	_ []providers.Message,
	_ []providers.ToolDefinition,
	_ string,
	_ map[string]any,
) (*providers.LLMResponse, error) {
	p.calls++
	if p.calls == 1 {
		var calls []providers.ToolCall
		for i, name := range p.names {
			_ = i
			calls = append(calls, providers.ToolCall{ID: "call-" + name, Type: "function", Name: name,
				Arguments: map[string]any{}})
		}
		return &providers.LLMResponse{Content: "run tools", ToolCalls: calls}, nil
	}
	return &providers.LLMResponse{Content: "done"}, nil
}

func (p *scriptedToolLoopProvider) GetDefaultModel() string { return "test-model" }

// concurrencyProbeTool 记录并发峰值；safe 决定 ConcurrencySafe 能力。
type concurrencyProbeTool struct {
	name   string
	safe   bool
	active *int32
	peak   *int32
	delay  time.Duration
}

func (t *concurrencyProbeTool) Name() string        { return t.name }
func (t *concurrencyProbeTool) Description() string { return "probe" }
func (t *concurrencyProbeTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *concurrencyProbeTool) ConcurrencySafe() bool { return t.safe }
func (t *concurrencyProbeTool) Execute(_ context.Context, _ map[string]any) *ToolResult {
	cur := atomic.AddInt32(t.active, 1)
	for {
		old := atomic.LoadInt32(t.peak)
		if cur <= old || atomic.CompareAndSwapInt32(t.peak, old, cur) {
			break
		}
	}
	time.Sleep(t.delay)
	atomic.AddInt32(t.active, -1)
	return SilentResult(t.name + " ok")
}

// TestRunToolLoopHonorsConcurrencySafe 验证 legacy RunToolLoop 不再把所有工具
// 调用无条件并行：安全工具并行、独占工具作为顺序屏障。
func TestRunToolLoopHonorsConcurrencySafe(t *testing.T) {
	registry := NewToolRegistry()
	var active, peak int32
	add := func(name string, safe bool) {
		registry.Register(&concurrencyProbeTool{name: name, safe: safe, active: &active, peak: &peak, delay: 20 * time.Millisecond})
	}
	add("safe_a", true)
	add("safe_b", true)
	add("unsafe_c", false)
	add("safe_d", true)

	provider := &scriptedToolLoopProvider{names: []string{"safe_a", "safe_b", "unsafe_c", "safe_d"}}
	_, err := RunToolLoop(context.Background(), ToolLoopConfig{
		Provider:      provider,
		Model:         "test-model",
		Tools:         registry,
		MaxIterations: 3,
	}, []providers.Message{{Role: "user", Content: "run"}}, "test", "chat")
	if err != nil {
		t.Fatalf("RunToolLoop: %v", err)
	}
	if got := atomic.LoadInt32(&peak); got > 2 {
		t.Fatalf("peak concurrency = %d, want <= 2 (safe batch of 2, unsafe sequential barriers)", got)
	}
	if got := atomic.LoadInt32(&peak); got < 2 {
		t.Fatalf("peak concurrency = %d, want 2 (safe tools should run in parallel)", got)
	}
}
