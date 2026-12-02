package fstools

import (
	"path/filepath"
	"testing"
)

// 审计补充（CHA 2026-12）：路径逃逸防护是文件工具的安全边界，
// 此前测试集中于 EditTool 端到端行为，未直接覆盖路径判定纯函数。
func TestAuditIsWithinWorkspace_NestedPathAllowed(t *testing.T) {
	ws := filepath.Join(string(filepath.Separator), "tmp", "audit-ws")
	if !isWithinWorkspace(filepath.Join(ws, "sub", "file.txt"), ws) {
		t.Fatalf("工作区内嵌套路径应被允许")
	}
	if !isWithinWorkspace(ws, ws) {
		t.Fatalf("工作区根目录自身应被视为工作区内")
	}
}

func TestAuditIsWithinWorkspace_RejectsSharedPrefixSibling(t *testing.T) {
	ws := filepath.Join(string(filepath.Separator), "tmp", "audit-ws")
	sibling := ws + "-evil" + string(filepath.Separator) + "x"
	if isWithinWorkspace(sibling, ws) {
		t.Fatalf("共享前缀的兄弟目录 %q 不应被视为工作区内", sibling)
	}
}

func TestAuditIsWithinWorkspace_RejectsParentTraversal(t *testing.T) {
	ws := filepath.Join(string(filepath.Separator), "tmp", "audit-ws", "inner")
	candidate := filepath.Join(ws, "..", "..", "escape.txt")
	if isWithinWorkspace(candidate, ws) {
		t.Fatalf("上跳路径 %q 不应被视为工作区内", candidate)
	}
}

func TestAuditValidatePathWithAllowPaths_RejectsTraversal(t *testing.T) {
	ws := t.TempDir()
	if _, err := ValidatePathWithAllowPaths("../escape.txt", ws, true, nil); err == nil {
		t.Fatalf("相对路径穿越应被拒绝")
	}
}

func TestAuditValidatePathWithAllowPaths_AllowsWorkspaceRelative(t *testing.T) {
	ws := t.TempDir()
	got, err := ValidatePathWithAllowPaths("sub/file.txt", ws, true, nil)
	if err != nil {
		t.Fatalf("工作区内相对路径不应报错：%v", err)
	}
	if !isWithinWorkspace(got, ws) {
		t.Fatalf("解析结果 %q 应位于工作区 %q 内", got, ws)
	}
}