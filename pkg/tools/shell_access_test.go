package tools

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/config"
)

// 本文件是 T31-083（exec/exec_program 策略接入）的验收测试：
//   - 工作区内脚本回归（shadow/enforce）；
//   - 外部程序在 enforce 下默认拒绝，授权（allow_programs）/租约后允许；
//   - exec_program 结构化 argv、无 shell、PATH/cwd/参数路径校验；
//   - 超时 + 进程树清理；
//   - shadow 下旧 exec 行为不变（零行为变化）。

const execTestLeaseKey = "0123456789abcdef0123456789abcdef"

func newExecTestEngine(t *testing.T, cfg *config.Config, workspace string) *access.Engine {
	t.Helper()
	engine, err := access.FromConfig(cfg, access.Dependencies{Workspace: workspace})
	if err != nil {
		t.Fatalf("access.FromConfig() error = %v", err)
	}
	access.SetProcessEngine(nil)
	t.Cleanup(func() { _ = engine.Close() })
	return engine
}

func execTestConfig(workspace, mode string) *config.Config {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = workspace
	cfg.Agents.Defaults.RestrictToWorkspace = true
	cfg.Security.AccessControl.Mode = mode
	return cfg
}

func newExecToolForTest(t *testing.T, cfg *config.Config, workspace string, engine *access.Engine) *ExecTool {
	t.Helper()
	tool, err := NewExecToolWithConfig(workspace, cfg.Agents.Defaults.RestrictToWorkspace, cfg)
	if err != nil {
		t.Fatalf("NewExecToolWithConfig() error = %v", err)
	}
	tool.SetAccessEngine(engine)
	t.Cleanup(tool.sessionManager.Stop)
	return tool
}

func writeExecutableScript(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	return path
}

func TestExecEnforceWorkspaceScriptRegression(t *testing.T) {
	workspace := t.TempDir()
	writeExecutableScript(t, workspace, "script-ok.sh", "#!/bin/sh\necho script-ok\n")
	writeExecutableScript(t, filepath.Join(workspace, "sub"), "inner.sh", "#!/bin/sh\necho inner-ok\n")
	engine := newExecTestEngine(t, execTestConfig(workspace, config.AccessModeEnforce), workspace)
	tool := newExecToolForTest(t, execTestConfig(workspace, config.AccessModeEnforce), workspace, engine)

	result := tool.Execute(context.Background(), map[string]any{"command": "./script-ok.sh"})
	if result.IsError || !strings.Contains(result.ForLLM, "script-ok") {
		t.Fatalf("enforce 下工作区脚本应可执行: %+v", result)
	}
	// shell 内建命令仍允许。
	result = tool.Execute(context.Background(), map[string]any{"command": "echo builtin-ok"})
	if result.IsError || !strings.Contains(result.ForLLM, "builtin-ok") {
		t.Fatalf("enforce 下内建命令应可执行: %+v", result)
	}
	// 工作区子目录内脚本 + cd 到工作区内目录。
	result = tool.Execute(context.Background(), map[string]any{"command": "cd sub && ./inner.sh"})
	if result.IsError || !strings.Contains(result.ForLLM, "inner-ok") {
		t.Fatalf("enforce 下工作区内 cd 应可用: %+v", result)
	}
}

