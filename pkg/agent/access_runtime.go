// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/channels"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/media"
)

// 本文件实现 agent 层的访问控制运行时接线（WS5 / T31-081）：
//   - 按配置构建 pkg/access.Engine（默认 shadow，只审计不拦截）；
//   - 把审批帧路由到 pico 通道（access.request 上行）；
//   - 注册下行 access.decision/access.cancel 处理器；
//   - 在热重载时更新策略并失效租约；
//   - 提供可插拔 AccessChecker，供 T31-082/083 在工具层直接判定。

// AccessChecker 是可插拔的工具访问判定点。
//
// 默认实现委托给 pkg/access.Engine；T31-082/083 可在工具层自行调用
// Engine.Check / CheckTool 后，通过 SetAccessChecker 注入不重复判定的实现。
type AccessChecker interface {
	CheckToolAccess(ctx context.Context, call access.ToolCall) (access.Decision, *access.Lease, bool, error)
}

// accessRuntime 是 AgentLoop 持有的访问控制运行时。
type accessRuntime struct {
	engine *access.Engine
}

// accessChannelRouter 把审批帧路由到当前 ChannelManager 中对应通道。
type accessChannelRouter struct {
	al *AgentLoop
}

// accessFrameSender 由 pico 通道（gateway 与 client 模式）实现。
type accessFrameSender interface {
	SendAccessFrame(ctx context.Context, chatID string, frame access.Frame) error
}

// accessFrameHandlerSetter 由 pico 通道实现，用于注册下行帧处理器。
type accessFrameHandlerSetter interface {
	SetAccessFrameHandler(handler access.FrameHandler)
}

// accessFrameHandler 把 pico 下行帧转交给访问控制引擎。
type accessFrameHandler struct {
	al *AgentLoop
}

// HandleAccessFrame 处理 access.decision / access.cancel。
func (h *accessFrameHandler) HandleAccessFrame(ctx context.Context, frame access.Frame) {
	if h == nil || h.al == nil {
		return
	}
	if engine := h.al.AccessEngine(); engine != nil {
		engine.HandleFrame(ctx, frame)
	}
}

// HandleAccessChannelClosed 在承载审批的连接断开时取消该会话 pending（失败关闭）。
func (h *accessFrameHandler) HandleAccessChannelClosed(sessionID string) {
	if h == nil || h.al == nil {
		return
	}
	if engine := h.al.AccessEngine(); engine != nil {
		engine.HandleChannelClosed(sessionID)
	}
}

// SendAccessFrame 实现 access.FrameRouter。
func (r *accessChannelRouter) SendAccessFrame(
	ctx context.Context,
	channelName string,
	chatID string,
	frame access.Frame,
) error {
	if r == nil || r.al == nil {
		return channels.ErrSendFailed
	}
	cm := r.al.accessChannelManager.Load()
	if cm == nil {
		return channels.ErrSendFailed
	}
	channelName = strings.TrimSpace(channelName)
	var ch channels.Channel
	found := false
	if channelName != "" {
		ch, found = cm.GetChannel(channelName)
	}
	if !found {
		// 回合通道名缺失或与注册名不一致时，回退到 pico/pico_client。
		for _, fallback := range []string{config.ChannelPico, config.ChannelPicoClient} {
			if candidate, ok := cm.GetChannel(fallback); ok {
				ch = candidate
				found = true
				break
			}
		}
	}
	if !found {
		return channels.ErrSendFailed
	}
	sender, ok := ch.(accessFrameSender)
	if !ok {
		return channels.ErrSendFailed
	}
	return sender.SendAccessFrame(ctx, chatID, frame)
}

// engineAccessChecker 是默认 AccessChecker：委托给 pkg/access.Engine。
type engineAccessChecker struct {
	al *AgentLoop
}

// CheckToolAccess 实现 AccessChecker。
func (c *engineAccessChecker) CheckToolAccess(
	ctx context.Context,
	call access.ToolCall,
) (access.Decision, *access.Lease, bool, error) {
	if c == nil || c.al == nil {
		return access.Decision{Kind: access.DecisionAllow}, nil, false, nil
	}
	engine := c.al.AccessEngine()
	if engine == nil {
		return access.Decision{Kind: access.DecisionAllow, Mode: access.ModeOff}, nil, false, nil
	}
	return engine.CheckTool(ctx, call)
}

