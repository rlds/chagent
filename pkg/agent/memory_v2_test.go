package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeMemoryFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryContextIsBoundedToIndexAndRecentNotes(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	writeMemoryFile(t, ms.IndexPath(), strings.Repeat("index line\n", 2000))
	writeMemoryFile(t, ms.getTodayFile(), strings.Repeat("daily line\n", 1000))

	got := ms.GetMemoryContext()
	if len(got) > memoryInjectMax {
		t.Fatalf("memory context bytes = %d, want <= %d", len(got), memoryInjectMax)
	}
	if !strings.Contains(got, "[truncated]") {
		t.Fatalf("memory context should include truncation notice: %q", got[:min(len(got), 120)])
	}
}

func TestMemorySearchFindsFactByTagAndText(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	writeMemoryFile(t, filepath.Join(ms.TopicsDir(), "cce-deployment.md"), `---
id: cce-deployment
type: project
scope: project
title: CCE Deployment Rollout 判据
updated_at: 2026-12-09
confidence: high
tags: [cce, deployment]
---
# CCE Deployment Rollout 判据

Why: Progressing=false 只表示未推进。
How to apply: 检查 init 容器。
Evidence: 告警与 Pod 状态。
`)
	writeMemoryFile(t, filepath.Join(ms.TopicsDir(), "user-pref.md"), `---
id: user-pref
type: user
title: 用户偏好
tags: [preference]
---
用户偏好简洁回答。
`)

	got := ms.Search("rollout", []string{"cce"}, "project", 5)
	if len(got) != 1 || got[0].ID != "cce-deployment" {
		t.Fatalf("Search() = %#v, want cce-deployment", got)
	}
	if !strings.Contains(strings.ToLower(got[0].Content), "progressing") {
		t.Fatalf("content = %q", got[0].Content)
	}
}

func TestMemoryEditTool_UpsertReadListDelete(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	tool := NewMemoryEditTool(ms)

	res := tool.Execute(context.Background(), map[string]any{
		"action":  "upsert_section",
		"path":    "memory/topics/new.md",
		"section": "New Fact",
		"content": "Why: test\nHow to apply: test\nEvidence: test",
	})
	if res.IsError {
		t.Fatalf("upsert error = %s", res.ContentForLLM())
	}

	res = tool.Execute(context.Background(), map[string]any{
		"action":  "read_section",
		"path":    "memory/topics/new.md",
		"section": "New Fact",
	})
	if res.IsError || !strings.Contains(res.ContentForLLM(), "Why: test") {
		t.Fatalf("read = %q, err=%v", res.ContentForLLM(), res.IsError)
	}

	res = tool.Execute(context.Background(), map[string]any{"action": "list_sections", "path": "memory/topics/new.md"})
	if res.IsError || !strings.Contains(res.ContentForLLM(), "New Fact") {
		t.Fatalf("list = %q", res.ContentForLLM())
	}

	res = tool.Execute(context.Background(), map[string]any{"action": "delete_section", "path": "memory/topics/new.md", "section": "New Fact"})
	if res.IsError {
		t.Fatalf("delete error = %s", res.ContentForLLM())
	}
}

func TestMemoryEditTool_RejectsOutsidePathAndSecrets(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	tool := NewMemoryEditTool(ms)

	res := tool.Execute(context.Background(), map[string]any{
		"action":  "upsert_section",
		"path":    "/etc/passwd",
		"section": "x",
		"content": "x",
	})
	if !res.IsError {
		t.Fatal("outside path should be rejected")
	}

	res = tool.Execute(context.Background(), map[string]any{
		"action":  "upsert_section",
		"path":    "memory/topics/secret.md",
		"section": "x",
		"content": "password=super-secret",
	})
	if !res.IsError {
		t.Fatal("secret-like content should be rejected")
	}
}

func TestMemoryEditTool_RevisionConflict(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	tool := NewMemoryEditTool(ms)
	path := filepath.Join(ms.TopicsDir(), "fact.md")
	writeMemoryFile(t, path, "# Fact\n\nold\n")

	res := tool.Execute(context.Background(), map[string]any{
		"action":            "upsert_section",
		"path":              "memory/topics/fact.md",
		"section":           "Fact",
		"content":           "new",
		"expected_revision": "sha256:deadbeef",
	})
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "revision") {
		t.Fatalf("expected revision conflict, got %q", res.ContentForLLM())
	}
}

