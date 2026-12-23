// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package agent

import (
	"context"
	"fmt"
	"slices"
	"sync"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/mcp"
	skillsmcp "github.com/rlds/chagent/pkg/mcp/extensions/skills"
	"github.com/rlds/chagent/pkg/skills"
	"github.com/rlds/chagent/pkg/tools"
	mcpresources "github.com/rlds/chagent/pkg/tools/mcpresources"
)

type mcpRuntime struct {
	// initMu 串行化 MCP 初始化与 reload 重置。不能使用 sync.Once：reset 在
	// 重新赋值 sync.Once 时会与并发 init 竞争（data race），且重复初始化可能
	// 泄漏第二个 manager（T-CONC-03）。初始化期间持有的 registry/cfg 快照
	// 保证 tools/list_changed 回调不会把旧 server 的工具注册进新 registry。
	initMu      sync.Mutex
	initialized bool

	mu      sync.Mutex
	manager *mcp.Manager
	initErr error
}

func (r *mcpRuntime) reset() *mcp.Manager {
	r.initMu.Lock()
	defer r.initMu.Unlock()

	r.mu.Lock()
	manager := r.manager
	r.manager = nil
	r.initErr = nil
	r.initialized = false
	r.mu.Unlock()
	return manager
}

func (r *mcpRuntime) setManager(manager *mcp.Manager) {
	r.mu.Lock()
	r.manager = manager
	r.initErr = nil
	r.mu.Unlock()
}

func (r *mcpRuntime) setInitErr(err error) {
	r.mu.Lock()
	r.initErr = err
	r.mu.Unlock()
}

func (r *mcpRuntime) getInitErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.initErr
}

func (r *mcpRuntime) takeManager() *mcp.Manager {
	r.initMu.Lock()
	defer r.initMu.Unlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	manager := r.manager
	r.manager = nil
	return manager
}

func (r *mcpRuntime) hasManager() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.manager != nil
}

func (r *mcpRuntime) getManager() *mcp.Manager {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.manager
}

