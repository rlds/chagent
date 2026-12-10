// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package fstools

import (
	"errors"
	"fmt"

	"github.com/rlds/chagent/pkg/memorywrite"
)

// resolveMemoryGuardPath 判断 path 是否命中 <workspace>/memory/ 写入护栏。
//
//   - 返回 (绝对路径, true, nil)：目标位于 memory 目录内，必须走统一护栏；
//   - 返回 ("", false, nil)：非 memory 路径，保持文件工具原有行为；
//   - 返回 (_, false, err)：路径名义上在 memory 目录内但符号链接逃逸，必须拒绝。
func resolveMemoryGuardPath(workspace, path string) (string, bool, error) {
	if workspace == "" {
		return "", false, nil
	}
	resolved, err := memorywrite.ResolveMemoryPath(workspace, path)
	if err == nil {
		return resolved, true, nil
	}
	if errors.Is(err, memorywrite.ErrPathEscape) {
		return "", false, fmt.Errorf("拒绝访问：%v", err)
	}
	return "", false, nil
}

// writeMemoryGuarded 使用共享护栏写入 memory 文件：
// 密钥/体积校验、变更前 .bak 备份、原子写与路径逃逸拒绝都由护栏统一完成。
func writeMemoryGuarded(workspace, resolvedPath, content string) error {
	return memorywrite.Write(workspace, resolvedPath, content, memorywrite.Options{Backup: true})
}
