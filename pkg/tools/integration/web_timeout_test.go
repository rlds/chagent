package integrationtools

import (
	"context"
	"net/http"
	"testing"
	"time"

	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

func TestWebHTTPClientHonorsLongerToolTimeout(t *testing.T) {
	base := &http.Client{Timeout: 10 * time.Second}
	if got := webHTTPClient(context.Background(), base, searchTimeout); got != base {
		t.Fatalf("未指定模型预算时应复用原客户端")
	}
	shortCtx := toolshared.WithToolTimeoutOverride(context.Background(), 5*time.Second)
	if got := webHTTPClient(shortCtx, base, searchTimeout); got != base {
		t.Fatalf("模型预算更短时应仍由上下文截断，不应改写客户端超时")
	}
	longCtx := toolshared.WithToolTimeoutOverride(context.Background(), 90*time.Second)
	got := webHTTPClient(longCtx, base, searchTimeout)
	if got == base {
		t.Fatalf("模型预算更长时应返回放宽超时的客户端副本")
	}
	if got.Timeout != 90*time.Second {
		t.Fatalf("放宽后的客户端超时 = %v，期望 90s", got.Timeout)
	}
	if base.Timeout != 10*time.Second {
		t.Fatalf("不应修改共享的原客户端超时，实际 %v", base.Timeout)
	}
	if got.Transport != base.Transport {
		t.Fatalf("客户端副本应复用原 Transport")
	}
}
