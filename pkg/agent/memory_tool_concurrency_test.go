package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// T-CONC-01：并发 memory_edit 追加同一文件，所有追加内容都必须保留。
// 实现上 memory_edit 的写 action 走 memorywrite.Update（锁内读-改-写），
// 因此"读旧内容 -> 分别写回"的丢更新不会再发生。
func TestMemoryEditTool_ConcurrentAppendNoLostUpdate(t *testing.T) {
	workspace := t.TempDir()
	ms := NewMemoryStore(workspace)
	tool := NewMemoryEditTool(ms)
	const workers = 8
	const appendsPerWorker = 5

	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan string, workers*appendsPerWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for i := 0; i < appendsPerWorker; i++ {
				res := tool.Execute(context.Background(), map[string]any{
					"action":  "append_section",
					"path":    "memory/topics/concurrent.md",
					"content": fmt.Sprintf("appended-%02d-%02d", worker, i),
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
		t.Fatalf("并发 memory_edit 失败：%s", msg)
	}

	path := filepath.Join(workspace, "memory", "topics", "concurrent.md")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取结果失败：%v", err)
	}
	content := string(data)
	for w := 0; w < workers; w++ {
		for i := 0; i < appendsPerWorker; i++ {
			want := fmt.Sprintf("appended-%02d-%02d", w, i)
			if !strings.Contains(content, want) {
				t.Fatalf("丢失追加内容 %q（存在丢更新）；content=%q", want, content)
			}
		}
	}
	if got := strings.Count(content, "appended-"); got != workers*appendsPerWorker {
		t.Fatalf("追加行数 = %d, want %d", got, workers*appendsPerWorker)
	}
}
