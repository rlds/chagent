// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rlds/chagent/pkg/logger"
)

// FrameRouter 把访问控制帧路由到具体通道（pico/pico_client）。
// channel 为回合通道名，chatID 为回合 chatID；实现必须快速返回错误
// （无连接时立即失败，调用方据此失败关闭）。
type FrameRouter interface {
	SendAccessFrame(ctx context.Context, channel string, chatID string, frame Frame) error
}

// ChatApprover 是可选的聊天内降级审批（T31-084 接入；契约 §8.5）。
// 实现方负责发布“允许/拒绝”问题并把用户回答转成 approved；
// 无实现时聊天降级按拒绝处理（失败关闭）。
type ChatApprover interface {
	ApproveAccess(ctx context.Context, req Request, code string) (approved bool, note string, err error)
}

// BrokerOptions 是审批 broker 构造参数。
type BrokerOptions struct {
	// Router 是审批帧发送通道（pico 转发）。
	Router FrameRouter
	// Timeout 是审批等待超时（默认 120s）。
	Timeout time.Duration
	// Leases 是租约校验/存储（approve 时必须提供）。
	Leases *LeaseStore
	// Audit 是审计器（可为 nil）。
	Audit *Audit
	// Approver 是聊天降级审批实现（可为 nil）。
	Approver ChatApprover
	// Now 是可注入时钟。
	Now func() time.Time
}

// brokerResult 是一次审批的最终结果。
type brokerResult struct {
	decision Decision
	lease    *Lease
	err      error
}

// pendingApproval 是一次等待中的审批请求。
type pendingApproval struct {
	request Request
	frame   Frame
	// expectedSessionID 是从 chatID 推导的 pico 会话 ID，用于回复会话绑定校验。
	expectedSessionID string
	sentAt            time.Time
	resultCh          chan brokerResult
}

// Broker 是阻塞式审批 broker（复用既有 question broker 的模式）：
//   - 每个请求最多一个 pending，重复注册失败（不排队，避免死锁）；
//   - deliver/cancel 在同一把锁内完成“移除 pending + 通知等待方”，
//     不会出现 pending 已移除但结果未送达的窗口；
//   - 超时/取消/通道关闭一律失败关闭（deny），绝不静默放行；
//   - 决策帧幂等：重复/过期回复被忽略，不会二次放行。
type Broker struct {
	mu      sync.Mutex
	pending map[string]*pendingApproval
	// processed 记录已处理请求的完成时间，用于幂等丢弃重复决策。
	processed     map[string]time.Time
	processedKeys []string
	closed        bool

	router   FrameRouter
	timeout  time.Duration
	leases   *LeaseStore
	audit    *Audit
	approver ChatApprover
	now      func() time.Time
}

// maxProcessedRequestIDs 是幂等表的容量上限（FIFO 淘汰）。
const maxProcessedRequestIDs = 512

// NewBroker 创建审批 broker。
func NewBroker(opts BrokerOptions) *Broker {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Broker{
		pending:   make(map[string]*pendingApproval),
		processed: make(map[string]time.Time),
		router:    opts.Router,
		timeout:   timeout,
		leases:    opts.Leases,
		audit:     opts.Audit,
		approver:  opts.Approver,
		now:       now,
	}
}

// SetRouter 替换审批帧路由器（配置/通道重载使用）。
func (b *Broker) SetRouter(router FrameRouter) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.router = router
	b.mu.Unlock()
}

// SetTimeout 更新审批等待超时（配置热重载使用）。
func (b *Broker) SetTimeout(timeout time.Duration) {
	if b == nil {
		return
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	b.mu.Lock()
	b.timeout = timeout
	b.mu.Unlock()
}

// Pending 返回当前等待中的审批数量。
func (b *Broker) Pending() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending)
}

