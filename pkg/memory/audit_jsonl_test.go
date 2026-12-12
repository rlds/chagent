package memory

// 审计补充用例（2026-12 会话/记忆专项）：JSONL 读取边界、损坏行跳过、
// meta.Count 语义与 Truncate 后 skip 偏移。仅新增测试，不改生产代码。

import (
	"context"
	"os"
	"testing"
)

func newAuditStore(t *testing.T) *JSONLStore {
	t.Helper()
	store, err := NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewJSONLStore: %v", err)
	}
	return store
}

// TestAuditCHA113CorruptLineSkippedAndCounted 固化 CHA-113 的读取边界：
// 半行/损坏行被静默跳过（不报错），可见消息数与原始行数可以不相等。
func TestAuditCHA113CorruptLineSkippedAndCounted(t *testing.T) {
	store := newAuditStore(t)
	ctx := context.Background()
	key := "sess-audit-corrupt"

	if err := store.AddMessage(ctx, key, "user", "第一条"); err != nil {
		t.Fatalf("AddMessage: %v", err)
	}
	// 模拟崩溃留下的半行（未经过 addMsg，因此不更新 meta）。
	f, err := os.OpenFile(store.jsonlPath(key), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open jsonl: %v", err)
	}
	if _, err := f.WriteString("{not-json\n"); err != nil {
		t.Fatalf("write corrupt line: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := store.AddMessage(ctx, key, "assistant", "第二条"); err != nil {
		t.Fatalf("AddMessage: %v", err)
	}

	msgs, err := store.GetHistory(ctx, key)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("GetHistory = %d 条, want 2（损坏行应被跳过且不报错）", len(msgs))
	}
	if msgs[0].Content != "第一条" || msgs[1].Content != "第二条" {
		t.Fatalf("消息顺序/内容错误: %q, %q", msgs[0].Content, msgs[1].Content)
	}
	meta, err := store.GetSessionMeta(ctx, key)
	if err != nil {
		t.Fatalf("GetSessionMeta: %v", err)
	}
	if meta.Count != 2 {
		t.Fatalf("meta.Count = %d, want 2（仅 addMsg 计入）", meta.Count)
	}
}

// TestAuditCHA117PartialLineSwallowsNextMessage 暴露 CHA-117：崩溃留下**没有换行**的
// 半行时，下一条追加的消息会被拼进同一行，读取时整行按损坏丢弃 → 丢一条有效消息。
// 期望两条都可见；当前实现只返回 1 条，以 Skip 引用发现编号。
func TestAuditCHA117PartialLineSwallowsNextMessage(t *testing.T) {
	store := newAuditStore(t)
	ctx := context.Background()
	key := "sess-audit-partial"

	if err := store.AddMessage(ctx, key, "user", "first"); err != nil {
		t.Fatalf("AddMessage: %v", err)
	}
	// 模拟断电/崩溃：最后一次 append 只落盘了部分字节且没有换行。
	f, err := os.OpenFile(store.jsonlPath(key), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open jsonl: %v", err)
	}
	if _, err := f.WriteString(`{"role":"assistant","content":"trunc`); err != nil {
		t.Fatalf("write partial line: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := store.AddMessage(ctx, key, "user", "second"); err != nil {
		t.Fatalf("AddMessage: %v", err)
	}

	msgs, err := store.GetHistory(ctx, key)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("CHA-117 修复后应可见 2 条消息（半行被跳过、后续消息保留），实际 %d 条", len(msgs))
	}
	if msgs[0].Content != "first" || msgs[1].Content != "second" {
		t.Fatalf("恢复的消息内容/顺序错误: %+v", []string{msgs[0].Content, msgs[1].Content})
	}
}

// TestAuditCHA117HistoricalConcatenatedLineRecovered 覆盖历史损坏文件（修复前已写入的
// 拼接行）：读取时按 JSON 对象边界拆分，恢复其中完整消息，避免连带丢失。
func TestAuditCHA117HistoricalConcatenatedLineRecovered(t *testing.T) {
	store := newAuditStore(t)
	ctx := context.Background()
	key := "sess-audit-concat"

	// 模拟旧版本崩溃产物：两条记录被拼成一行、无换行分隔。
	concatenated := `{"role":"user","content":"old-a"}{"role":"assistant","content":"old-b"}` + "\n"
	if err := os.WriteFile(store.jsonlPath(key), []byte(concatenated), 0o644); err != nil {
		t.Fatalf("write concatenated jsonl: %v", err)
	}

	msgs, err := store.GetHistory(ctx, key)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("拼接行应恢复 2 条消息，实际 %d 条: %+v", len(msgs), msgs)
	}
	if msgs[0].Content != "old-a" || msgs[1].Content != "old-b" {
		t.Fatalf("恢复内容错误: %q / %q", msgs[0].Content, msgs[1].Content)
	}
}

// TestAuditCHA114MetaCountUpdatesPerMessage 固化 CHA-114 的现状：
// 每条消息后 meta.Count 立即可见（批量/延迟落盘改造必须保持该语义）。
func TestAuditCHA114MetaCountUpdatesPerMessage(t *testing.T) {
	store := newAuditStore(t)
	ctx := context.Background()
	key := "sess-audit-count"

	for i, content := range []string{"a", "b", "c"} {
		if err := store.AddMessage(ctx, key, "user", content); err != nil {
			t.Fatalf("AddMessage #%d: %v", i, err)
		}
		meta, err := store.GetSessionMeta(ctx, key)
		if err != nil {
			t.Fatalf("GetSessionMeta: %v", err)
		}
		if meta.Count != i+1 {
			t.Fatalf("第 %d 条后 meta.Count = %d, want %d", i+1, meta.Count, i+1)
		}
		if meta.UpdatedAt.IsZero() {
			t.Fatalf("第 %d 条后 UpdatedAt 仍为零值", i+1)
		}
	}
}

// TestAuditCHA113GetHistoryHonorsSkipAfterTruncate 固化 TruncateHistory 后
// GetHistory 按 meta.Skip 偏移读取的语义（skip 为原始行号，不是消息下标）。
func TestAuditCHA113GetHistoryHonorsSkipAfterTruncate(t *testing.T) {
	store := newAuditStore(t)
	ctx := context.Background()
	key := "sess-audit-skip"

	for _, content := range []string{"m1", "m2", "m3", "m4"} {
		if err := store.AddMessage(ctx, key, "user", content); err != nil {
			t.Fatalf("AddMessage: %v", err)
		}
	}
	if err := store.TruncateHistory(ctx, key, 1); err != nil {
		t.Fatalf("TruncateHistory: %v", err)
	}
	msgs, err := store.GetHistory(ctx, key)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("TruncateHistory(keepLast=1) 后 GetHistory = %d 条, want 1", len(msgs))
	}
	if msgs[0].Content != "m4" {
		t.Fatalf("保留消息 = %q, want m4", msgs[0].Content)
	}
}
