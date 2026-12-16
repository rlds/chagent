package skills

// T31-033 端到端集成测试：真实 go-sdk Skills 服务端 + 真实 chagent Skills
// 客户端 + 真实 pkg/access.Engine/Broker/LeaseStore（仅审批通道用进程内
// responder 扮演 Server 审批中心），验证 require_approval=true 时：
//   - 审批放行 → 校验签名租约 → 技能正文进入上下文，审计带 approval/lease ID；
//   - 审批超时 → 失败关闭，技能正文不加载；
//   - 工具上下文身份（channel/chatID/agentID/sessionKey）进入审批请求与路由。

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/config"
	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

var ws5TestLeaseKey = bytes.Repeat([]byte{0x7b}, 32)

// skillsWS5Responder 扮演 Server 审批中心（真实 access.decision 帧 + HMAC 租约）。
type skillsWS5Responder struct {
	engine *access.Engine
	drop   bool
}

func (r *skillsWS5Responder) SendAccessFrame(
	ctx context.Context,
	channel, chatID string,
	frame access.Frame,
) error {
	if r.drop || frame.Type != access.FrameAccessRequest {
		return nil
	}
	var payload access.AccessRequestPayload
	if err := frame.DecodePayload(&payload); err != nil {
		return err
	}
	lease := access.Lease{
		ID:         "lease-" + payload.RequestID,
		RequestID:  payload.RequestID,
		AgentID:    payload.AgentID,
		SessionKey: payload.SessionKey,
		TurnID:     payload.TurnID,
		Resource:   payload.Resource,
		Ops:        append([]access.Op(nil), payload.Ops...),
		Scope:      access.LeaseScopeOnce,
		MaxUses:    1,
		ExpiresAt:  time.Now().Add(time.Minute),
		ArgsDigest: payload.ArgsDigest,
		IssuedBy:   "tester",
		Revision:   r.engine.Leases().Revision(),
	}
	signature, err := access.SignLease(&lease, ws5TestLeaseKey)
	if err != nil {
		return err
	}
	lease.Signature = signature
	decision, err := access.NewAccessDecisionFrame(access.AccessDecisionPayload{
		RequestID: payload.RequestID,
		Decision:  "approve",
		Scope:     access.LeaseScopeOnce,
		Lease:     &lease,
	})
	if err != nil {
		return err
	}
	decision.SessionID = chatID
	r.engine.HandleFrame(ctx, decision)
	return nil
}

func newWS5TestEngine(t *testing.T, responder *skillsWS5Responder) *access.Engine {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Security = config.SecurityConfig{
		AccessControl: config.AccessControlConfig{Mode: string(access.ModeEnforce)},
		Approval: config.ApprovalConfig{
			Mode:           config.ApprovalModeServer,
			LeaseKey:       base64.StdEncoding.EncodeToString(ws5TestLeaseKey),
			TimeoutSeconds: 1,
		},
		Revision: 7,
	}
	engine, err := access.FromConfig(cfg, access.Dependencies{
		Router:    responder,
		Workspace: cfg.Agents.Defaults.Workspace,
	})
	if err != nil {
		t.Fatalf("access.FromConfig() error = %v", err)
	}
	responder.engine = engine
	t.Cleanup(func() {
		_ = engine.Close()
		access.SetProcessEngine(nil)
	})
	return engine
}

func skillsApprovalToolContext() context.Context {
	ctx := toolshared.WithToolInboundContext(context.Background(), "pico", "chat-1", "msg-1", "")
	return toolshared.WithToolSessionContext(ctx, "agent-1", "session-1", nil)
}

// TestLoadSkillWithWS5ApprovalAllow 覆盖审批放行全链路。
func TestLoadSkillWithWS5ApprovalAllow(t *testing.T) {
	entry, files := newTestSkill("ws5-skill", "WS5 审批技能", nil, "# WS5\n\nbody\n", nil)
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		declared:         true,
		declareResources: true,
	}
	responder := &skillsWS5Responder{}
	engine := newWS5TestEngine(t, responder)
	audit := &recordingAudit{}
	client := newTestClient(t, srv, Options{
		RequireApproval: true,
		Approver:        NewApproverWithEngine(engine),
		Audit:           audit,
		Caller:          "/workspace/agent-1",
	})
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}

	body, ok := client.LoadSkill(skillsApprovalToolContext(), "chess-team:ws5-skill")
	if !ok {
		t.Fatal("审批放行后应加载成功")
	}
	for _, want := range []string{"<mcp_skill_origin", "# WS5"} {
		if !strings.Contains(body, want) {
			t.Fatalf("技能正文缺少 %q: %s", want, body)
		}
	}
	loadEvent, ok := audit.find(AuditEventLoad, AuditOutcomeOK)
	if !ok {
		t.Fatal("缺少加载成功审计")
	}
	if loadEvent.ApprovalID == "" || loadEvent.LeaseID == "" ||
		loadEvent.AccessDecision != accessDecisionAllow {
		t.Fatalf("审计未对齐 WS5 审批/租约: %#v", loadEvent)
	}
}

// TestLoadSkillWithWS5ApprovalTimeout 覆盖审批超时失败关闭。
func TestLoadSkillWithWS5ApprovalTimeout(t *testing.T) {
	entry, files := newTestSkill("ws5-timeout", "超时技能", nil, "# Timeout\n", nil)
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		declared:         true,
		declareResources: true,
	}
	responder := &skillsWS5Responder{drop: true}
	engine := newWS5TestEngine(t, responder)
	engine.Broker().SetTimeout(100 * time.Millisecond)
	audit := &recordingAudit{}
	client := newTestClient(t, srv, Options{
		RequireApproval: true,
		Approver:        NewApproverWithEngine(engine),
		Audit:           audit,
	})
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	if _, ok := client.LoadSkill(skillsApprovalToolContext(), "chess-team:ws5-timeout"); ok {
		t.Fatal("审批超时不得加载技能")
	}
	denied, ok := audit.find(AuditEventDenied, AuditOutcomeDenied)
	if !ok {
		t.Fatal("审批超时缺少 denied 审计")
	}
	if denied.AccessDecision != accessDecisionDeny {
		t.Fatalf("denied 审计缺少 access_decision=deny: %#v", denied)
	}
}
