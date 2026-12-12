package main

// T-26 / T-MERGE-06 回归：工具键契约必须覆盖 chagent 支持的稳定键，且生成结果稳定可复现。
//
// 只锁定 chagent 当前工具键集合，不维护历史工具/来源信息。

import (
	"reflect"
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

	// 标准分组键：文件/Shell/Web/任务/功能分组/子代理/MCP。
	for _, want := range []string{
		"exec", "read_file", "write_file", "web_fetch",
		"task", "glob", "grep", "session_query", "subagent_control", "mcp_resources", "goal", "subagent", "mcp",
	} {
		if !groups[want] {
			t.Fatalf("工具契约缺少分组键 %q", want)
		}
	}
	// 现行扁平工具键：glob/grep、任务、会话检索、技能、子代理控制面。
	for _, want := range []string{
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

func TestToolsContractDeterministic(t *testing.T) {
	first := toolsContract{GroupKeys: jsonKeys(config.ToolsConfig{}), FlatKeys: jsonKeys(config.FlatToolAliases{})}
	second := toolsContract{GroupKeys: jsonKeys(config.ToolsConfig{}), FlatKeys: jsonKeys(config.FlatToolAliases{})}
	if !reflect.DeepEqual(first, second) {
		t.Fatal("工具契约生成结果必须稳定（排序后）")
	}
}
