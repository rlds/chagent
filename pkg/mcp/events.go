package mcp

import (
	"github.com/rlds/chagent/pkg/config"
	runtimeevents "github.com/rlds/chagent/pkg/events"
)

func (m *Manager) publishServerEvent(
	kind runtimeevents.Kind,
	serverName string,
	cfg config.MCPServerConfig,
	toolCount int,
	err error,
) {
	if m == nil || m.runtimeEvents == nil {
		return
	}

	severity := runtimeevents.SeverityInfo
	if err != nil {
		severity = runtimeevents.SeverityError
	}
	payload := ServerEventPayload{
		Server:    serverName,
		Type:      mcpTransportType(cfg),
		URL:       cfg.URL,
		Command:   cfg.Command,
		ToolCount: toolCount,
	}
	if err != nil {
		payload.Error = err.Error()
	}

	m.runtimeEvents.PublishNonBlocking(runtimeevents.Event{
		Kind:     kind,
		Source:   runtimeevents.Source{Component: "mcp", Name: serverName},
		Severity: severity,
		Payload:  payload,
		Attrs:    mcpServerEventAttrs(payload),
	})
}

func (m *Manager) publishToolDiscovered(serverName string, cfg config.MCPServerConfig, toolName string) {
	if m == nil || m.runtimeEvents == nil {
		return
	}
	payload := ServerEventPayload{
		Server:  serverName,
		Type:    mcpTransportType(cfg),
		URL:     cfg.URL,
		Command: cfg.Command,
		Tool:    toolName,
	}
	m.runtimeEvents.PublishNonBlocking(runtimeevents.Event{
		Kind:     runtimeevents.KindMCPToolDiscovered,
		Source:   runtimeevents.Source{Component: "mcp", Name: serverName},
		Severity: runtimeevents.SeverityInfo,
		Payload:  payload,
		Attrs:    mcpServerEventAttrs(payload),
	})
}

// publishServerConnectedEvent 发布连接成功事件，并附带协议协商结果
// （版本/era/模式/是否回退/是否无状态），供可观测面板与日志关联。
func (m *Manager) publishServerConnectedEvent(
	serverName string,
	cfg config.MCPServerConfig,
	conn *ServerConnection,
) {
	if m == nil || m.runtimeEvents == nil {
		return
	}
	payload := ServerEventPayload{
		Server:  serverName,
		Type:    mcpTransportType(cfg),
		URL:     cfg.URL,
		Command: cfg.Command,
	}
	if conn != nil {
		payload.ToolCount = len(conn.Tools)
		payload.ProtocolVersion = conn.ProtocolVersion
		payload.Era = conn.Era
		payload.ProtocolMode = conn.ProtocolMode
		payload.Fallback = conn.Fallback
		payload.Sessionless = conn.Era == MCPEraModern
	}
	m.runtimeEvents.PublishNonBlocking(runtimeevents.Event{
		Kind:     runtimeevents.KindMCPServerConnected,
		Source:   runtimeevents.Source{Component: "mcp", Name: serverName},
		Severity: runtimeevents.SeverityInfo,
		Payload:  payload,
		Attrs:    mcpServerEventAttrs(payload),
	})
}

func mcpServerEventAttrs(payload ServerEventPayload) map[string]any {
	attrs := map[string]any{}
	setMCPAttrString(attrs, "server", payload.Server)
	setMCPAttrString(attrs, "type", payload.Type)
	setMCPAttrString(attrs, "tool", payload.Tool)
	setMCPAttrString(attrs, "protocol_version", payload.ProtocolVersion)
	setMCPAttrString(attrs, "era", payload.Era)
	setMCPAttrString(attrs, "protocol_mode", payload.ProtocolMode)
	if payload.ToolCount > 0 {
		attrs["tool_count"] = payload.ToolCount
	}
	if payload.Fallback {
		attrs["fallback"] = true
		attrs["fallback_reason"] = "modern_discover_unsupported"
	}
	if payload.Sessionless {
		attrs["sessionless"] = true
	}
	setMCPAttrString(attrs, "error", payload.Error)
	return attrs
}

func setMCPAttrString(attrs map[string]any, key, value string) {
	if value != "" {
		attrs[key] = value
	}
}

func mcpTransportType(cfg config.MCPServerConfig) string {
	return config.EffectiveMCPTransportType(cfg)
}
