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
	"testing"
)

func TestIsMemoryPath_RelativeAndAbsolute(t *testing.T) {
	ws := t.TempDir()
	cases := []struct {
		name string
		path string
		want bool
	}{
		{"relative index", "memory/MEMORY.md", true},
		{"relative nested", "memory/topics/fact.md", true},
		{"relative daily note", "memory/202612/20261210.md", true},
		{"absolute memory file", filepath.Join(ws, "memory", "MEMORY.md"), true},
		{"cleaned relative", "memory/./topics/../topics/fact.md", true},
		{"memory dir itself", "memory", false},
		{"memory dir trailing slash", "memory/", false},
		{"similar prefix dir", "memories/x.md", false},
		{"workspace root file", "MEMORY.md", false},
		{"outside workspace", filepath.Join(filepath.Dir(ws), "outside.md"), false},
		{"parent traversal", "../memory/x.md", false},
		{"escape via parent", "memory/../../etc/passwd", false},
		{"empty path", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsMemoryPath(ws, tc.path); got != tc.want {
				t.Fatalf("IsMemoryPath(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

func TestIsMemoryPath_EmptyWorkspace(t *testing.T) {
	if IsMemoryPath("", "memory/MEMORY.md") {
		t.Fatal("空工作区不应判定为 memory 路径")
	}
}

func TestIsMemoryPath_SiblingWithSharedPrefix(t *testing.T) {
	ws := t.TempDir()
	sibling := ws + "-evil"
	if IsMemoryPath(ws, filepath.Join(sibling, "memory", "x.md")) {
		t.Fatal("共享前缀的兄弟目录不应判定为 memory 路径")
	}
}

func TestResolveMemoryPath_ReturnsAbsoluteCleanPath(t *testing.T) {
	ws := t.TempDir()
	got, err := ResolveMemoryPath(ws, "memory/topics/../MEMORY.md")
	if err != nil {
		t.Fatalf("ResolveMemoryPath error = %v", err)
	}
	want := filepath.Join(ws, "memory", "MEMORY.md")
	if got != want {
		t.Fatalf("resolved = %q, want %q", got, want)
	}

	abs := filepath.Join(ws, "memory", "topics", "fact.md")
	got, err = ResolveMemoryPath(ws, abs)
	if err != nil || got != abs {
		t.Fatalf("absolute resolve = %q, err=%v, want %q", got, err, abs)
	}
}

func TestResolveMemoryPath_RejectsOutside(t *testing.T) {
	ws := t.TempDir()
	for _, p := range []string{"other/x.md", "../x.md", "/etc/passwd", "memory/../../x.md", ""} {
		if _, err := ResolveMemoryPath(ws, p); !errors.Is(err, ErrNotMemoryPath) {
			t.Fatalf("ResolveMemoryPath(%q) error = %v, want ErrNotMemoryPath", p, err)
		}
	}
}

func TestResolveMemoryPath_NonexistentFileAllowed(t *testing.T) {
	ws := t.TempDir()
	got, err := ResolveMemoryPath(ws, "memory/topics/brand-new.md")
	if err != nil {
		t.Fatalf("不存在的新文件应允许解析：%v", err)
	}
	if !IsMemoryPath(ws, got) {
		t.Fatalf("解析结果 %q 应判定为 memory 路径", got)
	}
}

func TestResolveMemoryPath_RejectsSymlinkFileEscape(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.md")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	memoryDir := filepath.Join(ws, "memory")
	if err := os.MkdirAll(memoryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(memoryDir, "escape.md")
	if err := os.Symlink(outsideFile, link); err != nil {
		t.Skipf("当前平台不支持符号链接：%v", err)
	}

	if IsMemoryPath(ws, "memory/escape.md") {
		t.Fatal("符号链接逃逸文件不应判定为 memory 路径")
	}
	if _, err := ResolveMemoryPath(ws, "memory/escape.md"); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("error = %v, want ErrPathEscape", err)
	}
}

func TestResolveMemoryPath_RejectsSymlinkDirEscape(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	memoryDir := filepath.Join(ws, "memory")
	if err := os.MkdirAll(memoryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(memoryDir, "linkdir")); err != nil {
		t.Skipf("当前平台不支持符号链接：%v", err)
	}

	if _, err := ResolveMemoryPath(ws, "memory/linkdir/new.md"); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("error = %v, want ErrPathEscape", err)
	}
}

func TestResolveMemoryPath_AllowsSymlinkWithinMemory(t *testing.T) {
	ws := t.TempDir()
	memoryDir := filepath.Join(ws, "memory")
	topics := filepath.Join(memoryDir, "topics")
	if err := os.MkdirAll(topics, 0o755); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(topics, "real.md")
	if err := os.WriteFile(real, []byte("# real\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("topics", "real.md"), filepath.Join(memoryDir, "alias.md")); err != nil {
		t.Skipf("当前平台不支持符号链接：%v", err)
	}
	if !IsMemoryPath(ws, "memory/alias.md") {
		t.Fatal("指向 memory 目录内部的符号链接应判定为 memory 路径")
	}
}
