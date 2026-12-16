package fstools

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/config"
)

// 本文件是 T31-082（VFS/grant roots 接入文件工具）的验收测试：
//   - 越界读/写/list/delete 在 enforce 下被 Gate 拒绝；工作区内行为不变；
//   - 符号链接逃逸 / TOCTOU 由 os.Root 与 realpath 双值防护；
//   - 旧 allow_*_paths（含正则）/ restrict_to_workspace /
//     allow_read_outside_workspace 等价迁移与回归；
//   - agent 层判定交接避免一次性租约被重复消耗。

const testAccessLeaseKey = "0123456789abcdef0123456789abcdef"

func newTestAccessEngine(t testing.TB, cfg *config.Config, workspace string) *access.Engine {
	t.Helper()
	engine, err := access.FromConfig(cfg, access.Dependencies{Workspace: workspace})
	if err != nil {
		t.Fatalf("access.FromConfig() error = %v", err)
	}
	// 清空进程级注册，避免影响同包其他用例；本测试显式注入工具。
	access.SetProcessEngine(nil)
	t.Cleanup(func() { _ = engine.Close() })
	return engine
}

func fsTestConfig(workspace string, mode string) *config.Config {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = workspace
	cfg.Agents.Defaults.RestrictToWorkspace = true
	cfg.Security.AccessControl.Mode = mode
	return cfg
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, err)
	}
}

func TestVFSEnforceWorkspaceBehaviorUnchanged(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(workspace, "note.txt"), "工作区内容")
	writeTestFile(t, filepath.Join(outside, "secret.txt"), "工作区外内容")

	cfg := fsTestConfig(workspace, config.AccessModeEnforce)
	engine := newTestAccessEngine(t, cfg, workspace)

	readTool := NewReadFileTool(workspace, true, 0)
	readTool.SetAccessEngine(engine)
	// 工作区内读取：行为不变。
	result := readTool.Execute(context.Background(), map[string]any{"path": "note.txt", "mode": "lines"})
	if result.IsError || !strings.Contains(result.ForLLM, "工作区内容") {
		t.Fatalf("工作区内读取失败: %+v", result)
	}

	// 越界读取：enforce 拒绝且给出错误码。
	result = readTool.Execute(context.Background(), map[string]any{"path": filepath.Join(outside, "secret.txt")})
	if !result.IsError || !strings.Contains(result.ForLLM, access.ErrCodeDenied) {
		t.Fatalf("越界读取应被拒绝，得到: %+v", result)
	}
	if strings.Contains(result.ForLLM, "工作区外内容") {
		t.Fatal("越界内容不得泄露")
	}

	// 相对路径穿越。
	result = readTool.Execute(context.Background(), map[string]any{"path": filepath.Join("..", "outside.txt")})
	if !result.IsError {
		t.Fatalf(".. 穿越应被拒绝: %+v", result)
	}

	// 工作区内写入/编辑/追加行为不变。
	writeTool := NewWriteFileTool(workspace, true)
	writeTool.SetAccessEngine(engine)
	result = writeTool.Execute(context.Background(), map[string]any{
		"path": "out/new.txt", "content": "hello",
	})
	if result.IsError {
		t.Fatalf("工作区内写入失败: %+v", result)
	}
	editTool := NewEditFileTool(workspace, true)
	editTool.SetAccessEngine(engine)
	result = editTool.Execute(context.Background(), map[string]any{
		"path": "out/new.txt", "old_text": "hello", "new_text": "hello world",
	})
	if result.IsError {
		t.Fatalf("工作区内编辑失败: %+v", result)
	}
	appendTool := NewAppendFileTool(workspace, true)
	appendTool.SetAccessEngine(engine)
	result = appendTool.Execute(context.Background(), map[string]any{"path": "out/new.txt", "content": "!"})
	if result.IsError {
		t.Fatalf("工作区内追加失败: %+v", result)
	}
	content, err := os.ReadFile(filepath.Join(workspace, "out", "new.txt"))
	if err != nil || string(content) != "hello world!" {
		t.Fatalf("工作区内容 = %q, err = %v", content, err)
	}

	// 越界写入必须拒绝且不落盘。
	target := filepath.Join(outside, "escape.txt")
	result = writeTool.Execute(context.Background(), map[string]any{"path": target, "content": "x"})
	if !result.IsError || !strings.Contains(result.ForLLM, access.ErrCodeDenied) {
		t.Fatalf("越界写入应被拒绝，得到: %+v", result)
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatal("越界写入不得落盘")
	}
}

