// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package memorywrite

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 双进程跨进程锁测试使用的环境变量。子进程由测试二进制 re-exec 启动
// （不使用任何 mock 开关），通过环境变量传递 workspace 与追加参数。
const (
	flockChildWorkspaceEnv = "MEMORYWRITE_FLOCK_CHILD_WORKSPACE"
	flockChildStartEnv     = "MEMORYWRITE_FLOCK_CHILD_START"
	flockChildTagEnv       = "MEMORYWRITE_FLOCK_CHILD_TAG"
	flockChildCountEnv     = "MEMORYWRITE_FLOCK_CHILD_COUNT"

	flockChildAppends = 25
)

// childProc 描述一个被父测试 re-exec 起来的测试二进制子进程。
type childProc struct {
	tag string
	cmd *exec.Cmd
	out *bytes.Buffer
}

// TestMemoryWriteFlockChild 是双进程测试的子进程 helper。
// 正常情况下（无环境变量）跳过；父测试通过 re-exec 本测试二进制驱动它。
func TestMemoryWriteFlockChild(t *testing.T) {
	ws := os.Getenv(flockChildWorkspaceEnv)
	if ws == "" {
		t.Skip("子进程 helper：仅由 TestAppend_TwoProcessesNoLostUpdate 通过环境变量驱动")
	}
	tag := os.Getenv(flockChildTagEnv)
	startMarker := os.Getenv(flockChildStartEnv)
	count, err := strconv.Atoi(os.Getenv(flockChildCountEnv))
	if err != nil || count <= 0 {
		count = flockChildAppends
	}

	// 通知父进程"我准备好了"。
	if err := os.WriteFile(filepath.Join(ws, "ready-"+tag), []byte(tag), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "子进程写 ready 标记失败: %v\n", err)
		os.Exit(2)
	}

	// 等待父进程放行，让两个子进程尽量同时进入写锁竞争。
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, statErr := os.Stat(startMarker); statErr == nil {
			break
		}
		if time.Now().After(deadline) {
			fmt.Fprintln(os.Stderr, "子进程等待 start 标记超时")
			os.Exit(3)
		}
		time.Sleep(2 * time.Millisecond)
	}

	for i := 0; i < count; i++ {
		line := fmt.Sprintf("%s-%03d\n", tag, i)
		if err := Append(ws, "memory/append.md", line, Options{}); err != nil {
			fmt.Fprintf(os.Stderr, "子进程 %s 第 %d 次 Append 失败: %v\n", tag, i, err)
			os.Exit(4)
		}
	}
	os.Exit(0)
}

// TestAppend_TwoProcessesNoLostUpdate 用两个真实子进程同时向同一 workspace 的
// 同一 memory 文件追加，验证跨进程 flock 生效：无丢更新、无交错半截内容。
//
// 不使用 mock 启动开关：子进程就是本测试二进制本身（re-exec），真实走
// Append -> keyed mutex -> flock 路径。
func TestAppend_TwoProcessesNoLostUpdate(t *testing.T) {
	if !crossProcessFileLockSupported {
		t.Skip("当前平台无 flock，跨进程互斥退化为进程内锁，跳过双进程用例")
	}
	ws := t.TempDir()
	startMarker := filepath.Join(ws, "start.marker")
	tags := []string{"proc-a", "proc-b"}

	children := make([]*childProc, 0, len(tags))
	for _, tag := range tags {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMemoryWriteFlockChild$", "-test.count=1")
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		cmd.Env = append(os.Environ(),
			flockChildWorkspaceEnv+"="+ws,
			flockChildStartEnv+"="+startMarker,
			flockChildTagEnv+"="+tag,
			flockChildCountEnv+"="+strconv.Itoa(flockChildAppends),
		)
		if err := cmd.Start(); err != nil {
			t.Fatalf("启动子进程 %s 失败：%v", tag, err)
		}
		children = append(children, &childProc{tag: tag, cmd: cmd, out: &out})
	}

	// 等待两个子进程都完成运行时初始化（写 ready 标记），再同时放行。
	readyDeadline := time.Now().Add(30 * time.Second)
	for _, tag := range tags {
		for {
			if _, err := os.Stat(filepath.Join(ws, "ready-"+tag)); err == nil {
				break
			}
			if time.Now().After(readyDeadline) {
				for _, child := range children {
					_ = child.cmd.Process.Kill()
				}
				t.Fatalf("子进程 %s 未在超时内就绪", tag)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	if err := os.WriteFile(startMarker, []byte("go"), 0o600); err != nil {
		t.Fatalf("写入 start 标记失败：%v", err)
	}

	waitErr := make(chan error, len(children))
	for _, child := range children {
		go func(c *childProc) { waitErr <- c.cmd.Wait() }(child)
	}
	completed := 0
	timeout := time.After(90 * time.Second)
	for completed < len(children) {
		select {
		case err := <-waitErr:
			completed++
			if err != nil {
				for _, child := range children {
					_ = child.cmd.Process.Kill()
				}
				t.Fatalf("子进程失败：%v（输出：\n%s）", err, joinChildOutput(children))
			}
		case <-timeout:
			for _, child := range children {
				_ = child.cmd.Process.Kill()
			}
			t.Fatalf("双进程追加超时（疑似跨进程锁死锁/未生效）；输出：\n%s", joinChildOutput(children))
		}
	}

	path := filepath.Join(ws, "memory", "append.md")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取跨进程追加结果失败：%v", err)
	}
	got := strings.TrimSuffix(string(data), "\n")
	if got == "" {
		t.Fatal("跨进程追加结果为空：锁未生效或全部丢失")
	}
	lines := strings.Split(got, "\n")
	want := len(tags) * flockChildAppends
	if len(lines) != want {
		t.Fatalf("跨进程追加行数 = %d, want %d（丢更新）；输出：\n%s", len(lines), want, joinChildOutput(children))
	}

	seen := make(map[string]struct{}, want)
	for _, tag := range tags {
		for i := 0; i < flockChildAppends; i++ {
			seen[fmt.Sprintf("%s-%03d", tag, i)] = struct{}{}
		}
	}
	for _, line := range lines {
		if _, ok := seen[line]; !ok {
			t.Fatalf("出现交错/损坏行：%q（完整输出：\n%s）", line, joinChildOutput(children))
		}
		if _, dup := seen[line]; dup {
			delete(seen, line)
		}
	}
	if len(seen) != 0 {
		t.Fatalf("缺失 %d 行（丢更新）：%v", len(seen), seen)
	}
}

func joinChildOutput(children []*childProc) string {
	var sb strings.Builder
	for _, child := range children {
		sb.WriteString("--- " + child.tag + " ---\n")
		sb.WriteString(child.out.String())
	}
	return sb.String()
}
