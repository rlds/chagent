package goal

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rlds/chagent/pkg/tools"
	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

func newGoalToolEnv(t *testing.T) (*Manager, *GoalTool) {
	t.Helper()
	m := NewManager(t.TempDir())
	return m, NewGoalTool(m)
}

func runGoalTool(t *testing.T, tool toolshared.Tool, args map[string]any) *toolshared.ToolResult {
	t.Helper()
	return tool.Execute(context.Background(), args)
}

func decodeGoalView(t *testing.T, result *toolshared.ToolResult) goalView {
	t.Helper()
	if result.IsError {
		t.Fatalf("unexpected tool error: %s", result.ForLLM)
	}
	var envelope goalEnvelope
	if err := json.Unmarshal([]byte(result.ForLLM), &envelope); err != nil {
		t.Fatalf("decode goal envelope: %v\n%s", err, result.ForLLM)
	}
	if envelope.Goal == nil {
		t.Fatalf("goal envelope has nil goal: %s", result.ForLLM)
	}
	return *envelope.Goal
}

func decodeListEnvelope(t *testing.T, result *toolshared.ToolResult) goalListEnvelope {
	t.Helper()
	if result.IsError {
		t.Fatalf("unexpected tool error: %s", result.ForLLM)
	}
	var envelope goalListEnvelope
	if err := json.Unmarshal([]byte(result.ForLLM), &envelope); err != nil {
		t.Fatalf("decode list envelope: %v\n%s", err, result.ForLLM)
	}
	return envelope
}

func createViaGoalTool(t *testing.T, tool *GoalTool, objective, note string) goalView {
	t.Helper()
	args := map[string]any{"action": "create", "objective": objective}
	if note != "" {
		args["note"] = note
	}
	return decodeGoalView(t, runGoalTool(t, tool, args))
}

func TestGoalToolSchemaAndMetadata(t *testing.T) {
	_, tool := newGoalToolEnv(t)

	if got := tool.Name(); got != "goal" {
		t.Fatalf("Name() = %q, want goal", got)
	}
	desc := tool.Description()
	for _, want := range []string{"create", "get", "update", "list", "objective", "complete", "blocked"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("Description() missing %q: %q", want, desc)
		}
	}

	params := tool.Parameters()
	if params["type"] != "object" {
		t.Fatalf("Parameters type = %v", params["type"])
	}
	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatal("Parameters missing properties")
	}
	for _, key := range []string{"action", "id", "objective", "note", "status", "evidence", "limit"} {
		if _, ok := props[key]; !ok {
			t.Fatalf("Parameters missing property %q", key)
		}
	}
	action, _ := props["action"].(map[string]any)
	enum, _ := action["enum"].([]string)
	if strings.Join(enum, ",") != "create,get,update,list" {
		t.Fatalf("action enum = %v", enum)
	}
	status, _ := props["status"].(map[string]any)
	statusEnum, _ := status["enum"].([]string)
	if strings.Join(statusEnum, ",") != "active,complete,blocked" {
		t.Fatalf("status enum = %v", statusEnum)
	}
	required, _ := params["required"].([]string)
	if len(required) != 1 || required[0] != "action" {
		t.Fatalf("required = %v, want [action]", required)
	}

	var asTool toolshared.Tool = tool
	provider, ok := asTool.(toolshared.PromptMetadataProvider)
	if !ok {
		t.Fatal("goal tool does not implement PromptMetadataProvider")
	}
	want := toolshared.PromptMetadata{Layer: "capability", Slot: "tooling", Source: "tool_registry:native"}
	if got := provider.PromptMetadata(); got != want {
		t.Fatalf("PromptMetadata = %+v, want %+v", got, want)
	}
}

