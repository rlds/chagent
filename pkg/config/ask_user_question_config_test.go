package config

import "testing"

// TestAskUserQuestionDefaults 锁定 ask_user_question 的缺省形态：
// 默认关闭、默认超时 300 秒、默认最多 6 个选项；旧配置（缺省该段）行为不变。
func TestAskUserQuestionDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Tools.AskUserQuestion.Enabled {
		t.Fatal("ask_user_question must be disabled by default")
	}
	if cfg.Tools.IsToolEnabled("ask_user_question") {
		t.Fatal("IsToolEnabled(ask_user_question) = true, want false by default")
	}
	if got := cfg.Tools.AskUserQuestion.EffectiveTimeoutSeconds(); got != 300 {
		t.Fatalf("EffectiveTimeoutSeconds() = %d, want 300", got)
	}
	if got := cfg.Tools.AskUserQuestion.EffectiveMaxOptions(); got != 6 {
		t.Fatalf("EffectiveMaxOptions() = %d, want 6", got)
	}

	// 零值 ToolsConfig（旧配置缺省该段时的等价形态）必须保持关闭且回退默认值。
	zero := &ToolsConfig{}
	if zero.IsToolEnabled("ask_user_question") {
		t.Fatal("zero-value ToolsConfig must keep ask_user_question disabled")
	}
	if got := zero.AskUserQuestion.EffectiveTimeoutSeconds(); got != 300 {
		t.Fatalf("zero-value EffectiveTimeoutSeconds() = %d, want 300", got)
	}
	if got := zero.AskUserQuestion.EffectiveMaxOptions(); got != 6 {
		t.Fatalf("zero-value EffectiveMaxOptions() = %d, want 6", got)
	}
}

// TestAskUserQuestionExplicitEnable 验证显式 enabled=true 生效，且格式仍是
// tools.ask_user_question.{enabled,timeout_seconds,max_options}。
func TestAskUserQuestionExplicitEnable(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Tools.AskUserQuestion.Enabled = true
	if !cfg.Tools.IsToolEnabled("ask_user_question") {
		t.Fatal("IsToolEnabled(ask_user_question) = false, want true after enabled")
	}

	cfg.Tools.AskUserQuestion.TimeoutSeconds = 45
	cfg.Tools.AskUserQuestion.MaxOptions = 4
	if got := cfg.Tools.AskUserQuestion.EffectiveTimeoutSeconds(); got != 45 {
		t.Fatalf("EffectiveTimeoutSeconds() = %d, want 45", got)
	}
	if got := cfg.Tools.AskUserQuestion.EffectiveMaxOptions(); got != 4 {
		t.Fatalf("EffectiveMaxOptions() = %d, want 4", got)
	}
}

// TestAskUserQuestionEffectiveBounds 验证超时上限与选项数量夹紧。
func TestAskUserQuestionEffectiveBounds(t *testing.T) {
	tests := []struct {
		name        string
		timeout     int
		maxOptions  int
		wantTimeout int
		wantMaxOpts int
	}{
		{name: "zero falls back", timeout: 0, maxOptions: 0, wantTimeout: 300, wantMaxOpts: 6},
		{name: "negative falls back", timeout: -1, maxOptions: -3, wantTimeout: 300, wantMaxOpts: 6},
		{name: "timeout clamped to cap", timeout: 3600, maxOptions: 6, wantTimeout: 1800, wantMaxOpts: 6},
		{name: "max options clamp low", timeout: 10, maxOptions: 1, wantTimeout: 10, wantMaxOpts: 2},
		{name: "max options clamp high", timeout: 10, maxOptions: 50, wantTimeout: 10, wantMaxOpts: 6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := AskUserQuestionConfig{TimeoutSeconds: tt.timeout, MaxOptions: tt.maxOptions}
			if got := c.EffectiveTimeoutSeconds(); got != tt.wantTimeout {
				t.Fatalf("EffectiveTimeoutSeconds() = %d, want %d", got, tt.wantTimeout)
			}
			if got := c.EffectiveMaxOptions(); got != tt.wantMaxOpts {
				t.Fatalf("EffectiveMaxOptions() = %d, want %d", got, tt.wantMaxOpts)
			}
		})
	}
}

// TestLoadConfigAskUserQuestionGroup 验证 JSON 分组键 tools.ask_user_question 被解析。
func TestLoadConfigAskUserQuestionGroup(t *testing.T) {
	path := writeRawConfigFile(t, `{
  "version": 2,
  "tools": {
    "ask_user_question": {"enabled": true, "timeout_seconds": 120, "max_options": 3}
  }
}`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if !cfg.Tools.AskUserQuestion.Enabled {
		t.Fatal("tools.ask_user_question.enabled = false, want true")
	}
	if got := cfg.Tools.AskUserQuestion.EffectiveTimeoutSeconds(); got != 120 {
		t.Fatalf("timeout_seconds = %d, want 120", got)
	}
	if got := cfg.Tools.AskUserQuestion.EffectiveMaxOptions(); got != 3 {
		t.Fatalf("max_options = %d, want 3", got)
	}
}
