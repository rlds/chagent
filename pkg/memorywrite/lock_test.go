// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package memorywrite

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 并发写同一文件：Update/Append 在锁内完成读-改-写，
// 每个 goroutine 追加的行都必须出现在最终文件中（无丢更新、无交错）。
func TestAppend_ConcurrentSameFileNoLostUpdate(t *testing.T) {
	ws := t.TempDir()
	const workers = 8
	const linesPerWorker = 20

	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < linesPerWorker; i++ {
				line := fmt.Sprintf("worker-%d-line-%02d\n", worker, i)
				if err := Append(ws, "memory/topics/concurrent.md", line, Options{}); err != nil {
					errCh <- fmt.Errorf("worker %d append %d: %w", worker, i, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发追加失败：%v", err)
	}

	data, err := os.ReadFile(filepath.Join(ws, "memory", "topics", "concurrent.md"))
	if err != nil {
		t.Fatalf("读取结果失败：%v", err)
	}
	got := strings.TrimSuffix(string(data), "\n")
	if got == "" {
		t.Fatal("结果文件为空：所有追加均丢失")
	}
	lines := strings.Split(got, "\n")
	want := workers * linesPerWorker
	if len(lines) != want {
		t.Fatalf("行数 = %d, want %d（存在丢更新）", len(lines), want)
	}

	seen := make(map[string]struct{}, want)
	for _, line := range lines {
		var worker, idx int
		if _, err := fmt.Sscanf(line, "worker-%d-line-%d", &worker, &idx); err != nil {
			t.Fatalf("出现交错/损坏行：%q", line)
		}
		if worker < 0 || worker >= workers || idx < 0 || idx >= linesPerWorker {
			t.Fatalf("出现越界行：%q", line)
		}
		if _, dup := seen[line]; dup {
			t.Fatalf("出现重复行：%q", line)
		}
		seen[line] = struct{}{}
	}
}

// 并发整文件 Write：每次写入都是完整内容，最终文件必须等于某个写入方
// 的完整内容（不能是交错/半截内容）。
func TestWrite_ConcurrentWholeFileIsConsistent(t *testing.T) {
	ws := t.TempDir()
	const workers = 16
	contents := make([]string, workers)
	for i := range contents {
		contents[i] = fmt.Sprintf("## section-%02d\n\n%s\n", i, strings.Repeat(fmt.Sprintf("%d", i), 2048))
	}

	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if err := Write(ws, "memory/topics/whole.md", contents[idx], Options{Backup: true}); err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发整文件写入失败：%v", err)
	}

	got, err := os.ReadFile(filepath.Join(ws, "memory", "topics", "whole.md"))
	if err != nil {
		t.Fatalf("读取结果失败：%v", err)
	}
	valid := false
	for _, content := range contents {
		if string(got) == content {
			valid = true
			break
		}
	}
	if !valid {
		t.Fatalf("最终内容不是任何一次完整写入（长度=%d，疑似交错/损坏）", len(got))
	}
}

// 锁文件固定创建在 <workspace>/memory/.lock，权限 0600。
func TestWrite_CreatesLockFileWith0600(t *testing.T) {
	if !crossProcessFileLockSupported {
		t.Skip("当前平台无 flock，锁文件退化为进程内锁")
	}
	ws := t.TempDir()
	if err := Write(ws, "memory/topics/a.md", "hello", Options{}); err != nil {
		t.Fatalf("Write error = %v", err)
	}
	lockPath := filepath.Join(ws, "memory", LockFileName)
	info, err := os.Stat(lockPath)
	if err != nil {
		t.Fatalf("锁文件应存在：%v", err)
	}
	if info.Mode().Perm() != DefaultPerm {
		t.Fatalf("锁文件权限 = %o, want %o", info.Mode().Perm(), DefaultPerm)
	}
	// 锁文件不应被误当成 memory Markdown 文件处理。
	if !strings.HasPrefix(LockFileName, ".") {
		t.Fatalf("锁文件应为隐藏文件：%q", LockFileName)
	}
}

// 锁获取超时返回可诊断的 ErrLockTimeout（带 workspace/超时信息），
// 而不是无限等待。
func TestWrite_LockTimeoutIsDiagnostic(t *testing.T) {
	ws := t.TempDir()
	locked := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- Update(ws, "memory/topics/hold.md", func(current []byte) ([]byte, error) {
			close(locked)
			<-release
			return current, nil
		}, Options{})
	}()
	<-locked

	start := time.Now()
	err := Write(ws, "memory/topics/hold.md", "blocked", Options{LockTimeout: 80 * time.Millisecond})
	elapsed := time.Since(start)
	close(release)
	if holderErr := <-holderDone; holderErr != nil {
		t.Fatalf("持锁方 Update 失败：%v", holderErr)
	}

	if !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("error = %v, want ErrLockTimeout", err)
	}
	if !strings.Contains(err.Error(), ws) || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("超时错误应包含 workspace 与超时说明，got %q", err.Error())
	}
	if elapsed > 5*time.Second {
		t.Fatalf("超时等待过久：%v", elapsed)
	}
}

// Append 对不存在的文件应创建之；对空文件追加不应丢内容。
func TestAppend_CreatesFileAndPreservesContent(t *testing.T) {
	ws := t.TempDir()
	if err := Append(ws, "memory/202612/20261210.md", "first\n", Options{}); err != nil {
		t.Fatalf("Append 创建失败：%v", err)
	}
	if err := Append(ws, "memory/202612/20261210.md", "second\n", Options{}); err != nil {
		t.Fatalf("Append 追加失败：%v", err)
	}
	got, err := os.ReadFile(filepath.Join(ws, "memory", "202612", "20261210.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "first\nsecond\n" {
		t.Fatalf("content = %q", got)
	}
}
