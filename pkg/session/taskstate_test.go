package session

import (
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/memory"
	"github.com/rlds/chagent/pkg/taskstate"
)

func newSessionTestTaskState(t *testing.T, objective string) taskstate.State {
	t.Helper()
	state, err := taskstate.New(objective, 20, time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("taskstate.New: %v", err)
	}
	return state
}

func TestSessionStoreImplementsTaskStateStore(t *testing.T) {
	var jsonl SessionStore = NewJSONLBackend(nil)
	if _, ok := jsonl.(TaskStateStore); !ok {
		t.Fatal("JSONLBackend should implement TaskStateStore")
	}
	var memoryStore SessionStore = NewMemorySessionStore()
	if _, ok := memoryStore.(TaskStateStore); !ok {
		t.Fatal("MemorySessionStore should implement TaskStateStore")
	}
}

func TestTaskStateStoreMemorySession(t *testing.T) {
	store := NewMemorySessionStore()
	key := "agent:memory:chat"

	if _, ok := store.GetTaskState(key); ok {
		t.Fatal("GetTaskState on empty store should return false")
	}

	state := newSessionTestTaskState(t, "memory 目标")
	state.Todos = []taskstate.Todo{{Content: "步骤", Status: taskstate.TodoPending}}
	if err := store.SetTaskState(key, state); err != nil {
		t.Fatalf("SetTaskState: %v", err)
	}
	store.AddMessage(key, "user", "你好")
	if err := store.Save(key); err != nil {
		t.Fatalf("Save: %v", err)
	}

	loaded, ok := store.GetTaskState(key)
	if !ok || loaded.Objective != "memory 目标" || len(loaded.Todos) != 1 {
		t.Fatalf("GetTaskState = %+v, ok=%v", loaded, ok)
	}
	loaded.Todos[0].Content = "mutated"
	if again, _ := store.GetTaskState(key); again.Todos[0].Content != "步骤" {
		t.Fatal("GetTaskState must return a deep copy")
	}

	// 零状态清除。
	if err := store.SetTaskState(key, taskstate.State{}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if _, ok := store.GetTaskState(key); ok {
		t.Fatal("zero state should clear task state")
	}
}

func TestTaskStateStoreJSONLBackend(t *testing.T) {
	memStore, err := memory.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewJSONLStore: %v", err)
	}
	backend := NewJSONLBackend(memStore)

	key := "agent:jsonl:chat"
	state := newSessionTestTaskState(t, "jsonl 目标")
	state.Round = 3
	if err := backend.SetTaskState(key, state); err != nil {
		t.Fatalf("SetTaskState: %v", err)
	}

	loaded, ok := backend.GetTaskState(key)
	if !ok || loaded.Objective != "jsonl 目标" || loaded.Round != 3 {
		t.Fatalf("GetTaskState = %+v, ok=%v", loaded, ok)
	}

	// State is visible through the store directly too.
	direct, ok := memStore.GetTaskState(key)
	if !ok || direct.Objective != "jsonl 目标" {
		t.Fatalf("memory store GetTaskState = %+v, ok=%v", direct, ok)
	}

	if err := backend.SetTaskState(key, taskstate.State{}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if _, ok := backend.GetTaskState(key); ok {
		t.Fatal("zero state should clear task state")
	}

	invalid := newSessionTestTaskState(t, "无效")
	invalid.MaxRounds = 0
	if err := backend.SetTaskState(key, invalid); err == nil {
		t.Fatal("SetTaskState should propagate validation errors")
	}
}
