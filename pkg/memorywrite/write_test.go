// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package memorywrite

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAppendDaily_RollsToNewestWithinLimit(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "202612", "20261210.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// 模拟历史遗留的超大日报。
	old := strings.Repeat("old-line\n", DailyMaxBytes/5)
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	suffix := "NEWEST_LINE\n"
	if err := AppendDaily(ws, "memory/202612/20261210.md", suffix, Options{Backup: true}); err != nil {
		t.Fatalf("AppendDaily error = %v", err)
	}
	parts := DailyPartPaths(path)
	if len(parts) < 2 {
		t.Fatalf("daily parts = %v, want split into multiple files", parts)
	}
	for _, part := range parts {
		info, err := os.Stat(part)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > DailyMaxBytes {
			t.Fatalf("daily part %s size = %d, want <= %d", part, info.Size(), DailyMaxBytes)
		}
	}
	if combined := ReadDailyParts(path); !strings.HasSuffix(combined, suffix) {
		t.Fatalf("combined daily content must keep newest line, tail = %q", combined[max(0, len(combined)-80):])
	}
}

func TestAppendDaily_SplitsWithoutBreakingUTF8(t *testing.T) {
	ws := t.TempDir()
	suffix := strings.Repeat("中文记录", 80) // 960 字节，超过分片上限 100。
	if err := AppendDailyWithLimit(ws, "memory/202612/20261210.md", suffix, 100, Options{}); err != nil {
		t.Fatalf("AppendDailyWithLimit error = %v", err)
	}
	base := filepath.Join(ws, "memory", "202612", "20261210.md")
	parts := DailyPartPaths(base)
	if len(parts) < 2 {
		t.Fatalf("parts = %v, want multiple files", parts)
	}
	if got := ReadDailyParts(base); got != suffix {
		t.Fatalf("split content mismatch: got %q, want %q", got, suffix)
	}
}

