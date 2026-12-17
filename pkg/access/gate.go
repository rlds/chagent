// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package access

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rlds/chagent/pkg/config"
)

// Dependencies 是访问控制引擎的外部依赖（均可注入，便于测试与后续接入）。
type Dependencies struct {
	// Router 是审批帧路由（pico 通道）。为 nil 时 ask 失败关闭。
	Router FrameRouter
	// AuditUploader 是 Server 审计上报通道（可为 nil：仅本地 JSONL）。
	AuditUploader AuditUploader
	// ChatApprover 是聊天降级审批实现（可为 nil：chat 模式按拒绝处理）。
	ChatApprover ChatApprover
	// Workspace 是审计落盘根；为空时取 cfg.WorkspacePath()。
	Workspace string
	// ExtraReadRoots 是 chagent 自身管理的只读目录（例如媒体临时目录），
	// 保持既有行为在 enforce 下等价放行。
	ExtraReadRoots []string
	// Now 是可注入时钟（测试使用）。
	Now func() time.Time
}

// Engine 是访问控制引擎（PEP）：工具执行前调用 Check 得到决策。
//
// 并发语义：Check 只读快照（policy/审计器/租约存储均为并发安全），
// 仅在需要审批时阻塞等待（Broker）；UpdateConfig 原子替换策略并失效租约。
type Engine struct {
	mu             sync.RWMutex
	policy         *Policy
	extraReadRoots []string
	leases         *LeaseStore
	broker         *Broker
	audit          *Audit
	now            func() time.Time
	closed         bool
	// handoffs 保存 agent 层留下的“判定交接”，供 T31-082/083 工具层复用，
	// 避免同一请求被判定两次（尤其是会消耗一次性租约的场景）。
	handoffMu sync.RWMutex
	handoffs  *handoffStore
	// wsCache 缓存工作区 clean/real 解析结果（工具层高频判定，避免重复 realpath）。
	wsCacheMu sync.RWMutex
	wsCache   map[string]workspacePaths
}

// workspacePaths 是工作区的词法路径与 realpath。
type workspacePaths struct {
	clean string
	real  string
}

// workspacePathsFor 返回工作区 clean/real（带缓存）。
func (e *Engine) workspacePathsFor(workspace string) (string, string) {
	if e == nil || strings.TrimSpace(workspace) == "" {
		return "", ""
	}
	e.wsCacheMu.RLock()
	cached, ok := e.wsCache[workspace]
	e.wsCacheMu.RUnlock()
	if ok {
		return cached.clean, cached.real
	}
	clean, real, err := ResolvePath("", workspace)
	if err != nil {
		return "", ""
	}
	e.wsCacheMu.Lock()
	if e.wsCache == nil {
		e.wsCache = make(map[string]workspacePaths)
	}
	e.wsCache[workspace] = workspacePaths{clean: clean, real: real}
	e.wsCacheMu.Unlock()
	return clean, real
}