func TestGoalToolActionsEndToEnd(t *testing.T) {
	ws := t.TempDir()
	manager := NewManager(ws)
	tool := NewGoalTool(manager)

	created := createViaGoalTool(t, tool, "ship merged goal tool", "initial")
	if created.ID == "" || created.Status != StatusActive {
		t.Fatalf("created = %+v", created)
	}
	if created.Objective != "ship merged goal tool" || created.Note != "initial" {
		t.Fatalf("created content = %+v", created)
	}

	fetched := decodeGoalView(t, runGoalTool(t, tool, map[string]any{"action": "get", "id": created.ID}))
	if fetched.ID != created.ID || fetched.Objective != created.Objective {
		t.Fatalf("fetched = %+v, want %+v", fetched, created)
	}

	// get without id returns the list, exactly like the old get_goal.
	list := decodeListEnvelope(t, runGoalTool(t, tool, map[string]any{"action": "get"}))
	if list.Count != 1 || list.Truncated || len(list.Goals) != 1 || list.Goals[0].ID != created.ID {
		t.Fatalf("get list = %+v", list)
	}
	// explicit list action returns the same list shape.
	list = decodeListEnvelope(t, runGoalTool(t, tool, map[string]any{"action": "list"}))
	if list.Count != 1 || len(list.Goals) != 1 || list.Limit != defaultListLimit {
		t.Fatalf("list = %+v", list)
	}

	updated := decodeGoalView(t, runGoalTool(t, tool, map[string]any{
		"action":   "update",
		"id":       created.ID,
		"status":   StatusComplete,
		"evidence": []any{"go test ./pkg/tools/goal/... PASS"},
	}))
	if updated.Status != StatusComplete || len(updated.Evidence) != 1 {
		t.Fatalf("updated = %+v", updated)
	}

	// Storage contract is unchanged: <workspace>/state/goals/<id>.json.
	if _, err := os.Stat(filepath.Join(ws, "state", "goals", created.ID+".json")); err != nil {
		t.Fatalf("persisted goal file: %v", err)
	}

	// A fresh manager (process restart) sees the same goal.
	restarted := NewGoalTool(NewManager(ws))
	durable := decodeGoalView(t, runGoalTool(t, restarted, map[string]any{"action": "get", "id": created.ID}))
	if durable.Status != StatusComplete {
		t.Fatalf("goal not durable across managers: %+v", durable)
	}
}

func TestGoalToolActionValidation(t *testing.T) {
	_, tool := newGoalToolEnv(t)
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing action", map[string]any{}, "需要 action"},
		{"empty action", map[string]any{"action": "  "}, "需要 action"},
		{"unknown action", map[string]any{"action": "delete"}, "无效 action"},
		{"non-string action", map[string]any{"action": 42}, "action 必须是字符串"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := runGoalTool(t, tool, tc.args)
			if !result.IsError || !strings.Contains(result.ForLLM, tc.want) {
				t.Fatalf("result = %q, want %q", result.ForLLM, tc.want)
			}
		})
	}
}

func TestGoalToolCreateValidation(t *testing.T) {
	_, tool := newGoalToolEnv(t)
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing objective", map[string]any{"action": "create"}, "goal_invalid_argument"},
		{"blank objective", map[string]any{"action": "create", "objective": "  "}, "goal_invalid_argument"},
		{"non-string objective", map[string]any{"action": "create", "objective": 42}, "objective 必须是字符串"},
		{"non-string note", map[string]any{"action": "create", "objective": "x", "note": 42}, "note 必须是字符串"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := runGoalTool(t, tool, tc.args)
			if !result.IsError || !strings.Contains(result.ForLLM, tc.want) {
				t.Fatalf("result = %q, want %q", result.ForLLM, tc.want)
			}
		})
	}
}

