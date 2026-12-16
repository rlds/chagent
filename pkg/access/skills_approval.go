// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package access

// MCP Skills 加载审批（T31-033）。
//
// Skills Beta 客户端的 require_approval=true 时，技能正文进入模型上下文前
// 必须经过 WS5 审批：本文件把“加载某个远端技能”映射为一次 access 审批请求，
// 复用既有 Broker/审批通道/租约存储与审计（不新增协议、不新增表、不绕过
// 现有工具权限判定）。审批内容绑定技能 URI + SKILL.md digest + 完整文件清单
// 摘要（ArgsDigest），拒绝/超时/断连/租约无效一律失败关闭。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/config"
)

const (
	// SkillAccessToolName 是技能加载审批在审计/审批中心展示的工具名。
	SkillAccessToolName = "skill"
	// skillAccessToolPrefix 是审批资源中的工具段前缀，避免与同名 MCP 工具混淆。
	skillAccessToolPrefix = "skill:"
)

// SkillFileBinding 是技能文件清单中的一项（审批内容绑定）。
type SkillFileBinding struct {
	URI    string
	Digest string
	Size   int64
}

// SkillAccessRequest 描述一次 MCP 技能加载审批。
type SkillAccessRequest struct {
	// 调用方与路由身份（来自工具执行上下文）。
	AgentID    string
	Workspace  string
	SessionKey string
	TurnID     string
	Channel    string
	ChatID     string

	// Server 是 MCP server 名称；Skill 是技能名（不含 server 前缀）。
	Server string
	Skill  string
	// URI 是 SKILL.md 的资源 URI，Digest 是 SKILL.md 的 sha256 digest。
	URI    string
	Digest string
	// Files 是完整文件清单（含 SKILL.md），用于内容绑定与展示。
	Files []SkillFileBinding
	// Reason 是可选的申请理由（展示给审批人）。
	Reason string
}

// SkillAccessGrant 是审批通过后的授权凭据摘要（审计对齐用）。
type SkillAccessGrant struct {
	// ApprovalID 是审批请求 ID（与 access 审计 request_id 对齐）。
	ApprovalID string
	// LeaseID 是 Server 签发的租约 ID（chat 降级审批时为空）。
	LeaseID string
	// Scope 是租约作用域（once/turn/session/ttl）。
	Scope string
	// ExpiresAt 是租约过期时间。
	ExpiresAt time.Time
}

// Empty 报告授权凭据是否为空。
func (g SkillAccessGrant) Empty() bool {
	return g.ApprovalID == "" && g.LeaseID == ""
}

