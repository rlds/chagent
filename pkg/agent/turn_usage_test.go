package agent

import (
	"context"
	"testing"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/providers"
)

// usageScriptProvider 按调用顺序返回预置响应（含不同 usage），用于验证累计。
type usageScriptProvider struct {
	calls     int
	responses []*providers.LLMResponse
}

func (p *usageScriptProvider) Chat(
	_ context.Context,
	_ []providers.Message,
	_ []providers.ToolDefinition,
	_ string,
	_ map[string]any,
) (*providers.LLMResponse, error) {
	if p.calls >= len(p.responses) {
		return p.responses[len(p.responses)-1], nil
	}
	resp := p.responses[p.calls]
	p.calls++
	return resp, nil
}

func (p *usageScriptProvider) GetDefaultModel() string { return "usage-model" }

// TestTurnUsageAccumulatesToolIterations 多轮工具迭代的 usage 必须累加后上报，
// 而不是只统计最后一次 LLM 调用。
func TestTurnUsageAccumulatesToolIterations(t *testing.T) {
	cfg := &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:         t.TempDir(),
				ModelName:         "test-model",
				MaxTokens:         4096,
				MaxToolIterations: 5,
			},
		},
	}
	provider := &usageScriptProvider{responses: []*providers.LLMResponse{
		{
			ToolCalls: []providers.ToolCall{{
				ID:       "call-1",
				Type:     "function",
				Function: &providers.FunctionCall{Name: "tool_limit_test_tool", Arguments: "{}"},
			}},
			Usage: &providers.UsageInfo{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
		},
		{
			Content: "final answer",
			Usage:   &providers.UsageInfo{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
		},
	}}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), provider)
	agent := al.GetRegistry().GetDefaultAgent()
	if agent == nil {
		t.Fatal("expected default agent")
	}
	agent.Tools.Register(&toolLimitTestTool{})

	got, _, usage, err := al.runAgentLoop(context.Background(), agent, processOptions{
		SessionKey:           "usage-session",
		Channel:              "telegram",
		ChatID:               "usage-chat",
		UserMessage:          "run tool then answer",
		DefaultResponse:      defaultResponse,
		SendResponse:         false,
		SuppressToolFeedback: true,
		NoHistory:            true,
	})
	if err != nil {
		t.Fatalf("runAgentLoop() error = %v", err)
	}
	if got != "final answer" {
		t.Fatalf("response = %q, want final answer", got)
	}
	if usage == nil {
		t.Fatal("usage = nil, 期望累计用量")
	}
	if usage.PromptTokens != 30 || usage.CompletionTokens != 15 || usage.TotalTokens != 45 {
		t.Fatalf("累计 usage = %+v, want prompt=30 completion=15 total=45", usage)
	}
}
