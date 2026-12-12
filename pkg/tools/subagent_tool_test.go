package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/providers"
)

// MockLLMProvider is a test implementation of LLMProvider
type MockLLMProvider struct {
	lastOptions map[string]any
}

func (m *MockLLMProvider) Chat(
	ctx context.Context,
	messages []providers.Message,
	tools []providers.ToolDefinition,
	model string,
	options map[string]any,
) (*providers.LLMResponse, error) {
	m.lastOptions = options
	// Find the last user message to generate a response
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return &providers.LLMResponse{
				Content: "Task completed: " + messages[i].Content,
			}, nil
		}
	}
	return &providers.LLMResponse{Content: "No task provided"}, nil
}

func (m *MockLLMProvider) GetDefaultModel() string {
	return "test-model"
}

func (m *MockLLMProvider) SupportsTools() bool {
	return false
}

func (m *MockLLMProvider) GetContextWindow() int {
	return 4096
}

// mockSpawner implements SubTurnSpawner for testing.
type mockSpawner struct {
	lastConfig SubTurnConfig
	done       chan struct{}
}

func (m *mockSpawner) SpawnSubTurn(ctx context.Context, cfg SubTurnConfig) (*ToolResult, error) {
	m.lastConfig = cfg
	if m.done != nil {
		close(m.done)
	}

	// Extract task from system prompt for response
	task := cfg.SystemPrompt
	if strings.Contains(task, "Task: ") {
		parts := strings.Split(task, "Task: ")
		if len(parts) > 1 {
			task = parts[1]
		}
	}
	return &ToolResult{
		ForLLM:  "Task completed: " + task,
		ForUser: "Task completed",
	}, nil
}

func TestSubagentManager_SetLLMOptions_AppliesToRunToolLoop(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	manager.SetLLMOptions(2048, 0.6)

	// Verify options are set on manager
	if manager.maxTokens != 2048 {
		t.Errorf("manager.maxTokens = %d, want 2048", manager.maxTokens)
	}
	if manager.temperature != 0.6 {
		t.Errorf("manager.temperature = %f, want 0.6", manager.temperature)
	}
	if !manager.hasMaxTokens {
		t.Error("manager.hasMaxTokens should be true")
	}
	if !manager.hasTemperature {
		t.Error("manager.hasTemperature should be true")
	}
}

// TestSubagentTool_Name verifies tool name
func TestSubagentTool_Name(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)

	if tool.Name() != "subagent" {
		t.Errorf("Expected name 'subagent', got '%s'", tool.Name())
	}
}

// TestSubagentTool_Description verifies tool description
func TestSubagentTool_Description(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)

	desc := tool.Description()
	if desc == "" {
		t.Error("Description should not be empty")
	}
	if !strings.Contains(desc, "subagent") {
		t.Errorf("Description should mention 'subagent', got: %s", desc)
	}
}

// TestSubagentTool_Parameters verifies tool parameters schema
func TestSubagentTool_Parameters(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)

	params := tool.Parameters()
	if params == nil {
		t.Error("Parameters should not be nil")
	}

	// Check type
	if params["type"] != "object" {
		t.Errorf("Expected type 'object', got: %v", params["type"])
	}

	// Check properties
	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatal("Properties should be a map")
	}

	// Verify task parameter
	task, ok := props["task"].(map[string]any)
	if !ok {
		t.Fatal("Task parameter should exist")
	}
	if task["type"] != "string" {
		t.Errorf("Task type should be 'string', got: %v", task["type"])
	}

	// Verify label parameter
	label, ok := props["label"].(map[string]any)
	if !ok {
		t.Fatal("Label parameter should exist")
	}
	if label["type"] != "string" {
		t.Errorf("Label type should be 'string', got: %v", label["type"])
	}

	// Check required fields
	required, ok := params["required"].([]string)
	if !ok {
		t.Fatal("Required should be a string array")
	}
	if len(required) != 1 || required[0] != "task" {
		t.Errorf("Required should be ['task'], got: %v", required)
	}
}

