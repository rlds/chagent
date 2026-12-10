package integrationtools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/taskstate"
)

// todoEntry 描述一个待办清单写入口：旧 todo_write 或合并后的
// task_update{todos}。两者必须共享同一套校验与持久化行为。
type todoEntry struct {
	name string
	exec func(t *testing.T, env *taskTestEnv, args map[string]any) *ToolResult
}

func todoEntries() []todoEntry {
	return []todoEntry{
		{
			name: "todo_write",
			exec: func(_ *testing.T, env *taskTestEnv, args map[string]any) *ToolResult {
				return env.todo.Execute(env.humanCtx(), args)
			},
		},
		{
			name: "task_update_todos",
			exec: func(t *testing.T, env *taskTestEnv, args map[string]any) *ToolResult {
				return env.execUpdate(t, env.humanCtx(), args)
			},
		},
	}
}

func todoList(contentStatusPairs ...string) map[string]any {
	todos := make([]any, 0, len(contentStatusPairs)/2)
	for i := 0; i+1 < len(contentStatusPairs); i += 2 {
		todos = append(todos, map[string]any{
			"content": contentStatusPairs[i],
			"status":  contentStatusPairs[i+1],
		})
	}
	return map[string]any{"todos": todos}
}

// TestTaskUpdateTodosParity covers the todo_write behaviours that
// task_update{todos} must inherit: requiring a started task, replacing the
// whole list, MarkProgress bookkeeping, and the ordinal summary text.
func TestTaskUpdateTodosParity(t *testing.T) {
	for _, entry := range todoEntries() {
		t.Run(entry.name, func(t *testing.T) {
			env := newTaskTestEnv(t, nil)

			// Without task state the call must point at task_update start.
			result := entry.exec(t, env, todoList("步骤一", "pending"))
			if !result.IsError || !strings.Contains(result.ForLLM, "请先调用 task_update start") {
				t.Fatalf("without state = %q", result.ForLLM)
			}

			env.start(t)

			// MarkProgress must reset the no-progress bookkeeping.
			state := env.requireState(t)
			state.NoProgressRounds = 2
			state.BlockerRounds = 1
			state.BlockerFingerprint = "stale"
			env.setState(t, state)

			result = entry.exec(t, env, todoList(
				"步骤一", "completed",
				"步骤二", "in_progress",
				"步骤三", "pending",
			))
			if result.IsError {
				t.Fatalf("update todos: %s", result.ForLLM)
			}
			const want = "任务清单已更新：1 项待处理，1 项进行中，1 项已完成。"
			if strings.TrimSpace(result.ForLLM) != want {
				t.Fatalf("result = %q, want %q", result.ForLLM, want)
			}
			got := env.requireState(t)
			if len(got.Todos) != 3 ||
				got.Todos[0].Content != "步骤一" || got.Todos[0].Status != taskstate.TodoCompleted ||
				got.Todos[1].Status != taskstate.TodoInProgress ||
				got.Todos[2].Status != taskstate.TodoPending {
				t.Fatalf("todos = %+v", got.Todos)
			}
			if !got.LastProgressAt.Equal(env.now) {
				t.Fatalf("LastProgressAt = %v, want %v", got.LastProgressAt, env.now)
			}
			if got.NoProgressRounds != 0 || got.BlockerRounds != 0 || got.BlockerFingerprint != "" {
				t.Fatalf("MarkProgress not applied: %+v", got)
			}

			// The next call replaces the whole list, not appends to it.
			result = entry.exec(t, env, todoList("新步骤", "pending"))
			if result.IsError {
				t.Fatalf("replace todos: %s", result.ForLLM)
			}
			if !strings.Contains(result.ForLLM, "1 项待处理，0 项进行中，0 项已完成") {
				t.Fatalf("replace result = %q", result.ForLLM)
			}
			todos := env.requireState(t).Todos
			if len(todos) != 1 || todos[0].Content != "新步骤" {
				t.Fatalf("replaced todos = %+v", todos)
			}
		})
	}
}