func TestAppendDaily_FillsExistingPartBeforeNew(t *testing.T) {
	ws := t.TempDir()
	base := filepath.Join(ws, "memory", "202612", "20261211.md")
	if err := os.MkdirAll(filepath.Dir(base), 0o755); err != nil {
		t.Fatal(err)
	}
	// 基础文件只剩约 500 字节空间，单次追加 1KiB 放不下。
	full := strings.Repeat("x\n", (DailyMaxBytes-500)/2)
	if err := os.WriteFile(base, []byte(full), 0o600); err != nil {
		t.Fatal(err)
	}
	payload := strings.Repeat("y", 1000) + "\n"
	if err := AppendDailyWithLimit(ws, "memory/202612/20261211.md", payload, DailyMaxBytes, Options{}); err != nil {
		t.Fatal(err)
	}
	if err := AppendDailyWithLimit(ws, "memory/202612/20261211.md", payload, DailyMaxBytes, Options{}); err != nil {
		t.Fatal(err)
	}
	parts := DailyPartPaths(base)
	if len(parts) != 2 {
		t.Fatalf("parts = %v, want base + one continuation", parts)
	}
	info, err := os.Stat(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() < 2000 {
		t.Fatalf("continuation size = %d, want both appends in same part", info.Size())
	}
}

func TestWrite_CreatesNestedMemoryFile(t *testing.T) {
	ws := t.TempDir()
	content := "# Fact\n\nWhy: 单元测试。\n"
	if err := Write(ws, "memory/topics/new.md", content, Options{}); err != nil {
		t.Fatalf("Write error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(ws, "memory", "topics", "new.md"))
	if err != nil {
		t.Fatalf("读取写入结果失败：%v", err)
	}
	if string(got) != content {
		t.Fatalf("content = %q, want %q", got, content)
	}
	info, err := os.Stat(filepath.Join(ws, "memory", "topics", "new.md"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != DefaultPerm {
		t.Fatalf("perm = %o, want %o", info.Mode().Perm(), DefaultPerm)
	}
	// 新文件不应产生备份。
	if _, err := os.Stat(filepath.Join(ws, "memory", "topics", "new.md.bak")); !os.IsNotExist(err) {
		t.Fatalf(".bak 不应存在：%v", err)
	}
	// 不应残留临时文件。
	entries, _ := os.ReadDir(filepath.Join(ws, "memory", "topics"))
	if len(entries) != 1 {
		t.Fatalf("目录内容 = %v, 应只有目标文件", entries)
	}
}

func TestWrite_RejectsOutsideMemoryPath(t *testing.T) {
	ws := t.TempDir()
	err := Write(ws, "other/x.md", "content", Options{})
	if !errors.Is(err, ErrNotMemoryPath) {
		t.Fatalf("error = %v, want ErrNotMemoryPath", err)
	}
	if !strings.Contains(err.Error(), "拒绝写入 memory 文件") {
		t.Fatalf("错误信息应可诊断：%s", err.Error())
	}
	if _, statErr := os.Stat(filepath.Join(ws, "other", "x.md")); !os.IsNotExist(statErr) {
		t.Fatalf("越界路径不应被写入：%v", statErr)
	}
}

func TestWrite_RejectsSymlinkEscape(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "target.md")
	if err := os.WriteFile(target, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	memoryDir := filepath.Join(ws, "memory")
	if err := os.MkdirAll(memoryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(memoryDir, "link.md")); err != nil {
		t.Skipf("当前平台不支持符号链接：%v", err)
	}

	err := Write(ws, "memory/link.md", "hijack", Options{Backup: true})
	if !errors.Is(err, ErrPathEscape) {
		t.Fatalf("error = %v, want ErrPathEscape", err)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "outside" {
		t.Fatalf("逃逸目标被改写：%q", got)
	}
}

func TestWrite_BacksUpExistingFile(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "MEMORY.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Write(ws, "memory/MEMORY.md", "new", Options{Backup: true}); err != nil {
		t.Fatalf("Write error = %v", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "new" {
		t.Fatalf("content = %q, want new", got)
	}
	backup, err := os.ReadFile(path + ".bak")
	if err != nil {
		t.Fatalf("读取 .bak 失败：%v", err)
	}
	if string(backup) != "old" {
		t.Fatalf(".bak content = %q, want old", backup)
	}
}

func TestWrite_BacksUpEmptyExistingFile(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "topics", "empty.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Write(ws, "memory/topics/empty.md", "filled", Options{Backup: true}); err != nil {
		t.Fatalf("Write error = %v", err)
	}
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("已存在的空文件也应备份：%v", err)
	}
}

func TestWrite_NoBackupWhenDisabled(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "topics", "fact.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Write(ws, "memory/topics/fact.md", "new", Options{}); err != nil {
		t.Fatalf("Write error = %v", err)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("未开启 Backup 时不应产生 .bak：%v", err)
	}
}

func TestWrite_RevisionMatch(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "topics", "fact.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	old := []byte("old content")
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}

	err := Write(ws, "memory/topics/fact.md", "new content", Options{
		Backup:          true,
		RequireRevision: Revision(old),
	})
	if err != nil {
		t.Fatalf("revision 匹配时应允许写入：%v", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "new content" {
		t.Fatalf("content = %q", got)
	}
}

func TestWrite_RevisionConflict(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "topics", "fact.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("current"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := Write(ws, "memory/topics/fact.md", "new", Options{RequireRevision: "sha256:deadbeef"})
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("error = %v, want ErrRevisionConflict", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "current" {
		t.Fatalf("revision 冲突时不应写入，content = %q", got)
	}
	if _, statErr := os.Stat(path + ".bak"); !os.IsNotExist(statErr) {
		t.Fatalf("revision 冲突时不应备份：%v", statErr)
	}
}

func TestWrite_RevisionOfMissingFileMatchesEmptyContent(t *testing.T) {
	ws := t.TempDir()
	err := Write(ws, "memory/topics/new.md", "created", Options{RequireRevision: Revision(nil)})
	if err != nil {
		t.Fatalf("空文件 revision 应匹配：%v", err)
	}
}

func TestWrite_RejectsSecretAndOversize(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "topics", "x.md")
	if err := Write(ws, "memory/topics/x.md", "token=hunter2", Options{}); !IsSecretError(err) {
		t.Fatalf("密钥内容应被拒绝，error = %v", err)
	}
	if err := Write(ws, "memory/topics/x.md", strings.Repeat("a", FactMaxBytes+1), Options{}); err == nil {
		t.Fatal("超限内容应被拒绝")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("被拒绝的内容不应落盘：%v", err)
	}
}

func TestWrite_AppliesIndexLimit(t *testing.T) {
	ws := t.TempDir()
	if err := Write(ws, "memory/MEMORY.md", strings.Repeat("a", IndexMaxBytes+1), Options{}); err == nil {
		t.Fatal("索引文件超限应被拒绝")
	}
	// 同样的内容写入普通事实文件（上限 32KB）应允许。
	if err := Write(ws, "memory/topics/fact.md", strings.Repeat("a", IndexMaxBytes+1), Options{}); err != nil {
		t.Fatalf("事实文件在 32KB 上限内应允许：%v", err)
	}
}

func TestRevision_Format(t *testing.T) {
	got := Revision([]byte("hello"))
	if !strings.HasPrefix(got, RevisionPrefix) {
		t.Fatalf("revision = %q, 应以 %q 开头", got, RevisionPrefix)
	}
	if got != Revision([]byte("hello")) {
		t.Fatal("相同内容 revision 应稳定")
	}
	if got == Revision([]byte("hello!")) {
		t.Fatal("不同内容 revision 应不同")
	}
}

func TestCheckRevision_EmptyExpectedSkips(t *testing.T) {
	if err := CheckRevision([]byte("anything"), "  "); err != nil {
		t.Fatalf("空 expected 应跳过校验：%v", err)
	}
}
