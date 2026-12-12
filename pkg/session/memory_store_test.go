package session

// T-11 回归：会话持久化统一为 JSONL 后，保留的 MemorySessionStore 只承担内存语义
// （单测/无持久化目录场景）；这里锁定其行为，避免与 JSONL 后端语义分叉。

import (
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/taskstate"
)

func TestMemorySessionStoreBasicSemantics(t *testing.T) {
	store := NewMemorySessionStore()
	key := "telegram:123456"

	if got := store.GetHistory(key); len(got) != 0 {
		t.Fatalf("空会话历史应为空，实际 %d 条", len(got))
	}
	store.AddMessage(key, "user", "hello")
	if got := store.GetHistory(key); len(got) != 1 || got[0].Content != "hello" {
		t.Fatalf("AddMessage 后历史错误: %+v", got)
	}

	// GetHistory 返回副本，外部修改不影响内部状态。
	history := store.GetHistory(key)
	history[0].Content = "mutated"
	if store.GetHistory(key)[0].Content != "hello" {
		t.Fatal("GetHistory 必须返回副本")
	}

	store.SetSummary(key, "摘要")
	if got := store.GetSummary(key); got != "摘要" {
		t.Fatalf("摘要 = %q", got)
	}

	// 追加多条后截断。
	for i := 0; i < 5; i++ {
		store.AddMessage(key, "assistant", "m")
	}
	store.TruncateHistory(key, 2)
	if got := store.GetHistory(key); len(got) != 2 {
		t.Fatalf("TruncateHistory 后应为 2 条，实际 %d", len(got))
	}
	store.TruncateHistory(key, 0)
	if got := store.GetHistory(key); len(got) != 0 {
		t.Fatalf("keepLast=0 应清空，实际 %d", len(got))
	}

	if sessions := store.ListSessions(); len(sessions) != 1 || sessions[0] != key {
		t.Fatalf("ListSessions = %v", sessions)
	}
}

func TestMemorySessionStoreSkipsTransientThought(t *testing.T) {
	store := NewMemorySessionStore()
	key := "sess-transient"
	transient := providers.Message{Role: "assistant", Content: "", ReasoningContent: "思考中"}
	store.AddFullMessage(key, transient)
	if got := store.GetHistory(key); len(got) != 0 {
		t.Fatalf("临时 thought 消息不应入历史，实际 %d 条", len(got))
	}
}

func TestMemorySessionStoreSaveIsNoop(t *testing.T) {
	store := NewMemorySessionStore()
	store.AddMessage("k", "user", "x")
	// 内存实现不写磁盘：Save 必须成功返回且不产生副作用。
	if err := store.Save("k"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMemorySessionStoreTaskState(t *testing.T) {
	store := NewMemorySessionStore()
	key := "sess-task"

	if _, ok := store.GetTaskState(key); ok {
		t.Fatal("空存储不应有任务状态")
	}

	state, err := taskstate.New("目标", 20, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("taskstate.New: %v", err)
	}
	state.Todos = []taskstate.Todo{{Content: "步骤", Status: taskstate.TodoPending}}
	if err := store.SetTaskState(key, state); err != nil {
		t.Fatalf("SetTaskState: %v", err)
	}

	loaded, ok := store.GetTaskState(key)
	if !ok || loaded.Objective != "目标" || len(loaded.Todos) != 1 {
		t.Fatalf("GetTaskState = %+v, ok=%v", loaded, ok)
	}
	// 深拷贝：修改返回状态不影响内部。
	loaded.Todos[0].Content = "mutated"
	if again, _ := store.GetTaskState(key); again.Todos[0].Content != "步骤" {
		t.Fatal("GetTaskState 必须返回深拷贝")
	}

	// 零值清除。
	if err := store.SetTaskState(key, taskstate.State{}); err != nil {
		t.Fatalf("清除任务状态: %v", err)
	}
	if _, ok := store.GetTaskState(key); ok {
		t.Fatal("零值状态应清除任务状态")
	}
}

func TestMemorySessionStoreSetHistoryNormalizes(t *testing.T) {
	store := NewMemorySessionStore()
	key := "sess-history"
	store.AddMessage(key, "user", "seed")
	store.SetHistory(key, []providers.Message{
		{Role: "user", Content: "a"}, // 无 CreatedAt → 应被补齐
		{Role: "assistant", Content: "b"},
	})
	got := store.GetHistory(key)
	if len(got) != 2 {
		t.Fatalf("SetHistory 后应为 2 条，实际 %d", len(got))
	}
	for i, msg := range got {
		if msg.CreatedAt == nil || msg.CreatedAt.IsZero() {
			t.Fatalf("第 %d 条消息 CreatedAt 未归一化", i)
		}
	}
}
