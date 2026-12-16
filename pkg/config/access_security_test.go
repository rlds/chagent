package config

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// TestSecurityConfigDefaultsAreNotMaterialized 验证 security 缺省时不写回配置，
// 避免把默认字段 materialize 进 Server 投影/落盘配置（B9/B12）。
func TestSecurityConfigDefaultsAreNotMaterialized(t *testing.T) {
	cfg := DefaultConfig()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if strings.Contains(string(data), `"security"`) {
		t.Fatalf("未配置 security 时不应序列化该字段：%s", data)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if _, ok := raw["security"]; ok {
		t.Fatal("未配置 security 时不应出现 security 键")
	}
}

// TestLoadConfigLegacyAccessFieldsStillLoad 验证旧 allow/exec 配置可加载且
// security 保持零值（迁移在 pkg/access 编译期完成，不改写旧字段）。
func TestLoadConfigLegacyAccessFieldsStillLoad(t *testing.T) {
	path := writeRawConfigFile(t, `{
	  "version": 2,
	  "agents": {"defaults": {"workspace": "/tmp/ws", "restrict_to_workspace": true, "allow_read_outside_workspace": true}},
	  "tools": {
	    "allow_read_paths": ["^/opt/shared(?:/|$)", "^/data/read"],
	    "allow_write_paths": ["^/data/out"],
	    "exec": {"enabled": true, "enable_deny_patterns": true, "custom_allow_patterns": ["^ls"]}
	  }
	}`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if !cfg.Security.IsZero() {
		t.Fatalf("security 应保持未配置（零值）：%+v", cfg.Security)
	}
	if !cfg.Agents.Defaults.RestrictToWorkspace {
		t.Fatal("restrict_to_workspace 必须保持原值")
	}
	if !cfg.Agents.Defaults.AllowReadOutsideWorkspace {
		t.Fatal("allow_read_outside_workspace 必须保持原值")
	}
	if len(cfg.Tools.AllowReadPaths) != 2 {
		t.Fatalf("allow_read_paths = %v", cfg.Tools.AllowReadPaths)
	}
	if len(cfg.Tools.AllowWritePaths) != 1 || cfg.Tools.AllowWritePaths[0] != "^/data/out" {
		t.Fatalf("allow_write_paths = %v", cfg.Tools.AllowWritePaths)
	}
	if len(cfg.Tools.Exec.CustomAllowPatterns) != 1 {
		t.Fatalf("exec.custom_allow_patterns = %v", cfg.Tools.Exec.CustomAllowPatterns)
	}
}

// TestLoadConfigSecurityEffective 验证 security 段解析与语义默认值。
func TestLoadConfigSecurityEffective(t *testing.T) {
	leaseKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	path := writeRawConfigFile(t, `{
	  "version": 2,
	  "security": {
	    "access_control": {"mode": "enforce"},
	    "external_access": {"default": "ask", "max_lease_ttl_seconds": 600},
	    "grants": [
	      {"id": "g1", "path": "/opt/shared", "ops": ["read", "list"]},
	      {"id": "g2", "program": "/usr/local/bin/ffmpeg", "ops": ["exec"]},
	      {"id": "g3", "kind": "mcp", "server": "github", "tool": "create_issue", "ops": ["call"], "mode": "deny"}
	    ],
	    "fs": {"deny_paths": ["$WORKSPACE/.git"]},
	    "exec": {"mode": "allowlist", "allow_programs": [{"program": "/bin/ls", "ops": ["exec"]}], "deny_programs": ["/bin/bash"]},
	    "approval": {"mode": "server", "timeout_seconds": 45, "lease_key": "`+leaseKey+`"},
	    "audit": {"local": false},
	    "desktop": {"enabled": false},
	    "revision": 7
	  }
	}`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if got := cfg.Security.AccessControl.EffectiveMode(); got != AccessModeEnforce {
		t.Fatalf("EffectiveMode() = %q", got)
	}
	if got := cfg.Security.ExternalAccess.EffectiveDefault(); got != ExternalAccessAsk {
		t.Fatalf("EffectiveDefault() = %q", got)
	}
	if got := cfg.Security.ExternalAccess.EffectiveMaxLeaseTTLSeconds(); got != 600 {
		t.Fatalf("EffectiveMaxLeaseTTLSeconds() = %d", got)
	}
	if got := cfg.Security.Approval.EffectiveTimeoutSeconds(); got != 45 {
		t.Fatalf("EffectiveTimeoutSeconds() = %d", got)
	}
	if key, keyErr := cfg.Security.Approval.LeaseKeyBytes(); keyErr != nil || len(key) == 0 {
		t.Fatalf("lease_key 应能解码：key=%v err=%v", key, keyErr)
	}
	if cfg.Security.Audit.LocalEnabled() {
		t.Fatal("audit.local=false 应关闭本地审计")
	}
	if !cfg.Security.Audit.ServerEnabled() {
		t.Fatal("audit.server 未配置时默认开启")
	}
	if cfg.Security.Revision != 7 {
		t.Fatalf("Revision = %d", cfg.Security.Revision)
	}
	if len(cfg.Security.Grants) != 3 {
		t.Fatalf("grants = %d", len(cfg.Security.Grants))
	}
	if cfg.Security.Grants[0].InferKind() != AccessResourceFS {
		t.Fatalf("grant[0] kind = %q", cfg.Security.Grants[0].InferKind())
	}
	if cfg.Security.Grants[1].InferKind() != AccessResourceProc {
		t.Fatalf("grant[1] kind = %q", cfg.Security.Grants[1].InferKind())
	}
	if cfg.Security.Grants[2].InferKind() != AccessResourceMCP {
		t.Fatalf("grant[2] kind = %q", cfg.Security.Grants[2].InferKind())
	}
	if got := cfg.Security.Exec.EffectiveMode(); got != ExecModeAllowlist {
		t.Fatalf("exec mode = %q", got)
	}
}

// TestSecurityConfigDefaults 验证空 security 的语义默认值。
func TestSecurityConfigDefaults(t *testing.T) {
	var sec SecurityConfig
	if got := sec.AccessControl.EffectiveMode(); got != AccessModeShadow {
		t.Fatalf("默认 mode = %q, want shadow", got)
	}
	if got := sec.ExternalAccess.EffectiveDefault(); got != ExternalAccessDeny {
		t.Fatalf("默认 external default = %q, want deny", got)
	}
	if got := sec.Approval.EffectiveMode(); got != ApprovalModeChat {
		t.Fatalf("默认 approval mode = %q, want chat", got)
	}
	if got := sec.Approval.EffectiveTimeoutSeconds(); got != DefaultAccessApprovalTimeoutSeconds {
		t.Fatalf("默认审批超时 = %d", got)
	}
	if got := sec.Exec.EffectiveMode(); got != ExecModeWorkspace {
		t.Fatalf("默认 exec mode = %q", got)
	}
	if !sec.Audit.LocalEnabled() || !sec.Audit.ServerEnabled() {
		t.Fatal("audit 默认应本地与 Server 双开")
	}
	if !sec.IsZero() {
		t.Fatal("空 security 应判定为零值")
	}
}

// TestLoadConfigSecurityValidationRejectsInvalid 验证非法已知字段显式报错。
func TestLoadConfigSecurityValidationRejectsInvalid(t *testing.T) {
	cases := map[string]string{
		"mode":             `{"version":2,"security":{"access_control":{"mode":"bogus"}}}`,
		"external":         `{"version":2,"security":{"external_access":{"default":"allow"}}}`,
		"approval_mode":    `{"version":2,"security":{"approval":{"mode":"bogus"}}}`,
		"approval_timeout": `{"version":2,"security":{"approval":{"timeout_seconds":-1}}}`,
		"grant_relative":   `{"version":2,"security":{"grants":[{"path":"relative/dir","ops":["read"]}]}}`,
		"grant_parent":     `{"version":2,"security":{"grants":[{"path":"/data/../etc","ops":["read"]}]}}`,
		"grant_ops":        `{"version":2,"security":{"grants":[{"path":"/data","ops":["exec"]}]}}`,
		"grant_mode":       `{"version":2,"security":{"grants":[{"path":"/data","ops":["read"],"mode":"maybe"}]}}`,
		"exec_mode":        `{"version":2,"security":{"exec":{"mode":"bogus"}}}`,
		"lease_key":        `{"version":2,"security":{"approval":{"lease_key":"short"}}}`,
		"deny_path":        `{"version":2,"security":{"fs":{"deny_paths":["relative/path"]}}}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadConfig(writeRawConfigFile(t, raw)); err == nil {
				t.Fatalf("非法配置应加载失败：%s", raw)
			}
		})
	}
}

// TestLoadConfigSecurityUnknownNestedFieldLenient 验证 security 内未知字段宽松：
// 只 WARN 不阻断（B12），已知字段继续生效。
func TestLoadConfigSecurityUnknownNestedFieldLenient(t *testing.T) {
	path := writeRawConfigFile(t, `{
	  "version": 2,
	  "security": {
	    "access_control": {"mode": "enforce", "future_knob": true},
	    "future_section": {"a": 1}
	  }
	}`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("未知字段不应阻断加载：%v", err)
	}
	if got := cfg.Security.AccessControl.EffectiveMode(); got != AccessModeEnforce {
		t.Fatalf("已知字段应继续生效：mode = %q", got)
	}
}

// TestSecurityGrantInferKindAndMode 验证授权条目推断与默认 mode。
func TestSecurityGrantInferKindAndMode(t *testing.T) {
	if got := (AccessGrantConfig{Path: "/data"}).InferKind(); got != AccessResourceFS {
		t.Fatalf("InferKind() = %q", got)
	}
	if got := (AccessGrantConfig{Program: "/bin/ls"}).InferKind(); got != AccessResourceProc {
		t.Fatalf("InferKind() = %q", got)
	}
	if got := (AccessGrantConfig{Action: "click"}).InferKind(); got != AccessResourceDesktop {
		t.Fatalf("InferKind() = %q", got)
	}
	if got := (AccessGrantConfig{Path: "/data"}).EffectiveMode(); got != GrantModeAllow {
		t.Fatalf("EffectiveMode() = %q", got)
	}
	if got := (AccessGrantConfig{Mode: "deny"}).EffectiveMode(); got != GrantModeDeny {
		t.Fatalf("EffectiveMode() = %q", got)
	}
}

// TestSecurityLeaseKeyRawFallback 验证长度足够的原始密钥可用。
func TestSecurityLeaseKeyRawFallback(t *testing.T) {
	raw := strings.Repeat("k", 32)
	sec := SecurityConfig{Approval: ApprovalConfig{LeaseKey: raw}}
	key, err := sec.Approval.LeaseKeyBytes()
	if err != nil {
		t.Fatalf("LeaseKeyBytes() error = %v", err)
	}
	if len(key) != 32 {
		t.Fatalf("key 长度 = %d", len(key))
	}
	short := SecurityConfig{Approval: ApprovalConfig{LeaseKey: "short"}}
	if _, err := short.Approval.LeaseKeyBytes(); err == nil {
		t.Fatal("过短密钥必须报错")
	}
}