// Ask 通过 Server 审批通道（pico access.request）阻塞等待决策。
//
// 返回：
//   - (allow, lease, nil)：审批通过且租约校验/消耗成功；
//   - (deny, nil, nil)：审批被拒绝；
//   - (deny, nil, err)：超时/取消/无通道/租约无效等失败关闭原因。
func (b *Broker) Ask(ctx context.Context, req Request) (Decision, *Lease, error) {
	if b == nil {
		return Decision{Kind: DecisionDeny, Reason: ErrNoApprovalChannel.Error()}, nil, ErrNoApprovalChannel
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(req.ID) == "" {
		req.ID = NewRequestID()
	}
	frame, frameErr := NewAccessRequestFrame(req, int(b.timeout/time.Second))
	if frameErr != nil {
		return Decision{Kind: DecisionDeny, Reason: frameErr.Error()}, nil, frameErr
	}
	pending, registerErr := b.register(req, frame)
	if registerErr != nil {
		return Decision{Kind: DecisionDeny, Reason: registerErr.Error()}, nil, registerErr
	}

	b.auditEvent(Event{
		EventType:  EventRequest,
		RequestID:  req.ID,
		AgentID:    req.AgentID,
		SessionKey: req.SessionKey,
		TurnID:     req.TurnID,
		Tool:       req.Tool,
		ToolCallID: req.ToolCallID,
		Resource:   resourcePtr(req.Resource),
		Ops:        append([]Op(nil), req.Ops...),
		Risk:       string(req.Risk),
		Reason:     req.Reason,
		ArgsDigest: req.ArgsDigest,
	})

	router := b.currentRouter()
	if router == nil {
		b.finishPending(req.ID)
		return b.denyResult(req, ErrNoApprovalChannel, "无审批通道")
	}
	sendCtx, sendCancel := context.WithTimeout(ctx, 5*time.Second)
	sendErr := router.SendAccessFrame(sendCtx, req.Channel, req.ChatID, frame)
	sendCancel()
	if sendErr != nil {
		b.finishPending(req.ID)
		b.auditEvent(Event{
			EventType: EventDeny, RequestID: req.ID, AgentID: req.AgentID,
			SessionKey: req.SessionKey, Tool: req.Tool, ToolCallID: req.ToolCallID,
			Resource: resourcePtr(req.Resource), Ops: append([]Op(nil), req.Ops...),
			Decision: string(DecisionDeny), Error: ErrCodeNoChannel,
			Reason: "审批帧发送失败：" + sendErr.Error(),
		})
		return Decision{Kind: DecisionDeny, Reason: "审批通道不可用：" + sendErr.Error()}, nil,
			fmt.Errorf("%w：%v", ErrNoApprovalChannel, sendErr)
	}

	timer := time.NewTimer(b.timeout)
	defer timer.Stop()
	select {
	case result := <-pending.resultCh:
		return result.decision, result.lease, result.err
	case <-timer.C:
		b.cancelPending(req.ID, "timeout")
		b.auditEvent(Event{
			EventType: EventDeny, RequestID: req.ID, AgentID: req.AgentID,
			SessionKey: req.SessionKey, Tool: req.Tool, ToolCallID: req.ToolCallID,
			Resource: resourcePtr(req.Resource), Ops: append([]Op(nil), req.Ops...),
			Decision: string(DecisionDeny), Error: ErrCodeApprovalTimeout,
			Reason: "审批超时",
		})
		return Decision{Kind: DecisionDeny, Reason: ErrApprovalTimeout.Error()}, nil, ErrApprovalTimeout
	case <-ctx.Done():
		b.cancelPending(req.ID, "context canceled")
		return Decision{Kind: DecisionDeny, Reason: ErrApprovalCanceled.Error()}, nil,
			fmt.Errorf("%w：%v", ErrApprovalCanceled, ctx.Err())
	case <-b.closedSignal():
		return Decision{Kind: DecisionDeny, Reason: ErrBrokerClosed.Error()}, nil, ErrBrokerClosed
	}
}

// AskChat 通过聊天降级通道阻塞等待用户确认（无 Server 签发的租约）。
// approved 时返回 allow 且 lease 为 nil：仅本次调用有效，不产生可复用租约。
func (b *Broker) AskChat(ctx context.Context, req Request) (Decision, *Lease, error) {
	if b == nil {
		return Decision{Kind: DecisionDeny, Reason: ErrNoApprovalChannel.Error()}, nil, ErrNoApprovalChannel
	}
	approver := b.currentApprover()
	if approver == nil {
		return b.denyResult(req, ErrNoApprovalChannel, "未配置聊天降级审批")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(req.ID) == "" {
		req.ID = NewRequestID()
	}
	code := strings.ToUpper(randomToken(3))
	askCtx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	approved, note, err := approver.ApproveAccess(askCtx, req, code)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			b.auditEvent(Event{
				EventType: EventDeny, RequestID: req.ID, AgentID: req.AgentID,
				SessionKey: req.SessionKey, Tool: req.Tool, Resource: resourcePtr(req.Resource),
				Ops: append([]Op(nil), req.Ops...), Decision: string(DecisionDeny),
				Error: ErrCodeApprovalTimeout, Reason: "聊天审批超时",
			})
			return Decision{Kind: DecisionDeny, Reason: ErrApprovalTimeout.Error()}, nil, ErrApprovalTimeout
		}
		return b.denyResult(req, ErrNoApprovalChannel, "聊天审批失败："+err.Error())
	}
	if !approved {
		reason := "用户拒绝了本次授权"
		if strings.TrimSpace(note) != "" {
			reason += "：" + note
		}
		b.auditEvent(Event{
			EventType: EventDecision, RequestID: req.ID, AgentID: req.AgentID,
			SessionKey: req.SessionKey, Tool: req.Tool, Resource: resourcePtr(req.Resource),
			Ops: append([]Op(nil), req.Ops...), Decision: string(DecisionDeny), Reason: reason,
		})
		return Decision{Kind: DecisionDeny, Reason: reason}, nil, ErrApprovalDenied
	}
	b.recordProcessed(req.ID)
	b.auditEvent(Event{
		EventType: EventDecision, RequestID: req.ID, AgentID: req.AgentID,
		SessionKey: req.SessionKey, Tool: req.Tool, Resource: resourcePtr(req.Resource),
		Ops: append([]Op(nil), req.Ops...), Decision: string(DecisionAllow),
		Reason: "聊天确认（一次性，仅本次调用有效）",
	})
	return Decision{Kind: DecisionAllow, Reason: "聊天确认放行（仅本次）"}, nil, nil
}

