// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package access

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// 审计事件类型（与契约 §4 及设计文档 §12.2 对齐）。
const (
	// EventRequest 请求审批。
	EventRequest = "request"
	// EventDecision 审批结果。
	EventDecision = "decision"
	// EventLease 租约签发/接收。
	EventLease = "lease"
	// EventUse 实际使用授权访问。
	EventUse = "use"
	// EventDeny 拒绝/超时/无通道。
	EventDeny = "deny"
	// EventRevoke 撤销租约/策略。
	EventRevoke = "revoke"
	// EventPolicyChange 策略变更。
	EventPolicyChange = "policy_change"
	// EventLeaseInvalid 租约校验失败（签名/绑定/过期/参数变化）。
	EventLeaseInvalid = "lease_invalid"
)

// Event 是一条审计事件（只记录摘要，绝不记录密钥与完整参数明文）。
type Event struct {
	Time      time.Time `json:"ts"`
	EventType string    `json:"event_type"`
	Mode      string    `json:"mode,omitempty"`
	// Shadow 标记 shadow 模式下“本应拦截但未拦截”的决策。
	Shadow     bool      `json:"shadow,omitempty"`
	RequestID  string    `json:"request_id,omitempty"`
	LeaseID    string    `json:"lease_id,omitempty"`
	AgentID    string    `json:"agent_id,omitempty"`
	SessionKey string    `json:"session_key,omitempty"`
	TurnID     string    `json:"turn_id,omitempty"`
	Tool       string    `json:"tool,omitempty"`
	ToolCallID string    `json:"tool_call_id,omitempty"`
	Resource   *Resource `json:"resource,omitempty"`
	Ops        []Op      `json:"ops,omitempty"`
	// Decision 是本次事件的决策结果（allow/deny/ask/approve/...）。
	Decision string `json:"decision,omitempty"`
	// WouldBe 是 shadow 模式下被记录但未执行的决策。
	WouldBe    string `json:"would_be,omitempty"`
	GrantID    string `json:"grant_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
	ArgsDigest string `json:"args_digest,omitempty"`
	Risk       string `json:"risk,omitempty"`
	// LatencyMS 是判定/审批耗时（毫秒）。
	LatencyMS int64 `json:"latency_ms,omitempty"`
	// Error 是错误码（如 access_denied）。
	Error string `json:"error,omitempty"`
	// Detail 是可选的补充字段（不含敏感信息）。
	Detail map[string]any `json:"detail,omitempty"`
}

// AuditUploader 是 Server 审计账本的上报通道（由 Client 转发层实现并注入）。
// 上报失败不得影响本地审计与工具执行：事件已写入本地 JSONL 作为兜底。
type AuditUploader interface {
	UploadAccessEvents(ctx context.Context, events []Event) error
}

// AuditOptions 是审计器构造参数。
type AuditOptions struct {
	// Workspace 是本地 JSONL 落盘根（<workspace>/state/access/）。
	Workspace string
	// LocalEnabled 控制本地审计（默认 true）。
	LocalEnabled bool
	// ServerEnabled 控制 Server 上报（默认 true；未注入 Uploader 时无效果）。
	ServerEnabled bool
	// Uploader 是 Server 审计上报通道（可为 nil）。
	Uploader AuditUploader
	// Now 是可注入时钟（测试使用）。
	Now func() time.Time
	// QueueSize 是上报队列容量（默认 1024）。
	QueueSize int
	// BatchSize 是单次上报批量（默认 64）。
	BatchSize int
	// FlushInterval 是上报定时刷新间隔（默认 2s）。
	FlushInterval time.Duration
}

// Audit 是本地 JSONL + Server 双写审计器，并发安全且热路径不阻塞。
type Audit struct {
	mu           sync.Mutex
	workspace    string
	localEnabled bool
	file         *os.File
	fileMonth    string
	localErrors  atomic.Int64

	serverEnabled bool
	uploader      AuditUploader
	queue         chan Event
	stop          chan struct{}
	done          chan struct{}
	dropped       atomic.Int64
	uploadErrors  atomic.Int64
	flushInterval time.Duration
	batchSize     int
	startOnce     sync.Once
	closeOnce     sync.Once
	now           func() time.Time
}

// NewAudit 创建审计器；仅在启用 Server 上报且注入 Uploader 时启动后台上报协程。
func NewAudit(opts AuditOptions) *Audit {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	queueSize := opts.QueueSize
	if queueSize <= 0 {
		queueSize = 1024
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = 64
	}
	flushInterval := opts.FlushInterval
	if flushInterval <= 0 {
		flushInterval = 2 * time.Second
	}
	a := &Audit{
		workspace:     opts.Workspace,
		localEnabled:  opts.LocalEnabled,
		serverEnabled: opts.ServerEnabled && opts.Uploader != nil,
		uploader:      opts.Uploader,
		flushInterval: flushInterval,
		batchSize:     batchSize,
		now:           now,
	}
	if a.serverEnabled {
		a.queue = make(chan Event, queueSize)
		a.stop = make(chan struct{})
		a.done = make(chan struct{})
		a.startOnce.Do(func() { go a.runUploader() })
	}
	return a
}

// SetWorkspace 更新本地审计落盘根（配置热重载/工作区切换使用）。
func (a *Audit) SetWorkspace(workspace string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.workspace == workspace {
		return
	}
	if a.file != nil {
		_ = a.file.Close()
		a.file = nil
		a.fileMonth = ""
	}
	a.workspace = workspace
}

// LocalPath 返回当前本地审计目录（测试/诊断使用）。
func (a *Audit) LocalPath() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.workspace == "" {
		return ""
	}
	return filepath.Join(a.workspace, "state", "access")
}

// Record 记录一条审计事件。
//
// 热路径语义：本地 JSONL 同步追加（失败只计数，不阻断），Server 上报仅非阻塞入队；
// 队列满时丢弃上报（事件已在本地文件，符合“Server 不可达时本地兜底”）。
func (a *Audit) Record(event Event) {
	if a == nil {
		return
	}
	if event.Time.IsZero() {
		event.Time = a.now()
	}
	if event.Time.Location() != time.UTC {
		event.Time = event.Time.UTC()
	}
	if a.localEnabled && a.workspace != "" {
		a.writeLocal(event)
	}
	if a.serverEnabled && a.queue != nil {
		select {
		case a.queue <- event:
		default:
			a.dropped.Add(1)
		}
	}
}

// writeLocal 追加写入当月 JSONL 文件（0600、append-only）。
func (a *Audit) writeLocal(event Event) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.workspace == "" {
		return
	}
	dir := filepath.Join(a.workspace, "state", "access")
	month := event.Time.Format("200601")
	fileName := "audit-" + month + ".jsonl"
	if a.file == nil || a.fileMonth != fileName {
		if a.file != nil {
			_ = a.file.Close()
			a.file = nil
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			a.localErrors.Add(1)
			logPolicyWarning("创建审计目录失败", map[string]any{"dir": dir, "error": err.Error()})
			return
		}
		file, err := os.OpenFile(filepath.Join(dir, fileName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			a.localErrors.Add(1)
			logPolicyWarning("打开审计文件失败", map[string]any{"dir": dir, "error": err.Error()})
			return
		}
		a.file = file
		a.fileMonth = fileName
	}
	line, err := json.Marshal(event)
	if err != nil {
		a.localErrors.Add(1)
		return
	}
	line = append(line, '\n')
	if _, err := a.file.Write(line); err != nil {
		a.localErrors.Add(1)
	}
}

// runUploader 批量上报审计事件；失败只计数（本地已有兜底记录）。
func (a *Audit) runUploader() {
	defer close(a.done)
	ticker := time.NewTicker(a.flushInterval)
	defer ticker.Stop()
	batch := make([]Event, 0, a.batchSize)
	flush := func() {
		if len(batch) == 0 || a.uploader == nil {
			batch = batch[:0]
			return
		}
		events := make([]Event, len(batch))
		copy(events, batch)
		batch = batch[:0]
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := a.uploader.UploadAccessEvents(ctx, events)
		cancel()
		if err != nil {
			a.uploadErrors.Add(1)
			logPolicyWarning("Server 审计上报失败，已保留本地 JSONL 兜底", map[string]any{
				"count": len(events),
				"error": err.Error(),
			})
		}
	}
	for {
		select {
		case event, ok := <-a.queue:
			if !ok {
				flush()
				return
			}
			batch = append(batch, event)
			if len(batch) >= a.batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-a.stop:
			// 停止时尽量排空已入队事件（不阻塞关闭）。
			for {
				select {
				case event, ok := <-a.queue:
					if !ok {
						flush()
						return
					}
					batch = append(batch, event)
					if len(batch) >= a.batchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

// Flush 把本地审计文件刷盘（测试/关闭使用）。
func (a *Audit) Flush() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.file == nil {
		return nil
	}
	return a.file.Sync()
}

// Close 关闭审计器：停止上报协程、排空队列、关闭本地文件。
func (a *Audit) Close() error {
	if a == nil {
		return nil
	}
	var closeErr error
	a.closeOnce.Do(func() {
		if a.serverEnabled && a.stop != nil {
			close(a.stop)
			select {
			case <-a.done:
			case <-time.After(2 * time.Second):
			}
		}
		a.mu.Lock()
		if a.file != nil {
			closeErr = a.file.Close()
			a.file = nil
		}
		a.mu.Unlock()
	})
	return closeErr
}

// Stats 返回审计统计（丢弃的上报数、上报失败数、本地写失败数）。
func (a *Audit) Stats() (dropped int64, uploadErrors int64, localErrors int64) {
	if a == nil {
		return 0, 0, 0
	}
	return a.dropped.Load(), a.uploadErrors.Load(), a.localErrors.Load()
}
