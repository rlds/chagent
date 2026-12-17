// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package access

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// pico 访问控制控制帧类型（与契约及 Client 转发协议一致）。
const (
	// FrameAccessRequest 由 chagent 上行：请求审批一次外部访问。
	FrameAccessRequest = "access.request"
	// FrameAccessDecision 由对端下行：审批结果（含签名租约）。
	FrameAccessDecision = "access.decision"
	// FrameAccessCancel 由对端下行：取消请求或撤销租约。
	FrameAccessCancel = "access.cancel"
)

// Frame 是与 pico 协议载荷兼容的控制帧中间表示。
// 序列化到 pico 协议时对应 {"type":..., "id":..., "session_id":..., "payload":{...}}。
type Frame struct {
	Type      string         `json:"type"`
	ID        string         `json:"id,omitempty"`
	SessionID string         `json:"session_id,omitempty"`
	Payload   map[string]any `json:"payload,omitempty"`
}

// FrameHandler 接收下行访问控制帧。由 agent 层实现并注册到 pico 通道。
type FrameHandler interface {
	// HandleAccessFrame 处理一条 access.decision / access.cancel 帧。
	HandleAccessFrame(ctx context.Context, frame Frame)
	// HandleAccessChannelClosed 在承载审批的通道连接关闭时调用，
	// 用于取消该会话全部 pending 请求（失败关闭，绝不静默放行）。
	HandleAccessChannelClosed(sessionID string)
}

// NewFrame 用给定载荷结构构造控制帧；payload 为 nil 时帧载荷为空。
func NewFrame(frameType string, payload any) (Frame, error) {
	frame := Frame{Type: frameType}
	if payload == nil {
		return frame, nil
	}
	encoded, err := marshalPayload(payload)
	if err != nil {
		return Frame{}, err
	}
	frame.Payload = encoded
	return frame, nil
}

// DecodePayload 把帧载荷解码到目标结构。
func (f Frame) DecodePayload(out any) error {
	if out == nil {
		return nil
	}
	if len(f.Payload) == 0 {
		return fmt.Errorf("访问控制帧 %q 缺少 payload", f.Type)
	}
	data, err := json.Marshal(f.Payload)
	if err != nil {
		return fmt.Errorf("编码访问控制帧 payload 失败：%w", err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("解析访问控制帧 payload 失败：%w", err)
	}
	return nil
}

// Validate 校验帧类型属于访问控制帧。
func (f Frame) Validate() error {
	switch strings.TrimSpace(f.Type) {
	case FrameAccessRequest, FrameAccessDecision, FrameAccessCancel:
		return nil
	default:
		return fmt.Errorf("未知访问控制帧类型 %q", f.Type)
	}
}

// AccessRequestPayload 是 access.request 的载荷。
type AccessRequestPayload struct {
	RequestID  string `json:"request_id"`
	AgentID    string `json:"agent_id,omitempty"`
	SessionKey string `json:"session_key,omitempty"`
	TurnID     string `json:"turn_id,omitempty"`
	Tool       string `json:"tool,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	// ChatID 是触发该工具调用的 Pico 会话，可据此归属任务/会话。
	ChatID         string         `json:"chat_id,omitempty"`
	Resource       Resource       `json:"resource"`
	Ops            []Op           `json:"ops"`
	ArgsDigest     string         `json:"args_digest,omitempty"`
	Args           map[string]any `json:"args,omitempty"`
	Risk           string         `json:"risk,omitempty"`
	Reason         string         `json:"reason,omitempty"`
	TTLHintSeconds int            `json:"ttl_hint_seconds,omitempty"`
}

// AccessDecisionPayload 是 access.decision 的载荷。
type AccessDecisionPayload struct {
	RequestID string `json:"request_id"`
	// Decision 取值 approve 或 deny。
	Decision string `json:"decision"`
	// Scope 是租约作用域（once|turn|session|ttl）。
	Scope string `json:"scope,omitempty"`
	// Note 是审批人备注（拒绝原因等，展示给模型）。
	Note string `json:"note,omitempty"`
	// Lease 是 Server 用 security.approval.lease_key 签名的租约；
	// approve 时必须存在，否则失败关闭。
	Lease *Lease `json:"lease,omitempty"`
}

// AccessCancelPayload 是 access.cancel 的载荷。
type AccessCancelPayload struct {
	RequestID string `json:"request_id,omitempty"`
	LeaseID   string `json:"lease_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// IsApprove 报告决策载荷是否为批准。
func (p AccessDecisionPayload) IsApprove() bool {
	return strings.EqualFold(strings.TrimSpace(p.Decision), "approve")
}

// NewAccessRequestFrame 构造 access.request 帧。
func NewAccessRequestFrame(req Request, ttlHintSeconds int) (Frame, error) {
	payload := AccessRequestPayload{
		RequestID:      req.ID,
		AgentID:        req.AgentID,
		SessionKey:     req.SessionKey,
		TurnID:         req.TurnID,
		Tool:           req.Tool,
		ToolCallID:     req.ToolCallID,
		ChatID:         req.ChatID,
		Resource:       req.Resource,
		Ops:            append([]Op(nil), req.Ops...),
		ArgsDigest:     req.ArgsDigest,
		Args:           req.Args,
		Risk:           string(req.Risk),
		Reason:         req.Reason,
		TTLHintSeconds: ttlHintSeconds,
	}
	frame, err := NewFrame(FrameAccessRequest, payload)
	if err != nil {
		return Frame{}, err
	}
	frame.ID = req.ID
	return frame, nil
}

// NewAccessDecisionFrame 构造 access.decision 帧（Server/测试使用）。
func NewAccessDecisionFrame(payload AccessDecisionPayload) (Frame, error) {
	frame, err := NewFrame(FrameAccessDecision, payload)
	if err != nil {
		return Frame{}, err
	}
	frame.ID = payload.RequestID
	return frame, nil
}

// NewAccessCancelFrame 构造 access.cancel 帧。
func NewAccessCancelFrame(payload AccessCancelPayload) (Frame, error) {
	frame, err := NewFrame(FrameAccessCancel, payload)
	if err != nil {
		return Frame{}, err
	}
	if payload.RequestID != "" {
		frame.ID = payload.RequestID
	}
	return frame, nil
}

// SetSession 设置帧的会话 ID（审批帧只接受同一会话的回复）。
func (f *Frame) SetSession(sessionID string) {
	if f == nil {
		return
	}
	f.SessionID = strings.TrimSpace(sessionID)
}

// marshalPayload 把载荷结构编码为 map。
func marshalPayload(payload any) (map[string]any, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("编码访问控制帧 payload 失败：%w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("解码访问控制帧 payload 失败：%w", err)
	}
	return out, nil
}

// randomToken 生成 n 字节随机数的十六进制串。
func randomToken(n int) string {
	if n <= 0 {
		n = 8
	}
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand 失败极罕见；退化为固定前缀 + 时间戳由调用方兜底。
		return "fallback-" + hex.EncodeToString([]byte("chagent-access"))
	}
	return hex.EncodeToString(buf)
}

// errFrameSessionMismatch 表示审批帧会话不匹配（防跨会话伪造/复用）。
var errFrameSessionMismatch = errors.New("访问控制帧会话不匹配")
