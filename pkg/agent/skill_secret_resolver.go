package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/mcp"
	"github.com/rlds/chagent/pkg/tools"
)

const (
	secretResolveToolName     = "resolve_secrets"
	preferredSecretMCPServer  = "skillruntime"
	skillSecretResolveTimeout = 30 * time.Second
	// skillSecretResolveMaxAttempts 单次解析最多尝试次数：首次调用 + 一次有界重试。
	// resolve 为幂等只读操作，重试不会产生副作用。
	skillSecretResolveMaxAttempts = 2
	// secretResolveErrTextMaxRunes 日志中错误文本的最大长度，避免异常超长错误刷屏。
	secretResolveErrTextMaxRunes = 200
)

// 密钥解析错误类型（只用于日志与最终错误信息，不包含任何密钥内容）。
const (
	// secretResolveErrTypeTimeout 调用超时（context deadline exceeded）。
	secretResolveErrTypeTimeout = "timeout"
	// secretResolveErrTypeGateway 网关/传输层 5xx（rejected by transport、Bad Gateway、502/503/504）。
	secretResolveErrTypeGateway = "gateway"
	// secretResolveErrTypeCanceled 上层主动取消，不重试。
	secretResolveErrTypeCanceled = "canceled"
	// secretResolveErrTypeOther 其它错误（业务错误、连接关闭等），不重试。
	secretResolveErrTypeOther = "other"
)

// skillSecretRetryBackoff 两次尝试之间的退避时长；声明为 var 便于单测缩短。
var skillSecretRetryBackoff = 500 * time.Millisecond

// secretResolveGatewayStatusPattern 匹配网关 5xx 状态码（502/503/504），
// 要求数字前后不是单词字符，避免误匹配请求 ID 等长数字。
var secretResolveGatewayStatusPattern = regexp.MustCompile(`\b50[234]\b`)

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

// newSkillSecretResolver 复用当前 MCP 连接（skillruntime；兼容旧 commonMCP）调用 resolve_secrets，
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

	result, err := callSecretResolveTool(ctx, caller, serverName, arguments, req.SkillName)
	if err != nil {
		return nil, err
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

// callSecretResolveTool 在总预算内调用 resolve_secrets，对超时/网关类错误做一次有界重试。
// 总预算取 skillSecretResolveTimeout 与上层 ctx 剩余时间的较小值，重试与退避均不突破该上限；
// 每次尝试的耗时与错误类型都会写入日志（不含密钥）。
func callSecretResolveTool(
	ctx context.Context,
	caller skillSecretToolCaller,
	serverName string,
	arguments map[string]any,
	skillName string,
) (*sdkmcp.CallToolResult, error) {
	attemptBudget := secretResolveAttemptBudget(ctx)
	start := time.Now()
	var (
		attempts int
		lastErr  error
		lastType string
	)
	for attempts < skillSecretResolveMaxAttempts {
		attempts++
		attemptStart := time.Now()
		attemptCtx, cancel := context.WithDeadline(ctx, attemptStart.Add(attemptBudget))
		result, callErr := caller.CallTool(attemptCtx, serverName, secretResolveToolName, arguments)
		cancel()
		attemptElapsed := time.Since(attemptStart)

		if callErr == nil {
			// 服务端以 IsError 返回的错误（如服务端查询超时）同样参与归类，以决定是否重试。
			callErr = secretResolveToolResultError(result)
			if callErr == nil {
				logger.InfoCF("skill-secrets", "密钥解析调用成功", map[string]any{
					"skill":      skillName,
					"server":     serverName,
					"attempt":    fmt.Sprintf("%d/%d", attempts, skillSecretResolveMaxAttempts),
					"elapsed_ms": attemptElapsed.Milliseconds(),
				})
				return result, nil
			}
		}

		errType := classifySecretResolveError(callErr)
		lastErr, lastType = callErr, errType
		logger.WarnCF("skill-secrets", "密钥解析调用失败", map[string]any{
			"skill":      skillName,
			"server":     serverName,
			"attempt":    fmt.Sprintf("%d/%d", attempts, skillSecretResolveMaxAttempts),
			"elapsed_ms": attemptElapsed.Milliseconds(),
			"error_type": errType,
			"error":      secretResolveErrText(callErr),
		})

		if attempts >= skillSecretResolveMaxAttempts || !isRetryableSecretResolveErrType(errType) {
			break
		}
		if ctx.Err() != nil {
			// 上层 ctx 已结束，剩余预算不足以重试。
			break
		}
		if err := sleepSecretResolveBackoff(ctx); err != nil {
			break
		}
	}

	if attempts <= 1 {
		// 未发生重试的错误保持原有错误形态，兼容既有调用方对错误文本的判断。
		return nil, fmt.Errorf("调用密钥服务失败：%w", lastErr)
	}
	return nil, fmt.Errorf("调用密钥服务失败（已重试 %d 次，最后错误类型：%s，累计耗时 %s）：%w",
		attempts-1, lastType, time.Since(start).Round(time.Millisecond), lastErr)
}

// secretResolveAttemptBudget 计算单次尝试的时长上限。
// 为保证总耗时不突破预算，首次尝试只使用 (预算 - 退避) / 2，剩余部分留给一次重试；
// 预算不足以容纳重试时，把全部剩余时间留给首次尝试。
func secretResolveAttemptBudget(ctx context.Context) time.Duration {
	budget := skillSecretResolveTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < budget {
			budget = remaining
		}
	}
	if budget <= skillSecretRetryBackoff {
		return budget
	}
	return (budget - skillSecretRetryBackoff) / 2
}

