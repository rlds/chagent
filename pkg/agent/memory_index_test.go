// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// T-MEM-03 / T-MEM-04 回归测试：索引脏标记 + 去抖惰性重建、
// 日记/事实变更的缓存失效、自适应注入预算与"已省略"提示、读缓存不读盘。

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeFactFile 写一个带 frontmatter 的事实文件（测试辅助）。
func writeFactFile(t *testing.T, ms *MemoryStore, dir, filename, title, body string) string {
	t.Helper()
	path := filepath.Join(dir, filename)
	content := "---\nid: " + strings.TrimSuffix(filename, ".md") + "\ntype: project\ntitle: " + title + "\n---\n" + body
	writeMemoryFile(t, path, content)
	return path
}

// T-MEM-03：写事实只置脏；去抖窗口内读取不重建；窗口过后惰性重建且只重建一次。
func TestMemoryStore_IndexDirtyDebouncedLazyRebuild(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	ms.indexDebounce = 30 * time.Millisecond

	writeFactFile(t, ms, ms.TopicsDir(), "rollout.md", "Rollout Rule", "Why: test\n")

	// 写路径：只置脏（等价 memory_edit 成功后的行为）。
	ms.MarkIndexDirty()
	if !ms.IndexDirty() {
		t.Fatal("MarkIndexDirty() should mark index dirty")
	}
	if _, err := os.Stat(ms.IndexPath()); !os.IsNotExist(err) {
		t.Fatalf("index must not be rebuilt synchronously on write, stat err = %v", err)
	}

	// 去抖窗口内的读取：保留旧索引（此处不存在），不重建。
	_ = ms.GetMemoryContext()
	if !ms.IndexDirty() {
		t.Fatal("index should stay dirty inside the debounce window")
	}
	if _, err := os.Stat(ms.IndexPath()); !os.IsNotExist(err) {
		t.Fatalf("index should not be rebuilt inside the debounce window, stat err = %v", err)
	}

	// 窗口过后读取触发一次重建，最终一致。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && ms.IndexDirty() {
		_ = ms.GetMemoryContext()
		time.Sleep(10 * time.Millisecond)
	}
	if ms.IndexDirty() {
		t.Fatal("index stayed dirty after debounce window")
	}
	index, err := os.ReadFile(ms.IndexPath())
	if err != nil {
		t.Fatalf("read rebuilt index: %v", err)
	}
	if !strings.Contains(string(index), "Rollout Rule") {
		t.Fatalf("rebuilt index missing fact: %q", index)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(index)), memoryIndexGeneratedHeader) {
		t.Fatalf("rebuilt index missing generated header: %q", index)
	}

	// 后续读取不再重复重建。
	before := ms.Stats().IndexRebuilds
	for i := 0; i < 5; i++ {
		_ = ms.GetMemoryContext()
	}
	if got := ms.Stats().IndexRebuilds; got != before {
		t.Fatalf("index rebuilt repeatedly without new writes: before=%d after=%d", before, got)
	}
}

