package agent

import (
	"strings"
	"testing"
)

func TestKnowledgePolicyInjectedForResourceTools(t *testing.T) {
	cb := newPolicyTestBuilder(t)
	prompt := renderPromptPartsLegacy(cb.buildSystemPromptParts(systemPromptBuildOptions{
		IncludeToolUseRule: true,
		AllowedTools:       []string{"read_file", "mcp_chess-knowledge_knowledge_search", "mcp_chess-strategy_strategy_submit"},
	}))
	// 参数与档位说明须与 Server MCP 工具 schema 一致
	assertPromptContains(t, prompt,
		"## 知识与策略",
		"*_search 检索、*_get 读全文、*_submit 提交",
		"can_write=true",
		"用 group 指定自定义分组名",
		"不存在则自动创建",
		"CONFLICT",
		"change_log",
		"pending_review",
		"0.9 已验证",
		"20 紧急",
		"trigger 必填",
	)
}

func TestKnowledgePolicyNotInjectedForNormalTools(t *testing.T) {
	cb := newPolicyTestBuilder(t)
	prompt := renderPromptPartsLegacy(cb.buildSystemPromptParts(systemPromptBuildOptions{
		IncludeToolUseRule: true,
		AllowedTools:       []string{"read_file", "write_file", "exec"},
	}))
	if strings.Contains(prompt, "## 知识与策略") {
		t.Fatalf("普通工具不应注入知识与策略提示词:\n%s", prompt)
	}
}

func TestKnowledgePolicyNotInjectedWithoutToolUseRule(t *testing.T) {
	if got := knowledgePolicyPrompt([]string{"knowledge_search"}, false); got != "" {
		t.Fatalf("未启用工具使用规则时不应返回提示词: %q", got)
	}
	if got := knowledgePolicyPrompt([]string{"strategy_search"}, true); !strings.Contains(got, "## 知识与策略") {
		t.Fatalf("策略工具应触发提示词")
	}
}