// ensureMCPInitialized 只加载一次 MCP 服务器/工具，使 Run() 路径与直接调用
// agent 模式共用同一条初始化路径。
//
// 并发契约（T-CONC-03）：初始化与 reset 由 initMu 串行化；一次初始化只会
// 产生一个 manager。初始化开始时对 cfg/registry 取快照，后续注册（含
// tools/list_changed 回调）始终写回该快照对应的 registry，因此 reload 之后
// 旧 manager 的迟到回调不会污染新 registry，也不会与 al.cfg/al.registry 的
// 替换产生 data race。
func (al *AgentLoop) ensureMCPInitialized(ctx context.Context) error {
	if al == nil {
		return nil
	}
	cfg := al.GetConfig()
	registry := al.GetRegistry()
	if cfg == nil || registry == nil {
		return nil
	}
	// MCP Skills Beta（T31-032）：默认关闭。显式关闭/回滚时清除可能残留的
	// 远端技能源，确保技能目录与加载行为回到纯本地状态；已清除时为快速空操作。
	skillsActive := cfg.Tools.MCP.MCPSkillsEnabled() &&
		cfg.Tools.IsToolEnabled("mcp") &&
		cfg.Tools.MCP.Active() &&
		len(cfg.Tools.MCP.Servers) > 0
	if !skillsActive {
		for _, agentID := range registry.ListAgentIDs() {
			agent, ok := registry.GetAgent(agentID)
			if !ok || agent.ContextBuilder == nil {
				continue
			}
			if agent.ContextBuilder.MCPSkillSourceCount() == 0 {
				continue
			}
			agent.ContextBuilder.AttachMCPSkillSources(nil, true)
		}
	}
	if !cfg.Tools.IsToolEnabled("mcp") {
		return nil
	}

	if cfg.Tools.MCP.Servers == nil || len(cfg.Tools.MCP.Servers) == 0 {
		logger.WarnCF("agent", "MCP is enabled but no servers are configured, skipping MCP initialization", nil)
		return nil
	}

	mcpCfg := filterMCPConfigServers(cfg.Tools.MCP, registry.allowedMCPServers())
	if mcpCfg.Servers == nil || len(mcpCfg.Servers) == 0 {
		logger.InfoCF(
			"agent",
			"No MCP servers selected after applying per-agent mcpServers allowlists",
			nil,
		)
		return nil
	}

	findValidServer := false
	for _, serverCfg := range mcpCfg.Servers {
		if serverCfg.Enabled {
			findValidServer = true
		}
	}
	if !findValidServer {
		logger.WarnCF("agent", "MCP is enabled but no valid servers are configured, skipping MCP initialization", nil)
		return nil
	}

	runtime := &al.mcp
	// initMu 覆盖整个初始化：reload 的 reset 会等待在途初始化结束，避免
	// “reset 清空后旧初始化又把 manager 写回来”导致泄漏或重复加载。
	runtime.initMu.Lock()
	defer runtime.initMu.Unlock()
	// 等锁期间 reload 可能已换入新 registry；此时旧快照的初始化必须放弃，
	// 否则 MCP 工具会被注册进已退役的 registry（新 registry 反而缺工具）。
	if al.GetRegistry() != registry {
		return runtime.getInitErr()
	}
	if !runtime.initialized {
		runtime.initialized = true

		mcpManager := mcp.NewManager(mcp.WithRuntimeEvents(al.runtimeEvents))

		defaultAgent := registry.GetDefaultAgent()
		workspacePath := cfg.WorkspacePath()
		if defaultAgent != nil && defaultAgent.Workspace != "" {
			workspacePath = defaultAgent.Workspace
		}

		if err := mcpManager.LoadFromMCPConfig(ctx, mcpCfg, workspacePath); err != nil {
			runtime.setInitErr(fmt.Errorf("failed to load MCP servers: %w", err))
			logger.WarnCF("agent", "Failed to load MCP servers, MCP tools will not be available",
				map[string]any{
					"error": err.Error(),
				})
			if closeErr := mcpManager.Close(); closeErr != nil {
				logger.ErrorCF("agent", "Failed to close MCP manager",
					map[string]any{
						"error": closeErr.Error(),
					})
			}
			return runtime.getInitErr()
		}

		// 加载期间可能发生 reload（它会在本函数返回后 reset 并重新初始化）。
		// 放弃向已过期的 registry 注册工具，避免新旧 registry 工具集合分叉。
		if al.GetRegistry() != registry {
			if closeErr := mcpManager.Close(); closeErr != nil {
				logger.WarnCF("agent", "Failed to close stale MCP manager during reload",
					map[string]any{"error": closeErr.Error()})
			}
			return runtime.getInitErr()
		}

		// 执行技能脚本前由运行器复用当前 MCP 连接读取密钥，仅注入 exec 子进程环境。
		// 不新增配置项、不改配置页面流程；未允许访问该 MCP 连接的 Agent 不绑定。
		if resolverServer, selectErr := selectSecretResolverServer(mcpManager); selectErr == nil {
			resolver := newSkillSecretResolver(mcpManager)
			for _, agentID := range registry.ListAgentIDs() {
				agent, ok := registry.GetAgent(agentID)
				if !ok || agent == nil || !agent.AllowsMCPServer(resolverServer) {
					continue
				}
				if execToolValue, ok := agent.Tools.Get("exec"); ok {
					if execTool, ok := execToolValue.(*tools.ExecTool); ok {
						execTool.SetSkillSecretResolver(resolver)
					}
				}
			}
		}

		// 为所有 agent 注册 MCP 工具
		servers := mcpManager.GetServers()
		uniqueTools := 0
		totalRegistrations := 0
		agentIDs := registry.ListAgentIDs()
		agentCount := len(agentIDs)
		registeredByServer := make(map[string]map[string]map[string]struct{}, len(servers))
		var resyncMu sync.Mutex

		for serverName, conn := range servers {
			// 判断该服务器的工具是否应延迟加载（隐藏）。
			// 服务器级别的 "deferred" 字段优先于全局 Discovery.Enabled。
			serverCfg := mcpCfg.Servers[serverName]
			registerAsHidden := serverIsDeferred(cfg.Tools.MCP.Discovery.Enabled, serverCfg)
			registeredToolsByAgent := make(map[string]map[string]struct{}, len(agentIDs))

			for _, tool := range conn.Tools {
				if !mcpToolAllowed(serverCfg, tool.Name) {
					continue
				}
				uniqueTools++
				for _, agentID := range agentIDs {
					agent, ok := registry.GetAgent(agentID)
					if !ok {
						continue
					}
					if !agent.AllowsMCPServer(serverName) {
						logger.DebugCF("agent", "Skipped MCP tool registration by agent mcpServers allowlist",
							map[string]any{
								"agent_id": agentID,
								"server":   serverName,
								"tool":     tool.Name,
							})
						continue
					}

					mcpTool := tools.NewMCPTool(mcpManager, serverName, tool)
					toolName := mcpTool.Name()
					mcpTool.SetWorkspace(agent.Workspace)
					mcpTool.SetMaxInlineTextRunes(cfg.Tools.MCP.GetMaxInlineTextChars())
					mcpTool.SetEventPublisher(al.runtimeEvents)

					// 初始加载时该 server 尚无已注册工具：任何同名既有工具都
					// 视为跨 server/内核工具冲突，保留既有注册。
					if !registerMCPToolGuarded(agent, mcpTool, registerAsHidden, nil, serverName, tool.Name) {
						continue
					}

					recordRegisteredMCPTool(registeredToolsByAgent, agentID, toolName)
					totalRegistrations++
					logger.DebugCF("agent", "Registered MCP tool",
						map[string]any{
							"agent_id": agentID,
							"server":   serverName,
							"tool":     tool.Name,
							"name":     toolName,
							"deferred": registerAsHidden,
						})
				}
			}

			for _, agentID := range agentIDs {
				agent, ok := registry.GetAgent(agentID)
				if !ok {
					continue
				}
				registerMCPServerPromptContributor(
					agentID,
					agent,
					serverName,
					len(registeredToolsByAgent[agentID]),
					registerAsHidden,
				)
			}
			registeredByServer[serverName] = registeredToolsByAgent
		}

		// tools/list_changed：让各 agent 的注册表与服务器的
		// 实时工具列表保持同步。新工具会即时注册；被移除的
		// 工具会被注销，避免模型继续调用已失效的名字。
		resyncTools := func(serverName string, serverTools []*sdkmcp.Tool) {
			resyncMu.Lock()
			defer resyncMu.Unlock()
			conn, ok := mcpManager.GetServers()[serverName]
			if !ok || conn == nil {
				return
			}
			serverCfg := mcpCfg.Servers[serverName]
			registerAsHidden := serverIsDeferred(cfg.Tools.MCP.Discovery.Enabled, serverCfg)
			previous := registeredByServer[serverName]
			next := make(map[string]map[string]struct{}, len(agentIDs))
			for _, agentID := range agentIDs {
				agent, ok := registry.GetAgent(agentID)
				if !ok {
					continue
				}
				if !agent.AllowsMCPServer(serverName) {
					continue
				}
				current := make(map[string]struct{}, len(serverTools))
				for _, tool := range serverTools {
					if tool == nil || !mcpToolAllowed(serverCfg, tool.Name) {
						continue
					}
					mcpTool := tools.NewMCPTool(mcpManager, serverName, tool)
					name := mcpTool.Name()
					mcpTool.SetWorkspace(agent.Workspace)
					mcpTool.SetMaxInlineTextRunes(cfg.Tools.MCP.GetMaxInlineTextChars())
					mcpTool.SetEventPublisher(al.runtimeEvents)
					// previous 中的同名工具是本 server 自己注册的，允许原位更新；
					// 其余同名工具属于冲突（其他 server/内核），保留既有注册。
					if !registerMCPToolGuarded(agent, mcpTool, registerAsHidden, previous[agentID], serverName, tool.Name) {
						continue
					}
					current[name] = struct{}{}
				}
				for stale := range previous[agentID] {
					if _, keep := current[stale]; !keep {
						agent.Tools.Unregister(stale)
					}
				}
				next[agentID] = current
				registerMCPServerPromptContributor(agentID, agent, serverName, len(current), registerAsHidden)
			}
			registeredByServer[serverName] = next
			logger.InfoCF("agent", "Re-synced MCP tools after list_changed",
				map[string]any{"server": serverName, "tool_count": len(serverTools), "agents": len(next)})
		}
		mcpManager.SetToolListChangedHandler(resyncTools)

		// 兜底 reconcile：tools/list_changed 可能正好落在
		// LoadFromMCPConfig 与 SetToolListChangedHandler 之间，此时 manager
		// 已刷新 conn.Tools，但 agent 级回调尚未安装；安装后按最新列表再对账一次。
		for serverName, conn := range mcpManager.GetServers() {
			if conn == nil || len(conn.Tools) == 0 {
				continue
			}
			resyncMu.Lock()
			needsResync := false
			for _, agentID := range agentIDs {
				previous := registeredByServer[serverName][agentID]
				if len(previous) != len(conn.Tools) {
					needsResync = true
					break
				}
				for _, tool := range conn.Tools {
					if tool == nil {
						continue
					}
					name := tools.NewMCPTool(mcpManager, serverName, tool).Name()
					if _, ok := previous[name]; !ok {
						needsResync = true
						break
					}
				}
				if needsResync {
					break
				}
			}
			resyncMu.Unlock()
			if needsResync {
				resyncTools(serverName, conn.Tools)
			}
		}
		logger.InfoCF("agent", "MCP tools registered successfully",
			map[string]any{
				"server_count":        len(servers),
				"unique_tools":        uniqueTools,
				"total_registrations": totalRegistrations,
				"agent_count":         agentCount,
			})

		// 仅在 MCP discovery 启用时才注册统一的 tool_search 发现工具。
		// 旧的 use_bm25/use_regex 配置项不再决定注册与否：单个工具同时支持
		// bm25（默认）与 regex 两种 mode，旧项按“安全忽略”处理。
		if cfg.Tools.MCP.Active() && cfg.Tools.MCP.Discovery.Enabled {
			ttl := cfg.Tools.MCP.Discovery.TTL
			if ttl <= 0 {
				ttl = 5 // 默认值
			}

			maxSearchResults := cfg.Tools.MCP.Discovery.MaxSearchResults
			if maxSearchResults <= 0 {
				maxSearchResults = 5 // 默认值
			}

			logger.InfoCF("agent", "Initializing tool discovery", map[string]any{
				"tool": tools.ToolSearchToolName, "ttl": ttl, "max_results": maxSearchResults,
			})

			for _, agentID := range agentIDs {
				agent, ok := registry.GetAgent(agentID)
				if !ok {
					continue
				}
				if !agentHasDiscoverableMCPServers(cfg, agent.MCPServerAllowlist) {
					continue
				}

				agent.Tools.Register(tools.NewToolSearchTool(agent.Tools, ttl, maxSearchResults))
			}
		}

		// 在同一个已连接的管理器之上提供只读的 MCP 资源工具。
		// 按 agent 分别注册，因此工作区与每个 agent 的工具白名单依然生效。
		if cfg.Tools.MCPResources.IsEnabled() {
			for _, agentID := range agentIDs {
				agent, ok := registry.GetAgent(agentID)
				if !ok {
					continue
				}
				mcpresources.Register(
					agent.Tools,
					mcpManager,
					mcpresources.WithWorkspace(agent.Workspace),
				)
			}
			logger.InfoCF("agent", "Registered MCP resource tools",
				map[string]any{"agents": len(agentIDs)})
		}

		// MCP Skills Beta（T31-032）：只有开关开启、且 server 在 server/discover
		// 声明 io.modelcontextprotocol/skills 时才挂载远端技能源；未声明/旧协议
		// 的 server 静默跳过，本地 Skills 不受影响。按 agent 的 mcpServers 白名单
		// 过滤，避免越权访问该 Agent 未授权的 server。
		if cfg.Tools.MCP.MCPSkillsEnabled() {
			skillClients := skillsmcp.NewClients(mcpManager, cfg.Tools.MCP.Skills)
			if len(skillClients) == 0 {
				// 重新初始化后没有任何 server 声明扩展：清除上一轮可能残留的来源。
				for _, agentID := range agentIDs {
					agent, ok := registry.GetAgent(agentID)
					if !ok || agent.ContextBuilder == nil {
						continue
					}
					agent.ContextBuilder.AttachMCPSkillSources(nil, true)
				}
			} else {
				serverNames := make([]string, 0, len(skillClients))
				for serverName := range skillClients {
					serverNames = append(serverNames, serverName)
				}
				slices.Sort(serverNames)

				for _, agentID := range agentIDs {
					agent, ok := registry.GetAgent(agentID)
					if !ok || agent.ContextBuilder == nil {
						continue
					}
					sources := make([]skills.RemoteSource, 0, len(serverNames))
					for _, serverName := range serverNames {
						if !agent.AllowsMCPServer(serverName) {
							continue
						}
						sources = append(sources, skillClients[serverName])
					}
					agent.ContextBuilder.AttachMCPSkillSources(
						sources, cfg.Tools.MCP.Skills.LocalFirstEnabled())
				}
				logger.InfoCF("agent", "Attached MCP skill sources to agents", map[string]any{
					"servers": serverNames,
					"agents":  len(agentIDs),
				})
			}
		}

		runtime.setManager(mcpManager)
	}

	return runtime.getInitErr()
}

