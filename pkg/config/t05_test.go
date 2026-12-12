package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAuditT05LoadAndSaveRejectInvalidDmScope 验证配置加载/保存链路对非法
// dm_scope 的 fail-fast（T-05 / CHA-105），而不是静默降级。
func TestAuditT05LoadAndSaveRejectInvalidDmScope(t *testing.T) {
	cfg := DefaultConfig()
	// 保存链路：非法值必须被 SaveConfig 拒绝。
	cfg.Session.DmScope = "per_channel"
	if err := SaveConfig(filepath.Join(t.TempDir(), "config.json"), cfg); err == nil {
		t.Fatal("SaveConfig 未拒绝非法 dm_scope")
	} else if !strings.Contains(err.Error(), "dm_scope") {
		t.Fatalf("SaveConfig 错误信息未包含 dm_scope: %v", err)
	}

	// 加载链路：直接写入含非法值的 JSON，LoadConfig 必须报错。
	raw, err := json.Marshal(DefaultConfig())
	if err != nil {
		t.Fatalf("marshal default config: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal default config: %v", err)
	}
	session, _ := m["session"].(map[string]any)
	if session == nil {
		session = map[string]any{}
	}
	session["dm_scope"] = "per_channel"
	m["session"] = session
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal mutated config: %v", err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("LoadConfig 未拒绝非法 dm_scope")
	} else if !strings.Contains(err.Error(), "dm_scope") {
		t.Fatalf("LoadConfig 错误信息未包含 dm_scope: %v", err)
	}
}
