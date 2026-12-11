// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// largeToolPayload 生成一段足够大的纯文本工具输出。刻意避免大段 base64
// 形态，以免被 normalizeToolResult 的 base64 启发式先行省略。
func largeToolPayload(repeats int) string {
	const line = "The quick brown fox jumps over the lazy dog.\n"
	return strings.Repeat(line, repeats)
}

// fakeSpillWriter 实现 SpillWriter，把内容写入测试临时目录并记录元数据。
type fakeSpillWriter struct {
	dir string

	mu          sync.Mutex
	writes      int
	lastPath    string
	lastSession string
	lastLabel   string
	lastContent string
	failWith    error
}

func newFakeSpillWriter(t *testing.T) *fakeSpillWriter {
	t.Helper()
	return &fakeSpillWriter{dir: t.TempDir()}
}

func (f *fakeSpillWriter) Write(sessionKey, label, content string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failWith != nil {
		return "", f.failWith
	}
	path := filepath.Join(f.dir, fmt.Sprintf("%s-%d.txt", label, f.writes))
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", err
	}
	f.writes++
	f.lastPath = path
	f.lastSession = sessionKey
	f.lastLabel = label
	f.lastContent = content
	return path, nil
}

func containsAll(t *testing.T, content string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(content, want) {
			t.Fatalf("content missing %q:\n%s", want, content)
		}
	}
}

func TestToolResultLimiter_SpillsFullContentAndKeepsHeadTailWithinLimit(t *testing.T) {
	registry := NewToolRegistry()
	writer := newFakeSpillWriter(t)
	registry.SetResultSpillWriter(writer.Write)

	payload := largeToolPayload(3000) // ~135KB, ≈54k tokens
	registry.Register(&mockRegistryTool{
		name:   "bulk_tool",
		desc:   "returns a huge payload",
		params: map[string]any{},
		result: SilentResult(payload),
	})

	ctx := WithToolSessionContext(context.Background(), "agent-1", "session-7", nil)
	result := registry.ExecuteWithContext(ctx, "bulk_tool", nil, "", "", nil)
	if result.IsError {
		t.Fatalf("ExecuteWithContext() returned error: %s", result.ForLLM)
	}

	visible := result.ContentForLLM()
	if got := estimatedResultTokens(visible); got > DefaultResultMaxTokens {
		t.Fatalf("model-visible result is %d tokens, want <= %d", got, DefaultResultMaxTokens)
	}
	containsAll(t, visible, resultTruncationMarkerTag)

	// 定位符必须指向可读回的完整内容。
	if writer.writes != 1 {
		t.Fatalf("spill writer writes = %d, want 1", writer.writes)
	}
	if !strings.Contains(visible, writer.lastPath) {
		t.Fatalf("model-visible content missing spill locator %q:\n%s", writer.lastPath, visible)
	}
	stored, err := os.ReadFile(writer.lastPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", writer.lastPath, err)
	}
	if string(stored) != payload {
		t.Fatalf("spilled content len = %d, want original len %d", len(stored), len(payload))
	}
	if writer.lastSession != "session-7" {
		t.Fatalf("spill sessionKey = %q, want session-7", writer.lastSession)
	}
	if !strings.Contains(writer.lastLabel, "bulk_tool") {
		t.Fatalf("spill label = %q, want it to name the tool", writer.lastLabel)
	}

	// head+tail：开头与结尾都必须保留。
	if !strings.Contains(visible, payload[:80]) {
		t.Fatal("expected head of original content to be preserved")
	}
	if !strings.HasSuffix(visible, payload[len(payload)-80:]) {
		t.Fatalf("expected tail of original content to be preserved:\n%q", visible[len(visible)-160:])
	}
}

func TestToolResultLimiter_NoSpillWriterDegradesToHeadTail(t *testing.T) {
	registry := NewToolRegistry()
	registry.Register(&mockRegistryTool{
		name:   "unknown_dynamic_tool",
		desc:   "unrecognized tool",
		params: map[string]any{},
		result: SilentResult(largeToolPayload(3000)),
	})

	result := registry.Execute(context.Background(), "unknown_dynamic_tool", nil)
	visible := result.ContentForLLM()

	if got := estimatedResultTokens(visible); got > DefaultResultMaxTokens {
		t.Fatalf("model-visible result is %d tokens, want <= %d", got, DefaultResultMaxTokens)
	}
	containsAll(t, visible, resultTruncationMarkerTag, "无可用 spill")
	if strings.Contains(visible, ".chagent/spill") {
		t.Fatal("did not expect a spill locator without a spill writer")
	}
}