// HandleFrame 处理下行 access.decision / access.cancel 帧。
// 未知/过期/重复帧被安全忽略并记录审计，不会触发二次放行。
func (b *Broker) HandleFrame(ctx context.Context, frame Frame) {
	if b == nil || frame.Validate() != nil {
		return
	}
	_ = ctx
	switch frame.Type {
	case FrameAccessDecision:
		b.handleDecisionFrame(frame)
	case FrameAccessCancel:
		b.handleCancelFrame(frame)
	}
}

// handleDecisionFrame 处理审批决策。
func (b *Broker) handleDecisionFrame(frame Frame) {
	var payload AccessDecisionPayload
	if err := frame.DecodePayload(&payload); err != nil {
		logPolicyWarning("忽略无法解析的 access.decision 帧", map[string]any{"error": err.Error()})
		return
	}
	requestID := strings.TrimSpace(payload.RequestID)
	if requestID == "" {
		return
	}
	b.mu.Lock()
	pending, ok := b.pending[requestID]
	if !ok {
		_, alreadyProcessed := b.processed[requestID]
		b.mu.Unlock()
		if alreadyProcessed {
			// 幂等：重复决策只丢弃，不产生第二次授权。
			return
		}
		logPolicyWarning("忽略无 pending 的 access.decision 帧", map[string]any{"request_id": requestID})
		return
	}
	if expected := pending.expectedSessionID; expected != "" && frame.SessionID != "" && frame.SessionID != expected {
		// 跨会话伪造/复用回复：失败关闭，且不能让等待方拿到零值结果。
		delete(b.pending, requestID)
		b.mu.Unlock()
		b.auditEvent(Event{
			EventType: EventDeny, RequestID: requestID, AgentID: pending.request.AgentID,
			SessionKey: pending.request.SessionKey, Tool: pending.request.Tool,
			Resource: resourcePtr(pending.request.Resource), Decision: string(DecisionDeny),
			Error: ErrCodeApprovalDenied, Reason: errFrameSessionMismatch.Error(),
		})
		b.recordProcessed(requestID)
		b.deliver(pending, brokerResult{
			decision: Decision{Kind: DecisionDeny, Reason: errFrameSessionMismatch.Error()},
			err:      fmt.Errorf("%w：%s", ErrApprovalDenied, errFrameSessionMismatch.Error()),
		})
		return
	}
	delete(b.pending, requestID)
	b.mu.Unlock()

	if !payload.IsApprove() {
		reason := "审批被拒绝"
		if strings.TrimSpace(payload.Note) != "" {
			reason += "：" + payload.Note
		}
		b.auditEvent(Event{
			EventType: EventDecision, RequestID: requestID, AgentID: pending.request.AgentID,
			SessionKey: pending.request.SessionKey, Tool: pending.request.Tool,
			Resource: resourcePtr(pending.request.Resource), Ops: append([]Op(nil), pending.request.Ops...),
			Decision: string(DecisionDeny), Reason: reason,
		})
		b.recordProcessed(requestID)
		b.deliver(pending, brokerResult{
			decision: Decision{Kind: DecisionDeny, Reason: reason},
			err:      ErrApprovalDenied,
		})
		return
	}

	if payload.Lease == nil {
		// approve 必须携带 Server 签名租约：缺失即失败关闭。
		b.auditEvent(Event{
			EventType: EventLeaseInvalid, RequestID: requestID, AgentID: pending.request.AgentID,
			SessionKey: pending.request.SessionKey, Tool: pending.request.Tool,
			Resource: resourcePtr(pending.request.Resource), Decision: string(DecisionDeny),
			Error: ErrCodeLeaseInvalid, Reason: "approve 决策缺少租约",
		})
		b.recordProcessed(requestID)
		b.deliver(pending, brokerResult{
			decision: Decision{Kind: DecisionDeny, Reason: "审批结果缺少授权租约（失败关闭）"},
			err:      ErrLeaseInvalid,
		})
		return
	}
	lease := *payload.Lease
	if raw, err := json.Marshal(lease); err == nil {
		logger.InfoCF("access", "收到待安装租约", map[string]any{"lease": string(raw)})
	}
	if lease.RequestID != "" && lease.RequestID != requestID {
		b.deliverLeaseInvalid(pending, requestID, "租约 request_id 与请求不一致")
		return
	}
	if b.leases == nil {
		b.deliverLeaseInvalid(pending, requestID, "未配置租约存储")
		return
	}
	if installErr := b.leases.Install(lease); installErr != nil {
		b.deliverLeaseInvalid(pending, requestID, installErr.Error())
		return
	}
	// 安装后立即按请求消耗一次，确保租约绑定资源/操作/参数摘要。
	usedLease, useErr := b.leases.CheckAndUse(pending.request)
	if useErr != nil {
		b.deliverLeaseInvalid(pending, requestID, useErr.Error())
		return
	}
	b.auditEvent(Event{
		EventType: EventLease, RequestID: requestID, LeaseID: usedLease.ID,
		AgentID: pending.request.AgentID, SessionKey: pending.request.SessionKey,
		Tool: pending.request.Tool, Resource: resourcePtr(usedLease.Resource),
		Ops: append([]Op(nil), usedLease.Ops...), Decision: string(DecisionAllow),
		Reason:     "租约校验通过",
		ArgsDigest: usedLease.ArgsDigest,
	})
	b.auditEvent(Event{
		EventType: EventDecision, RequestID: requestID, LeaseID: usedLease.ID,
		AgentID: pending.request.AgentID, SessionKey: pending.request.SessionKey,
		Tool: pending.request.Tool, Resource: resourcePtr(pending.request.Resource),
		Ops: append([]Op(nil), pending.request.Ops...), Decision: string(DecisionAllow),
		Reason: "审批通过",
	})
	b.recordProcessed(requestID)
	b.deliver(pending, brokerResult{
		decision: Decision{Kind: DecisionAllow, Reason: "审批通过", LeaseID: usedLease.ID},
		lease:    usedLease,
	})
}