// TestTaskUpdateTodosPhaseRules locks the phase gate shared with todo_write:
// active/paused/blocked are allowed, complete is rejected.
func TestTaskUpdateTodosPhaseRules(t *testing.T) {
	for _, entry := range todoEntries() {
		t.Run(entry.name, func(t *testing.T) {
			env := newTaskTestEnv(t, nil)
			env.start(t)

			if result := env.execUpdate(t, env.humanCtx(), map[string]any{"action": "pause"}); result.IsError {
				t.Fatalf("pause: %s", result.ForLLM)
			}
			if result := entry.exec(t, env, todoList("暂停时更新", "pending")); result.IsError {
				t.Fatalf("paused task: %s", result.ForLLM)
			}
			if result := env.execUpdate(t, env.humanCtx(), map[string]any{"action": "resume"}); result.IsError {
				t.Fatalf("resume: %s", result.ForLLM)
			}

			// blocked tasks accept todo updates too.
			state := env.requireState(t)
			state.Phase = taskstate.PhaseBlocked
			state.BlockedReason = &taskstate.BlockedReason{
				Code:    taskstate.BlockedCodeModelReported,
				Message: "等待外部条件",
			}
			state.BlockerRounds = 3
			state.BlockerFingerprint = state.BlockedReason.Fingerprint()
			state.BlockerLastRound = state.Round
			env.setState(t, state)
			if result := entry.exec(t, env, todoList("阻塞时更新", "in_progress")); result.IsError {
				t.Fatalf("blocked task: %s", result.ForLLM)
			}

			if result := env.execUpdate(t, env.humanCtx(), map[string]any{"action": "resume"}); result.IsError {
				t.Fatalf("resume blocked: %s", result.ForLLM)
			}
			if result := env.execUpdate(t, env.humanCtx(), map[string]any{
				"action":   "complete",
				"evidence": []any{"go test ./pkg/tools/integration/ 通过"},
			}); result.IsError {
				t.Fatalf("complete: %s", result.ForLLM)
			}

			result := entry.exec(t, env, todoList("完成后更新", "pending"))
			if !result.IsError || !strings.Contains(result.ForLLM, "任务已完成") {
				t.Fatalf("complete task = %q, want phase rejection", result.ForLLM)
			}
			if got := env.requireState(t); len(got.Todos) != 1 || got.Todos[0].Content != "阻塞时更新" {
				t.Fatalf("rejected update must not change todos: %+v", got.Todos)
			}
		})
	}
}

// TestTaskUpdateTodosParallelPolicy mirrors todo_write's parallel in_progress
// policy and the AllowParallelInProgress override.
func TestTaskUpdateTodosParallelPolicy(t *testing.T) {
	parallel := todoList("并行一", "in_progress", "并行二", "in_progress")
	const want = "最多只能有一个 in_progress（当前 2 个）"

	for _, entry := range todoEntries() {
		t.Run(entry.name, func(t *testing.T) {
			env := newTaskTestEnv(t, nil)
			env.start(t)
			result := entry.exec(t, env, parallel)
			if !result.IsError || !strings.Contains(result.ForLLM, want) {
				t.Fatalf("parallel rejection = %q", result.ForLLM)
			}
			if got := env.requireState(t); len(got.Todos) != 0 {
				t.Fatalf("rejected parallel list must not persist: %+v", got.Todos)
			}
		})
	}

	allowed := newTaskTestEnv(t, func(opts *TaskToolOptions) {
		opts.AllowParallelInProgress = true
	})
	allowed.start(t)
	// The override also applies to the merged entry point.
	if result := allowed.execUpdate(t, allowed.humanCtx(), parallel); result.IsError {
		t.Fatalf("AllowParallelInProgress task_update: %s", result.ForLLM)
	}
	if got := allowed.requireState(t); len(got.Todos) != 2 {
		t.Fatalf("todos = %+v", got.Todos)
	}
}

// TestTaskUpdateTodosValidation verifies task_update{todos} rejects malformed
// lists exactly like todo_write and leaves persisted state untouched.
func TestTaskUpdateTodosValidation(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
	}{
		{"duplicate", map[string]any{"todos": []any{
			map[string]any{"content": "重复", "status": "pending"},
			map[string]any{"content": " 重复 ", "status": "completed"},
		}}},
		{"blank content", todoList("   ", "pending")},
		{"missing content", map[string]any{"todos": []any{
			map[string]any{"status": "pending"},
		}}},
		{"invalid status", todoList("无效状态", "done")},
		{"empty list", map[string]any{"todos": []any{}}},
		{"nil todos", map[string]any{"todos": nil}},
		{"wrong todos type", map[string]any{"todos": "not-an-array"}},
		{"wrong item type", map[string]any{"todos": []any{"not-an-object"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTaskTestEnv(t, nil)
			env.start(t)
			result := env.execUpdate(t, env.humanCtx(), tc.args)
			if !result.IsError || !strings.Contains(result.ForLLM, "无效待办") {
				t.Fatalf("error = %q, want 无效待办", result.ForLLM)
			}
			if got := env.requireState(t); len(got.Todos) != 0 {
				t.Fatalf("invalid list must not persist: %+v", got.Todos)
			}
		})
	}
}