func TestToolResultLimiter_SmallResultUnchanged(t *testing.T) {
	registry := NewToolRegistry()
	writer := newFakeSpillWriter(t)
	registry.SetResultSpillWriter(writer.Write)

	const content = "hello, small result"
	registry.Register(&mockRegistryTool{
		name:   "small_tool",
		desc:   "small",
		params: map[string]any{},
		result: SilentResult(content),
	})

	result := registry.Execute(context.Background(), "small_tool", nil)
	if result.ForLLM != content {
		t.Fatalf("ForLLM = %q, want unchanged %q", result.ForLLM, content)
	}
	if writer.writes != 0 {
		t.Fatalf("spill writer writes = %d, want 0 for under-limit result", writer.writes)
	}
}

func TestToolResultLimiter_PerToolTokenOverride(t *testing.T) {
	registry := NewToolRegistry()
	registry.SetResultLimits(ResultLimits{
		MaxTokens:        100000,
		PerToolMaxTokens: map[string]int{"chatty_tool": 200},
	})
	registry.Register(&mockRegistryTool{
		name:   "chatty_tool",
		desc:   "chatty",
		params: map[string]any{},
		result: SilentResult(largeToolPayload(40)),
	})

	result := registry.Execute(context.Background(), "chatty_tool", nil)
	visible := result.ContentForLLM()
	if got := estimatedResultTokens(visible); got > 200 {
		t.Fatalf("model-visible result is %d tokens, want <= per-tool override 200", got)
	}
	containsAll(t, visible, resultTruncationMarkerTag)
}

func TestToolResultLimiter_PerToolByteOverride(t *testing.T) {
	registry := NewToolRegistry()
	registry.SetResultLimits(ResultLimits{
		MaxTokens:       100000,
		PerToolMaxBytes: map[string]int{"byte_capped_tool": 512},
	})
	registry.Register(&mockRegistryTool{
		name:   "byte_capped_tool",
		desc:   "byte capped",
		params: map[string]any{},
		result: SilentResult(largeToolPayload(50)),
	})

	result := registry.Execute(context.Background(), "byte_capped_tool", nil)
	visible := result.ContentForLLM()
	if len(visible) > 512 {
		t.Fatalf("model-visible result len = %d bytes, want <= 512", len(visible))
	}
	containsAll(t, visible, resultTruncationMarkerTag)
}

func TestToolResultLimiter_MCPToolByteCeiling(t *testing.T) {
	registry := NewToolRegistry()
	registry.SetResultLimits(ResultLimits{MaxTokens: 1_000_000})

	payload := strings.Repeat("mcp structured content line\n", 800) // ~24KB
	tool := &mockPromptMetadataTool{
		mockRegistryTool: *newMockTool("mcp_srv_query", "mcp query"),
		metadata: PromptMetadata{
			Layer: ToolPromptLayerCapability,
			Slot:  ToolPromptSlotMCP,
		},
	}
	tool.result = SilentResult(payload)
	registry.Register(tool)

	result := registry.Execute(context.Background(), "mcp_srv_query", nil)
	visible := result.ContentForLLM()
	if len(visible) > MCPResultMaxBytes {
		t.Fatalf("MCP result len = %d bytes, want <= %d", len(visible), MCPResultMaxBytes)
	}
	containsAll(t, visible, resultTruncationMarkerTag)
}

func TestToolResultLimiter_SpillFailureStillTruncates(t *testing.T) {
	registry := NewToolRegistry()
	writer := newFakeSpillWriter(t)
	writer.failWith = errors.New("disk full")
	registry.SetResultSpillWriter(writer.Write)

	registry.Register(&mockRegistryTool{
		name:   "spill_fail_tool",
		desc:   "spill fails",
		params: map[string]any{},
		result: SilentResult(largeToolPayload(3000)),
	})

	result := registry.Execute(context.Background(), "spill_fail_tool", nil)
	visible := result.ContentForLLM()
	if got := estimatedResultTokens(visible); got > DefaultResultMaxTokens {
		t.Fatalf("model-visible result is %d tokens, want <= %d", got, DefaultResultMaxTokens)
	}
	containsAll(t, visible, resultTruncationMarkerTag, "spill 保存失败")
}

func TestToolResultLimiter_PreservesErrorSemantics(t *testing.T) {
	registry := NewToolRegistry()
	sentinel := errors.New("underlying failure")
	payload := largeToolPayload(3000) + "TAIL-UNIQUE-MARKER"
	registry.Register(&mockRegistryTool{
		name:   "failing_tool",
		desc:   "fails with a huge message",
		params: map[string]any{},
		result: ErrorResult(payload).WithError(sentinel),
	})

	result := registry.Execute(context.Background(), "failing_tool", nil)
	if !result.IsError {
		t.Fatal("IsError must be preserved")
	}
	if !errors.Is(result.Err, sentinel) {
		t.Fatalf("Err = %v, want it to preserve the sentinel error", result.Err)
	}
	visible := result.ContentForLLM()
	if got := estimatedResultTokens(visible); got > DefaultResultMaxTokens {
		t.Fatalf("model-visible result is %d tokens, want <= %d", got, DefaultResultMaxTokens)
	}
	// 尾部保留对诊断（终止原因）有意义。
	containsAll(t, visible, "TAIL-UNIQUE-MARKER")
}

