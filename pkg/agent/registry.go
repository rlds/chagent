package agent

import (
	"sync"
	"sync/atomic"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/routing"
	"github.com/rlds/chagent/pkg/tools"
)

// AgentRegistry 管理多个 agent 实例并将消息路由到它们。
//
// 并发/生命周期契约（T-CONC-03）：
//   - cfg/agents/resolver 的读写由 mu 保护；GetAgent/ListAgentIDs 等可以在
//     任意 goroutine 中并发调用。
//   - 热重载（AgentLoop.ReloadProviderAndConfig）会创建新 registry 并原子替换
//     旧 registry；在途回合仍持有旧 *AgentInstance（及其 Tools/Sessions）。
//     因此旧 registry 必须通过 retire + 租约延迟 Close：最后一个在途回合
//     释放租约后才真正关闭会话存储等资源，而不是在替换瞬间关闭。
//   - Close 幂等；retire 后仍可调用 GetAgent 等只读方法（旧的 agent 对象在
//     最后一个回合结束前始终有效）。
type AgentRegistry struct {
	cfg      *config.Config
	agents   map[string]*AgentInstance
	resolver *routing.RouteResolver
	mu       sync.RWMutex

	// 生命周期租约：reload 换入新 registry 后，旧 registry 只标记 retired；
	// 最后一个租约释放时才真正 Close。这保证在途回合使用旧 agent/工具期间
	// 不会有资源被关闭，同时避免每次 reload 都泄漏旧 registry。
	lifecycleMu sync.Mutex
	leases      int
	retired     bool
	closed      atomic.Bool
	closeOnce   sync.Once
	// retireCleanups 在 registry 真正关闭（最后一个在途回合释放租约）后执行。
	// 用于延迟关闭与旧 registry 绑定的运行时资源（例如旧 MCP manager）。
	retireCleanups []func()
}

// NewAgentRegistry 根据配置创建注册表，并实例化所有 agent。
func NewAgentRegistry(
	cfg *config.Config,
	provider providers.LLMProvider,
) *AgentRegistry {
	registry := &AgentRegistry{
		cfg:      cfg,
		agents:   make(map[string]*AgentInstance),
		resolver: routing.NewRouteResolver(cfg),
	}

	agentConfigs := cfg.Agents.List
	if len(agentConfigs) == 0 {
		implicitAgent := &config.AgentConfig{
			ID:      "main",
			Default: true,
		}
		instance := NewAgentInstance(implicitAgent, &cfg.Agents.Defaults, cfg, provider)
		if instance.SessionInitErr != nil {
			logger.ErrorCF("agent", "Refusing to register implicit main agent: session store unavailable",
				map[string]any{"error": instance.SessionInitErr.Error()})
		} else {
			instance.registry = registry
			registry.agents["main"] = instance
		}
		logger.InfoCF("agent", "Created implicit main agent (no agents.list configured)", nil)
	} else {
		for i := range agentConfigs {
			ac := &agentConfigs[i]
			id := routing.NormalizeAgentID(ac.ID)
			instance := NewAgentInstance(ac, &cfg.Agents.Defaults, cfg, provider)
			if instance.SessionInitErr != nil {
				logger.ErrorCF("agent", "Refusing to register agent: session store unavailable",
					map[string]any{"agent_id": id, "error": instance.SessionInitErr.Error()})
				continue
			}
			instance.registry = registry
			registry.agents[id] = instance
			logger.InfoCF("agent", "Registered agent",
				map[string]any{
					"agent_id":  id,
					"name":      ac.Name,
					"workspace": instance.Workspace,
					"model":     instance.Model,
				})
		}
	}

	for _, instance := range registry.agents {
		if instance.ContextBuilder != nil {
			instance.ContextBuilder.WithAgentDiscovery(instance.ID, registry.ListSpawnableAgents)
		}
	}

	return registry
}

// GetAgent 返回给定 ID 对应的 agent 实例。
func (r *AgentRegistry) GetAgent(agentID string) (*AgentInstance, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id := routing.NormalizeAgentID(agentID)
	agent, ok := r.agents[id]
	return agent, ok
}

