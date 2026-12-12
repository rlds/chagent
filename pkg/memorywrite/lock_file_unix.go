// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

//go:build unix && !aix

package memorywrite

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// crossProcessFileLockSupported 表示当前平台支持跨进程 flock。
const crossProcessFileLockSupported = true

// lockMemoryFile 在 path（<workspace>/memory/.lock）上获取跨进程排他 flock。
//
// 采用 LOCK_EX|LOCK_NB 轮询而非阻塞 flock，使等待可超时：
// 持锁进程异常时最多等待 timeout 后返回 ErrLockTimeout，而不是永久挂起。
// 锁文件以 0600 创建（并校正已有文件的权限），只保存锁状态、不写业务数据。
func lockMemoryFile(path string, timeout time.Duration) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, DefaultPerm)
	if err != nil {
		return nil, fmt.Errorf("获取 memory 跨进程锁失败：打开锁文件 %s：%w", path, err)
	}
	// 锁文件权限固定为 0600（属主可读写）。
	if err := f.Chmod(DefaultPerm); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("获取 memory 跨进程锁失败：设置锁文件权限 %s：%w", path, err)
	}

	deadline := time.Now().Add(timeout)
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			_ = f.Close()
			return nil, fmt.Errorf("获取 memory 跨进程锁失败（%s）：%w", path, err)
		}
		if !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("%w：等待跨进程锁超过 %s（%s）",
				ErrLockTimeout, timeout, path)
		}
		time.Sleep(fileLockPollInterval)
	}

	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}
