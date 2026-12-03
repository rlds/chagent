package main

// T-26 回归：工具键契约必须覆盖 chagent 支持的稳定键，且生成结果稳定可复现。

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

	for _, want := range []string{"exec", "read_file", "write_file", "web_fetch", "task", "todo", "dsh", "mcp"} {
		if !groups[want] && !flats[want] {
			t.Fatalf("工具契约缺少核心键 %q", want)
		}
	}
	for _, want := range []string{"glob", "grep", "task_get", "todo_write", "session_search", "job_run"} {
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
