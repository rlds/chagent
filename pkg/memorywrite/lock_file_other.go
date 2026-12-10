// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

//go:build !unix || aix

package memorywrite

import "time"

// crossProcessFileLockSupported 表示当前平台是否支持跨进程 flock。
//
// Windows（以及没有 flock(2) 的 AIX 等平台，Windows 对应 API 是 LockFileEx）
// 没有可移植的 flock 实现，因此这里退化为**仅进程内 keyed mutex**：
//
//   - 同一 chagent 进程内，所有经 memorywrite.Write/Update/Append 的写入仍然
//     串行化，不会互相覆盖或写出半截文件；
//   - 不同 chagent 进程同时写同一 workspace 的 memory/ 时不再保证互斥。
//     这不会造成文件损坏（写入始终是临时文件 + 原子 rename，读侧看到的
//     要么是旧版本要么是新版本），但两个进程的 read-modify-write 仍可能
//     互相覆盖，属于已知的平台限制。
//
// 未来如需 Windows 跨进程互斥，可在本文件用 LockFileEx 实现；调用方
// 无需改动。跨进程保证的测试在 crossProcessFileLockSupported=false 时跳过。
const crossProcessFileLockSupported = false

// lockMemoryFile 在无 flock 的平台上退化为空操作（只保留进程内锁）。
func lockMemoryFile(_ string, _ time.Duration) (func(), error) {
	return func() {}, nil
}
