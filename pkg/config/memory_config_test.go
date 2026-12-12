package config

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestMemoryConfigDefaults(t *testing.T) {
	m := DefaultMemoryConfig()
	if m.InjectMaxTokens != DefaultMemoryInjectMaxTokens {
		t.Fatalf("inject = %d", m.InjectMaxTokens)
	}
	mm := m.Maintenance
	if !mm.MaintenanceEnabled() || !mm.IsConsolidateEnabled() {
		t.Fatal("maintenance/consolidate should default to enabled")
	}
	if mm.ConsolidateLLMEnabled() {
		t.Fatal("consolidate LLM should default to disabled (opt-in)")
	}
	if mm.IdleSeconds != 3 || mm.JobTimeoutSeconds != 60 || mm.DataThreshold != 8 {
		t.Fatalf("unexpected maintenance defaults: %+v", mm)
	}
	if mm.CaptureMaxBytes != 64*1024 || mm.ConsolidateIntervalMinutes != 30 ||
		mm.ConsolidateFactThreshold != 40 || mm.ConsolidateMaxInputTokens != 4000 {
		t.Fatalf("unexpected consolidate defaults: %+v", mm)
	}
}

func TestMemoryConfigApplyDefaultsAndValidate(t *testing.T) {
	var m MemoryConfig
	m.ApplyDefaults()
	if m.InjectMaxTokens != DefaultMemoryInjectMaxTokens || m.Maintenance.IdleSeconds != 3 {
		t.Fatalf("apply defaults failed: %+v", m)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("default memory config should validate: %v", err)
	}

	bad := MemoryConfig{InjectMaxTokens: -1}
	if err := bad.Validate(); err == nil {
		t.Fatal("negative inject_max_tokens must fail validation")
	}
	bad = DefaultMemoryConfig()
	bad.Maintenance.CaptureMaxBytes = -1
	if err := bad.Validate(); err == nil {
		t.Fatal("negative capture_max_bytes must fail validation")
	}
}

func TestLoadConfigMemorySection(t *testing.T) {
	raw := []byte(`{
	  "version": 2,
	  "model_list": [{"model_name":"m","model":"m","provider":"openai","api_base":"http://127.0.0.1:1","api_key":"x"}],
	  "memory": {
	    "inject_max_tokens": 123,
	    "maintenance": {"enabled": false, "idle_seconds": 7, "consolidate_llm": false}
	  }
	}`)
	cfg, err := loadConfigFile(t, raw)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Memory.InjectMaxTokens != 123 {
		t.Fatalf("inject = %d", cfg.Memory.InjectMaxTokens)
	}
	if cfg.Memory.Maintenance.MaintenanceEnabled() {
		t.Fatal("explicit enabled=false must disable maintenance")
	}
	if cfg.Memory.Maintenance.ConsolidateLLMEnabled() {
		t.Fatal("explicit consolidate_llm=false must disable LLM consolidate")
	}
	if cfg.Memory.Maintenance.IdleSeconds != 7 {
		t.Fatalf("idle = %d", cfg.Memory.Maintenance.IdleSeconds)
	}

	// 类型错误必须失败（CFG-09）：inject_max_tokens 写字符串。
	bad := []byte(`{"version":2,"model_list":[],"memory":{"inject_max_tokens":"abc"}}`)
	if _, err := loadConfigFile(t, bad); err == nil {
		t.Fatal("wrong type for memory.inject_max_tokens must fail")
	}
	// 未知字段安全忽略。
	unknown := []byte(`{"version":2,"model_list":[],"memory":{"unknown_field":true}}`)
	if _, err := loadConfigFile(t, unknown); err != nil {
		t.Fatalf("unknown memory field should be ignored: %v", err)
	}
	// 负值越界显式失败。
	negative := []byte(`{"version":2,"model_list":[],"memory":{"maintenance":{"idle_seconds":-5}}}`)
	if _, err := loadConfigFile(t, negative); err == nil || !strings.Contains(err.Error(), "idle_seconds") {
		t.Fatalf("negative idle_seconds should fail with diagnostic, got %v", err)
	}
}

func TestMemoryConfigJSONRoundTrip(t *testing.T) {
	src := DefaultMemoryConfig()
	src.Maintenance.Enabled = BoolPtr(false)
	raw, err := json.Marshal(src)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back MemoryConfig
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.Maintenance.MaintenanceEnabled() {
		t.Fatal("roundtrip lost enabled=false")
	}
}

// BoolPtr 返回指向 v 的指针（测试辅助）。
func BoolPtr(v bool) *bool { return &v }

// loadConfigFile 把内存 JSON 写入临时文件并通过正式 LoadConfig 加载。
func loadConfigFile(t *testing.T, raw []byte) (*Config, error) {
	t.Helper()
	path := t.TempDir() + "/config.json"
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return LoadConfig(path)
}