func TestExecEnforceExternalProgramDenied(t *testing.T) {
	workspace := t.TempDir()
	writeExecutableScript(t, workspace, "s.sh", "#!/bin/sh\necho hi\n")
	engine := newExecTestEngine(t, execTestConfig(workspace, config.AccessModeEnforce), workspace)
	tool := newExecToolForTest(t, execTestConfig(workspace, config.AccessModeEnforce), workspace, engine)

	cases := []string{
		"echo ok; env",
		"echo ok && python3 -c 'print(1)'",
		"./s.sh; env",
	}
	for _, command := range cases {
		result := tool.Execute(context.Background(), map[string]any{"command": command})
		if !result.IsError || !strings.Contains(result.ForLLM, "exec_program") {
			t.Fatalf("enforce 下外部程序应被拒绝并提示 exec_program: command=%q result=%+v", command, result)
		}
	}
	// 外部绝对路径仍由既有路径护栏拦截（既有错误文案不变）。
	result := tool.Execute(context.Background(), map[string]any{"command": "/bin/echo escaped"})
	if !result.IsError || !strings.Contains(result.ForLLM, "安全护栏") {
		t.Fatalf("绝对路径外部程序应被既有护栏拦截: %+v", result)
	}

	// cd 逃逸/变量展开也被拒绝。
	for _, command := range []string{"cd /", "cd ..", "cd $HOME", "echo $HOME"} {
		result := tool.Execute(context.Background(), map[string]any{"command": command})
		if !result.IsError {
			t.Fatalf("enforce 下危险命令应被拒绝: command=%q result=%+v", command, result)
		}
	}

	// 拒绝必须写审计（本地 JSONL）。
	auditPattern := filepath.Join(workspace, "state", "access", "audit-*.jsonl")
	matches, _ := filepath.Glob(auditPattern)
	if len(matches) == 0 {
		t.Fatalf("enforce 拒绝应写本地审计文件: %s", auditPattern)
	}
	data, err := os.ReadFile(matches[len(matches)-1])
	if err != nil {
		t.Fatalf("ReadFile(audit) error = %v", err)
	}
	if !strings.Contains(string(data), "\"deny\"") {
		t.Fatalf("审计应包含 deny 事件: %s", data)
	}
}

func TestExecShadowLegacyBehaviorUnchanged(t *testing.T) {
	workspace := t.TempDir()
	writeExecutableScript(t, workspace, "s.sh", "#!/bin/sh\necho shadow-ok\n")
	cfg := execTestConfig(workspace, config.AccessModeShadow)
	engine := newExecTestEngine(t, cfg, workspace)
	tool := newExecToolForTest(t, cfg, workspace, engine)

	result := tool.Execute(context.Background(), map[string]any{"command": "./s.sh"})
	if result.IsError || !strings.Contains(result.ForLLM, "shadow-ok") {
		t.Fatalf("shadow 下工作区脚本应可执行: %+v", result)
	}
	// shadow 只审计：旧行为允许的 PATH 外部程序（env）仍可运行。
	result = tool.Execute(context.Background(), map[string]any{"command": "env"})
	if result.IsError {
		t.Fatalf("shadow 下旧行为应保持不变（env 可运行）: %+v", result)
	}
	// 旧护栏（绝对路径越界）在 shadow 下仍按既有的拦截行为。
	result = tool.Execute(context.Background(), map[string]any{"command": "/bin/echo hi"})
	if !result.IsError || !strings.Contains(result.ForLLM, "安全护栏") {
		t.Fatalf("shadow 下旧护栏行为应保持不变: %+v", result)
	}
}

func TestExecProgramNoShellAndNoInjection(t *testing.T) {
	workspace := t.TempDir()
	cfg := execTestConfig(workspace, config.AccessModeEnforce)
	engine := newExecTestEngine(t, cfg, workspace)
	tool := newExecToolForTest(t, cfg, workspace, engine)

	// 授权 /bin/echo 后允许结构化执行；参数不做 shell 解释。
	grantCfg := execTestConfig(workspace, config.AccessModeEnforce)
	grantCfg.Security.Exec.AllowPrograms = []config.AccessGrantConfig{{Program: "/bin/echo"}}
	grantEngine := newExecTestEngine(t, grantCfg, workspace)
	grantTool := newExecToolForTest(t, grantCfg, workspace, grantEngine)

	injectionTarget := filepath.Join(workspace, "injected.txt")
	result := grantTool.Execute(context.Background(), map[string]any{
		"program": "/bin/echo",
		"args":    []any{"$(touch " + injectionTarget + ")", ";", "rm", "-rf", "/"},
	})
	if result.IsError {
		t.Fatalf("已授权程序应可执行: %+v", result)
	}
	if !strings.Contains(result.ForLLM, "$(touch") {
		t.Fatalf("参数应原样传给程序（无 shell 解释）: %+v", result)
	}
	if _, err := os.Stat(injectionTarget); err == nil {
		t.Fatal("结构化 argv 不得发生 shell 注入（$(...) 不应被执行）")
	}

	// 未授权程序在 enforce 下默认拒绝。
	result = tool.Execute(context.Background(), map[string]any{
		"program": "/bin/echo", "args": []any{"hi"},
	})
	if !result.IsError || !strings.Contains(result.ForLLM, access.ErrCodeDenied) {
		t.Fatalf("未授权外部程序应被拒绝: %+v", result)
	}
}

