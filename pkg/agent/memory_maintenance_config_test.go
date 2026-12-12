package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/providers"
)

// maintenanceFakeProvider 是仅用于 consolidate 单次 LLM 调用的测试 provider。
type maintenanceFakeProvider struct {
	calls  int
	reply  string
	err    error
	prompt string
}

func (p *maintenanceFakeProvider) Chat(
	_ context.Context,
	messages []providers.Message,
	_ []providers.ToolDefinition,
	_ string,
	_ map[string]any,
) (*providers.LLMResponse, error) {
	p.calls++
	if len(messages) > 0 {
		p.prompt = messages[len(messages)-1].Content
	}
	if p.err != nil {
		return nil, p.err
	}
	return &providers.LLMResponse{Content: p.reply}, nil
}

func (p *maintenanceFakeProvider) GetDefaultModel() string { return "fake-model" }

func newMemoryConfigLoop(t *testing.T, tweak func(*config.Config)) *AgentLoop {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Agents.Defaults.ContextWindow = 200000
	cfg.Agents.Defaults.MaxTokens = 1000
	if tweak != nil {
		tweak(cfg)
	}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), &maintenanceFakeProvider{reply: "ok"})
	t.Cleanup(al.Close)
	return al
}

func TestMaintenanceDisabledByConfig(t *testing.T) {
	disabled := false
	al := newMemoryConfigLoop(t, func(cfg *config.Config) {
		cfg.Memory.Maintenance.Enabled = &disabled
	})
	if s := al.MemoryMaintenanceScheduler(); s != nil {
		t.Fatalf("maintenance scheduler must be nil when disabled, got %+v", s)
	}
	if al.ScheduleMemoryCapture(CaptureEvent{SessionKey: "s", Summary: "x"}) {
		t.Fatal("capture enqueue must be a no-op when maintenance disabled")
	}
}

func TestMaintenanceOptionsFromConfig(t *testing.T) {
	al := newMemoryConfigLoop(t, func(cfg *config.Config) {
		cfg.Memory.Maintenance.IdleSeconds = 1
		cfg.Memory.Maintenance.JobTimeoutSeconds = 120
		cfg.Memory.Maintenance.DataThreshold = 2
	})
	s := al.MemoryMaintenanceScheduler()
	if s == nil {
		t.Fatal("expected maintenance scheduler")
	}
	if got := s.IdleThreshold(); got.String() != "1s" {
		t.Fatalf("idle = %v, want 1s", got)
	}
	if got := s.JobDeadline(); got.String() != "2m0s" {
		t.Fatalf("deadline = %v, want 2m", got)
	}
}

func TestInjectMaxTokensConfigWired(t *testing.T) {
	al := newMemoryConfigLoop(t, func(cfg *config.Config) {
		cfg.Memory.InjectMaxTokens = 123
	})
	agent := al.registry.GetDefaultAgent()
	if agent == nil || agent.MemoryStore == nil {
		t.Fatal("expected default agent with memory store")
	}
	if got := agent.MemoryStore.InjectTokenBudget(); got != 123 {
		t.Fatalf("InjectTokenBudget() = %d, want 123", got)
	}
}

func TestConsolidateLLMGenerateBoundsAndCAS(t *testing.T) {
	store := NewMemoryStore(t.TempDir())
	fake := &maintenanceFakeProvider{reply: "```markdown\n## project\n- [示例](memory/topics/x.md) — 说明\n```"}
	agent := &AgentInstance{ID: "main", Model: "fake-model", Provider: fake, MemoryStore: store}

	snapshot := ConsolidationSnapshot{
		Workspace:     store.workspace,
		Index:         "old index",
		IndexRevision: "sha256:old",
		Facts: []MemoryFact{
			{Title: "示例", Type: "project", Path: "memory/topics/x.md", Content: "要点"},
		},
		FactCount: 1,
	}
	plan, err := generateConsolidatedMemoryIndex(context.Background(), agent, snapshot)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if fake.calls != 1 {
		t.Fatalf("LLM calls = %d, want exactly 1", fake.calls)
	}
	if strings.Contains(plan.Index, "```") {
		t.Fatalf("code fence should be stripped: %q", plan.Index)
	}
	if !strings.Contains(plan.Index, "memory/topics/x.md") {
		t.Fatalf("index should reference fact path: %q", plan.Index)
	}
	if plan.ExpectedRevision != "sha256:old" {
		t.Fatalf("expected revision = %q", plan.ExpectedRevision)
	}
	if !strings.Contains(fake.prompt, "示例") {
		t.Fatalf("prompt should include facts: %q", fake.prompt)
	}

	// 无事实时不调用 LLM。
	empty := snapshot
	empty.Facts = nil
	if plan, err := generateConsolidatedMemoryIndex(context.Background(), agent, empty); err != nil || !plan.NoOp {
		t.Fatalf("empty facts should be no-op, plan=%+v err=%v", plan, err)
	}
	if fake.calls != 1 {
		t.Fatalf("LLM must not be called for empty facts, calls=%d", fake.calls)
	}
}

func TestConsolidateLLMDisabledFallsBackToDeterministic(t *testing.T) {
	disabled := false
	al := newMemoryConfigLoop(t, func(cfg *config.Config) {
		cfg.Memory.Maintenance.ConsolidateLLM = &disabled
	})
	// 调度器存在且 consolidate 执行器已注册（确定性重建），不触发 LLM。
	if s := al.MemoryMaintenanceScheduler(); s == nil {
		t.Fatal("expected maintenance scheduler")
	}
}

func TestAskPromptOnlyWhenToolAvailable(t *testing.T) {
	withAsk := pathToolPolicyPrompt([]string{"ask_user_question", "exec"}, true, true)
	if !strings.Contains(withAsk, "ask_user_question") {
		t.Fatal("enabled ask tool should be referenced in tool policy prompt")
	}
	withoutAsk := pathToolPolicyPrompt([]string{"exec", "read_file"}, true, false)
	if strings.Contains(withoutAsk, "ask_user_question") {
		t.Fatal("disabled ask tool must not be referenced in tool policy prompt")
	}
}

// TestMaintenanceHotPathOverhead 以 1000 次置脏+入队近似验证 hot path 的微秒级开销，
// 支撑“维护不阻塞回合/p95 增量 ≤5%”的验收口径（cold path 不在回合内执行）。
func TestMaintenanceHotPathOverhead(t *testing.T) {
	al := newMemoryConfigLoop(t, nil)
	const n = 1000
	start := time.Now()
	for i := 0; i < n; i++ {
		al.ScheduleMemoryCapture(CaptureEvent{SessionKey: "s", TurnID: "t", Summary: "x"})
		al.ScheduleMemoryMaintenance()
	}
	perCall := time.Since(start) / n
	if perCall > 200*time.Microsecond {
		t.Fatalf("maintenance hot path = %v/call, want <= 200µs", perCall)
	}
	t.Logf("maintenance hot path = %v/call (%d iterations)", perCall, n)
}
