package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rlds/chagent/pkg/mcp"
	"github.com/rlds/chagent/pkg/tools"
)

const (
	secretResolveToolName     = "resolve_secrets"
	preferredSecretMCPServer  = "commonMCP"
	skillSecretResolveTimeout = 30 * time.Second
)

// skillSecretToolCaller 抽象 MCP 工具调用能力，便于对解析与错误处理做单测。
type skillSecretToolCaller interface {
	CallTool(
		ctx context.Context,
		serverName, toolName string,
		arguments map[string]any,
	) (*sdkmcp.CallToolResult, error)
	GetServers() map[string]*mcp.ServerConnection
}

type skillSecretResolvePayload struct {
	Environment  string            `json:"environment"`
	Secrets      map[string]string `json:"secrets"`
	ResolvedKeys []string          `json:"resolved_keys"`
	MissingKeys  []string          `json:"missing_keys"`
}

// newSkillSecretResolver 复用当前 MCP 连接（commonMCP）调用 resolve_secrets，
// 返回值仅交给 ExecTool 注入子进程环境，不进入模型上下文或落盘。
func newSkillSecretResolver(manager *mcp.Manager) tools.SkillSecretResolver {
	return func(ctx context.Context, req tools.SkillSecretRequest) (map[string]string, error) {
		if manager == nil {
			return nil, fmt.Errorf("密钥解析连接尚未初始化")
		}
		return resolveSkillSecretsViaMCP(ctx, manager, req)
	}
}

func resolveSkillSecretsViaMCP(
	ctx context.Context,
	caller skillSecretToolCaller,
	req tools.SkillSecretRequest,
) (map[string]string, error) {
	if caller == nil {
		return nil, fmt.Errorf("密钥解析连接尚未初始化")
	}
	serverName, err := selectSecretResolverServer(caller)
	if err != nil {
		return nil, err
	}

	arguments := map[string]any{
		"skill_name": req.SkillName,
		"scopes":     append([]string(nil), req.Scopes...),
	}
	if req.Environment != "" {
		arguments["environment"] = req.Environment
	}
	if req.SessionID != "" {
		arguments["session_id"] = req.SessionID
	}
	if len(req.RequiredEnv) > 0 {
		arguments["required_env"] = append([]string(nil), req.RequiredEnv...)
	}
	if len(req.OptionalEnv) > 0 {
		arguments["optional_env"] = append([]string(nil), req.OptionalEnv...)
	}

	resolveCtx, cancel := context.WithTimeout(ctx, skillSecretResolveTimeout)
	defer cancel()
	result, err := caller.CallTool(resolveCtx, serverName, secretResolveToolName, arguments)
	if err != nil {
		return nil, fmt.Errorf("调用密钥服务失败：%w", err)
	}
	payload, err := parseSkillSecretResolveResult(result)
	if err != nil {
		return nil, err
	}
	if payload.Secrets == nil {
		return map[string]string{}, nil
	}
	return payload.Secrets, nil
}

func selectSecretResolverServer(caller skillSecretToolCaller) (string, error) {
	servers := caller.GetServers()
	if len(servers) == 0 {
		return "", fmt.Errorf("未找到可用的密钥解析 MCP 连接（请启用 commonMCP）")
	}
	// 优先使用平台约定的 commonMCP；其它名称仅在显式暴露 resolve_secrets 时兜底。
	if conn, ok := servers[preferredSecretMCPServer]; ok && conn != nil {
		if len(conn.Tools) == 0 || connectionHasTool(conn, secretResolveToolName) {
			return preferredSecretMCPServer, nil
		}
	}
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		conn := servers[name]
		if conn != nil && connectionHasTool(conn, secretResolveToolName) {
			return name, nil
		}
	}
	return "", fmt.Errorf("未找到提供 %s 的 MCP 连接（请检查 commonMCP 配置）", secretResolveToolName)
}

func connectionHasTool(conn *mcp.ServerConnection, name string) bool {
	if conn == nil {
		return false
	}
	for _, tool := range conn.Tools {
		if tool != nil && tool.Name == name {
			return true
		}
	}
	return false
}

func parseSkillSecretResolveResult(result *sdkmcp.CallToolResult) (*skillSecretResolvePayload, error) {
	if result == nil {
		return nil, fmt.Errorf("密钥服务返回空结果")
	}
	if result.NeedsInput() {
		return nil, fmt.Errorf("密钥服务要求交互输入，当前运行器不支持")
	}
	text := firstMCPTextContent(result)
	if result.IsError {
		message := strings.TrimSpace(text)
		if message == "" {
			message = "未知错误"
		}
		return nil, fmt.Errorf("密钥服务返回错误：%s", message)
	}

	var raw []byte
	if result.StructuredContent != nil {
		var err error
		raw, err = json.Marshal(result.StructuredContent)
		if err != nil {
			return nil, fmt.Errorf("密钥解析响应无法编码")
		}
	} else {
		raw = []byte(strings.TrimSpace(text))
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("密钥解析响应为空")
	}
	var payload skillSecretResolvePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		// 不回显原始响应，避免异常响应中夹带密钥进入错误信息。
		return nil, fmt.Errorf("密钥解析响应格式无效")
	}
	return &payload, nil
}

func firstMCPTextContent(result *sdkmcp.CallToolResult) string {
	if result == nil {
		return ""
	}
	for _, content := range result.Content {
		if text, ok := content.(*sdkmcp.TextContent); ok {
			if trimmed := strings.TrimSpace(text.Text); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}
