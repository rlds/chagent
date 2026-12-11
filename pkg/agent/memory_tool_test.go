package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/memorywrite"
)

// T-MEM-02 回归：memory_edit 复用 pkg/memorywrite 护栏后，
// 备份/密钥/体积/revision 语义与原有行为保持一致。

func TestMemoryEditTool_BackupAndRevisionMessage(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	path := filepath.Join(ms.TopicsDir(), "fact.md")
	writeMemoryFile(t, path, "# Fact\n\nold value\n")
	tool := NewMemoryEditTool(ms)

	res := tool.Execute(context.Background(), map[string]any{
		"action":  "upsert_section",
		"path":    "memory/topics/fact.md",
		"section": "Fact",
		"content": "new value",
	})
	if res.IsError {
		t.Fatalf("upsert error = %s", res.ContentForLLM())
	}

	// 变更前内容应备份到 .bak。
	backup, err := os.ReadFile(path + ".bak")
	if err != nil {
		t.Fatalf("读取 .bak 失败：%v", err)
	}
	if !strings.Contains(string(backup), "old value") {
		t.Fatalf(".bak 应包含变更前内容，got %q", backup)
	}

	// 成功文案保持 revision=sha256:<hex> 格式。
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "revision=" + memorywrite.Revision(updated)
	if !strings.Contains(res.ContentForLLM(), want) {
		t.Fatalf("成功文案应包含 %q，got %q", want, res.ContentForLLM())
	}
	if !strings.Contains(res.ContentForLLM(), "new_bytes=") {
		t.Fatalf("成功文案应保留 new_bytes 字段：%q", res.ContentForLLM())
	}
}

