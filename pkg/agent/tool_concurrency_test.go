// Chagent - 超轻量级个人 AI agent
//
// T-CONC-04：并行工具批与合并后工具的并发安全名单一致性测试。

package agent

import (
	"testing"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/tools"
)

// TestToolConcurrencySafetyTable 是“并行名单 ↔ 工具实现”一致性的表驱动断言：
// 使用默认配置构建真实 AgentLoop，从真实 ToolRegistry 取工具实例，逐个校验
// 独占工具与只读并行工具的能力判定。任何一侧被误改（例如把 exec 加进名称级
// 并行白名单，或让只读工具默认独占）都会在这里失败。
func TestToolConcurrencySafetyTable(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()

	al := NewAgentLoop(cfg, bus.NewMessageBus(), &mockProvider{})
	defer al.Close()

	registry := al.GetRegistry()
	agent := registry.GetDefaultAgent()
	if agent == nil {
		t.Fatal("default agent is nil")
	}
	registered := agent.Tools

	// 有副作用/串行语义的工具必须独占（T-CONC-04 名单）。
	exclusive := []string{
		"exec",
		"subagent",
		"task_update",
		"goal",
		"memory_edit", // 含 action=add_fact
	}
	for _, name := range exclusive {
		tool, ok := registered.Get(name)
		if !ok {
			t.Fatalf("exclusive tool %q is not registered with default config", name)
		}
		if tools.IsToolParallelSafe(tool) {
			t.Fatalf("tool %q must be exclusive but IsToolParallelSafe returned true", name)
		}
		if tools.IsParallelSafe(name) {
			t.Fatalf("name-level parallel allowlist must not contain mutating tool %q", name)
		}
		if safe, declares := tool.(tools.ConcurrencySafe); declares && safe.ConcurrencySafe() {
			t.Fatalf("tool %q declares ConcurrencySafe()=true but is in the exclusive set", name)
		}
	}

	// 只读工具必须可并行（T-CONC-04 名单）。
	parallel := []string{
		"read_file",
		"glob",
		"grep",
		"json_query",
		"memory_search",
		"session_search",
		"session_trace",
	}
	for _, name := range parallel {
		tool, ok := registered.Get(name)
		if !ok {
			t.Fatalf("parallel-safe tool %q is not registered with default config", name)
		}
		if !tools.IsToolParallelSafe(tool) {
			t.Fatalf("tool %q must be parallel-safe but IsToolParallelSafe returned false", name)
		}
		if !tools.IsParallelSafe(name) {
			t.Fatalf("name-level parallel allowlist must contain read-only tool %q", name)
		}
	}

	// 其他首方写入/中断工具不得进入名称级并行白名单（即使未实现 ConcurrencySafe）。
	for _, name := range []string{
		"write_file",
		"edit_file",
		"append_file",
		"send_file",
		"load_image",
		"interrupt_agent",
	} {
		if tools.IsParallelSafe(name) {
			t.Fatalf("mutating tool %q must not be in the name-level parallel allowlist", name)
		}
		if tool, ok := registered.Get(name); ok && tools.IsToolParallelSafe(tool) {
			t.Fatalf("mutating tool %q must not be treated as parallel-safe", name)
		}
	}

	// 明确的只读控制面工具可以并行（能力接口声明，而非名称白名单）。
	for _, name := range []string{"list_agents", "wait_agent"} {
		if tool, ok := registered.Get(name); ok && !tools.IsToolParallelSafe(tool) {
			t.Fatalf("read-only control tool %q must be parallel-safe", name)
		}
	}
}
