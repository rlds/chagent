package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/fileutil"
)

// MemoryCandidate 是后台捕获阶段产生的候选事实。
// 捕获阶段只写候选，不直接修改索引；索引由 CaptureCandidates 重建。
type MemoryCandidate struct {
	Type       string   `json:"type"`
	Scope      string   `json:"scope"`
	Title      string   `json:"title"`
	Why        string   `json:"why"`
	HowToApply string   `json:"how_to_apply"`
	Evidence   string   `json:"evidence"`
	Tags       []string `json:"tags,omitempty"`
	Source     string   `json:"source,omitempty"`
	Confidence string   `json:"confidence,omitempty"`
}

// CaptureResult 描述候选事实写入结果。
type CaptureResult struct {
	Captured int  `json:"captured"`
	Skipped  int  `json:"skipped"`
	Rejected int  `json:"rejected"`
	DryRun   bool `json:"dry_run"`
}

// CaptureCandidates 将后台提取的候选事实写入 topics/。
// 不做 LLM 调用；调用方负责从任务摘要提取候选。重复标题/ID 跳过。
func (ms *MemoryStore) CaptureCandidates(candidates []MemoryCandidate, dryRun bool) (CaptureResult, error) {
	result := CaptureResult{DryRun: dryRun}
	for _, c := range candidates {
		c.Title = strings.TrimSpace(c.Title)
		if c.Title == "" || strings.TrimSpace(c.Why) == "" || strings.TrimSpace(c.HowToApply) == "" {
			result.Rejected++
			continue
		}
		if findMemorySecret(c.Why+c.HowToApply+c.Evidence) != "" {
			result.Rejected++
			continue
		}
		if c.Type == "" {
			c.Type = "project"
		}
		if c.Scope == "" {
			c.Scope = "project"
		}
		if c.Confidence == "" {
			c.Confidence = "medium"
		}
		slug := slugifyMemoryTitle(c.Title)
		if slug == "" {
			result.Rejected++
			continue
		}
		target := filepath.Join(ms.TopicsDir(), slug+".md")
		if _, err := os.Stat(target); err == nil {
			result.Skipped++
			continue
		}
		if existing := ms.Search(c.Title, nil, "", 1); len(existing) > 0 {
			result.Skipped++
			continue
		}
		result.Captured++
		if dryRun {
			continue
		}
		body := fmt.Sprintf(`---
id: %s
type: %s
scope: %s
title: %s
created_at: %s
updated_at: %s
confidence: %s
source: %s
tags: [%s]
---
# %s

Why: %s

How to apply: %s

Evidence: %s
`, slug, c.Type, c.Scope, c.Title, time.Now().Format("2006-01-02"), time.Now().Format("2006-01-02"), c.Confidence, c.Source, strings.Join(c.Tags, ", "), c.Title, strings.TrimSpace(c.Why), strings.TrimSpace(c.HowToApply), strings.TrimSpace(c.Evidence))
		if err := fileutil.WriteFileAtomic(target, []byte(body), 0o600); err != nil {
			return result, err
		}
	}

	if !dryRun && result.Captured > 0 {
		facts, err := ms.ListFacts()
		if err != nil {
			return result, err
		}
		if err := ms.WriteLongTerm(ms.BuildIndex(facts)); err != nil {
			return result, err
		}
	}
	return result, nil
}
