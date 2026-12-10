package agent

import (
	"testing"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
)

// TestUnifiedDelegationRegistration locks the merged delegation surface:
// subagent is the only entry; spawn/spawn_status/delegate must no longer be
// registered even when their legacy switches are explicitly enabled; the DSH
// control plane stays available on the shared SubagentManager.
func TestUnifiedDelegationRegistration(t *testing.T) {
	cfg := testCfg([]config.AgentConfig{
		{ID: "main", Default: true, Workspace: t.TempDir()},
	})
	cfg.Tools.Subagent.Enabled = true
	// 旧开关即使显式启用，也不得再注册已删除的工具。
	cfg.Tools.Spawn.Enabled = true
	cfg.Tools.SpawnStatus.Enabled = true

	al := NewAgentLoop(cfg, bus.NewMessageBus(), &mockRegistryProvider{})
	defer al.Close()

	agent := al.GetRegistry().GetDefaultAgent()
	if agent == nil {
		t.Fatal("default agent should exist")
	}

	if _, ok := agent.Tools.Get("subagent"); !ok {
		t.Fatal("unified subagent tool should be registered when subagent is enabled")
	}
	for _, removed := range []string{"spawn", "spawn_status", "delegate"} {
		if _, ok := agent.Tools.Get(removed); ok {
			t.Errorf("legacy tool %q should no longer be registered", removed)
		}
	}
	for _, control := range []string{"list_agents", "wait_agent", "interrupt_agent"} {
		if _, ok := agent.Tools.Get(control); !ok {
			t.Errorf("control-plane tool %q should be registered with subagent", control)
		}
	}
}

// TestUnifiedDelegationRegistrationRequiresSubagentSwitch verifies the legacy
// spawn/spawn_status switches no longer register any delegation tool on their
// own: registration is decided solely by the subagent switch.
func TestUnifiedDelegationRegistrationRequiresSubagentSwitch(t *testing.T) {
	cfg := testCfg([]config.AgentConfig{
		{ID: "main", Default: true, Workspace: t.TempDir()},
	})
	cfg.Tools.Spawn.Enabled = true
	cfg.Tools.SpawnStatus.Enabled = true

	al := NewAgentLoop(cfg, bus.NewMessageBus(), &mockRegistryProvider{})
	defer al.Close()

	agent := al.GetRegistry().GetDefaultAgent()
	if agent == nil {
		t.Fatal("default agent should exist")
	}

	for _, name := range []string{
		"subagent", "spawn", "spawn_status", "delegate",
		"list_agents", "wait_agent", "interrupt_agent",
	} {
		if _, ok := agent.Tools.Get(name); ok {
			t.Errorf("tool %q should not be registered without the subagent switch", name)
		}
	}
}

// TestUnifiedDelegationRegistration_MultiAgentNoAutoDelegate verifies delegate
// is no longer auto-registered in multi-agent setups; cross-agent delegation is
// covered by subagent{agent_id} instead.
func TestUnifiedDelegationRegistration_MultiAgentNoAutoDelegate(t *testing.T) {
	cfg := testCfg([]config.AgentConfig{
		{ID: "alpha", Default: true, Workspace: t.TempDir()},
		{ID: "beta", Workspace: t.TempDir()},
	})
	cfg.Tools.Subagent.Enabled = true

	al := NewAgentLoop(cfg, bus.NewMessageBus(), &mockRegistryProvider{})
	defer al.Close()

	for _, id := range []string{"alpha", "beta"} {
		agent, ok := al.GetRegistry().GetAgent(id)
		if !ok || agent == nil {
			t.Fatalf("agent %q not found", id)
		}
		if _, ok := agent.Tools.Get("subagent"); !ok {
			t.Errorf("agent %q should have the unified subagent tool", id)
		}
		if _, ok := agent.Tools.Get("delegate"); ok {
			t.Errorf("agent %q should not auto-register delegate in multi-agent setup", id)
		}
	}
}