// FromConfig 按配置创建引擎。
//
// 缺省配置（无 security 段）时引擎处于 shadow 模式：只审计不拦截。
// 返回错误仅表示配置无法编译（非法枚举/路径等），调用方应失败关闭或降级为
// “无访问控制”（记录告警），不得静默放行外部访问。
func FromConfig(cfg *config.Config, deps Dependencies) (*Engine, error) {
	policy, err := newPolicy(cfg, deps.ExtraReadRoots)
	if err != nil {
		return nil, err
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	workspace := strings.TrimSpace(deps.Workspace)
	if workspace == "" && cfg != nil {
		workspace = cfg.WorkspacePath()
	}
	sec := config.SecurityConfig{}
	if cfg != nil {
		sec = cfg.Security
	}
	audit := NewAudit(AuditOptions{
		Workspace:     workspace,
		LocalEnabled:  sec.Audit.LocalEnabled(),
		ServerEnabled: sec.Audit.ServerEnabled(),
		Uploader:      deps.AuditUploader,
		Now:           now,
	})
	leases := NewLeaseStore(policy.LeaseKey(), now)
	leases.SetMaxTTL(policy.MaxLeaseTTL())
	leases.SetRevision(policy.Revision())
	broker := NewBroker(BrokerOptions{
		Router:   deps.Router,
		Timeout:  policy.ApprovalTimeout(),
		Leases:   leases,
		Audit:    audit,
		Approver: deps.ChatApprover,
		Now:      now,
	})
	engine := &Engine{
		policy:         policy,
		extraReadRoots: append([]string(nil), deps.ExtraReadRoots...),
		leases:         leases,
		broker:         broker,
		audit:          audit,
		now:            now,
		handoffs:       newHandoffStore(),
	}
	// 注册进程级引擎：工具层（T31-082/083）在 Execute 时懒读取。
	// 同进程存在多个引擎时以最后初始化者为准（生产为单 AgentLoop）。
	SetProcessEngine(engine)
	return engine, nil
}

// UpdateConfig 热重载配置：重建策略、更新租约密钥/TTL/版本与审批超时。
// 策略版本（security.revision）变化或密钥变化会失效全部租约。
func (e *Engine) UpdateConfig(cfg *config.Config) error {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	extraReadRoots := append([]string(nil), e.extraReadRoots...)
	e.mu.RUnlock()
	policy, err := newPolicy(cfg, extraReadRoots)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.policy = policy
	e.mu.Unlock()

	e.leases.SetKey(policy.LeaseKey())
	e.leases.SetMaxTTL(policy.MaxLeaseTTL())
	e.leases.SetRevision(policy.Revision())
	e.broker.SetTimeout(policy.ApprovalTimeout())
	// 策略变化后旧判定交接不再可信（可能与新策略/租约不符）。
	e.resetHandoffs()
	e.wsCacheMu.Lock()
	e.wsCache = make(map[string]workspacePaths)
	e.wsCacheMu.Unlock()

	workspace := ""
	if cfg != nil {
		workspace = strings.TrimSpace(cfg.WorkspacePath())
	}
	if workspace != "" {
		e.audit.SetWorkspace(workspace)
	}
	e.audit.Record(Event{
		EventType: EventPolicyChange,
		Mode:      string(policy.Mode()),
		Decision:  string(DecisionAllow),
		Reason:    "security 配置已重载",
		Detail: map[string]any{
			"revision": policy.Revision(),
			"grants":   policy.GrantCount(),
			"warnings": policy.Warnings(),
		},
	})
	return nil
}

// Check 是工具执行前的唯一判定入口。
//
// 返回值：
//   - (allow, lease, nil)：放行；lease 非 nil 表示由租约授权（已消耗一次）；
//   - (deny, nil, nil)：策略拒绝；
//   - (deny, nil, err)：审批超时/取消/无通道/租约无效等（失败关闭原因）。
//
// shadow 模式下始终返回 allow，并通过 Decision.Shadow/WouldBe 与审计记录
// “本应发生”的拒绝/审批，实现零行为变化的安全观测。
func (e *Engine) Check(ctx context.Context, req Request) (Decision, *Lease, error) {
	if e == nil {
		return Decision{Kind: DecisionAllow, Mode: ModeOff, Reason: "访问控制未初始化"}, nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.RLock()
	policy := e.policy
	leases := e.leases
	broker := e.broker
	audit := e.audit
	closed := e.closed
	now := e.now
	e.mu.RUnlock()

	if closed {
		return Decision{Kind: DecisionDeny, Mode: ModeOff, Reason: ErrEngineClosed.Error()}, nil, ErrEngineClosed
	}

	mode := ModeShadow
	if policy != nil {
		mode = policy.Mode()
	}
	if mode == ModeOff {
		// 关闭：完全恢复旧行为，不拦截、不审计。
		return Decision{Kind: DecisionAllow, Mode: ModeOff, Reason: "访问控制已关闭"}, nil, nil
	}
	started := now()
	var (
		normalized     Request
		fsPaths        []string
		workspaceClean string
		workspaceReal  string
		normErr        error
	)
	if req.preNormalized {
		// 工具层（VFS）已完成 realpath：跳过重复解析，只做最小校验。
		switch {
		case !req.NeedsOps():
			normErr = AccessFault(ErrCodePolicyInvalid, "访问请求缺少操作集")
		case ValidateResource(req.Resource) != nil:
			normErr = ValidateResource(req.Resource)
		default:
			normalized = req
			workspaceClean, workspaceReal = e.workspacePathsFor(req.Workspace)
			if req.Resource.Kind == KindFS {
				normalized.Resource.Path = filepath.Clean(req.Resource.Path)
				fsPaths = dedupPaths([]string{normalized.Resource.Path})
			}
		}
	} else {
		normalized, fsPaths, workspaceClean, workspaceReal, normErr = normalizeRequest(req)
	}
	if normErr != nil {
		decision := Decision{Kind: DecisionDeny, Mode: mode, Reason: normErr.Error()}
		recordDecision(audit, mode, req, decision, started, now, normErr)
		return decision, nil, normErr
	}
	req = normalized
	ctxEval := evalContext{
		req:            req,
		now:            now(),
		fsPaths:        fsPaths,
		workspaceClean: workspaceClean,
		workspaceReal:  workspaceReal,
	}

	// finish 统一处理 shadow/enforce 差异并写审计。
	finish := func(eval *evaluation) (Decision, *Lease, error) {
		if eval == nil {
			eval = &evaluation{kind: DecisionDeny, reason: "默认拒绝"}
		}
		if mode == ModeShadow {
			decision := Decision{
				Kind:    DecisionAllow,
				Mode:    mode,
				GrantID: eval.grantID,
				Reason:  eval.reason,
			}
			if eval.kind != DecisionAllow {
				decision.Shadow = true
				decision.WouldBe = eval.kind
				if audit != nil {
					event := Event{
						EventType:  EventDeny,
						Mode:       string(mode),
						Shadow:     true,
						RequestID:  req.ID,
						AgentID:    req.AgentID,
						SessionKey: req.SessionKey,
						TurnID:     req.TurnID,
						Tool:       req.Tool,
						ToolCallID: req.ToolCallID,
						Resource:   resourcePtr(req.Resource),
						Ops:        append([]Op(nil), req.Ops...),
						Decision:   string(DecisionAllow),
						WouldBe:    string(eval.kind),
						GrantID:    eval.grantID,
						Reason:     eval.reason,
						ArgsDigest: req.ArgsDigest,
						Risk:       string(req.Risk),
						LatencyMS:  now().Sub(started).Milliseconds(),
					}
					if eval.kind == DecisionAsk {
						event.EventType = EventRequest
					}
					audit.Record(event)
				}
			}
			return decision, nil, nil
		}
		decision := Decision{
			Kind:    eval.kind,
			Mode:    mode,
			GrantID: eval.grantID,
			Reason:  eval.reason,
		}
		switch eval.kind {
		case DecisionAllow:
			if audit != nil {
				audit.Record(Event{
					EventType:  EventUse,
					Mode:       string(mode),
					RequestID:  req.ID,
					AgentID:    req.AgentID,
					SessionKey: req.SessionKey,
					TurnID:     req.TurnID,
					Tool:       req.Tool,
					ToolCallID: req.ToolCallID,
					Resource:   resourcePtr(req.Resource),
					Ops:        append([]Op(nil), req.Ops...),
					Decision:   string(DecisionAllow),
					GrantID:    eval.grantID,
					Reason:     eval.reason,
					ArgsDigest: req.ArgsDigest,
					Risk:       string(req.Risk),
					LatencyMS:  now().Sub(started).Milliseconds(),
				})
			}
			e.recordHandoff(req, decision, nil)
			return decision, nil, nil
		case DecisionDeny:
			recordDecision(audit, mode, req, decision, started, now, ErrDenied)
			return decision, nil, nil
		}
		return decision, nil, nil
	}

	// 1) 显式拒绝（deny > 一切）。
	if hit := policy.EvaluateDeny(ctxEval); hit != nil {
		return finish(hit)
	}

	// 2) 工作区快路径（既有行为不变）。
	if hit := policy.EvaluateWorkspace(ctxEval); hit != nil {
		return finish(hit)
	}

	// 3) 系统目录保护。
	if hit := policy.EvaluateSystemPath(ctxEval); hit != nil {
		return finish(hit)
	}

	// 4) 租约（lease > grant）。
	if leases != nil {
		if lease, leaseErr := leases.CheckAndUse(req); leaseErr == nil {
			decision := Decision{
				Kind:    DecisionAllow,
				Mode:    mode,
				LeaseID: lease.ID,
				Reason:  "命中授权租约",
			}
			if audit != nil {
				audit.Record(Event{
					EventType:  EventUse,
					Mode:       string(mode),
					LeaseID:    lease.ID,
					RequestID:  req.ID,
					AgentID:    req.AgentID,
					SessionKey: req.SessionKey,
					TurnID:     req.TurnID,
					Tool:       req.Tool,
					ToolCallID: req.ToolCallID,
					Resource:   resourcePtr(req.Resource),
					Ops:        append([]Op(nil), req.Ops...),
					Decision:   string(DecisionAllow),
					Reason:     "租约使用",
					ArgsDigest: req.ArgsDigest,
				})
			}
			e.recordHandoff(req, decision, lease)
			return decision, lease, nil
		}
	}

	// 5) 配置授权。
	if hit, systemDenied := policy.EvaluateGrant(ctxEval); hit != nil {
		return finish(hit)
	} else if systemDenied {
		return finish(&evaluation{
			kind:   DecisionDeny,
			reason: "系统目录默认拒绝：需 security.allow_system_paths=true 且显式授权",
		})
	}

	// 6) 默认策略。
	def := policy.EvaluateDefault(ctxEval)
	if def.kind == DecisionAllow {
		// MCP 默认放行；其他 default=allow 场景放行并写审计。
		if audit != nil {
			audit.Record(Event{
				EventType:  EventUse,
				Mode:       string(mode),
				AgentID:    req.AgentID,
				SessionKey: req.SessionKey,
				Tool:       req.Tool,
				ToolCallID: req.ToolCallID,
				Resource:   resourcePtr(req.Resource),
				Ops:        append([]Op(nil), req.Ops...),
				Decision:   string(DecisionAllow),
				Reason:     def.reason,
				ArgsDigest: req.ArgsDigest,
				Risk:       string(req.Risk),
				LatencyMS:  now().Sub(started).Milliseconds(),
			})
		}
		decision := Decision{Kind: DecisionAllow, Mode: mode, Reason: def.reason}
		e.recordHandoff(req, decision, nil)
		return decision, nil, nil
	}
	if def.kind == DecisionDeny {
		return finish(def)
	}

	// ask：shadow 只记录；enforce 进入审批（失败关闭）。
	if mode == ModeShadow {
		return finish(def)
	}
	decision, lease, askErr := e.askApproval(ctx, policy, broker, req, started)
	if askErr != nil {
		return decision, nil, askErr
	}
	return decision, lease, nil
}

// askApproval 按审批模式阻塞等待决策（enforce 下 ask 分支）。
func (e *Engine) askApproval(
	ctx context.Context,
	policy *Policy,
	broker *Broker,
	req Request,
	started time.Time,
) (Decision, *Lease, error) {
	approvalMode := policy.ApprovalMode()
	if approvalMode == config.ApprovalModeOff {
		return denyDecision(req, ErrCodeNoChannel, "审批通道已关闭（security.approval.mode=off）", ErrNoApprovalChannel)
	}
	if broker == nil {
		return denyDecision(req, ErrCodeNoChannel, "审批 broker 未初始化", ErrNoApprovalChannel)
	}
	if req.ID == "" {
		req.ID = NewRequestID()
	}
	var (
		decision Decision
		lease    *Lease
		err      error
	)
	if approvalMode == config.ApprovalModeChat {
		decision, lease, err = broker.AskChat(ctx, req)
	} else {
		decision, lease, err = broker.Ask(ctx, req)
	}
	if err != nil {
		return decision, lease, err
	}
	if !decision.Allowed() {
		return decision, nil, nil
	}
	e.audit.Record(Event{
		EventType:  EventDecision,
		Mode:       string(policy.Mode()),
		LeaseID:    decision.LeaseID,
		RequestID:  req.ID,
		AgentID:    req.AgentID,
		SessionKey: req.SessionKey,
		TurnID:     req.TurnID,
		Tool:       req.Tool,
		ToolCallID: req.ToolCallID,
		Resource:   resourcePtr(req.Resource),
		Ops:        append([]Op(nil), req.Ops...),
		Decision:   string(DecisionAllow),
		Reason:     decision.Reason,
		LatencyMS:  e.now().Sub(started).Milliseconds(),
	})
	e.recordHandoff(req, decision, lease)
	return decision, lease, nil
}

// HandleFrame 处理下行访问控制帧（access.decision / access.cancel）。
func (e *Engine) HandleFrame(ctx context.Context, frame Frame) {
	if e == nil {
		return
	}
	e.mu.RLock()
	broker := e.broker
	e.mu.RUnlock()
	if broker == nil {
		return
	}
	broker.HandleFrame(ctx, frame)
	// access.cancel 可能只带 lease_id：broker 已处理撤销；这里兜底再检查一次，
	// 避免自定义 frame 实现遗漏。
	if frame.Type == FrameAccessCancel {
		var payload AccessCancelPayload
		if frame.DecodePayload(&payload) == nil && strings.TrimSpace(payload.LeaseID) != "" {
			e.leases.Revoke(payload.LeaseID)
		}
	}
}

// HandleChannelClosed 在审批通道连接关闭时取消该会话全部 pending（失败关闭）。
func (e *Engine) HandleChannelClosed(sessionID string) {
	if e == nil {
		return
	}
	e.mu.RLock()
	broker := e.broker
	e.mu.RUnlock()
	if broker != nil {
		broker.CancelSession(sessionID)
	}
}

// Mode 返回当前生效模式。
func (e *Engine) Mode() Mode {
	if e == nil {
		return ModeShadow
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.policy == nil {
		return ModeShadow
	}
	return e.policy.Mode()
}

// PolicySnapshot 返回当前策略快照（只读；供能力上报/诊断）。
func (e *Engine) PolicySnapshot() *Policy {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.policy
}

// Leases 返回租约存储（T31-082/083 与审批撤销使用）。
func (e *Engine) Leases() *LeaseStore {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.leases
}

// Broker 返回审批 broker。
func (e *Engine) Broker() *Broker {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.broker
}

// Audit 返回审计器。
func (e *Engine) Audit() *Audit {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.audit
}

// SetRouter 替换审批帧路由（通道管理器就绪/重建后调用）。
func (e *Engine) SetRouter(router FrameRouter) {
	if e == nil {
		return
	}
	e.mu.RLock()
	broker := e.broker
	e.mu.RUnlock()
	broker.SetRouter(router)
}

// SetChatApprover 注入聊天降级审批（T31-084）。
func (e *Engine) SetChatApprover(approver ChatApprover) {
	if e == nil {
		return
	}
	e.mu.RLock()
	broker := e.broker
	e.mu.RUnlock()
	broker.SetApprover(approver)
}

// Close 关闭引擎：取消全部 pending 审批、撤销全部租约、关闭审计。
func (e *Engine) Close() error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	broker := e.broker
	leases := e.leases
	audit := e.audit
	e.mu.Unlock()

	if broker != nil {
		broker.Close()
	}
	if leases != nil {
		leases.RevokeAll()
	}
	e.resetHandoffs()
	clearProcessEngineIf(e)
	if audit != nil {
		return audit.Close()
	}
	return nil
}

// normalizeRequest 规范化请求资源，返回路径候选与工作区规范化形式。
func normalizeRequest(req Request) (Request, []string, string, string, error) {
	if !req.NeedsOps() {
		return req, nil, "", "", AccessFault(ErrCodePolicyInvalid, "访问请求缺少操作集")
	}
	if err := ValidateResource(req.Resource); err != nil {
		return req, nil, "", "", err
	}

	var workspaceClean, workspaceReal string
	if strings.TrimSpace(req.Workspace) != "" {
		clean, real, err := ResolvePath("", req.Workspace)
		if err == nil {
			workspaceClean, workspaceReal = clean, real
		}
	}

	switch req.Resource.Kind {
	case KindFS:
		clean, real, err := ResolvePath(req.Workspace, req.Resource.Path)
		if err != nil {
			return req, nil, workspaceClean, workspaceReal, err
		}
		req.Resource.Path = real
		return req, dedupPaths([]string{clean, real, req.Resource.Path}), workspaceClean, workspaceReal, nil
	case KindProc:
		if req.Resource.Program != "" {
			req.Resource.Program = NormalizeProgram(req.Resource.Program)
		}
		return req, nil, workspaceClean, workspaceReal, nil
	default:
		return req, nil, workspaceClean, workspaceReal, nil
	}
}

// recordDecision 写一次拒绝审计。
func recordDecision(
	audit *Audit,
	mode Mode,
	req Request,
	decision Decision,
	started time.Time,
	now func() time.Time,
	err error,
) {
	if audit == nil {
		return
	}
	errorCode := ""
	if err != nil {
		errorCode = ErrCodeDenied
		var accessErr *AccessError
		if errors.As(err, &accessErr) {
			errorCode = accessErr.Code
		}
	}
	audit.Record(Event{
		EventType:  EventDeny,
		Mode:       string(mode),
		RequestID:  req.ID,
		AgentID:    req.AgentID,
		SessionKey: req.SessionKey,
		TurnID:     req.TurnID,
		Tool:       req.Tool,
		ToolCallID: req.ToolCallID,
		Resource:   resourcePtr(req.Resource),
		Ops:        append([]Op(nil), req.Ops...),
		Decision:   string(decision.Kind),
		GrantID:    decision.GrantID,
		Reason:     decision.Reason,
		ArgsDigest: req.ArgsDigest,
		Risk:       string(req.Risk),
		LatencyMS:  now().Sub(started).Milliseconds(),
		Error:      errorCode,
	})
}

// denyDecision 构造带错误码的失败关闭决策。
func denyDecision(req Request, code string, reason string, err error) (Decision, *Lease, error) {
	_ = req
	return Decision{Kind: DecisionDeny, Reason: reason}, nil, err
}

// FormatDeniedToolContent 生成模型可见的拒绝文案（含错误码，便于诊断）。
func FormatDeniedToolContent(decision Decision, err error) string {
	if err == nil && decision.Kind == DecisionDeny {
		err = ErrDenied
	}
	code := ErrCodeDenied
	message := ""
	if decision.Kind == DecisionDeny {
		message = decision.ToolVisibleReason()
	}
	if err != nil {
		var accessErr *AccessError
		if errors.As(err, &accessErr) {
			code = accessErr.Code
			if accessErr.Message != "" {
				message = accessErr.Message
			}
		} else {
			switch {
			case errors.Is(err, ErrNoApprovalChannel):
				code = ErrCodeNoChannel
			case errors.Is(err, ErrApprovalTimeout):
				code = ErrCodeApprovalTimeout
			case errors.Is(err, ErrApprovalDenied):
				code = ErrCodeApprovalDenied
			case errors.Is(err, ErrApprovalCanceled):
				code = ErrCodeApprovalDenied
			case errors.Is(err, ErrLeaseInvalid):
				code = ErrCodeLeaseInvalid
			}
			if message == "" {
				message = err.Error()
			}
		}
	}
	if message == "" {
		message = "未获授权"
	}
	return fmt.Sprintf("访问被拒绝（%s）：%s；如需授权请让用户配置 security.grants 或确认审批，不要重复申请。", code, message)
}
