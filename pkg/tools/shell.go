package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/creack/pty"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/isolation"
	"github.com/rlds/chagent/pkg/logger"
	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

var (
	globalSessionManager = NewSessionManager()
	sessionManagerMu     sync.RWMutex
)

func getSessionManager() *SessionManager {
	sessionManagerMu.RLock()
	defer sessionManagerMu.RUnlock()
	return globalSessionManager
}

type ExecTool struct {
	workingDir          string
	timeout             time.Duration
	denyPatterns        []*regexp.Regexp
	allowPatterns       []*regexp.Regexp
	customAllowPatterns []*regexp.Regexp
	allowedPathPatterns []*regexp.Regexp
	restrictToWorkspace bool
	sessionManager      *SessionManager
	// accessEngine 是显式注入的访问控制引擎（nil 时读取进程级引擎）。
	// T31-083：exec 工作区化与 exec_program 结构化执行的判定入口。
	accessEngine atomic.Pointer[access.Engine]
	// skillSecretResolver 由 Agent 宿主在 MCP 初始化后注入，用于按技能 manifest
	// 为当前 exec 子进程补充环境变量；nil 表示不启用自动注入。
	skillSecretResolver atomic.Pointer[skillSecretResolverHolder]
}

// 编译期检查：ExecTool 实现 AsyncExecutor，使后台命令完成时能通过
// agent 的异步回调路径投递一次完成通知（无回调时静默执行）。
var _ AsyncExecutor = (*ExecTool)(nil)

// _ Tool = (*ExecProgramTool)(nil) 在文件末尾声明（构造器依赖 cfg）。

var (
	// shellExpansionDenyPatterns 是 defaultDenyPatterns 中与 shell 展开相关的三条规则。
	// guardCommand 只在 shell 真正会展开的位置匹配它们：单引号内、反斜杠转义后的
	// $ 与反引号都是字面量（如 grep 'foo$'、echo \$HOME），不应被误伤；
	// 其余 deny 规则仍按原始命令匹配（引号内容可能被 sh -c/python -c 再次解释）。
	shellExpansionDenyPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\$\([^)]+\)`),
		regexp.MustCompile(`\$\{[^}]+\}`),
		regexp.MustCompile("`[^`]+`"),
	}

	// pathTraversalVariantPattern 匹配 .../、..../ 这类多点点路径段：它们不是合法的
	// 目录导航写法，按路径穿越变体直接拒绝（与既有行为一致）。
	// 单纯的 ../ 不在此列，由 pathTraversalDenyReason 解析后判断是否真正逃逸工作区。
	pathTraversalVariantPattern = regexp.MustCompile(`\.{3,}[\\/]`)

	defaultDenyPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\brm\s+-[rf]{1,2}\b`),
		regexp.MustCompile(`\bdel\s+/[fq]\b`),
		regexp.MustCompile(`\brmdir\s+/s\b`),
		// 匹配磁盘擦除命令（其后必须跟空格/参数）
		regexp.MustCompile(
			`(^|[^-\w])\b(format|mkfs|diskpart)\b\s`,
		),
		regexp.MustCompile(`\bdd\s+if=`),
		// 阻止写入块设备（涵盖所有常见命名方式）。
		regexp.MustCompile(
			`>\s*/dev/(sd[a-z]|hd[a-z]|vd[a-z]|xvd[a-z]|nvme\d|mmcblk\d|loop\d|dm-\d|md\d|sr\d|nbd\d)`,
		),
		regexp.MustCompile(`\b(shutdown|reboot|poweroff)\b`),
		regexp.MustCompile(`:\(\)\s*\{.*\};\s*:`),
		shellExpansionDenyPatterns[0],
		shellExpansionDenyPatterns[1],
		shellExpansionDenyPatterns[2],
		regexp.MustCompile(`\|\s*sh\b`),
		regexp.MustCompile(`\|\s*bash\b`),
		regexp.MustCompile(`;\s*rm\s+-[rf]`),
		regexp.MustCompile(`&&\s*rm\s+-[rf]`),
		regexp.MustCompile(`\|\|\s*rm\s+-[rf]`),
		regexp.MustCompile(`<<\s*EOF`),
		regexp.MustCompile(`\$\(\s*cat\s+`),
		regexp.MustCompile(`\$\(\s*curl\s+`),
		regexp.MustCompile(`\$\(\s*wget\s+`),
		regexp.MustCompile(`\$\(\s*which\s+`),
		regexp.MustCompile(`\bsudo\b`),
		regexp.MustCompile(`\bchmod\s+[0-7]{3,4}\b`),
		regexp.MustCompile(`\bchown\b`),
		regexp.MustCompile(`\bpkill\b`),
		regexp.MustCompile(`\bkillall\b`),
		regexp.MustCompile(`\bkill\b`),
		regexp.MustCompile(`\bcurl\b.*\|\s*(sh|bash)`),
		regexp.MustCompile(`\bwget\b.*\|\s*(sh|bash)`),
		regexp.MustCompile(`\bnpm\s+install\s+-g\b`),
		regexp.MustCompile(`\bpip\s+install\s+--user\b`),
		regexp.MustCompile(`\bapt\s+(install|remove|purge)\b`),
		regexp.MustCompile(`\byum\s+(install|remove)\b`),
		regexp.MustCompile(`\bdnf\s+(install|remove)\b`),
		regexp.MustCompile(`\bdocker\s+run\b`),
		regexp.MustCompile(`\bdocker\s+exec\b`),
		regexp.MustCompile(`\bgit\s+push\b`),
		regexp.MustCompile(`\bgit\s+force\b`),
		regexp.MustCompile(`\bssh\b.*@`),
		regexp.MustCompile(`\beval\b`),
		regexp.MustCompile(`\bsource\s+.*\.sh\b`),
	}

	// windowsDenyPatterns 包含仅适用于 Windows 的 PowerShell 专用拒绝规则，
	// 在 Windows 上命令通过 powershell -Command 执行。
	windowsDenyPatterns = []*regexp.Regexp{
		// [Text.Encoding] 用于在运行时构造命令字符串。
		// 匹配 [Text.Encoding] 与 [System.Text.Encoding] 两种写法。
		regexp.MustCompile(`\[(?:\w+\.)?text\.encoding\]`),
		// PowerShell 的 -EncodedCommand 参数（base64 编码的命令）及其所有短写形式。
		// 匹配：-e、-ec、-enc、-en、-EncodedCommand（均带空格前缀）
		regexp.MustCompile(` -e(?:$|\s)| -ec(?:$|\s)| -enc(?:$|\s)| -en(?:$|\s)| -encodedcommand\b`),
		// 对字节数组调用 .GetString 以解码命令。
		regexp.MustCompile(`\.getstring\s*\(\s*\[byte\[\]`),
		// 命令构造链中使用的 FromBase64String。
		regexp.MustCompile(`frombase64string\(`),
		// 保存字节数组供 GetString 使用的 PowerShell 变量。
		regexp.MustCompile(`\$[a-zA-Z_]\w*\s*=\s*\[byte\[\]`),
		// 可能被用于构造命令的 Unicode 转义序列。
		// 匹配用于表示字符（如 i = "i"）的 \uXXXX 格式
		regexp.MustCompile(`\\u[0-9a-fA-F]{4}`),
	}

	// absolutePathPattern 匹配命令中的绝对文件路径（Unix 与 Windows）。
	// 在 shell 元字符（; | & ( ) < > 与反引号）处结束，避免把
	// "/dev/null;"、"/tmp/x&&" 这类带 shell 语法的 token 误判为路径。
	absolutePathPattern = regexp.MustCompile("[A-Za-z]:\\\\[^\\\\\"'\\s;|&()<>`]+|/[^\\s\"';|&()<>`]+")

	// safePaths 是内核伪设备，无论工作区限制如何，
	// 在命令中引用它们始终是安全的。它们不含用户数据，
	// 也不会导致破坏性写入。
	safePaths = map[string]bool{
		"/dev/null":    true,
		"/dev/zero":    true,
		"/dev/random":  true,
		"/dev/urandom": true,
		"/dev/stdin":   true,
		"/dev/stdout":  true,
		"/dev/stderr":  true,
	}
)

func NewExecTool(workingDir string, restrict bool, allowPaths ...[]*regexp.Regexp) (*ExecTool, error) {
	return NewExecToolWithConfig(workingDir, restrict, nil, allowPaths...)
}

func NewExecToolWithConfig(
	workingDir string,
	restrict bool,
	cfg *config.Config,
	allowPaths ...[]*regexp.Regexp,
) (*ExecTool, error) {
	denyPatterns := make([]*regexp.Regexp, 0)
	customAllowPatterns := make([]*regexp.Regexp, 0)
	var allowedPathPatterns []*regexp.Regexp
	if len(allowPaths) > 0 {
		allowedPathPatterns = allowPaths[0]
	}

	if cfg != nil {
		execConfig := cfg.Tools.Exec
		enableDenyPatterns := execConfig.EnableDenyPatterns
		if enableDenyPatterns {
			denyPatterns = append(denyPatterns, defaultDenyPatterns...)
			if runtime.GOOS == "windows" {
				denyPatterns = append(denyPatterns, windowsDenyPatterns...)
			}
			if len(execConfig.CustomDenyPatterns) > 0 {
				logger.InfoCF("tools", "using custom deny patterns", map[string]any{
					"patterns": execConfig.CustomDenyPatterns,
				})
				for _, pattern := range execConfig.CustomDenyPatterns {
					re, err := regexp.Compile(pattern)
					if err != nil {
						return nil, fmt.Errorf("自定义 deny 规则无效 %q：%w", pattern, err)
					}
					denyPatterns = append(denyPatterns, re)
				}
			}
		} else {
			// 如果禁用拒绝规则，则不添加任何规则，从而允许所有命令。
			logger.WarnCF("tools", "deny patterns are disabled, all commands will be allowed", nil)
		}
		for _, pattern := range execConfig.CustomAllowPatterns {
			re, err := regexp.Compile(pattern)
			if err != nil {
				return nil, fmt.Errorf("自定义 allow 规则无效 %q：%w", pattern, err)
			}
			customAllowPatterns = append(customAllowPatterns, re)
		}
	} else {
		denyPatterns = append(denyPatterns, defaultDenyPatterns...)
		if runtime.GOOS == "windows" {
			denyPatterns = append(denyPatterns, windowsDenyPatterns...)
		}
	}

	var timeout time.Duration
	if cfg != nil && cfg.Tools.Exec.TimeoutSeconds > 0 {
		timeout = time.Duration(cfg.Tools.Exec.TimeoutSeconds) * time.Second
	}

	return &ExecTool{
		workingDir:          workingDir,
		timeout:             timeout,
		denyPatterns:        denyPatterns,
		allowPatterns:       nil,
		customAllowPatterns: customAllowPatterns,
		allowedPathPatterns: allowedPathPatterns,
		restrictToWorkspace: restrict,
		sessionManager:      getSessionManager(),
	}, nil
}

func (t *ExecTool) Name() string {
	return "exec"
}

func (t *ExecTool) Description() string {
	return `执行 shell 并管理后台会话；command 仅限工作区脚本/内建命令，外部程序一律用 program+args（无 shell；须已授权或审批通过；拒绝/超时/取消后勿重试/绕过）。background/pty 仅 command 模式；program+args 同步执行（timeout 限秒）。技能脚本由 exec 按 manifest 自动注入密钥，直接运行；勿手工调用 resolve_secrets/preflight_secrets 或打印密钥。`
}

//nolint:dupl // 工具参数 schema 有意使用相似的 JSON-schema map 字面量。
func (t *ExecTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"run", "list", "poll", "read", "write", "kill", "send-keys"},
				"description": "run/list/poll/read/write/kill/send-keys；仅 command 时省略=run。",
			},
			"command": map[string]any{
				"type":        "string",
				"description": "shell 模式，仅工作区脚本/内建命令（外部程序改用 program+args）；用相对路径，勿用 /正则/ 读文件。",
			},
			"program": map[string]any{
				"type":        "string",
				"description": "结构化程序模式（等价 exec_program）：程序路径/PATH 名，如 python3；提供后忽略 command，无 shell；须已授权或审批通过。",
			},
			"args": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "参数数组（逐个原样传递）；脚本路径相对 cwd（cwd=skills/{技能} 时只写 scripts/x.py），{SKILL_ROOT} 即 skills/{技能名}，勿原样传入。",
			},
			"sessionId": map[string]any{
				"type":        "string",
				"description": "会话 ID（poll/read/write/kill 必填）",
			},
			"keys": map[string]any{
				"type":        "string",
				"description": "按键名：up/down/left/right/enter/tab/escape/backspace/ctrl-c/home/end/f1-f12",
			},
			"data": map[string]any{
				"type":        "string",
				"description": "写入 stdin 的数据（write 必填）",
			},
			"background": map[string]any{
				"type":        "boolean",
				"description": "true 时后台运行并返回 sessionId（仅 command 模式）。",
			},
			"pty": map[string]any{
				"type":        "boolean",
				"description": "PTY 运行，可与 background 组合（仅 command 模式）。",
			},
			"cwd": map[string]any{
				"type":        "string",
				"description": "工作目录（须在工作区内）",
			},
			"timeout": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"description": "同步超时秒数；0=不超时；background 忽略。",
			},
			"status": map[string]any{
				"type":        "string",
				"description": "list 过滤：running/done/finished/failed/error；缺省全部。",
			},
			"tail_lines": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"maximum":     maxExecTailLines,
				"description": "read 返回最后 N 行（≤5000）。",
			},
			"max_bytes": map[string]any{
				"type":        "integer",
				"minimum":     1,
				"maximum":     maxExecReadMaxBytes,
				"description": "read 最多字节（默认 64KiB）。",
			},
			"wait_seconds": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"description": "poll/read 等待完成或新输出（默认 30s 上限）。",
			},
		},
	}
}

