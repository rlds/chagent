// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// T-AUTO-03 回归测试：memory_edit{action:"add_fact"} 结构化写入、
// 复用 pkg/memorywrite 护栏、索引只置脏、可检索、并发安全。

package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/memorywrite"
)

func addFactArgs(title, content string) map[string]any {
	return map[string]any{
		"action":   "add_fact",
		"title":    title,
		"content":  content,
		"why":      "测试用例需要覆盖结构化记忆写入。",
		"evidence": "go test ./pkg/agent",
	}
}

// add_fact 后可被 memory_search 检索，索引最终一致（轮询等待去抖窗口）。
func TestMemoryEditTool_AddFactSearchableAndIndexEventuallyConsistent(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	ms.indexDebounce = 10 * time.Millisecond
	editTool := NewMemoryEditTool(ms)

	start := time.Now()
	res := editTool.Execute(context.Background(), addFactArgs(
		"CCE Rollout Rule",
		"Progressing=false 只表示未推进，不代表失败。",
	))
	elapsed := time.Since(start)
	if res.IsError {
		t.Fatalf("add_fact error = %s", res.ContentForLLM())
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("add_fact must stay fast (no index rebuild/LLM in hot path), took %s", elapsed)
	}
	out := res.ContentForLLM()
	if !strings.Contains(out, "id=cce-rollout-rule") {
		t.Fatalf("result missing fact id: %q", out)
	}
	if !strings.Contains(out, "path=memory/topics/cce-rollout-rule.md") {
		t.Fatalf("result missing fact path: %q", out)
	}
	// 索引只置脏：工具调用内不得重建 MEMORY.md。
	if _, err := os.Stat(ms.IndexPath()); !os.IsNotExist(err) {
		t.Fatalf("add_fact must not rebuild the index synchronously, stat err=%v", err)
	}
	if !ms.IndexDirty() {
		t.Fatal("add_fact should mark the memory index dirty")
	}

	// 事实文件 frontmatter/正文齐全。
	raw, err := os.ReadFile(filepath.Join(ms.TopicsDir(), "cce-rollout-rule.md"))
	if err != nil {
		t.Fatalf("read fact file: %v", err)
	}
	for _, snippet := range []string{"type: project", "title: CCE Rollout Rule", "Why:", "Evidence:"} {
		if !strings.Contains(string(raw), snippet) {
			t.Fatalf("fact file missing %q:\n%s", snippet, raw)
		}
	}

	// 立即可检索（memory_search 不依赖 MEMORY.md 索引）。
	found := ms.Search("rollout", nil, "", 5)
	if len(found) != 1 {
		t.Fatalf("Search() = %#v, want newly added fact", found)
	}
	fact := found[0]
	if fact.ID != "cce-rollout-rule" || fact.Type != "project" ||
		fact.Path != "memory/topics/cce-rollout-rule.md" ||
		fact.Confidence != "medium" || fact.UpdatedAt == "" {
		t.Fatalf("fact metadata incomplete: %#v", fact)
	}
	searchRes := NewMemorySearchTool(ms).Execute(context.Background(), map[string]any{
		"query": "rollout",
		"limit": float64(5),
	})
	if searchRes.IsError {
		t.Fatalf("memory_search error = %s", searchRes.ContentForLLM())
	}
	for _, snippet := range []string{"path: memory/topics/cce-rollout-rule.md", "updated:", "[project]"} {
		if !strings.Contains(searchRes.ContentForLLM(), snippet) {
			t.Fatalf("memory_search output missing %q: %q", snippet, searchRes.ContentForLLM())
		}
	}

	// 索引最终一致：轮询等待去抖窗口后的惰性重建。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && ms.IndexDirty() {
		_ = ms.GetMemoryContext()
		time.Sleep(10 * time.Millisecond)
	}
	if ms.IndexDirty() {
		t.Fatal("memory index still dirty after debounce window")
	}
	index, err := os.ReadFile(ms.IndexPath())
	if err != nil {
		t.Fatalf("read rebuilt index: %v", err)
	}
	if !strings.Contains(string(index), "CCE Rollout Rule") {
		t.Fatalf("rebuilt index missing fact: %q", index)
	}
	if ms.Stats().IndexRebuilds == 0 {
		t.Fatal("index rebuild counter should advance")
	}
}