// acquireTurnLease 登记一个正在使用本 registry 的回合。
//
// 调用方必须在回合结束后配对调用 releaseTurnLease。只有经 runAgentLoop
// 执行的完整回合（LLM 调用 + 工具批 + 收尾）持有租约，使 reload 可以在
// 不阻塞在途回合的前提下延迟关闭旧 registry。
func (r *AgentRegistry) acquireTurnLease() {
	if r == nil {
		return
	}
	r.lifecycleMu.Lock()
	r.leases++
	r.lifecycleMu.Unlock()
}

// tryAcquireTurnLease 尝试登记一个在途回合租约；registry 已退役或已关闭时
// 返回 false，且不改变租约计数。
//
// “检查退役状态 + 登记租约”与 retire 在同一把 lifecycleMu 下完成，因此二者
// 不会交错：要么本方法先登记（retire 看到租约而延迟关闭），要么 retire 先
// 退役（本方法看到退役而拒绝）。调用方在返回 false 时必须从当前 registry
// 重新解析 agent，而不是继续使用即将被回收的实例。
func (r *AgentRegistry) tryAcquireTurnLease() bool {
	if r == nil {
		return false
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.retired || r.closed.Load() {
		return false
	}
	r.leases++
	return true
}

// releaseTurnLease 释放一个回合租约；若 registry 已退役且无在途回合，则关闭。
func (r *AgentRegistry) releaseTurnLease() {
	if r == nil {
		return
	}
	r.lifecycleMu.Lock()
	if r.leases > 0 {
		r.leases--
	}
	closeNow := r.retired && r.leases == 0
	r.lifecycleMu.Unlock()
	if closeNow {
		r.closeRetired()
	}
}

// retire 把 registry 标记为退役（reload 已换入新 registry）。
// 若此刻没有在途回合则立即关闭；否则由最后一个 releaseTurnLease 关闭。
func (r *AgentRegistry) retire() {
	if r == nil {
		return
	}
	r.lifecycleMu.Lock()
	r.retired = true
	closeNow := r.leases == 0
	r.lifecycleMu.Unlock()
	if closeNow {
		r.closeRetired()
	}
}

func (r *AgentRegistry) closeRetired() {
	if r == nil {
		return
	}
	// 注意：这里不能再调用 Close()——Close 内部使用同一个 closeOnce，
	// 在 Once.Do 的回调里再次 Do 同一个 sync.Once 会永久阻塞。
	r.closeOnce.Do(func() {
		logger.InfoCF("agent", "Closing retired agent registry", map[string]any{
			"agents": len(r.ListAgentIDs()),
		})
		r.closeAgentsLocked()
	})
}

// lifecycleSnapshot 返回租约/退役/关闭状态（供测试与诊断使用）。
func (r *AgentRegistry) lifecycleSnapshot() (leases int, retired, closed bool) {
	if r == nil {
		return 0, false, false
	}
	r.lifecycleMu.Lock()
	leases, retired = r.leases, r.retired
	r.lifecycleMu.Unlock()
	return leases, retired, r.closed.Load()
}

// isClosed 报告 registry 是否已关闭（供测试与诊断使用）。
func (r *AgentRegistry) isClosed() bool {
	if r == nil {
		return false
	}
	return r.closed.Load()
}

// ResolveRoute 确定由哪个 agent 处理规范化后的入站上下文。
func (r *AgentRegistry) ResolveRoute(inbound bus.InboundContext) routing.ResolvedRoute {
	return r.resolver.ResolveRoute(inbound)
}

// ListAgentIDs 返回所有已注册的 agent ID。
func (r *AgentRegistry) ListAgentIDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make([]string, 0, len(r.agents))
	for id := range r.agents {
		ids = append(ids, id)
	}
	return ids
}

func (r *AgentRegistry) allowedMCPServers() map[string]struct{} {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if len(r.agents) == 0 {
		return nil
	}

	union := make(map[string]struct{})
	for _, agent := range r.agents {
		if agent == nil {
			continue
		}
		if agent.MCPServerAllowlist == nil {
			return nil
		}
		for serverName := range agent.MCPServerAllowlist {
			union[serverName] = struct{}{}
		}
	}

	return union
}

