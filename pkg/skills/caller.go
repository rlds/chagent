package skills

import "context"

// remoteCallerKey 是技能加载审计用的调用方标识在 context 中的键。
// 由 ContextBuilder 在挂载远端技能源时写入，扩展实现读取后记入审计事件。
type remoteCallerKey struct{}

// WithRemoteCaller 返回带调用方标识的 context。
func WithRemoteCaller(ctx context.Context, caller string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, remoteCallerKey{}, caller)
}

// RemoteCallerFromContext 取出调用方标识；不存在时返回空字符串。
func RemoteCallerFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	caller, _ := ctx.Value(remoteCallerKey{}).(string)
	return caller
}
