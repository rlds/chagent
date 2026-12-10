// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

// Package memorywrite 提供 memory/ 目录写入的统一护栏（快路径）：
// 路径判定与逃逸拒绝、密钥/体积校验、revision（sha256）校验、
// 变更前 .bak 备份与原子写入。
//
// 该包只依赖标准库、pkg/fileutil 与 golang.org/x/sys/unix（仅 unix 平台的
// flock 实现），不导入 pkg/agent、pkg/tools，以便 memory_edit 与文件工具
// 共用同一套写入护栏而不产生循环依赖。
//
// 并发（T-CONC-01）：Write/Update/Append 在写入前获取 workspace 级 memory 写锁：
// 进程内每 workspace 一把 keyed mutex，跨进程使用 flock(<workspace>/memory/.lock，
// 0600；无 flock 的平台退化为仅进程内锁）。锁内只做校验、读当前内容、写 .bak
// 与原子写盘，不做索引重建、不调用 LLM、不做全量扫描，也不跨 LLM 调用持锁。
//
// 全局锁序（T-CONC-01/T-CONC-05）：memory 写锁 → 会话分片锁（pkg/memory
// JSONLStore.locks），禁止反向嵌套。当前没有任何路径同时持有两者；
// 该约束用于防止未来引入反向嵌套导致死锁。
package memorywrite

import "os"

const (
	// DirName 是工作区内 memory 目录的目录名。
	DirName = "memory"

	// IndexFile 是 memory 目录内的长期记忆索引文件名。
	IndexFile = "MEMORY.md"

	// IndexMaxBytes 是索引文件 MEMORY.md 的体积上限。
	IndexMaxBytes = 8 * 1024

	// FactMaxBytes 是其余 memory Markdown 文件（事实/经验/日记）的体积上限。
	FactMaxBytes = 32 * 1024

	// DefaultPerm 是 memory 文件及其备份的默认权限（仅属主可读写）。
	DefaultPerm os.FileMode = 0o600

	// RevisionPrefix 是 revision 字符串前缀。
	RevisionPrefix = "sha256:"
)
