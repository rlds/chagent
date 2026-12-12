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
)

var (
	// ErrNotMemoryPath 表示路径不在 <workspace>/memory/ 下（或工作区为空）。
	ErrNotMemoryPath = errors.New("路径不在 memory 目录内")

	// ErrPathEscape 表示路径名义上位于 memory 目录内，但经符号链接解析后
	// 逃逸到了 memory 目录之外，必须拒绝写入。
	ErrPathEscape = errors.New("路径逃逸 memory 目录")
)

// IsMemoryPath 判断 path 是否位于 <workspace>/memory/ 下。
//
// path 可以是相对路径（相对 workspace 解析）或绝对路径；空 workspace、
// 空 path、memory 目录自身以及经符号链接逃逸出 memory 目录的路径都返回 false。
// 该判断不触碰文件内容，只做路径规范化与符号链接解析，耗时在毫秒级以内。
func IsMemoryPath(workspace, path string) bool {
	_, err := ResolveMemoryPath(workspace, path)
	return err == nil
}

// ResolveMemoryPath 把 path 解析为 memory 目录内的绝对文件路径。
//
// 相对路径按 workspace 解析；返回的路径已 Clean 但保留调用方给出的
// 符号链接形态，便于诊断。若路径不在 memory 目录内返回 ErrNotMemoryPath；
// 若路径名义上在 memory 目录内、但符号链接解析后逃逸到目录之外，返回
// ErrPathEscape。
func ResolveMemoryPath(workspace, path string) (string, error) {
	if strings.TrimSpace(workspace) == "" || strings.TrimSpace(path) == "" {
		return "", ErrNotMemoryPath
	}

	wsAbs, err := filepath.Abs(workspace)
	if err != nil {
		return "", fmt.Errorf("解析工作区路径失败：%w", err)
	}
	root := filepath.Join(wsAbs, DirName)

	candidate := path
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(wsAbs, candidate)
	}
	candidate = filepath.Clean(candidate)

	// 词法判定：路径必须位于 memory 目录之下（不含 memory 目录自身）。
	if filepath.Clean(candidate) == filepath.Clean(root) || !isWithin(root, candidate) {
		return "", ErrNotMemoryPath
	}

	// 符号链接判定：只解析已存在的祖先路径，避免要求文件已存在。
	// root 也使用解析后的形态，兼容 macOS /var -> /private/var 等系统级符号链接。
	rootResolved, err := resolveExistingAncestor(root)
	if err != nil {
		return "", fmt.Errorf("解析 memory 目录路径失败：%w", err)
	}
	candidateResolved, err := resolveExistingAncestor(candidate)
	if err != nil {
		return "", fmt.Errorf("解析 memory 文件路径失败：%w", err)
	}
	if !isWithin(rootResolved, candidateResolved) {
		return "", fmt.Errorf("%w：%s", ErrPathEscape, path)
	}

	return candidate, nil
}

// isWithin 判断 candidate 是否位于 root 之下（含 root 自身）。
// 只做词法判断，不解析符号链接。
func isWithin(root, candidate string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(candidate))
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// resolveExistingAncestor 解析 path 中最长的已存在祖先路径，再把不存在的
// 后缀拼回去，从而在不要求目标文件已存在的前提下完成符号链接逃逸检查。
func resolveExistingAncestor(path string) (string, error) {
	cleaned := filepath.Clean(path)
	for current := cleaned; ; current = filepath.Dir(current) {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			if current == cleaned {
				return filepath.Clean(resolved), nil
			}
			suffix, relErr := filepath.Rel(current, cleaned)
			if relErr != nil {
				return "", relErr
			}
			return filepath.Clean(filepath.Join(resolved, suffix)), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		if filepath.Dir(current) == current {
			return "", os.ErrNotExist
		}
	}
}