// CanSpawnSubagent 检查 parentAgentID 是否允许生成 targetAgentID。
func (r *AgentRegistry) CanSpawnSubagent(parentAgentID, targetAgentID string) bool {
	parent, ok := r.GetAgent(parentAgentID)
	if !ok {
		return false
	}
	return agentAllowsSubagent(parent, routing.NormalizeAgentID(targetAgentID))
}

func agentAllowsSubagent(parent *AgentInstance, targetNorm string) bool {
	if parent == nil || parent.Subagents == nil || parent.Subagents.AllowAgents == nil {
		return false
	}
	for _, allowed := range parent.Subagents.AllowAgents {
		if allowed == "*" {
			return true
		}
		if routing.NormalizeAgentID(allowed) == targetNorm {
			return true
		}
	}
	return false
}

func agentHasSpawnTool(agent *AgentInstance) bool {
	if agent == nil || agent.Tools == nil {
		return false
	}
	// 委派族已合并：spawn 被 subagent{async:true} 取代，是否暴露对等 agent
	// 发现由统一的 subagent 工具是否存在决定。
	_, ok := agent.Tools.Get("subagent")
	return ok
}

// ForEachTool 对所有 agent 中以给定名称注册的每个工具调用 fn。
// 这适合在注册表构建完成后向工具传播依赖（例如
// MediaStore）。
func (r *AgentRegistry) ForEachTool(name string, fn func(tools.Tool)) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, agent := range r.agents {
		if t, ok := agent.Tools.Get(name); ok {
			fn(t)
		}
	}
}

// Close 释放所有已注册 agent 持有的资源。它可由 AgentLoop.Close（当前
// registry）与退役路径（旧 registry）调用，因此必须幂等：并发/重复调用
// 只执行一次关闭。
func (r *AgentRegistry) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(r.closeAgentsLocked)
}

// addRetireCleanup 注册一个在 registry 关闭时执行的清理函数。
// registry 已关闭时立即执行，避免资源泄漏。
func (r *AgentRegistry) addRetireCleanup(cleanup func()) {
	if r == nil || cleanup == nil {
		return
	}
	r.lifecycleMu.Lock()
	if r.closed.Load() {
		r.lifecycleMu.Unlock()
		cleanup()
		return
	}
	r.retireCleanups = append(r.retireCleanups, cleanup)
	r.lifecycleMu.Unlock()
}

// runRetireCleanups 执行并清空延迟清理函数（幂等：closeOnce 保证只调用一次）。
func (r *AgentRegistry) runRetireCleanups() {
	if r == nil {
		return
	}
	r.lifecycleMu.Lock()
	cleanups := r.retireCleanups
	r.retireCleanups = nil
	r.lifecycleMu.Unlock()
	for _, cleanup := range cleanups {
		cleanup()
	}
}

// closeAgentsLocked 执行实际的关闭；调用方负责保证只执行一次（closeOnce）。
func (r *AgentRegistry) closeAgentsLocked() {
	r.closed.Store(true)
	r.mu.RLock()
	agents := make([]*AgentInstance, 0, len(r.agents))
	for _, agent := range r.agents {
		agents = append(agents, agent)
	}
	r.mu.RUnlock()
	for _, agent := range agents {
		if agent == nil {
			continue
		}
		if err := agent.Close(); err != nil {
			logger.WarnCF("agent", "Failed to close agent",
				map[string]any{"agent_id": agent.ID, "error": err.Error()})
		}
	}
	r.runRetireCleanups()
}

// GetDefaultAgent 返回默认 agent 实例。
func (r *AgentRegistry) GetDefaultAgent() *AgentInstance {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if id := r.defaultAgentIDLocked(); id != "" {
		if agent, ok := r.agents[id]; ok {
			return agent
		}
	}
	for id := range r.agents {
		return r.agents[id]
	}
	return nil
}
