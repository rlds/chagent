package tools

import (
	"context"
	"strings"
	"testing"
	"time"
)

type registryTimeoutTool struct {
	delay time.Duration
}

func (t *registryTimeoutTool) Name() string        { return "timeout_probe" }
func (t *registryTimeoutTool) Description() string { return "test timeout probe" }
func (t *registryTimeoutTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func (t *registryTimeoutTool) Execute(ctx context.Context, _ map[string]any) *ToolResult {
	select {
	case <-time.After(t.delay):
		return SilentResult("done")
	case <-ctx.Done():
		return ErrorResult("canceled by context").WithError(ctx.Err())
	}
}

func TestToolRegistryExecuteTimeout(t *testing.T) {
	registry := NewToolRegistry()
	registry.Register(&registryTimeoutTool{delay: time.Second})
	registry.SetExecuteTimeout(50 * time.Millisecond)

	start := time.Now()
	result := registry.Execute(context.Background(), "timeout_probe", nil)
	elapsed := time.Since(start)
	if result == nil || !result.IsError {
		t.Fatalf("expected timeout error result, got %+v", result)
	}
	if !strings.Contains(strings.ToLower(result.ForLLM), "超时") {
		t.Fatalf("timeout error should mention 超时, got %q", result.ForLLM)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("tool execution should be bounded by timeout, took %v", elapsed)
	}
}

func TestToolRegistryCloneInheritsExecuteTimeout(t *testing.T) {
	registry := NewToolRegistry()
	registry.SetExecuteTimeout(42 * time.Second)
	clone := registry.Clone()
	if got := clone.ExecuteTimeout(); got != 42*time.Second {
		t.Fatalf("clone ExecuteTimeout = %v, want 42s", got)
	}
}