// resolveExecAction 解析 action；未提供且带 command 时默认 run，兼容“只给 command”的常见调用。
func resolveExecAction(args map[string]any) (string, error) {
	raw, _ := args["action"].(string)
	action := strings.ToLower(strings.TrimSpace(raw))
	if action == "" {
		command, _ := args["command"].(string)
		program, _ := args["program"].(string)
		if strings.TrimSpace(command) != "" || strings.TrimSpace(program) != "" {
			return "run", nil
		}
		return "", fmt.Errorf("action 参数必填；仅执行命令时可省略 action 并默认 run")
	}
	switch action {
	case "run", "list", "poll", "read", "write", "kill", "send-keys":
		return action, nil
	default:
		return "", fmt.Errorf("action 参数无效：%s", action)
	}
}

func (t *ExecTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	return t.execute(ctx, args, nil)
}

// ExecuteAsync 实现 AsyncExecutor：仅对 background run 注册完成通知回调，
// 其余 action 与前台执行直接走 Execute（行为不变）。
func (t *ExecTool) ExecuteAsync(ctx context.Context, args map[string]any, cb AsyncCallback) *ToolResult {
	action, _ := resolveExecAction(args)
	if cb == nil || action != "run" || !getBoolArg(args, "background") {
		return t.Execute(ctx, args)
	}
	return t.execute(ctx, args, cb)
}

func (t *ExecTool) execute(ctx context.Context, args map[string]any, completion AsyncCallback) *ToolResult {
	action, err := resolveExecAction(args)
	if err != nil {
		return ErrorResult(err.Error())
	}

	switch action {
	case "run":
		return t.executeRun(ctx, args, completion)
	case "list":
		return t.executeList(args)
	case "poll":
		return t.executePoll(args)
	case "read":
		return t.executeRead(args)
	case "write":
		return t.executeWrite(args)
	case "kill":
		return t.executeKill(args)
	case "send-keys":
		return t.executeSendKeys(args)
	default:
		return ErrorResult(fmt.Sprintf("未知 action：%s", action))
	}
}

// getBoolArg 解析布尔参数，兼容 schema 校验层容忍的 "true"/"false" 字符串。
func getBoolArg(args map[string]any, key string) bool {
	switch v := args[key].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return false
}

// getIntArg 解析整数参数（JSON 数字解码为 float64；直接调用工具时可能是 int）。
func getIntArg(args map[string]any, key string) (int, bool, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return 0, false, nil
	}
	switch v := raw.(type) {
	case float64:
		if math.Trunc(v) != v {
			return 0, false, fmt.Errorf("%s 必须是整数，实际为 %v", key, v)
		}
		if v > math.MaxInt32 || v < math.MinInt32 {
			return 0, false, fmt.Errorf("%s 超出范围：%v", key, v)
		}
		return int(v), true, nil
	case int:
		return v, true, nil
	case int64:
		return int(v), true, nil
	default:
		return 0, false, fmt.Errorf("%s 必须是整数，实际为 %T", key, raw)
	}
}

func (t *ExecTool) executeRun(ctx context.Context, args map[string]any, completion AsyncCallback) *ToolResult {
	// T31-083：结构化 program 模式（等价 exec_program，无 shell）。
	if _, isProgramMode := programModeArgs(args); isProgramMode {
		return t.executeProgramMode(ctx, args)
	}
	command, ok := args["command"].(string)
	if !ok {
		return ErrorResult("command 参数必填")
	}

	isPty := getBoolArg(args, "pty")
	isBackground := getBoolArg(args, "background")

	if isPty {
		if runtime.GOOS == "windows" {
			return ErrorResult("Windows 不支持 PTY。请使用 background=true 且不要设置 pty。")
		}
	}

	cwd := t.workingDir
	if wd, ok := args["cwd"].(string); ok && wd != "" {
		if t.restrictToWorkspace && t.workingDir != "" {
			resolvedWD, err := validatePathWithAllowPaths(wd, t.workingDir, true, t.allowedPathPatterns)
			if err != nil {
				return ErrorResult("命令被安全护栏拦截（" + err.Error() + "）")
			}
			cwd = resolvedWD
		} else {
			cwd = wd
		}
	}

	if cwd == "" {
		wd, err := os.Getwd()
		if err == nil {
			cwd = wd
		}
	}

	if guardError := t.guardCommand(command, cwd); guardError != "" {
		return ErrorResult(guardError)
	}

	// T31-083：enforce 模式下 exec 仅允许工作区内脚本与 shell 内建命令；
	// 外部程序统一走 exec_program（默认 deny/ask，授权后允许）。
	ctx = t.withCall(ctx, args)
	if denied := t.checkShellExecution(ctx, args, command, cwd); denied != "" {
		return ErrorResult(denied)
	}

	// 执行前立即重新解析符号链接，以缩短校验与赋值
	// cmd.Dir 之间的 TOCTOU 窗口。
	if t.restrictToWorkspace && t.workingDir != "" && cwd != t.workingDir {
		resolved, err := filepath.EvalSymlinks(cwd)
		if err != nil {
			return ErrorResult(fmt.Sprintf("命令被安全护栏拦截（路径解析失败：%v）", err))
		}
		if isAllowedPath(resolved, t.allowedPathPatterns) {
			cwd = resolved
		} else {
			absWorkspace, _ := filepath.Abs(t.workingDir)
			wsResolved, _ := filepath.EvalSymlinks(absWorkspace)
			if wsResolved == "" {
				wsResolved = absWorkspace
			}
			rel, err := filepath.Rel(wsResolved, resolved)
			if err != nil || !filepath.IsLocal(rel) {
				return ErrorResult("命令被安全护栏拦截（工作目录逃逸工作区）")
			}
			cwd = resolved
		}
	}

	if isBackground {
		return t.runBackground(ctx, command, cwd, isPty, completion)
	}

	timeout, err := t.resolveTimeout(args)
	if err != nil {
		return ErrorResult(err.Error())
	}

	return t.runSync(ctx, command, cwd, timeout)
}

// resolveTimeout 解析 args["timeout"]（秒）。缺省时沿用配置的 exec 超时；
// 显式传 0 表示不超时。仅作用于前台同步执行路径。
func (t *ExecTool) resolveTimeout(args map[string]any) (time.Duration, error) {
	raw, exists := args["timeout"]
	if !exists || raw == nil {
		return t.timeout, nil
	}

	var seconds float64
	switch v := raw.(type) {
	case float64:
		seconds = v
	case int:
		seconds = float64(v)
	case int64:
		seconds = float64(v)
	default:
		return 0, fmt.Errorf("timeout 参数必须是数字（秒），实际为 %T", raw)
	}
	if seconds < 0 {
		return 0, fmt.Errorf("timeout 参数不能为负数：%v", seconds)
	}
	// 防止超大值在转换为 time.Duration 时溢出。
	if seconds > float64(math.MaxInt64)/float64(time.Second) {
		return 0, fmt.Errorf("timeout 参数过大：%v 秒", seconds)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

func (t *ExecTool) runSync(ctx context.Context, command, cwd string, timeout time.Duration) *ToolResult {
	return t.runCommand(ctx, timeout, func(cmdCtx context.Context) *exec.Cmd {
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(cmdCtx, "powershell", "-NoProfile", "-NonInteractive", "-Command", command)
		} else {
			cmd = exec.CommandContext(cmdCtx, "sh", "-c", command)
		}
		if cwd != "" {
			cmd.Dir = cwd
		}
		return cmd
	})
}

// runCommand 是同步执行公共骨架：超时/进程组/孤儿看护/输出收集与错误文案。
// T31-083 的 exec_program（结构化 argv）复用该骨架，保证超时与进程树语义一致。
func (t *ExecTool) runCommand(
	ctx context.Context,
	timeout time.Duration,
	build func(cmdCtx context.Context) *exec.Cmd,
) *ToolResult {
	// timeout == 0 表示不超时
	var cmdCtx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		cmdCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		cmdCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	cmd := build(cmdCtx)
	secretValues, injectErr := t.injectSkillSecrets(ctx, cmd)
	if injectErr != nil {
		return ErrorResult(injectErr.Error())
	}

	prepareCommandForTermination(cmd)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	// 通过共享的隔离入口执行 shell，使 exec 工具的子进程
	// 获得与其他集成相同的隔离策略。
	if err := isolation.Start(cmd); err != nil {
		return ErrorResult(fmt.Sprintf("启动命令失败：%v", err))
	}
	// 父进程死亡看门狗：若网关被 SIGKILL，命令的进程组会被
	// 终止，而不会变成孤儿进程（见 orphan_guard_unix.go）。
	if cmd.Process != nil {
		if stopGuard, guardErr := startOrphanGuard(cmd.Process.Pid); guardErr == nil {
			defer stopGuard()
		} else {
			logger.WarnCF("shell", "Failed to start orphan guard", map[string]any{"error": guardErr.Error()})
		}
	}

	done := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.ErrorCF("shell", "cmd.Wait goroutine panic recovered",
					map[string]any{
						"panic": fmt.Sprintf("%v", r),
						"stack": string(debug.Stack()),
					})
				done <- fmt.Errorf("panic in cmd.Wait: %v", r)
			}
		}()
		done <- cmd.Wait()
	}()

	var err error
	select {
	case err = <-done:
	case <-cmdCtx.Done():
		_ = terminateProcessTree(cmd)
		select {
		case err = <-done:
		case <-time.After(2 * time.Second):
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			err = <-done
		}
	}

	output := stdout.String()
	if stderr.Len() > 0 {
		output += "\nSTDERR:\n" + stderr.String()
	}
	output = redactSensitiveValues(output, secretValues)

	if err != nil {
		if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
			msg := fmt.Sprintf("命令超时（%v）", timeout)
			if output != "" {
				msg += "\n\n超时前的部分输出：\n" + output
			}
			return &ToolResult{
				ForLLM:  msg,
				ForUser: msg,
				IsError: true,
				Err:     fmt.Errorf("command timeout: %w", err),
			}
		}

		// 提取详细的退出信息
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode := exitErr.ExitCode()
			output += fmt.Sprintf("\n\n[命令退出码 %d]", exitCode)

			// 若被信号杀死（Unix），补充信号信息
			if exitCode == -1 {
				output += "（被信号终止）"
			}
		} else {
			output += fmt.Sprintf("\n\n[命令失败：%v]", err)
		}
	}

	if output == "" {
		output = "(no output)"
	}

	maxLen := 10000
	if len(output) > maxLen {
		output = output[:maxLen] + fmt.Sprintf("\n...（已截断，省略 %d 字符）", len(output)-maxLen)
	}

	if err != nil {
		return &ToolResult{
			ForLLM:  output,
			ForUser: output,
			IsError: true,
		}
	}

	return &ToolResult{
		ForLLM:  output,
		ForUser: output,
		IsError: false,
	}
}