// T-MEM-03：重建失败只告警并保留旧索引，不让读取路径失败。
func TestMemoryStore_IndexRebuildFailureKeepsOldIndex(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	ms.indexDebounce = 10 * time.Millisecond

	const oldIndex = "# Chagent Memory Index\n\n## Project\n\n- [Old](memory/topics/old.md) — old\n"
	writeMemoryFile(t, ms.IndexPath(), oldIndex)
	writeFactFile(t, ms, ms.TopicsDir(), "new-fact.md", "New Fact", "Why: new\n")

	// 让 memory 目录不可写，重建在创建临时文件时失败。
	if err := os.Chmod(ms.MemoryDir(), 0o500); err != nil {
		t.Fatalf("chmod memory dir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(ms.MemoryDir(), 0o755) })

	ms.MarkIndexDirty()
	_ = ms.GetMemoryContext()
	time.Sleep(30 * time.Millisecond)

	// 读取路径不得失败：旧索引仍可读。
	if got := ms.ReadLongTerm(); !strings.Contains(got, "Old") {
		t.Fatalf("old index should be preserved on rebuild failure, got %q", got)
	}
	if failures := ms.Stats().IndexFailures; failures == 0 {
		// 失败可能发生在下一次读取（若此处窗口未过）。再等一次窗口并读取。
		time.Sleep(30 * time.Millisecond)
		_ = ms.GetMemoryContext()
		if got := ms.Stats().IndexFailures; got == 0 {
			t.Fatal("rebuild failure was not recorded")
		}
	}

	// 恢复写权限后强制重建成功。
	if err := os.Chmod(ms.MemoryDir(), 0o755); err != nil {
		t.Fatalf("restore memory dir mode: %v", err)
	}
	if err := ms.RebuildIndexNow(); err != nil {
		t.Fatalf("RebuildIndexNow() error = %v", err)
	}
	index, err := os.ReadFile(ms.IndexPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(index), "New Fact") {
		t.Fatalf("rebuilt index missing new fact: %q", index)
	}
}

// T-MEM-04：注入预算 = min(上限, 8%×(window-max_tokens))，超预算输出"已省略"提示。
func TestMemoryStore_AdaptiveInjectBudgetAndOmissionHint(t *testing.T) {
	tests := []struct {
		name       string
		window     int
		maxOut     int
		capTokens  int
		wantBudget int
	}{
		{name: "ratio wins", window: 32768, maxOut: 4096, capTokens: 0, wantBudget: 2293},
		{name: "cap wins", window: 131072, maxOut: 32768, capTokens: 256, wantBudget: 256},
		{name: "unknown window falls back to cap", window: 0, maxOut: 0, capTokens: 512, wantBudget: 512},
		{name: "default cap", window: 131072, maxOut: 32768, capTokens: 0, wantBudget: DefaultMemoryInjectMaxTokens},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace := t.TempDir()
			ms := NewMemoryStore(workspace)
			ms.SetInjectBudget(tt.window, tt.maxOut, tt.capTokens)
			if got := ms.InjectTokenBudget(); got != tt.wantBudget {
				t.Fatalf("InjectTokenBudget() = %d, want %d", got, tt.wantBudget)
			}

			// 生成超预算记忆：大量事实条目 + 今日日记。
			var index strings.Builder
			index.WriteString("# Chagent Memory Index\n\n")
			for i := 0; i < 200; i++ {
				index.WriteString("- [Fact ")
				index.WriteString(strings.Repeat("x", 40))
				index.WriteString("](memory/topics/fact.md) — detail\n")
			}
			writeMemoryFile(t, ms.IndexPath(), index.String())
			writeMemoryFile(t, ms.getTodayFile(), strings.Repeat("今日日记内容。\n", 300))

			got := ms.GetMemoryContext()
			if got == "" {
				t.Fatal("memory context should not be empty")
			}
			if !strings.Contains(got, "已省略") {
				t.Fatalf("over-budget memory context must include omission hint, got %q", got[:min(len(got), 300)])
			}
			if tokens := memoryContentTokens(got); tokens > tt.wantBudget {
				t.Fatalf("memory context tokens = %d, want <= %d", tokens, tt.wantBudget)
			}
		})
	}
}