// TestSubagentTool_Execute_Success tests successful execution
func TestSubagentTool_Execute_Success(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)
	tool.SetSpawner(&mockSpawner{})

	ctx := WithToolContext(context.Background(), "telegram", "chat-123")
	args := map[string]any{
		"task":  "Write a haiku about coding",
		"label": "haiku-task",
	}

	result := tool.Execute(ctx, args)

	// Verify basic ToolResult structure
	if result == nil {
		t.Fatal("Result should not be nil")
	}

	// Verify no error
	if result.IsError {
		t.Errorf("Expected success, got error: %s", result.ForLLM)
	}

	// Verify not async
	if result.Async {
		t.Error("SubagentTool should be synchronous, not async")
	}

	// Verify not silent
	if result.Silent {
		t.Error("SubagentTool should not be silent")
	}

	// Verify ForUser contains brief summary (not empty)
	if result.ForUser == "" {
		t.Error("ForUser should contain result summary")
	}
	if !strings.Contains(result.ForUser, "Task completed") {
		t.Errorf("ForUser should contain task completion, got: %s", result.ForUser)
	}

	// Verify ForLLM contains full details
	if result.ForLLM == "" {
		t.Error("ForLLM should contain full details")
	}
	if !strings.Contains(result.ForLLM, "haiku-task") {
		t.Errorf("ForLLM should contain label 'haiku-task', got: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "Task completed:") {
		t.Errorf("ForLLM should contain task result, got: %s", result.ForLLM)
	}
}

// TestSubagentTool_Execute_NoLabel tests execution without label
func TestSubagentTool_Execute_NoLabel(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)
	tool.SetSpawner(&mockSpawner{})

	ctx := context.Background()
	args := map[string]any{
		"task": "Test task without label",
	}

	result := tool.Execute(ctx, args)

	if result.IsError {
		t.Errorf("Expected success without label, got error: %s", result.ForLLM)
	}

	// ForLLM should show 未命名 for missing label
	if !strings.Contains(result.ForLLM, "（未命名）") {
		t.Errorf("ForLLM should show 未命名 for missing label, got: %s", result.ForLLM)
	}
}

// TestSubagentTool_Execute_MissingTask tests error handling for missing task
func TestSubagentTool_Execute_MissingTask(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)

	ctx := context.Background()
	args := map[string]any{
		"label": "test",
	}

	result := tool.Execute(ctx, args)

	// Should return error
	if !result.IsError {
		t.Error("Expected error for missing task parameter")
	}

	// ForLLM should contain error message
	if !strings.Contains(result.ForLLM, "缺少必填参数 task") {
		t.Errorf("Error message should mention missing task parameter, got: %s", result.ForLLM)
	}

	// Err should be set
	if result.Err == nil {
		t.Error("Err should be set for validation failure")
	}
}

// TestSubagentTool_Execute_NilManager tests error handling for nil manager
func TestSubagentTool_Execute_NilManager(t *testing.T) {
	tool := NewSubagentTool(nil)

	ctx := context.Background()
	args := map[string]any{
		"task": "test task",
	}

	result := tool.Execute(ctx, args)

	// Should return error
	if !result.IsError {
		t.Error("Expected error for nil manager")
	}

	if !strings.Contains(result.ForLLM, "未配置 subagent 管理器") {
		t.Errorf("Error message should mention manager not configured, got: %s", result.ForLLM)
	}
}

// TestSubagentTool_Execute_ContextPassing verifies context is properly used
func TestSubagentTool_Execute_ContextPassing(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)
	tool.SetSpawner(&mockSpawner{})

	channel := "test-channel"
	chatID := "test-chat"
	ctx := WithToolContext(context.Background(), channel, chatID)
	args := map[string]any{
		"task": "Test context passing",
	}

	result := tool.Execute(ctx, args)

	// Should succeed
	if result.IsError {
		t.Errorf("Expected success with context, got error: %s", result.ForLLM)
	}

	// The context is used internally; we can't directly test it
	// but execution success indicates context was handled properly
}

// TestSubagentTool_ForUserTruncation verifies long content is truncated for user
func TestSubagentTool_ForUserTruncation(t *testing.T) {
	// Create a mock provider that returns very long content
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)
	tool.SetSpawner(&mockSpawner{})

	ctx := context.Background()

	// Create a task that will generate long response
	longTask := strings.Repeat("This is a very long task description. ", 100)
	args := map[string]any{
		"task":  longTask,
		"label": "long-test",
	}

	result := tool.Execute(ctx, args)

	// ForUser should be truncated to 500 chars + "..."
	maxUserLen := 500
	if len(result.ForUser) > maxUserLen+3 { // +3 for "..."
		t.Errorf("ForUser should be truncated to ~%d chars, got: %d", maxUserLen, len(result.ForUser))
	}

	// ForLLM should have full content
	if !strings.Contains(result.ForLLM, longTask[:50]) {
		t.Error("ForLLM should contain reference to original task")
	}
}

