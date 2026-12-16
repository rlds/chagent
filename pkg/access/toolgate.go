// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package access

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// 本文件是工具层（T31-082 VFS / T31-083 exec_program）与 pkg/access 的接线层。
//
// 背景：工具层（pkg/tools/fs、pkg/tools/shell.go）需要取得当前进程的访问控制
// 引擎，但不能反向依赖 pkg/agent（会形成循环依赖，且 T31-081 的 AgentLoop 只在
// pkg/agent 内部可见）。因此这里提供两个受控入口：
//
//  1. 进程级引擎引用：pkg/agent 在 initAccessRuntime 中经 FromConfig 创建引擎时
//     自动注册；引擎 Close/热重载时同步维护。工具在 Execute 时懒读取。
//  2. 判定交接（handoff）：agent 层 Pipeline Gate 在 enforce 模式下会先按同一请求
//     完成判定（可能消耗一次性租约）。工具层复用这次判定结果，避免二次判定
//     导致“租约被首次消耗、工具层误拒绝”，等价于 T31-081 的
//     MarkToolAccessGatedAtToolLayer 语义（本项目受写范围限制未在 pkg/agent 调用
//     该标记，改用一次性判定交接实现同一目标）。
//
// 交接条目严格绑定：AgentID/SessionKey/TurnID/工具名/资源/操作集/参数摘要，
// 且一次性消费、带短 TTL；不存在跨调用复用的可能。

// handoffTTL 是判定交接条目的存活时间。agent 层判定紧贴工具执行，正常在毫秒级
// 被消费；TTL 只用于清理极端情况下遗留的条目。
const handoffTTL = 2 * time.Minute

// maxHandoffEntries 是交接表上限，超过时先清理过期条目再按最旧淘汰。
const maxHandoffEntries = 4096

// processEngine 保存进程级访问控制引擎（通常由 AgentLoop 唯一持有）。
var processEngine atomic.Pointer[Engine]

// SetProcessEngine 设置进程级访问控制引擎（nil 表示清除）。
//
// 正常由 pkg/access.FromConfig 自动调用；测试与嵌入式用法可显式覆盖。
func SetProcessEngine(engine *Engine) {
	processEngine.Store(engine)
}

// ProcessEngine 返回进程级访问控制引擎；未初始化时返回 nil。
func ProcessEngine() *Engine {
	return processEngine.Load()
}

// clearProcessEngineIf 在引擎关闭时清除进程级引用（避免工具层读取到已关闭引擎）。
func clearProcessEngineIf(engine *Engine) {
	if engine == nil {
		return
	}
	processEngine.CompareAndSwap(engine, nil)
}

// ToolCall 的上下文传递：工具在 Execute 入口把本轮调用元数据写入 ctx，
// 供内部多次文件/命令操作复用同一判定身份与参数摘要。
type toolCallCtxKey struct{}

// WithToolCallContext 把本轮工具调用元数据写入 ctx。
func WithToolCallContext(ctx context.Context, call ToolCall) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, toolCallCtxKey{}, call)
}

// ToolCallFromContext 取出本轮工具调用元数据；不存在时返回零值与 false。
func ToolCallFromContext(ctx context.Context) (ToolCall, bool) {
	if ctx == nil {
		return ToolCall{}, false
	}
	call, ok := ctx.Value(toolCallCtxKey{}).(ToolCall)
	return call, ok
}

// handoffEntry 是一条判定交接结果。
type handoffEntry struct {
	decision Decision
	lease    *Lease
	expires  time.Time
	seq      uint64
}

// handoffStore 是判定交接表（Engine 内部使用，并发安全）。
type handoffStore struct {
	mu     sync.Mutex
	items  map[string]handoffEntry
	seq    uint64
	pruned time.Time
}

func newHandoffStore() *handoffStore {
	return &handoffStore{items: make(map[string]handoffEntry)}
}

