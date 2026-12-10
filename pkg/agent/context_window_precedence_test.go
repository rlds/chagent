package agent

import (
	"testing"

	"github.com/rlds/chagent/pkg/config"
)

func newContextWindowTestAgent(t *testing.T, defaults config.AgentDefaults, models []*config.ModelConfig) *AgentInstance {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults = defaults
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.ModelList = config.SecureModelList(models)
	agent := NewAgentInstance(nil, &cfg.Agents.Defaults, cfg, &mockProvider{})
	t.Cleanup(func() { _ = agent.Close() })
	return agent
}

// TestContextWindowConfigPrecedence 锁定配置优先级：
// model_list 显式值 > agents.defaults 显式值 > 内置模型能力。
func TestContextWindowConfigPrecedence(t *testing.T) {
	t.Run("known capability used when no explicit config", func(t *testing.T) {
		agent := newContextWindowTestAgent(t, config.AgentDefaults{
			ModelName: "deepseek-v4.1-flash",
		}, nil)
		if agent.ContextWindow != 1048576 {
			t.Fatalf("ContextWindow = %d, want capability 1048576", agent.ContextWindow)
		}
		if agent.MaxTokens != 393216 {
			t.Fatalf("MaxTokens = %d, want capability 393216", agent.MaxTokens)
		}
	})

	t.Run("explicit defaults override known capability", func(t *testing.T) {
		agent := newContextWindowTestAgent(t, config.AgentDefaults{
			ModelName:     "deepseek-v4.1-flash",
			ContextWindow: 12000,
			MaxTokens:     2048,
		}, nil)
		if agent.ContextWindow != 12000 {
			t.Fatalf("ContextWindow = %d, want explicit 12000", agent.ContextWindow)
		}
		if agent.MaxTokens != 2048 {
			t.Fatalf("MaxTokens = %d, want explicit 2048", agent.MaxTokens)
		}
	})

	t.Run("model_list explicit override wins", func(t *testing.T) {
		agent := newContextWindowTestAgent(t, config.AgentDefaults{
			ModelName:     "deepseek-v4.1-flash",
			ContextWindow: 12000,
			MaxTokens:     2048,
		}, []*config.ModelConfig{{
			ModelName:     "deepseek-v4.1-flash",
			Model:         "deepseek-v4.1-flash",
			Provider:      "openai",
			ContextWindow: 8000,
			MaxTokens:     1024,
		}})
		if agent.ContextWindow != 8000 {
			t.Fatalf("ContextWindow = %d, want model_list 8000", agent.ContextWindow)
		}
		if agent.MaxTokens != 1024 {
			t.Fatalf("MaxTokens = %d, want model_list 1024", agent.MaxTokens)
		}
	})
}
