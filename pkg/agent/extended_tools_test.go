package agent

import (
	"os"
	"testing"

	"github.com/rlds/chagent/pkg/config"
)

func newExtendedTestConfig(t *testing.T) *config.Config {
	t.Helper()
	dir, err := os.MkdirTemp("", "extended-tools-agent-*")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = dir
	return cfg
}

func toolNames(reg interface{ List() []string }) map[string]struct{} {
	out := make(map[string]struct{})
	for _, name := range reg.List() {
		out[name] = struct{}{}
	}
	return out
}

// TestExtendedToolsRegisteredByDefault 锁定按功能类别注册的扩展工具默认可用。
func TestExtendedToolsRegisteredByDefault(t *testing.T) {
	cfg := newExtendedTestConfig(t)
	agent := NewAgentInstance(nil, &cfg.Agents.Defaults, cfg, &mockProvider{})
	t.Cleanup(func() { _ = agent.Close() })

	names := toolNames(agent.Tools)
	for _, want := range []string{
		"glob", "grep",
		"session_search", "session_trace",
		"goal",
	} {
		if _, ok := names[want]; !ok {
			t.Fatalf("扩展工具 %q 未注册；tools=%v", want, agent.Tools.List())
		}
	}
	for _, core := range []string{"read_file", "write_file", "exec"} {
		if _, ok := names[core]; !ok {
			t.Fatalf("内核工具 %q 缺失；tools=%v", core, agent.Tools.List())
		}
	}
}

// TestExtendedToolsPerCategoryDisabled 验证按功能类别分别关闭。
func TestExtendedToolsPerCategoryDisabled(t *testing.T) {
	cfg := newExtendedTestConfig(t)
	off := false
	cfg.Tools.Glob.Enabled = &off
	cfg.Tools.Grep.Enabled = &off
	cfg.Tools.Goal.Enabled = &off
	cfg.Tools.SessionQuery.Enabled = &off
	cfg.Tools.SubagentControl.Enabled = &off
	cfg.Tools.MCPResources.Enabled = &off

	agent := NewAgentInstance(nil, &cfg.Agents.Defaults, cfg, &mockProvider{})
	t.Cleanup(func() { _ = agent.Close() })

	names := toolNames(agent.Tools)
	for _, unwanted := range []string{
		"glob", "grep", "goal", "session_search", "session_trace",
		"list_agents", "wait_agent", "interrupt_agent",
	} {
		if _, ok := names[unwanted]; ok {
			t.Fatalf("关闭功能类别后工具 %q 仍在注册表；tools=%v", unwanted, agent.Tools.List())
		}
	}
	// 其他功能类别仍应按各自开关注册。
	for _, want := range []string{"task_get", "task_update", "memory_search", "json_query"} {
		if _, ok := names[want]; !ok {
			t.Fatalf("未关闭的功能工具 %q 缺失；tools=%v", want, agent.Tools.List())
		}
	}
}
