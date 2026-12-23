package toolshared

import (
	"context"
	"testing"
	"time"
)

func TestToolTimeoutOverrideContext(t *testing.T) {
	base := 10 * time.Second
	if got := EffectiveTimeout(context.Background(), base); got != base {
		t.Fatalf("未指定模型预算时应保持默认值 %v，实际 %v", base, got)
	}
	ctx := WithToolTimeoutOverride(context.Background(), 30*time.Second)
	if got := ToolTimeoutOverride(ctx); got != 30*time.Second {
		t.Fatalf("ToolTimeoutOverride = %v，期望 30s", got)
	}
	if got := EffectiveTimeout(ctx, base); got != 30*time.Second {
		t.Fatalf("模型预算更长时应放宽到 %v，实际 %v", 30*time.Second, got)
	}
	if got := EffectiveTimeout(ctx, time.Minute); got != 30*time.Second {
		t.Fatalf("模型显式指定更短预算时也应生效，实际 %v", got)
	}
	if got := WithToolTimeoutOverride(ctx, 0); ToolTimeoutOverride(got) != 30*time.Second {
		t.Fatalf("非正预算不应覆盖已有预算")
	}
}