// initAccessRuntime 按配置构建访问控制引擎（NewAgentLoop 与热重载使用）。
func (al *AgentLoop) initAccessRuntime(cfg *config.Config) {
	if al == nil {
		return
	}
	if override := al.accessEngineOpt; override != nil {
		al.accessMu.Lock()
		al.accessRT = &accessRuntime{engine: override}
		al.accessOwned = false
		if al.accessCheck == nil {
			al.accessCheck = &engineAccessChecker{al: al}
		}
		al.accessMu.Unlock()
		al.bindAccessEngineToAgents(override)
		return
	}
	engine, err := access.FromConfig(cfg, access.Dependencies{
		Router:         &accessChannelRouter{al: al},
		AuditUploader:  al.accessAuditUploader,
		ChatApprover:   al.accessChatApprover,
		ExtraReadRoots: []string{media.TempDir()},
	})
	if err != nil {
		// 配置校验已在 LoadConfig 阶段完成；此处失败说明策略无法编译。
		// 无法安全判定时降级为“无访问控制”并输出 ERROR（由 T31-090/reload 诊断）。
		logger.ErrorCF("agent", "访问控制初始化失败，已禁用访问控制",
			map[string]any{"error": err.Error()})
		al.accessMu.Lock()
		al.accessRT = nil
		al.accessMu.Unlock()
		return
	}
	al.accessMu.Lock()
	al.accessRT = &accessRuntime{engine: engine}
	al.accessOwned = true
	if al.accessCheck == nil {
		al.accessCheck = &engineAccessChecker{al: al}
	}
	al.accessMu.Unlock()

	fields := map[string]any{
		"mode":          string(engine.Mode()),
		"approval_mode": engine.PolicySnapshot().ApprovalMode(),
		"grants":        engine.PolicySnapshot().GrantCount(),
	}
	if warnings := engine.PolicySnapshot().Warnings(); len(warnings) > 0 {
		fields["warnings"] = warnings
	}
	fields["revision"] = engine.PolicySnapshot().Revision()
	fields["lease_key_fp"] = leaseKeyFingerprint(engine.PolicySnapshot().LeaseKey())
	if engine.Mode() == access.ModeShadow {
		fields["note"] = "shadow 模式：只审计不拦截，存量行为不变"
	}
	al.bindAccessEngineToAgents(engine)
	logger.InfoCF("agent", "访问控制已初始化", fields)
}

// bindAccessEngineToAgents 把访问控制引擎注入当前 registry 的所有 AgentInstance，
// 供 T31-082/083 的工具层在构造/执行时取得（懒读取字段）。
func (al *AgentLoop) bindAccessEngineToAgents(engine *access.Engine) {
	if al == nil {
		return
	}
	registry := al.GetRegistry()
	if registry == nil {
		return
	}
	for _, agentID := range registry.ListAgentIDs() {
		if agent, ok := registry.GetAgent(agentID); ok {
			agent.AccessEngine = engine
		}
	}
}

// reloadAccessRuntime 在配置热重载后更新策略/租约（引擎不存在时补建）。
func (al *AgentLoop) reloadAccessRuntime(cfg *config.Config) {
	if al == nil {
		return
	}
	engine := al.AccessEngine()
	if engine == nil {
		al.initAccessRuntime(cfg)
		return
	}
	if err := engine.UpdateConfig(cfg); err != nil {
		logger.ErrorCF("agent", "访问控制策略重载失败，保留旧策略",
			map[string]any{"error": err.Error()})
	} else {
		snapshot := engine.PolicySnapshot()
		logger.InfoCF("agent", "访问控制策略已重载", map[string]any{
			"mode":         string(engine.Mode()),
			"grants":       snapshot.GrantCount(),
			"revision":     snapshot.Revision(),
			"lease_key_fp": leaseKeyFingerprint(snapshot.LeaseKey()),
		})
	}
	// registry 已替换：把引擎重新绑定到新 AgentInstance，供工具层读取。
	al.bindAccessEngineToAgents(engine)
}

// closeAccessRuntime 关闭访问控制引擎（取消 pending 审批、撤销租约、关闭审计）。
func (al *AgentLoop) closeAccessRuntime() {
	if al == nil {
		return
	}
	al.accessMu.Lock()
	rt := al.accessRT
	owned := al.accessOwned
	al.accessRT = nil
	al.accessMu.Unlock()
	if rt == nil || rt.engine == nil || !owned {
		return
	}
	if err := rt.engine.Close(); err != nil {
		logger.WarnCF("agent", "关闭访问控制引擎失败", map[string]any{"error": err.Error()})
	}
}

// AccessEngine 返回当前访问控制引擎（未启用时为 nil）。
// T31-082/083 的文件工具与 exec_program 可直接用它在工具层判定。
func (al *AgentLoop) AccessEngine() *access.Engine {
	if al == nil {
		return nil
	}
	al.accessMu.RLock()
	defer al.accessMu.RUnlock()
	if al.accessRT == nil {
		return nil
	}
	return al.accessRT.engine
}

// SetAccessChecker 注入可插拔的工具访问判定实现（nil 表示恢复默认实现）。
func (al *AgentLoop) SetAccessChecker(checker AccessChecker) {
	if al == nil {
		return
	}
	al.accessMu.Lock()
	if checker == nil {
		al.accessCheck = &engineAccessChecker{al: al}
	} else {
		al.accessCheck = checker
	}
	al.accessMu.Unlock()
}

