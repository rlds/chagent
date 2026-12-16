package access_test

// T31-033：Skills 加载审批接入 WS5 的单元测试（真实 Engine/Broker/LeaseStore/
// 真实 HMAC 租约，仅审批通道用进程内 responder 模拟 Server 决策帧）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/config"
)

// skillsApprovalResponder 模拟 Server 审批中心：收到 access.request 后回
// access.decision（approve+签名租约 / deny / 不回复=超时）。
type skillsApprovalResponder struct {
	engine   *access.Engine
	approve  bool
	wrongKey bool
	drop     bool

	channel string
	chatID  string
}

func (r *skillsApprovalResponder) SendAccessFrame(
	ctx context.Context,
	channel, chatID string,
	frame access.Frame,
) error {
	r.channel, r.chatID = channel, chatID
	if r.drop || frame.Type != access.FrameAccessRequest {
		return nil
	}
	var payload access.AccessRequestPayload
	if err := frame.DecodePayload(&payload); err != nil {
		return err
	}
	if !r.approve {
		decision, err := access.NewAccessDecisionFrame(access.AccessDecisionPayload{
			RequestID: payload.RequestID,
			Decision:  "deny",
			Note:      "测试拒绝",
		})
		if err != nil {
			return err
		}
		decision.SessionID = chatID
		r.engine.HandleFrame(ctx, decision)
		return nil
	}

	key := testLeaseKey
	if r.wrongKey {
		key = bytes.Repeat([]byte{0x11}, 32)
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
	signature, err := access.SignLease(&lease, key)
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

func newSkillApprovalEngine(t *testing.T, responder *skillsApprovalResponder, mutators ...func(*config.Config)) *access.Engine {
	t.Helper()
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = string(access.ModeEnforce)
	cfg.Security.Approval.Mode = config.ApprovalModeServer
	cfg.Security.Approval.TimeoutSeconds = 2
	cfg.Security.Revision = 42
	for _, mutate := range mutators {
		mutate(cfg)
	}
	engine := newEngine(t, cfg, access.Dependencies{
		Router:    responder,
		Workspace: cfg.Agents.Defaults.Workspace,
	})
	if responder != nil {
		responder.engine = engine
		// 测试把审批等待压到 100ms，避免超时用例等待 2s。
		engine.Broker().SetTimeout(100 * time.Millisecond)
	}
	return engine
}

func testSkillAccessRequest() access.SkillAccessRequest {
	return access.SkillAccessRequest{
		AgentID:    "agent-1",
		Workspace:  "/workspace/agent-1",
		SessionKey: "session-1",
		TurnID:     "turn-1",
		Channel:    "pico",
		ChatID:     "chat-1",
		Server:     "chess-team",
		Skill:      "fixture-skill",
		URI:        "skill://fixture-skill/SKILL.md",
		Digest:     "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		Files: []access.SkillFileBinding{{
			URI:    "skill://fixture-skill/SKILL.md",
			Digest: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
			Size:   100,
		}},
	}
}

func requireAccessCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	var accessErr *access.AccessError
	if !errors.As(err, &accessErr) {
		t.Fatalf("期望 *access.AccessError，实际 %T: %v", err, err)
	}
	if accessErr.Code != wantCode {
		t.Fatalf("错误码 = %q, want %q (err=%v)", accessErr.Code, wantCode, err)
	}
}

// TestApproveSkillAccess_Allow 覆盖审批通过：审批帧路由到正确 session，
// 返回 approval/lease ID，租约绑定 agent/session/资源/参数摘要。
func TestApproveSkillAccess_Allow(t *testing.T) {
	responder := &skillsApprovalResponder{approve: true}
	engine := newSkillApprovalEngine(t, responder)

	grant, err := engine.ApproveSkillAccess(context.Background(), testSkillAccessRequest())
	if err != nil {
		t.Fatalf("审批通过路径返回错误: %v", err)
	}
	if grant.ApprovalID == "" || grant.LeaseID == "" {
		t.Fatalf("审批/租约 ID 缺失: %#v", grant)
	}
	if grant.Scope != access.LeaseScopeOnce {
		t.Fatalf("租约作用域 = %q, want once", grant.Scope)
	}
	if responder.channel != "pico" || responder.chatID != "chat-1" {
		t.Fatalf("审批帧未路由到调用方会话: channel=%q chatID=%q", responder.channel, responder.chatID)
	}

	// 审计对齐：use 事件带 request_id/lease_id 与技能 URI/digest。
	if err := engine.Audit().Flush(); err != nil {
		t.Fatalf("刷新本地审计失败: %v", err)
	}
	events := readAccessAuditEvents(t, engine)
	found := false
	for _, event := range events {
		if event.EventType != access.EventUse || event.LeaseID != grant.LeaseID {
			continue
		}
		found = true
		if event.RequestID != grant.ApprovalID || event.Tool != access.SkillAccessToolName {
			t.Fatalf("技能审计与 access 审计未对齐: %#v", event)
		}
		if event.Detail["skill_uri"] != "skill://fixture-skill/SKILL.md" ||
			event.Detail["skill_digest"] == "" {
			t.Fatalf("技能审计缺少 URI/digest 绑定: %#v", event.Detail)
		}
	}
	if !found {
		t.Fatalf("未找到技能审批 use 审计事件（共 %d 条）", len(events))
	}
}