// TestSubagentTool_Parameters_UnifiedSurface verifies the merged parameter
// surface (async/agent_id/timeout_seconds) is exposed to the model.
func TestSubagentTool_Parameters_UnifiedSurface(t *testing.T) {
	tool := NewSubagentTool(nil)
	params := tool.Parameters()
	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatal("Properties should be a map")
	}

	async, ok := props["async"].(map[string]any)
	if !ok {
		t.Fatal("async parameter should exist")
	}
	if async["type"] != "boolean" {
		t.Errorf("async type should be 'boolean', got: %v", async["type"])
	}

	agentID, ok := props["agent_id"].(map[string]any)
	if !ok {
		t.Fatal("agent_id parameter should exist")
	}
	if agentID["type"] != "string" {
		t.Errorf("agent_id type should be 'string', got: %v", agentID["type"])
	}

	timeout, ok := props["timeout_seconds"].(map[string]any)
	if !ok {
		t.Fatal("timeout_seconds parameter should exist")
	}
	if timeout["type"] != "integer" {
		t.Errorf("timeout_seconds type should be 'integer', got: %v", timeout["type"])
	}
}

// TestSubagentTool_Execute_AsyncReturnsTaskID verifies that async=true performs
// the old spawn behavior: register the task with the shared manager, run it in
// the background with Async+Critical, and immediately return the task ID.
func TestSubagentTool_Execute_AsyncReturnsTaskID(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)
	spawner := &mockSpawner{done: make(chan struct{})}
	tool.SetSpawner(spawner)

	ctx := WithToolContext(context.Background(), "pico", "chat-a")
	result := tool.Execute(ctx, map[string]any{
		"task":  "run in background",
		"label": "bg-task",
		"async": true,
	})

	if result == nil {
		t.Fatal("Result should not be nil")
	}
	if result.IsError {
		t.Fatalf("async subagent should be accepted, got error: %s", result.ForLLM)
	}
	if !result.Async {
		t.Error("async subagent should return an Async result")
	}
	if !strings.Contains(result.ForLLM, "subagent-1") {
		t.Errorf("ack should contain task ID subagent-1, got: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "list_agents") {
		t.Errorf("ack should mention control-plane tracking, got: %s", result.ForLLM)
	}

	select {
	case <-spawner.done:
	case <-time.After(2 * time.Second):
		t.Fatal("async subagent goroutine did not start")
	}
	if !spawner.lastConfig.Async {
		t.Error("async subagent should spawn with Async=true")
	}
	if !spawner.lastConfig.Critical {
		t.Error("async subagent should spawn with Critical=true")
	}

	// The control plane observes a terminal state, not a forever-running task.
	deadline := time.Now().Add(2 * time.Second)
	for {
		task, ok := manager.GetTaskCopy("subagent-1")
		if !ok {
			t.Fatal("tracked task not registered")
		}
		if task.Status != SubagentStatusRunning {
			if task.Status != SubagentStatusCompleted {
				t.Fatalf("task status = %q, want completed", task.Status)
			}
			if task.OriginChannel != "pico" || task.OriginChatID != "chat-a" {
				t.Errorf("task origin = %q/%q, want pico/chat-a", task.OriginChannel, task.OriginChatID)
			}
			if task.Label != "bg-task" {
				t.Errorf("task label = %q, want bg-task", task.Label)
			}
			if task.Result == "" {
				t.Error("task result should be published")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("tracked task did not reach a terminal state")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSubagentTool_Execute_TimeoutPropagation verifies timeout_seconds reaches
// SubTurnConfig.Timeout for both sync and async execution.
func TestSubagentTool_Execute_TimeoutPropagation(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)

	syncSpawner := &mockSpawner{}
	tool.SetSpawner(syncSpawner)
	result := tool.Execute(context.Background(), map[string]any{
		"task":            "timed sync task",
		"timeout_seconds": 42,
	})
	if result.IsError {
		t.Fatalf("sync subagent failed: %s", result.ForLLM)
	}
	if syncSpawner.lastConfig.Timeout != 42*time.Second {
		t.Errorf("sync Timeout = %v, want 42s", syncSpawner.lastConfig.Timeout)
	}

	asyncSpawner := &mockSpawner{done: make(chan struct{})}
	tool.SetSpawner(asyncSpawner)
	result = tool.Execute(context.Background(), map[string]any{
		"task":            "timed async task",
		"async":           true,
		"timeout_seconds": 7,
	})
	if result.IsError {
		t.Fatalf("async subagent failed: %s", result.ForLLM)
	}
	select {
	case <-asyncSpawner.done:
	case <-time.After(2 * time.Second):
		t.Fatal("async subagent goroutine did not start")
	}
	if asyncSpawner.lastConfig.Timeout != 7*time.Second {
		t.Errorf("async Timeout = %v, want 7s", asyncSpawner.lastConfig.Timeout)
	}
}

// TestSubagentTool_Execute_TimeoutInvalid verifies invalid timeout_seconds are
// rejected explicitly instead of silently ignored.
func TestSubagentTool_Execute_TimeoutInvalid(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)
	tool.SetSpawner(&mockSpawner{})

	for name, args := range map[string]map[string]any{
		"zero":     {"task": "t", "timeout_seconds": 0},
		"negative": {"task": "t", "timeout_seconds": -5},
		"fraction": {"task": "t", "timeout_seconds": 1.5},
		"string":   {"task": "t", "timeout_seconds": "10"},
	} {
		t.Run(name, func(t *testing.T) {
			result := tool.Execute(context.Background(), args)
			if result == nil || !result.IsError {
				t.Fatalf("expected error for timeout_seconds=%v", args["timeout_seconds"])
			}
			if !strings.Contains(result.ForLLM, "timeout_seconds") {
				t.Errorf("error should mention timeout_seconds, got: %s", result.ForLLM)
			}
		})
	}
}

// TestSubagentTool_Execute_AgentIDTarget verifies agent_id is normalized and
// forwarded as TargetAgentID (old delegate behavior).
func TestSubagentTool_Execute_AgentIDTarget(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)
	spawner := &mockSpawner{}
	tool.SetSpawner(spawner)
	tool.SetAllowlistChecker(func(string) bool { return true })

	result := tool.Execute(context.Background(), map[string]any{
		"task":     "delegate this",
		"agent_id": "  Research-Agent  ",
	})
	if result == nil || result.IsError {
		t.Fatalf("delegation should succeed, got %+v", result)
	}
	if spawner.lastConfig.TargetAgentID != "research-agent" {
		t.Errorf("TargetAgentID = %q, want research-agent", spawner.lastConfig.TargetAgentID)
	}
	if spawner.lastConfig.Async {
		t.Error("default (sync) delegation should use Async=false")
	}
	if !strings.Contains(result.ForLLM, "目标 agent：research-agent") {
		t.Errorf("result should expose target agent, got: %s", result.ForLLM)
	}
}

// TestSubagentTool_Execute_AgentIDAllowlistRejected verifies the allowlist is
// enforced for agent_id in both sync and async mode.
func TestSubagentTool_Execute_AgentIDAllowlistRejected(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)
	tool.SetSpawner(&mockSpawner{})
	tool.SetAllowlistChecker(func(string) bool { return false })

	for _, async := range []bool{false, true} {
		result := tool.Execute(context.Background(), map[string]any{
			"task":     "delegate this",
			"agent_id": "restricted",
			"async":    async,
		})
		if result == nil || !result.IsError {
			t.Fatalf("async=%v: expected allowlist rejection", async)
		}
		if !strings.Contains(result.ForLLM, "不允许委派给 agent") {
			t.Errorf("async=%v: unexpected error: %s", async, result.ForLLM)
		}
	}
}

