// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

// Package access 实现 chagent 外部访问控制引擎（WS5 / T31-081）。
//
// 组成：
//   - Policy：把 security 配置（含旧 allow/exec 配置迁移）编译成判定规则；
//   - Lease：校验 Server 签发的短时授权租约（HMAC/TTL/参数摘要/撤销）；
//   - Broker：阻塞式审批（access.request → access.decision/access.cancel）；
//   - Audit：本地 JSONL 审计 + Server 上报（不可达时本地兜底）；
//   - Gate（Engine.Check）：工具执行前唯一判定入口（off/shadow/enforce）。
//
// 判定优先级严格为 deny > lease > grant > default；无法授权时失败关闭。
// 默认 shadow：只审计不拦截，存量行为不变。
//
// 本包不依赖 pkg/agent / pkg/channels，便于工具层（T31-082/083）直接调用。
package access

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Kind 是资源类型。
type Kind string

const (
	// KindFS 是文件系统资源（路径）。
	KindFS Kind = "fs"
	// KindProc 是进程/可执行程序资源。
	KindProc Kind = "proc"
	// KindMCP 是 MCP server/tool 资源。
	KindMCP Kind = "mcp"
	// KindDesktop 是桌面操作资源（预留，T31-086/TASK-033，不在本任务实现）。
	KindDesktop Kind = "desktop"
)

// Op 是资源操作。
type Op string

const (
	// OpRead 读取文件。
	OpRead Op = "read"
	// OpWrite 写入文件。
	OpWrite Op = "write"
	// OpList 列目录。
	OpList Op = "list"
	// OpDelete 删除文件。
	OpDelete Op = "delete"
	// OpExec 执行程序。
	OpExec Op = "exec"
	// OpCall 调用 MCP 工具。
	OpCall Op = "call"
	// OpOpen 打开桌面应用（预留）。
	OpOpen Op = "open"
	// OpClick 桌面点击（预留）。
	OpClick Op = "click"
	// OpType 桌面输入（预留）。
	OpType Op = "type"
)

var opsByKind = map[Kind]map[Op]struct{}{
	KindFS: {
		OpRead: {}, OpWrite: {}, OpList: {}, OpDelete: {},
	},
	KindProc: {
		OpExec: {},
	},
	KindMCP: {
		OpCall: {},
	},
	KindDesktop: {
		OpOpen: {}, OpClick: {}, OpType: {},
	},
}

// IsValidOp 报告操作是否属于该资源类型的合法操作集。
func IsValidOp(kind Kind, op Op) bool {
	allowed, ok := opsByKind[kind]
	if !ok {
		return false
	}
	_, ok = allowed[op]
	return ok
}

// ParseOp 把字符串规范化为 Op。
func ParseOp(raw string) (Op, bool) {
	op := Op(strings.ToLower(strings.TrimSpace(raw)))
	switch op {
	case OpRead, OpWrite, OpList, OpDelete, OpExec, OpCall, OpOpen, OpClick, OpType:
		return op, true
	default:
		return "", false
	}
}

// ParseKind 把字符串规范化为 Kind。
func ParseKind(raw string) (Kind, bool) {
	kind := Kind(strings.ToLower(strings.TrimSpace(raw)))
	switch kind {
	case KindFS, KindProc, KindMCP, KindDesktop:
		return kind, true
	default:
		return "", false
	}
}

// Mode 是访问控制灰度模式。
type Mode string

const (
	// ModeShadow 只审计不拦截（默认）。
	ModeShadow Mode = "shadow"
	// ModeEnforce 按策略拦截。
	ModeEnforce Mode = "enforce"
	// ModeOff 完全关闭。
	ModeOff Mode = "off"
)

// DecisionKind 是判定结果。
type DecisionKind string

const (
	// DecisionAllow 允许。
	DecisionAllow DecisionKind = "allow"
	// DecisionDeny 拒绝。
	DecisionDeny DecisionKind = "deny"
	// DecisionAsk 需要审批。
	DecisionAsk DecisionKind = "ask"
)

// Risk 是审批风险等级。
type Risk string

const (
	// RiskLow 低风险（只读）。
	RiskLow Risk = "low"
	// RiskMedium 中风险（写）。
	RiskMedium Risk = "medium"
	// RiskHigh 高风险（执行/桌面输入）。
	RiskHigh Risk = "high"
)

// Resource 是被访问的资源。fs 用 Path，proc 用 Program，mcp 用 Server/Tool，
// desktop 用 Action/App（仅预留）。
type Resource struct {
	Kind    Kind   `json:"kind"`
	Path    string `json:"path,omitempty"`
	Program string `json:"program,omitempty"`
	Server  string `json:"server,omitempty"`
	Tool    string `json:"tool,omitempty"`
	Action  string `json:"action,omitempty"`
	App     string `json:"app,omitempty"`
}