func (t *ExecTool) runBackground(
	ctx context.Context,
	command, cwd string,
	ptyEnabled bool,
	completion AsyncCallback,
) *ToolResult {
	sessionID := generateSessionID()
	session := &ProcessSession{
		ID:         sessionID,
		Command:    command,
		PTY:        ptyEnabled,
		Background: true,
		StartTime:  time.Now().Unix(),
		Status:     "running",
		ptyKeyMode: PtyKeyModeCSI,
	}

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", command)
	} else {
		cmd = exec.Command("sh", "-c", command)
	}
	if cwd != "" {
		cmd.Dir = cwd
	}
	secretValues, injectErr := t.injectSkillSecrets(ctx, cmd)
	if injectErr != nil {
		return ErrorResult(injectErr.Error())
	}
	session.SetOutputRedactions(secretValues)

	prepareCommandForTermination(cmd)

	var stdoutReader io.ReadCloser
	var stderrReader io.ReadCloser
	var stdinWriter io.WriteCloser

	if ptyEnabled {
		ptmx, tty, err := pty.Open()
		if err != nil {
			return ErrorResult(fmt.Sprintf("创建 PTY 失败：%v", err))
		}

		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		// PTY 模式下需要使用 Setsid 创建新会话。
		// 注意：Setsid 与 Setpgid 冲突，因此必须整体替换 SysProcAttr。
		setSysProcAttrForPty(cmd)

		session.ptyMaster = ptmx
	} else {
		var err error
		stdoutReader, err = cmd.StdoutPipe()
		if err != nil {
			return ErrorResult(fmt.Sprintf("创建 stdout 管道失败：%v", err))
		}
		stderrReader, err = cmd.StderrPipe()
		if err != nil {
			return ErrorResult(fmt.Sprintf("创建 stderr 管道失败：%v", err))
		}
		stdinWriter, err = cmd.StdinPipe()
		if err != nil {
			return ErrorResult(fmt.Sprintf("创建 stdin 管道失败：%v", err))
		}
		session.stdoutPipe = io.MultiReader(stdoutReader, stderrReader)
		session.stdinWriter = stdinWriter
	}

	// 后台会话使用相同的启动路径，使隔离策略与同步 exec 运行保持一致。
	if err := isolation.Start(cmd); err != nil {
		if session.ptyMaster != nil {
			_ = session.ptyMaster.Close()
		}
		return ErrorResult(fmt.Sprintf("启动命令失败：%v", err))
	}

	session.PID = cmd.Process.Pid
	if stopGuard, guardErr := startOrphanGuard(session.PID); guardErr == nil {
		session.orphanGuardStop = stopGuard
	} else {
		logger.WarnCF("shell", "Failed to start orphan guard for background session",
			map[string]any{"error": guardErr.Error(), "session_id": sessionID})
	}
	t.sessionManager.Add(session)

	session.outputBuffer = &bytes.Buffer{}

	// PTY 模式：从 ptyMaster 读取并等待进程结束
	// 注意：在 Linux 上关闭 ptyMaster 不会中断阻塞中的 Read() 调用，
	// 因此需要在单独的 goroutine 中调用 cmd.Wait() 来检测进程退出。
	if session.PTY && session.ptyMaster != nil {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logger.ErrorCF("shell", "PTY cmd.Wait goroutine panic recovered",
						map[string]any{
							"panic": fmt.Sprintf("%v", r),
							"stack": string(debug.Stack()),
						})
					session.finish("error", 0)
				}
			}()
			cmd.Wait() // 等待进程退出
			exitCode := 0
			if cmd.ProcessState != nil {
				exitCode = cmd.ProcessState.ExitCode()
			}
			session.finish("done", exitCode)
			session.stopOrphanGuard()
		}()

		go func() {
			defer func() {
				if r := recover(); r != nil {
					logger.ErrorCF("shell", "PTY read goroutine panic recovered",
						map[string]any{
							"panic": fmt.Sprintf("%v", r),
							"stack": string(debug.Stack()),
						})
				}
			}()
			buf := make([]byte, 4096)
			for {
				n, err := session.ptyMaster.Read(buf)
				if n > 0 {
					raw := string(buf[:n])
					if mode := detectPtyKeyMode(raw); mode != PtyKeyModeNotFound && mode != session.GetPtyKeyMode() {
						session.SetPtyKeyMode(mode)
					}

					session.appendOutput(buf[:n])
				}
				if err != nil {
					break
				}
			}
		}()
	} else {
		// 非 PTY 模式：由单个 goroutine 读取管道。
		// 当 Read() 返回 EOF（管道已关闭）时跳出循环。
		// 进程退出时 OS 关闭管道写端 → Read() 返回 EOF → 本循环退出。
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logger.ErrorCF("shell", "pipe read goroutine panic recovered",
						map[string]any{
							"panic": fmt.Sprintf("%v", r),
							"stack": string(debug.Stack()),
						})
				}
			}()
			buf := make([]byte, 4096)

			// 读取 stdout
			for {
				n, err := stdoutReader.Read(buf)
				if n > 0 {
					session.appendOutput(buf[:n])
				}
				if err != nil {
					break
				}
			}

			// 读取 stderr
			for {
				n, err := stderrReader.Read(buf)
				if n > 0 {
					session.appendOutput(buf[:n])
				}
				if err != nil {
					break
				}
			}

			// 所有管道已关闭，获取退出状态
			if stdinWriter != nil {
				_ = stdinWriter.Close()
			}
			cmd.Wait()

			exitCode := 0
			if cmd.ProcessState != nil {
				exitCode = cmd.ProcessState.ExitCode()
			}
			session.finish("done", exitCode)
			session.stopOrphanGuard()
		}()
	}

	if completion != nil {
		t.notifyBackgroundCompletion(session, completion)
	}

	resp := ExecResponse{
		SessionID: sessionID,
		Status:    "running",
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return ErrorResult(err.Error())
	}
	return &ToolResult{
		ForLLM:  string(data),
		ForUser: fmt.Sprintf("会话 %s 已启动", sessionID),
		IsError: false,
	}
}

// maxWaitDuration 返回 poll/read 单次 wait_seconds 的有界上限：配置了
// exec 超时时以它为上限，否则使用默认 30 秒兜底。
func (t *ExecTool) maxWaitDuration() time.Duration {
	if t.timeout > 0 {
		return t.timeout
	}
	return defaultExecWaitCap
}

// resolveWaitSeconds 解析 wait_seconds 并截断到有界上限。
// 返回实际等待时长与（向上取整的）生效秒数。
func (t *ExecTool) resolveWaitSeconds(args map[string]any) (time.Duration, int, error) {
	seconds, hasWait, err := getIntArg(args, "wait_seconds")
	if err != nil {
		return 0, 0, err
	}
	if !hasWait {
		return 0, 0, nil
	}
	if seconds < 0 {
		return 0, 0, fmt.Errorf("wait_seconds 不能为负数：%d", seconds)
	}
	if seconds == 0 {
		return 0, 0, nil
	}
	requested := time.Duration(seconds) * time.Second
	bound := t.maxWaitDuration()
	effective := requested
	if effective > bound {
		effective = bound
	}
	return effective, int(math.Ceil(effective.Seconds())), nil
}

// matchesSessionStatus 按 ProcessSession.Status 语义过滤会话，并兼容旧
// job_* 的术语（finished/failed）。
func matchesSessionStatus(info SessionInfo, filter string) bool {
	switch filter {
	case "", "all":
		return true
	case "running":
		return info.Status == "running"
	case "done", "completed":
		return info.Status == "done"
	case "finished":
		return isDoneStatus(info.Status)
	case "error":
		return info.Status == "error"
	case "failed":
		return info.ExitCode != 0 && isDoneStatus(info.Status)
	default:
		return false
	}
}

func validSessionStatusFilter(filter string) bool {
	switch filter {
	case "", "all", "running", "done", "completed", "finished", "error", "failed":
		return true
	}
	return false
}

func (t *ExecTool) executeList(args map[string]any) *ToolResult {
	statusFilter, _ := args["status"].(string)
	statusFilter = strings.ToLower(strings.TrimSpace(statusFilter))
	if !validSessionStatusFilter(statusFilter) {
		return ErrorResult(fmt.Sprintf(
			"无效的 status 过滤：%q（允许 running/done/completed/finished/error/failed）",
			statusFilter))
	}

	sessions := t.sessionManager.List()
	if statusFilter != "" && statusFilter != "all" {
		filtered := make([]SessionInfo, 0, len(sessions))
		for _, info := range sessions {
			if matchesSessionStatus(info, statusFilter) {
				filtered = append(filtered, info)
			}
		}
		sessions = filtered
	}
	resp := ExecResponse{
		Sessions: sessions,
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return ErrorResult(err.Error())
	}
	return &ToolResult{
		ForLLM:  string(data),
		ForUser: fmt.Sprintf("%d 个活动会话", len(sessions)),
		IsError: false,
	}
}

func (t *ExecTool) executePoll(args map[string]any) *ToolResult {
	sessionID, ok := args["sessionId"].(string)
	if !ok {
		return ErrorResult("sessionId 参数必填")
	}

	wait, waitSeconds, err := t.resolveWaitSeconds(args)
	if err != nil {
		return ErrorResult(err.Error())
	}

	session, err := t.sessionManager.Get(sessionID)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			return ErrorResult(fmt.Sprintf("会话不存在：%s", sessionID))
		}
		return ErrorResult(err.Error())
	}

	waitTimedOut := false
	if wait > 0 {
		_, _, waitTimedOut = session.WaitForActivity(wait)
	}

	resp := ExecResponse{
		SessionID:    sessionID,
		Status:       session.GetStatus(),
		ExitCode:     session.GetExitCode(),
		WaitSeconds:  waitSeconds,
		WaitTimedOut: waitTimedOut,
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return ErrorResult(err.Error())
	}
	return &ToolResult{
		ForLLM:  string(data),
		IsError: false,
	}
}

func (t *ExecTool) executeRead(args map[string]any) *ToolResult {
	sessionID, ok := args["sessionId"].(string)
	if !ok {
		return ErrorResult("sessionId 参数必填")
	}

	wait, waitSeconds, err := t.resolveWaitSeconds(args)
	if err != nil {
		return ErrorResult(err.Error())
	}
	tailLines, hasTail, err := getIntArg(args, "tail_lines")
	if err != nil {
		return ErrorResult(err.Error())
	}
	if hasTail && tailLines < 0 {
		return ErrorResult(fmt.Sprintf("tail_lines 不能为负数：%d", tailLines))
	}
	if tailLines > maxExecTailLines {
		return ErrorResult(fmt.Sprintf("tail_lines 最大 %d", maxExecTailLines))
	}
	maxBytes, hasMaxBytes, err := getIntArg(args, "max_bytes")
	if err != nil {
		return ErrorResult(err.Error())
	}
	if hasMaxBytes && maxBytes <= 0 {
		return ErrorResult(fmt.Sprintf("max_bytes 必须为正整数：%d", maxBytes))
	}
	if maxBytes > maxExecReadMaxBytes {
		return ErrorResult(fmt.Sprintf("max_bytes 最大 %d", maxExecReadMaxBytes))
	}
	if !hasMaxBytes {
		maxBytes = defaultExecReadMaxBytes
	}

	session, err := t.sessionManager.Get(sessionID)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			return ErrorResult(fmt.Sprintf("会话不存在：%s", sessionID))
		}
		return ErrorResult(err.Error())
	}

	waitTimedOut := false
	if wait > 0 {
		_, _, waitTimedOut = session.WaitForActivity(wait)
	}

	output, totalBytes, truncated := session.ReadLimited(tailLines, maxBytes)

	resp := ExecResponse{
		SessionID:       sessionID,
		Output:          output,
		Status:          session.GetStatus(),
		ExitCode:        session.GetExitCode(),
		TotalBytes:      totalBytes,
		OutputTruncated: truncated,
		WaitSeconds:     waitSeconds,
		WaitTimedOut:    waitTimedOut,
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return ErrorResult(err.Error())
	}
	return &ToolResult{
		ForLLM:  string(data),
		IsError: false,
	}
}

// notifyBackgroundCompletion 等待后台会话结束，并通过 AsyncCallback 投递
// 恰好一次完成通知（sessionId、退出码、输出摘要）。
func (t *ExecTool) notifyBackgroundCompletion(session *ProcessSession, cb AsyncCallback) {
	go func() {
		<-session.DoneChannel()
		if session.completionNotifySuppressed() {
			return
		}
		notified := false
		session.notifyOnce.Do(func() { notified = true })
		if !notified {
			return
		}

		status := session.GetStatus()
		exitCode := session.GetExitCode()
		output, totalBytes, truncated := session.OutputSnapshot(completionSummaryMaxBytes)

		var b strings.Builder
		fmt.Fprintf(&b, "[后台命令完成] sessionId=%s status=%s exitCode=%d\n", session.ID, status, exitCode)
		if totalBytes > 0 {
			if truncated {
				fmt.Fprintf(&b, "输出摘要（共 %d 字节，以下为最后 %d 字节）：\n", totalBytes, completionSummaryMaxBytes)
			} else {
				fmt.Fprintf(&b, "输出摘要（共 %d 字节）：\n", totalBytes)
			}
			b.WriteString(output)
			if !strings.HasSuffix(output, "\n") {
				b.WriteByte('\n')
			}
		} else {
			b.WriteString("输出摘要：（无输出）\n")
		}
		fmt.Fprintf(&b, "输出摘要如上；poll 不消费输出，exec read 会消费缓冲，通常无需再读。")
		message := b.String()

		cb(context.Background(), &ToolResult{
			ForLLM:  message,
			ForUser: message,
			Async:   true,
		})
	}()
}

func (t *ExecTool) executeWrite(args map[string]any) *ToolResult {
	sessionID, ok := args["sessionId"].(string)
	if !ok {
		return ErrorResult("sessionId 参数必填")
	}

	data, ok := args["data"].(string)
	if !ok {
		return ErrorResult("data 参数必填")
	}

	session, err := t.sessionManager.Get(sessionID)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			return ErrorResult(fmt.Sprintf("会话不存在：%s", sessionID))
		}
		return ErrorResult(err.Error())
	}

	if session.IsDone() {
		return ErrorResult(fmt.Sprintf("进程已退出，退出码 %d", session.GetExitCode()))
	}

	if err = session.Write(data); err != nil {
		if errors.Is(err, ErrSessionDone) {
			return ErrorResult(fmt.Sprintf("进程已退出，退出码 %d", session.GetExitCode()))
		}
		return ErrorResult(fmt.Sprintf("写入会话失败：%v", err))
	}

	resp := ExecResponse{
		SessionID: sessionID,
		Status:    session.GetStatus(),
	}
	respData, err := json.Marshal(resp)
	if err != nil {
		return ErrorResult(err.Error())
	}
	return &ToolResult{
		ForLLM:  string(respData),
		IsError: false,
	}
}