// currentAccessChecker 返回当前判定实现（默认为引擎委托）。
func (al *AgentLoop) currentAccessChecker() AccessChecker {
	if al == nil {
		return nil
	}
	al.accessMu.RLock()
	defer al.accessMu.RUnlock()
	if al.accessCheck == nil {
		return nil
	}
	return al.accessCheck
}

// accessRequiresSerialExecution 报告访问控制是否要求工具串行执行。
// enforce 模式下审批是阻塞的且需要与工具执行保持顺序，因此禁用并发批次；
// shadow/off 模式保持既有并发批次能力（只审计，不影响性能）。
func (al *AgentLoop) accessRequiresSerialExecution() bool {
	engine := al.AccessEngine()
	return engine != nil && engine.Mode() == access.ModeEnforce
}

// wireAccessFrameHandlers 把下行访问控制帧处理器注册到已启用的 pico 通道。
func (al *AgentLoop) wireAccessFrameHandlers(cm *channels.Manager) {
	if al == nil || cm == nil {
		return
	}
	handler := &accessFrameHandler{al: al}
	wired := 0
	for _, name := range cm.GetEnabledChannels() {
		ch, ok := cm.GetChannel(name)
		if !ok {
			continue
		}
		setter, ok := ch.(accessFrameHandlerSetter)
		if !ok {
			continue
		}
		setter.SetAccessFrameHandler(handler)
		wired++
	}
	if wired > 0 {
		logger.DebugCF("agent", "访问控制帧处理器已注册", map[string]any{"channels": wired})
	}
}

// MarkToolAccessGatedAtToolLayer 声明指定工具已在工具层自行完成访问控制判定
// （T31-082/083 接入时调用）。agent 层 Gate 对这些工具直接跳过，避免同一请求
// 被判定两次（尤其一次性租约会被首次消耗导致工具层误拒绝）。
func (al *AgentLoop) MarkToolAccessGatedAtToolLayer(tools ...string) {
	if al == nil {
		return
	}
	al.accessMu.Lock()
	defer al.accessMu.Unlock()
	if al.accessToolLayerGated == nil {
		al.accessToolLayerGated = make(map[string]struct{}, len(tools))
	}
	for _, tool := range tools {
		name := strings.TrimSpace(tool)
		if name == "" {
			continue
		}
		al.accessToolLayerGated[name] = struct{}{}
	}
}

// isToolAccessGatedAtToolLayer 报告工具是否已在工具层完成判定。
func (al *AgentLoop) isToolAccessGatedAtToolLayer(tool string) bool {
	if al == nil {
		return false
	}
	al.accessMu.RLock()
	defer al.accessMu.RUnlock()
	if len(al.accessToolLayerGated) == 0 {
		return false
	}
	_, ok := al.accessToolLayerGated[tool]
	return ok
}

// checkToolAccess 是 agent 层工具执行前的统一判定入口。
// 返回 (decision, lease, governed, err)；governed=false 表示该工具不受管辖。
func (al *AgentLoop) checkToolAccess(
	ctx context.Context,
	ts *turnState,
	toolName string,
	toolArgs map[string]any,
	toolCallID string,
) (access.Decision, *access.Lease, bool, error) {
	checker := al.currentAccessChecker()
	if checker == nil || ts == nil || ts.agent == nil {
		return access.Decision{Kind: access.DecisionAllow}, nil, false, nil
	}
	if al.isToolAccessGatedAtToolLayer(toolName) {
		// 该工具已在工具层自行 Gate（T31-082/083），agent 层不再重复判定。
		return access.Decision{Kind: access.DecisionAllow, Mode: access.ModeOff}, nil, false, nil
	}
	call := access.ToolCall{
		Tool:       toolName,
		Args:       toolArgs,
		AgentID:    executionReportAgentNickname(ts.agent),
		Workspace:  ts.agent.Workspace,
		SessionKey: ts.sessionKey,
		TurnID:     ts.turnID,
		Channel:    ts.channel,
		ChatID:     ts.chatID,
		ToolCallID: toolCallID,
	}
	// MCP 工具名是扁平化后的 mcp_<server>_<tool>，不能可靠反解；
	// 从注册的 MCPTool 读取真实来源，供审批资源/授权精确匹配。
	if strings.HasPrefix(strings.ToLower(toolName), "mcp_") {
		call.MCPServer, call.MCPTool = resolveMCPOrigin(ts.agent, al.cfg, toolName)
	}
	return checker.CheckToolAccess(ctx, call)
}

// leaseKeyFingerprint 返回租约密钥指纹（只用于诊断，不泄露密钥）。
func leaseKeyFingerprint(key []byte) string {
	if len(key) == 0 {
		return ""
	}
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:8])
}
