package config

// 审计补充用例（2026-12 配置/渠道专项）：仅新增测试，不改生产代码。
// 覆盖 dm_scope 归一化、扁平工具别名分组语义、显式零值诊断的边界。

import "testing"

// TestAuditCHA105DmScopeKnownValues 固化四个合法 dm_scope 到内部 Dimensions 的映射。
// 对应报告 CHA-105：非法值没有校验，因此合法映射本身必须被锁定。
func TestAuditCHA105DmScopeKnownValues(t *testing.T) {
	cases := []struct {
		scope string
		want  []string
	}{
		{"per-channel-peer", []string{"chat", "sender"}},
		{"per-channel", []string{"chat"}},
		{"per-peer", []string{"sender"}},
		{"global", nil},
	}
	for _, tc := range cases {
		t.Run(tc.scope, func(t *testing.T) {
			s := &SessionConfig{DmScope: tc.scope}
			s.ApplyDmScope()
			if len(s.Dimensions) != len(tc.want) {
				t.Fatalf("ApplyDmScope(%q) dimensions = %v, want %v", tc.scope, s.Dimensions, tc.want)
			}
			for i := range tc.want {
				if s.Dimensions[i] != tc.want[i] {
					t.Fatalf("ApplyDmScope(%q) dimensions = %v, want %v", tc.scope, s.Dimensions, tc.want)
				}
			}
		})
	}
}

// TestAuditCHA105UnknownDmScopeRejected 覆盖 CHA-105 修复（T-05）：
// 非法 dm_scope 必须在校验期被拒绝，不得静默降级为 agent 级会话隔离。
func TestAuditCHA105UnknownDmScopeRejected(t *testing.T) {
	for _, bad := range []string{"per_channel", "perChannel", "agent", "peer"} {
		s := &SessionConfig{DmScope: bad}
		if err := s.ValidateDmScope(); err == nil {
			t.Fatalf("ValidateDmScope(%q) = nil，期望报错", bad)
		}
	}

	// 空值合法：交由 Dimensions 或默认行为决定。
	if err := (&SessionConfig{}).ValidateDmScope(); err != nil {
		t.Fatalf("空 dm_scope 不应报错: %v", err)
	}

	// 四个合法取值必须通过。
	for _, good := range []string{"per-channel-peer", "per-channel", "per-peer", "global"} {
		if err := (&SessionConfig{DmScope: good}).ValidateDmScope(); err != nil {
			t.Fatalf("ValidateDmScope(%q) 报错: %v", good, err)
		}
	}
}

// TestAuditCHA102FlatAliasExplicitFalseDisablesWholeGroup 固化 CHA-102 的现状：
// 单个扁平工具开关 tools.job_run.enabled=false 会关闭整个 jobs 分组（语义损失）。
func TestAuditCHA102FlatAliasExplicitFalseDisablesWholeGroup(t *testing.T) {
	tools := &ToolsConfig{}
	tools.JobRun = &ToolConfig{Enabled: false}
	tools.ApplyFlatToolAliases()

	if tools.DSH.Jobs.Enabled == nil {
		t.Fatalf("显式 false 的扁平别名没有落到分组，Jobs.Enabled = nil")
	}
	if *tools.DSH.Jobs.Enabled {
		t.Fatalf("期望 jobs 分组被扁平别名关闭，实际仍启用")
	}
	// 未触及的分组不应被副作用修改。
	if tools.DSH.Glob.Enabled != nil {
		t.Fatalf("未设置的 glob 分组被改写为 %v", *tools.DSH.Glob.Enabled)
	}
}

// TestAuditCHA103ValidateExplicitContextZerosIgnoresMalformedJSON 固化 CHA-103 关联边界：
// 畸形 JSON 不在显式零值校验中报错，交由主解码器给出字段级诊断。
func TestAuditCHA103ValidateExplicitContextZerosIgnoresMalformedJSON(t *testing.T) {
	if err := ValidateExplicitContextZeros([]byte(`{"agents":`)); err != nil {
		t.Fatalf("ValidateExplicitContextZeros(畸形 JSON) = %v, 期望 nil（交给解码器诊断）", err)
	}
	// 对照：显式 max_rounds=0 必须被拒绝。
	raw := []byte(`{"agents":{"defaults":{"autonomy":{"max_rounds":0}}}}`)
	if err := ValidateExplicitContextZeros(raw); err == nil {
		t.Fatalf("ValidateExplicitContextZeros(max_rounds=0) = nil, 期望非 nil")
	}
}
