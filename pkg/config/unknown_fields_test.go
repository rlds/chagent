package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestUnknownConfigFields 只报告 Config 结构不认识的键；标准键与扁平工具别名不误报。
func TestUnknownConfigFields(t *testing.T) {
	known := []byte(`{
		"version": 2,
		"agents": {"defaults": {"max_parallel_turns": 100}},
		"tools": {"glob": {"enabled": true}, "web_fetch": {"enabled": true}},
		"model_list": [{"model_name": "m", "api_keys": ["k"]}]
	}`)
	if got := unknownConfigFields(known); len(got) != 0 {
		t.Fatalf("标准配置不应报告未知字段，got %v", got)
	}

	unknown := []byte(`{
		"version": 2,
		"tools": {"tooling": {"goal": {"enabled": true}}},
		"agents": {"defaults": {"max_paralel_turns": 100}}
	}`)
	got := unknownConfigFields(unknown)
	want := map[string]bool{
		"tools.tooling":                     true,
		"agents.defaults.max_paralel_turns": true,
	}
	if len(got) != len(want) {
		t.Fatalf("未知字段 = %v, want %v", got, want)
	}
	for _, field := range got {
		if !want[field] {
			t.Fatalf("意外未知字段 %q（全部：%v）", field, got)
		}
	}
}

// TestLoadConfig_UnknownFieldsIgnored_KnownFieldsApplied 验证 B12：
// 未知字段（顶层/嵌套/敏感域拼写错误）不阻断启动，且同层已知字段仍生效。
func TestLoadConfig_UnknownFieldsIgnored_KnownFieldsApplied(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	raw := `{
		"version": 2,
		"agents": {"defaults": {"max_parallel_turns": 7, "max_paralel_turns": 1}},
		"tools": {
			"exec": {"timeout_seconds": 42, "unknown_key": true},
			"weeb": {"enabled": true},
			"web": {"fetch_limit_bytes": 123, "typo_limit": 1}
		},
		"_comment": "metadata"
	}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("WriteFile() error: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("未知字段不应阻断启动，got %v", err)
	}
	if cfg.Agents.Defaults.MaxParallelTurns != 7 {
		t.Fatalf("已知字段 agents.defaults.max_parallel_turns 未生效：%d", cfg.Agents.Defaults.MaxParallelTurns)
	}
	if cfg.Tools.Exec.TimeoutSeconds != 42 {
		t.Fatalf("已知字段 tools.exec.timeout_seconds 未生效：%d", cfg.Tools.Exec.TimeoutSeconds)
	}
	if cfg.Tools.Web.FetchLimitBytes != 123 {
		t.Fatalf("已知字段 tools.web.fetch_limit_bytes 未生效：%d", cfg.Tools.Web.FetchLimitBytes)
	}
}
