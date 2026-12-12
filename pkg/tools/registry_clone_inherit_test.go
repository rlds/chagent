// Chagent - 超轻量级个人 AI agent
//
// T-CONC-03：ToolRegistry.Clone 必须继承父级的结果限长策略（含 spill）、
// allowlist 与 executeTimeout，同时保持独立配置——父级之后的调整不得影响
// 已派生的子代理注册表。

package tools

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// cloneInheritSlowTool 用于验证 executeTimeout 的继承与隔离。
type cloneInheritSlowTool struct {
	delay time.Duration
}

func (t *cloneInheritSlowTool) Name() string        { return "slow_tool" }
func (t *cloneInheritSlowTool) Description() string { return "slow tool for clone inheritance tests" }
func (t *cloneInheritSlowTool) Parameters() map[string]any {
	return map[string]any{"type": "object"}
}
func (t *cloneInheritSlowTool) Execute(ctx context.Context, _ map[string]any) *ToolResult {
	select {
	case <-time.After(t.delay):
		return SilentResult("done")
	case <-ctx.Done():
		return ErrorResult("slow tool canceled").WithError(ctx.Err())
	}
}

func TestToolRegistry_CloneInheritsResultLimitsSpillAllowlistTimeout(t *testing.T) {
	parent := NewToolRegistry()
	parent.SetAllowlist([]string{"big_tool", "slow_tool"})
	parent.SetExecuteTimeout(1200 * time.Millisecond)

	big := newMockTool("big_tool", "large output")
	bigPayload := strings.Repeat("this is a long tool result line\n", 8000)
	big.result = SilentResult(bigPayload)
	parent.Register(big)
	parent.Register(&cloneInheritSlowTool{delay: 60 * time.Millisecond})

	var spillMu sync.Mutex
	var spilledContent, spilledLabel, spilledSession string
	parent.SetResultSpillWriter(func(sessionKey, label, content string) (string, error) {
		spillMu.Lock()
		defer spillMu.Unlock()
		spilledContent = content
		spilledLabel = label
		spilledSession = sessionKey
		return "/tmp/spill/conc-clone.txt", nil
	})
	parent.SetResultLimits(ResultLimits{
		MaxTokens:        60,
		PerToolMaxTokens: map[string]int{"big_tool": 80},
	})

	clone := parent.Clone()

	// 1) 结果限长策略深拷贝（含 spill writer）。
	parentLimits := parent.ResultLimits()
	cloneLimits := clone.ResultLimits()
	if cloneLimits.MaxTokens != parentLimits.MaxTokens {
		t.Fatalf("clone MaxTokens = %d, want %d", cloneLimits.MaxTokens, parentLimits.MaxTokens)
	}
	if cloneLimits.PerToolMaxTokens["big_tool"] != 80 {
		t.Fatalf("clone PerToolMaxTokens[big_tool] = %d, want 80", cloneLimits.PerToolMaxTokens["big_tool"])
	}
	if cloneLimits.Spill == nil {
		t.Fatal("clone must inherit the spill writer")
	}

	// 2) 执行超长结果：clone 的限长 + spill 生效，且 writer 收到完整内容。
	execCtx := WithToolSessionContext(context.Background(), "agent-main", "clone-session", nil)
	result := clone.Execute(execCtx, "big_tool", nil)
	if result == nil {
		t.Fatal("clone Execute returned nil result")
	}
	if !strings.Contains(result.ForLLM, "工具结果已截断") {
		t.Fatalf("clone result was not truncated: %q", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "/tmp/spill/conc-clone.txt") {
		t.Fatalf("clone result missing spill locator: %q", result.ForLLM)
	}
	spillMu.Lock()
	gotContent, gotLabel, gotSession := spilledContent, spilledLabel, spilledSession
	spillMu.Unlock()
	if gotContent != bigPayload {
		t.Fatalf("spill writer received %d bytes, want full %d bytes", len(gotContent), len(bigPayload))
	}
	if gotLabel != "tool-result-big_tool" {
		t.Fatalf("spill label = %q, want tool-result-big_tool", gotLabel)
	}
	if gotSession != "clone-session" {
		t.Fatalf("spill session key = %q, want clone-session", gotSession)
	}

	// 3) executeTimeout 继承并生效：clone 仍为 1200ms（父级后来改成 10ms）。
	if got := clone.ExecuteTimeout(); got != 1200*time.Millisecond {
		t.Fatalf("clone ExecuteTimeout() = %v, want 1.2s", got)
	}
	if got := clone.Execute(context.Background(), "slow_tool", nil); got.IsError || got.ForLLM != "done" {
		t.Fatalf("clone slow tool should complete inside inherited 1.2s timeout: %+v", got)
	}
	// 父级之后把超时改成 10ms：clone 仍持有自己的 1200ms（60ms 调用成功），
	// 而父级自己的 10ms 会立即超时——证明超时值被复制而非共享。
	parent.SetExecuteTimeout(10 * time.Millisecond)
	if got := clone.Execute(context.Background(), "slow_tool", nil); got.IsError || got.ForLLM != "done" {
		t.Fatalf("clone did not keep its own executeTimeout: %+v", got)
	}
	if got := parent.Execute(context.Background(), "slow_tool", nil); !strings.Contains(got.ForLLM, "超时") {
		t.Fatalf("parent executeTimeout update did not take effect: %q", got.ForLLM)
	}

	// 4) allowlist 继承（深拷贝）；clone 上注册被禁止的工具会被拒绝。
	clone.Register(newMockTool("blocked_tool", "must not register"))
	if _, ok := clone.Get("blocked_tool"); ok {
		t.Fatal("clone allowlist was not inherited: blocked_tool got registered")
	}
	clone.Register(newMockTool("big_tool", "overwrite allowed tool"))
	if _, ok := clone.Get("big_tool"); !ok {
		t.Fatal("allowed tool overwrite should succeed on clone")
	}

	// 5) 独立性：父级之后调整上限不影响已派生的 clone；clone 清空 allowlist
	//    也不得改变父级的 allowlist。
	parent.SetResultLimits(ResultLimits{MaxTokens: 100000})
	if got := clone.ResultLimits().MaxTokens; got != 60 {
		t.Fatalf("clone limits changed after parent update: %d, want 60", got)
	}
	clone.SetAllowlist(nil)
	clone.Register(newMockTool("clone_only_tool", "clone only"))
	if _, ok := clone.Get("clone_only_tool"); !ok {
		t.Fatal("clone with cleared allowlist should accept new tools")
	}
	parent.Register(newMockTool("blocked_tool", "must not register on parent"))
	if _, ok := parent.Get("blocked_tool"); ok {
		t.Fatal("parent allowlist changed after clone SetAllowlist(nil)")
	}
	if _, ok := parent.Get("clone_only_tool"); ok {
		t.Fatal("clone registration leaked into parent registry")
	}
}
