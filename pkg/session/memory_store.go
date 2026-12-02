package session

import (
	"fmt"
	"sync"
	"time"

	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/providers/messageutil"
	"github.com/rlds/chagent/pkg/taskstate"
)

// Session 是一条会话的内存快照结构（仅内存实现使用；持久化格式以 JSONL 为准）。
type Session struct {
	Key       string              `json:"key"`
	Messages  []providers.Message `json:"messages"`
	Summary   string              `json:"summary,omitempty"`
	Created   time.Time           `json:"created"`
	Updated   time.Time           `json:"updated"`
	TaskState *taskstate.State    `json:"task_state,omitempty"`
}

// MemorySessionStore 是纯内存的 SessionStore 实现。
//
// 用途（T-11/CHA-101）：会话持久化已统一为 JSONL（pkg/memory + JSONLBackend），
// 原先“整文件 JSON 重写”的磁盘实现已删除，避免两套持久化格式并行导致行为分叉。
// 本类型现在只作为**内存实现**使用：单测、以及没有持久化目录的临时会话场景。
// 它不写磁盘；需要持久化请使用 JSONLBackend。
type MemorySessionStore struct {
	sessions map[string]*Session
	mu       sync.RWMutex
}

// NewMemorySessionStore 创建一个纯内存会话存储。
func NewMemorySessionStore() *MemorySessionStore {
	return &MemorySessionStore{sessions: make(map[string]*Session)}
}

// GetOrCreate 返回会话（不存在则创建）。
func (sm *MemorySessionStore) GetOrCreate(key string) *Session {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if session, ok := sm.sessions[key]; ok {
		return session
	}
	session := &Session{
		Key:      key,
		Messages: []providers.Message{},
		Created:  time.Now(),
		Updated:  time.Now(),
	}
	sm.sessions[key] = session
	return session
}

func ensureMessageCreatedAt(msg *providers.Message, fallback time.Time) {
	if msg.CreatedAt != nil && !msg.CreatedAt.IsZero() {
		return
	}
	ts := fallback
	msg.CreatedAt = &ts
}

func normalizeHistoryCreatedAt(history []providers.Message) {
	now := time.Now()
	for i := range history {
		ensureMessageCreatedAt(&history[i], now)
	}
}

// AddMessage 追加一条简单 role/content 消息。
func (sm *MemorySessionStore) AddMessage(sessionKey, role, content string) {
	sm.AddFullMessage(sessionKey, providers.Message{
		Role:    role,
		Content: content,
	})
}

// AddFullMessage 追加一条完整消息（含工具调用/工具结果）。
func (sm *MemorySessionStore) AddFullMessage(sessionKey string, msg providers.Message) {
	if messageutil.IsTransientAssistantThoughtMessage(msg) {
		return
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	session, ok := sm.sessions[sessionKey]
	if !ok {
		session = &Session{
			Key:      sessionKey,
			Messages: []providers.Message{},
			Created:  time.Now(),
		}
		sm.sessions[sessionKey] = session
	}

	now := time.Now()
	ensureMessageCreatedAt(&msg, now)
	session.Messages = append(session.Messages, msg)
	session.Updated = now
}

// GetHistory 返回会话消息副本。
func (sm *MemorySessionStore) GetHistory(key string) []providers.Message {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	session, ok := sm.sessions[key]
	if !ok {
		return []providers.Message{}
	}
	history := make([]providers.Message, len(session.Messages))
	copy(history, session.Messages)
	return history
}

// GetSummary 返回会话摘要。
func (sm *MemorySessionStore) GetSummary(key string) string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if session, ok := sm.sessions[key]; ok {
		return session.Summary
	}
	return ""
}

// SetSummary 替换会话摘要。
func (sm *MemorySessionStore) SetSummary(key string, summary string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if session, ok := sm.sessions[key]; ok {
		session.Summary = summary
		session.Updated = time.Now()
	}
}

// TruncateHistory 仅保留最后 keepLast 条消息。
func (sm *MemorySessionStore) TruncateHistory(key string, keepLast int) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	session, ok := sm.sessions[key]
	if !ok {
		return
	}
	if keepLast <= 0 {
		session.Messages = []providers.Message{}
		session.Updated = time.Now()
		return
	}
	if len(session.Messages) <= keepLast {
		return
	}
	session.Messages = session.Messages[len(session.Messages)-keepLast:]
	session.Updated = time.Now()
}

// ListSessions 返回所有会话键。
func (sm *MemorySessionStore) ListSessions() []string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	keys := make([]string, 0, len(sm.sessions))
	for k := range sm.sessions {
		keys = append(keys, k)
	}
	return keys
}

// Save 对内存实现是空操作：持久化由 JSONLBackend 负责（T-11）。
func (sm *MemorySessionStore) Save(key string) error { return nil }

// Close 释放资源（内存实现为空操作）。
func (sm *MemorySessionStore) Close() error { return nil }

// SetHistory 替换会话消息（深拷贝并归一化时间）。
func (sm *MemorySessionStore) SetHistory(key string, history []providers.Message) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	session, ok := sm.sessions[key]
	if !ok {
		return
	}
	history = messageutil.FilterInvalidHistoryMessages(history)
	msgs := make([]providers.Message, len(history))
	copy(msgs, history)
	normalizeHistoryCreatedAt(msgs)
	session.Messages = msgs
	session.Updated = time.Now()
}

// GetTaskState 返回会话持久任务状态的深拷贝。
func (sm *MemorySessionStore) GetTaskState(key string) (taskstate.State, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	session, ok := sm.sessions[key]
	if !ok || session.TaskState == nil || session.TaskState.IsZero() {
		return taskstate.State{}, false
	}
	return session.TaskState.Clone(), true
}

// SetTaskState 设置会话任务状态；零值状态表示清除。
func (sm *MemorySessionStore) SetTaskState(key string, state taskstate.State) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	session, ok := sm.sessions[key]
	if !ok {
		session = &Session{
			Key:      key,
			Messages: []providers.Message{},
			Created:  time.Now(),
		}
		sm.sessions[key] = session
	}

	if state.IsZero() {
		session.TaskState = nil
	} else {
		if err := state.Validate(); err != nil {
			return fmt.Errorf("session: 无效任务状态：%w", err)
		}
		cloned := state.Clone()
		session.TaskState = &cloned
	}
	session.Updated = time.Now()
	return nil
}

// 编译期断言：内存实现满足 SessionStore / TaskStateStore / taskstate.Store。
var (
	_ SessionStore    = (*MemorySessionStore)(nil)
	_ TaskStateStore  = (*MemorySessionStore)(nil)
	_ taskstate.Store = (*MemorySessionStore)(nil)
)
