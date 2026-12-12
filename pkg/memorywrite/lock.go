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
	"time"
)

const (
	// LockFileName 是 workspace 级 memory 写锁的锁文件名，位于 <workspace>/memory/ 下。
	//
	// 该文件只保存锁状态（内容为空），权限固定 0600；可安全删除，
	// 删除后下一次写入会重新创建。
	LockFileName = ".lock"

	// DefaultLockTimeout 是获取 memory 写锁（进程内 keyed mutex + 跨进程 flock）
	// 的默认超时。超时返回 ErrLockTimeout（可用 errors.Is 判定）。
	DefaultLockTimeout = 10 * time.Second

	// fileLockPollInterval 是跨进程 flock 非阻塞重试的间隔。
	// 使用非阻塞轮询而不是阻塞 flock，是为了让锁等待可超时、可诊断，
	// 避免持有方（例如崩溃前卡住的进程）让写入无限期挂起。
	fileLockPollInterval = 5 * time.Millisecond
)

// ErrLockTimeout 表示在超时时间内未能获取 memory 写锁。
// 通常意味着同一 workspace 内另一个写入/维护操作耗时异常，
// 或（跨进程场景）另一个 chagent 进程持有 flock 后失去响应。
var ErrLockTimeout = errors.New("获取 memory 写锁超时")

// workspaceLock 是单 workspace 的进程内互斥锁。
// 用容量为 1 的 channel 而不是 sync.Mutex，是为了让等待可以带超时
// （select + time.Timer），避免锁等待无限阻塞。
type workspaceLock struct {
	token chan struct{}
	refs  int
}

var (
	workspaceLocksMu sync.Mutex
	workspaceLocks   = make(map[string]*workspaceLock)
)

// acquireWorkspaceLock 获取 workspace 级 memory 写锁，返回解锁函数。
//
// 锁由两层组成，固定按以下顺序获取（解锁顺序相反）：
//
//  1. 进程内 keyed mutex（按规范化后的 workspace 路径分键）；
//  2. 跨进程 flock（<workspace>/memory/.lock，仅支持的平台；见 lockFile* 文件）。
//
// 锁序约束：memory 写锁永远是最外层锁。持有本锁期间不得再获取会话分片锁
// （pkg/memory 的 JSONLStore.locks）或任何会反向等待本锁的锁；
// 也不得在锁内调用 LLM、重建索引、做全量扫描 —— 锁内只允许毫秒级的
// 校验、读当前内容、写 .bak 与原子写盘。
//
// 超时/失败返回可诊断错误（ErrLockTimeout 等）。获取过程中会确保
// <workspace>/memory/ 目录存在，以便创建锁文件。
func acquireWorkspaceLock(workspace string, timeout time.Duration) (func(), error) {
	if strings.TrimSpace(workspace) == "" {
		return nil, errors.New("获取 memory 写锁失败：workspace 为空")
	}
	if timeout <= 0 {
		timeout = DefaultLockTimeout
	}

	wsAbs, err := filepath.Abs(workspace)
	if err != nil {
		return nil, fmt.Errorf("获取 memory 写锁失败：解析 workspace 路径：%w", err)
	}
	if err := os.MkdirAll(filepath.Join(wsAbs, DirName), 0o755); err != nil {
		return nil, fmt.Errorf("获取 memory 写锁失败：创建 memory 目录：%w", err)
	}

	// 规范化工作区路径（解析符号链接，例如 macOS 的 /var -> /private/var），
	// 保证同一目录的不同路径写法映射到同一把进程内锁。
	lockKey := wsAbs
	if resolved, resolveErr := filepath.EvalSymlinks(wsAbs); resolveErr == nil {
		lockKey = resolved
	}
	lockPath := filepath.Join(lockKey, DirName, LockFileName)

	unlockProcess, err := lockWorkspaceInProcess(lockKey, timeout)
	if err != nil {
		return nil, err
	}

	unlockFile, err := lockMemoryFile(lockPath, timeout)
	if err != nil {
		unlockProcess()
		return nil, err
	}

	return func() {
		unlockFile()
		unlockProcess()
	}, nil
}

// lockWorkspaceInProcess 获取每 workspace 的进程内锁，等待上限为 timeout。
func lockWorkspaceInProcess(lockKey string, timeout time.Duration) (func(), error) {
	workspaceLocksMu.Lock()
	entry := workspaceLocks[lockKey]
	if entry == nil {
		entry = &workspaceLock{token: make(chan struct{}, 1)}
		workspaceLocks[lockKey] = entry
	}
	entry.refs++
	workspaceLocksMu.Unlock()

	releaseRef := func() {
		workspaceLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			// 没有持有者/等待者时回收，避免长期守护进程的 map
			// 随临时 workspace 数量无界增长。
			delete(workspaceLocks, lockKey)
		}
		workspaceLocksMu.Unlock()
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case entry.token <- struct{}{}:
		return func() {
			<-entry.token
			releaseRef()
		}, nil
	case <-timer.C:
		releaseRef()
		return nil, fmt.Errorf("%w：等待进程内写锁超过 %s（workspace=%s）",
			ErrLockTimeout, timeout, lockKey)
	}
}
