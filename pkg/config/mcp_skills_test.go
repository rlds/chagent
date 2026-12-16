package config

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestMCPSkillsDefaults 验证 skills 配置零值语义：关闭、沿用服务端 TTL、
// 本地优先、15 秒请求超时、不要求审批。
func TestMCPSkillsDefaults(t *testing.T) {
	cfg := DefaultConfig()
	var skills MCPClientSkillsConfig
	if skills.Enabled {
		t.Fatal("默认必须关闭")
	}
	if got := skills.EffectiveCacheTTL(); got != 0 {
		t.Fatalf("默认 CacheTTL = %d, want 0（采用服务端 ttlMs）", got)
	}
	if !skills.LocalFirstEnabled() {
		t.Fatal("默认应本地优先")
	}
	if got := skills.EffectiveRequestTimeout(); got != DefaultMCPClientSkillsRequestTimeout {
		t.Fatalf("默认请求超时 = %d, want %d", got, DefaultMCPClientSkillsRequestTimeout)
	}
	if skills.RequireApproval {
		t.Fatal("默认不强制审批（T31-032 先审计，WS5 接入后升级）")
	}
	if cfg.Tools.MCP.MCPSkillsEnabled() {
		t.Fatal("MCPConfig.MCPSkillsEnabled() 默认必须为 false")
	}

	// 零值字段不得出现在序列化结果中（旧版本 chagent 不应看到新字段）。
	data, err := json.Marshal(skills)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if string(data) != "{}" {
		t.Fatalf("零值 MCPClientSkillsConfig 序列化应为 {}，实际 %s", data)
	}
}

// TestMCPSkillsConfigParsed 验证新增可选字段的 JSON 键与生效值。
func TestMCPSkillsConfigParsed(t *testing.T) {
	raw := `{
		"version": 2,
		"tools": {"mcp": {
			"skills": {
				"enabled": true,
				"cache_ttl_seconds": 120,
				"local_first": false,
				"request_timeout_seconds": 3,
				"require_approval": true
			}
		}}
	}`
	cfg, err := loadConfigForTest(t, raw)
	if err != nil {
		t.Fatalf("加载配置失败: %v", err)
	}
	skills := cfg.Tools.MCP.Skills
	if !cfg.Tools.MCP.MCPSkillsEnabled() {
		t.Fatal("enabled=true 未生效")
	}
	if got := skills.EffectiveCacheTTL(); got != 120 {
		t.Fatalf("cache_ttl_seconds = %d, want 120", got)
	}
	if skills.LocalFirstEnabled() {
		t.Fatal("local_first=false 未生效")
	}
	if got := skills.EffectiveRequestTimeout(); got != 3 {
		t.Fatalf("request_timeout_seconds = %d, want 3", got)
	}
	if !skills.RequireApproval {
		t.Fatal("require_approval=true 未生效")
	}
}

// TestMCPSkillsNegativeOrInvalidValues 验证非法值回退默认，且负 TTL 表示禁用缓存。
func TestMCPSkillsNegativeOrInvalidValues(t *testing.T) {
	negativeTTL := MCPClientSkillsConfig{CacheTTLSeconds: -1, RequestTimeoutSeconds: -5}
	if got := negativeTTL.EffectiveCacheTTL(); got != -1 {
		t.Fatalf("负 TTL 应保留禁用语义，实际 %d", got)
	}
	if got := negativeTTL.EffectiveRequestTimeout(); got != DefaultMCPClientSkillsRequestTimeout {
		t.Fatalf("非法超时应回退默认，实际 %d", got)
	}

	// 开启但未配置其他字段：序列化只应包含 enabled，不 materialize 默认值。
	enabled := MCPClientSkillsConfig{Enabled: true}
	data, err := json.Marshal(enabled)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	encoded := string(data)
	for _, key := range []string{"cache_ttl_seconds", "local_first", "request_timeout_seconds", "require_approval"} {
		if strings.Contains(encoded, key) {
			t.Fatalf("未配置字段不应写回配置：%s", encoded)
		}
	}
	if !strings.Contains(encoded, `"enabled":true`) {
		t.Fatalf("enabled 应被序列化：%s", encoded)
	}
}

// TestMCPSkillsRequestTimeoutConversion 确保配置秒数到 time.Duration 语义可直接换算。
func TestMCPSkillsRequestTimeoutConversion(t *testing.T) {
	skills := MCPClientSkillsConfig{RequestTimeoutSeconds: 7}
	if got := time.Duration(skills.EffectiveRequestTimeout()) * time.Second; got != 7*time.Second {
		t.Fatalf("超时换算错误: %s", got)
	}
}
