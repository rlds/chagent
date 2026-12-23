package toolshared

import (
	"context"
	"time"
)

// toolTimeoutOverrideKey 保存模型通过通用参数显式指定的单次工具执行预算。
// 仅当模型显式指定时写入；未指定时各工具维持原有默认超时。
type toolTimeoutOverrideKey struct{}

// WithToolTimeoutOverride 在上下文中记录模型显式指定的工具执行超时（秒）。
func WithToolTimeoutOverride(ctx context.Context, timeout time.Duration) context.Context {
	if timeout <= 0 {
		return ctx
	}
	return context.WithValue(ctx, toolTimeoutOverrideKey{}, timeout)
}

// ToolTimeoutOverride 返回模型显式指定的工具执行超时；未指定时返回 0。
func ToolTimeoutOverride(ctx context.Context) time.Duration {
	if ctx == nil {
		return 0
	}
	if timeout, ok := ctx.Value(toolTimeoutOverrideKey{}).(time.Duration); ok && timeout > 0 {
		return timeout
	}
	return 0
}

// EffectiveTimeout 返回工具内部请求应采用的超时：
// 模型显式指定预算时按模型预算调整（可放宽或收紧），否则保持工具默认/配置值。
// 收紧预算同样需要传达到内部请求，避免不监听 ctx 的工具按原默认值继续运行。
func EffectiveTimeout(ctx context.Context, fallback time.Duration) time.Duration {
	override := ToolTimeoutOverride(ctx)
	if override > 0 {
		return override
	}
	return fallback
}