func (t *ExecTool) executeKill(args map[string]any) *ToolResult {
	sessionID, ok := args["sessionId"].(string)
	if !ok {
		return ErrorResult("sessionId 参数必填")
	}

	session, err := t.sessionManager.Get(sessionID)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			return ErrorResult(fmt.Sprintf("会话不存在：%s", sessionID))
		}
		return ErrorResult(err.Error())
	}

	if session.IsDone() {
		return ErrorResult(fmt.Sprintf("进程已退出，退出码 %d", session.GetExitCode()))
	}

	if err = session.Kill(); err != nil {
		return ErrorResult(fmt.Sprintf("终止会话失败：%v", err))
	}
	session.stopOrphanGuard()

	t.sessionManager.Remove(sessionID)

	resp := ExecResponse{
		SessionID: sessionID,
		Status:    "done",
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return ErrorResult(err.Error())
	}
	return &ToolResult{
		ForLLM:  string(data),
		ForUser: fmt.Sprintf("Session %s killed", sessionID),
		IsError: false,
	}
}

// keyMap 将按键名映射到对应的转义序列。
var keyMap = map[string]string{
	"enter":     "\r",
	"return":    "\r",
	"tab":       "\t",
	"escape":    "\x1b",
	"esc":       "\x1b",
	"space":     " ",
	"backspace": "\x7f",
	"bspace":    "\x7f",
	"up":        "\x1b[A",
	"down":      "\x1b[B",
	"right":     "\x1b[C",
	"left":      "\x1b[D",
	"home":      "\x1b[1~",
	"end":       "\x1b[4~",
	"pageup":    "\x1b[5~",
	"pagedown":  "\x1b[6~",
	"pgup":      "\x1b[5~",
	"pgdn":      "\x1b[6~",
	"insert":    "\x1b[2~",
	"ic":        "\x1b[2~",
	"delete":    "\x1b[3~",
	"del":       "\x1b[3~",
	"dc":        "\x1b[3~",
	"btab":      "\x1b[Z",
	"f1":        "\x1bOP",
	"f2":        "\x1bOQ",
	"f3":        "\x1bOR",
	"f4":        "\x1bOS",
	"f5":        "\x1b[15~",
	"f6":        "\x1b[17~",
	"f7":        "\x1b[18~",
	"f8":        "\x1b[19~",
	"f9":        "\x1b[20~",
	"f10":       "\x1b[21~",
	"f11":       "\x1b[23~",
	"f12":       "\x1b[24~",
}

// ss3KeysMap 将按键名映射到 SS3 转义序列
var ss3KeysMap = map[string]string{
	"up":    "\x1bOA",
	"down":  "\x1bOB",
	"right": "\x1bOC",
	"left":  "\x1bOD",
	"home":  "\x1bOH",
	"end":   "\x1bOF",
}

func detectPtyKeyMode(raw string) PtyKeyMode {
	const SMKX = "\x1b[?1h"
	const RMKX = "\x1b[?1l"

	lastSmkx := strings.LastIndex(raw, SMKX)
	lastRmkx := strings.LastIndex(raw, RMKX)

	if lastSmkx == -1 && lastRmkx == -1 {
		return PtyKeyModeNotFound
	}

	if lastSmkx > lastRmkx {
		return PtyKeyModeSS3
	}
	return PtyKeyModeCSI
}

// encodeKeyToken 将单个按键 token 编码为对应的转义序列。
// 支持：
//   - 具名按键："enter"、"tab"、"up"、"ctrl-c"、"alt-x" 等。
//   - Ctrl 修饰符："ctrl-c" 或 "c-c"（发送 Ctrl+字符）
//   - Alt 修饰符："alt-x" 或 "m-x"（发送 ESC+字符）
func encodeKeyToken(token string, ptyKeyMode PtyKeyMode) (string, error) {
	token = strings.ToLower(strings.TrimSpace(token))
	if token == "" {
		return "", nil
	}

	// 处理 ctrl-X 形式（c-x）
	if strings.HasPrefix(token, "c-") {
		char := token[2]
		if char >= 'a' && char <= 'z' {
			return string(rune(char) & 0x1f), nil // ctrl-a 到 ctrl-z
		}
		return "", fmt.Errorf("无效的 ctrl 组合键：%s", token)
	}

	// 处理 ctrl-X 形式（ctrl-x）
	if strings.HasPrefix(token, "ctrl-") {
		char := token[5]
		if char >= 'a' && char <= 'z' {
			return string(rune(char) & 0x1f), nil
		}
		return "", fmt.Errorf("无效的 ctrl 组合键：%s", token)
	}

	// 处理 alt-X 形式（m-x 或 alt-x）
	if strings.HasPrefix(token, "m-") || strings.HasPrefix(token, "alt-") {
		var char string
		if strings.HasPrefix(token, "m-") {
			char = token[2:]
		} else {
			char = token[4:]
		}
		if len(char) == 1 {
			return "\x1b" + char, nil
		}
		return "", fmt.Errorf("无效的 alt 组合键：%s", token)
	}

	// 处理特殊按键的 shift 修饰符（shift-up、shift-down 等）
	if strings.HasPrefix(token, "s-") || strings.HasPrefix(token, "shift-") {
		var key string
		if strings.HasPrefix(token, "s-") {
			key = token[2:]
		} else {
			key = token[6:]
		}
		// 应用 shift 修饰符：单字符按键返回大写形式
		if seq, ok := keyMap[key]; ok {
			// 对于转义序列，难以直接叠加 shift
			// 对于单字符按键（字母），返回大写形式
			if len(seq) == 1 {
				return strings.ToUpper(seq), nil
			}
			return seq, nil
		}
		return "", fmt.Errorf("未知的 shift 组合键：%s", key)
	}

	if ptyKeyMode == PtyKeyModeSS3 {
		if seq, ok := ss3KeysMap[token]; ok {
			return seq, nil
		}
	}

	if seq, ok := keyMap[token]; ok {
		return seq, nil
	}

	return "", fmt.Errorf("未知按键：%s（文本输入请使用 write action）", token)
}

// encodeKeySequence 将一组按键 token 编码为一个字符串。
func encodeKeySequence(tokens []string, ptyKeyMode PtyKeyMode) (string, error) {
	var result string
	for _, token := range tokens {
		seq, err := encodeKeyToken(token, ptyKeyMode)
		if err != nil {
			return "", err
		}
		result += seq
	}
	return result, nil
}

func (t *ExecTool) executeSendKeys(args map[string]any) *ToolResult {
	sessionID, ok := args["sessionId"].(string)
	if !ok {
		return ErrorResult("sessionId 参数必填")
	}

	keysStr, ok := args["keys"].(string)
	if !ok {
		return ErrorResult("keys 必须是字符串")
	}

	if keysStr == "" {
		return ErrorResult("keys 不能为空")
	}

	// 解析逗号分隔的按键名
	keyNames := strings.Split(keysStr, ",")
	var keys []string
	for _, k := range keyNames {
		k = strings.TrimSpace(k)
		if k != "" {
			keys = append(keys, k)
		}
	}

	if len(keys) == 0 {
		return ErrorResult("keys 不能为空")
	}

	session, err := t.sessionManager.Get(sessionID)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			return ErrorResult(fmt.Sprintf("会话不存在：%s", sessionID))
		}
		return ErrorResult(err.Error())
	}

	ptyKeyMode := session.GetPtyKeyMode()

	data, err := encodeKeySequence(keys, ptyKeyMode)
	if err != nil {
		return ErrorResult(fmt.Sprintf("无效按键：%v", err))
	}

	if session.IsDone() {
		return ErrorResult(fmt.Sprintf("进程已退出，退出码 %d", session.GetExitCode()))
	}

	if err = session.Write(data); err != nil {
		if errors.Is(err, ErrSessionDone) {
			return ErrorResult(fmt.Sprintf("进程已退出，退出码 %d", session.GetExitCode()))
		}
		return ErrorResult(fmt.Sprintf("发送按键失败：%v", err))
	}

	resp := ExecResponse{
		SessionID: sessionID,
		Status:    "running",
		Output:    fmt.Sprintf("已发送按键：%v", keys),
	}
	respData, err := json.Marshal(resp)
	if err != nil {
		return ErrorResult(err.Error())
	}
	return &ToolResult{
		ForLLM:  string(respData),
		IsError: false,
	}
}

// expandPowerShellEnvVars 将 PowerShell（$env:VAR）与 CMD（%VAR%）
// 两种环境变量语法展开为实际值。
func expandPowerShellEnvVars(cmd string) string {
	// 处理 PowerShell 风格：$env:VAR 与 ${env:VAR}
	rePs := regexp.MustCompile(`\$\{?env:(\w+)\}?`)
	cmd = rePs.ReplaceAllStringFunc(cmd, func(match string) string {
		varName := rePs.FindStringSubmatch(match)[1]
		if val := os.Getenv(varName); val != "" {
			return val
		}
		return match
	})

	// 处理 CMD 风格：%VAR%
	reCmd := regexp.MustCompile(`%([^%]+)%`)
	return reCmd.ReplaceAllStringFunc(cmd, func(match string) string {
		varName := reCmd.FindStringSubmatch(match)[1]
		if val := os.Getenv(varName); val != "" {
			return val
		}
		return match
	})
}