// deliverLeaseInvalid 交付“租约无效”的失败关闭结果。
func (b *Broker) deliverLeaseInvalid(pending *pendingApproval, requestID, reason string) {
	b.auditEvent(Event{
		EventType: EventLeaseInvalid, RequestID: requestID, AgentID: pending.request.AgentID,
		SessionKey: pending.request.SessionKey, Tool: pending.request.Tool,
		Resource: resourcePtr(pending.request.Resource), Decision: string(DecisionDeny),
		Error: ErrCodeLeaseInvalid, Reason: reason,
	})
	b.recordProcessed(requestID)
	b.deliver(pending, brokerResult{
		decision: Decision{Kind: DecisionDeny, Reason: "授权租约无效：" + reason},
		err:      fmt.Errorf("%w：%s", ErrLeaseInvalid, reason),
	})
}

// handleCancelFrame 处理取消/撤销帧。
func (b *Broker) handleCancelFrame(frame Frame) {
	var payload AccessCancelPayload
	if err := frame.DecodePayload(&payload); err != nil {
		logPolicyWarning("忽略无法解析的 access.cancel 帧", map[string]any{"error": err.Error()})
		return
	}
	reason := strings.TrimSpace(payload.Reason)
	if reason == "" {
		reason = "审批被取消"
	}
	if leaseID := strings.TrimSpace(payload.LeaseID); leaseID != "" && b.leases != nil {
		if b.leases.Revoke(leaseID) {
			b.auditEvent(Event{
				EventType: EventRevoke, LeaseID: leaseID, Decision: string(DecisionDeny),
				Reason: reason,
			})
		}
	}
	if requestID := strings.TrimSpace(payload.RequestID); requestID != "" {
		b.Cancel(requestID, reason)
	}
}