// TestTaskUpdateTodosAcceptsTypedSlices mirrors getTodoArgs' tolerance for
// []map[string]any (in-process callers, not just JSON-decoded []any).
func TestTaskUpdateTodosAcceptsTypedSlices(t *testing.T) {
	env := newTaskTestEnv(t, nil)
	env.start(t)
	result := env.execUpdate(t, env.humanCtx(), map[string]any{
		"todos": []map[string]any{
			{"content": "类型化切片", "status": "in_progress"},
		},
	})
	if result.IsError {
		t.Fatalf("typed slice: %s", result.ForLLM)
	}
	if got := env.requireState(t); len(got.Todos) != 1 || got.Todos[0].Content != "类型化切片" {
		t.Fatalf("todos = %+v", got.Todos)
	}
}

// TestTaskUpdateTodosRejectsCombinedAction keeps the two modes unambiguous:
// a call is either a task action or a todo list replacement.
func TestTaskUpdateTodosRejectsCombinedAction(t *testing.T) {
	env := newTaskTestEnv(t, nil)
	env.start(t)

	for _, action := range []string{"pause", "complete", "start", "resume", "block"} {
		result := env.execUpdate(t, env.humanCtx(), map[string]any{
			"action": action,
			"todos": []any{
				map[string]any{"content": "步骤", "status": "pending"},
			},
		})
		if !result.IsError || !strings.Contains(result.ForLLM, "不能与 `action` 同时使用") {
			t.Fatalf("action=%s result = %q", action, result.ForLLM)
		}
	}
	if got := env.requireState(t); got.Phase != taskstate.PhaseActive || len(got.Todos) != 0 {
		t.Fatalf("combined call must not mutate state: %+v", got)
	}

	// An empty action is treated as absent and only the todo list is written.
	result := env.execUpdate(t, env.humanCtx(), map[string]any{
		"action": "",
		"todos": []any{
			map[string]any{"content": "空 action", "status": "pending"},
		},
	})
	if result.IsError {
		t.Fatalf("empty action with todos: %s", result.ForLLM)
	}
	if got := env.requireState(t); len(got.Todos) != 1 {
		t.Fatalf("todos = %+v", got.Todos)
	}
}

// TestTaskUpdateWithoutActionOrTodos verifies the merged tool still returns a
// clear diagnostic instead of silently doing nothing.
func TestTaskUpdateWithoutActionOrTodos(t *testing.T) {
	env := newTaskTestEnv(t, nil)
	env.start(t)
	result := env.execUpdate(t, env.humanCtx(), map[string]any{})
	if !result.IsError || !strings.Contains(result.ForLLM, "`action` 不能为空") ||
		!strings.Contains(result.ForLLM, "todos") {
		t.Fatalf("empty call = %q", result.ForLLM)
	}
}

// TestTaskUpdateTodosSessionAndStore guards the shared resolve() path.
func TestTaskUpdateTodosSessionAndStore(t *testing.T) {
	env := newTaskTestEnv(t, nil)

	noSession := context.Background()
	result := env.update.Execute(noSession, todoList("步骤", "pending"))
	if !result.IsError || !strings.Contains(result.ForLLM, "需要所属的 agent session") {
		t.Fatalf("without session = %q", result.ForLLM)
	}

	unsupported := NewTaskUpdateTool(TaskToolOptions{Sessions: unsupportedSessionStore{}})
	result = unsupported.Execute(
		WithToolSessionContext(context.Background(), "main", "s1", nil),
		todoList("步骤", "pending"),
	)
	if !result.IsError || !strings.Contains(result.ForLLM, "不支持任务状态") {
		t.Fatalf("unsupported store = %q", result.ForLLM)
	}
}

// TestTaskUpdateTodosUsesInjectedClock ensures the merged path honours the
// TaskToolOptions.Now override (same as todo_write).
func TestTaskUpdateTodosUsesInjectedClock(t *testing.T) {
	env := newTaskTestEnv(t, nil)
	env.start(t)

	want := time.Date(2026, 11, 2, 9, 30, 0, 0, time.FixedZone("CST", 8*3600))
	env.now = want
	if result := env.execUpdate(t, env.humanCtx(), todoList("时钟", "pending")); result.IsError {
		t.Fatalf("todos: %s", result.ForLLM)
	}
	if got := env.requireState(t).LastProgressAt; !got.Equal(want) {
		t.Fatalf("LastProgressAt = %v, want %v", got, want)
	}
}