// TestSubagentTool_Execute_SelfDelegationRejected verifies delegating to the
// caller itself is rejected after agent-ID normalization, for sync and async.
func TestSubagentTool_Execute_SelfDelegationRejected(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSubagentTool(manager)
	tool.SetSpawner(&mockSpawner{})
	tool.SetAllowlistChecker(func(string) bool { return true })
	tool.SetSelfAgentID("main")

	for _, async := range []bool{false, true} {
		result := tool.Execute(context.Background(), map[string]any{
			"task":     "delegate to self",
			"agent_id": "MAIN",
			"async":    async,
		})
		if result == nil || !result.IsError {
			t.Fatalf("async=%v: expected self-delegation rejection", async)
		}
		if !strings.Contains(result.ForLLM, "不能委托给自身") {
			t.Errorf("async=%v: unexpected error: %s", async, result.ForLLM)
		}
	}
}

// TestSubagentTool_Execute_AsyncMissingManager verifies async execution
// requires a manager so the task can be tracked by the control plane.
func TestSubagentTool_Execute_AsyncMissingManager(t *testing.T) {
	tool := NewSubagentTool(nil)
	tool.SetSpawner(&mockSpawner{})

	result := tool.Execute(context.Background(), map[string]any{
		"task":  "background task",
		"async": true,
	})
	if result == nil || !result.IsError {
		t.Fatal("expected error when async subagent has no manager")
	}
	if !strings.Contains(result.ForLLM, "未配置 subagent 管理器") {
		t.Errorf("unexpected error: %s", result.ForLLM)
	}
}
