// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package access

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/rlds/chagent/pkg/logger"
)

// 本文件提供访问控制使用的路径/程序规范化工具。
// T31-082/083（VFS 与 exec_program）可直接复用这些函数，
// 保证“判定用路径”与“实际打开路径”一致。

// ResolvePath 把 path 规范化为绝对路径，并尽量解析符号链接。
//
// 返回值：
//   - clean：filepath.Abs + Clean 后的路径（未解析符号链接）；
//   - real：对存在的路径做 EvalSymlinks 的结果；路径不存在时解析最深的
//     已存在祖先再拼回剩余部分（避免 TOCTOU 窗口内判定与打开不一致）；
//   - err：仅在路径完全无法解析（例如工作区为空/NUL）时返回。
//
// 相对路径以 workspace 为基准；workspace 为空时按当前工作目录处理。
func ResolvePath(workspace, path string) (clean string, real string, err error) {
	path = strings.TrimSpace(path)
	if strings.ContainsRune(path, 0) {
		return "", "", AccessFault(ErrCodePolicyInvalid, "路径包含非法 NUL 字符")
	}
	if path == "" {
		path = "."
	}
	if !filepath.IsAbs(path) {
		base := strings.TrimSpace(workspace)
		if base == "" {
			base, err = os.Getwd()
			if err != nil {
				return "", "", AccessFault(ErrCodePolicyInvalid, "无法确定工作目录")
			}
		}
		path = filepath.Join(base, path)
	}
	clean, err = filepath.Abs(path)
	if err != nil {
		return "", "", AccessFault(ErrCodePolicyInvalid, "无法解析绝对路径")
	}
	clean = filepath.Clean(clean)

	resolved, resolveErr := filepath.EvalSymlinks(clean)
	if resolveErr == nil {
		return clean, filepath.Clean(resolved), nil
	}
	if !os.IsNotExist(resolveErr) {
		// 其它错误（权限等）保守地按不可解析处理：real 退回 clean。
		return clean, clean, nil
	}
	ancestor := clean
	var suffix []string
	for {
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return clean, clean, nil
		}
		suffix = append([]string{filepath.Base(ancestor)}, suffix...)
		ancestor = parent
		resolved, resolveErr = filepath.EvalSymlinks(ancestor)
		if resolveErr == nil {
			parts := append([]string{filepath.Clean(resolved)}, suffix...)
			return clean, filepath.Join(parts...), nil
		}
		if !os.IsNotExist(resolveErr) {
			return clean, clean, nil
		}
	}
}

// NormalizeProgram 把程序名/路径规范化为绝对路径（尽量解析符号链接）。
// 无法在 PATH 中找到时原样返回（交由策略按 raw 名匹配/拒绝）。
func NormalizeProgram(program string) string {
	program = strings.TrimSpace(program)
	if program == "" || strings.ContainsRune(program, 0) {
		return program
	}
	resolved := program
	if !filepath.IsAbs(program) {
		if looked, err := exec.LookPath(program); err == nil {
			resolved = looked
		}
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		resolved = abs
	}
	if real, err := filepath.EvalSymlinks(resolved); err == nil {
		resolved = real
	}
	return filepath.Clean(resolved)
}

// IsWithin 报告 child 是否等于 parent 或位于 parent 之下（按路径段比较）。
func IsWithin(child, parent string) bool {
	child = filepath.Clean(child)
	parent = filepath.Clean(parent)
	if child == parent {
		return true
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." || rel == "" {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ExpandWorkspacePath 把 $WORKSPACE 前缀替换为实际工作区路径。
func ExpandWorkspacePath(path, workspace string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return path
	}
	upper := strings.ToUpper(path)
	if upper == "$WORKSPACE" {
		return workspace
	}
	if strings.HasPrefix(upper, "$WORKSPACE/") || strings.HasPrefix(upper, "$WORKSPACE\\") {
		return filepath.Join(workspace, path[len("$WORKSPACE/"):])
	}
	return path
}

// dedupPaths 返回去空、去重后的路径列表。
func dedupPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	return out
}

// logPolicyWarning 输出一次配置迁移/策略告警。
func logPolicyWarning(reason string, fields map[string]any) {
	if fields == nil {
		fields = map[string]any{}
	}
	fields["reason"] = reason
	logger.WarnCF("access", "访问控制策略告警", fields)
}