// handoffKey 生成判定交接键：同一轮次、同一工具、同一资源/操作集/参数摘要才命中。
func handoffKey(req Request) string {
	ops := make([]string, 0, len(req.Ops))
	for _, op := range req.Ops {
		ops = append(ops, string(op))
	}
	sort.Strings(ops)
	key := req.AgentID + "\x00" + req.SessionKey + "\x00" + req.TurnID + "\x00" +
		req.Tool + "\x00" + string(req.Resource.Kind) + "\x00" + req.Resource.Path +
		"\x00" + req.Resource.Program + "\x00" + req.ArgsDigest + "\x00"
	for _, op := range ops {
		key += op + ","
	}
	return key
}

// put 记录一条交接结果（仅允许/本应允许的决策）。
func (s *handoffStore) put(req Request, decision Decision, lease *Lease, now time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items == nil {
		s.items = make(map[string]handoffEntry)
	}
	// 周期性清理过期条目，避免长期运行的进程积累。
	if now.Sub(s.pruned) > 30*time.Second || len(s.items) >= maxHandoffEntries {
		for key, entry := range s.items {
			if !now.Before(entry.expires) {
				delete(s.items, key)
			}
		}
		s.pruned = now
	}
	if len(s.items) >= maxHandoffEntries {
		// 仍然超限：淘汰最旧条目（seq 最小），保证内存有界。
		oldestKey := ""
		oldestSeq := ^uint64(0)
		for key, entry := range s.items {
			if entry.seq < oldestSeq {
				oldestSeq = entry.seq
				oldestKey = key
			}
		}
		if oldestKey != "" {
			delete(s.items, oldestKey)
		}
	}
	s.seq++
	var leaseCopy *Lease
	if lease != nil {
		copied := *lease
		leaseCopy = &copied
	}
	s.items[handoffKey(req)] = handoffEntry{
		decision: decision,
		lease:    leaseCopy,
		expires:  now.Add(handoffTTL),
		seq:      s.seq,
	}
}

// take 原子消费一条交接结果（一次性）。
func (s *handoffStore) take(req Request, now time.Time) (Decision, *Lease, bool) {
	if s == nil {
		return Decision{}, nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := handoffKey(req)
	entry, ok := s.items[key]
	if !ok {
		return Decision{}, nil, false
	}
	delete(s.items, key)
	if !now.Before(entry.expires) {
		return Decision{}, nil, false
	}
	return entry.decision, entry.lease, true
}

// reset 清空交接表（配置热重载/关闭时使用）。
func (s *handoffStore) reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.items = make(map[string]handoffEntry)
	s.mu.Unlock()
}

// recordHandoff 在 Check 得出允许结果后记录判定交接。
func (e *Engine) recordHandoff(req Request, decision Decision, lease *Lease) {
	if e == nil {
		return
	}
	e.handoffMu.RLock()
	store := e.handoffs
	now := e.now
	e.handoffMu.RUnlock()
	if store == nil {
		return
	}
	store.put(req, decision, lease, now())
}

// ConsumeHandoff 消费 agent 层留下的一次性判定结果（工具层使用）。
//
// resource 必须是工具层规范化后的资源（fs 为 realpath，proc 为绝对程序路径），
// ops 为本次将要执行的操作集；与 agent 层判定完全一致时才命中。
func (e *Engine) ConsumeHandoff(call ToolCall, resource Resource, ops []Op) (Decision, *Lease, bool) {
	if e == nil {
		return Decision{}, nil, false
	}
	e.handoffMu.RLock()
	store := e.handoffs
	now := e.now
	e.handoffMu.RUnlock()
	if store == nil {
		return Decision{}, nil, false
	}
	req := Request{
		AgentID:    call.AgentID,
		SessionKey: call.SessionKey,
		TurnID:     call.TurnID,
		Tool:       call.Tool,
		ArgsDigest: call.ArgsDigest,
		Resource:   resource,
		Ops:        ops,
	}
	return store.take(req, now())
}

// resetHandoffs 清空交接表。
func (e *Engine) resetHandoffs() {
	if e == nil {
		return
	}
	e.handoffMu.RLock()
	store := e.handoffs
	e.handoffMu.RUnlock()
	if store != nil {
		store.reset()
	}
}