func TestExecProgramLeaseOnceAuthorization(t *testing.T) {
	workspace := t.TempDir()
	key := []byte(execTestLeaseKey)
	cfg := execTestConfig(workspace, config.AccessModeEnforce)
	cfg.Security.ExternalAccess.Default = config.ExternalAccessAsk
	cfg.Security.Approval.Mode = config.ApprovalModeServer
	cfg.Security.Approval.LeaseKey = base64.StdEncoding.EncodeToString(key)
	engine := newExecTestEngine(t, cfg, workspace)

	resolvedProgram, err := resolveProgramPath("/bin/echo", workspace)
	if err != nil {
		t.Fatalf("resolveProgramPath() error = %v", err)
	}
	lease := access.Lease{
		ID:         "lease-exec-1",
		RequestID:  "req-exec-1",
		AgentID:    "agent-a",
		SessionKey: "session-1",
		TurnID:     "turn-1",
		Resource:   access.Resource{Kind: access.KindProc, Program: resolvedProgram},
		Ops:        []access.Op{access.OpExec},
		Scope:      access.LeaseScopeOnce,
		ExpiresAt:  time.Now().Add(time.Minute),
	}
	signature, err := access.SignLease(&lease, key)
	if err != nil {
		t.Fatalf("SignLease() error = %v", err)
	}
	lease.Signature = signature
	if err := engine.Leases().Install(lease); err != nil {
		t.Fatalf("Install() error = %v", err)
	}

	tool := newExecToolForTest(t, cfg, workspace, engine)
	result := tool.Execute(context.Background(), map[string]any{
		"program": "/bin/echo", "args": []any{"leased-ok"},
	})
	if result.IsError || !strings.Contains(result.ForLLM, "leased-ok") {
		t.Fatalf("租约授权后应允许执行: %+v", result)
	}
	// 一次性租约耗尽后必须失败关闭。
	result = tool.Execute(context.Background(), map[string]any{
		"program": "/bin/echo", "args": []any{"second"},
	})
	if !result.IsError {
		t.Fatalf("一次性租约不得重复使用: %+v", result)
	}
}

