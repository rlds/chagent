package tokenizer

import (
	"testing"

	"github.com/rlds/chagent/pkg/providers"
)

// 审计补充（CHA 2026-12）：pkg/tokenizer 此前没有任何测试，而它直接决定
// 上下文预算、压缩与历史裁剪的触发时机。
func TestAuditEstimateMessageTokens_CJKCostsMoreThanASCII(t *testing.T) {
	ascii := providers.Message{Role: "user", Content: "abcdefghijklmnopqrst"}
	cjk := providers.Message{Role: "user", Content: "一二三四五六七八九十一二三四五六七八九十"}

	asciiTokens := EstimateMessageTokens(ascii)
	cjkTokens := EstimateMessageTokens(cjk)

	if asciiTokens <= 0 || cjkTokens <= 0 {
		t.Fatalf("估算必须为正数，得到 ascii=%d cjk=%d", asciiTokens, cjkTokens)
	}
	if cjkTokens <= asciiTokens {
		t.Fatalf("同字符数的中文估算应高于 ASCII：cjk=%d ascii=%d", cjkTokens, asciiTokens)
	}
}

func TestAuditEstimateMessageTokens_MediaAddsFixedBudget(t *testing.T) {
	plain := providers.Message{Role: "user", Content: "hi"}
	withMedia := providers.Message{Role: "user", Content: "hi", Media: []string{"a.png", "b.png"}}

	delta := EstimateMessageTokens(withMedia) - EstimateMessageTokens(plain)
	// 每个媒体条目固定按 256 token 估算（见 estimator.go 的 mediaTokensPerItem）。
	if delta != 2*256 {
		t.Fatalf("两个媒体条目的增量应为 512，实际 %d", delta)
	}
}

func TestAuditEstimateMessageTokens_SystemPartsDoNotDoubleCount(t *testing.T) {
	blockText := "system block"
	contentOnly := providers.Message{Role: "system", Content: blockText}
	partsOnly := providers.Message{
		Role:        "system",
		SystemParts: []providers.ContentBlock{{Text: blockText}},
	}

	contentTokens := EstimateMessageTokens(contentOnly)
	partsTokens := EstimateMessageTokens(partsOnly)
	// 结构化 system_parts 是 Content 的替代表示，允许有分块 JSON 开销，
	// 但绝不应把同一份文本叠加计算成两倍以上。
	if partsTokens > contentTokens*2 {
		t.Fatalf("SystemParts 疑似重复计数：content=%d parts=%d", contentTokens, partsTokens)
	}
}

func TestAuditEstimateToolDefsTokens_Empty(t *testing.T) {
	if got := EstimateToolDefsTokens(nil); got != 0 {
		t.Fatalf("空工具定义应估算为 0，实际 %d", got)
	}
	if got := EstimateToolDefsTokens([]providers.ToolDefinition{}); got != 0 {
		t.Fatalf("空 slice 应估算为 0，实际 %d", got)
	}
}

func TestAuditEstimateToolDefsTokens_CountsParameters(t *testing.T) {
	small := []providers.ToolDefinition{{
		Type: "function",
		Function: providers.ToolFunctionDefinition{
			Name:        "read_file",
			Description: "read",
			Parameters:  map[string]any{"type": "object"},
		},
	}}
	larger := []providers.ToolDefinition{{
		Type: "function",
		Function: providers.ToolFunctionDefinition{
			Name:        "read_file",
			Description: "read",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "文件路径"},
				},
			},
		},
	}}

	if got := EstimateToolDefsTokens(small); got <= 0 {
		t.Fatalf("非空工具定义应估算为正数，实际 %d", got)
	}
	if EstimateToolDefsTokens(larger) <= EstimateToolDefsTokens(small) {
		t.Fatalf("参数更多的工具定义应估算更高")
	}
}

func TestAuditCJKRuneCount_CoversPunctuationKanaHangul(t *testing.T) {
	// 全角标点、假名、谚文都应计入 CJK。
	s := "，。！？あア한"
	if got := CJKRuneCount(s); got != 7 {
		t.Fatalf("CJKRuneCount(%q) = %d，期望 7", s, got)
	}
	if got := CJKRuneCount("abc 123"); got != 0 {
		t.Fatalf("纯 ASCII 的 CJK 计数应为 0，实际 %d", got)
	}
}