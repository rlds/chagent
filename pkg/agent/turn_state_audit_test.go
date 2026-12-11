package agent

import (
	"testing"

	"github.com/rlds/chagent/pkg/providers"
)

// 审计补充（CHA 2026-12）：回合恢复/历史切分是纯状态转移函数，此前无独立测试。
// 这些函数决定哪些消息被视为“本回合已持久化”，一旦判断错误会重复发送或丢失上下文。

func auditMsg(role, content string) providers.Message {
	return providers.Message{Role: role, Content: content}
}

func TestAuditMatchingTurnMessageTail_IgnoresPromptMetadata(t *testing.T) {
	history := []providers.Message{
		auditMsg("user", "hi"),
		{
			Role:         "assistant",
			Content:      "hello",
			PromptLayer:  "kernel",
			PromptSlot:   "identity",
			PromptSource: "builtin",
		},
	}
	persisted := []providers.Message{
		auditMsg("user", "hi"),
		auditMsg("assistant", "hello"),
	}

	if got := matchingTurnMessageTail(history, persisted); got != 2 {
		t.Fatalf("matchingTurnMessageTail = %d，期望 2（Prompt 元数据应被忽略）", got)
	}
}

func TestAuditSplitHistoryForActiveTurn_SeparatesStableAndProtected(t *testing.T) {
	history := []providers.Message{
		auditMsg("user", "old"),
		auditMsg("user", "hi"),
		auditMsg("assistant", "hello"),
	}
	persisted := []providers.Message{
		auditMsg("user", "hi"),
		auditMsg("assistant", "hello"),
	}

	stable, protected := splitHistoryForActiveTurn(history, persisted)
	if len(stable) != 1 || stable[0].Content != "old" {
		t.Fatalf("stable 部分应为 [old]，实际 %+v", stable)
	}
	if len(protected) != 2 || protected[0].Content != "hi" || protected[1].Content != "hello" {
		t.Fatalf("protected 部分应为 [hi hello]，实际 %+v", protected)
	}
}

func TestAuditSplitHistoryForActiveTurn_NoOverlapProtectsNothing(t *testing.T) {
	history := []providers.Message{auditMsg("user", "a")}
	persisted := []providers.Message{auditMsg("user", "b")}

	stable, protected := splitHistoryForActiveTurn(history, persisted)
	if len(stable) != 1 || len(protected) != 0 {
		t.Fatalf("无重叠时应全部视为 stable，实际 stable=%d protected=%d", len(stable), len(protected))
	}
}

func TestAuditMessageSlicesEquivalent_TopLevelToolCallFieldsIgnored(t *testing.T) {
	a := providers.Message{
		Role: "assistant",
		ToolCalls: []providers.ToolCall{{
			ID:        "call-1",
			Type:      "function",
			Name:      "read_file",
			Arguments: map[string]any{"path": "a.txt"},
			Function:  &providers.FunctionCall{Name: "read_file", Arguments: `{"path":"a.txt"}`},
		}},
	}
	b := providers.Message{
		Role: "assistant",
		ToolCalls: []providers.ToolCall{{
			ID:       "call-1",
			Type:     "function",
			Function: &providers.FunctionCall{Name: "read_file", Arguments: `{"path":"a.txt"}`},
		}},
	}

	// normalizeMessageForComparison 会把顶层 Name/Arguments 清空，
	// 因此仅顶层字段不同不算消息差异（防止持久化格式差异误判为新消息）。
	if !messagesEquivalent(a, b) {
		t.Fatalf("顶层的 Name/Arguments 应不参与消息等价比较")
	}
}

func TestAuditNormalizeMessageForComparison_NilSlicesNormalized(t *testing.T) {
	withNil := providers.Message{Role: "tool", Content: "x"}
	withEmpty := providers.Message{Role: "tool", Content: "x", Media: []string{}, ToolCalls: []providers.ToolCall{}}

	if !messagesEquivalent(withNil, withEmpty) {
		t.Fatalf("nil 与空 slice 应被归一化后视为等价")
	}
}