func TestVFSSymlinkEscapeDenied(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "secret.txt"), "outside-secret")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(workspace, "link.txt")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	// 工作区内符号链接指向工作区内文件：允许。
	writeTestFile(t, filepath.Join(workspace, "real.txt"), "inside-real")
	if err := os.Symlink(filepath.Join(workspace, "real.txt"), filepath.Join(workspace, "inside-link.txt")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	cfg := fsTestConfig(workspace, config.AccessModeEnforce)
	engine := newTestAccessEngine(t, cfg, workspace)
	tool := NewReadFileTool(workspace, true, 0)
	tool.SetAccessEngine(engine)

	result := tool.Execute(context.Background(), map[string]any{"path": "link.txt"})
	if !result.IsError || strings.Contains(result.ForLLM, "outside-secret") {
		t.Fatalf("符号链接逃逸应被拒绝，得到: %+v", result)
	}
	result = tool.Execute(context.Background(), map[string]any{"path": "inside-link.txt"})
	if result.IsError || !strings.Contains(result.ForLLM, "inside-real") {
		t.Fatalf("工作区内符号链接应允许，得到: %+v", result)
	}
}

// TestVFSTOCTOUSymlinkSwapBlocked 验证判定与打开使用同一解析结果，且实际打开
// 经 os.Root：判定放行后把路径替换为指向工作区外的符号链接，读取仍失败关闭。
func TestVFSTOCTOUSymlinkSwapBlocked(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(workspace, "target.txt"), "inside")
	writeTestFile(t, filepath.Join(outside, "secret.txt"), "outside-secret")

	cfg := fsTestConfig(workspace, config.AccessModeEnforce)
	engine := newTestAccessEngine(t, cfg, workspace)
	gate := access.NewFSGate(engine)
	call := access.ToolCall{Tool: "read_file", Workspace: workspace, ArgsDigest: "sha256:test"}
	opened, err := gate.Open(context.Background(), call, "target.txt", []access.Op{access.OpRead})
	if err != nil {
		t.Fatalf("gate.Open() error = %v", err)
	}
	defer opened.Close()

	// 判定之后把目标替换为指向工作区外的符号链接（模拟 TOCTOU 竞争）。
	if err := os.Remove(filepath.Join(workspace, "target.txt")); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(workspace, "target.txt")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	data, readErr := opened.ReadFile()
	if readErr == nil && strings.Contains(string(data), "outside-secret") {
		t.Fatal("TOCTOU：判定后替换符号链接不得读到工作区外内容")
	}
}

func TestVFSLegacyAllowReadPathsShadowUnchanged(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "allowed.txt"), "legacy-allowed")
	writeTestFile(t, filepath.Join(outside, "other.txt"), "legacy-other")

	cfg := fsTestConfig(workspace, "")
	cfg.Security.AccessControl.Mode = config.AccessModeShadow
	// 旧配置：锚定目录白名单（等价迁移为 literal 根）。
	cfg.Tools.AllowReadPaths = []string{"^" + regexp.QuoteMeta(outside) + "(?:/|$)"}
	engine := newTestAccessEngine(t, cfg, workspace)

	tool := NewReadFileTool(workspace, true, 0, compilePatterns(t, cfg.Tools.AllowReadPaths))
	tool.SetAccessEngine(engine)
	result := tool.Execute(context.Background(), map[string]any{"path": filepath.Join(outside, "allowed.txt")})
	if result.IsError || !strings.Contains(result.ForLLM, "legacy-allowed") {
		t.Fatalf("shadow 下旧白名单应保持可用，得到: %+v", result)
	}
	// shadow 只审计：未配置白名单的越界路径保持旧行为（拒绝）。
	toolNoAllow := NewReadFileTool(workspace, true, 0)
	toolNoAllow.SetAccessEngine(engine)
	result = toolNoAllow.Execute(context.Background(), map[string]any{"path": filepath.Join(outside, "other.txt")})
	if !result.IsError {
		t.Fatalf("shadow 下未授权越界读取应保持旧的拒绝行为，得到: %+v", result)
	}

	// enforce 下同一锚定白名单等价迁移为 os.Root 授权根。
	enforceCfg := fsTestConfig(workspace, config.AccessModeEnforce)
	enforceCfg.Tools.AllowReadPaths = cfg.Tools.AllowReadPaths
	enforceEngine := newTestAccessEngine(t, enforceCfg, workspace)
	enforceTool := NewReadFileTool(workspace, true, 0, compilePatterns(t, enforceCfg.Tools.AllowReadPaths))
	enforceTool.SetAccessEngine(enforceEngine)
	result = enforceTool.Execute(context.Background(), map[string]any{"path": filepath.Join(outside, "allowed.txt")})
	if result.IsError || !strings.Contains(result.ForLLM, "legacy-allowed") {
		t.Fatalf("enforce 下旧锚定白名单应等价迁移可用，得到: %+v", result)
	}
}

