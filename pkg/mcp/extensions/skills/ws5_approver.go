package skills

// WS5 审批接入（T31-033）。
//
// Skills Beta 的 require_approval=true 时，远端技能正文进入模型上下文前
// 必须经过 WS5 审批：本文件把扩展的 ApprovalRequest 转成 pkg/access 的技能
// 审批请求（内容绑定 SKILL.md URI + digest + 完整文件清单摘要），复用
// access.Broker/审批通道/租约存储/审计。审批拒绝/超时/断连/租约无效一律
// 失败关闭，绝不静默放行。

import (
	"context"
	"fmt"
	"strings"

	"github.com/rlds/chagent/pkg/access"
	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

// accessApprover 是基于 WS5 访问控制引擎的 Approver 实现。
type accessApprover struct {
	// engine 惰性解析进程级访问控制引擎（AgentLoop 初始化/热重载后仍有效）。
	engine func() *access.Engine
}

// NewAccessApprover 创建 WS5 技能加载审批器。
// 审批时若进程级引擎未初始化（访问控制关闭/未装配），一律失败关闭。
func NewAccessApprover() Approver {
	return &accessApprover{engine: access.ProcessEngine}
}

// NewApproverWithEngine 用指定引擎构造审批器（测试/多引擎嵌入场景）。
func NewApproverWithEngine(engine *access.Engine) Approver {
	return &accessApprover{engine: func() *access.Engine { return engine }}
}

// Approve 实现 Approver：把技能加载审批映射为一次 WS5 access 审批。
func (a *accessApprover) Approve(ctx context.Context, req ApprovalRequest) (ApprovalOutcome, error) {
	if a == nil || a.engine == nil {
		return ApprovalOutcome{}, fmt.Errorf("%w：未配置 WS5 审批引擎", access.ErrEngineClosed)
	}
	engine := a.engine()
	if engine == nil {
		return ApprovalOutcome{}, fmt.Errorf("%w：WS5 访问控制引擎未初始化，技能加载失败关闭", access.ErrEngineClosed)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	files := make([]access.SkillFileBinding, 0, len(req.Resources))
	for _, resource := range req.Resources {
		files = append(files, access.SkillFileBinding{
			URI:    resource.URI,
			Digest: resource.Digest,
			Size:   resource.Size,
		})
	}
	identity := approvalIdentity(ctx, req)
	grant, err := engine.ApproveSkillAccess(ctx, access.SkillAccessRequest{
		AgentID:    identity.agentID,
		Workspace:  identity.workspace,
		SessionKey: identity.sessionKey,
		TurnID:     identity.turnID,
		Channel:    identity.channel,
		ChatID:     identity.chatID,
		Server:     req.Server,
		Skill:      skillNameWithoutServer(req.Name),
		URI:        req.URI,
		Digest:     req.Digest,
		Files:      files,
		Reason:     req.Description,
	})
	if err != nil {
		return ApprovalOutcome{
			Allowed:    false,
			ApprovalID: grant.ApprovalID,
			LeaseID:    grant.LeaseID,
			Reason:     err.Error(),
		}, err
	}
	return ApprovalOutcome{
		Allowed:    true,
		ApprovalID: grant.ApprovalID,
		LeaseID:    grant.LeaseID,
		Scope:      grant.Scope,
		ExpiresAt:  grant.ExpiresAt,
		Reason:     "WS5 技能加载审批通过",
	}, nil
}

// approvalIdentity 汇总审批所需的调用方/会话身份。
// 优先使用 ApprovalRequest 中显式字段，缺失时从工具执行上下文补齐
// （channel/chatID/agentID/sessionKey 由 agent 工具管线注入）。
type skillApprovalIdentity struct {
	agentID    string
	workspace  string
	sessionKey string
	turnID     string
	channel    string
	chatID     string
}

func approvalIdentity(ctx context.Context, req ApprovalRequest) skillApprovalIdentity {
	identity := skillApprovalIdentity{
		agentID:    strings.TrimSpace(req.AgentID),
		workspace:  strings.TrimSpace(req.Caller),
		sessionKey: strings.TrimSpace(req.SessionKey),
		turnID:     strings.TrimSpace(req.TurnID),
		channel:    strings.TrimSpace(req.Channel),
		chatID:     strings.TrimSpace(req.ChatID),
	}
	if ctx == nil {
		return identity
	}
	if identity.agentID == "" {
		identity.agentID = toolshared.ToolAgentID(ctx)
	}
	if identity.sessionKey == "" {
		identity.sessionKey = toolshared.ToolSessionKey(ctx)
	}
	if identity.channel == "" {
		identity.channel = toolshared.ToolChannel(ctx)
	}
	if identity.chatID == "" {
		identity.chatID = toolshared.ToolChatID(ctx)
	}
	return identity
}

// skillNameWithoutServer 去掉 "<server>:" 前缀，返回技能短名（审批展示用）。
func skillNameWithoutServer(displayName string) string {
	name := strings.TrimSpace(displayName)
	if idx := strings.Index(name, ":"); idx >= 0 {
		return strings.TrimSpace(name[idx+1:])
	}
	return name
}