// TestApproveSkillAccess_Deny 覆盖审批拒绝：失败关闭且审计 deny。
func TestApproveSkillAccess_Deny(t *testing.T) {
	responder := &skillsApprovalResponder{approve: false}
	engine := newSkillApprovalEngine(t, responder)

	grant, err := engine.ApproveSkillAccess(context.Background(), testSkillAccessRequest())
	if err == nil {
		t.Fatal("审批拒绝时必须返回错误（失败关闭）")
	}
	requireAccessCode(t, err, access.ErrCodeApprovalDenied)
	if grant.LeaseID != "" {
		t.Fatalf("拒绝时不应返回租约: %#v", grant)
	}
	if err := engine.Audit().Flush(); err != nil {
		t.Fatalf("刷新本地审计失败: %v", err)
	}
	events := readAccessAuditEvents(t, engine)
	denied := false
	for _, event := range events {
		if event.EventType == access.EventDeny && event.Error == access.ErrCodeApprovalDenied {
			denied = true
			if event.Detail["skill"] != "fixture-skill" {
				t.Fatalf("deny 审计缺少技能信息: %#v", event.Detail)
			}
		}
	}
	if !denied {
		t.Fatal("缺少技能审批 deny 审计事件")
	}
}

// TestApproveSkillAccess_Timeout 覆盖审批超时：失败关闭且错误码为 timeout。
func TestApproveSkillAccess_Timeout(t *testing.T) {
	responder := &skillsApprovalResponder{drop: true}
	engine := newSkillApprovalEngine(t, responder)

	started := time.Now()
	_, err := engine.ApproveSkillAccess(context.Background(), testSkillAccessRequest())
	if err == nil {
		t.Fatal("审批超时必须失败关闭")
	}
	requireAccessCode(t, err, access.ErrCodeApprovalTimeout)
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("超时用例耗时异常: %s", elapsed)
	}
}

// TestApproveSkillAccess_LeaseInvalid 覆盖租约签名/绑定无效：失败关闭。
func TestApproveSkillAccess_LeaseInvalid(t *testing.T) {
	responder := &skillsApprovalResponder{approve: true, wrongKey: true}
	engine := newSkillApprovalEngine(t, responder)

	_, err := engine.ApproveSkillAccess(context.Background(), testSkillAccessRequest())
	if err == nil {
		t.Fatal("租约签名无效时必须失败关闭")
	}
	requireAccessCode(t, err, access.ErrCodeLeaseInvalid)
}

// TestApproveSkillAccess_NoEngineOrOff 覆盖访问控制关闭时失败关闭。
func TestApproveSkillAccess_NoEngineOrOff(t *testing.T) {
	var nilEngine *access.Engine
	_, err := nilEngine.ApproveSkillAccess(context.Background(), testSkillAccessRequest())
	if err == nil {
		t.Fatal("引擎未初始化时必须失败关闭")
	}
	requireAccessCode(t, err, access.ErrCodeNoChannel)

	engine := newSkillApprovalEngine(t, nil, func(cfg *config.Config) {
		cfg.Security.AccessControl.Mode = string(access.ModeOff)
	})
	_, err = engine.ApproveSkillAccess(context.Background(), testSkillAccessRequest())
	if err == nil {
		t.Fatal("访问控制 off 时技能审批必须失败关闭")
	}
	requireAccessCode(t, err, access.ErrCodeNoChannel)
}

// TestSkillAccessDigest 覆盖内容绑定摘要的稳定性与字段敏感性。
func TestSkillAccessDigest(t *testing.T) {
	files := []access.SkillFileBinding{
		{URI: "skill://a/b.md", Digest: "sha256:bbbb", Size: 2},
		{URI: "skill://a/SKILL.md", Digest: "sha256:aaaa", Size: 1},
	}
	base := access.SkillAccessDigest("skill://a/SKILL.md", "sha256:aaaa", files)
	if base == "" || len(base) != len("sha256:")+64 {
		t.Fatalf("摘要格式错误: %q", base)
	}
	reordered := access.SkillAccessDigest("skill://a/SKILL.md", "sha256:aaaa",
		[]access.SkillFileBinding{files[1], files[0]})
	if base != reordered {
		t.Fatal("文件顺序不应影响内容绑定摘要")
	}
	changed := access.SkillAccessDigest("skill://a/SKILL.md", "sha256:cccc", files)
	if changed == base {
		t.Fatal("SKILL.md digest 变化必须改变内容绑定摘要")
	}
}

// readAccessAuditEvents 读取本地 access 审计目录下的 JSONL（真实落盘）。
func readAccessAuditEvents(t *testing.T, engine *access.Engine) []access.Event {
	t.Helper()
	dir := engine.Audit().LocalPath()
	if dir == "" {
		t.Fatal("本地审计目录为空")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取本地审计目录失败: %v", err)
	}
	events := make([]access.Event, 0)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		raw, readErr := os.ReadFile(dir + string(os.PathSeparator) + entry.Name())
		if readErr != nil {
			t.Fatalf("读取本地审计文件失败: %v", readErr)
		}
		lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
		for _, line := range lines {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var event access.Event
			if err := json.Unmarshal(line, &event); err != nil {
				t.Fatalf("解析审计事件失败: %v (%s)", err, line)
			}
			events = append(events, event)
		}
	}
	return events
}
