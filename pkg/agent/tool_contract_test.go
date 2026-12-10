package agent

import (
	"sort"
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/tokenizer"
)

// removedToolNames 是合并/删除后不再注册的工具名（15 个）。
var removedToolNames = []string{
	"spawn", "spawn_status", "delegate",
	"job_run", "job_list", "job_output", "job_kill",
	"todo_write", "list_dir", "message",
	"create_goal", "get_goal", "update_goal",
	"tool_search_tool_bm25", "tool_search_tool_regex",
}

func newContractAgent(t *testing.T, tweak func(*config.Config)) *AgentLoop {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	if tweak != nil {
		tweak(cfg)
	}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), &mockProvider{})
	t.Cleanup(al.Close)
	if al.registry.GetDefaultAgent() == nil {
		t.Fatal("expected default agent")
	}
	return al
}

func registeredToolNames(t *testing.T, al *AgentLoop) []string {
	t.Helper()
	names := al.registry.GetDefaultAgent().Tools.List()
	sort.Strings(names)
	return names
}

// TestDefaultToolContract 锁定默认工具集合（24 个合并后集合减去 ask：
// ask_user_question 默认关闭，不注册）。
func TestDefaultToolContract(t *testing.T) {
	al := newContractAgent(t, nil)
	names := registeredToolNames(t, al)

	if len(names) != 23 {
		t.Fatalf("default tool count = %d (%v), want 23", len(names), names)
	}
	want := []string{
		"append_file", "edit_file", "exec", "glob", "goal", "grep",
		"interrupt_agent", "json_query", "list_agents", "load_image",
		"memory_edit", "memory_search", "read_file", "send_file",
		"session_search", "session_trace", "skill", "subagent",
		"task_get", "task_update", "wait_agent", "web_fetch", "write_file",
	}
	sort.Strings(want)
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("default tools = %v, want %v", names, want)
	}
	for _, removed := range removedToolNames {
		for _, name := range names {
			if name == removed {
				t.Fatalf("removed tool %q must not be registered", removed)
			}
		}
	}
}

// TestChessProjectionToolContract 锁定 chess 投影下的运行期可见集合：
// 默认 23 减去 web_fetch = 22（json_query/memory_* 恒注册）。
func TestChessProjectionToolContract(t *testing.T) {
	al := newContractAgent(t, func(cfg *config.Config) {
		cfg.Tools.WebFetch.Enabled = false
		cfg.Tools.Message.Enabled = false
		cfg.Tools.SpawnStatus.Enabled = false
	})
	names := registeredToolNames(t, al)
	if len(names) != 22 {
		t.Fatalf("chess projection tool count = %d (%v), want 22", len(names), names)
	}
}

// TestToolDefinitionTokenBudget 锁定工具定义的 token 预算（实测校准：合并 + add_fact 后 7176）。
func TestToolDefinitionTokenBudget(t *testing.T) {
	al := newContractAgent(t, nil)
	defs := al.registry.GetDefaultAgent().Tools.ToProviderDefs()
	tokens := tokenizer.EstimateToolDefsTokens(defs)
	if tokens > 7250 {
		t.Fatalf("tool definition tokens = %d, want <= 7250", tokens)
	}
	t.Logf("tool definitions: %d tools, %d tokens", len(defs), tokens)
}

// TestKernelToolsAlwaysRegistered 锁定恒注册内核工具（三路径之一：默认配置；
// allowlist 路径由 tool_allowlist_test / withMemoryCompanionTools 覆盖）。
func TestKernelToolsAlwaysRegistered(t *testing.T) {
	al := newContractAgent(t, nil)
	names := registeredToolNames(t, al)
	for _, kernel := range []string{"json_query", "memory_search", "memory_edit"} {
		found := false
		for _, name := range names {
			if name == kernel {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("kernel tool %q must be registered by default", kernel)
		}
	}
}
