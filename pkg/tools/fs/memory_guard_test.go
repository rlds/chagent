// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package fstools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/memorywrite"
)

func writeFileForTest(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFileForTest(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败：%v", path, err)
	}
	return string(content)
}

func TestMemoryGuard_WriteFileRejectsSecret(t *testing.T) {
	ws := t.TempDir()
	tool := NewWriteFileTool(ws, true)

	res := tool.Execute(context.Background(), map[string]any{
		"path":    "memory/topics/secret.md",
		"content": "password=hunter2",
	})
	if !res.IsError {
		t.Fatal("memory 路径写入疑似密钥应被拒绝")
	}
	if !strings.Contains(res.ContentForLLM(), "密钥") {
		t.Fatalf("错误信息应说明密钥拒绝：%q", res.ContentForLLM())
	}
	if _, err := os.Stat(filepath.Join(ws, "memory", "topics", "secret.md")); !os.IsNotExist(err) {
		t.Fatalf("被拒绝的内容不应落盘：%v", err)
	}
}

func TestMemoryGuard_WriteFileRejectsOversize(t *testing.T) {
	ws := t.TempDir()
	tool := NewWriteFileTool(ws, true)

	res := tool.Execute(context.Background(), map[string]any{
		"path":    "memory/topics/big.md",
		"content": strings.Repeat("a", 32*1024+1),
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "过大") {
		t.Fatalf("超限事实文件应被拒绝，got %q (IsError=%v)", res.ContentForLLM(), res.IsError)
	}

	// MEMORY.md 上限 8KB：32KB 内的内容也必须被拒绝。
	res = tool.Execute(context.Background(), map[string]any{
		"path":    "memory/MEMORY.md",
		"content": strings.Repeat("a", 9*1024),
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "过大") {
		t.Fatalf("超限索引文件应被拒绝，got %q (IsError=%v)", res.ContentForLLM(), res.IsError)
	}
}

func TestMemoryGuard_WriteFileBackupAndAtomic(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "topics", "fact.md")
	writeFileForTest(t, path, "old content")
	tool := NewWriteFileTool(ws, true)

	res := tool.Execute(context.Background(), map[string]any{
		"path":      "memory/topics/fact.md",
		"content":   "new content",
		"overwrite": true,
	})
	if res.IsError {
		t.Fatalf("写入失败：%s", res.ContentForLLM())
	}
	if got := readFileForTest(t, path); got != "new content" {
		t.Fatalf("content = %q, want new content", got)
	}
	if got := readFileForTest(t, path+".bak"); got != "old content" {
		t.Fatalf(".bak content = %q, want old content", got)
	}
}

func TestMemoryGuard_WriteFileKeepsOverwriteGuard(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "topics", "fact.md")
	writeFileForTest(t, path, "old")
	tool := NewWriteFileTool(ws, true)

	res := tool.Execute(context.Background(), map[string]any{
		"path":    "memory/topics/fact.md",
		"content": "new",
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "overwrite=true") {
		t.Fatalf("原有覆盖保护文案应保持：%q", res.ContentForLLM())
	}
	if got := readFileForTest(t, path); got != "old" {
		t.Fatalf("未覆盖时文件不应变化：%q", got)
	}
}

func TestMemoryGuard_WriteFileRejectsSymlinkEscape(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "target.md")
	writeFileForTest(t, target, "outside")
	memoryDir := filepath.Join(ws, "memory")
	if err := os.MkdirAll(memoryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(memoryDir, "link.md")); err != nil {
		t.Skipf("当前平台不支持符号链接：%v", err)
	}
	tool := NewWriteFileTool(ws, true)

	res := tool.Execute(context.Background(), map[string]any{
		"path":      "memory/link.md",
		"content":   "hijack",
		"overwrite": true,
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "逃逸") {
		t.Fatalf("符号链接逃逸应被拒绝：%q (IsError=%v)", res.ContentForLLM(), res.IsError)
	}
	if got := readFileForTest(t, target); got != "outside" {
		t.Fatalf("逃逸目标不应被改写：%q", got)
	}
}

func TestMemoryGuard_EditFileBackupAndDiff(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "topics", "fact.md")
	writeFileForTest(t, path, "hello world")
	tool := NewEditFileTool(ws, true)

	res := tool.Execute(context.Background(), map[string]any{
		"path":     "memory/topics/fact.md",
		"old_text": "world",
		"new_text": "memory",
	})
	if res.IsError {
		t.Fatalf("memory 编辑失败：%s", res.ContentForLLM())
	}
	if got := readFileForTest(t, path); got != "hello memory" {
		t.Fatalf("content = %q, want %q", got, "hello memory")
	}
	if got := readFileForTest(t, path+".bak"); got != "hello world" {
		t.Fatalf(".bak content = %q, want %q", got, "hello world")
	}

	// 非 memory 路径行为不变：仍返回 diff，且不产生 .bak。
	normal := filepath.Join(ws, "notes.txt")
	writeFileForTest(t, normal, "hello world")
	res = tool.Execute(context.Background(), map[string]any{
		"path":     "notes.txt",
		"old_text": "world",
		"new_text": "there",
	})
	if res.IsError {
		t.Fatalf("普通文件编辑失败：%s", res.ContentForLLM())
	}
	if _, err := os.Stat(normal + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("非 memory 路径不应产生 .bak：%v", err)
	}
	if got := readFileForTest(t, normal); got != "hello there" {
		t.Fatalf("普通文件 content = %q", got)
	}
}

