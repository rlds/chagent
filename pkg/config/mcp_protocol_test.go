package config

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestMCPProtocolDefaultsNotMaterialized 验证新增的 tools.mcp.protocol /
// tools.mcp.skills 默认值不会被写入序列化结果：旧版本 chagent 读取本版本
// 保存的配置时不能出现未知字段。
func TestMCPProtocolDefaultsNotMaterialized(t *testing.T) {
	cfg := DefaultConfig()
	if got := cfg.Tools.MCP.Protocol; got != "" {
		t.Fatalf("DefaultConfig().Tools.MCP.Protocol = %q, want empty (default must not be materialized)", got)
	}
	if got := cfg.Tools.MCP.EffectiveProtocol(); got != MCPProtocolAuto {
		t.Fatalf("EffectiveProtocol() = %q, want %q", got, MCPProtocolAuto)
	}
	if cfg.Tools.MCP.MCPSkillsEnabled() {
		t.Fatal("MCP Skills 默认必须关闭")
	}

	data, err := json.Marshal(cfg.Tools.MCP)
	if err != nil {
		t.Fatalf("json.Marshal(MCPConfig) error = %v", err)
	}
	encoded := string(data)
	for _, key := range []string{`"protocol"`, `"skills"`} {
		if strings.Contains(encoded, key) {
			t.Fatalf("默认 MCPConfig 序列化不应包含 %s；got %s", key, encoded)
		}
	}
}

// TestMCPProtocolNormalize 验证协议模式规范化与非法值判断。
func TestMCPProtocolNormalize(t *testing.T) {
	cases := map[string]string{
		"":       MCPProtocolAuto,
		"auto":   MCPProtocolAuto,
		" AUTO ": MCPProtocolAuto,
		"modern": MCPProtocolModern,
		"Modern": MCPProtocolModern,
		"legacy": MCPProtocolLegacy,
		"LEGACY": MCPProtocolLegacy,
		"bogus":  MCPProtocolAuto, // Normalize 回退 auto，非法值由 Validate 报错
	}
	for input, want := range cases {
		if got := NormalizeMCPProtocol(input); got != want {
			t.Fatalf("NormalizeMCPProtocol(%q) = %q, want %q", input, got, want)
		}
	}

	for _, valid := range []string{"", "auto", " AUTO ", "modern", "Modern", "legacy", "LEGACY"} {
		if err := (&MCPConfig{Protocol: valid}).ValidateProtocol(); err != nil {
			t.Fatalf("ValidateProtocol(%q) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{"bogus", "modern-only", "auto2"} {
		err := (&MCPConfig{Protocol: invalid}).ValidateProtocol()
		if err == nil {
			t.Fatalf("ValidateProtocol(%q) expected error", invalid)
		}
		if !strings.Contains(err.Error(), "tools.mcp.protocol") {
			t.Fatalf("ValidateProtocol(%q) error = %v, want 包含 tools.mcp.protocol", invalid, err)
		}
	}
}

// TestLoadConfigMCPProtocol 验证显式协议模式被解析并生效。
func TestLoadConfigMCPProtocol(t *testing.T) {
	path := writeRawConfigFile(t, `{
		"version": 2,
		"tools": {
			"mcp": {
				"protocol": "legacy",
				"servers": {"s1": {"enabled": true, "type": "http", "url": "https://example.invalid/mcp"}}
			}
		}
	}`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if got := cfg.Tools.MCP.Protocol; got != MCPProtocolLegacy {
		t.Fatalf("Protocol = %q, want %q", got, MCPProtocolLegacy)
	}
	if got := cfg.Tools.MCP.EffectiveProtocol(); got != MCPProtocolLegacy {
		t.Fatalf("EffectiveProtocol() = %q, want %q", got, MCPProtocolLegacy)
	}

	// 显式配置的值应保留在序列化结果中（只有默认值才不 materialize）。
	data, err := json.Marshal(cfg.Tools.MCP)
	if err != nil {
		t.Fatalf("json.Marshal(MCPConfig) error = %v", err)
	}
	if !strings.Contains(string(data), `"protocol":"legacy"`) {
		t.Fatalf("显式 protocol 应保留在序列化结果中，got %s", data)
	}
}

// TestLoadConfigMCPProtocolInvalid 验证非法协议模式在加载期报错（已知字段
// 枚举校验仍严格，不受未知字段宽松化影响）。
func TestLoadConfigMCPProtocolInvalid(t *testing.T) {
	path := writeRawConfigFile(t, `{
		"version": 2,
		"tools": {"mcp": {"protocol": "modern-only"}}
	}`)
	_, err := LoadConfig(path)
	if err == nil {
		t.Fatal("LoadConfig() 对非法 tools.mcp.protocol 应返回错误")
	}
	if !strings.Contains(err.Error(), "tools.mcp.protocol") {
		t.Fatalf("LoadConfig() error = %v, want 包含 tools.mcp.protocol", err)
	}
}

// TestLoadConfigMCPSkillsPlaceholder 验证 tools.mcp.skills 占位可被解析且
// 默认关闭；开启后 MCPSkillsEnabled() 为 true。
func TestLoadConfigMCPSkillsPlaceholder(t *testing.T) {
	path := writeRawConfigFile(t, `{
		"version": 2,
		"tools": {"mcp": {"skills": {"enabled": true}}}
	}`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if !cfg.Tools.MCP.MCPSkillsEnabled() {
		t.Fatal("tools.mcp.skills.enabled=true 应使 MCPSkillsEnabled() 为 true")
	}

	defaultCfg, err := LoadConfig(writeRawConfigFile(t, `{"version": 2}`))
	if err != nil {
		t.Fatalf("LoadConfig(default) error = %v", err)
	}
	if defaultCfg.Tools.MCP.MCPSkillsEnabled() {
		t.Fatal("未配置 tools.mcp.skills 时必须默认关闭")
	}
}

// TestLoadConfigMCPProtocolDefaultZero 验证未配置时字段保持零值（不写回），
// 与 B12/旧版本兼容要求一致。
func TestLoadConfigMCPProtocolDefaultZero(t *testing.T) {
	cfg, err := LoadConfig(writeRawConfigFile(t, `{"version": 2}`))
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if got := cfg.Tools.MCP.Protocol; got != "" {
		t.Fatalf("缺省 Protocol = %q, want empty（不得 materialize 默认值）", got)
	}
	data, err := json.Marshal(cfg.Tools.MCP)
	if err != nil {
		t.Fatalf("json.Marshal(MCPConfig) error = %v", err)
	}
	if strings.Contains(string(data), `"protocol"`) || strings.Contains(string(data), `"skills"`) {
		t.Fatalf("缺省配置序列化不应写入新字段，got %s", data)
	}
}