func (t *ExecTool) guardCommand(command, cwd string) string {
	cmd := strings.TrimSpace(command)
	lower := strings.ToLower(cmd)

	// 自定义 allow 规则可让命令免于拒绝检查。
	explicitlyAllowed := false
	for _, pattern := range t.customAllowPatterns {
		if pattern.MatchString(lower) {
			explicitlyAllowed = true
			break
		}
	}

	if !explicitlyAllowed {
		// 命令替换/参数展开三条规则只在 shell 真正会展开的位置匹配（见 shellExpansionDenyPatterns）。
		expansionMasked := ""
		for _, pattern := range t.denyPatterns {
			text := lower
			if isShellExpansionDenyPattern(pattern) {
				if expansionMasked == "" {
					expansionMasked = strings.ToLower(maskShellLiterals(cmd))
				}
				text = expansionMasked
			}
			if pattern.MatchString(text) {
				return "命令被安全护栏拦截（检测到危险模式；查环境变量用 printenv/command -v，读文件用 read_file/grep）"
			}
		}
	}

	if len(t.allowPatterns) > 0 {
		allowed := false
		for _, pattern := range t.allowPatterns {
			if pattern.MatchString(lower) {
				allowed = true
				break
			}
		}
		if !allowed {
			return "命令被安全护栏拦截（不在允许列表中）"
		}
	}

	if t.restrictToWorkspace {
		cwdPath, err := filepath.Abs(cwd)
		if err != nil {
			return ""
		}
		// 路径穿越：.../ 这类变体直接拒绝；.. 先按符号链接物理解析再判边界，
		// 解析后仍在工作区内的相对路径放行，只拒绝真正逃逸工作区的写法。
		if reason := t.pathTraversalDenyReason(cmd, cwdPath); reason != "" {
			return reason
		}

		// 这些 Web URL scheme 的路径部分（以 // 开头）应豁免工作区沙箱检查。
		// 有意排除 file:，使 file:// URI 仍会针对
		// 工作区边界进行校验。
		webSchemes := []string{"http:", "https:", "ftp:", "ftps:", "sftp:", "ssh:", "git:"}

		// 在 Windows 上，路径检查前先展开 ~ 与 PowerShell 环境变量（$env:VAR）
		if runtime.GOOS == "windows" {
			// 展开 PowerShell 环境变量（$env:VAR 与 ${env:VAR}）
			cmd = expandPowerShellEnvVars(cmd)
			// 为完整起见也展开 ~
			if home, err := os.UserHomeDir(); err == nil {
				cmd = strings.ReplaceAll(cmd, "~", filepath.FromSlash(home))
			}
		}

		matchIndices := absolutePathPattern.FindAllStringIndex(cmd, -1)

		for _, loc := range matchIndices {
			raw := cmd[loc[0]:loc[1]]

			// 跳过看起来来自 Web URL 的路径部分。
			// 解析 "https://github.com" 这类 URL 时，正则会把
			// "//github.com" 当作匹配项（即 "https:" 之后的路径部分）。
			// 这里使用精确的匹配位置（loc[0]），使同一命令中重复出现的
			// //path 子串各自按其位置分别判断。
			if strings.HasPrefix(raw, "//") && loc[0] > 0 {
				before := cmd[:loc[0]]
				isWebURL := false

				for _, scheme := range webSchemes {
					if strings.HasSuffix(before, scheme) {
						isWebURL = true
						break
					}
				}

				if isWebURL {
					continue
				}
			}

			// 跳过形如 "wttr.in/Beijing" 的无 scheme URL 路径。
			// 当 /path 前面紧邻的 token 看起来像域名，且该 token
			// 在本地文件系统中并不存在时，就把该路径视为 URL 的一部分，
			// 跳过工作区沙箱校验。
			//
			// 本地路径存在性检查可防止符号链接绕过：若
			// "foo.bar" 作为本地符号链接或目录存在，该路径
			// 仍会走完整的工作区校验（见 #2965）。
			if loc[0] > 0 && raw[0] == '/' {
				// 找到紧邻 "/" 之前的 token。
				j := loc[0] - 1
				for j >= 0 && !isShellTokenBoundary(cmd[j]) {
					j--
				}
				token := cmd[j+1 : loc[0]]
				if looksLikeDomain(token) && !localPathExists(cwd, token) {
					continue
				}
			}

			pathText := commandPathTextFromMatch(cmd, loc[0], loc[1])
			// 相对路径中的 .. 已由 pathTraversalDenyReason 跟踪 cd 并按符号链接物理解析、
			// 以工作区为边界判定过；这里不再以 cwd 为边界重复拒绝（cd sub && cat ../x 合法）。
			if !filepath.IsAbs(pathText) && hasParentSegment(pathText) {
				continue
			}
			p, err := commandPathAbs(pathText, cwdPath)
			if err != nil {
				continue
			}

			// Windows 专用：规范化路径，以阻止 ADS 与超长路径
			if runtime.GOOS == "windows" {
				// 去掉 \\?\ 前缀（超长路径）
				p = strings.TrimPrefix(p, `\\?\`)
				// 去掉 NTFS 备用数据流（仅当冒号不在位置 1，即不是盘符时）
				if idx := strings.Index(p, ":"); idx > 1 {
					p = p[:idx]
				}
			}

			// 检查符号链接与 junction
			resolved, err := filepath.EvalSymlinks(p)
			if err == nil {
				p = resolved
			}

			if safePaths[p] {
				continue
			}
			if isAllowedPath(p, t.allowedPathPatterns) {
				continue
			}

			// 同时规范化工作目录：在 macOS 上 /var 是指向
			// /private/var 的符号链接，否则解析后的目标路径
			// 会被误判为逃逸出工作区。
			cwdReal := cwdPath
			if resolvedCwd, resolveErr := filepath.EvalSymlinks(cwdPath); resolveErr == nil {
				cwdReal = resolvedCwd
			}
			rel, err := filepath.Rel(cwdReal, p)
			if err != nil {
				continue
			}
			if strings.HasPrefix(rel, "..") {
				// 拒绝前先回退到词法比较。
				if lexicalRel, lexicalErr := filepath.Rel(cwdPath, p); lexicalErr == nil && !strings.HasPrefix(lexicalRel, "..") {
					continue
				}
				return "命令被安全护栏拦截（路径位于工作目录之外；若为 awk/sed 的 /正则/，请改用 grep/read_file；工作区外路径请改用 MCP/技能工具）"
			}
		}
	}

	return ""
}

// ============================================================================
// shell 词法辅助：展开扫描与路径穿越判定
// ============================================================================

// isShellExpansionDenyPattern 判断 pattern 是否为 shell 展开类 deny 规则
// （按编译后的指针识别；用户自定义 deny 规则仍按原始命令匹配）。
func isShellExpansionDenyPattern(pattern *regexp.Regexp) bool {
	for _, expansion := range shellExpansionDenyPatterns {
		if pattern == expansion {
			return true
		}
	}
	return false
}

// shellExpansionScan 是命令字符串中 shell 展开位置的词法扫描结果。
type shellExpansionScan struct {
	commandSubst bool // 命令替换：未转义的反引号或 $(...)
	paramExpand  bool // 参数展开：$VAR、${...}、$1、$@、$'...' 等
}

// scanShellExpansion 按 POSIX shell 引号/转义规则扫描命令，报告 shell 真正会执行
// 展开的位置：
//   - 单引号内一切为字面量；
//   - 反斜杠转义后的 $ 与反引号是字面量（双引号内仅 \$ \` \" \\ 与换行可被转义）；
//   - $? $# $$ $! 只会展开为数字或空，无法隐藏程序名或路径，视为安全；
//   - 其余位置（未引用与双引号内）的 $VAR、${...}、$数字、$@、$*、$'...'、$(...)、
//     反引号均按真实展开报告。
func scanShellExpansion(command string) shellExpansionScan {
	scan, _ := scanShellWithMask(command)
	return scan
}

// maskShellLiterals 返回与 command 等长的字符串，其中单引号内与反斜杠转义的字符
// 被替换为空格，供展开类 deny 正则只在 shell 真正展开的位置匹配。
func maskShellLiterals(command string) string {
	_, masked := scanShellWithMask(command)
	return masked
}

func scanShellWithMask(command string) (shellExpansionScan, string) {
	var scan shellExpansionScan
	masked := []byte(command)
	inSingle, inDouble := false, false
	literal := func(index int) { masked[index] = ' ' }
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case inSingle:
			if c == '\'' {
				inSingle = false
			} else {
				literal(i)
			}
		case inDouble:
			switch c {
			case '"':
				inDouble = false
			case '\\':
				if i+1 < len(command) && strings.IndexByte("$`\"\\\n", command[i+1]) >= 0 {
					literal(i)
					literal(i + 1)
					i++
				}
			case '`':
				scan.commandSubst = true
			case '$':
				scanShellDollar(command, i, &scan, false)
			}
		default:
			switch c {
			case '\'':
				inSingle = true
			case '"':
				inDouble = true
			case '\\':
				if i+1 < len(command) {
					literal(i)
					literal(i + 1)
					i++
				}
			case '`':
				scan.commandSubst = true
			case '$':
				scanShellDollar(command, i, &scan, true)
			}
		}
	}
	return scan, string(masked)
}

// scanShellDollar 判断 command[index] 处 $ 之后的展开形式并记录风险。
func scanShellDollar(command string, index int, scan *shellExpansionScan, unquoted bool) {
	next := byte(0)
	if index+1 < len(command) {
		next = command[index+1]
	}
	switch {
	case next == '(':
		scan.commandSubst = true
	case next == '{':
		scan.paramExpand = true
	case next == '\'' && unquoted:
		// $'...'（ANSI-C 引号）可经转义序列构造任意字符串，按展开处理。
		scan.paramExpand = true
	case next == '?' || next == '#' || next == '$' || next == '!':
		// 只会展开为数字或空，无法隐藏程序名或路径。
	case isShellParamNameStart(next):
		scan.paramExpand = true
	}
}

// isShellParamNameStart 判断 c 是否可作为 $ 之后的参数名首字符
// （字母、下划线、数字、位置参数 $@/$* 与选项标志 $-）。
func isShellParamNameStart(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_', c >= '0' && c <= '9':
		return true
	case c == '@' || c == '*' || c == '-':
		return true
	}
	return false
}

// shellExpansionDeniedMessage 为 enforce 模式生成区分“命令替换/变量展开”的拒绝文案。
func shellExpansionDeniedMessage(scan shellExpansionScan) string {
	if scan.commandSubst {
		return "命令被安全护栏拦截：enforce 模式下不允许命令替换（`...` 或 $(...)）；如需运行外部程序请使用 exec 的结构化程序模式（program/args，等价 exec_program）并申请授权"
	}
	return "命令被安全护栏拦截：enforce 模式下不允许变量展开（$VAR、${...}、$1、$@ 等；单引号内、\\$ 转义与 $? 除外）；请改用字面量路径与参数，或使用 exec 的结构化程序模式（program/args，等价 exec_program）并申请授权"
}

// pathTraversalDenyReason 判断命令中的 .. 是否真正逃逸工作区，返回空串表示通过：
//   - .../ 这类多点点段按路径穿越变体直接拒绝；
//   - 含 .. 的路径按符号链接物理解析（与内核一致，避免 link/../x 被词法清理误判），
//     解析后仍在工作区内的放行（如 cd skills/x && cat ../../.artifacts/a.txt）；
//   - 解析后逃逸工作区的拒绝；cd 之后的 .. 以切换后的目录为基准。
func (t *ExecTool) pathTraversalDenyReason(command, cwdPath string) string {
	if pathTraversalVariantPattern.MatchString(command) {
		return "命令被安全护栏拦截（检测到路径穿越）"
	}
	workspaceReal := t.workspaceRealPath(cwdPath)
	base := cwdPath
	for _, segment := range splitShellSegments(command) {
		words := splitShellWords(segment)
		for len(words) > 0 && isEnvAssignment(words[0]) {
			words = words[1:]
		}
		if len(words) == 0 {
			continue
		}
		if strings.EqualFold(unquoteShellWord(words[0]), "cd") {
			base = cdTraversalBase(words, base, workspaceReal)
			continue
		}
		for _, word := range words {
			token := unquoteShellWord(word)
			candidates := []string{token}
			// --flag=../../x 这类写法中 = 之后才是路径。
			if idx := strings.IndexByte(token, '='); idx >= 0 && idx+1 < len(token) {
				candidates = append(candidates, token[idx+1:])
			}
			if !hasParentSegment(token) {
				continue
			}
			for _, candidate := range candidates {
				if !hasParentSegment(candidate) {
					continue
				}
				resolved := resolveDotDotPath(base, candidate)
				if !isWithinWorkspacePath(resolved, workspaceReal) {
					return fmt.Sprintf(
						"命令被安全护栏拦截（检测到路径穿越：%s 解析后位于工作区之外；请使用工作区内相对路径，或通过 cwd 参数切换工作目录后再引用）",
						candidate,
					)
				}
			}
		}
	}
	return ""
}

// workspaceRealPath 返回符号链接规范化后的工作区绝对路径；未配置工作区时回退为 fallback。
func (t *ExecTool) workspaceRealPath(fallback string) string {
	workspace := strings.TrimSpace(t.workingDir)
	if workspace == "" {
		return filepath.Clean(fallback)
	}
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return filepath.Clean(fallback)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

// cdTraversalBase 计算 cd 之后 .. 相对路径的解析基准目录。
// 无法静态确定目标（缺省进入 HOME、-、~、含 $）时按最保守的工作区根处理：
// 从工作区根出发的任何 ../ 都会逃逸并被拒绝。
func cdTraversalBase(words []string, base, workspaceReal string) string {
	if len(words) < 2 {
		return workspaceReal
	}
	target := unquoteShellWord(words[1])
	if target == "" || target == "-" || strings.ContainsAny(target, "$`") || strings.HasPrefix(target, "~") {
		return workspaceReal
	}
	next := resolveDotDotPath(base, target)
	if resolved, err := filepath.EvalSymlinks(next); err == nil {
		next = resolved
	}
	if !isWithinWorkspacePath(next, workspaceReal) {
		return workspaceReal
	}
	return next
}

// resolveDotDotPath 解析含 .. 的路径：逐段拼接，每一段都对已存在的前缀做符号链接解析，
// 遇到 .. 时取物理解析后的父目录，与内核解析语义一致，避免 “link/../x” 经词法清理后
// 被误判为工作区内路径。token 为绝对路径时从根目录开始解析，否则基于 base。
func resolveDotDotPath(base, token string) string {
	current := resolveExistingPath(base)
	if filepath.IsAbs(token) {
		volume := filepath.VolumeName(token)
		current = filepath.Clean(token[:len(volume)+1])
		token = token[len(volume)+1:]
	}
	for _, segment := range strings.FieldsFunc(token, func(r rune) bool { return r == '/' || r == '\\' }) {
		switch segment {
		case "", ".":
			continue
		case "..":
			current = filepath.Dir(current)
		default:
			current = resolveExistingPath(filepath.Join(current, segment))
		}
	}
	return filepath.Clean(current)
}

// resolveExistingPath 返回符号链接规范化后的路径；路径不存在时原样返回。
func resolveExistingPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

// unquoteShellWord 去掉 shell 词两侧的引号（splitShellWords 保留引号）。
func unquoteShellWord(word string) string {
	return strings.Trim(strings.TrimSpace(word), "\"'")
}

func commandPathAbs(pathText, cwdPath string) (string, error) {
	if filepath.IsAbs(pathText) {
		return filepath.Abs(pathText)
	}
	return filepath.Abs(filepath.Join(cwdPath, pathText))
}

func commandPathTextFromMatch(cmd string, start, end int) string {
	raw := cmd[start:end]
	if !strings.HasPrefix(raw, "/") || isUnixAbsolutePathMatchStart(cmd, start) {
		return raw
	}

	tokenStart, tokenEnd := shellTokenBounds(cmd, start)
	prefix := cmd[tokenStart:start]
	// 对于 --flag=rel/path，校验其取值。对于 -isystem/path 这类
	// 选项与路径粘连的歧义形式，保守地保留以斜杠开头的路径。
	if eq := strings.IndexByte(prefix, '='); eq >= 0 {
		return cmd[tokenStart+eq+1 : tokenEnd]
	}
	if strings.HasPrefix(prefix, "-") {
		return raw
	}
	return cmd[tokenStart:tokenEnd]
}

func shellTokenBounds(cmd string, idx int) (int, int) {
	start := idx
	for start > 0 && !isShellTokenBoundary(cmd[start-1]) {
		start--
	}
	end := idx
	for end < len(cmd) && !isShellTokenBoundary(cmd[end]) {
		end++
	}
	return start, end
}

// isUnixAbsolutePathMatchStart 在以 "/" 开头的正则匹配确实是绝对路径
// token（而非 "skills/foo.py" 这类相对路径内部的分隔符）时返回 true。
func isUnixAbsolutePathMatchStart(cmd string, idx int) bool {
	if idx <= 0 {
		return true
	}

	prev := cmd[idx-1]
	if isShellTokenBoundary(prev) || prev == '=' || prev == ',' || prev == '(' || prev == '[' || prev == '{' {
		return true
	}

	j := idx - 1
	for j >= 0 && !isShellTokenBoundary(cmd[j]) {
		j--
	}
	prefix := cmd[j+1 : idx]

	return strings.HasPrefix(prefix, "-") && !strings.Contains(prefix, "=")
}

// isShellTokenBoundary 在 b 是 shell 命令中用于分隔 token 的字节
// （空格、制表符、冒号、分号、管道符等）时返回 true。
func isShellTokenBoundary(b byte) bool {
	switch b {
	case ' ', '\t', ':', ';', '|', '&', '<', '>', '\'', '"', '`', '\n', '\r':
		return true
	}
	return false
}

// looksLikeDomain 在 s 看起来像 DNS 域名时返回 true：
// 至少包含一个点、以字母或数字开头，
// 且不以常见文件扩展名结尾。
func looksLikeDomain(s string) bool {
	if len(s) < 3 || !strings.ContainsRune(s, '.') {
		return false
	}
	first := s[0]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z') || (first >= '0' && first <= '9')) {
		return false
	}
	// 排除以常见文件/编程语言扩展名结尾的 token，
	// 例如 "script.py"、"main.go"、"app.exe"。
	if idx := strings.LastIndexByte(s, '.'); idx >= 0 {
		ext := strings.ToLower(s[idx+1:])
		if commonFileExtension(ext) {
			return false
		}
	}
	return true
}