func TestMigrateLegacyMemorySplitsAndBacksUp(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	legacy := `# Memory

preamble

## CCE deployment

Progressing=false means not progressing.

## User preferences

Prefer concise answers.

### Reference links

https://example.invalid/docs
`
	writeMemoryFile(t, ms.IndexPath(), legacy)

	result, err := ms.MigrateLegacyMemory(false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Skipped || result.FactFiles < 3 {
		t.Fatalf("result = %#v", result)
	}
	if result.BackupPath == "" {
		t.Fatal("backup path is empty")
	}
	backup, err := os.ReadFile(result.BackupPath)
	if err != nil || string(backup) != legacy {
		t.Fatalf("backup content mismatch: %v", err)
	}
	index, _ := os.ReadFile(ms.IndexPath())
	if !strings.Contains(string(index), "# Chagent Memory Index") {
		t.Fatalf("index = %q", index)
	}
	if len(index) > memoryIndexMax {
		t.Fatalf("index bytes = %d, want <= %d", len(index), memoryIndexMax)
	}

	again, err := ms.MigrateLegacyMemory(false)
	if err != nil || !again.Skipped {
		t.Fatalf("second migrate = %#v, err=%v, want skipped", again, err)
	}
}

func TestConsolidateMemoryKeepsNewestDuplicate(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	writeMemoryFile(t, filepath.Join(ms.TopicsDir(), "a.md"), `---
id: a
title: Same fact
updated_at: 2026-12-08
---
old
`)
	writeMemoryFile(t, filepath.Join(ms.TopicsDir(), "b.md"), `---
id: b
title: Same fact
updated_at: 2026-12-09
---
new
`)

	result, err := ms.Consolidate(false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Removed != 1 || result.Kept != 1 {
		t.Fatalf("result = %#v", result)
	}
	facts, _ := ms.ListFacts()
	if len(facts) != 1 || facts[0].ID != "b" {
		t.Fatalf("facts = %#v, want newest b", facts)
	}
}

func TestBuildMessagesInjectsRelevantMemory(t *testing.T) {
	workspace := t.TempDir()
	store := NewMemoryStore(workspace)
	writeMemoryFile(t, filepath.Join(store.TopicsDir(), "cce.md"), `---
id: cce
type: project
title: CCE deployment rollout
updated_at: 2026-12-09
tags: [cce, deployment]
---
Progressing=false means not progressing.
`)
	cb := NewContextBuilder(workspace)
	cb.memory = store
	messages := cb.BuildMessagesFromPrompt(PromptBuildRequest{CurrentMessage: "CCE deployment rollout 告警"})
	if len(messages) == 0 {
		t.Fatal("no messages built")
	}
	found := false
	for _, msg := range messages {
		if strings.Contains(msg.Content, "相关记忆") && strings.Contains(msg.Content, "CCE deployment rollout") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("messages do not contain relevant memory: %#v", messages)
	}
}

func TestCaptureCandidatesWritesAndSkipsDuplicates(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	candidates := []MemoryCandidate{
		{Type: "project", Title: "Rollout rule", Why: "stable", HowToApply: "when rollout stuck", Evidence: "alert"},
		{Type: "project", Title: "Rollout rule", Why: "duplicate", HowToApply: "x", Evidence: "x"},
		{Type: "project", Title: "Secret", Why: "password=abc", HowToApply: "x", Evidence: "x"},
	}
	res, err := ms.CaptureCandidates(candidates, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Captured != 1 || res.Skipped < 1 || res.Rejected < 1 {
		t.Fatalf("result = %#v", res)
	}
	facts, _ := ms.ListFacts()
	if len(facts) != 1 || facts[0].Title != "Rollout rule" {
		t.Fatalf("facts = %#v", facts)
	}
}

func TestMemoryStatsCountsSearchAndEdit(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	writeMemoryFile(t, filepath.Join(ms.TopicsDir(), "fact.md"), `---
id: fact
title: Fact
---
value
`)
	_ = ms.Search("fact", nil, "", 5)
	tool := NewMemoryEditTool(ms)
	_ = tool.Execute(context.Background(), map[string]any{
		"action":  "upsert_section",
		"path":    "memory/topics/fact2.md",
		"section": "Fact 2",
		"content": "value 2",
	})
	_ = tool.Execute(context.Background(), map[string]any{
		"action":  "upsert_section",
		"path":    "memory/topics/secret.md",
		"section": "x",
		"content": "password=secret",
	})
	stats := ms.Stats()
	if stats.SearchCount < 1 || stats.EditCount < 1 || stats.SecretRejected < 1 {
		t.Fatalf("stats = %#v", stats)
	}
}