func TestMemoryGuard_EditFileRejectsSecret(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "topics", "fact.md")
	writeFileForTest(t, path, "hello world")
	tool := NewEditFileTool(ws, true)

	res := tool.Execute(context.Background(), map[string]any{
		"path":     "memory/topics/fact.md",
		"old_text": "world",
		"new_text": "token=hunter2",
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "密钥") {
		t.Fatalf("编辑为密钥内容应被拒绝：%q (IsError=%v)", res.ContentForLLM(), res.IsError)
	}
	if got := readFileForTest(t, path); got != "hello world" {
		t.Fatalf("被拒绝的编辑不应落盘：%q", got)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("被拒绝的编辑不应产生 .bak：%v", err)
	}
}

func TestMemoryGuard_AppendFileBackupAndLimits(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "202612", "20261210.md")
	writeFileForTest(t, path, "第一条\n")
	tool := NewAppendFileTool(ws, true)

	res := tool.Execute(context.Background(), map[string]any{
		"path":    "memory/202612/20261210.md",
		"content": "第二条\n",
	})
	if res.IsError {
		t.Fatalf("memory 追加失败：%s", res.ContentForLLM())
	}
	if got := readFileForTest(t, path); got != "第一条\n第二条\n" {
		t.Fatalf("content = %q", got)
	}
	if got := readFileForTest(t, path+".bak"); got != "第一条\n" {
		t.Fatalf(".bak content = %q", got)
	}

	// 密钥追加拒绝。
	res = tool.Execute(context.Background(), map[string]any{
		"path":    "memory/202612/20261210.md",
		"content": "bearer abcdefghijklmnop",
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "密钥") {
		t.Fatalf("追加密钥内容应被拒绝：%q", res.ContentForLLM())
	}

	// 非日报 memory 文件仍按 FactMaxBytes 拒绝超过 32KiB 的追加。
	res = tool.Execute(context.Background(), map[string]any{
		"path":    "memory/topics/fact.md",
		"content": strings.Repeat("x", 33*1024),
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "过大") {
		t.Fatalf("非日报超限应被拒绝：%q", res.ContentForLLM())
	}

	// 日报文件按 DailyMaxBytes 滚动：超限时保留最新内容，不报错。
	res = tool.Execute(context.Background(), map[string]any{
		"path":    "memory/202612/20261210.md",
		"content": strings.Repeat("y\n", 80*1024/2) + "TAIL_MARKER\n",
	})
	if res.IsError {
		t.Fatalf("日报追加应滚动而非失败：%s", res.ContentForLLM())
	}
	parts := memorywrite.DailyPartPaths(path)
	if len(parts) < 2 {
		t.Fatalf("日报应拆分为多个文件，parts = %v", parts)
	}
	for _, part := range parts {
		info, err := os.Stat(part)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > memorywrite.DailyMaxBytes {
			t.Fatalf("日报分片 %s 大小 = %d，超过上限", part, info.Size())
		}
	}
	combined := memorywrite.ReadDailyParts(path)
	if !strings.Contains(combined, "TAIL_MARKER\n") {
		t.Fatalf("日报拆分后应保留最新内容")
	}
}

func TestMemoryGuard_AppendFileCreatesNewMemoryFile(t *testing.T) {
	ws := t.TempDir()
	tool := NewAppendFileTool(ws, true)

	res := tool.Execute(context.Background(), map[string]any{
		"path":    "memory/202612/20261210.md",
		"content": "今日进展\n",
	})
	if res.IsError {
		t.Fatalf("追加到新 memory 文件失败：%s", res.ContentForLLM())
	}
	path := filepath.Join(ws, "memory", "202612", "20261210.md")
	if got := readFileForTest(t, path); got != "今日进展\n" {
		t.Fatalf("content = %q", got)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("新文件不应产生 .bak：%v", err)
	}
}

func TestMemoryGuard_NonMemoryContentUnchanged(t *testing.T) {
	ws := t.TempDir()
	tool := NewWriteFileTool(ws, true)

	// 非 memory 路径不做密钥/体积护栏，保持原有行为。
	res := tool.Execute(context.Background(), map[string]any{
		"path":    "notes/secret.txt",
		"content": "password=hunter2",
	})
	if res.IsError {
		t.Fatalf("非 memory 路径不应触发密钥护栏：%s", res.ContentForLLM())
	}
	got := readFileForTest(t, filepath.Join(ws, "notes", "secret.txt"))
	if got != "password=hunter2" {
		t.Fatalf("普通文件 content = %q", got)
	}
	if _, err := os.Stat(filepath.Join(ws, "notes", "secret.txt.bak")); !os.IsNotExist(err) {
		t.Fatalf("非 memory 路径不应产生 .bak：%v", err)
	}
}
