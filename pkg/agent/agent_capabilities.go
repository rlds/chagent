package agent

import (
	"context"
	"os"
	"strings"
	"time"
)

// CapabilitySnapshot 是 Client/Server 可读取的 Agent 真实运行能力快照。
// 工具和 MCP 数据来自当前进程的 registry/manager，而不是静态配置文件。
type CapabilitySnapshot struct {
	AgentType    string                `json:"agent_type"`
	Version      string                `json:"version"`
	Model        string                `json:"model"`
	Workspace    string                `json:"workspace"`
	PID          int                   `json:"pid"`
	Tools        []string              `json:"tools"`
	Skills       []CapabilitySkill     `json:"skills"`
	MCPServers   []CapabilityMCPServer `json:"mcp_servers"`
	ReadPaths    []string              `json:"read_paths"`
	WritePaths   []string              `json:"write_paths"`
	ReportedAt   time.Time             `json:"reported_at"`
	MCPInitError string                `json:"mcp_init_error,omitempty"`
	// MaxParallelTurns 是本进程实际加载的并发轮次上限；
	// ActiveSessions 是当前有活动 Turn 的会话数。用于发布/运维核对
	// “配置允许并行”与“实际并行”是否一致。
	MaxParallelTurns int `json:"max_parallel_turns"`
	ActiveSessions   int `json:"active_sessions"`
	// InboundIdempotent 表示入站 message_id 幂等：Client 在连接异常后可以安全
	// 用同一 message_id 重投，服务端只回 ack、不重复执行。Client 用它决定是否
	// 对 1006/EOF 做自动重投（旧 Agent 不支持时必须保守处理）。
	InboundIdempotent bool `json:"inbound_idempotent"`
	// 以下 5 个 pico 能力字段为**纯新增**：新 Client 据此决定是否启用
	// 单连接多路复用/ack/幂等重投；旧 Client 忽略未知字段。
	PicoMultiplex       bool `json:"pico_multiplex"`
	PicoPayloadSession  bool `json:"pico_payload_session"`
	PicoMonitorFallback bool `json:"pico_monitor_fallback"`
	PicoAck             bool `json:"pico_ack"`
	PicoInboundDedupe   bool `json:"pico_inbound_dedupe"`
	// MaxActiveTurns/ActiveTurns 是活跃 LLM 预算（内部常量 OptimalActiveTurns）
	// 及其当前占用，用于观测"入口并行"与"真正执行"是否一致。
	MaxActiveTurns int `json:"max_active_turns"`
	ActiveTurns    int `json:"active_turns"`
	// Security 是外部访问控制（WS5 / T31-081）的真实运行能力快照。
	// 纯新增字段：旧 Client/Server 忽略；新 Client 据此决定审批通道可用性。
	Security *CapabilitySecurity `json:"security,omitempty"`
}

// AccessControlCapabilityVersion 是 chagent 访问控制协议/能力版本。
const AccessControlCapabilityVersion = 2

// CapabilitySecurity 是访问控制能力快照（供 Client/Server 灰度与展示）。
type CapabilitySecurity struct {
	// AccessControlVersion 是访问控制能力版本（当前 2）。
	AccessControlVersion int `json:"access_control_version"`
	// Mode 是生效灰度模式（shadow|enforce|off）。
	Mode string `json:"mode"`
	// ExternalDefault 是工作区外默认决策（deny|ask）。
	ExternalDefault string `json:"external_default"`
	// ApprovalMode 是审批模式（chat|server|off）。
	ApprovalMode string `json:"approval_mode"`
	// Grants 是编译后的授权条目数量。
	Grants int `json:"grants"`
	// ActiveLeases 是当前有效租约数量。
	ActiveLeases int `json:"active_leases"`
	// AccessFrames 表示支持 pico access.request/decision/cancel 帧。
	AccessFrames bool `json:"access_frames"`
	// DesktopEnabled 是电脑操作占位状态（本任务恒为 false，仅预留）。
	DesktopEnabled bool `json:"desktop_enabled"`
}

type CapabilitySkill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source,omitempty"`
}

