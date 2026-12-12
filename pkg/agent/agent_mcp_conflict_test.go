package agent

import (
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rlds/chagent/pkg/tools"
)

// TestRegisterMCPToolGuardedSkipsCrossServerConflict 两个 server/tool 组合
// 规范化后得到相同工具名时，保留先注册者；本 server 的既有工具仍可原位更新。
func TestRegisterMCPToolGuardedSkipsCrossServerConflict(t *testing.T) {
	agent := &AgentInstance{ID: "main", Tools: tools.NewToolRegistry()}

	first := tools.NewMCPTool(nil, "a_b", &sdkmcp.Tool{Name: "c"})
	if !registerMCPToolGuarded(agent, first, false, nil, "a_b", "c") {
		t.Fatal("首个 MCP 工具应注册成功")
	}
	name := first.Name()
	if name != "mcp_a_b_c" {
		t.Fatalf("工具名 = %q, want mcp_a_b_c", name)
	}

	// server "a" + tool "b_c" 规范化后同样是 mcp_a_b_c，属于跨 server 冲突。
	conflicting := tools.NewMCPTool(nil, "a", &sdkmcp.Tool{Name: "b_c"})
	if conflicting.Name() != name {
		t.Fatalf("冲突用例工具名 = %q, want %q", conflicting.Name(), name)
	}
	if registerMCPToolGuarded(agent, conflicting, false, nil, "a", "b_c") {
		t.Fatal("冲突工具不应覆盖已注册工具")
	}
	got, ok := agent.Tools.Get(name)
	if !ok {
		t.Fatalf("既有工具 %q 丢失", name)
	}
	if got != first {
		t.Fatalf("既有工具被冲突工具覆盖：%p != %p", got, first)
	}

	// 本 server 的既有工具（owned 命中）允许原位更新。
	updated := tools.NewMCPTool(nil, "a_b", &sdkmcp.Tool{Name: "c", Description: "updated"})
	if !registerMCPToolGuarded(agent, updated, false, map[string]struct{}{name: {}}, "a_b", "c") {
		t.Fatal("本 server 的既有工具应允许更新注册")
	}
	if got, _ := agent.Tools.Get(name); got != updated {
		t.Fatal("owned 工具未被更新")
	}
}