// sleepSecretResolveBackoff 在退避期间响应上层 ctx 取消；返回非 nil 表示 ctx 已结束。
func sleepSecretResolveBackoff(ctx context.Context) error {
	timer := time.NewTimer(skillSecretRetryBackoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// classifySecretResolveError 归类解析错误：timeout / gateway 可重试，canceled / other 不重试。
func classifySecretResolveError(err error) string {
	if err == nil {
		return secretResolveErrTypeOther
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return secretResolveErrTypeTimeout
	case errors.Is(err, context.Canceled):
		return secretResolveErrTypeCanceled
	}
	return classifySecretResolveErrorText(err.Error())
}

// classifySecretResolveErrorText 按文本归类错误，用于无法通过 errors.Is 识别的传输层/服务端错误。
func classifySecretResolveErrorText(text string) string {
	msg := strings.ToLower(text)
	switch {
	// 先判网关类：504 的文本通常同时包含 "gateway timeout"，按网关归类更准确。
	case strings.Contains(msg, "rejected by transport"),
		strings.Contains(msg, "bad gateway"),
		strings.Contains(msg, "service unavailable"),
		strings.Contains(msg, "gateway timeout"),
		secretResolveGatewayStatusPattern.MatchString(msg):
		return secretResolveErrTypeGateway
	case strings.Contains(msg, "deadline exceeded"), strings.Contains(msg, "timeout"):
		return secretResolveErrTypeTimeout
	case strings.Contains(msg, "context canceled"):
		return secretResolveErrTypeCanceled
	}
	return secretResolveErrTypeOther
}

// isRetryableSecretResolveErrType 判断该错误类型是否允许一次有界重试。
func isRetryableSecretResolveErrType(errType string) bool {
	return errType == secretResolveErrTypeTimeout || errType == secretResolveErrTypeGateway
}

// secretResolveErrText 生成日志用错误文本：合并为单行并截断，不包含密钥参数。
func secretResolveErrText(err error) string {
	if err == nil {
		return ""
	}
	text := strings.Join(strings.Fields(err.Error()), " ")
	if runes := []rune(text); len(runes) > secretResolveErrTextMaxRunes {
		text = string(runes[:secretResolveErrTextMaxRunes]) + "..."
	}
	return text
}

func selectSecretResolverServer(caller skillSecretToolCaller) (string, error) {
	servers := caller.GetServers()
	if len(servers) == 0 {
		return "", fmt.Errorf("未找到可用的密钥解析 MCP 连接（请启用 skillruntime）")
	}
	// 优先使用平台约定的 skillruntime；旧 commonMCP 或其它名称在显式暴露 resolve_secrets 时兜底。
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
	return "", fmt.Errorf("未找到提供 %s 的 MCP 连接（请检查 skillruntime 配置）", secretResolveToolName)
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
	if err := secretResolveToolResultError(result); err != nil {
		return nil, err
	}
	text := firstMCPTextContent(result)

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

// secretResolveToolResultError 检查工具结果是否为错误结果（空结果 / 需要交互 / IsError）。
// 抽出该检查是为了在重试循环中也能对服务端返回的错误做归类。
func secretResolveToolResultError(result *sdkmcp.CallToolResult) error {
	if result == nil {
		return fmt.Errorf("密钥服务返回空结果")
	}
	if result.NeedsInput() {
		return fmt.Errorf("密钥服务要求交互输入，当前运行器不支持")
	}
	if result.IsError {
		message := strings.TrimSpace(firstMCPTextContent(result))
		if message == "" {
			message = "未知错误"
		}
		return fmt.Errorf("密钥服务返回错误：%s", message)
	}
	return nil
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