// Cancel 取消一个 pending 审批，返回是否命中。
func (b *Broker) Cancel(requestID, reason string) bool {
	if b == nil {
		return false
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return false
	}
	b.mu.Lock()
	pending, ok := b.pending[requestID]
	if !ok {
		b.mu.Unlock()
		return false
	}
	delete(b.pending, requestID)
	if strings.TrimSpace(reason) == "" {
		reason = "审批被取消"
	}
	b.mu.Unlock()
	b.auditEvent(Event{
		EventType: EventDeny, RequestID: requestID, AgentID: pending.request.AgentID,
		SessionKey: pending.request.SessionKey, Tool: pending.request.Tool,
		Resource: resourcePtr(pending.request.Resource), Decision: string(DecisionDeny),
		Error: ErrCodeApprovalDenied, Reason: reason,
	})
	b.recordProcessed(requestID)
	b.deliver(pending, brokerResult{
		decision: Decision{Kind: DecisionDeny, Reason: reason},
		err:      fmt.Errorf("%w：%s", ErrApprovalCanceled, reason),
	})
	return true
}

// CancelSession 取消某个会话的全部 pending 审批（连接关闭/停止时使用）。
func (b *Broker) CancelSession(sessionID string) int {
	if b == nil {
		return 0
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0
	}
	type target struct {
		id      string
		pending *pendingApproval
	}
	var targets []target
	b.mu.Lock()
	for id, pending := range b.pending {
		if pending.expectedSessionID == sessionID || pending.request.SessionKey == sessionID {
			targets = append(targets, target{id: id, pending: pending})
			delete(b.pending, id)
		}
	}
	b.mu.Unlock()
	for _, item := range targets {
		b.recordProcessed(item.id)
		b.auditEvent(Event{
			EventType: EventDeny, RequestID: item.id, AgentID: item.pending.request.AgentID,
			SessionKey: item.pending.request.SessionKey, Tool: item.pending.request.Tool,
			Resource: resourcePtr(item.pending.request.Resource), Decision: string(DecisionDeny),
			Error: ErrCodeApprovalDenied, Reason: "审批通道关闭",
		})
		b.deliver(item.pending, brokerResult{
			decision: Decision{Kind: DecisionDeny, Reason: "审批通道关闭，本次操作未执行"},
			err:      ErrApprovalCanceled,
		})
	}
	return len(targets)
}

// CancelAll 取消全部 pending（Stop/Close 使用），返回取消数量。
func (b *Broker) CancelAll(reason string) int {
	if b == nil {
		return 0
	}
	if strings.TrimSpace(reason) == "" {
		reason = "审批 broker 已关闭"
	}
	b.mu.Lock()
	targets := make([]*pendingApproval, 0, len(b.pending))
	ids := make([]string, 0, len(b.pending))
	for id, pending := range b.pending {
		targets = append(targets, pending)
		ids = append(ids, id)
		delete(b.pending, id)
	}
	b.mu.Unlock()
	for i, pending := range targets {
		b.recordProcessed(ids[i])
		b.deliver(pending, brokerResult{
			decision: Decision{Kind: DecisionDeny, Reason: reason},
			err:      ErrBrokerClosed,
		})
	}
	return len(targets)
}

// Close 标记 broker 已关闭并取消全部 pending；之后的 Ask 立即失败关闭。
func (b *Broker) Close() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	alreadyClosed := b.closed
	b.closed = true
	b.mu.Unlock()
	if alreadyClosed {
		return 0
	}
	return b.CancelAll("审批 broker 已关闭")
}

