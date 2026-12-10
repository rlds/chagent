package fstools

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/tokenizer"
)

func newPatchTool(t *testing.T) (*EditFileTool, string) {
	t.Helper()
	ws := t.TempDir()
	return NewEditFileTool(ws, true), ws
}

func writeWorkspaceFile(t *testing.T, ws, rel, content string) {
	t.Helper()
	path := filepath.Join(ws, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func readWorkspaceFile(t *testing.T, ws, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

func TestEditFilePatchMultiFileMultiHunk(t *testing.T) {
	tool, ws := newPatchTool(t)
	writeWorkspaceFile(t, ws, "a.txt", "alpha\nbeta\ngamma\n")
	writeWorkspaceFile(t, ws, "b.txt", "one\ntwo\nthree\n")
	writeWorkspaceFile(t, ws, "old.txt", "remove me\n")

	patch := `*** Begin Patch
*** Update File: a.txt
@@
 alpha
-beta
+BETA
@@
 gamma
+delta
*** Update File: b.txt
@@
-one
+ONE
*** Add File: new/nested.txt
+hello
+world
*** Delete File: old.txt
*** End Patch`

	result := tool.Execute(context.Background(), map[string]any{"mode": "patch", "patch": patch})
	if result.IsError {
		t.Fatalf("patch failed: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "更新 2、新增 1、删除 1") {
		t.Fatalf("result summary = %q", result.ForLLM)
	}
	if got := readWorkspaceFile(t, ws, "a.txt"); got != "alpha\nBETA\ngamma\ndelta\n" {
		t.Fatalf("a.txt = %q", got)
	}
	if got := readWorkspaceFile(t, ws, "b.txt"); got != "ONE\ntwo\nthree\n" {
		t.Fatalf("b.txt = %q", got)
	}
	if got := readWorkspaceFile(t, ws, "new/nested.txt"); got != "hello\nworld\n" {
		t.Fatalf("new file = %q", got)
	}
	if _, err := os.Stat(filepath.Join(ws, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("old.txt should be deleted, stat err=%v", err)
	}
}

func TestEditFilePatchConflictRejectsWholePatch(t *testing.T) {
	tool, ws := newPatchTool(t)
	writeWorkspaceFile(t, ws, "a.txt", "alpha\nbeta\n")
	writeWorkspaceFile(t, ws, "b.txt", "keep\n")

	// 第一个文件成功，第二个 hunk 不匹配：整份补丁必须拒绝，a.txt 不被修改。
	patch := `*** Begin Patch
*** Update File: a.txt
@@
-alpha
+ALPHA
*** Update File: b.txt
@@
-not-there
+whatever
*** End Patch`
	result := tool.Execute(context.Background(), map[string]any{"mode": "patch", "patch": patch})
	if !result.IsError {
		t.Fatal("conflicting patch must fail")
	}
	if !strings.Contains(result.ForLLM, "补丁冲突") {
		t.Fatalf("error = %q", result.ForLLM)
	}
	if got := readWorkspaceFile(t, ws, "a.txt"); got != "alpha\nbeta\n" {
		t.Fatalf("a.txt must be unchanged, got %q", got)
	}
}

func TestEditFilePatchAddExistingConflicts(t *testing.T) {
	tool, ws := newPatchTool(t)
	writeWorkspaceFile(t, ws, "exists.txt", "x\n")
	patch := "*** Begin Patch\n*** Add File: exists.txt\n+y\n*** End Patch"
	result := tool.Execute(context.Background(), map[string]any{"mode": "patch", "patch": patch})
	if !result.IsError || !strings.Contains(result.ForLLM, "已存在") {
		t.Fatalf("add existing must fail, got %+v", result)
	}
	if got := readWorkspaceFile(t, ws, "exists.txt"); got != "x\n" {
		t.Fatalf("exists.txt changed: %q", got)
	}
}

func TestEditFilePatchRejectsMemoryPath(t *testing.T) {
	tool, ws := newPatchTool(t)
	writeWorkspaceFile(t, ws, "memory/MEMORY.md", "# index\n")
	patch := "*** Begin Patch\n*** Update File: memory/MEMORY.md\n@@\n-# index\n+# changed\n*** End Patch"
	result := tool.Execute(context.Background(), map[string]any{"mode": "patch", "patch": patch})
	if !result.IsError || !strings.Contains(result.ForLLM, "memory") {
		t.Fatalf("memory patch must be rejected, got %+v", result)
	}
	if got := readWorkspaceFile(t, ws, "memory/MEMORY.md"); got != "# index\n" {
		t.Fatalf("memory file changed: %q", got)
	}
}

func TestEditFilePatchPathGuard(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	tool := NewEditFileTool(ws, true)
	patch := "*** Begin Patch\n*** Add File: ../escape.txt\n+evil\n*** End Patch"
	result := tool.Execute(context.Background(), map[string]any{"mode": "patch", "patch": patch})
	if !result.IsError {
		t.Fatal("path escape must be rejected")
	}
	if _, err := os.Stat(filepath.Join(root, "escape.txt")); !os.IsNotExist(err) {
		t.Fatalf("escape file must not be created, stat err=%v", err)
	}
}

func TestEditFilePatchSchemaAndDefaultMode(t *testing.T) {
	tool, ws := newPatchTool(t)
	writeWorkspaceFile(t, ws, "a.txt", "old\n")

	// 默认模式仍是 replace（向后兼容）。
	result := tool.Execute(context.Background(), map[string]any{
		"path": "a.txt", "old_text": "old", "new_text": "new",
	})
	if result.IsError {
		t.Fatalf("default replace failed: %s", result.ForLLM)
	}
	if got := readWorkspaceFile(t, ws, "a.txt"); got != "new\n" {
		t.Fatalf("a.txt = %q", got)
	}

	params := tool.Parameters()
	if _, ok := params["anyOf"]; !ok {
		t.Fatal("schema must declare anyOf for replace/patch inputs")
	}
}

// failingPatchFs 模拟第二个文件写入失败，用于验证多文件写入回滚。
type failingPatchFs struct {
	files      map[string][]byte
	failOn     string
	writeCalls int
}

func (f *failingPatchFs) ReadFile(path string) ([]byte, error) {
	data, ok := f.files[path]
	if !ok {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), data...), nil
}

func (f *failingPatchFs) WriteFile(path string, data []byte) error {
	f.writeCalls++
	if path == f.failOn {
		return errors.New("disk full")
	}
	f.files[path] = append([]byte(nil), data...)
	return nil
}

func (f *failingPatchFs) RemoveFile(path string) error {
	delete(f.files, path)
	return nil
}

func (f *failingPatchFs) ReadDir(string) ([]os.DirEntry, error) { return nil, nil }
func (f *failingPatchFs) Open(string) (fs.File, error)          { return nil, os.ErrNotExist }

func TestApplyPatchOpsAtomicRollback(t *testing.T) {
	fsys := &failingPatchFs{files: map[string][]byte{
		"a.txt": []byte("alpha\n"),
		"b.txt": []byte("beta\n"),
	}, failOn: "b.txt"}
	ops := []patchOp{
		{kind: patchOpUpdate, path: "a.txt", hunks: []patchHunk{{lines: []patchHunkLine{
			{prefix: '-', text: "alpha"}, {prefix: '+', text: "ALPHA"},
		}}}},
		{kind: patchOpUpdate, path: "b.txt", hunks: []patchHunk{{lines: []patchHunkLine{
			{prefix: '-', text: "beta"}, {prefix: '+', text: "BETA"},
		}}}},
	}
	_, err := applyPatchOps(fsys, "", ops)
	if err == nil || !strings.Contains(err.Error(), "已回滚") {
		t.Fatalf("expected rollback error, got %v", err)
	}
	if got := string(fsys.files["a.txt"]); got != "alpha\n" {
		t.Fatalf("a.txt must be rolled back, got %q", got)
	}
	if got := string(fsys.files["b.txt"]); got != "beta\n" {
		t.Fatalf("b.txt must stay original, got %q", got)
	}
}

func TestEditFilePatchTokenComparison(t *testing.T) {
	patch := `*** Begin Patch
*** Update File: a.go
@@
-func a() int { return 1 }
+func a() int { return 2 }
@@
-func b() int { return 3 }
+func b() int { return 4 }
*** Update File: b.go
@@
-func c() int { return 5 }
+func c() int { return 6 }
*** End Patch`
	replaceArgs, _ := json.Marshal([]map[string]any{
		{"path": "a.go", "old_text": "func a() int { return 1 }", "new_text": "func a() int { return 2 }"},
		{"path": "a.go", "old_text": "func b() int { return 3 }", "new_text": "func b() int { return 4 }"},
		{"path": "b.go", "old_text": "func c() int { return 5 }", "new_text": "func c() int { return 6 }"},
	})
	patchTokens := tokenizer.EstimateMessageTokens(providers.Message{Role: "user", Content: patch})
	replaceTokens := tokenizer.EstimateMessageTokens(providers.Message{Role: "user", Content: string(replaceArgs)})
	if patchTokens >= replaceTokens {
		t.Fatalf("patch tokens = %d, replace args tokens = %d; patch should not be larger", patchTokens, replaceTokens)
	}
	t.Logf("patch tokens=%d, equivalent replace args tokens=%d", patchTokens, replaceTokens)
}

func TestEditFilePatchPreservesCRLF(t *testing.T) {
	tool, ws := newPatchTool(t)
	writeWorkspaceFile(t, ws, "win.txt", "foo\r\nbar\r\n")
	patch := "*** Begin Patch\n*** Update File: win.txt\n@@\n-foo\n+FOO\n*** End Patch"
	result := tool.Execute(context.Background(), map[string]any{"mode": "patch", "patch": patch})
	if result.IsError {
		t.Fatalf("patch failed: %s", result.ForLLM)
	}
	if got := readWorkspaceFile(t, ws, "win.txt"); got != "FOO\r\nbar\r\n" {
		t.Fatalf("CRLF content = %q", got)
	}
}

func TestEditFilePatchModeOmittedInfersPatch(t *testing.T) {
	tool, ws := newPatchTool(t)
	writeWorkspaceFile(t, ws, "a.txt", "foo\n")
	patch := "*** Begin Patch\n*** Update File: a.txt\n@@\n-foo\n+bar\n*** End Patch"
	// schema 允许只给 patch；执行期也应推断为 patch（而不是误走 replace）。
	result := tool.Execute(context.Background(), map[string]any{"patch": patch})
	if result.IsError {
		t.Fatalf("patch without mode failed: %s", result.ForLLM)
	}
	if got := readWorkspaceFile(t, ws, "a.txt"); got != "bar\n" {
		t.Fatalf("a.txt = %q", got)
	}

	// patch 与 replace 参数同时出现且未指定 mode：要求显式选择，避免静默误用。
	ambiguous := tool.Execute(context.Background(), map[string]any{
		"patch": patch, "path": "a.txt", "old_text": "bar", "new_text": "baz",
	})
	if !ambiguous.IsError || !strings.Contains(ambiguous.ForLLM, "显式指定 mode") {
		t.Fatalf("ambiguous inputs must require explicit mode, got %+v", ambiguous)
	}
}