func TestExecProgramCwdAndArgPathValidation(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg := execTestConfig(workspace, config.AccessModeEnforce)
	cfg.Security.Exec.AllowPrograms = []config.AccessGrantConfig{
		{Program: "/bin/echo"},
		{Program: "/bin/cat"},
	}
	engine := newExecTestEngine(t, cfg, workspace)
	tool := newExecToolForTest(t, cfg, workspace, engine)

	// cwd 逃逸工作区。
	result := tool.Execute(context.Background(), map[string]any{
		"program": "/bin/echo", "args": []any{"x"}, "cwd": outside,
	})
	if !result.IsError || !strings.Contains(result.ForLLM, "安全护栏") {
		t.Fatalf("cwd 逃逸应被拒绝: %+v", result)
	}

	// 外部绝对路径参数需要 FS 授权（此处未授权读取）。
	result = tool.Execute(context.Background(), map[string]any{
		"program": "/bin/cat", "args": []any{outsideFile},
	})
	if !result.IsError || !strings.Contains(result.ForLLM, access.ErrCodeDenied) {
		t.Fatalf("未授权的外部路径参数应被拒绝: %+v", result)
	}

	// 工作区内路径参数允许。
	insideFile := filepath.Join(workspace, "inside.txt")
	if err := os.WriteFile(insideFile, []byte("inside-data"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	result = tool.Execute(context.Background(), map[string]any{
		"program": "/bin/cat", "args": []any{insideFile},
	})
	if result.IsError || !strings.Contains(result.ForLLM, "inside-data") {
		t.Fatalf("工作区内路径参数应允许: %+v", result)
	}

	// 路径穿越参数拒绝。
	result = tool.Execute(context.Background(), map[string]any{
		"program": "/bin/cat", "args": []any{"../secret.txt"},
	})
	if !result.IsError || !strings.Contains(result.ForLLM, "穿越") {
		t.Fatalf("路径穿越参数应被拒绝: %+v", result)
	}
}

// 结构化参数中的内核伪设备与已授权程序不应触发文件读取审批；
// 其它未授权的外部路径参数仍按读操作判定（回归：daily-rounds 的 curl -o /dev/null、
// args[0] 重复 python 路径曾各触发一次审批并超时）。
func TestExecProgramArgPathSkipsSafeDeviceAndAllowedProgram(t *testing.T) {
	workspace := t.TempDir()
	cfg := execTestConfig(workspace, config.AccessModeEnforce)
	cfg.Security.Exec.AllowPrograms = []config.AccessGrantConfig{{Program: "/bin/echo"}}
	engine := newExecTestEngine(t, cfg, workspace)
	tool := newExecToolForTest(t, cfg, workspace, engine)

	// /dev/null：内核伪设备，不含用户数据；按读操作判定会进入审批，应直接放行。
	if _, err := tool.validateProgramArgs(context.Background(), []string{"-o", "/dev/null"}, workspace); err != nil {
		t.Fatalf("/dev/null 参数不应触发审批: %v", err)
	}
	// args[0] 重复已授权程序路径：执行授权已隐含读取程序文件，不应再申请审批。
	if _, err := tool.validateProgramArgs(context.Background(), []string{"/bin/echo", "x"}, workspace); err != nil {
		t.Fatalf("已授权程序出现在参数中不应触发审批: %v", err)
	}
	// 未授权的外部路径参数仍需授权（测试环境无审批通道 → 拒绝），确认修复没有放宽其它路径。
	outside := t.TempDir()
	if _, err := tool.validateProgramArgs(context.Background(), []string{outside}, workspace); err == nil {
		t.Fatal("未授权的外部路径参数仍应被拒绝")
	}
}

func TestExecProgramTimeoutAndProcessTree(t *testing.T) {
	workspace := t.TempDir()
	cfg := execTestConfig(workspace, config.AccessModeEnforce)
	cfg.Security.Exec.AllowPrograms = []config.AccessGrantConfig{{Program: "/bin/sh"}}
	engine := newExecTestEngine(t, cfg, workspace)
	tool := newExecToolForTest(t, cfg, workspace, engine)

	start := time.Now()
	result := tool.Execute(context.Background(), map[string]any{
		"program": "/bin/sh",
		"args":    []any{"-c", "sleep 5 & wait"},
		"timeout": 1,
	})
	elapsed := time.Since(start)
	if !result.IsError || !strings.Contains(result.ForLLM, "超时") {
		t.Fatalf("应超时失败: %+v", result)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("超时应及时终止进程树，实际耗时 %s", elapsed)
	}
}

func TestExecProgramToolWrapper(t *testing.T) {
	workspace := t.TempDir()
	cfg := execTestConfig(workspace, config.AccessModeEnforce)
	cfg.Security.Exec.AllowPrograms = []config.AccessGrantConfig{{Program: "/bin/echo"}}
	engine := newExecTestEngine(t, cfg, workspace)
	wrapper, err := NewExecProgramTool(workspace, true, cfg)
	if err != nil {
		t.Fatalf("NewExecProgramTool() error = %v", err)
	}
	wrapper.SetAccessEngine(engine)
	if wrapper.Name() != execProgramToolName {
		t.Fatalf("Name() = %q", wrapper.Name())
	}
	result := wrapper.Execute(context.Background(), map[string]any{
		"program": "/bin/echo", "args": []any{"wrapper-ok"},
	})
	if result.IsError || !strings.Contains(result.ForLLM, "wrapper-ok") {
		t.Fatalf("exec_program 工具应可执行已授权程序: %+v", result)
	}
}

func TestExecProgramPathResolution(t *testing.T) {
	workspace := t.TempDir()
	cfg := execTestConfig(workspace, config.AccessModeShadow)
	engine := newExecTestEngine(t, cfg, workspace)
	tool := newExecToolForTest(t, cfg, workspace, engine)

	// PATH 名解析：echo 走 PATH，结构化执行无 shell。
	result := tool.Execute(context.Background(), map[string]any{
		"program": "echo", "args": []any{"path-ok"},
	})
	if result.IsError || !strings.Contains(result.ForLLM, "path-ok") {
		t.Fatalf("PATH 程序名应可解析执行: %+v", result)
	}
	// 不存在的程序明确报错。
	result = tool.Execute(context.Background(), map[string]any{
		"program": "definitely-not-exist-chagent", "args": []any{"x"},
	})
	if !result.IsError || !strings.Contains(result.ForLLM, "PATH") {
		t.Fatalf("不存在的程序应明确报错: %+v", result)
	}
}