func TestGoalToolGetScenarios(t *testing.T) {
	manager, tool := newGoalToolEnv(t)

	// Unknown but well-formed id.
	if result := runGoalTool(t, tool, map[string]any{"action": "get", "id": "goal-000001-deadbeef"}); !result.IsError ||
		!strings.Contains(result.ForLLM, "goal_not_found") {
		t.Fatalf("get unknown = %q", result.ForLLM)
	}

	// Corrupt file: both single get and list diagnostics (migrated from
	// the old get_goal corrupt-file cases).
	if err := os.MkdirAll(manager.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manager.Dir(), "goal-000001-badc0ffe.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if result := runGoalTool(t, tool, map[string]any{"action": "get", "id": "goal-000001-badc0ffe"}); !result.IsError ||
		!strings.Contains(result.ForLLM, "goal_corrupt") {
		t.Fatalf("get corrupt = %q", result.ForLLM)
	}
	list := decodeListEnvelope(t, runGoalTool(t, tool, map[string]any{"action": "list"}))
	if list.Count != 0 || len(list.Skipped) != 1 || !strings.Contains(list.Skipped[0].Reason, "goal_corrupt") {
		t.Fatalf("list with corrupt file = %+v", list)
	}

	// limit diagnostics and clamping (same as old get_goal).
	if result := runGoalTool(t, tool, map[string]any{"action": "get", "limit": "many"}); !result.IsError ||
		!strings.Contains(result.ForLLM, "limit 必须是整数") {
		t.Fatalf("get bad limit = %q", result.ForLLM)
	}
	for i := 0; i < 23; i++ {
		if _, err := manager.Create(fmt.Sprintf("objective-%02d", i), ""); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	limited := decodeListEnvelope(t, runGoalTool(t, tool, map[string]any{"action": "list", "limit": 5}))
	if limited.Count != 23 || !limited.Truncated || len(limited.Goals) != 5 || limited.Limit != 5 {
		t.Fatalf("limited list = %+v", limited)
	}
	capped := decodeListEnvelope(t, runGoalTool(t, tool, map[string]any{"action": "get", "limit": 999}))
	if capped.Limit != ListLimit || capped.Count != 23 || capped.Truncated {
		t.Fatalf("capped list = %+v", capped)
	}
	defaulted := decodeListEnvelope(t, runGoalTool(t, tool, map[string]any{"action": "get"}))
	if defaulted.Limit != defaultListLimit || !defaulted.Truncated || len(defaulted.Goals) != defaultListLimit {
		t.Fatalf("default list = %+v", defaulted)
	}
}

func TestGoalToolUpdateLifecycleAndValidation(t *testing.T) {
	_, tool := newGoalToolEnv(t)
	created := createViaGoalTool(t, tool, "目标", "")

	// id validation.
	if result := runGoalTool(t, tool, map[string]any{"action": "update"}); !result.IsError ||
		!strings.Contains(result.ForLLM, "需要非空 id") {
		t.Fatalf("update without id = %q", result.ForLLM)
	}
	if result := runGoalTool(t, tool, map[string]any{"action": "update", "id": "  "}); !result.IsError ||
		!strings.Contains(result.ForLLM, "需要非空 id") {
		t.Fatalf("update blank id = %q", result.ForLLM)
	}

	// No-op updates and invalid statuses reuse old validation.
	if result := runGoalTool(t, tool, map[string]any{"action": "update", "id": created.ID}); !result.IsError ||
		!strings.Contains(result.ForLLM, "goal_invalid_argument") {
		t.Fatalf("no-op update = %q", result.ForLLM)
	}
	if result := runGoalTool(t, tool, map[string]any{"action": "update", "id": created.ID, "status": "done"}); !result.IsError ||
		!strings.Contains(result.ForLLM, "goal_invalid_status") {
		t.Fatalf("invalid status = %q", result.ForLLM)
	}
	if result := runGoalTool(t, tool, map[string]any{"action": "update", "id": "../escape", "status": StatusActive}); !result.IsError ||
		!strings.Contains(result.ForLLM, "goal_invalid_id") {
		t.Fatalf("path escape = %q", result.ForLLM)
	}
	if result := runGoalTool(t, tool, map[string]any{"action": "update", "id": "goal-000001-deadbeef", "note": "x"}); !result.IsError ||
		!strings.Contains(result.ForLLM, "goal_not_found") {
		t.Fatalf("unknown id = %q", result.ForLLM)
	}
	if result := runGoalTool(t, tool, map[string]any{"action": "update", "id": created.ID, "evidence": []any{42}}); !result.IsError ||
		!strings.Contains(result.ForLLM, "必须是字符串") {
		t.Fatalf("non-string evidence = %q", result.ForLLM)
	}

	// complete/blocked require note or evidence.
	if result := runGoalTool(t, tool, map[string]any{"action": "update", "id": created.ID, "status": StatusComplete}); !result.IsError ||
		!strings.Contains(result.ForLLM, "goal_missing_evidence") {
		t.Fatalf("complete without evidence = %q", result.ForLLM)
	}
	blocked := decodeGoalView(t, runGoalTool(t, tool, map[string]any{
		"action": "update", "id": created.ID, "status": StatusBlocked, "note": "缺少外部凭据",
	}))
	if blocked.Status != StatusBlocked || blocked.Note != "缺少外部凭据" {
		t.Fatalf("blocked = %+v", blocked)
	}
	// blocked cannot jump straight to complete.
	if result := runGoalTool(t, tool, map[string]any{
		"action": "update", "id": created.ID, "status": StatusComplete, "evidence": []any{"done"},
	}); !result.IsError || !strings.Contains(result.ForLLM, "goal_invalid_transition") {
		t.Fatalf("blocked->complete = %q", result.ForLLM)
	}
	reopened := decodeGoalView(t, runGoalTool(t, tool, map[string]any{
		"action": "update", "id": created.ID, "status": StatusActive,
	}))
	if reopened.Status != StatusActive {
		t.Fatalf("reopened = %+v", reopened)
	}

	// append-only evidence and note replacement.
	updated := decodeGoalView(t, runGoalTool(t, tool, map[string]any{
		"action": "update", "id": created.ID, "note": "新备注", "evidence": []any{"e1", "e1"},
	}))
	if updated.Note != "新备注" || len(updated.Evidence) != 1 || updated.Evidence[0] != "e1" {
		t.Fatalf("updated = %+v", updated)
	}

	completed := decodeGoalView(t, runGoalTool(t, tool, map[string]any{
		"action": "update", "id": created.ID, "status": StatusComplete,
	}))
	if completed.Status != StatusComplete {
		t.Fatalf("completed = %+v", completed)
	}
	// complete is terminal for any further update.
	if result := runGoalTool(t, tool, map[string]any{
		"action": "update", "id": created.ID, "status": StatusActive,
	}); !result.IsError || !strings.Contains(result.ForLLM, "goal_terminal") {
		t.Fatalf("complete->active = %q", result.ForLLM)
	}
	if result := runGoalTool(t, tool, map[string]any{
		"action": "update", "id": created.ID, "note": "after complete",
	}); !result.IsError || !strings.Contains(result.ForLLM, "goal_terminal") {
		t.Fatalf("note after complete = %q", result.ForLLM)
	}
}

func TestGoalToolNilManager(t *testing.T) {
	for name, tool := range map[string]*GoalTool{
		"nil manager":     NewGoalTool(nil),
		"empty workspace": NewGoalTool(NewManager("")),
	} {
		result := runGoalTool(t, tool, map[string]any{"action": "create", "objective": "x"})
		if !result.IsError || !strings.Contains(result.ForLLM, "goal manager 未初始化") {
			t.Fatalf("%s = %q", name, result.ForLLM)
		}
	}
}

func TestGoalToolConcurrentUse(t *testing.T) {
	_, tool := newGoalToolEnv(t)
	const workers = 8
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			result := tool.Execute(context.Background(), map[string]any{
				"action": "create", "objective": fmt.Sprintf("concurrent-%d", index),
			})
			if result.IsError {
				t.Errorf("create %d: %s", index, result.ForLLM)
			}
		}(i)
	}
	wg.Wait()
	list := decodeListEnvelope(t, runGoalTool(t, tool, map[string]any{"action": "list", "limit": ListLimit}))
	if list.Count != workers {
		t.Fatalf("count = %d, want %d", list.Count, workers)
	}
	if len(list.Skipped) != 0 {
		t.Fatalf("skipped = %#v", list.Skipped)
	}
}