// commonFileExtension 在 ext 是强烈表明本地文件（而非域名 TLD）的
// 文件扩展名时返回 true。
func commonFileExtension(ext string) bool {
	switch ext {
	case "py", "js", "ts", "tsx", "jsx", "go", "rs", "rb", "php",
		"java", "c", "cpp", "h", "hpp", "cs", "swift", "kt", "scala",
		"sh", "bash", "zsh", "fish", "ps1", "bat", "cmd",
		"txt", "md", "rst", "log", "json", "yaml", "yml", "toml",
		"xml", "html", "css", "scss", "ini", "cfg", "conf", "env",
		"exe", "dll", "so", "dylib", "lib", "a", "o", "obj",
		"zip", "tar", "gz", "bz2", "xz", "7z", "rar",
		"png", "jpg", "jpeg", "gif", "svg", "ico", "bmp", "webp",
		"mp3", "mp4", "wav", "avi", "mov", "mkv", "flac",
		"pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx",
		"pub", "pem", "key", "crt", "cer", "p12", "pfx",
		"bak", "tmp", "swp", "lock",
		"ttf", "otf", "woff", "woff2", "eot",
		"deb", "rpm", "apk", "msi", "dmg",
		"sql", "sqlite", "db":
		return true
	}
	return false
}

// localPathExists 在给定 token 相对于 cwd 能解析到
// 已存在的文件系统条目时返回 true。
func localPathExists(cwd, token string) bool {
	info, err := os.Lstat(filepath.Join(cwd, token))
	return err == nil && info != nil
}

func (t *ExecTool) SetTimeout(timeout time.Duration) {
	t.timeout = timeout
}

func (t *ExecTool) SetRestrictToWorkspace(restrict bool) {
	t.restrictToWorkspace = restrict
}

func (t *ExecTool) SetAllowPatterns(patterns []string) error {
	t.allowPatterns = make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return fmt.Errorf("invalid allow pattern %q: %w", p, err)
		}
		t.allowPatterns = append(t.allowPatterns, re)
	}
	return nil
}

// ============================================================================
// T31-083：exec 工作区化与 exec_program 结构化 argv
// ============================================================================
//
// 拆分语义（与 WS5 契约 §3、设计文档 §10.2 一致）：
//   - exec：仍保留 shell 语义（既有工具名/参数兼容），但只允许工作区内脚本与
//     shell 内建命令；enforce 模式下任何外部程序一律拒绝并提示改用 exec_program；
//   - exec_program：外部程序唯一入口，结构化 argv、不经过 shell、程序白名单由
//     security.exec.* / security.grants 判定（默认 deny/ask，租约/授权后允许）。
//
// 兼容性：shadow（默认）下 exec 完全沿用旧行为（只审计不拦截，见 T31-081 的
// agent 层 Gate）；强制迁移（T31-085）后再切换 enforce。exec_program 为新增入口，
// 提供 NewExecProgramTool 构造器；同时 exec 支持 program/args 参数走同一实现，
// 使模型在工具注册尚未扩展时也能使用结构化执行。

const execProgramToolName = "exec_program"

// shellBuiltins 是 POSIX shell 内建命令（不启动外部程序）。
var shellBuiltins = map[string]struct{}{
	":": {}, "true": {}, "false": {}, "echo": {}, "printf": {}, "test": {}, "[": {},
	"cd": {}, "pwd": {}, "export": {}, "unset": {}, "set": {}, "read": {},
	"exit": {}, "return": {}, "shift": {}, "umask": {}, "wait": {}, "trap": {},
	"type": {}, "hash": {}, "jobs": {}, "fg": {}, "bg": {}, "times": {},
	"ulimit": {}, "getopts": {}, "local": {}, "let": {},
}

// 编译期检查：exec_program 实现工具接口。
var _ Tool = (*ExecProgramTool)(nil)

// execAccessCall 构造 exec 系列工具的判定元数据。
func (t *ExecTool) withCall(ctx context.Context, args map[string]any) context.Context {
	call := access.ToolCall{
		Tool:       t.Name(),
		Args:       args,
		Workspace:  t.workingDir,
		AgentID:    toolshared.ToolAgentID(ctx),
		SessionKey: toolshared.ToolSessionKey(ctx),
		Channel:    toolshared.ToolChannel(ctx),
		ChatID:     toolshared.ToolChatID(ctx),
		ArgsDigest: access.ArgsDigest(args),
	}
	// 复用调用方预先写入的判定身份（测试/嵌入式按 agent 层同样的元数据调用）。
	if existing, ok := access.ToolCallFromContext(ctx); ok {
		if call.AgentID == "" {
			call.AgentID = existing.AgentID
		}
		if call.SessionKey == "" {
			call.SessionKey = existing.SessionKey
		}
		if call.TurnID == "" {
			call.TurnID = existing.TurnID
		}
		if call.Channel == "" {
			call.Channel = existing.Channel
		}
		if call.ChatID == "" {
			call.ChatID = existing.ChatID
		}
	}
	return access.WithToolCallContext(ctx, call)
}

// engineOrProcess 返回生效的访问控制引擎（显式注入优先，其次进程级注册）。
func (t *ExecTool) engineOrProcess() *access.Engine {
	if t == nil {
		return nil
	}
	if engine := t.accessEngine.Load(); engine != nil {
		return engine
	}
	return access.ProcessEngine()
}

// SetAccessEngine 显式注入访问控制引擎（测试/嵌入式用法）。
func (t *ExecTool) SetAccessEngine(engine *access.Engine) {
	if t == nil {
		return
	}
	t.accessEngine.Store(engine)
}

// programModeArgs 报告本次调用是否为 exec_program 结构化模式。
func programModeArgs(args map[string]any) (string, bool) {
	program, _ := args["program"].(string)
	program = strings.TrimSpace(program)
	return program, program != ""
}

// executeProgramMode 在 exec 工具上分派结构化 program 模式。
func (t *ExecTool) executeProgramMode(ctx context.Context, args map[string]any) *ToolResult {
	if getBoolArg(args, "background") || getBoolArg(args, "pty") {
		return ErrorResult("exec_program 模式不支持 background/pty；请使用同步结构化执行")
	}
	return t.runProgram(ctx, args)
}

// runProgram 执行结构化 argv 程序（无 shell）。
func (t *ExecTool) runProgram(ctx context.Context, args map[string]any) *ToolResult {
	ctx = t.withCall(ctx, args)
	rawProgram, _ := args["program"].(string)
	program, err := resolveProgramPath(strings.TrimSpace(rawProgram), t.workingDir)
	if err != nil {
		return ErrorResult(err.Error())
	}
	argv, err := parseProgramArgs(args["args"])
	if err != nil {
		return ErrorResult(err.Error())
	}
	cwd, err := t.resolveProgramCwd(args)
	if err != nil {
		return ErrorResult(err.Error())
	}
	// 访问控制：先判定程序本身；程序被拒绝时直接失败，不再为参数中的外部路径
	// 等待读取审批（避免 120s 审批超时后才报“程序未授权”）。
	if denied := t.gateProgram(ctx, program); denied != "" {
		return ErrorResult(denied)
	}
	accessibleArgs, err := t.validateProgramArgs(ctx, program, argv, cwd)
	if err != nil {
		return ErrorResult(err.Error())
	}
	timeout, err := t.resolveTimeout(args)
	if err != nil {
		return ErrorResult(err.Error())
	}
	logger.InfoCF("shell", "exec_program 执行", map[string]any{
		"program":        program,
		"argc":           len(accessibleArgs),
		"cwd":            cwd,
		"timeout_second": timeout.Seconds(),
	})
	return t.runCommand(ctx, timeout, func(cmdCtx context.Context) *exec.Cmd {
		cmd := exec.CommandContext(cmdCtx, program, accessibleArgs...)
		if cwd != "" {
			cmd.Dir = cwd
		}
		return cmd
	})
}

// gateProgram 对结构化执行做访问控制判定；返回空串表示放行。
func (t *ExecTool) gateProgram(ctx context.Context, program string) string {
	engine := t.engineOrProcess()
	if engine == nil {
		// 访问控制未初始化（配置编译失败/嵌入式测试）：保持既有无护栏行为，
		// 但显式告警，避免静默误以为已受控。
		logger.WarnCF("shell", "访问控制未初始化，exec_program 未做授权判定", map[string]any{
			"program": program,
		})
		return ""
	}
	call, ok := access.ToolCallFromContext(ctx)
	if !ok {
		call = access.ToolCall{Tool: t.Name(), Workspace: t.workingDir}
	}
	decision, _, err := engine.CheckProcTool(ctx, call, program)
	if err != nil {
		return access.ToolDeniedMessage(decision, err)
	}
	if !decision.Allowed() {
		return access.ToolDeniedMessage(decision, nil)
	}
	return ""
}

// checkShellExecution 在 enforce 模式下静态校验 shell 命令：
// 仅允许 shell 内建命令与工作区内脚本，任何外部程序一律拒绝并提示 exec_program。
// shadow/off/无引擎时返回空串（完全沿用旧行为）。
func (t *ExecTool) checkShellExecution(ctx context.Context, args map[string]any, command, cwd string) string {
	engine := t.engineOrProcess()
	if engine == nil || engine.Mode() != access.ModeEnforce {
		return ""
	}
	workspace := strings.TrimSpace(t.workingDir)
	if workspace == "" {
		return ""
	}
	workspaceReal := workspace
	if resolved, err := filepath.EvalSymlinks(workspace); err == nil {
		workspaceReal = resolved
	}
	programs, denied := analyzeWorkspaceShellCommand(command, cwd, workspaceReal)
	if denied != "" {
		t.recordShellDenyEvent(ctx, command, denied)
		return denied
	}
	call, ok := access.ToolCallFromContext(ctx)
	if !ok {
		call = access.ToolCall{Tool: t.Name(), Workspace: t.workingDir}
	}
	for _, program := range programs {
		decision, _, err := engine.CheckProcTool(ctx, call, program)
		if err != nil {
			return access.ToolDeniedMessage(decision, err)
		}
		if !decision.Allowed() {
			return access.ToolDeniedMessage(decision, nil)
		}
	}
	return ""
}

// recordShellDenyEvent 为“未进入引擎判定”的静态拒绝补写审计（审计完整性）。
func (t *ExecTool) recordShellDenyEvent(ctx context.Context, command, reason string) {
	engine := t.engineOrProcess()
	if engine == nil {
		return
	}
	audit := engine.Audit()
	if audit == nil {
		return
	}
	call, ok := access.ToolCallFromContext(ctx)
	if !ok {
		call = access.ToolCall{Tool: t.Name(), Workspace: t.workingDir}
	}
	audit.Record(access.Event{
		EventType:  access.EventDeny,
		Mode:       string(engine.Mode()),
		AgentID:    call.AgentID,
		SessionKey: call.SessionKey,
		TurnID:     call.TurnID,
		Tool:       t.Name(),
		ToolCallID: call.ToolCallID,
		Resource:   &access.Resource{Kind: access.KindProc, Program: firstCommandToken(command)},
		Ops:        []access.Op{access.OpExec},
		Decision:   string(access.DecisionDeny),
		Reason:     reason,
		ArgsDigest: call.ArgsDigest,
		Risk:       string(access.RiskHigh),
	})
}

// firstCommandToken 返回命令首个 token（审计展示用，截断过长内容）。
func firstCommandToken(command string) string {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return ""
	}
	token := fields[0]
	if len(token) > 120 {
		token = token[:120]
	}
	return token
}

