// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package memorywrite

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateContent_AllowsBenignContent(t *testing.T) {
	benign := "# Fact\n\nWhy: 用户希望回答简洁。\nHow to apply: 先给结论。\nEvidence: 多次确认。"
	if err := ValidateContent(benign); err != nil {
		t.Fatalf("普通内容不应被拒绝：%v", err)
	}
}

func TestValidateContent_RejectsSecrets(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"aws access key", "AKIAABCDEFGHIJKLMNOP"},
		{"bearer token", "Authorization: bearer abcdefghijklmnop"},
		{"sk key", "sk-abcdefghijklmnop1234"},
		{"password assignment", "password=hunter2"},
		{"private key", "-----BEGIN RSA PRIVATE KEY-----\nMIIE..."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateContent(tc.content)
			if err == nil {
				t.Fatal("疑似密钥内容应被拒绝")
			}
			var secretErr *SecretError
			if !errors.As(err, &secretErr) {
				t.Fatalf("error = %v, want *SecretError", err)
			}
			if !strings.Contains(err.Error(), "密钥") {
				t.Fatalf("错误信息应为中文密钥提示：%s", err.Error())
			}
			if !IsSecretError(err) {
				t.Fatal("IsSecretError 应为 true")
			}
		})
	}
}

func TestValidateContent_RejectsOversize(t *testing.T) {
	content := strings.Repeat("a", FactMaxBytes+1)
	err := ValidateContent(content)
	if err == nil {
		t.Fatal("超过体积上限应被拒绝")
	}
	var sizeErr *SizeError
	if !errors.As(err, &sizeErr) {
		t.Fatalf("error = %v, want *SizeError", err)
	}
	if sizeErr.Limit != FactMaxBytes || sizeErr.Bytes != len(content) || sizeErr.AfterWrite {
		t.Fatalf("size error = %#v", sizeErr)
	}
	if !strings.Contains(err.Error(), "content 过大") {
		t.Fatalf("错误信息应包含体积提示：%s", err.Error())
	}
}

func TestValidateContent_AllowsExactLimit(t *testing.T) {
	content := strings.Repeat("a", FactMaxBytes)
	if err := ValidateContent(content); err != nil {
		t.Fatalf("恰好等于上限应允许：%v", err)
	}
}

func TestValidateContent_SizeCheckedBeforeSecret(t *testing.T) {
	// 保持 memory_edit 原有顺序：超限内容先报体积错误。
	content := strings.Repeat("password=x", FactMaxBytes)
	err := ValidateContent(content)
	var sizeErr *SizeError
	if !errors.As(err, &sizeErr) {
		t.Fatalf("error = %v, want *SizeError", err)
	}
}

func TestValidateFileContent_IndexLimit(t *testing.T) {
	path := filepath.Join("memory", IndexFile)
	if err := ValidateFileContent(path, strings.Repeat("a", IndexMaxBytes)); err != nil {
		t.Fatalf("索引文件恰好等于上限应允许：%v", err)
	}
	err := ValidateFileContent(path, strings.Repeat("a", IndexMaxBytes+1))
	var sizeErr *SizeError
	if !errors.As(err, &sizeErr) {
		t.Fatalf("error = %v, want *SizeError", err)
	}
	if sizeErr.Limit != IndexMaxBytes || !sizeErr.AfterWrite {
		t.Fatalf("size error = %#v", sizeErr)
	}
	if !strings.Contains(err.Error(), "写入后文件过大") {
		t.Fatalf("错误信息应为写入后体积提示：%s", err.Error())
	}
}

func TestValidateFileContent_FactLimit(t *testing.T) {
	path := filepath.Join("memory", "topics", "fact.md")
	if err := ValidateFileContent(path, strings.Repeat("a", FactMaxBytes)); err != nil {
		t.Fatalf("事实文件恰好等于上限应允许：%v", err)
	}
	if err := ValidateFileContent(path, strings.Repeat("a", FactMaxBytes+1)); err == nil {
		t.Fatal("事实文件超限应被拒绝")
	}
}

func TestFileLimit_DailyNoteUsesRollingLimit(t *testing.T) {
	if got := FileLimit("memory/202612/20261210.md"); got != DailyMaxBytes {
		t.Fatalf("daily FileLimit = %d, want %d", got, DailyMaxBytes)
	}
	if got := FileLimit("memory/topics/fact.md"); got != FactMaxBytes {
		t.Fatalf("fact FileLimit = %d, want %d", got, FactMaxBytes)
	}
	if !IsDailyNotePath("memory/202612/20261210.md") {
		t.Fatal("daily path not recognized")
	}
	if IsDailyNotePath("memory/topics/202612/20261210.md") {
		t.Fatal("non-daily path incorrectly recognized")
	}
}

func TestValidateFileContent_RejectsSecret(t *testing.T) {
	err := ValidateFileContent(filepath.Join("memory", "topics", "x.md"), "token=abcdef")
	if !IsSecretError(err) {
		t.Fatalf("error = %v, want secret error", err)
	}
}

func TestFileLimit(t *testing.T) {
	if got := FileLimit(filepath.Join("memory", IndexFile)); got != IndexMaxBytes {
		t.Fatalf("index limit = %d, want %d", got, IndexMaxBytes)
	}
	if got := FileLimit(filepath.Join("memory", "202612", "20261210.md")); got != DailyMaxBytes {
		t.Fatalf("daily limit = %d, want %d", got, DailyMaxBytes)
	}
	if got := FileLimit(filepath.Join("memory", "topics", "fact.md")); got != FactMaxBytes {
		t.Fatalf("fact limit = %d, want %d", got, FactMaxBytes)
	}
}

func TestSecretPattern_ReturnsFirstMatch(t *testing.T) {
	// 多个模式命中时返回第一个模式，保持与原 memory_edit 一致的顺序。
	got := SecretPattern("AKIAABCDEFGHIJKLMNOP password=hunter2")
	if got != `AKIA[0-9A-Z]{16}` {
		t.Fatalf("SecretPattern = %q", got)
	}
	if SecretPattern("普通内容") != "" {
		t.Fatal("未命中时应返回空串")
	}
}