func TestMemoryEditTool_DailyAppendSplitsAndReadsParts(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	daily := ms.getTodayFile()
	if err := os.MkdirAll(filepath.Dir(daily), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(daily, []byte(strings.Repeat("old\n", memorywrite.DailyMaxBytes/4)), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := NewMemoryEditTool(ms)
	res := tool.Execute(context.Background(), map[string]any{
		"action":  "append_section",
		"path":    filepath.ToSlash(filepath.Join("memory", filepath.Base(filepath.Dir(daily)), filepath.Base(daily))),
		"section": "清理",
		"content": "本次清理完成，复跑幂等。",
	})
	if res.IsError {
		t.Fatalf("daily append error = %s", res.ContentForLLM())
	}
	parts := memorywrite.DailyPartPaths(daily)
	if len(parts) < 2 {
		t.Fatalf("daily parts = %v, want split parts", parts)
	}
	for _, part := range parts {
		info, err := os.Stat(part)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > memorywrite.DailyMaxBytes {
			t.Fatalf("daily part %s size = %d, want <= %d", part, info.Size(), memorywrite.DailyMaxBytes)
		}
	}
	combined := memorywrite.ReadDailyParts(daily)
	if !strings.Contains(combined, "本次清理完成") {
		t.Fatalf("combined daily content missing appended section")
	}

	read := tool.Execute(context.Background(), map[string]any{
		"action":  "read_section",
		"path":    filepath.ToSlash(filepath.Join("memory", filepath.Base(filepath.Dir(daily)), filepath.Base(daily))),
		"section": "清理",
	})
	if read.IsError || !strings.Contains(read.ContentForLLM(), "本次清理完成") {
		t.Fatalf("read_section across daily parts failed: %s", read.ContentForLLM())
	}
}

func TestMemoryEditTool_SecretRejectedWithoutBackup(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	path := filepath.Join(ms.TopicsDir(), "fact.md")
	writeMemoryFile(t, path, "# Fact\n\nold value\n")
	tool := NewMemoryEditTool(ms)

	res := tool.Execute(context.Background(), map[string]any{
		"action":  "upsert_section",
		"path":    "memory/topics/fact.md",
		"section": "Fact",
		"content": "token=hunter2",
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "密钥") {
		t.Fatalf("疑似密钥应被拒绝，got %q (IsError=%v)", res.ContentForLLM(), res.IsError)
	}
	if got, _ := os.ReadFile(path); !strings.Contains(string(got), "old value") {
		t.Fatalf("被拒绝的写入不应修改文件：%q", got)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("被拒绝的写入不应产生 .bak：%v", err)
	}
	if stats := ms.Stats(); stats.SecretRejected != 1 {
		t.Fatalf("SecretRejected = %d, want 1", stats.SecretRejected)
	}
}

func TestMemoryEditTool_ContentOversizeRejected(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	tool := NewMemoryEditTool(ms)

	res := tool.Execute(context.Background(), map[string]any{
		"action":  "upsert_section",
		"path":    "memory/topics/big.md",
		"section": "Big",
		"content": strings.Repeat("a", memorywrite.FactMaxBytes+1),
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "content 过大") {
		t.Fatalf("content 超限应被拒绝，got %q (IsError=%v)", res.ContentForLLM(), res.IsError)
	}
}

func TestMemoryEditTool_IndexFileSizeLimit(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	tool := NewMemoryEditTool(ms)

	// 单条 content 在事实上限内，但写入 MEMORY.md 后超过索引上限 8KB。
	res := tool.Execute(context.Background(), map[string]any{
		"action":  "upsert_section",
		"path":    "memory/MEMORY.md",
		"section": "Long",
		"content": strings.Repeat("a", memorywrite.IndexMaxBytes),
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "写入后文件过大") {
		t.Fatalf("索引文件超限应被拒绝，got %q (IsError=%v)", res.ContentForLLM(), res.IsError)
	}
}

func TestMemoryEditTool_RevisionSemanticsUnchanged(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	path := filepath.Join(ms.TopicsDir(), "fact.md")
	writeMemoryFile(t, path, "# Fact\n\nold\n")
	tool := NewMemoryEditTool(ms)

	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	res := tool.Execute(context.Background(), map[string]any{
		"action":            "upsert_section",
		"path":              "memory/topics/fact.md",
		"section":           "Fact",
		"content":           "new",
		"expected_revision": memorywrite.Revision(current),
	})
	if res.IsError {
		t.Fatalf("revision 匹配时应允许写入：%s", res.ContentForLLM())
	}

	// 过期 revision 冲突文案与计数保持不变。
	res = tool.Execute(context.Background(), map[string]any{
		"action":            "upsert_section",
		"path":              "memory/topics/fact.md",
		"section":           "Fact",
		"content":           "newer",
		"expected_revision": memorywrite.Revision(current),
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "memory revision 冲突：文件已被其他操作修改，请重新读取后再写。") {
		t.Fatalf("revision 冲突文案应保持不变，got %q", res.ContentForLLM())
	}
	if stats := ms.Stats(); stats.EditConflicts != 1 {
		t.Fatalf("EditConflicts = %d, want 1", stats.EditConflicts)
	}
}

func TestMemoryEditTool_RejectsSymlinkEscape(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	outside := t.TempDir()
	target := filepath.Join(outside, "target.md")
	if err := os.WriteFile(target, []byte("# outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(ms.TopicsDir(), "link.md")); err != nil {
		t.Skipf("当前平台不支持符号链接：%v", err)
	}
	tool := NewMemoryEditTool(ms)

	res := tool.Execute(context.Background(), map[string]any{
		"action":  "upsert_section",
		"path":    "memory/topics/link.md",
		"section": "X",
		"content": "hijack",
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "符号链接指向 memory 目录之外") {
		t.Fatalf("符号链接逃逸应被拒绝，got %q (IsError=%v)", res.ContentForLLM(), res.IsError)
	}
	if got, _ := os.ReadFile(target); string(got) != "# outside\n" {
		t.Fatalf("逃逸目标不应被改写：%q", got)
	}
}

func TestMemoryEditTool_NonMarkdownRejected(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	tool := NewMemoryEditTool(ms)

	res := tool.Execute(context.Background(), map[string]any{
		"action":  "append_section",
		"path":    "memory/topics/fact.txt",
		"content": "x",
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "只允许 Markdown 文件") {
		t.Fatalf("非 Markdown 文件应被拒绝，got %q", res.ContentForLLM())
	}
}