func TestVFSLegacyUnanchoredRegexFailsClosedEnforce(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	// 路径包含裸 nickname，因此旧的部分匹配正则确实会放行该路径。
	outsidePath := filepath.Join(outside, "legacy-nickname-dir", "nick.txt")
	writeTestFile(t, outsidePath, "x")

	cfg := fsTestConfig(workspace, config.AccessModeEnforce)
	// 旧配置中的“裸 nickname”是部分匹配正则，无法等价为 os.Root 根。
	cfg.Tools.AllowReadPaths = []string{"legacy-nickname"}
	engine := newTestAccessEngine(t, cfg, workspace)
	tool := NewReadFileTool(workspace, true, 0, compilePatterns(t, cfg.Tools.AllowReadPaths))
	tool.SetAccessEngine(engine)
	result := tool.Execute(context.Background(), map[string]any{"path": outsidePath})
	if !result.IsError || !strings.Contains(result.ForLLM, "授权根") {
		t.Fatalf("enforce 下无法等价迁移的旧正则应显式拒绝，得到: %+v", result)
	}
}

func TestVFSLegacyRestrictUnrestrictedEquivalent(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "legacy.txt"), "legacy-unrestricted")

	// restrict_to_workspace=false：等价全盘授权，保持存量行为。
	cfg := fsTestConfig(workspace, config.AccessModeEnforce)
	cfg.Agents.Defaults.RestrictToWorkspace = false
	engine := newTestAccessEngine(t, cfg, workspace)
	tool := NewReadFileTool(workspace, false, 0)
	tool.SetAccessEngine(engine)
	result := tool.Execute(context.Background(), map[string]any{"path": filepath.Join(outside, "legacy.txt")})
	if result.IsError || !strings.Contains(result.ForLLM, "legacy-unrestricted") {
		t.Fatalf("restrict=false 等价迁移应可用，得到: %+v", result)
	}
}

func TestVFSAllowReadOutsideWorkspaceEquivalent(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "read.txt"), "outside-read")

	cfg := fsTestConfig(workspace, config.AccessModeEnforce)
	cfg.Agents.Defaults.AllowReadOutsideWorkspace = true
	engine := newTestAccessEngine(t, cfg, workspace)

	readTool := NewReadFileTool(workspace, false, 0) // readRestrict = restrict && !allowReadOutside
	readTool.SetAccessEngine(engine)
	result := readTool.Execute(context.Background(), map[string]any{"path": filepath.Join(outside, "read.txt")})
	if result.IsError || !strings.Contains(result.ForLLM, "outside-read") {
		t.Fatalf("allow_read_outside_workspace 等价迁移读取应可用，得到: %+v", result)
	}
	// 全盘只读不隐含写权限。
	writeTool := NewWriteFileTool(workspace, true)
	writeTool.SetAccessEngine(engine)
	result = writeTool.Execute(context.Background(), map[string]any{"path": filepath.Join(outside, "write.txt"), "content": "x"})
	if !result.IsError {
		t.Fatalf("allow_read_outside_workspace 不得放行写操作，得到: %+v", result)
	}
}

