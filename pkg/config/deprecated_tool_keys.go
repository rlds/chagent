package config

import (
	"encoding/json"
	"sort"

	"github.com/rlds/chagent/pkg/logger"
)

// removedToolConfigReplacements 记录已删除/合并的工具配置键及其替代。
// 旧键保持“安全忽略、不阻断启动”，但启动时输出 WARN 指引迁移。
var removedToolConfigReplacements = map[string]string{
	"tools.spawn":                   "tools.subagent.enabled（异步用 subagent{async:true}）",
	"tools.spawn_status":            "list_agents / wait_agent",
	"tools.delegate":                "subagent{agent_id}",
	"tools.message":                 "自动最终回复 + send_file",
	"tools.message.media_enabled":   "自动最终回复 + send_file",
	"tools.todo":                    "task_update{todos}",
	"tools.todo_write":              "task_update{todos}",
	"tools.list_dir":                "glob{path}",
	"tools.create_goal":             "goal{action:create}",
	"tools.get_goal":                "goal{action:get}",
	"tools.update_goal":             "goal{action:update}",
	"tools.tool_search_tool_bm25":   "tool_search{mode:bm25}",
	"tools.tool_search_tool_regex":  "tool_search{mode:regex}",
	"tools.job_run":                 "exec{action:run,background:true}",
	"tools.job_list":                "exec{action:list}",
	"tools.job_output":              "exec{action:read}",
	"tools.job_kill":                "exec{action:kill}",
	"tools.dsh.jobs":                "exec{action:run,background:true}",
	"tools.mcp.discovery.use_bm25":  "tool_search{mode:bm25}",
	"tools.mcp.discovery.use_regex": "tool_search{mode:regex}",
}

// RemovedToolConfigWarnings 扫描原始 JSON，返回仍出现在配置中的旧工具键路径。
// 它只读取 tools 对象；语法错误时返回 nil（交给常规解码器诊断）。
func RemovedToolConfigWarnings(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil
	}
	toolsRaw, ok := root["tools"]
	if !ok {
		return nil
	}
	var tools map[string]json.RawMessage
	if err := json.Unmarshal(toolsRaw, &tools); err != nil {
		return nil
	}

	var found []string
	for key := range tools {
		if _, ok := removedToolConfigReplacements["tools."+key]; ok {
			found = append(found, "tools."+key)
		}
	}
	// 嵌套键：tools.dsh.jobs、tools.mcp.discovery.use_bm25/use_regex。
	if dsh, ok := tools["dsh"]; ok {
		var nested map[string]json.RawMessage
		if json.Unmarshal(dsh, &nested) == nil {
			if _, exists := nested["jobs"]; exists {
				found = append(found, "tools.dsh.jobs")
			}
		}
	}
	if mcp, ok := tools["mcp"]; ok {
		var nested map[string]json.RawMessage
		if json.Unmarshal(mcp, &nested) == nil {
			if discovery, exists := nested["discovery"]; exists {
				var disc map[string]json.RawMessage
				if json.Unmarshal(discovery, &disc) == nil {
					for _, key := range []string{"use_bm25", "use_regex"} {
						if _, exists := disc[key]; exists {
							found = append(found, "tools.mcp.discovery."+key)
						}
					}
				}
			}
		}
	}

	sort.Strings(found)
	return uniqueStrings(found)
}

// warnRemovedToolConfigKeys 在配置加载时对旧工具键输出一次 WARN。
func warnRemovedToolConfigKeys(raw []byte) {
	for _, key := range RemovedToolConfigWarnings(raw) {
		replacement := removedToolConfigReplacements[key]
		logger.WarnCF("config", "removed tool config key ignored; use replacement instead", map[string]any{
			"key":         key,
			"replacement": replacement,
		})
	}
}

func uniqueStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// RemovedToolReplacement 返回旧键的替代说明（供测试/文档使用）。
func RemovedToolReplacement(key string) (string, bool) {
	replacement, ok := removedToolConfigReplacements[key]
	if !ok {
		return "", false
	}
	return replacement, true
}
