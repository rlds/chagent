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

	// 固定开销（静态系统提示词 + 工具定义）实测校准上限。
	systemTokens := al.registry.GetDefaultAgent().ContextBuilder.EstimateSystemTokens("", nil)
	if fixed := systemTokens + tokens; fixed > 11400 {
		t.Fatalf("fixed request overhead = %d tokens (system %d + tools %d), want <= 11400", fixed, systemTokens, tokens)
	}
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

// TestAskUserQuestionOptInContract 锁定 ask_user_question 的默认关闭与显式启用语义：
// 默认不注册（模型不可见、不会询问/阻塞）；enabled=true 后注册且 token 预算仍受控。
func TestAskUserQuestionOptInContract(t *testing.T) {
	off := newContractAgent(t, nil)
	for _, name := range registeredToolNames(t, off) {
		if name == "ask_user_question" {
			t.Fatal("ask_user_question must not be registered by default")
		}
	}

	on := newContractAgent(t, func(cfg *config.Config) {
		cfg.Tools.AskUserQuestion.Enabled = true
	})
	names := registeredToolNames(t, on)
	found := false
	for _, name := range names {
		if name == "ask_user_question" {
			found = true
		}
	}
	if !found {
		t.Fatal("ask_user_question must be registered when enabled")
	}
	if len(names) != 24 {
		t.Fatalf("enabled tool count = %d (%v), want 24", len(names), names)
	}
	tokens := tokenizer.EstimateToolDefsTokens(on.registry.GetDefaultAgent().Tools.ToProviderDefs())
	if tokens > 7700 {
		t.Fatalf("enabled tool definition tokens = %d, want <= 7700", tokens)
	}
}

// TestRemovedToolNameReplacementsCoverContract 保证启动 WARN 映射覆盖全部 15 个旧名。
func TestRemovedToolNameReplacementsCoverContract(t *testing.T) {
	if len(removedToolNameReplacements) != 15 {
		t.Fatalf("removedToolNameReplacements has %d entries, want 15", len(removedToolNameReplacements))
	}
	for _, name := range removedToolNames {
		if _, ok := removedToolNameReplacements[name]; !ok {
			t.Fatalf("removed tool %q missing replacement mapping", name)
		}
	}
	// nil/空 allowlist 不应 panic。
	warnRemovedToolAllowlist(nil)
	warnRemovedToolAllowlist([]string{})
}

// TestToolSourceCounts 锁定默认工具来源计数（启动 banner/日志使用）。
func TestToolSourceCounts(t *testing.T) {
	al := newContractAgent(t, nil)
	dsh, mcp := toolSourceCounts(al.registry.GetDefaultAgent())
	if dsh != 8 {
		t.Fatalf("dsh tool count = %d, want 8 (glob/grep/goal/session_search/session_trace/list_agents/wait_agent/interrupt_agent)", dsh)
	}
	if mcp != 0 {
		t.Fatalf("mcp tool count = %d, want 0", mcp)
	}
}
