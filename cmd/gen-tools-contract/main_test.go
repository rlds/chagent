package main

// T-26 / T-MERGE-06 回归：工具键契约必须覆盖 chagent 支持的稳定键，且生成结果稳定可复现。
//
// 合并后工具族（delegation/background jobs/task+goal/file/message/discovery）已统一为
// 新工具名集合；旧工具键仍作为兼容别名留在契约中（加载时忽略并 WARN），
// 但现行断言只锁定新集合，避免把已删除工具当成现行能力。

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/config"
)

func TestToolsContractContainsCoreKeys(t *testing.T) {
	contract := toolsContract{
		GroupKeys: jsonKeys(config.ToolsConfig{}),
		FlatKeys:  jsonKeys(config.FlatToolAliases{}),
	}
	groups := map[string]bool{}
	for _, k := range contract.GroupKeys {
		groups[k] = true
	}
	flats := map[string]bool{}
	for _, k := range contract.FlatKeys {
		flats[k] = true
	}

	// 标准分组键：文件/Shell/Web/任务/DSH/子代理/MCP。
	for _, want := range []string{
		"exec", "read_file", "write_file", "web_fetch",
		"task", "dsh", "subagent", "mcp",
	} {
		if !groups[want] {
			t.Fatalf("工具契约缺少分组键 %q", want)
		}
	}
	// 现行扁平工具键：glob/grep、任务、会话检索、技能、子代理控制面。
	for _, want := range []string{
		"glob", "grep",
		"task_get", "task_update",
		"session_search", "session_trace",
		"skill",
		"list_agents", "wait_agent", "interrupt_agent",
	} {
		if !flats[want] {
			t.Fatalf("扁平工具键契约缺少 %q", want)
		}
	}
	if len(contract.GroupKeys) == 0 || len(contract.FlatKeys) == 0 {
		t.Fatal("工具契约不能为空")
	}
}

// TestToolsContractGoalFamily 锁定目标工具合并后的契约：
// goal 是 tools.dsh 下的子组键（无独立顶层/扁平键），旧的 create_goal/get_goal/update_goal
// 只作为兼容别名存在，加载时映射到 goal{action:...} 并 WARN。
func TestToolsContractGoalFamily(t *testing.T) {
	dshGroups := map[string]bool{}
	for _, k := range jsonKeys(config.DSHGroupConfig{}) {
		dshGroups[k] = true
	}
	if !dshGroups["goal"] {
		t.Fatalf("tools.dsh 契约缺少 goal 子组键：%v", jsonKeys(config.DSHGroupConfig{}))
	}
	for _, legacy := range []string{"tools.create_goal", "tools.get_goal", "tools.update_goal"} {
		replacement, ok := config.RemovedToolReplacement(legacy)
		if !ok {
			t.Fatalf("旧 goal 键 %q 缺少替代映射", legacy)
		}
		if replacement != "goal{action:create}" && replacement != "goal{action:get}" && replacement != "goal{action:update}" {
			t.Fatalf("旧 goal 键 %q 替代映射 = %q，want goal{action:...}", legacy, replacement)
		}
	}
}

// TestToolsContractMergedAliases 锁定合并后族的兼容映射：旧键不再作为现行工具键断言，
// 但必须在替代映射中给出新工具，保证旧配置可安全迁移。
func TestToolsContractMergedAliases(t *testing.T) {
	want := map[string]string{
		"tools.spawn":                  "subagent",
		"tools.spawn_status":           "list_agents",
		"tools.delegate":               "subagent",
		"tools.job_run":                "exec",
		"tools.job_list":               "exec",
		"tools.job_output":             "exec",
		"tools.job_kill":               "exec",
		"tools.todo_write":             "task_update",
		"tools.list_dir":               "glob",
		"tools.message":                "send_file",
		"tools.tool_search_tool_bm25":  "tool_search",
		"tools.tool_search_tool_regex": "tool_search",
	}
	for legacy, tool := range want {
		replacement, ok := config.RemovedToolReplacement(legacy)
		if !ok {
			t.Fatalf("旧工具键 %q 缺少替代映射", legacy)
		}
		if !strings.Contains(replacement, tool) {
			t.Fatalf("旧工具键 %q 替代映射 = %q，want 含 %q", legacy, replacement, tool)
		}
	}
}

func TestToolsContractDeterministic(t *testing.T) {
	first := toolsContract{GroupKeys: jsonKeys(config.ToolsConfig{}), FlatKeys: jsonKeys(config.FlatToolAliases{})}
	second := toolsContract{GroupKeys: jsonKeys(config.ToolsConfig{}), FlatKeys: jsonKeys(config.FlatToolAliases{})}
	if !reflect.DeepEqual(first, second) {
		t.Fatal("工具契约生成结果必须稳定（排序后）")
	}
}
