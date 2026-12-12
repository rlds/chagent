package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/providers"
)

// blockingLLMProvider 模拟一直不返回的模型请求，用于验证整回合 wall-clock 上限。
type blockingLLMProvider struct{}

func (p *blockingLLMProvider) Chat(
	ctx context.Context,
	_ []providers.Message,
	_ []providers.ToolDefinition,
	_ string,
	_ map[string]any,
) (*providers.LLMResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (p *blockingLLMProvider) GetDefaultModel() string { return "blocking-model" }

func TestTurnWallClockTimeoutAbortsTurn(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Agents.Defaults.ModelName = "test-model"
	cfg.Agents.Defaults.TurnTimeoutSecs = 1

	al := NewAgentLoop(cfg, bus.NewMessageBus(), &blockingLLMProvider{})
	defer al.Close()

	start := time.Now()
	_, _, _, err := al.processMessage(context.Background(), bus.InboundMessage{
		Channel:    "telegram",
		ChatID:     "chat-timeout",
		SessionKey: "turn-timeout-session",
		SenderID:   "user",
		Content:    "会一直阻塞的消息",
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("整回合超时应返回错误")
	}
	if !strings.Contains(err.Error(), "wall-clock") {
		t.Fatalf("超时错误 = %v, want 含 wall-clock 提示", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("超时中止耗时 %s，未按配置的 1s 上限及时返回", elapsed)
	}
}

func TestTurnWallClockDisabledByDefault(t *testing.T) {
	if got := config.DefaultConfig().Agents.Defaults.TurnTimeoutSecs; got != 0 {
		t.Fatalf("默认 turn_timeout_secs = %d, want 0（不限制）", got)
	}
}
