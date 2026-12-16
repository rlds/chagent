package skills

import (
	"context"
	"time"

	"github.com/rlds/chagent/pkg/logger"
)

// 审计事件类型：覆盖 skills/list、skills/get、resources/read、skills/load 与回退。
const (
	AuditEventList      = "mcp.skill.list"
	AuditEventGet       = "mcp.skill.get"
	AuditEventRead      = "mcp.skill.read"
	AuditEventLoad      = "mcp.skill.load"
	AuditEventDenied    = "mcp.skill.denied"
	AuditEventFallback  = "mcp.skill.fallback"
	AuditEventFailure   = "mcp.skill.failure"
	AuditEventDirectory = "mcp.skill.directory"
)

// 审计结果取值。
const (
	AuditOutcomeOK      = "ok"
	AuditOutcomeError   = "error"
	AuditOutcomeDenied  = "denied"
	AuditOutcomeSkipped = "skipped"
)

// 与 WS5 access 审计的 decision 取值对齐。
const (
	accessDecisionAllow = "allow"
	accessDecisionDeny  = "deny"
)

// AuditEvent 是一条 MCP 技能审计事件（契约 §4：记录调用方、URI、digest、
// 结果、耗时）。WS5 审批/审计接入后由上层实现 AuditSink 写入 Server 账本，
// T31-032 阶段默认写本地结构化日志。
type AuditEvent struct {
	Event    string `json:"event"`
	Server   string `json:"server"`
	Caller   string `json:"caller,omitempty"`
	URI      string `json:"uri,omitempty"`
	Skill    string `json:"skill,omitempty"`
	Digest   string `json:"digest,omitempty"`
	Protocol string `json:"protocol_version,omitempty"`
	// ApprovalID/LeaseID/AccessDecision 与 WS5 access 审计对齐（T31-033）：
	// 技能加载审批的 request_id、租约 id 与放行结果。
	ApprovalID     string `json:"approval_id,omitempty"`
	LeaseID        string `json:"lease_id,omitempty"`
	AccessDecision string `json:"access_decision,omitempty"`
	Outcome        string `json:"outcome"`
	Error          string `json:"error,omitempty"`
	DurationMS     int64  `json:"duration_ms,omitempty"`
	Count          int    `json:"count,omitempty"`
}

// AuditSink 接收技能审计事件。实现必须并发安全且不得阻塞。
type AuditSink interface {
	Record(event AuditEvent)
}

// LogAuditSink 把审计事件写入 chagent 结构化日志（默认实现）。
// 失败类事件使用 WARN，其余使用 INFO，便于日志检索与告警。
type LogAuditSink struct{}

// Record 实现 AuditSink。
func (LogAuditSink) Record(event AuditEvent) {
	fields := map[string]any{
		"event":   event.Event,
		"server":  event.Server,
		"caller":  event.Caller,
		"uri":     event.URI,
		"skill":   event.Skill,
		"digest":  event.Digest,
		"outcome": event.Outcome,
	}
	if event.Protocol != "" {
		fields["protocol_version"] = event.Protocol
	}
	if event.ApprovalID != "" {
		fields["approval_id"] = event.ApprovalID
	}
	if event.LeaseID != "" {
		fields["lease_id"] = event.LeaseID
	}
	if event.AccessDecision != "" {
		fields["access_decision"] = event.AccessDecision
	}
	if event.DurationMS > 0 {
		fields["duration_ms"] = event.DurationMS
	}
	if event.Count > 0 {
		fields["count"] = event.Count
	}
	if event.Error != "" {
		fields["error"] = event.Error
	}

	switch event.Outcome {
	case AuditOutcomeError, AuditOutcomeDenied:
		logger.WarnCF("mcp_skills", "MCP 技能审计", fields)
	default:
		logger.InfoCF("mcp_skills", "MCP 技能审计", fields)
	}
}

// ApprovalRequest 是技能正文进入上下文前的审批请求。
// 审批绑定技能条目当时的完整 resources 清单（uri+digest），条目变化后旧审批失效
// 由调用方重新发起审批。调用方/会话字段来自工具执行上下文（WS5 access.request
// 路由与租约绑定需要使用）。
type ApprovalRequest struct {
	Server      string `json:"server"`
	Caller      string `json:"caller,omitempty"`
	AgentID     string `json:"agent_id,omitempty"`
	SessionKey  string `json:"session_key,omitempty"`
	TurnID      string `json:"turn_id,omitempty"`
	Channel     string `json:"channel,omitempty"`
	ChatID      string `json:"chat_id,omitempty"`
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Digest 是 SKILL.md 的 sha256 digest（内容绑定）。
	Digest    string          `json:"digest,omitempty"`
	Resources []SkillResource `json:"resources"`
}

// ApprovalOutcome 是一次技能加载审批的结果。
type ApprovalOutcome struct {
	Allowed    bool
	ApprovalID string
	LeaseID    string
	Scope      string
	ExpiresAt  time.Time
	Reason     string
}

// Approver 是技能加载审批接口（WS5 审批中心接入点）。
// Allowed=false 表示拒绝；返回错误表示审批不可用/超时/断连，按拒绝处理（失败关闭）。
type Approver interface {
	Approve(ctx context.Context, req ApprovalRequest) (ApprovalOutcome, error)
}
