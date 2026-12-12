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

// updateMemoryGuarded 在 workspace 级 memory 写锁内对 memory 文件做一次
// 原子读-改-写（T-CONC-01）：并发 edit/append 同一文件时不会丢更新。
//
// mutate 在锁内基于当前内容生成新内容，必须快速、无副作用
// （不调用 LLM、不重建索引、不再调用 memorywrite 写接口）。
// 返回变更前后的完整内容，供 edit_file 生成 diff。
func updateMemoryGuarded(
	workspace, resolvedPath string,
	mutate func(current []byte) ([]byte, error),
) (before, after []byte, err error) {
	err = memorywrite.Update(workspace, resolvedPath, func(current []byte) ([]byte, error) {
		before = append([]byte(nil), current...)
		next, mutateErr := mutate(current)
		if mutateErr != nil {
			return nil, mutateErr
		}
		after = append([]byte(nil), next...)
		return next, nil
	}, memorywrite.Options{Backup: true})
	if err != nil {
		return nil, nil, err
	}
	return before, after, nil
}
