package messageutil

import (
	"testing"

	"github.com/rlds/chagent/pkg/providers/protocoltypes"
)

// 审计补充（CHA 2026-12）：该包此前没有任何测试，却被历史清洗链路依赖。
func TestAuditIsTransientAssistantThoughtMessage(t *testing.T) {
	cases := []struct {
		name string
		msg  protocoltypes.Message
		want bool
	}{
		{
			name: "仅推理内容的 assistant 属于瞬时消息",
			msg:  protocoltypes.Message{Role: "assistant", ReasoningContent: "思考中"},
			want: true,
		},
		{
			name: "带内容的 assistant 不是瞬时消息",
			msg:  protocoltypes.Message{Role: "assistant", Content: "答案", ReasoningContent: "思考"},
			want: false,
		},
		{
			name: "带工具调用的 assistant 不是瞬时消息",
			msg: protocoltypes.Message{
				Role:             "assistant",
				ReasoningContent: "思考",
				ToolCalls:        []protocoltypes.ToolCall{{ID: "c1"}},
			},
			want: false,
		},
		{
			name: "带 tool_call_id 的 tool 消息不是瞬时消息",
			msg:  protocoltypes.Message{Role: "tool", ReasoningContent: "x", ToolCallID: "c1"},
			want: false,
		},
		{
			name: "空 assistant 不是瞬时消息（没有推理内容）",
			msg:  protocoltypes.Message{Role: "assistant"},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTransientAssistantThoughtMessage(tc.msg); got != tc.want {
				t.Fatalf("IsTransientAssistantThoughtMessage() = %v，期望 %v", got, tc.want)
			}
		})
	}
}

func TestAuditFilterInvalidHistoryMessages(t *testing.T) {
	history := []protocoltypes.Message{
		{Role: "user", Content: "问题"},
		{Role: "assistant", ReasoningContent: "悬空思考"},
		{Role: "assistant", Content: "回答"},
	}

	filtered := FilterInvalidHistoryMessages(history)
	if len(filtered) != 2 {
		t.Fatalf("过滤后应保留 2 条，实际 %d：%+v", len(filtered), filtered)
	}
	if filtered[0].Content != "问题" || filtered[1].Content != "回答" {
		t.Fatalf("过滤结果顺序或内容异常：%+v", filtered)
	}
}

func TestAuditFilterInvalidHistoryMessages_EmptyReturnsNonNil(t *testing.T) {
	got := FilterInvalidHistoryMessages(nil)
	if got == nil {
		t.Fatalf("nil 历史应返回空切片而非 nil，避免调用方追加时出现 nil 语义混淆")
	}
	if len(got) != 0 {
		t.Fatalf("空历史过滤后仍应为空，实际 %d", len(got))
	}
}