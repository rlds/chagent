package fssearch

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/config"
)

// 本文件是 T31-082（搜索工具越界走 Engine.Check）的验收测试。

func newSearchTestEngine(t *testing.T, cfg *config.Config, workspace string) *access.Engine {
	t.Helper()
	engine, err := access.FromConfig(cfg, access.Dependencies{Workspace: workspace})
	if err != nil {
		t.Fatalf("access.FromConfig() error = %v", err)
	}
	access.SetProcessEngine(nil)
	t.Cleanup(func() { _ = engine.Close() })
	return engine
}

func searchTestConfig(workspace, mode string) *config.Config {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = workspace
	cfg.Agents.Defaults.RestrictToWorkspace = true
	cfg.Security.AccessControl.Mode = mode
	return cfg
}

func TestGlobGrepEnforceWorkspaceAllowed(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "a.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatalf("WriteFile error = %v", err)
	}
	engine := newSearchTestEngine(t, searchTestConfig(workspace, config.AccessModeEnforce), workspace)

	globTool := NewGlobTool(workspace, true, nil)
	globTool.SetAccessEngine(engine)
	result := globTool.Execute(context.Background(), map[string]any{"pattern": "*.txt"})
	if result.IsError || !strings.Contains(result.ForLLM, "a.txt") {
		t.Fatalf("工作区内 glob 失败: %+v", result)
	}
	grepTool := NewGrepTool(workspace, true, nil)
	grepTool.SetAccessEngine(engine)
	result = grepTool.Execute(context.Background(), map[string]any{"pattern": "hello"})
	if result.IsError || !strings.Contains(result.ForLLM, "a.txt") {
		t.Fatalf("工作区内 grep 失败: %+v", result)
	}
}

func TestGlobGrepEnforceOutsideDenied(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("top secret\n"), 0o644); err != nil {
		t.Fatalf("WriteFile error = %v", err)
	}
	engine := newSearchTestEngine(t, searchTestConfig(workspace, config.AccessModeEnforce), workspace)

	globTool := NewGlobTool(workspace, true, nil)
	globTool.SetAccessEngine(engine)
	result := globTool.Execute(context.Background(), map[string]any{"pattern": "*.txt", "path": outside})
	if !result.IsError || !strings.Contains(result.ForLLM, access.ErrCodeDenied) {
		t.Fatalf("越界 glob 应被拒绝: %+v", result)
	}
	grepTool := NewGrepTool(workspace, true, nil)
	grepTool.SetAccessEngine(engine)
	result = grepTool.Execute(context.Background(), map[string]any{"pattern": "top", "path": outside})
	if !result.IsError || strings.Contains(result.ForLLM, "top secret") {
		t.Fatalf("越界 grep 应被拒绝且不泄露内容: %+v", result)
	}

	// 工作区内符号链接目录指向工作区外：真实路径越界，必须拒绝。
	if err := os.Symlink(outside, filepath.Join(workspace, "linkdir")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	result = globTool.Execute(context.Background(), map[string]any{"pattern": "*.txt", "path": filepath.Join(workspace, "linkdir")})
	if !result.IsError {
		t.Fatalf("符号链接目录逃逸应被拒绝: %+v", result)
	}
}

func TestGlobGrepEnforceLegacyAllowPathEquivalent(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "allowed.txt"), []byte("legacy line\n"), 0o644); err != nil {
		t.Fatalf("WriteFile error = %v", err)
	}
	cfg := searchTestConfig(workspace, config.AccessModeEnforce)
	cfg.Tools.AllowReadPaths = []string{"^" + regexp.QuoteMeta(outside) + "(?:/|$)"}
	engine := newSearchTestEngine(t, cfg, workspace)
	patterns := []*regexp.Regexp{regexp.MustCompile(cfg.Tools.AllowReadPaths[0])}

	globTool := NewGlobTool(workspace, true, patterns)
	globTool.SetAccessEngine(engine)
	result := globTool.Execute(context.Background(), map[string]any{"pattern": "*.txt", "path": outside})
	if result.IsError || !strings.Contains(result.ForLLM, "allowed.txt") {
		t.Fatalf("enforce 下旧锚定白名单应等价可用: %+v", result)
	}
}

func TestGlobGrepShadowLegacyUnchanged(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "legacy.txt"), []byte("legacy\n"), 0o644); err != nil {
		t.Fatalf("WriteFile error = %v", err)
	}
	cfg := searchTestConfig(workspace, config.AccessModeShadow)
	cfg.Tools.AllowReadPaths = []string{"^" + regexp.QuoteMeta(outside) + "(?:/|$)"}
	engine := newSearchTestEngine(t, cfg, workspace)
	patterns := []*regexp.Regexp{regexp.MustCompile(cfg.Tools.AllowReadPaths[0])}

	globTool := NewGlobTool(workspace, true, patterns)
	globTool.SetAccessEngine(engine)
	result := globTool.Execute(context.Background(), map[string]any{"pattern": "*.txt", "path": outside})
	if result.IsError || !strings.Contains(result.ForLLM, "legacy.txt") {
		t.Fatalf("shadow 下旧白名单行为应保持不变: %+v", result)
	}
	// shadow 下未授权越界仍沿用旧的拒绝行为（不因引擎存在而放宽）。
	noAllow := NewGrepTool(workspace, true, nil)
	noAllow.SetAccessEngine(engine)
	result = noAllow.Execute(context.Background(), map[string]any{"pattern": "legacy", "path": outside})
	if !result.IsError {
		t.Fatalf("shadow 下未授权越界搜索应保持拒绝: %+v", result)
	}
}
