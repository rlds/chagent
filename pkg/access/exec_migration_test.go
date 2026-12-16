package access_test

import (
	"context"
	"testing"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/config"
)

// TestLegacyExecCustomAllowMigratedToProgramGrant 验证 T31-083 的旧 exec 配置迁移：
// tools.exec.custom_allow_patterns 的字面程序会迁移为等价的 proc 授权，
// enforce 下旧允许的常用外部程序仍可（通过 exec_program）运行。
func TestLegacyExecCustomAllowMigratedToProgramGrant(t *testing.T) {
	workspace := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = workspace
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Tools.Exec.CustomAllowPatterns = []string{`^printf\b`}

	engine, err := access.FromConfig(cfg, access.Dependencies{Workspace: workspace})
	if err != nil {
		t.Fatalf("FromConfig() error = %v", err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	access.SetProcessEngine(nil)

	program := access.NormalizeProgram("printf")
	decision, _, checkErr := engine.CheckProcTool(context.Background(), access.ToolCall{
		Tool: "exec_program", Workspace: workspace,
	}, program)
	if checkErr != nil || !decision.Allowed() {
		t.Fatalf("旧 allow 正则迁移后应允许 %s: decision=%+v err=%v", program, decision, checkErr)
	}

	// 未在旧 allow 中的程序仍按默认拒绝。
	other := access.NormalizeProgram("echo")
	if decision, _, checkErr = engine.CheckProcTool(context.Background(), access.ToolCall{
		Tool: "exec_program", Workspace: workspace,
	}, other); checkErr == nil || decision.Allowed() {
		t.Fatalf("未授权程序应被拒绝: decision=%+v err=%v", decision, checkErr)
	}
}

// TestLegacyExecCustomDenyMigratedToProgramDeny 验证旧 deny 正则迁移为程序拒绝。
func TestLegacyExecCustomDenyMigratedToProgramDeny(t *testing.T) {
	workspace := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = workspace
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Tools.Exec.EnableDenyPatterns = true
	cfg.Tools.Exec.CustomDenyPatterns = []string{`^env\b`}
	cfg.Security.Exec.AllowPrograms = []config.AccessGrantConfig{{
		Program: "env",
	}}

	engine, err := access.FromConfig(cfg, access.Dependencies{Workspace: workspace})
	if err != nil {
		t.Fatalf("FromConfig() error = %v", err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	access.SetProcessEngine(nil)

	program := access.NormalizeProgram("env")
	decision, _, checkErr := engine.CheckProcTool(context.Background(), access.ToolCall{
		Tool: "exec_program", Workspace: workspace,
	}, program)
	if checkErr == nil || decision.Allowed() {
		t.Fatalf("旧 deny 正则迁移后应拒绝 %s: decision=%+v err=%v", program, decision, checkErr)
	}
}