// SkillAccessDigest 计算技能加载审批的参数摘要（内容绑定）：
// sha256(canonical{uri, digest, files[uri,digest,size]})。
// 参数为 nil 文件清单时退化为 uri+digest 绑定。
func SkillAccessDigest(uri, digest string, files []SkillFileBinding) string {
	type fileDoc struct {
		URI    string `json:"uri"`
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	}
	doc := struct {
		URI    string    `json:"uri"`
		Digest string    `json:"digest"`
		Files  []fileDoc `json:"files,omitempty"`
	}{
		URI:    strings.TrimSpace(uri),
		Digest: strings.TrimSpace(digest),
	}
	if len(files) > 0 {
		doc.Files = make([]fileDoc, 0, len(files))
		for _, file := range files {
			doc.Files = append(doc.Files, fileDoc{
				URI:    strings.TrimSpace(file.URI),
				Digest: strings.TrimSpace(file.Digest),
				Size:   file.Size,
			})
		}
		sort.Slice(doc.Files, func(i, j int) bool { return doc.Files[i].URI < doc.Files[j].URI })
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ApproveSkillAccess 通过 WS5 审批通道为一次技能加载申请授权。
//
// 语义（失败关闭）：
//   - 访问控制未初始化/已关闭、审批模式 off、无审批通道 → 拒绝；
//   - 审批被拒绝/超时/取消/通道断开 → 拒绝；
//   - approve 必须携带 Server 签名租约（chat 降级除外），并重新校验
//     签名/策略版本/有效期/资源与参数摘要绑定，任何不一致 → 拒绝；
//   - 成功返回 ApprovalID/LeaseID，供 Skills 审计事件对齐。
//
// 返回的 error 为 *AccessError（Code 取 access_approval_timeout /
// access_approval_denied / access_no_channel / access_lease_invalid 等）。
func (e *Engine) ApproveSkillAccess(ctx context.Context, req SkillAccessRequest) (SkillAccessGrant, error) {
	if e == nil {
		return SkillAccessGrant{}, AccessFault(ErrCodeNoChannel, "访问控制未启用，技能审批失败关闭")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	policy := e.PolicySnapshot()
	if policy == nil || e.Mode() == ModeOff {
		return SkillAccessGrant{}, AccessFault(ErrCodeNoChannel, "访问控制已关闭，技能审批失败关闭")
	}
	approvalMode := policy.ApprovalMode()
	if approvalMode == config.ApprovalModeOff {
		return SkillAccessGrant{}, AccessFault(ErrCodeNoChannel, "审批通道已关闭（security.approval.mode=off），技能审批失败关闭")
	}
	broker := e.Broker()
	if broker == nil {
		return SkillAccessGrant{}, AccessFault(ErrCodeNoChannel, "审批 broker 未初始化，技能审批失败关闭")
	}

	accessReq := skillAccessToRequest(req)
	started := time.Now()

	var (
		decision Decision
		lease    *Lease
		err      error
	)
	if approvalMode == config.ApprovalModeChat {
		decision, lease, err = broker.AskChat(ctx, accessReq)
	} else {
		decision, lease, err = broker.Ask(ctx, accessReq)
	}
	if err != nil {
		e.recordSkillApprovalDenied(req, accessReq, "", err, started)
		return SkillAccessGrant{}, AccessFault(skillApprovalErrorCode(err), "技能加载审批失败："+err.Error())
	}
	if !decision.Allowed() {
		reason := "审批被拒绝"
		if strings.TrimSpace(decision.Reason) != "" {
			reason = decision.ToolVisibleReason()
		}
		grant := SkillAccessGrant{ApprovalID: accessReq.ID}
		e.recordSkillApprovalDenied(req, accessReq, "", errors.New(reason), started)
		return grant, AccessFault(ErrCodeApprovalDenied, reason)
	}
	if lease == nil && approvalMode != config.ApprovalModeChat {
		err := fmt.Errorf("%w：审批通过但缺少签名租约", ErrLeaseInvalid)
		e.recordSkillApprovalDenied(req, accessReq, decision.LeaseID, err, started)
		return SkillAccessGrant{ApprovalID: accessReq.ID}, AccessFault(ErrCodeLeaseInvalid, "技能加载审批缺少授权租约（失败关闭）")
	}
	if lease != nil {
		leases := e.Leases()
		if leases == nil {
			e.recordSkillApprovalDenied(req, accessReq, "", ErrLeaseInvalid, started)
			return SkillAccessGrant{ApprovalID: accessReq.ID}, AccessFault(ErrCodeLeaseInvalid, "租约存储未初始化（失败关闭）")
		}
		if verifyErr := leases.VerifyForRequest(lease, accessReq); verifyErr != nil {
			e.recordSkillApprovalDenied(req, accessReq, lease.ID, verifyErr, started)
			return SkillAccessGrant{ApprovalID: accessReq.ID, LeaseID: lease.ID},
				AccessFault(ErrCodeLeaseInvalid, "技能加载租约校验失败："+verifyErr.Error())
		}
	}

	grant := SkillAccessGrant{ApprovalID: accessReq.ID}
	if lease != nil {
		grant.LeaseID = lease.ID
		grant.Scope = lease.Scope
		grant.ExpiresAt = lease.ExpiresAt
	}
	if audit := e.Audit(); audit != nil {
		audit.Record(Event{
			EventType:  EventUse,
			Mode:       string(e.Mode()),
			RequestID:  accessReq.ID,
			LeaseID:    grant.LeaseID,
			AgentID:    accessReq.AgentID,
			SessionKey: accessReq.SessionKey,
			TurnID:     accessReq.TurnID,
			Tool:       accessReq.Tool,
			ToolCallID: accessReq.ToolCallID,
			Resource:   resourcePtr(accessReq.Resource),
			Ops:        append([]Op(nil), accessReq.Ops...),
			Decision:   string(DecisionAllow),
			Reason:     "技能加载审批通过",
			ArgsDigest: accessReq.ArgsDigest,
			Risk:       string(accessReq.Risk),
			LatencyMS:  time.Since(started).Milliseconds(),
			Detail: map[string]any{
				"skill_server": req.Server,
				"skill":        req.Skill,
				"skill_uri":    req.URI,
				"skill_digest": req.Digest,
			},
		})
	}
	return grant, nil
}

// skillAccessToRequest 把技能审批映射为 access.Request（资源= mcp server/skill:<name>）。
func skillAccessToRequest(req SkillAccessRequest) Request {
	server := strings.TrimSpace(req.Server)
	skill := strings.TrimSpace(req.Skill)
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = fmt.Sprintf("加载 MCP 技能 %s:%s（%s）", server, skill, req.URI)
	}
	return Request{
		ID:         NewRequestID(),
		AgentID:    strings.TrimSpace(req.AgentID),
		Workspace:  strings.TrimSpace(req.Workspace),
		SessionKey: strings.TrimSpace(req.SessionKey),
		TurnID:     strings.TrimSpace(req.TurnID),
		Channel:    strings.TrimSpace(req.Channel),
		ChatID:     strings.TrimSpace(req.ChatID),
		Tool:       SkillAccessToolName,
		ToolCallID: "skill:" + skill,
		Resource: Resource{
			Kind:   KindMCP,
			Server: server,
			Tool:   skillAccessToolPrefix + skill,
		},
		Ops:        []Op{OpCall},
		ArgsDigest: SkillAccessDigest(req.URI, req.Digest, req.Files),
		Risk:       RiskLow,
		Reason:     reason,
	}
}

// recordSkillApprovalDenied 记录技能审批失败/拒绝的 WS5 审计事件（与 access 审计对齐）。
func (e *Engine) recordSkillApprovalDenied(
	req SkillAccessRequest,
	accessReq Request,
	leaseID string,
	err error,
	started time.Time,
) {
	if e == nil {
		return
	}
	audit := e.Audit()
	if audit == nil {
		return
	}
	code := skillApprovalErrorCode(err)
	audit.Record(Event{
		EventType:  EventDeny,
		Mode:       string(e.Mode()),
		RequestID:  accessReq.ID,
		LeaseID:    leaseID,
		AgentID:    accessReq.AgentID,
		SessionKey: accessReq.SessionKey,
		TurnID:     accessReq.TurnID,
		Tool:       accessReq.Tool,
		ToolCallID: accessReq.ToolCallID,
		Resource:   resourcePtr(accessReq.Resource),
		Ops:        append([]Op(nil), accessReq.Ops...),
		Decision:   string(DecisionDeny),
		ArgsDigest: accessReq.ArgsDigest,
		Risk:       string(accessReq.Risk),
		Error:      code,
		Reason:     err.Error(),
		LatencyMS:  time.Since(started).Milliseconds(),
		Detail: map[string]any{
			"skill_server": req.Server,
			"skill":        req.Skill,
			"skill_uri":    req.URI,
			"skill_digest": req.Digest,
		},
	})
}

// skillApprovalErrorCode 把审批/租约错误映射为稳定错误码（与设计 §18.6 对齐）。
func skillApprovalErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrApprovalTimeout):
		return ErrCodeApprovalTimeout
	case errors.Is(err, ErrApprovalDenied):
		return ErrCodeApprovalDenied
	case errors.Is(err, ErrLeaseInvalid):
		return ErrCodeLeaseInvalid
	case errors.Is(err, ErrNoApprovalChannel):
		return ErrCodeNoChannel
	case errors.Is(err, ErrEngineClosed):
		return ErrCodeDenied
	default:
		return ErrCodeDenied
	}
}
