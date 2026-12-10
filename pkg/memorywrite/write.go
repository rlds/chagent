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
//  3. RequireRevision 非空时先做 sha256 revision 校验；
//  4. Backup 为 true 且目标文件已存在时，先原子写入 <path>.bak；
//  5. 最后用 fileutil.WriteFileAtomic 原子写盘。
//
// 该函数只做校验与写盘，不重建索引、不调用 LLM、不持有全局锁。
// 返回的错误均为可诊断的中文错误，便于直接展示给模型/用户。
func Write(workspace, path, content string, opts Options) error {
	resolved, err := ResolveMemoryPath(workspace, path)
	if err != nil {
		return fmt.Errorf("拒绝写入 memory 文件：%w", err)
	}

	if err := ValidateFileContent(resolved, content); err != nil {
		return err
	}

	perm := opts.Perm
	if perm == 0 {
		perm = DefaultPerm
	}

	current, readErr := os.ReadFile(resolved)
	exists := readErr == nil
	if readErr != nil && !os.IsNotExist(readErr) {
		return fmt.Errorf("读取 memory 文件失败：%w", readErr)
	}

	if opts.RequireRevision != "" {
		if err := CheckRevision(current, opts.RequireRevision); err != nil {
			return err
		}
	}

	if opts.Backup && exists {
		if err := fileutil.WriteFileAtomic(resolved+".bak", current, perm); err != nil {
			return fmt.Errorf("备份 memory 文件失败：%w", err)
		}
	}

	if err := fileutil.WriteFileAtomic(resolved, []byte(content), perm); err != nil {
		return fmt.Errorf("写入 memory 文件失败：%w", err)
	}
	return nil
}
