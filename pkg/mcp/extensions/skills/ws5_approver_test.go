package skills

import (
	"context"
	"testing"

	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

// TestApprovalIdentityFromToolContext 验证 WS5 审批需要的会话身份来自工具执行
// 上下文（agent 工具管线注入的 channel/chatID/agentID/sessionKey），并允许
// ApprovalRequest 显式字段覆盖。
func TestApprovalIdentityFromToolContext(t *testing.T) {
	ctx := toolshared.WithToolInboundContext(context.Background(), "pico", "chat-1", "msg-1", "")
	ctx = toolshared.WithToolSessionContext(ctx, "agent-1", "session-1", nil)

	identity := approvalIdentity(ctx, ApprovalRequest{Caller: "/workspace/a"})
	if identity.agentID != "agent-1" || identity.sessionKey != "session-1" ||
		identity.channel != "pico" || identity.chatID != "chat-1" {
		t.Fatalf("工具上下文身份提取失败: %#v", identity)
	}
	if identity.workspace != "/workspace/a" {
		t.Fatalf("workspace 应来自 ApprovalRequest.Caller，实际 %q", identity.workspace)
	}

	explicit := approvalIdentity(context.Background(), ApprovalRequest{
		AgentID:    "agent-x",
		SessionKey: "session-x",
		Channel:    "channel-x",
		ChatID:     "chat-x",
		Caller:     "/ws/x",
	})
	if explicit.agentID != "agent-x" || explicit.sessionKey != "session-x" ||
		explicit.channel != "channel-x" || explicit.chatID != "chat-x" {
		t.Fatalf("显式身份应优先: %#v", explicit)
	}
}

// TestSkillNameWithoutServer 验证审批展示用的技能短名计算。
func TestSkillNameWithoutServer(t *testing.T) {
	cases := map[string]string{
		"chess-team:fixture-skill": "fixture-skill",
		"fixture-skill":            "fixture-skill",
		"  server:skill  ":         "skill",
	}
	for input, want := range cases {
		if got := skillNameWithoutServer(input); got != want {
			t.Fatalf("skillNameWithoutServer(%q) = %q, want %q", input, got, want)
		}
	}
}

// TestAccessApproverWithoutEngineFailsClosed 验证未装配访问控制引擎时失败关闭。
func TestAccessApproverWithoutEngineFailsClosed(t *testing.T) {
	approver := NewApproverWithEngine(nil)
	outcome, err := approver.Approve(context.Background(), ApprovalRequest{
		Server: "chess-team",
		Name:   "chess-team:skill",
		URI:    "skill://skill/SKILL.md",
	})
	if err == nil || outcome.Allowed {
		t.Fatalf("引擎未初始化时必须失败关闭: outcome=%#v err=%v", outcome, err)
	}
}
