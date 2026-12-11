// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package memorywrite

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/fileutil"
)

// ErrRevisionConflict 表示调用方提供的 expected_revision 与当前文件不一致。
var ErrRevisionConflict = errors.New("memory revision 冲突：文件已被其他操作修改，请重新读取后再写。")

// Options 控制一次受护栏保护的 memory 写入。
type Options struct {
	// Backup 为 true 时，若目标文件已存在，写入前把当前内容原子备份到 <path>.bak。
	Backup bool
	// RequireRevision 非空时要求当前文件内容的 sha256 revision 与之一致，
	// 不一致返回 ErrRevisionConflict（建议用 Revision 生成期望值）。
	RequireRevision string
	// Perm 是写入文件与备份文件的权限；为 0 时使用 DefaultPerm。
	Perm os.FileMode
	// LockTimeout 是获取 workspace 级 memory 写锁（进程内 keyed mutex +
	// 跨进程 flock）的超时；为 0 时使用 DefaultLockTimeout。
	// 超时返回可诊断的 ErrLockTimeout。
	LockTimeout time.Duration
}

// Revision 返回内容的标准 revision 字符串（"sha256:<hex>"）。
func Revision(content []byte) string {
	sum := sha256.Sum256(content)
	return RevisionPrefix + hex.EncodeToString(sum[:])
}

// CheckRevision 校验当前内容与期望 revision 是否一致。
// expected 为空表示不校验；不一致返回 ErrRevisionConflict。
func CheckRevision(current []byte, expected string) error {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return nil
	}
	if Revision(current) != expected {
		return ErrRevisionConflict
	}
	return nil
}

// Write 以统一护栏写入 memory 目录内的文件：
//
//  1. 路径必须解析到 <workspace>/memory/ 之下（拒绝路径逃逸/符号链接逃逸）；
//  2. 整文件内容必须通过密钥特征与体积上限校验；
//  3. 获取 workspace 级 memory 写锁（进程内 keyed mutex + 跨进程 flock）；
//  4. RequireRevision 非空时在锁内做 sha256 revision 校验（CAS 语义）；
//  5. Backup 为 true 且目标文件已存在时，先原子写入 <path>.bak；
//  6. 最后用 fileutil.WriteFileAtomic 原子写盘。
//
// 该函数只做校验与写盘，不重建索引、不调用 LLM、不做全量扫描；
// 持锁期间只发生毫秒级操作。返回的错误均为可诊断的中文错误，
// 便于直接展示给模型/用户；锁等待超时可用 errors.Is(err, ErrLockTimeout) 判定。
//
// 并发调用 Write 写同一文件时，每次写入都是完整内容且不会交错；但 Write 是
// 整文件覆盖语义，需要"读-改-写"不丢更新时请使用 Update 或 Append。
func Write(workspace, path, content string, opts Options) error {
	resolved, err := ResolveMemoryPath(workspace, path)
	if err != nil {
		return fmt.Errorf("拒绝写入 memory 文件：%w", err)
	}
	if err := ValidateFileContent(resolved, content); err != nil {
		return err
	}

	unlock, err := acquireWorkspaceLock(workspace, opts.LockTimeout)
	if err != nil {
		return err
	}
	defer unlock()

	current, exists, err := readExistingMemoryFile(resolved)
	if err != nil {
		return err
	}
	if err := CheckRevision(current, opts.RequireRevision); err != nil {
		return err
	}
	return commitMemoryFile(resolved, current, exists, []byte(content), opts)
}

// Update 在 workspace 级 memory 写锁内对 memory 文件做一次原子的读-改-写：
//
//  1. 获取锁（进程内 keyed mutex + 跨进程 flock）；
//  2. 锁内读取当前内容（文件不存在时传空切片）；
//  3. RequireRevision 非空时在锁内校验 revision；
//  4. 在锁内调用 mutate 生成新内容（mutate 必须快速、无副作用：
//     禁止调用 LLM、重建索引、做全量扫描或再次调用 Write/Update）；
//  5. 校验新内容的密钥/体积护栏；
//  6. 按 Options 备份 .bak 并原子写盘。
//
// 由于读取与写入在同一把锁内完成，同一 workspace 内并发 Update/Append
// 不会丢更新；不同进程（支持 flock 的平台）之间同样成立。
// mutate 返回的错误会原样返回给调用方（例如"未找到 old_text"），
// 不会写盘、不会产生备份。
func Update(workspace, path string, mutate func(current []byte) ([]byte, error), opts Options) error {
	if mutate == nil {
		return errors.New("更新 memory 文件失败：mutate 不能为空")
	}
	resolved, err := ResolveMemoryPath(workspace, path)
	if err != nil {
		return fmt.Errorf("拒绝写入 memory 文件：%w", err)
	}

	unlock, err := acquireWorkspaceLock(workspace, opts.LockTimeout)
	if err != nil {
		return err
	}
	defer unlock()

	current, exists, err := readExistingMemoryFile(resolved)
	if err != nil {
		return err
	}
	if err := CheckRevision(current, opts.RequireRevision); err != nil {
		return err
	}

	// 传入副本，避免 mutate 保留/修改切片影响备份与 revision 语义。
	next, err := mutate(append([]byte(nil), current...))
	if err != nil {
		return err
	}
	if err := ValidateFileContent(resolved, string(next)); err != nil {
		return err
	}
	return commitMemoryFile(resolved, current, exists, next, opts)
}

// Append 在 workspace 级 memory 写锁内把 suffix 追加到文件末尾（文件不存在时创建）。
//
// 它是 Update 的便捷封装，保证并发追加（含跨进程，支持 flock 的平台）不丢更新、
// 不产生交错的半截内容。suffix 原样追加，不自动补换行。
func Append(workspace, path, suffix string, opts Options) error {
	return Update(workspace, path, func(current []byte) ([]byte, error) {
		next := make([]byte, 0, len(current)+len(suffix))
		next = append(next, current...)
		next = append(next, suffix...)
		return next, nil
	}, opts)
}

// readExistingMemoryFile 读取 memory 文件当前内容。
// 文件不存在时返回 (nil, false, nil)，不视为错误（供新建文件场景使用）。
func readExistingMemoryFile(path string) ([]byte, bool, error) {
	current, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("读取 memory 文件失败：%w", err)
	}
	return current, true, nil
}

// commitMemoryFile 在已持锁的前提下完成备份与原子写盘。
func commitMemoryFile(resolved string, current []byte, exists bool, next []byte, opts Options) error {
	perm := opts.Perm
	if perm == 0 {
		perm = DefaultPerm
	}
	if opts.Backup && exists {
		if err := fileutil.WriteFileAtomic(resolved+".bak", current, perm); err != nil {
			return fmt.Errorf("备份 memory 文件失败：%w", err)
		}
	}
	if err := fileutil.WriteFileAtomic(resolved, next, perm); err != nil {
		return fmt.Errorf("写入 memory 文件失败：%w", err)
	}
	return nil
}