// analyzeWorkspaceShellCommand 静态分析 shell 命令：返回需要判定审计的工作区
// 脚本列表；发现外部程序/越界 cd/无法静态校验的语法时返回拒绝文案。
func analyzeWorkspaceShellCommand(command, cwd, workspaceReal string) ([]string, string) {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, "command 参数必填"
	}
	// 变量展开/命令替换会让静态分析失效（可能隐藏外部程序），enforce 下直接拒绝。
	// 只对 shell 真正会展开的位置判定：单引号内与 \$ 转义后的 $/反引号是字面量
	//（如 grep 'foo$'、awk '{print $4}'），$? 等只会展开为数字，均不拦截；
	// 未引用或双引号内的 $VAR、${...}、$(...)、反引号仍然拒绝。
	if scan := scanShellExpansion(command); scan.commandSubst || scan.paramExpand {
		return nil, shellExpansionDeniedMessage(scan)
	}
	segments := splitShellSegments(command)
	if len(segments) == 0 {
		return nil, "command 参数必填"
	}
	var programs []string
	currentDir := cwd
	if currentDir == "" {
		currentDir = workspaceReal
	}
	for _, segment := range segments {
		fields := splitShellWords(segment)
		if len(fields) == 0 {
			continue
		}
		// 跳过前置环境变量赋值（VAR=value）。
		for len(fields) > 0 && isEnvAssignment(fields[0]) {
			fields = fields[1:]
		}
		if len(fields) == 0 {
			continue
		}
		token := fields[0]
		// 绕过内建前缀包装（exec/command/builtin）后取真实命令。
		for {
			lower := strings.ToLower(token)
			if lower == "exec" || lower == "command" || lower == "builtin" {
				if len(fields) < 2 {
					break
				}
				fields = fields[1:]
				token = fields[0]
				continue
			}
			break
		}
		if token == "" {
			continue
		}
		lower := strings.ToLower(token)
		switch lower {
		case "cd":
			target := ""
			if len(fields) > 1 {
				target = strings.Trim(strings.TrimSpace(fields[1]), `"'`)
			}
			resolved, denied := resolveCdTarget(target, currentDir, workspaceReal)
			if denied != "" {
				return nil, denied
			}
			currentDir = resolved
			continue
		case "source", ".":
			if len(fields) < 2 {
				return nil, "命令被安全护栏拦截：source/. 缺少脚本路径"
			}
			if _, denied := resolveWorkspaceScript(fields[1], currentDir, workspaceReal); denied != "" {
				return nil, denied
			}
			continue
		case "eval":
			return nil, "命令被安全护栏拦截：enforce 模式下不允许 eval"
		}
		if _, ok := shellBuiltins[lower]; ok {
			continue
		}
		script, denied := resolveWorkspaceScript(token, currentDir, workspaceReal)
		if denied != "" {
			if filepath.IsAbs(token) || strings.HasPrefix(token, ".") {
				return nil, denied
			}
			// 裸命令名：按 PATH 解析，仍不在工作区内 → 外部程序拒绝。
			if looked, lookErr := exec.LookPath(token); lookErr == nil {
				_ = looked
				return nil, externalProgramDeniedMessage(token, workspaceReal)
			}
			return nil, denied
		}
		programs = append(programs, script)
	}
	return programs, ""
}

// externalProgramDeniedMessage 生成“exec 仅工作区，外部程序走 exec_program”文案。
func externalProgramDeniedMessage(program, workspace string) string {
	_ = workspace
	return "命令被安全护栏拦截：exec 仅允许工作区内脚本与 shell 内建命令，外部程序 " +
		program + " 需要改用 exec 的结构化程序模式（program/args，等价 exec_program）并申请授权（security.exec.allow_programs / 审批租约）"
}

// resolveWorkspaceScript 解析命令/脚本 token，要求落在工作区内且（若存在）是
// 普通文件；返回规范化绝对路径。
func resolveWorkspaceScript(token, cwd, workspaceReal string) (string, string) {
	token = strings.Trim(strings.TrimSpace(token), `"'`)
	if token == "" {
		return "", "命令被安全护栏拦截：存在空命令名"
	}
	if strings.ContainsRune(token, 0) {
		return "", "命令被安全护栏拦截：命令含非法 NUL 字符"
	}
	target := token
	if !filepath.IsAbs(target) {
		if !strings.ContainsRune(target, filepath.Separator) && !strings.HasPrefix(target, ".") {
			// 裸命令名：交给调用方按 PATH 解析。
			return "", externalProgramDeniedMessage(token, workspaceReal)
		}
		target = resolveDotDotPath(cwd, target)
	} else {
		target = resolveDotDotPath(string(filepath.Separator), target)
	}
	targetReal, err := filepath.EvalSymlinks(target)
	if err != nil {
		if os.IsNotExist(err) {
			// 脚本不存在：仍按路径边界判定，避免用“不存在”探测越界路径。
			targetReal = target
		} else {
			return "", "命令被安全护栏拦截（路径解析失败：" + err.Error() + "）"
		}
	}
	if !isWithinWorkspacePath(targetReal, workspaceReal) && !isWithinWorkspacePath(target, workspaceReal) {
		return "", "命令被安全护栏拦截：脚本 " + token + " 位于工作区之外；如需运行外部程序请使用 exec 的结构化程序模式（program/args，等价 exec_program）并申请授权"
	}
	if info, statErr := os.Stat(target); statErr == nil && info.IsDir() {
		return "", "命令被安全护栏拦截：目标是目录而非脚本：" + token
	}
	return targetReal, ""
}

// resolveCdTarget 校验 cd 目标并返回新的当前目录。
func resolveCdTarget(target, cwd, workspaceReal string) (string, string) {
	if target == "" || target == "-" {
		return "", "命令被安全护栏拦截：enforce 模式下 cd 必须显式指定工作区内目录（禁止 cd 到 HOME/上一条目录）"
	}
	if target == "~" || strings.HasPrefix(target, "~/") || strings.Contains(target, "$") {
		return "", "命令被安全护栏拦截：enforce 模式下禁止 cd 到工作区外（HOME/变量展开）"
	}
	targetPath := target
	if !filepath.IsAbs(targetPath) {
		targetPath = resolveDotDotPath(cwd, targetPath)
	} else {
		targetPath = resolveDotDotPath(string(filepath.Separator), targetPath)
	}
	resolved := targetPath
	if real, err := filepath.EvalSymlinks(targetPath); err == nil {
		resolved = real
	}
	if !isWithinWorkspacePath(resolved, workspaceReal) && !isWithinWorkspacePath(targetPath, workspaceReal) {
		return "", "命令被安全护栏拦截：cd 目标 " + target + " 位于工作区之外"
	}
	return resolved, ""
}

// isWithinWorkspacePath 判断路径是否位于工作区（含符号链接规范化后的路径）。
func isWithinWorkspacePath(candidate, workspaceReal string) bool {
	candidate = filepath.Clean(candidate)
	workspaceReal = filepath.Clean(workspaceReal)
	if candidate == workspaceReal {
		return true
	}
	rel, err := filepath.Rel(workspaceReal, candidate)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// isEnvAssignment 判断 token 是否为 VAR=value 形式的环境变量赋值。
func isEnvAssignment(token string) bool {
	index := strings.IndexByte(token, '=')
	if index <= 0 {
		return false
	}
	name := token[:index]
	for i, r := range name {
		if r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
			continue
		}
		if i > 0 && r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return true
}

// splitShellSegments 按 shell 命令分隔符切分（; & | && || 换行），忽略引号内内容。
func splitShellSegments(command string) []string {
	var segments []string
	var current strings.Builder
	var quote rune
	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if quote != 0 {
			current.WriteRune(r)
			if r == quote {
				quote = 0
			}
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			current.WriteRune(r)
			continue
		}
		switch r {
		case ';', '&', '|', '\n':
			segments = append(segments, current.String())
			current.Reset()
		default:
			current.WriteRune(r)
		}
	}
	segments = append(segments, current.String())
	return segments
}

// splitShellWords 按空白切分命令片段（忽略引号内空白，保留引号内容）。
func splitShellWords(segment string) []string {
	var words []string
	var current strings.Builder
	var quote rune
	flushed := false
	flush := func() {
		if current.Len() > 0 || flushed {
			words = append(words, current.String())
		}
		current.Reset()
		flushed = false
	}
	for _, r := range segment {
		if quote != 0 {
			current.WriteRune(r)
			if r == quote {
				quote = 0
			}
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			current.WriteRune(r)
			continue
		}
		if r == ' ' || r == '\t' || r == '\r' {
			if current.Len() > 0 {
				flush()
			}
			continue
		}
		current.WriteRune(r)
	}
	if current.Len() > 0 {
		flush()
	}
	return words
}

// parseProgramArgs 解析 exec_program 的 args（JSON 数组，元素必须为字符串）。
func parseProgramArgs(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		if typed, okString := raw.([]string); okString {
			return append([]string(nil), typed...), nil
		}
		return nil, fmt.Errorf("args 参数必须是字符串数组")
	}
	argv := make([]string, 0, len(items))
	for i, item := range items {
		value, okString := item.(string)
		if !okString {
			return nil, fmt.Errorf("args[%d] 必须是字符串", i)
		}
		if strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("args[%d] 含非法 NUL 字符", i)
		}
		argv = append(argv, value)
	}
	return argv, nil
}

// resolveProgramPath 解析并校验程序路径：PATH 名 → 绝对路径 → realpath；
// 必须是存在的普通可执行文件；拒绝带 shell 元字符的“伪程序”。
func resolveProgramPath(program, workspace string) (string, error) {
	program = strings.TrimSpace(program)
	if program == "" {
		return "", fmt.Errorf("program 参数必填")
	}
	if strings.ContainsRune(program, 0) {
		return "", fmt.Errorf("program 含非法 NUL 字符")
	}
	if strings.ContainsAny(program, "|&;<>()`$*?[]{} \t\n\"'\\") {
		return "", fmt.Errorf("program 必须是单个可执行文件路径（不允许 shell 元字符/参数混写）：%q", program)
	}
	var resolved string
	switch {
	case filepath.IsAbs(program):
		resolved = program
	case strings.HasPrefix(program, "."+string(filepath.Separator)) || strings.HasPrefix(program, ".."+string(filepath.Separator)):
		base := strings.TrimSpace(workspace)
		if base == "" {
			base, _ = os.Getwd()
		}
		resolved = filepath.Join(base, program)
	default:
		looked, err := exec.LookPath(program)
		if err != nil {
			return "", fmt.Errorf("程序不存在或不在 PATH 中：%s", program)
		}
		resolved = looked
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", fmt.Errorf("程序路径解析失败：%w", err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("程序不存在：%s", program)
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", fmt.Errorf("程序不存在：%s", program)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("程序不是普通文件：%s", program)
	}
	if info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("程序没有可执行权限：%s", program)
	}
	return real, nil
}

// resolveProgramCwd 解析结构化执行的 cwd（缺省工作区；显式值必须通过旧边界
// 校验且符号链接解析后不逃逸工作区）。
func (t *ExecTool) resolveProgramCwd(args map[string]any) (string, error) {
	cwd := t.workingDir
	raw, hasCwd := args["cwd"].(string)
	if hasCwd && strings.TrimSpace(raw) != "" {
		resolved, err := validatePathWithAllowPaths(strings.TrimSpace(raw), t.workingDir, t.restrictToWorkspace, t.allowedPathPatterns)
		if err != nil {
			return "", fmt.Errorf("命令被安全护栏拦截（cwd 无效：%v）", err)
		}
		cwd = resolved
	}
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}
	if cwd == "" {
		return "", fmt.Errorf("无法确定工作目录")
	}
	resolved, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", fmt.Errorf("命令被安全护栏拦截（cwd 解析失败：%v）", err)
	}
	if t.restrictToWorkspace && strings.TrimSpace(t.workingDir) != "" {
		workspaceReal := t.workingDir
		if realWS, wsErr := filepath.EvalSymlinks(t.workingDir); wsErr == nil {
			workspaceReal = realWS
		}
		if isAllowedPath(resolved, t.allowedPathPatterns) {
			return resolved, nil
		}
		if !isWithinWorkspacePath(resolved, workspaceReal) {
			return "", fmt.Errorf("命令被安全护栏拦截（工作目录逃逸工作区）")
		}
	}
	return resolved, nil
}