// IsZero 报告资源是否为空。
func (r Resource) IsZero() bool {
	return r.Kind == "" && r.Path == "" && r.Program == "" && r.Server == "" &&
		r.Tool == "" && r.Action == "" && r.App == ""
}

// Key 返回资源的规范化标识（用于授权/租约匹配与审计去重）。
// 调用方应传入已规范化（realpath / LookPath）的资源。
func (r Resource) Key() string {
	switch r.Kind {
	case KindFS:
		return "fs:" + r.Path
	case KindProc:
		return "proc:" + r.Program
	case KindMCP:
		return "mcp:" + r.Server + "/" + r.Tool
	case KindDesktop:
		return "desktop:" + r.App + "/" + r.Action
	default:
		return string(r.Kind) + ":" + r.Path
	}
}

// String 返回人类可读的资源描述（审批展示与错误文案）。
func (r Resource) String() string {
	switch r.Kind {
	case KindFS:
		return "文件 " + r.Path
	case KindProc:
		if r.Program == "" {
			return "工作区命令"
		}
		return "程序 " + r.Program
	case KindMCP:
		if r.Server != "" && r.Tool != "" {
			return "MCP 工具 " + r.Server + "/" + r.Tool
		}
		return "MCP 工具 " + r.Tool
	case KindDesktop:
		return "桌面操作 " + r.App + "/" + r.Action
	default:
		return "资源 " + r.Key()
	}
}

// Request 是一次访问判定请求。
type Request struct {
	// ID 是审批请求标识（由 Broker 生成，或调用方复用同一 ID 保证幂等）。
	ID string `json:"id,omitempty"`
	// AgentID/SessionKey/TurnID/Channel/ChatID 用于绑定与审批路由。
	AgentID    string `json:"agent_id,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
	SessionKey string `json:"session_key,omitempty"`
	TurnID     string `json:"turn_id,omitempty"`
	Channel    string `json:"channel,omitempty"`
	ChatID     string `json:"chat_id,omitempty"`
	// Tool/ToolCallID 关联工具调用与审计。
	Tool       string `json:"tool,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	// Resource/Ops 是被访问的资源与操作集。
	Resource Resource `json:"resource"`
	Ops      []Op     `json:"ops"`
	// ArgsDigest 是参数摘要（sha256:<hex>），绑定审批内容，防参数替换。
	ArgsDigest string `json:"args_digest,omitempty"`
	// Args 是本次工具调用的具体参数，供审批人查看实际执行内容。
	// 摘要仍用于租约绑定校验，Args 不参与授权判定。
	Args map[string]any `json:"args,omitempty"`
	// Risk 是风险等级。
	Risk Risk `json:"risk,omitempty"`
	// Reason 是模型给出的申请理由（不可信，仅展示）。
	Reason string `json:"reason,omitempty"`
	// preNormalized 表示 Resource.Path 已由工具层（VFS）完成 realpath 规范化，
	// Engine 可跳过重复解析（仅包内使用，不序列化/不参与签名）。
	preNormalized bool
}

// NeedsOps 报告请求是否包含至少一个操作。
func (r Request) NeedsOps() bool { return len(r.Ops) > 0 }

// Decision 是一次判定结果。
type Decision struct {
	Kind   DecisionKind `json:"kind"`
	Reason string       `json:"reason,omitempty"`
	// GrantID 是命中的配置授权 ID（空表示 workspace 快路径或 default）。
	GrantID string `json:"grant_id,omitempty"`
	// LeaseID 是命中的租约 ID。
	LeaseID string `json:"lease_id,omitempty"`
	// Mode 是本次判定生效的灰度模式。
	Mode Mode `json:"mode"`
	// Shadow 表示本次判定处于 shadow 模式：实际放行，只记录本应发生的决策。
	Shadow bool `json:"shadow,omitempty"`
	// WouldBe 是 shadow 模式下“本应”得到但未执行的决策（deny/ask/allow）。
	WouldBe DecisionKind `json:"would_be,omitempty"`
}

// Allowed 报告决策是否放行。
func (d Decision) Allowed() bool { return d.Kind == DecisionAllow }

// ToolVisibleReason 返回可以展示给模型的拒绝/超时原因。
func (d Decision) ToolVisibleReason() string {
	if strings.TrimSpace(d.Reason) != "" {
		return d.Reason
	}
	return "未获授权"
}

// AccessError 是带错误码的访问控制错误（供工具层生成可解释文案）。
type AccessError struct {
	// Code 是稳定错误码（access_denied / access_approval_timeout / ...）。
	Code string `json:"code"`
	// Message 是面向模型/用户的中文说明。
	Message string `json:"message"`
}