type CapabilityMCPServer struct {
	Name      string   `json:"name"`
	Connected bool     `json:"connected"`
	Tools     []string `json:"tools"`
}

// CapabilitySnapshot 返回当前 AgentLoop 实际加载的工具、MCP 工具和路径权限。
// MCP 初始化在首次调用时完成，以便启动上报不只包含静态 builtin tools。
func (al *AgentLoop) CapabilitySnapshot(ctx context.Context) CapabilitySnapshot {
	snapshot := CapabilitySnapshot{
		ReportedAt:          time.Now(),
		PID:                 os.Getpid(),
		InboundIdempotent:   true,
		PicoMultiplex:       true,
		PicoPayloadSession:  true,
		PicoMonitorFallback: true,
		PicoAck:             true,
		PicoInboundDedupe:   true,
		MaxActiveTurns:      OptimalActiveTurns,
	}
	if al == nil {
		return snapshot
	}
	cfg := al.GetConfig()
	if cfg != nil {
		snapshot.Version = cfg.BuildInfo.Version
		snapshot.Model = cfg.Agents.Defaults.ModelName
		snapshot.Workspace = cfg.WorkspacePath()
		snapshot.ReadPaths = append([]string{}, cfg.Tools.AllowReadPaths...)
		snapshot.WritePaths = append([]string{}, cfg.Tools.AllowWritePaths...)
		snapshot.MaxParallelTurns = al.turnSlots.Limit()
	}
	if engine := al.AccessEngine(); engine != nil {
		policy := engine.PolicySnapshot()
		security := &CapabilitySecurity{
			AccessControlVersion: AccessControlCapabilityVersion,
			Mode:                 string(engine.Mode()),
			AccessFrames:         true,
			DesktopEnabled:       false,
		}
		if policy != nil {
			security.ExternalDefault = string(policy.ExternalDefault())
			security.ApprovalMode = policy.ApprovalMode()
			security.Grants = policy.GrantCount()
			security.DesktopEnabled = cfg != nil && cfg.Security.Desktop.Enabled
		}
		if leases := engine.Leases(); leases != nil {
			security.ActiveLeases = leases.Count()
		}
		snapshot.Security = security
	}
	snapshot.ActiveSessions = al.activeSessionCount()
	if al.activeTurns != nil {
		snapshot.MaxActiveTurns = al.activeTurns.Limit()
		snapshot.ActiveTurns = al.activeTurns.Active()
	}
	if err := al.ensureMCPInitialized(ctx); err != nil {
		snapshot.MCPInitError = err.Error()
	}
	if agent := al.GetRegistry().GetDefaultAgent(); agent != nil {
		if agent.Tools != nil {
			snapshot.Tools = agent.Tools.List()
		}
		if agent.ContextBuilder != nil {
			if loader := agent.ContextBuilder.SkillLoader(); loader != nil {
				for _, skill := range loader.ListSkills() {
					if len(agent.SkillsFilter) > 0 && !containsStringFold(agent.SkillsFilter, skill.Name) {
						continue
					}
					snapshot.Skills = append(snapshot.Skills, CapabilitySkill{
						Name: skill.Name, Description: skill.Description, Source: skill.Source,
					})
				}
			}
		}
	}
	if manager := al.mcp.getManager(); manager != nil {
		for name, conn := range manager.GetServers() {
			server := CapabilityMCPServer{Name: name, Connected: conn != nil}
			if conn != nil {
				for _, tool := range conn.Tools {
					if tool != nil && tool.Name != "" {
						server.Tools = append(server.Tools, tool.Name)
					}
				}
			}
			snapshot.MCPServers = append(snapshot.MCPServers, server)
		}
	}
	return snapshot
}

// activeSessionCount 统计当前注册了活动 Turn 的会话数（含 setup 占位）。
func (al *AgentLoop) activeSessionCount() int {
	count := 0
	if al == nil {
		return 0
	}
	al.activeTurnStates.Range(func(key, value any) bool {
		count++
		return true
	})
	return count
}

func containsStringFold(values []string, target string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}
