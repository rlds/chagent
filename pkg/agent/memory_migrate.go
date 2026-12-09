package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/fileutil"
)

// MemoryMigrationResult 描述一次 MEMORY.md -> 索引/事实文件的迁移。
type MemoryMigrationResult struct {
	BackupPath  string `json:"backup_path"`
	IndexPath   string `json:"index_path"`
	FactFiles   int    `json:"fact_files"`
	IndexBytes  int    `json:"index_bytes"`
	Skipped     bool   `json:"skipped"`
	OriginalBuf int    `json:"original_bytes"`
}

var memoryHeadingRE = regexp.MustCompile(`(?m)^(#{2,3})\s+(.+?)\s*$`)
var memorySlugNonWord = regexp.MustCompile(`[^a-z0-9\p{Han}]+`)

// MigrateLegacyMemory 将旧 MEMORY.md 拆分为 topics/ 事实文件，并生成小索引。
// 原文件先备份，绝不删除原始内容；重复执行时若已是索引则跳过。
func (ms *MemoryStore) MigrateLegacyMemory(dryRun bool) (MemoryMigrationResult, error) {
	result := MemoryMigrationResult{IndexPath: ms.IndexPath()}
	original, err := os.ReadFile(ms.IndexPath())
	if err != nil {
		if os.IsNotExist(err) {
			return result, nil
		}
		return result, err
	}
	result.OriginalBuf = len(original)
	text := string(original)

	if strings.HasPrefix(strings.TrimSpace(text), "# Chagent Memory Index") {
		result.Skipped = true
		return result, nil
	}

	sections := splitLegacyMemorySections(text)
	if len(sections) == 0 {
		sections = []legacyMemorySection{{Title: "General", Body: text}}
	}

	type factDraft struct {
		slug  string
		title string
		kind  string
		body  string
	}
	drafts := make([]factDraft, 0, len(sections))
	seen := map[string]int{}
	for _, section := range sections {
		title := strings.TrimSpace(section.Title)
		if title == "" {
			title = "General"
		}
		slug := slugifyMemoryTitle(title)
		if slug == "" {
			slug = "general"
		}
		if n := seen[slug]; n > 0 {
			slug = fmt.Sprintf("%s-%d", slug, n+1)
		}
		seen[slug] = seen[slug] + 1
		drafts = append(drafts, factDraft{
			slug:  slug,
			title: title,
			kind:  inferMemoryType(title, section.Body),
			body:  strings.TrimSpace(section.Body),
		})
	}

	if dryRun {
		result.FactFiles = len(drafts)
		result.IndexBytes = len(text)
		return result, nil
	}

	if err := os.MkdirAll(ms.TopicsDir(), 0o755); err != nil {
		return result, err
	}
	backup := ms.IndexPath() + ".bak-" + time.Now().Format("20060102150405")
	if err := fileutil.WriteFileAtomic(backup, original, 0o600); err != nil {
		return result, fmt.Errorf("backup MEMORY.md: %w", err)
	}
	result.BackupPath = backup

	for _, draft := range drafts {
		path := filepath.Join(ms.TopicsDir(), draft.slug+".md")
		body := fmt.Sprintf(`---
id: %s
type: %s
scope: project
title: %s
created_at: %s
updated_at: %s
source: migrated:MEMORY.md
confidence: medium
tags: [migrated]
---
# %s

%s
`, draft.slug, draft.kind, draft.title, time.Now().Format("2006-01-02"), time.Now().Format("2006-01-02"), draft.title, draft.body)
		if err := fileutil.WriteFileAtomic(path, []byte(body), 0o600); err != nil {
			return result, fmt.Errorf("write fact %s: %w", path, err)
		}
		result.FactFiles++
	}

	facts, err := ms.ListFacts()
	if err != nil {
		return result, err
	}
	index := ms.BuildIndex(facts)
	result.IndexBytes = len(index)
	if err := ms.WriteLongTerm(index); err != nil {
		return result, err
	}
	return result, nil
}

type legacyMemorySection struct {
	Title string
	Body  string
}

func splitLegacyMemorySections(text string) []legacyMemorySection {
	matches := memoryHeadingRE.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	sections := make([]legacyMemorySection, 0, len(matches))
	for i, match := range matches {
		title := strings.TrimSpace(text[match[4]:match[5]])
		bodyStart := match[1]
		bodyEnd := len(text)
		if i+1 < len(matches) {
			bodyEnd = matches[i+1][0]
		}
		sections = append(sections, legacyMemorySection{
			Title: title,
			Body:  strings.TrimSpace(text[bodyStart:bodyEnd]),
		})
	}
	return sections
}

func inferMemoryType(title, body string) string {
	text := strings.ToLower(title + "\n" + body)
	switch {
	case strings.Contains(text, "feedback") || strings.Contains(text, "反馈") || strings.Contains(text, "纠正"):
		return "feedback"
	case strings.Contains(text, "user") || strings.Contains(text, "用户") || strings.Contains(text, "偏好"):
		return "user"
	case strings.Contains(text, "reference") || strings.Contains(text, "链接") || strings.Contains(text, "入口"):
		return "reference"
	default:
		return "project"
	}
}

func slugifyMemoryTitle(title string) string {
	title = strings.ToLower(strings.TrimSpace(title))
	title = memorySlugNonWord.ReplaceAllString(title, "-")
	title = strings.Trim(title, "-")
	if len(title) > 64 {
		title = title[:64]
	}
	return title
}
