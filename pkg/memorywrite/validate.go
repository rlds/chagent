// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package memorywrite

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
)

// 密钥/凭据特征。顺序保持与原 memory_edit 一致：命中多个时返回第一个模式，
// 便于日志与统计稳定复现。
var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
	regexp.MustCompile(`(?i)bearer\s+[a-z0-9._\-]{16,}`),
	regexp.MustCompile(`sk-[a-zA-Z0-9]{16,}`),
	regexp.MustCompile(`(?i)(password|passwd|secret|token)\s*[:=]\s*\S+`),
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
}

// SecretError 表示待写入内容命中密钥/凭据特征。
type SecretError struct {
	// Pattern 是命中的正则文本，用于诊断与统计。
	Pattern string
}

func (e *SecretError) Error() string {
	return fmt.Sprintf("拒绝写入疑似密钥/凭据（匹配 %s）", e.Pattern)
}

// SizeError 表示待写入内容超过 memory 文件体积上限。
type SizeError struct {
	// Bytes 是待写入内容的字节数。
	Bytes int
	// Limit 是允许的上限。
	Limit int
	// AfterWrite 表示这是编辑后的整文件体积检查（用于区分错误文案）。
	AfterWrite bool
}

func (e *SizeError) Error() string {
	if e.AfterWrite {
		return fmt.Sprintf("写入后文件过大：%d bytes，上限 %d", e.Bytes, e.Limit)
	}
	return fmt.Sprintf("content 过大：%d bytes，上限 %d", e.Bytes, e.Limit)
}

// ValidateContent 校验单次提交的 section/片段内容：
// 不命中密钥特征且不超过事实文件体积上限（FactMaxBytes）。
//
// 错误信息为中文，并可通过 errors.As 取出 *SecretError / *SizeError。
func ValidateContent(content string) error {
	if len(content) > FactMaxBytes {
		return &SizeError{Bytes: len(content), Limit: FactMaxBytes}
	}
	if pattern := SecretPattern(content); pattern != "" {
		return &SecretError{Pattern: pattern}
	}
	return nil
}

// ValidateFileContent 校验写入后的整文件内容：
// 不命中密钥特征且不超过该文件适用的体积上限（MEMORY.md 为 IndexMaxBytes，
// 日报为 DailyMaxBytes，其余 memory Markdown 为 FactMaxBytes）。
func ValidateFileContent(path, content string) error {
	limit := FileLimit(path)
	if len(content) > limit {
		return &SizeError{Bytes: len(content), Limit: limit, AfterWrite: true}
	}
	if pattern := SecretPattern(content); pattern != "" {
		return &SecretError{Pattern: pattern}
	}
	return nil
}

// FileLimit 返回 path 适用的 memory 文件体积上限。
func FileLimit(path string) int {
	if filepath.Base(path) == IndexFile {
		return IndexMaxBytes
	}
	if IsDailyNotePath(path) {
		return DailyMaxBytes
	}
	return FactMaxBytes
}

// SecretPattern 返回内容命中的第一个密钥特征正则文本；未命中返回空串。
func SecretPattern(content string) string {
	for _, re := range secretPatterns {
		if re.MatchString(content) {
			return re.String()
		}
	}
	return ""
}

// IsSecretError 判断 err 是否由密钥/凭据特征触发。
func IsSecretError(err error) bool {
	var secretErr *SecretError
	return errors.As(err, &secretErr)
}