// validateProgramArgs 逐个校验 argv：路径型参数做边界/授权判定。
//   - 解释器内联代码（python -c、sh -c、node -e 等选项之后的参数）是代码串而非路径，不参与校验；
//   - 含 .. 的参数按符号链接物理解析后判定：仍在工作区内的放行，逃逸工作区的直接拒绝；
//   - 内核伪设备、工作区内路径、已授权程序以及已授权解释器的运行时依赖目录
//     （site-packages/dist-packages、lib/python3.x 标准库）不触发读取审批；
//   - 其余外部路径按读操作走授权/审批，被拒绝或审批不可用时立即返回可执行提示。
func (t *ExecTool) validateProgramArgs(ctx context.Context, program string, argv []string, cwd string) ([]string, error) {
	engine := t.engineOrProcess()
	workspace := strings.TrimSpace(t.workingDir)
	workspaceReal := workspace
	if workspace != "" {
		if realWS, err := filepath.EvalSymlinks(workspace); err == nil {
			workspaceReal = realWS
		}
	}
	call, ok := access.ToolCallFromContext(ctx)
	if !ok {
		call = access.ToolCall{Tool: t.Name(), Workspace: t.workingDir}
	}
	programBase := programBaseName(program)
	var policy *access.Policy
	if engine != nil {
		policy = engine.PolicySnapshot()
	}
	// 已授权解释器的运行时依赖目录只读豁免：sys.path.append('/usr/local/lib/python3.9/site-packages')
	// 这类参数引用的是解释器安装目录而非用户数据，执行授权已隐含对其的读取。
	runtimeExempt := policy != nil && isInterpreterProgram(programBase) && policy.IsAllowedProgram(program)
	for i, arg := range argv {
		if strings.ContainsRune(arg, 0) {
			return nil, fmt.Errorf("args[%d] 含非法 NUL 字符", i)
		}
		if i > 0 && inlineCodeFlag(programBase, argv[i-1]) {
			// 内联代码串中的 / 与 .. 属于代码内容，不是文件路径。
			continue
		}
		for _, candidate := range pathCandidatesInArg(arg) {
			abs := candidate
			if !filepath.IsAbs(abs) {
				abs = resolveDotDotPath(cwd, abs)
			} else {
				abs = resolveDotDotPath(string(filepath.Separator), abs)
			}
			resolved := abs
			if real, err := filepath.EvalSymlinks(abs); err == nil {
				resolved = real
			}
			// 含 .. 的参数：解析后仍在工作区内的放行（如 cwd=skills/x 时的 ../../.artifacts），
			// 真正逃逸工作区的直接拒绝，不进入审批等待。
			if hasParentSegment(candidate) && workspaceReal != "" &&
				!isWithinWorkspacePath(abs, workspaceReal) && !isWithinWorkspacePath(resolved, workspaceReal) {
				return nil, fmt.Errorf("args[%d] 含路径穿越（..）：%s 解析后位于工作区之外；请使用工作区内相对路径，或通过 cwd 参数切换工作目录后再引用", i, candidate)
			}
			// 内核伪设备（/dev/null 等）不含用户数据，命令模式的护栏已放行；
			// 结构化参数保持一致，避免 curl -o /dev/null 这类常规写法触发读取审批。
			if safePaths[abs] || safePaths[resolved] {
				continue
			}
			if workspaceReal != "" && (isWithinWorkspacePath(abs, workspaceReal) || isWithinWorkspacePath(resolved, workspaceReal)) {
				continue
			}
			if isAllowedPath(resolved, t.allowedPathPatterns) || isAllowedPath(abs, t.allowedPathPatterns) {
				continue
			}
			if engine == nil {
				continue
			}
			// 参数中出现的已授权程序（args[0] 重复程序路径、env <program> 等）：
			// 执行授权已隐含读取程序文件，不再按文件读取申请审批（同时匹配原始路径与
			// 符号链接解析后的路径）。
			if policy != nil && (policy.IsAllowedProgram(resolved) || policy.IsAllowedProgram(abs)) {
				continue
			}
			if runtimeExempt && isInterpreterRuntimePath(resolved) {
				continue
			}
			// 外部路径参数按读操作判定（授权/审批后允许）。
			gate := access.NewFSGate(engine)
			decision, _, err := gate.Check(ctx, call, abs, []access.Op{access.OpRead})
			if err != nil {
				return nil, fmt.Errorf(
					"args[%d] 引用工作区外路径 %s，需要文件读取授权：%s（请让用户在 security.grants 中为该路径配置只读授权，或把文件放入工作区；不要重复申请）",
					i, candidate, access.ToolDeniedMessage(decision, err))
			}
			if !decision.Allowed() {
				return nil, fmt.Errorf("args[%d] 引用工作区外路径 %s，需要文件读取授权：%s",
					i, candidate, access.ToolDeniedMessage(decision, nil))
			}
		}
	}
	return argv, nil
}

// pathCandidatesInArg 提取参数中看起来像路径的部分（整体、= 后、flag 后）。
func pathCandidatesInArg(arg string) []string {
	var candidates []string
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if !(filepath.IsAbs(value) || strings.HasPrefix(value, "."+string(filepath.Separator)) ||
			strings.HasPrefix(value, ".."+string(filepath.Separator)) || strings.ContainsRune(value, filepath.Separator)) {
			return
		}
		if value == "/" || value == "." {
			return
		}
		// 明显是 URL/正则/选项值时跳过，避免误报。
		if strings.Contains(value, "://") {
			return
		}
		candidates = append(candidates, value)
	}
	add(arg)
	if index := strings.IndexByte(arg, '='); index >= 0 {
		add(arg[index+1:])
	}
	return candidates
}

// hasParentSegment 判断路径是否含 .. 段。
func hasParentSegment(path string) bool {
	for _, segment := range strings.FieldsFunc(path, func(r rune) bool {
		return r == '/' || r == '\\'
	}) {
		if segment == ".." {
			return true
		}
	}
	return false
}

// ============================================================================
// 解释器参数识别（exec_program 参数校验与技能脚本识别共用）
// ============================================================================

// commandWrappers 是仅透传执行的包装程序：定位真实程序与脚本时跳过它们及前导选项。
var commandWrappers = map[string]bool{
	"env": true, "command": true, "builtin": true, "exec": true,
	"nohup": true, "time": true, "stdbuf": true,
}

// shellInterpreters 是 POSIX shell 解释器程序名。
var shellInterpreters = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "ksh93": true, "ash": true,
}

// pythonLibDirPattern 匹配 python3.9、python312、Python-3.12、pypy3 等版本化库目录名。
var pythonLibDirPattern = regexp.MustCompile(`(?i)^(python-?\d+(\.\d+)*|pypy\d*)$`)

// valueOptionKeywords 是常见“带值”长选项的名称关键字；紧跟其后的参数是选项值
// （配置、输出、输入等），不是将被执行的脚本。
var valueOptionKeywords = []string{
	"config", "conf", "output", "out", "input", "file", "dir", "path", "root", "prefix",
	"target", "dest", "context", "registry", "manifest", "report", "result", "data", "log",
	"cert", "key", "template", "schema", "env", "credential", "kubeconfig", "props",
	"state", "cache", "workdir", "cwd", "base", "token", "url", "host", "server",
	"endpoint", "addr", "name", "format", "require", "include", "load", "module",
}

// programBaseName 返回程序名（去目录、去 .exe 后缀、转小写）。
func programBaseName(program string) string {
	base := filepath.Base(strings.TrimSpace(program))
	base = strings.TrimSuffix(base, ".exe")
	return strings.ToLower(base)
}

// isPythonInterpreter 判断 python、python3、python3.12、pypy3 等程序名。
func isPythonInterpreter(name string) bool {
	if name == "pypy" || strings.HasPrefix(name, "pypy3") {
		return true
	}
	if !strings.HasPrefix(name, "python") {
		return false
	}
	rest := name[len("python"):]
	return rest == "" || (rest[0] >= '0' && rest[0] <= '9')
}

// isInterpreterProgram 判断程序名是否为常见脚本解释器。
func isInterpreterProgram(name string) bool {
	if isPythonInterpreter(name) || shellInterpreters[name] {
		return true
	}
	switch name {
	case "node", "nodejs", "perl", "ruby", "php", "deno", "bun", "lua", "luajit", "rscript":
		return true
	}
	return false
}

// inlineCodeFlag 判断 flag 是否为该解释器的“内联代码”选项：其后一个参数是待执行的
// 代码字符串（如 python -c、sh -c、node -e），不是脚本文件或路径。
func inlineCodeFlag(program, flag string) bool {
	switch {
	case isPythonInterpreter(program), shellInterpreters[program]:
		return flag == "-c"
	case program == "node" || program == "nodejs":
		return flag == "-e" || flag == "--eval" || flag == "-p" || flag == "--print"
	case program == "perl":
		return flag == "-e" || flag == "-E"
	case program == "ruby":
		return flag == "-e"
	case program == "php":
		return flag == "-r"
	}
	return false
}

// interpreterValueFlag 判断 flag 是否为解释器自身“带值”的选项（如 python -m 模块名、
// node --require 路径）：紧跟其后的参数是选项值而非将被执行的脚本。
func interpreterValueFlag(program, flag string) bool {
	if !strings.HasPrefix(flag, "-") || strings.Contains(flag, "=") {
		return false
	}
	switch {
	case isPythonInterpreter(program):
		switch flag {
		case "-m", "-W", "-X", "-Q":
			return true
		}
	case program == "node" || program == "nodejs":
		switch flag {
		case "-r", "--require", "--loader", "--import", "--experimental-loader", "-C", "--conditions":
			return true
		}
	case program == "ruby":
		switch flag {
		case "-r", "--require", "-I", "--include", "--load":
			return true
		}
	case program == "perl":
		switch flag {
		case "-I", "-M", "-m", "-C", "-D", "-A":
			return true
		}
	case program == "php":
		switch flag {
		case "-d", "--define", "-c", "--php-ini":
			return true
		}
	case shellInterpreters[program]:
		return flag == "-o" || flag == "--rcfile"
	}
	// 通用长选项：名称含 config/output/input/file/dir/path 等关键字时视为带值选项。
	return longOptionTakesValue(flag)
}

// longOptionTakesValue 按 --key=value 之外的写法判断长选项是否带值。
func longOptionTakesValue(flag string) bool {
	if !strings.HasPrefix(flag, "--") {
		return false
	}
	name := strings.ToLower(strings.TrimPrefix(flag, "--"))
	for _, word := range strings.Split(name, "-") {
		for _, keyword := range valueOptionKeywords {
			if word == keyword {
				return true
			}
			// 长关键字允许前缀/后缀匹配（rootdir、outfile 等），短关键字只做精确匹配，
			// 避免 without 之类被 out 误匹配。
			if len(keyword) >= 4 && (strings.HasPrefix(word, keyword) || strings.HasSuffix(word, keyword)) {
				return true
			}
		}
	}
	return false
}

// isInterpreterRuntimePath 判断路径是否位于解释器运行时依赖目录：
// site-packages/dist-packages（已安装第三方包）或 lib/python3.x（标准库）。
func isInterpreterRuntimePath(path string) bool {
	for _, segment := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if segment == "site-packages" || segment == "dist-packages" {
			return true
		}
		if pythonLibDirPattern.MatchString(segment) {
			return true
		}
	}
	return false
}

// ExecProgramTool 是结构化外部程序执行工具（exec_program）。
//
// 内部复用 ExecTool 的完整执行/超时/进程树/孤儿处理能力；程序白名单/审批由
// security.exec.*、security.grants 与 pkg/access 判定（默认 deny/ask）。
type ExecProgramTool struct {
	inner *ExecTool
}

// NewExecProgramTool 创建 exec_program 工具。
func NewExecProgramTool(
	workingDir string,
	restrict bool,
	cfg *config.Config,
	allowPaths ...[]*regexp.Regexp,
) (*ExecProgramTool, error) {
	inner, err := NewExecToolWithConfig(workingDir, restrict, cfg, allowPaths...)
	if err != nil {
		return nil, err
	}
	return &ExecProgramTool{inner: inner}, nil
}

// Name 实现 Tool。
func (t *ExecProgramTool) Name() string { return execProgramToolName }

// Description 实现 Tool。
func (t *ExecProgramTool) Description() string {
	return "结构化执行外部程序（argv，不经过 shell）。program 必须是可执行文件路径或 PATH 中的名字；args 为字符串数组。" +
		"外部程序默认拒绝或需审批，命中 security.exec.allow_programs / 授权租约后允许；工作区内程序默认允许。" +
		"被拒绝/超时/取消后不要重试或绕过。" +
		"cwd 缺省为工作区；设为 skills/{技能} 后 args 中的脚本路径不再带 skills/{技能}/ 前缀；{SKILL_ROOT} 代表 skills/{技能名}，勿原样传入。" +
		"timeout 为同步超时秒数（0=不超时，框架仍有默认上限）。" +
		"执行技能目录内脚本时自动按 skill.manifest.yaml 注入必需密钥，直接运行脚本即可；勿手工调用 resolve_secrets/preflight_secrets，脚本自报缺少令牌/凭据时停止并报告缺失的 key 与 scope。"
}

// Parameters 实现 Tool。
func (t *ExecProgramTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"program": map[string]any{
				"type":        "string",
				"description": "可执行程序（绝对路径或 PATH 中的名字）。",
			},
			"args": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "参数数组（逐个原样传给程序，不经过 shell 解释）；脚本路径相对 cwd，cwd=skills/{技能} 时只写 scripts/x.py。",
			},
			"cwd": map[string]any{
				"type":        "string",
				"description": "工作目录（缺省为 agent 工作区；不得逃逸工作区）；设为 skills/{技能} 后 args 不再带 skills/{技能}/ 前缀。",
			},
			"timeout": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"description": "同步超时秒数；0=不超时；缺省用配置。",
			},
		},
		"required": []string{"program"},
	}
}

// Execute 实现 Tool。
func (t *ExecProgramTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	if t == nil || t.inner == nil {
		return ErrorResult("exec_program 未初始化")
	}
	ctx = access.WithToolCallContext(ctx, access.ToolCall{
		Tool:       execProgramToolName,
		Args:       args,
		Workspace:  t.inner.workingDir,
		AgentID:    toolshared.ToolAgentID(ctx),
		SessionKey: toolshared.ToolSessionKey(ctx),
		Channel:    toolshared.ToolChannel(ctx),
		ChatID:     toolshared.ToolChatID(ctx),
		ArgsDigest: access.ArgsDigest(args),
	})
	return t.inner.runProgram(ctx, args)
}

// SetAccessEngine 显式注入访问控制引擎。
func (t *ExecProgramTool) SetAccessEngine(engine *access.Engine) {
	if t == nil || t.inner == nil {
		return
	}
	t.inner.SetAccessEngine(engine)
}