// T-MEM-04：日记/事实变更必须被静态 prompt 缓存失效机制感知，
// 但静态前缀哈希保持不变（记忆已移出静态 system prompt）。
func TestContextBuilder_MemoryChangeInvalidatesCacheKeepsStaticPrefix(t *testing.T) {
	workspace := setupWorkspace(t, map[string]string{
		"AGENT.md":         "# Agent\nmemory cache test.",
		"memory/MEMORY.md": "# Memory\nUser likes Go.",
	})
	defer os.RemoveAll(workspace)

	cb := NewContextBuilder(workspace)
	sp1 := cb.BuildSystemPromptWithCache()
	if strings.Contains(sp1, "User likes Go") {
		t.Fatalf("static prompt must not contain memory index:\n%s", sp1)
	}

	// 新建当天日记并更新索引：两者都不更新 memory/ 顶层目录 mtime。
	cb.memory.MarkIndexDirty()
	daily := cb.memory.getTodayFile()
	if err := os.MkdirAll(filepath.Dir(daily), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(daily, []byte("# 今日\n\n完成记忆缓存测试。\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	memoryIndexPath := filepath.Join(workspace, "memory", "MEMORY.md")
	if err := os.WriteFile(memoryIndexPath, []byte("# Memory\nUser likes Rust."), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(daily, future, future)
	_ = os.Chtimes(memoryIndexPath, future, future)

	cb.systemPromptMutex.RLock()
	changed := cb.sourceFilesChangedLocked()
	cb.systemPromptMutex.RUnlock()
	if !changed {
		t.Fatal("sourceFilesChangedLocked() should detect daily/index memory changes")
	}

	sp2 := cb.BuildSystemPromptWithCache()
	if sp1 != sp2 {
		t.Fatalf("static prefix hash must stay stable across memory changes:\nbefore=%q\nafter=%q", sp1, sp2)
	}
	ctx := cb.memory.GetMemoryContext()
	if !strings.Contains(ctx, "User likes Rust") || !strings.Contains(ctx, "完成记忆缓存测试") {
		t.Fatalf("memory context should reflect updated index and diary: %q", ctx)
	}

	// 事实变更（add_fact 写 topics）同样使缓存失效且静态前缀不变。
	res := NewMemoryEditTool(cb.memory).Execute(t.Context(), map[string]any{
		"action":  "add_fact",
		"title":   "Cache Fact",
		"content": "事实变更也要触发缓存失效。",
	})
	if res.IsError {
		t.Fatalf("add_fact error = %s", res.ContentForLLM())
	}
	cb.systemPromptMutex.RLock()
	changed = cb.sourceFilesChangedLocked()
	cb.systemPromptMutex.RUnlock()
	if !changed {
		t.Fatal("sourceFilesChangedLocked() should detect fact file changes")
	}
	if sp3 := cb.BuildSystemPromptWithCache(); sp3 != sp1 {
		t.Fatalf("static prefix must stay stable after fact change:\nbefore=%q\nafter=%q", sp1, sp3)
	}
}

// T-MEM-04：RelevantContext/ListFacts 命中缓存时不读盘；文件变更后自动失效。
func TestMemoryStore_FactCacheHitsDoNotReadDisk(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	writeFactFile(t, ms, ms.TopicsDir(), "alpha.md", "Alpha Deployment Rule", "Progressing=false means not progressing.\n")
	writeFactFile(t, ms, ms.TopicsDir(), "beta.md", "Beta Preference", "Prefer concise answers.\n")

	if _, err := ms.ListFacts(); err != nil {
		t.Fatal(err)
	}
	readsAfterLoad := ms.FactReadCount()
	if readsAfterLoad == 0 {
		t.Fatal("first ListFacts should read fact files")
	}

	// 缓存命中：不读盘。
	for i := 0; i < 5; i++ {
		if _, err := ms.ListFacts(); err != nil {
			t.Fatal(err)
		}
		if got := ms.Search("deployment", nil, "", 5); len(got) != 1 {
			t.Fatalf("Search() = %#v, want 1 fact", got)
		}
		_ = ms.RelevantContext("deployment rollout", 3, 4096)
		_ = ms.GetMemoryContext()
	}
	if got := ms.FactReadCount(); got != readsAfterLoad {
		t.Fatalf("cache hit must not read fact files: reads %d -> %d", readsAfterLoad, got)
	}

	// 文件内容变更（mtime 前进）后缓存失效并重新读盘。
	alpha := filepath.Join(ms.TopicsDir(), "alpha.md")
	writeFactFile(t, ms, ms.TopicsDir(), "alpha.md", "Alpha Deployment Rule v2", "Updated rule content.\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(alpha, future, future)

	if got := ms.Search("updated", nil, "", 5); len(got) != 1 || got[0].ID != "alpha" {
		t.Fatalf("Search() after change = %#v, want updated alpha", got)
	}
	if got := ms.FactReadCount(); got <= readsAfterLoad {
		t.Fatalf("cache should be invalidated after file change: reads %d -> %d", readsAfterLoad, got)
	}
}

// T-MEM-04：事实/相关上下文/记忆上下文缓存的并发安全（配合 -race）。
func TestMemoryStore_ConcurrentCachesAndIndexRebuild(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	ms.indexDebounce = 5 * time.Millisecond
	writeFactFile(t, ms, ms.TopicsDir(), "concurrent.md", "Concurrent Fact", "why: race test\n")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				ms.MarkIndexDirty()
				_, _ = ms.ListFacts()
				_ = ms.Search("concurrent", nil, "", 5)
				_ = ms.RelevantContext("concurrent fact", 3, 2048)
				_ = ms.GetMemoryContext()
				_ = ms.Stats()
			}
		}()
	}
	wg.Wait()

	if ms.IndexDirty() {
		// 最后一次置脏后可能仍在去抖窗口内；强制重建保证最终一致。
		if err := ms.RebuildIndexNow(); err != nil {
			t.Fatalf("RebuildIndexNow() error = %v", err)
		}
	}
	if got, err := os.ReadFile(ms.IndexPath()); err != nil || !strings.Contains(string(got), "Concurrent Fact") {
		t.Fatalf("final index inconsistent: %q err=%v", got, err)
	}
}

// T-MEM-03：memory_search 只检索 topics/experiences；MEMORY.md 仅作索引。
func TestMemorySearch_DoesNotSearchIndex(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	writeMemoryFile(t, ms.IndexPath(), "# Chagent Memory Index\n\n- [IndexOnly](memory/topics/none.md) — INDEXONLYSENTINEL\n")
	writeFactFile(t, ms, ms.TopicsDir(), "fact.md", "Searchable Fact", "FACTONLYSENTINEL content\n")

	if got := ms.Search("INDEXONLYSENTINEL", nil, "", 5); len(got) != 0 {
		t.Fatalf("MEMORY.md must not participate in search, got %#v", got)
	}
	got := ms.Search("FACTONLYSENTINEL", nil, "", 5)
	if len(got) != 1 {
		t.Fatalf("Search() = %#v, want fact from topics", got)
	}
	fact := got[0]
	if fact.Path != "memory/topics/fact.md" || fact.Type != "project" || fact.UpdatedAt == "" || fact.Confidence == "" {
		t.Fatalf("fact metadata incomplete: %#v", fact)
	}
}