// Error 实现 error。
func (e *AccessError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

// 访问控制错误码（与设计文档 §18.6 对齐）。
const (
	ErrCodeDenied          = "access_denied"
	ErrCodeApprovalNeeded  = "access_approval_required"
	ErrCodeApprovalTimeout = "access_approval_timeout"
	ErrCodeApprovalDenied  = "access_approval_denied"
	ErrCodeLeaseInvalid    = "access_lease_invalid"
	ErrCodePolicyInvalid   = "access_policy_invalid"
	ErrCodeNoChannel       = "access_no_channel"
)

// 哨兵错误：调用方用 errors.Is 判断类别。
var (
	// ErrDenied 表示无授权被拒绝。
	ErrDenied = errors.New("访问被拒绝：无匹配授权")
	// ErrNoApprovalChannel 表示当前没有审批通道（失败关闭）。
	ErrNoApprovalChannel = errors.New("当前 Agent 无可用审批通道，外部访问被禁止")
	// ErrApprovalTimeout 表示审批超时（失败关闭）。
	ErrApprovalTimeout = errors.New("授权审批超时，本次操作未执行")
	// ErrApprovalDenied 表示审批被拒绝。
	ErrApprovalDenied = errors.New("用户拒绝了本次授权")
	// ErrApprovalCanceled 表示审批被取消（撤销/连接关闭/停止）。
	ErrApprovalCanceled = errors.New("授权审批被取消")
	// ErrLeaseInvalid 表示租约无效（签名/绑定/过期/撤销/参数变化）。
	ErrLeaseInvalid = errors.New("授权租约无效")
	// ErrBrokerClosed 表示审批 broker 已关闭。
	ErrBrokerClosed = errors.New("审批 broker 已关闭")
	// ErrEngineClosed 表示访问控制引擎已关闭。
	ErrEngineClosed = errors.New("访问控制引擎已关闭")
)

// AccessFault 把错误包装为带错误码的 AccessError。
func AccessFault(code string, message string) *AccessError {
	return &AccessError{Code: code, Message: message}
}

// ArgsDigest 计算参数摘要，格式为 "sha256:<hex>"。
// 参数为 nil 时返回空串（表示不绑定参数）。
func ArgsDigest(args map[string]any) string {
	if len(args) == 0 {
		return ""
	}
	data, err := json.Marshal(canonicalArgs(args))
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// canonicalArgs 返回按键排序的稳定 JSON 结构（json.Marshal 对 map 键已排序，
// 这里递归处理嵌套 map，确保摘要稳定）。
func canonicalArgs(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = canonicalArgs(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = canonicalArgs(item)
		}
		return out
	default:
		return value
	}
}

// DigestBytes 计算任意字节的 "sha256:<hex>" 摘要。
func DigestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// RiskForOps 按操作集推导默认风险等级。
func RiskForOps(ops []Op) Risk {
	risk := RiskLow
	for _, op := range ops {
		switch op {
		case OpExec, OpClick, OpType, OpDelete:
			return RiskHigh
		case OpWrite, OpOpen:
			risk = RiskMedium
		}
	}
	return risk
}

// NewRequestID 生成一个审批请求 ID。
func NewRequestID() string {
	return "req-" + randomToken(12)
}

// FormatResourceForError 生成错误文案中的资源描述。
func FormatResourceForError(res Resource) string {
	if res.IsZero() {
		return "未识别资源"
	}
	return res.String()
}

// NowOr 返回 now；now 为 nil 时返回 time.Now。
func NowOr(now func() time.Time) time.Time {
	if now != nil {
		return now()
	}
	return time.Now()
}

// maxResourcePathLen 是资源路径/程序长度的保守上限。
const maxResourcePathLen = 4096

// ValidateResource 做与安全相关的最小资源校验：拒绝空值、NUL、超长。
// 规范化（realpath/LookPath）由调用方完成，这里只做防线。
func ValidateResource(res Resource) error {
	if res.IsZero() {
		return fmt.Errorf("%w：资源为空", ErrLeaseInvalid)
	}
	if !validKind(res.Kind) {
		return fmt.Errorf("%w：未知资源类型 %q", ErrLeaseInvalid, res.Kind)
	}
	for _, value := range []string{res.Path, res.Program, res.Server, res.Tool, res.Action, res.App} {
		if strings.ContainsRune(value, 0) {
			return fmt.Errorf("%w：资源含非法 NUL 字符", ErrLeaseInvalid)
		}
		if len(value) > maxResourcePathLen {
			return fmt.Errorf("%w：资源字段超长（>%d）", ErrLeaseInvalid, maxResourcePathLen)
		}
	}
	return nil
}

// validKind 报告资源类型是否合法。
func validKind(kind Kind) bool {
	_, ok := opsByKind[kind]
	return ok
}
