package skills

import (
	"time"
)

const (
	// defaultRequestTimeout 是单次远端技能请求的默认超时。
	defaultRequestTimeout = 15 * time.Second
	// defaultServerCacheTTL 是服务端未给出 ttlMs 时的目录缓存兜底。
	defaultServerCacheTTL = 300 * time.Second
	// minServerCacheTTL/maxServerCacheTTL 钳制服务端给出的 ttlMs。
	minServerCacheTTL = 1 * time.Second
	maxServerCacheTTL = time.Hour
	// refreshBackoff 是目录拉取失败后的最小重试间隔，避免热路径反复打网络。
	refreshBackoff = 30 * time.Second
	// maxListPages 限制 skills/list 分页次数，避免异常服务端导致无限翻页。
	maxListPages = 20
	// contentCacheMaxEntries 是内存文件缓存条目上限；不写工作区/磁盘。
	contentCacheMaxEntries = 256
)

// Options 是单个 MCP 技能客户端的选项。零值使用安全默认值。
type Options struct {
	// CacheTTL 覆盖目录缓存策略：
	//   - 0：采用服务端 ttlMs（缺省/非法时 300 秒），并钳制到 [1s, 1h]；
	//   - >0：固定使用该时长；
	//   - <0：禁用目录缓存（每次访问都触发异步刷新）。
	CacheTTL time.Duration
	// RequestTimeout 是单次 skills/list、skills/get、resources/read 的超时。
	RequestTimeout time.Duration
	// RequireApproval 为真时必须有 Approver 明确放行，否则拒绝加载（失败关闭）。
	RequireApproval bool
	// Approver 是预留的审批钩子（WS5）；nil 表示 T31-032 阶段仅审计后放行，
	// 除非 RequireApproval=true。
	Approver Approver
	// Audit 是审计出口；nil 时使用结构化日志。
	Audit AuditSink
	// Caller 是审计中的默认调用方标识（context 中的调用方优先）。
	Caller string
	// Now 是时钟（测试用）；nil 时使用 time.Now。
	Now func() time.Time
}

func (o Options) requestTimeout() time.Duration {
	if o.RequestTimeout > 0 {
		return o.RequestTimeout
	}
	return defaultRequestTimeout
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// serverCacheTTL 依据服务端 ttlMs 与配置覆盖计算目录缓存时长；返回 <=0 表示不缓存。
func (o Options) serverCacheTTL(ttlMs int) time.Duration {
	if o.CacheTTL < 0 {
		return 0
	}
	if o.CacheTTL > 0 {
		return o.CacheTTL
	}
	ttl := defaultServerCacheTTL
	if ttlMs > 0 {
		ttl = time.Duration(ttlMs) * time.Millisecond
	}
	if ttl < minServerCacheTTL {
		ttl = minServerCacheTTL
	}
	if ttl > maxServerCacheTTL {
		ttl = maxServerCacheTTL
	}
	return ttl
}