// add_fact 的类型路由：reference → experiences，其余（含默认 project）→ topics。
func TestMemoryEditTool_AddFactTypeRouting(t *testing.T) {
	tests := []struct {
		name     string
		typ      string
		wantDir  string
		wantType string
	}{
		{name: "default project", typ: "", wantDir: "topics", wantType: "project"},
		{name: "user", typ: "user", wantDir: "topics", wantType: "user"},
		{name: "feedback", typ: "feedback", wantDir: "topics", wantType: "feedback"},
		{name: "reference", typ: "reference", wantDir: "experiences", wantType: "reference"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace := t.TempDir()
			ms := NewMemoryStore(workspace)
			tool := NewMemoryEditTool(ms)
			args := addFactArgs("Type Routing "+strings.ToUpper(tt.typ+" default"), "content")
			if tt.typ != "" {
				args["type"] = tt.typ
			}
			res := tool.Execute(context.Background(), args)
			if res.IsError {
				t.Fatalf("add_fact error = %s", res.ContentForLLM())
			}
			facts, err := ms.ListFacts()
			if err != nil || len(facts) != 1 {
				t.Fatalf("ListFacts() = %#v, err=%v", facts, err)
			}
			if facts[0].Type != tt.wantType {
				t.Fatalf("fact type = %q, want %q", facts[0].Type, tt.wantType)
			}
			if !strings.Contains(facts[0].Path, "memory/"+tt.wantDir+"/") {
				t.Fatalf("fact path = %q, want dir %q", facts[0].Path, tt.wantDir)
			}
		})
	}
}

// add_fact 复用统一护栏：密钥/体积拒绝，拒绝时不落盘。
func TestMemoryEditTool_AddFactRejectsSecretAndOversize(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	tool := NewMemoryEditTool(ms)

	secretArgs := addFactArgs("Secret Fact", "content")
	secretArgs["why"] = "token=hunter2"
	res := tool.Execute(context.Background(), secretArgs)
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "密钥") {
		t.Fatalf("secret content should be rejected, got %q", res.ContentForLLM())
	}
	if entries, _ := os.ReadDir(ms.TopicsDir()); len(entries) != 0 {
		t.Fatalf("rejected add_fact must not write fact files, got %d", len(entries))
	}
	if stats := ms.Stats(); stats.SecretRejected != 1 {
		t.Fatalf("SecretRejected = %d, want 1", stats.SecretRejected)
	}

	oversize := addFactArgs("Oversize Fact", strings.Repeat("a", memorywrite.FactMaxBytes+1))
	res = tool.Execute(context.Background(), oversize)
	if !res.IsError || !strings.Contains(res.ContentForLLM(), "content 过大") {
		t.Fatalf("oversize content should be rejected, got %q", res.ContentForLLM())
	}

	// 空标题 / 空正文 / 非法类型。
	if res = tool.Execute(context.Background(), map[string]any{"action": "add_fact", "content": "x"}); !res.IsError {
		t.Fatal("missing title should be rejected")
	}
	if res = tool.Execute(context.Background(), map[string]any{"action": "add_fact", "title": "x"}); !res.IsError {
		t.Fatal("missing content/why/evidence should be rejected")
	}
	badType := addFactArgs("Bad Type", "content")
	badType["type"] = "unknown"
	if res = tool.Execute(context.Background(), badType); !res.IsError || !strings.Contains(res.ContentForLLM(), "未知 type") {
		t.Fatalf("unknown type should be rejected, got %q", res.ContentForLLM())
	}
}

// add_fact 并发安全：同名事实生成唯一 id，互不覆盖（-race 关键用例）。
func TestMemoryEditTool_AddFactConcurrent(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	tool := NewMemoryEditTool(ms)

	const workers = 12
	var wg sync.WaitGroup
	results := make([]string, workers)
	errs := make([]string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res := tool.Execute(context.Background(), addFactArgs(
				fmt.Sprintf("Concurrent Shared Fact %d", idx),
				fmt.Sprintf("payload-%d", idx),
			))
			if res.IsError {
				errs[idx] = res.ContentForLLM()
				return
			}
			results[idx] = res.ContentForLLM()
		}(i)
	}
	wg.Wait()

	ids := map[string]struct{}{}
	paths := map[string]struct{}{}
	for i := range results {
		if errs[i] != "" {
			t.Fatalf("worker %d failed: %s", i, errs[i])
		}
		fields := strings.Fields(results[i])
		for _, field := range fields {
			if value, ok := strings.CutPrefix(field, "id="); ok {
				ids[value] = struct{}{}
			}
			if value, ok := strings.CutPrefix(field, "path="); ok {
				paths[value] = struct{}{}
			}
		}
	}
	if len(ids) != workers || len(paths) != workers {
		t.Fatalf("concurrent add_fact produced %d ids / %d paths, want %d unique", len(ids), len(paths), workers)
	}
	facts, err := ms.ListFacts()
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != workers {
		t.Fatalf("ListFacts() returned %d facts, want %d", len(facts), workers)
	}
	for _, fact := range facts {
		if got := len(strings.TrimSpace(fact.Content)); got == 0 {
			t.Fatalf("fact %q lost its content after concurrent writes", fact.ID)
		}
	}
}