func registerMCPServerPromptContributor(
	agentID string,
	agent *AgentInstance,
	serverName string,
	toolCount int,
	registerAsHidden bool,
) {
	if agent == nil || agent.ContextBuilder == nil || toolCount <= 0 {
		return
	}
	if err := agent.ContextBuilder.RegisterPromptContributor(mcpServerPromptContributor{
		serverName: serverName,
		toolCount:  toolCount,
		deferred:   registerAsHidden,
	}); err != nil {
		logger.WarnCF("agent", "Failed to register MCP prompt contributor",
			map[string]any{
				"agent_id": agentID,
				"server":   serverName,
				"error":    err.Error(),
			})
	}
}

func recordRegisteredMCPTool(
	registeredToolsByAgent map[string]map[string]struct{},
	agentID, toolName string,
) {
	if registeredToolsByAgent[agentID] == nil {
		registeredToolsByAgent[agentID] = make(map[string]struct{})
	}
	registeredToolsByAgent[agentID][toolName] = struct{}{}
}

// registerMCPToolGuarded 注册 MCP 工具并处理同名冲突。
//
// owned 是本 server 之前已注册的工具名集合：命中时可原位覆盖（例如
// tools/list_changed 后的 schema 更新）；未命中且注册表中已有同名工具时，
// 说明另一个 server/内核工具规范化后撞名，此时保留既有注册并输出 WARN，
// 避免后者静默覆盖前者导致模型调用语义变化。
func registerMCPToolGuarded(
	agent *AgentInstance,
	mcpTool *tools.MCPTool,
	registerAsHidden bool,
	owned map[string]struct{},
	serverName, rawToolName string,
) bool {
	if agent == nil || agent.Tools == nil || mcpTool == nil {
		return false
	}
	name := mcpTool.Name()
	if _, isOwned := owned[name]; !isOwned && agent.Tools.HasRegistered(name) {
		logger.WarnCF("agent", "MCP 工具名冲突，保留已注册工具并跳过",
			map[string]any{
				"agent_id": agent.ID,
				"server":   serverName,
				"tool":     rawToolName,
				"name":     name,
			})
		return false
	}
	if registerAsHidden {
		agent.Tools.RegisterHidden(mcpTool)
	} else {
		agent.Tools.Register(mcpTool)
	}
	return agent.Tools.HasRegistered(name)
}