func TestToolResultLimiter_ReservesTokensForArtifactNote(t *testing.T) {
	registry := NewToolRegistry()
	writer := newFakeSpillWriter(t)
	registry.SetResultSpillWriter(writer.Write)

	result := SilentResult(largeToolPayload(3000))
	result.ArtifactTags = []string{"[file:/tmp/report.csv]"}
	registry.Register(&mockRegistryTool{
		name:   "artifact_tool",
		desc:   "artifact",
		params: map[string]any{},
		result: result,
	})

	got := registry.Execute(context.Background(), "artifact_tool", nil).ContentForLLM()
	if tokens := estimatedResultTokens(got); tokens > DefaultResultMaxTokens {
		t.Fatalf("model-visible result incl. artifact note is %d tokens, want <= %d",
			tokens, DefaultResultMaxTokens)
	}
	containsAll(t, got, "本地工件路径：[file:/tmp/report.csv]", resultTruncationMarkerTag)
}

func TestToolResultLimiter_IdempotentForMarkedContent(t *testing.T) {
	limiter := NewToolResultLimiter(DefaultResultLimits())
	already := "head\n" + resultTruncationMarkerTag + "：already limited]…\ntail"
	result := &ToolResult{ForLLM: already}

	limited := limiter.LimitResult(result, newMockTool("t", "t"), "t", "")
	if limited.ForLLM != already {
		t.Fatalf("already marked content must not be truncated again, got %q", limited.ForLLM)
	}
}

func TestToolRegistry_CloneInheritsResultLimits(t *testing.T) {
	registry := NewToolRegistry()
	writer := newFakeSpillWriter(t)
	registry.SetResultSpillWriter(writer.Write)
	registry.SetResultLimits(ResultLimits{MaxTokens: 300})
	registry.Register(&mockRegistryTool{
		name:   "bulk_tool",
		desc:   "huge",
		params: map[string]any{},
		result: SilentResult(largeToolPayload(3000)),
	})

	clone := registry.Clone()
	if got := clone.ResultLimits().MaxTokens; got != 300 {
		t.Fatalf("clone MaxTokens = %d, want 300", got)
	}
	result := clone.Execute(context.Background(), "bulk_tool", nil)
	visible := result.ContentForLLM()
	if got := estimatedResultTokens(visible); got > 300 {
		t.Fatalf("clone result is %d tokens, want <= 300", got)
	}
	if !strings.Contains(visible, writer.lastPath) {
		t.Fatalf("clone should inherit spill writer, got %q", visible)
	}
}

func TestToolResultLimiter_ConcurrentConfigureAndLimit(t *testing.T) {
	limiter := NewToolResultLimiter(DefaultResultLimits())
	tool := newMockTool("race_tool", "race")
	payload := largeToolPayload(200)

	const maxConfiguredTokens = 170 // SetLimits 中配置过的最大值

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			limiter.SetLimits(ResultLimits{MaxTokens: 100 + i*10})
			result := limiter.LimitResult(SilentResult(payload), tool, "race_tool", "session")
			if tokens := estimatedResultTokens(result.ContentForLLM()); tokens > maxConfiguredTokens {
				t.Errorf("concurrent result is %d tokens, want <= %d", tokens, maxConfiguredTokens)
			}
		}(i)
	}
	wg.Wait()

	if got := limiter.Limits().MaxTokens; got < 100 || got > maxConfiguredTokens {
		t.Fatalf("final MaxTokens = %d, want within configured range", got)
	}
}

func TestToolResultLimiter_SetLimitsKeepsInjectedSpillWriter(t *testing.T) {
	registry := NewToolRegistry()
	writer := newFakeSpillWriter(t)
	// 与配置接线的顺序无关：先注入 spill，再应用配置也不能丢掉 writer。
	registry.SetResultSpillWriter(writer.Write)
	registry.SetResultLimits(ResultLimits{MaxTokens: 200})
	registry.Register(&mockRegistryTool{
		name:   "ordered_tool",
		desc:   "order independent",
		params: map[string]any{},
		result: SilentResult(largeToolPayload(3000)),
	})

	visible := registry.Execute(context.Background(), "ordered_tool", nil).ContentForLLM()
	if writer.writes != 1 {
		t.Fatalf("spill writer writes = %d, want 1 after SetResultLimits", writer.writes)
	}
	if !strings.Contains(visible, writer.lastPath) {
		t.Fatalf("spill locator lost after SetResultLimits: %q", visible)
	}
	if got := estimatedResultTokens(visible); got > 200 {
		t.Fatalf("model-visible result is %d tokens, want <= 200", got)
	}
}