// register 注册一个 pending 审批。
func (b *Broker) register(req Request, frame Frame) (*pendingApproval, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, ErrBrokerClosed
	}
	if _, exists := b.pending[req.ID]; exists {
		return nil, fmt.Errorf("审批请求 %s 已存在，拒绝重复注册", req.ID)
	}
	pending := &pendingApproval{
		request:           req,
		frame:             frame,
		expectedSessionID: sessionIDFromChatID(req.ChatID),
		sentAt:            b.now(),
		resultCh:          make(chan brokerResult, 1),
	}
	b.pending[req.ID] = pending
	return pending, nil
}

// finishPending 移除 pending（不通知等待方）。
func (b *Broker) finishPending(requestID string) {
	b.mu.Lock()
	delete(b.pending, requestID)
	b.mu.Unlock()
}

// cancelPending 取消 pending 并通知等待方失败关闭。
func (b *Broker) cancelPending(requestID, reason string) {
	b.mu.Lock()
	pending, ok := b.pending[requestID]
	if ok {
		delete(b.pending, requestID)
	}
	b.mu.Unlock()
	if !ok {
		return
	}
	b.recordProcessed(requestID)
	b.deliver(pending, brokerResult{
		decision: Decision{Kind: DecisionDeny, Reason: reason},
		err:      fmt.Errorf("%w：%s", ErrApprovalCanceled, reason),
	})
}

// deliver 把结果交付给等待方（resultCh 有缓冲，交付不阻塞）。
func (b *Broker) deliver(pending *pendingApproval, result brokerResult) {
	if pending == nil {
		return
	}
	defer func() {
		// 防御：正常路径不会重复交付；关闭的 channel 重复发送会 panic。
		_ = recover()
	}()
	pending.resultCh <- result
	close(pending.resultCh)
}

// recordProcessed 记录已处理请求（幂等表；FIFO 淘汰）。
func (b *Broker) recordProcessed(requestID string) {
	if b == nil || requestID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.processed[requestID]; exists {
		return
	}
	b.processed[requestID] = b.now()
	b.processedKeys = append(b.processedKeys, requestID)
	for len(b.processedKeys) > maxProcessedRequestIDs {
		oldest := b.processedKeys[0]
		b.processedKeys = b.processedKeys[1:]
		delete(b.processed, oldest)
	}
}

// denyResult 构造失败关闭的拒绝结果并写审计。
func (b *Broker) denyResult(req Request, err error, reason string) (Decision, *Lease, error) {
	if strings.TrimSpace(reason) == "" {
		reason = err.Error()
	}
	b.auditEvent(Event{
		EventType: EventDeny, RequestID: req.ID, AgentID: req.AgentID,
		SessionKey: req.SessionKey, Tool: req.Tool, ToolCallID: req.ToolCallID,
		Resource: resourcePtr(req.Resource), Ops: append([]Op(nil), req.Ops...),
		Decision: string(DecisionDeny), Reason: reason,
	})
	return Decision{Kind: DecisionDeny, Reason: reason}, nil, err
}

// auditEvent 写审计（nil 安全）。
func (b *Broker) auditEvent(event Event) {
	if b == nil || b.audit == nil {
		return
	}
	b.audit.Record(event)
}

// currentRouter 线程安全读取路由器。
func (b *Broker) currentRouter() FrameRouter {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.router
}

// currentApprover 线程安全读取聊天审批实现。
func (b *Broker) currentApprover() ChatApprover {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.approver
}

// SetApprover 注入聊天降级审批实现（T31-084）。
func (b *Broker) SetApprover(approver ChatApprover) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.approver = approver
	b.mu.Unlock()
}

// closedSignal 返回一个当 broker 关闭时永远阻塞的通道。
// （Ask 通过 closed 标记在注册阶段失败关闭；这里仅用于等待期兜底。）
func (b *Broker) closedSignal() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	// 不持锁返回 nil 通道会永久阻塞在 select 中，是期望行为（其它分支负责超时）。
	return nil
}

// resourcePtr 返回资源指针（nil 表示空资源不写审计）。
func resourcePtr(resource Resource) *Resource {
	if resource.IsZero() {
		return nil
	}
	copy := resource
	return &copy
}

// sessionIDFromChatID 从 pico chatID 推导会话 ID（"pico:<sid>" / "pico_client:<sid>"）。
func sessionIDFromChatID(chatID string) string {
	chatID = strings.TrimSpace(chatID)
	for _, prefix := range []string{"pico:", "pico_client:"} {
		if after, ok := strings.CutPrefix(chatID, prefix); ok {
			return after
		}
	}
	return chatID
}