func toolRegistryIncludes(registry *tools.ToolRegistry, name string) bool {
	if registry == nil {
		return false
	}
	return registry.HasRegistered(name)
}

func filterMCPConfigServers(
	mcpCfg config.MCPConfig,
	allowed map[string]struct{},
) config.MCPConfig {
	if allowed == nil {
		return mcpCfg
	}

	filtered := mcpCfg
	filtered.Servers = make(map[string]config.MCPServerConfig)
	normalizedAllowed := make(map[string]struct{}, len(allowed))
	for serverName := range allowed {
		name := normalizeMCPServerName(serverName)
		if name == "" {
			continue
		}
		normalizedAllowed[name] = struct{}{}
	}
	for serverName, serverCfg := range mcpCfg.Servers {
		if _, ok := normalizedAllowed[normalizeMCPServerName(serverName)]; ok {
			filtered.Servers[serverName] = serverCfg
		}
	}

	return filtered
}

func agentHasDiscoverableMCPServers(cfg *config.Config, allowed map[string]struct{}) bool {
	if cfg == nil || !cfg.Tools.MCP.Active() || !cfg.Tools.MCP.Discovery.Enabled {
		return false
	}

	filtered := filterMCPConfigServers(cfg.Tools.MCP, allowed)
	for _, serverCfg := range filtered.Servers {
		if serverCfg.Enabled && serverIsDeferred(cfg.Tools.MCP.Discovery.Enabled, serverCfg) {
			return true
		}
	}

	return false
}

// serverIsDeferred 报告某个 MCP 服务器的工具是否应注册为隐藏
// （延迟加载/发现模式）。
//
// 服务器级别的 Deferred 字段优先于全局 discoveryEnabled 默认值。
// 当 Deferred 为 nil 时，回退使用 discoveryEnabled。
// mcpToolAllowed 按 servers.<name>.allow_tools / deny_tools 过滤 MCP 原始工具名。
// allow_tools 非空时仅允许列表内工具；deny_tools 命中的工具一律不注册。
func mcpToolAllowed(serverCfg config.MCPServerConfig, toolName string) bool {
	if len(serverCfg.AllowTools) > 0 {
		allowed := false
		for _, name := range serverCfg.AllowTools {
			if name == toolName || name == "*" {
				allowed = true
				break
			}
		}
		if !allowed {
			return false
		}
	}
	for _, name := range serverCfg.DenyTools {
		if name == toolName {
			return false
		}
	}
	return true
}

func serverIsDeferred(discoveryEnabled bool, serverCfg config.MCPServerConfig) bool {
	if !discoveryEnabled {
		return false
	}
	if serverCfg.Deferred != nil {
		return *serverCfg.Deferred
	}
	return true
}