func TestRegisterMerged(t *testing.T) {
	registry := tools.NewToolRegistry()
	manager := NewManager(t.TempDir())
	RegisterMerged(registry, manager)

	if got := registry.List(); len(got) != 1 || got[0] != "goal" {
		t.Fatalf("registry = %v, want [goal]", got)
	}
	registered, ok := registry.Get("goal")
	if !ok || registered.Name() != "goal" {
		t.Fatalf("registry missing goal tool: %+v", registered)
	}
	for _, legacy := range []string{"create_goal", "get_goal", "update_goal"} {
		if _, ok := registry.Get(legacy); ok {
			t.Fatalf("legacy tool %q must not be registered by RegisterMerged", legacy)
		}
	}

	RegisterMerged(nil, manager)  // nil registry is a no-op
	RegisterMerged(registry, nil) // nil manager is a no-op
	if got := len(registry.List()); got != 1 {
		t.Fatalf("registry changed by no-op RegisterMerged: %d tools", got)
	}
}

func TestGoalToolResultShapeIsJSONOrError(t *testing.T) {
	_, tool := newGoalToolEnv(t)
	created := createViaGoalTool(t, tool, "目标", "")
	results := []*toolshared.ToolResult{
		runGoalTool(t, tool, map[string]any{"action": "get", "id": created.ID}),
		runGoalTool(t, tool, map[string]any{"action": "list"}),
		runGoalTool(t, tool, map[string]any{"action": "update", "id": created.ID, "note": "x"}),
		runGoalTool(t, tool, map[string]any{"action": "nope"}),
	}
	for i, result := range results {
		if result.IsError {
			if !strings.HasPrefix(result.ForLLM, "错误：") {
				t.Fatalf("result %d error prefix = %q", i, result.ForLLM)
			}
			continue
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(result.ForLLM), &decoded); err != nil {
			t.Fatalf("result %d is not JSON: %v\n%s", i, err, result.ForLLM)
		}
		if _, ok := decoded["goal"]; !ok {
			if _, listOK := decoded["goals"]; !listOK {
				t.Fatalf("result %d missing goal/goals key: %s", i, result.ForLLM)
			}
		}
	}
}
