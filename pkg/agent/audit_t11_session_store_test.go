package agent

// T-11 / CHA-101 回归：会话持久化只有一套实现（JSONL）。
// 覆盖：初始化返回 JSONL 后端、旧 JSON 会话可迁移、任务状态跨实例持久化。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/session"
	"github.com/rlds/chagent/pkg/taskstate"
)

func TestAuditT11InitSessionStoreReturnsJSONLBackend(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	store, err := initSessionStore(dir)
	if err != nil {
		t.Fatalf("initSessionStore(%s): %v", dir, err)
	}
	defer store.Close()

	if _, ok := store.(*session.JSONLBackend); !ok {
		t.Fatalf("会话存储必须是 JSONLBackend（唯一持久化实现），实际 %T", store)
	}
}

func TestAuditT11LegacyJSONMigratedOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := map[string]any{
		"key":     "agent:legacy:chat",
		"summary": "旧摘要",
		"created": time.Now().Add(-time.Hour),
		"updated": time.Now().Add(-time.Minute),
		"messages": []map[string]any{
			{"role": "user", "content": "旧消息"},
		},
	}
	raw, _ := json.Marshal(legacy)
	legacyPath := filepath.Join(dir, "agent_legacy_chat.json")
	if err := os.WriteFile(legacyPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := initSessionStore(dir)
	if err != nil {
		t.Fatalf("initSessionStore: %v", err)
	}
	history := store.GetHistory("agent:legacy:chat")
	_ = store.Close()
	if len(history) != 1 || history[0].Content != "旧消息" {
		t.Fatalf("旧 JSON 会话未被迁移到 JSONL: %+v", history)
	}
	if got := store.GetSummary("agent:legacy:chat"); got != "旧摘要" {
		t.Fatalf("旧摘要丢失: %q", got)
	}
	// 迁移后原文件应被标记，避免下次重复导入。
	if _, statErr := os.Stat(legacyPath); statErr == nil {
		t.Fatal("迁移后旧 JSON 应被重命名（不应再以原名存在）")
	}
}

func TestAuditT11TaskStatePersistsAcrossRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")

	store, err := initSessionStore(dir)
	if err != nil {
		t.Fatalf("initSessionStore: %v", err)
	}
	taskStore, ok := store.(session.TaskStateStore)
	if !ok {
		t.Fatalf("会话存储必须支持任务状态持久化，实际 %T", store)
	}
	state, err := taskstate.New("跨重启目标", 10, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("taskstate.New: %v", err)
	}
	state.Todos = []taskstate.Todo{{Content: "步骤", Status: taskstate.TodoPending}}
	key := "agent:restart:chat"
	if err := taskStore.SetTaskState(key, state); err != nil {
		t.Fatalf("SetTaskState: %v", err)
	}
	store.AddFullMessage(key, providers.Message{Role: "user", Content: "hello"})
	if err := store.Save(key); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_ = store.Close()

	// 模拟进程重启：同一目录重新初始化。
	restarted, err := initSessionStore(dir)
	if err != nil {
		t.Fatalf("restart initSessionStore: %v", err)
	}
	defer restarted.Close()
	restartedTaskStore := restarted.(session.TaskStateStore)
	loaded, ok := restartedTaskStore.GetTaskState(key)
	if !ok || loaded.Objective != "跨重启目标" || len(loaded.Todos) != 1 {
		t.Fatalf("重启后任务状态丢失: %+v ok=%v", loaded, ok)
	}
	if history := restarted.GetHistory(key); len(history) != 1 || history[0].Content != "hello" {
		t.Fatalf("重启后会话历史丢失: %+v", history)
	}

}
