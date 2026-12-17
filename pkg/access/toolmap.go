// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package access

import (
	"context"
	"os"
	"path/filepath"
	"strings"
)

// ToolCall 描述一次工具调用，供 agent 层 Gate 与 T31-082/083 工具层共用。
type ToolCall struct {
	Tool       string
	Args       map[string]any
	AgentID    string
	Workspace  string
	SessionKey string
	TurnID     string
	Channel    string
	ChatID     string
	ToolCallID string
	// ArgsDigest 是参数摘要（sha256:<hex>），用于判定交接与租约绑定；
	// 工具层调用方可用 access.ArgsDigest(args) 计算。
	ArgsDigest string
	// MCPServer/MCPTool 是 MCP 工具的真实来源名；由 Agent 从 MCP 包装器读取，
	// 避免仅凭扁平化工具名拆分（server/tool 均可含下划线，无法可靠反解）。
	MCPServer string
	MCPTool   string
}

// 受访问控制管辖的文件工具与其操作映射。
// 注意：这里只做“资源识别”，真实的 VFS/os.Root 由 T31-082 在其内部完成。
var fsToolOps = map[string]struct {
	arg string
	ops []Op
}{
	"read_file":   {arg: "path", ops: []Op{OpRead}},
	"write_file":  {arg: "path", ops: []Op{OpWrite}},
	"edit_file":   {arg: "path", ops: []Op{OpWrite}},
	"append_file": {arg: "path", ops: []Op{OpWrite}},
	"load_image":  {arg: "path", ops: []Op{OpRead}},
	"send_file":   {arg: "path", ops: []Op{OpRead}},
	"json_query":  {arg: "path", ops: []Op{OpRead}},
	"glob":        {arg: "path", ops: []Op{OpList, OpRead}},
	"grep":        {arg: "path", ops: []Op{OpList, OpRead}},
}

// RequestForTool 把一次工具调用转换为访问控制请求。
//
// 返回 false 表示该工具不受访问控制管辖（工作区内部工具、记忆/会话/技能类
// 工具等），调用方应直接放行（不审计）。
func RequestForTool(call ToolCall) (Request, bool) {
	name := strings.TrimSpace(call.Tool)
	if name == "" {
		return Request{}, false
	}
	args := call.Args
	request := Request{
		AgentID:    call.AgentID,
		Workspace:  call.Workspace,
		SessionKey: call.SessionKey,
		TurnID:     call.TurnID,
		Channel:    call.Channel,
		ChatID:     call.ChatID,
		Tool:       name,
		ToolCallID: call.ToolCallID,
		ArgsDigest: ArgsDigest(args),
		Args:       args,
	}

	if spec, ok := fsToolOps[name]; ok {
		path, _ := args[spec.arg].(string)
		if strings.TrimSpace(path) == "" {
			return Request{}, false
		}
		request.Resource = Resource{Kind: KindFS, Path: strings.TrimSpace(path)}
		request.Ops = append([]Op(nil), spec.ops...)
		request.Risk = RiskForOps(request.Ops)
		if request.Workspace == "" {
			request.Workspace = "."
		}
		return request, true
	}

	switch name {
	case "exec":
		// T31-083：exec 支持结构化 program 模式（等价 exec_program），
		// 存在 program 参数时按程序资源判定，便于工具层判定交接命中。
		if program, _ := args["program"].(string); strings.TrimSpace(program) != "" {
			request.Resource = Resource{Kind: KindProc, Program: strings.TrimSpace(program)}
			request.Ops = []Op{OpExec}
			request.Risk = RiskHigh
			request.Reason = "外部程序执行请求（模型生成，不可信）"
			return request, true
		}
		command, _ := args["command"].(string)
		program := execProgramFromCommand(command, request.Workspace)
		request.Resource = Resource{Kind: KindProc, Program: program}
		request.Ops = []Op{OpExec}
		request.Risk = RiskHigh
		request.Reason = "工作区命令请求（模型生成，不可信）"
		return request, true
	case "exec_program":
		program, _ := args["program"].(string)
		request.Resource = Resource{Kind: KindProc, Program: strings.TrimSpace(program)}
		request.Ops = []Op{OpExec}
		request.Risk = RiskHigh
		request.Reason = "外部程序执行请求（模型生成，不可信）"
		return request, true
	}

	// MCP 工具（注册名为 mcp_<server>_<tool>）：已配置且启用即默认可用，
	// 不进入审批；显式 deny grant 仍优先。
	if strings.HasPrefix(name, "mcp_") {
		server, tool := call.MCPServer, call.MCPTool
		if server == "" && tool == "" {
			// 兼容旧调用方：仅凭扁平化名称拆分，存在下划线歧义时保留原名称。
			server, tool = splitMCPToolName(name)
		}
		request.Resource = Resource{Kind: KindMCP, Server: server, Tool: tool}
		request.Ops = []Op{OpCall}
		request.Risk = RiskMedium
		return request, true
	}
	return Request{}, false
}

// splitMCPToolName 拆分 mcp_<server>_<tool>；server 名可能含连字符，
// 以第一个下划线作为 server/tool 分隔，无法拆分时保留完整名称作为 Tool。
func splitMCPToolName(name string) (string, string) {
	rest := strings.TrimPrefix(name, "mcp_")
	if rest == "" {
		return "", name
	}
	if idx := strings.Index(rest, "_"); idx > 0 && idx < len(rest)-1 {
		return rest[:idx], rest[idx+1:]
	}
	return "", rest
}

// CheckTool 是工具调用前的便捷判定入口：返回 (decision, lease, governed, err)。
// governed=false 表示该工具不受访问控制管辖，调用方直接放行。
func (e *Engine) CheckTool(ctx context.Context, call ToolCall) (Decision, *Lease, bool, error) {
	request, governed := RequestForTool(call)
	if !governed {
		return Decision{Kind: DecisionAllow, Mode: ModeOff, Reason: "工具不受访问控制管辖"}, nil, false, nil
	}
	decision, lease, err := e.Check(ctx, request)
	return decision, lease, true, err
}

// execProgramFromCommand 从 shell 命令字符串粗略提取首个程序 token。
//
// 注意：这只是 T31-081 的兼容性映射。`exec` 的完整语义（工作区脚本、
// 无 shell、argv 白名单、PATH 判定）由 T31-083 的 exec_program/exec 拆分负责。
//
// 为避免在 T31-083 落地前改变存量行为：仅当首个 token 是显式路径
// （绝对路径、./ 或 ../ 相对路径）时才识别为程序资源；裸命令名（go、npm、
// cat 等）返回 ""，按“工作区命令”处理，继续由既有 tools.exec 护栏与
// restrict_to_workspace 约束。
func execProgramFromCommand(command, workspace string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return ""
	}
	field := command
	if index := strings.IndexAny(field, " \t\n"); index >= 0 {
		field = field[:index]
	}
	field = strings.Trim(field, `"'`)
	if field == "" {
		return ""
	}
	// 含 shell 元字符或变量展开时不做程序判定（交给 T31-083 的结构化 argv）。
	if strings.ContainsAny(field, "|&;<>()$`*?[]{}") || strings.HasPrefix(field, "~") {
		return ""
	}
	if filepath.IsAbs(field) {
		return NormalizeProgram(field)
	}
	if strings.HasPrefix(field, "."+string(os.PathSeparator)) || strings.HasPrefix(field, ".."+string(os.PathSeparator)) {
		if base := strings.TrimSpace(workspace); base != "" {
			return NormalizeProgram(filepath.Join(base, field))
		}
	}
	return ""
}
