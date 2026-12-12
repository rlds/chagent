package fstools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// T-CONC-01：并发 append_file 写同一 memory 文件，所有行都必须保留（无丢更新）。
func TestMemoryGuard_ConcurrentAppendNoLostUpdate(t *testing.T) {
	ws := t.TempDir()
	tool := NewAppendFileTool(ws, false)
	const workers = 8
	const linesPerWorker = 10

	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan string, workers*linesPerWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for i := 0; i < linesPerWorker; i++ {
				res := tool.Execute(context.Background(), map[string]any{
					"path":    "memory/topics/concurrent.md",
					"content": fmt.Sprintf("w%02d-%02d\n", worker, i),
				})
				if res.IsError {
					errCh <- res.ContentForLLM()
					return
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatalf("并发 append_file 失败：%s", msg)
	}

	path := filepath.Join(ws, "memory", "topics", "concurrent.md")
	content := readFileForTest(t, path)
	got := strings.TrimSuffix(content, "\n")
	if got == "" {
		t.Fatal("结果为空：所有追加均丢失")
	}
	lines := strings.Split(got, "\n")
	want := workers * linesPerWorker
	if len(lines) != want {
		t.Fatalf("行数 = %d, want %d（丢更新）", len(lines), want)
	}
	seen := make(map[string]struct{}, want)
	for _, line := range lines {
		seen[line] = struct{}{}
	}
	if len(seen) != want {
		t.Fatalf("出现重复/损坏行：%d 行中仅 %d 个唯一行", len(lines), len(seen))
	}
	for w := 0; w < workers; w++ {
		for i := 0; i < linesPerWorker; i++ {
			line := fmt.Sprintf("w%02d-%02d", w, i)
			if _, ok := seen[line]; !ok {
				t.Fatalf("缺失追加行 %q（丢更新）", line)
			}
		}
	}
}

// T-CONC-01：并发 edit_file 编辑 memory 文件的不同 section，
// 两次编辑都必须生效（锁内读-改-写，后写者不会用旧内容覆盖前写者）。
func TestMemoryGuard_ConcurrentEditsNoLostUpdate(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "memory", "topics", "edit.md")
	tool := NewEditFileTool(ws, false)
	const iterations = 30
	const initial = "# A\n\nvalue-a\n\n# B\n\nvalue-b\n"

	for iter := 0; iter < iterations; iter++ {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		results := make(chan *ToolResult, 2)
		var wg sync.WaitGroup
		run := func(oldText, newText string) {
			defer wg.Done()
			<-start
			results <- tool.Execute(context.Background(), map[string]any{
				"path":     "memory/topics/edit.md",
				"old_text": oldText,
				"new_text": newText,
			})
		}
		wg.Add(2)
		go run("value-a", "new-a")
		go run("value-b", "new-b")
		close(start)
		wg.Wait()
		close(results)
		for res := range results {
			if res.IsError {
				t.Fatalf("iteration %d: 并发 edit_file 失败：%s", iter, res.ContentForLLM())
			}
		}

		got := readFileForTest(t, path)
		if !strings.Contains(got, "new-a") || !strings.Contains(got, "new-b") {
			t.Fatalf("iteration %d: 并发编辑丢更新（content=%q）", iter, got)
		}
	}
}
