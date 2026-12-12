package session

import (
	"fmt"

	"github.com/rlds/chagent/pkg/taskstate"
)

// GetTaskState 通过委托给底层 memory 存储，为 JSONLBackend 实现
// taskstate.Store。会话键会先通过别名解析，因此任务状态会跟随规范会话。
func (b *JSONLBackend) GetTaskState(sessionKey string) (taskstate.State, bool) {
	sessionKey = b.resolveSessionKey(sessionKey)
	state, ok := b.store.GetTaskState(sessionKey)
	if !ok {
		return taskstate.State{}, false
	}
	return state.Clone(), true
}

// SetTaskState 为 JSONLBackend 实现 taskstate.Store。与发后即忘的
// SessionStore 写入不同，这里会返回错误，因为丢失任务状态会静默
// 破坏自主继续执行。
func (b *JSONLBackend) SetTaskState(sessionKey string, state taskstate.State) error {
	sessionKey = b.resolveSessionKey(sessionKey)
	if err := b.store.SetTaskState(sessionKey, state); err != nil {
		return fmt.Errorf("session: 写入任务状态：%w", err)
	}
	return nil
}

// 编译期断言：JSONLBackend 同时满足 SessionStore / TaskStateStore / taskstate.Store。
var (
	_ SessionStore    = (*JSONLBackend)(nil)
	_ TaskStateStore  = (*JSONLBackend)(nil)
	_ taskstate.Store = (*JSONLBackend)(nil)
)