func TestVFSPatchEscapeRejected(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	cfg := fsTestConfig(workspace, config.AccessModeEnforce)
	engine := newTestAccessEngine(t, cfg, workspace)
	tool := NewEditFileTool(workspace, true)
	tool.SetAccessEngine(engine)
	patch := "*** Begin Patch\n*** Add File: ../escape.txt\n+x\n*** End Patch\n"
	result := tool.Execute(context.Background(), map[string]any{"patch": patch})
	if !result.IsError {
		t.Fatalf("补丁越界应被拒绝，得到: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(outside, "escape.txt")); err == nil {
		t.Fatal("补丁不得在工作区外落盘")
	}

	// 越界删除同样拒绝（Delete 操作经 Gate 判定）。
	victim := filepath.Join(outside, "victim.txt")
	writeTestFile(t, victim, "must-keep")
	deletePatch := "*** Begin Patch\n*** Delete File: " + victim + "\n*** End Patch\n"
	result = tool.Execute(context.Background(), map[string]any{"patch": deletePatch})
	if !result.IsError {
		t.Fatalf("越界删除应被拒绝: %+v", result)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatal("越界删除不得生效")
	}
}

// TestVFSAgentHandoffNoDoubleLeaseConsumption 验证 agent 层判定交接：
// agent 层消耗一次性租约后，工具层复用同一判定，不会因二次判定误拒绝，也不会
// 让租约被重复使用。
func TestVFSAgentHandoffNoDoubleLeaseConsumption(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "leased.txt")
	writeTestFile(t, outsideFile, "leased-content")
	_, outsideReal, err := access.ResolvePath("", outsideFile)
	if err != nil {
		t.Fatalf("ResolvePath() error = %v", err)
	}

	key := []byte(testAccessLeaseKey)
	cfg := fsTestConfig(workspace, config.AccessModeEnforce)
	cfg.Security.ExternalAccess.Default = config.ExternalAccessAsk
	cfg.Security.Approval.Mode = config.ApprovalModeServer
	cfg.Security.Approval.LeaseKey = base64.StdEncoding.EncodeToString(key)
	engine := newTestAccessEngine(t, cfg, workspace)

	args := map[string]any{"path": outsideFile, "mode": "lines"}
	digest := access.ArgsDigest(args)
	call := access.ToolCall{
		Tool:       "read_file",
		Args:       args,
		Workspace:  workspace,
		AgentID:    "agent-a",
		SessionKey: "session-1",
		TurnID:     "turn-1",
		ArgsDigest: digest,
	}
	lease := access.Lease{
		ID:         "lease-vfs-1",
		RequestID:  "req-vfs-1",
		AgentID:    "agent-a",
		SessionKey: "session-1",
		TurnID:     "turn-1",
		Resource:   access.Resource{Kind: access.KindFS, Path: outsideReal},
		Ops:        []access.Op{access.OpRead},
		Scope:      access.LeaseScopeOnce,
		ExpiresAt:  time.Now().Add(time.Minute),
		Revision:   0,
	}
	signature, err := access.SignLease(&lease, key)
	if err != nil {
		t.Fatalf("SignLease() error = %v", err)
	}
	lease.Signature = signature
	if err := engine.Leases().Install(lease); err != nil {
		t.Fatalf("Install() error = %v", err)
	}

	// agent 层判定（消耗一次性租约）。
	decision, _, checkErr := engine.Check(context.Background(), access.Request{
		AgentID:    call.AgentID,
		Workspace:  workspace,
		SessionKey: call.SessionKey,
		TurnID:     call.TurnID,
		Tool:       "read_file",
		Resource:   access.Resource{Kind: access.KindFS, Path: outsideFile},
		Ops:        []access.Op{access.OpRead},
		ArgsDigest: digest,
	})
	if checkErr != nil || !decision.Allowed() {
		t.Fatalf("agent 层判定 = %+v, err = %v", decision, checkErr)
	}

	// 工具层工具在同一 ctx 下执行：应复用判定交接而非再次消耗租约。
	tool := NewReadFileTool(workspace, true, 0)
	tool.SetAccessEngine(engine)
	ctx := access.WithToolCallContext(context.Background(), call)
	result := tool.Execute(ctx, args)
	if result.IsError || !strings.Contains(result.ForLLM, "leased-content") {
		t.Fatalf("工具层复用判定交接应成功，得到: %+v", result)
	}

	// 第二次调用（无 agent 层判定）：一次性租约已耗尽，必须失败关闭。
	second := NewReadFileTool(workspace, true, 0)
	second.SetAccessEngine(engine)
	result = second.Execute(ctx, args)
	if !result.IsError {
		t.Fatalf("一次性租约不得被重复使用，得到: %+v", result)
	}
}

// compilePatterns 编译旧路径白名单（与 agent 层 compilePatterns 语义一致）。
func compilePatterns(t *testing.T, patterns []string) []*regexp.Regexp {
	t.Helper()
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, pattern := range patterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			t.Fatalf("regexp.Compile(%q) error = %v", pattern, err)
		}
		compiled = append(compiled, re)
	}
	return compiled
}

// BenchmarkVFSReadFileWorkspace 对比旧实现与 enforce VFS 在工作区内读取的开销，
// 用于 T31-082 “性能不降”的证据（判定 + realpath + os.Root 打开均为微秒级）。
func BenchmarkVFSReadFileWorkspaceLegacy(b *testing.B) {
	workspace := b.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "bench.txt"), []byte("benchmark-content\n"), 0o644); err != nil {
		b.Fatalf("WriteFile error = %v", err)
	}
	tool := NewReadFileTool(workspace, true, 0)
	ctx := context.Background()
	args := map[string]any{"path": "bench.txt"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if result := tool.Execute(ctx, args); result.IsError {
			b.Fatalf("read failed: %+v", result)
		}
	}
}

func BenchmarkVFSReadFileWorkspaceEnforce(b *testing.B) {
	workspace := b.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "bench.txt"), []byte("benchmark-content\n"), 0o644); err != nil {
		b.Fatalf("WriteFile error = %v", err)
	}
	cfg := fsTestConfig(workspace, config.AccessModeEnforce)
	engine := newTestAccessEngine(b, cfg, workspace)
	tool := NewReadFileTool(workspace, true, 0)
	tool.SetAccessEngine(engine)
	ctx := context.Background()
	args := map[string]any{"path": "bench.txt"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if result := tool.Execute(ctx, args); result.IsError {
			b.Fatalf("read failed: %+v", result)
		}
	}
}
