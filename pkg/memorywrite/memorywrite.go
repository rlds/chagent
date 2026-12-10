// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

// Package memorywrite 提供 memory/ 目录写入的统一护栏（快路径）：
// 路径判定与逃逸拒绝、密钥/体积校验、revision（sha256）校验、
// 变更前 .bak 备份与原子写入。
//
// 该包只依赖标准库与 pkg/fileutil，不导入 pkg/agent、pkg/tools，
// 以便 memory_edit 与文件工具共用同一套写入护栏而不产生循环依赖。
// 护栏只做校验与写盘，不做索引重建、不调用 LLM、不引入全局锁。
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
