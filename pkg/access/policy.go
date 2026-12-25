// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package access

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/config"
)

// Policy 是把 security 配置（含旧 allow/exec 配置迁移）编译后的判定规则。
//
// 判定顺序（Engine.Check 使用）：
//  1. 显式拒绝：deny grant、deny_paths、exec.deny_programs（不可被覆盖）；
//  2. 工作区快路径：工作区内 fs 读写/工作区内程序执行 → allow；
//  3. 系统目录保护：外部系统目录在未允许时 deny；
//  4. 租约：有效 Server 签名租约 → allow（一次性消耗）；
//  5. 配置授权：allow grant → allow；
//  6. 默认：security.external_access.default（deny|ask）。
//
// 本类型不持有可变状态；Engine 用 UpdatePolicy 原子替换。
type Policy struct {
	mode             Mode
	externalDefault  DecisionKind
	approvalMode     string
	approvalTimeout  time.Duration
	leaseKey         []byte
	maxLeaseTTL      time.Duration
	revision         int64
	allowSystemPaths bool

	grants    []compiledGrant
	denyPaths []compiledPathRule
	execMode  string
	execAllow []compiledGrant
	execDeny  []compiledPathRule
	// legacyUnrestricted 表示旧 restrict_to_workspace=false（等价全盘授权）。
	legacyUnrestricted bool
	// legacyReadOutside 表示旧 allow_read_outside_workspace=true（等价全盘只读）。
	legacyReadOutside bool
	warnings          []string
}

// compiledPathRule 是路径/程序匹配规则：exact（目录或程序路径）或 regex（旧配置）。
type compiledPathRule struct {
	raw    string
	clean  string
	real   string
	regex  *regexp.Regexp
	source string
	// literalRoot 是旧正则白名单可等价映射出的字面量授权根
	// （仅 ^<绝对路径前缀> 形式或纯字面量正则可映射；否则为空）。
	// T31-082 的 VFS 用它把 legacy 正则授权映射到 os.Root 根。
	literalRoot string
}

// compiledGrant 是一条编译后的授权条目。
type compiledGrant struct {
	id         string
	mode       DecisionKind
	kind       Kind
	path       compiledPathRule
	program    string
	server     string
	tool       string
	action     string
	app        string
	ops        map[Op]struct{}
	expires    time.Time
	source     string
	argsPolicy string
}

// systemPathRoots 是默认受保护的系统目录（allow_system_paths=false 时拒绝，
// 旧配置的 legacy 全盘授权除外，以保持存量行为等价）。
var systemPathRoots = []string{
	"/etc", "/bin", "/sbin", "/usr/bin", "/usr/sbin",
	"/System", "/Library", "/private/etc", "/private/var/root",
}

// NewPolicy 从配置编译策略。
//
// 缺省（无 security 段）时得到 shadow + external deny 的默认姿态；
// 旧配置（restrict_to_workspace / allow_read_outside_workspace /
// tools.allow_read_paths / tools.allow_write_paths / tools.exec）被编译为
// source=legacy 的等价 grant，保证可加载且行为可解释。
func NewPolicy(cfg *config.Config) (*Policy, error) {
	return newPolicy(cfg, nil)
}

// newPolicy 是带额外只读根（例如媒体临时目录）的策略构造入口。
// 额外根来自 chagent 自身管理目录：既有行为允许读取，enforce 下必须等价放行。
func newPolicy(cfg *config.Config, extraReadRoots []string) (*Policy, error) {
	sec := config.SecurityConfig{}
	workspace := ""
	var legacyRestrict = true
	var allowReadOutside bool
	var legacyReadPaths []string
	var legacyWritePaths []string
	var legacyCustomAllow []string
	var legacyCustomDeny []string
	var legacyDenyEnabled bool
	revision := int64(0)

	if cfg != nil {
		sec = cfg.Security
		workspace = cfg.WorkspacePath()
		legacyRestrict = cfg.Agents.Defaults.RestrictToWorkspace
		allowReadOutside = cfg.Agents.Defaults.AllowReadOutsideWorkspace
		legacyReadPaths = cfg.Tools.AllowReadPaths
		legacyWritePaths = cfg.Tools.AllowWritePaths
		legacyCustomAllow = cfg.Tools.Exec.CustomAllowPatterns
		legacyCustomDeny = cfg.Tools.Exec.CustomDenyPatterns
		legacyDenyEnabled = cfg.Tools.Exec.EnableDenyPatterns
		revision = sec.Revision
	}

	leaseKey, err := sec.Approval.LeaseKeyBytes()
	if err != nil {
		return nil, err
	}

	policy := &Policy{
		mode:             Mode(sec.AccessControl.EffectiveMode()),
		externalDefault:  defaultDecisionKind(sec.ExternalAccess.EffectiveDefault()),
		approvalMode:     sec.Approval.EffectiveMode(),
		approvalTimeout:  time.Duration(sec.Approval.EffectiveTimeoutSeconds()) * time.Second,
		leaseKey:         leaseKey,
		maxLeaseTTL:      time.Duration(sec.ExternalAccess.EffectiveMaxLeaseTTLSeconds()) * time.Second,
		revision:         revision,
		allowSystemPaths: sec.AllowSystemPaths,
		execMode:         sec.Exec.EffectiveMode(),
	}

	// chagent 自身管理的只读目录（例如媒体临时目录）：等价于旧行为的内置授权。
	for _, root := range extraReadRoots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		rule, ruleErr := compilePathRule(root, workspace, "builtin")
		if ruleErr != nil {
			policy.warnings = append(policy.warnings, fmt.Sprintf("内置只读根 %q 无法编译：%v", root, ruleErr))
			continue
		}
		policy.grants = append(policy.grants, compiledGrant{
			id:     "builtin-read-" + DigestBytes([]byte(rule.clean))[7:19],
			mode:   DecisionAllow,
			kind:   KindFS,
			path:   rule,
			source: "builtin",
			ops:    map[Op]struct{}{OpRead: {}, OpList: {}},
		})
	}

	// 显式 deny_paths（工作区内敏感目录）。缺省为空：不改变既有行为。
	for _, denyPath := range sec.FS.DenyPaths {
		expanded := ExpandWorkspacePath(denyPath, workspace)
		rule, ruleErr := compilePathRule(expanded, workspace, "config")
		if ruleErr != nil {
			return nil, fmt.Errorf("security.fs.deny_paths 配置无法编译：%w", ruleErr)
		}
		policy.denyPaths = append(policy.denyPaths, rule)
	}

	// 配置 grant（Server 授权管理投影 + 本地 security.grants）。
	for i := range sec.Grants {
		grant, grantErr := compileGrant(&sec.Grants[i], "config", workspace)
		if grantErr != nil {
			return nil, fmt.Errorf("security.grants[%d] 无法编译：%w", i, grantErr)
		}
		policy.grants = append(policy.grants, grant)
	}

	// security.exec.allow_programs（proc 白名单）。
	for i := range sec.Exec.AllowPrograms {
		entry := sec.Exec.AllowPrograms[i]
		entry.Kind = config.AccessResourceProc
		if len(entry.Ops) == 0 {
			entry.Ops = []string{config.AccessOpExec}
		}
		grant, grantErr := compileGrant(&entry, "config", workspace)
		if grantErr != nil {
			return nil, fmt.Errorf("security.exec.allow_programs[%d] 无法编译：%w", i, grantErr)
		}
		policy.execAllow = append(policy.execAllow, grant)
		policy.grants = append(policy.grants, grant)
	}
	for _, program := range sec.Exec.DenyPrograms {
		policy.execDeny = append(policy.execDeny, compiledPathRule{
			raw:    program,
			clean:  NormalizeProgram(program),
			real:   NormalizeProgram(program),
			source: "config",
		})
	}

	// 旧配置迁移：等价的 legacy grant。
	//   - restrict_to_workspace=false：文件读写与程序执行不受限（高风险，WARN）；
	//   - allow_read_outside_workspace=true：全盘可读（高风险，WARN）；
	//   - tools.allow_read_paths / allow_write_paths：沿用原正则语义（legacy）。
	if !legacyRestrict {
		policy.legacyUnrestricted = true
		policy.execMode = config.ExecModeUnrestricted
		policy.grants = append(policy.grants, legacyFSGrant("/", []Op{OpRead, OpWrite, OpList, OpDelete}, workspace, "restrict_to_workspace=false"))
		policy.warnings = append(policy.warnings,
			"检测到 restrict_to_workspace=false：已等价迁移为 legacy 全盘文件授权与不限程序执行（高风险）；建议改用 security.grants")
	}
	if allowReadOutside {
		policy.legacyReadOutside = true
		policy.grants = append(policy.grants, legacyFSGrant("/", []Op{OpRead, OpList}, workspace, "allow_read_outside_workspace=true"))
		policy.warnings = append(policy.warnings,
			"检测到 allow_read_outside_workspace=true：已等价迁移为 legacy 全盘只读授权（高风险）；建议改用 security.grants")
	}
	for _, pattern := range legacyReadPaths {
		if grant, ok := legacyRegexGrant(pattern, []Op{OpRead, OpList}, workspace, "allow_read_paths"); ok {
			policy.grants = append(policy.grants, grant)
		} else {
			policy.warnings = append(policy.warnings, fmt.Sprintf("tools.allow_read_paths 模式 %q 无效，已忽略", pattern))
		}
	}
	for _, pattern := range legacyWritePaths {
		if grant, ok := legacyRegexGrant(pattern, []Op{OpWrite, OpDelete}, workspace, "allow_write_paths"); ok {
			policy.grants = append(policy.grants, grant)
		} else {
			policy.warnings = append(policy.warnings, fmt.Sprintf("tools.allow_write_paths 模式 %q 无效，已忽略", pattern))
		}
	}
	// 旧 tools.exec 自定义 allow/deny 正则的等价迁移（T31-083）：
	//   - UX 提示层语义保留（既有 guardCommand 继续生效）；
	//   - 同时按正则字面前缀推导出“程序授权/拒绝”等价策略，使 enforce 下旧配置
	//     允许的常用外部程序仍可运行（无法推导的不静默放行，输出 WARN）。
	for _, pattern := range legacyCustomAllow {
		if program, ok := legacyExecProgramFromPattern(pattern); ok {
			entry := config.AccessGrantConfig{
				Kind:    config.AccessResourceProc,
				Program: program,
				Ops:     []string{config.AccessOpExec},
				Mode:    config.GrantModeAllow,
				Source:  "legacy",
			}
			grant, grantErr := compileGrant(&entry, "legacy", workspace)
			if grantErr != nil {
				policy.warnings = append(policy.warnings,
					fmt.Sprintf("tools.exec.custom_allow_patterns 模式 %q 无法等价迁移：%v", pattern, grantErr))
				continue
			}
			grant.id = "legacy-exec-allow-" + DigestBytes([]byte(pattern))[7:19]
			policy.grants = append(policy.grants, grant)
			continue
		}
		policy.warnings = append(policy.warnings,
			fmt.Sprintf("tools.exec.custom_allow_patterns 模式 %q 无法推导程序名，enforce 下不会自动放行外部程序", pattern))
	}
	for _, pattern := range legacyCustomDeny {
		if !legacyDenyEnabled {
			continue
		}
		if program, ok := legacyExecProgramFromPattern(pattern); ok {
			policy.execDeny = append(policy.execDeny, compiledPathRule{
				raw:    pattern,
				clean:  NormalizeProgram(program),
				real:   NormalizeProgram(program),
				source: "legacy",
			})
		}
	}
	if len(legacyCustomAllow) > 0 || (legacyDenyEnabled && len(legacyCustomDeny) > 0) {
		policy.warnings = append(policy.warnings,
			"tools.exec 的 allow/deny 正则继续作为旧 UX 提示层保留；已按字面前缀迁移为等价的程序授权/拒绝（可推导时）")
	}

	for _, warning := range policy.warnings {
		logPolicyWarning(warning, map[string]any{"mode": string(policy.mode)})
	}

	return policy, nil
}

// Mode 返回生效的灰度模式。
func (p *Policy) Mode() Mode {
	if p == nil {
		return ModeShadow
	}
	return p.mode
}

// ExternalDefault 返回外部访问默认决策（deny 或 ask）。
func (p *Policy) ExternalDefault() DecisionKind {
	if p == nil {
		return DecisionDeny
	}
	return p.externalDefault
}

// ApprovalMode 返回审批模式（chat|server|off）。
func (p *Policy) ApprovalMode() string {
	if p == nil {
		return config.ApprovalModeChat
	}
	return p.approvalMode
}

// ApprovalTimeout 返回审批等待超时。
func (p *Policy) ApprovalTimeout() time.Duration {
	if p == nil {
		return time.Duration(config.DefaultAccessApprovalTimeoutSeconds) * time.Second
	}
	return p.approvalTimeout
}

// LeaseKey 返回租约 HMAC 校验密钥（可为空：此时拒绝任何租约）。
func (p *Policy) LeaseKey() []byte {
	if p == nil {
		return nil
	}
	return append([]byte(nil), p.leaseKey...)
}

// MaxLeaseTTL 返回租约 TTL 上限。
func (p *Policy) MaxLeaseTTL() time.Duration {
	if p == nil {
		return time.Duration(config.DefaultAccessMaxLeaseTTLSeconds) * time.Second
	}
	return p.maxLeaseTTL
}

// Revision 返回策略版本号（变化即失效全部租约）。
func (p *Policy) Revision() int64 {
	if p == nil {
		return 0
	}
	return p.revision
}

// AllowSystemPaths 报告是否允许显式授权系统目录。
func (p *Policy) AllowSystemPaths() bool {
	return p != nil && p.allowSystemPaths
}

// Warnings 返回编译期告警快照。
func (p *Policy) Warnings() []string {
	if p == nil {
		return nil
	}
	return append([]string(nil), p.warnings...)
}

// GrantCount 返回编译后的授权条目数量（供能力上报/诊断）。
func (p *Policy) GrantCount() int {
	if p == nil {
		return 0
	}
	return len(p.grants)
}

// IsAllowedProgram 报告程序是否已被授权执行（security.exec.allow_programs、
// 统一授权下发的程序策略，或旧配置的不限程序执行）。
//
// exec 工具用它跳过“参数中出现的已授权程序”的文件读取审批：执行授权本身已隐含
// 对程序文件的读取，args[0] 重复程序路径、env <program> 这类写法不应再次申请审批。
// 判定与 proc grant 的 matches 使用同一套程序路径归一化，保证工具层与引擎结论一致。
func (p *Policy) IsAllowedProgram(program string) bool {
	if p == nil {
		return false
	}
	if p.execMode == config.ExecModeUnrestricted {
		return true
	}
	program = NormalizeProgram(program)
	if program == "" {
		return false
	}
	now := NowOr(time.Now)
	for i := range p.grants {
		grant := &p.grants[i]
		if grant.kind != KindProc || grant.mode != DecisionAllow || grant.isExpired(now) {
			continue
		}
		if grant.program == program || filepath.Base(grant.program) == program {
			return true
		}
	}
	return false
}

// evalContext 是单次判定的内部上下文。
type evalContext struct {
	req Request
	// now 是判定使用的当前时间（测试可注入）。
	now time.Time
	// fsPaths 是请求路径的规范化候选（clean 与 real 两种形式，去重）。
	fsPaths []string
	// workspaceClean/workspaceReal 是工作区规范化路径。
	workspaceClean string
	workspaceReal  string
}

// evaluation 是一次规则命中的结果。
type evaluation struct {
	kind    DecisionKind
	grantID string
	reason  string
}

// EvaluateDeny 返回显式拒绝命中结果；未命中返回 nil。
func (p *Policy) EvaluateDeny(ctx evalContext) *evaluation {
	if p == nil {
		return nil
	}
	for i := range p.grants {
		grant := &p.grants[i]
		if grant.mode != DecisionDeny || !grant.matches(ctx) {
			continue
		}
		return &evaluation{
			kind:    DecisionDeny,
			grantID: grant.id,
			reason:  fmt.Sprintf("资源 %s 命中显式拒绝策略", ctx.req.Resource.String()),
		}
	}
	if ctx.req.Resource.Kind == KindFS {
		for _, rule := range p.denyPaths {
			if rule.matchesFS(ctx.fsPaths) {
				return &evaluation{
					kind:   DecisionDeny,
					reason: fmt.Sprintf("路径 %s 命中 security.fs.deny_paths", ctx.req.Resource.Path),
				}
			}
		}
	}
	if ctx.req.Resource.Kind == KindProc && ctx.req.Resource.Program != "" {
		program := ctx.req.Resource.Program
		for _, rule := range p.execDeny {
			if rule.matchesProgram(program) {
				return &evaluation{
					kind:   DecisionDeny,
					reason: fmt.Sprintf("程序 %s 命中拒绝名单", program),
				}
			}
		}
	}
	return nil
}

// EvaluateWorkspace 判断请求是否命中工作区快路径。
func (p *Policy) EvaluateWorkspace(ctx evalContext) *evaluation {
	if p == nil {
		return nil
	}
	switch ctx.req.Resource.Kind {
	case KindFS:
		// 全部候选（词法 clean + realpath）都必须位于工作区内才走快路径：
		// 工作区内符号链接指向工作区外的逃逸不得被“词法在工作区内”放行。
		if len(ctx.fsPaths) > 0 {
			allInside := true
			for _, candidate := range ctx.fsPaths {
				if !isWithinAny(candidate, ctx.workspaceClean, ctx.workspaceReal) {
					allInside = false
					break
				}
			}
			if allInside {
				return &evaluation{
					kind:    DecisionAllow,
					grantID: "workspace",
					reason:  "工作区内访问",
				}
			}
		}
	case KindProc:
		if p.execMode == config.ExecModeUnrestricted {
			return &evaluation{kind: DecisionAllow, grantID: "legacy-exec", reason: "旧配置允许外部程序执行"}
		}
		program := ctx.req.Resource.Program
		if program == "" {
			// 工作区内 shell（exec 工具）保持既有行为。
			return &evaluation{kind: DecisionAllow, grantID: "workspace-exec", reason: "工作区内命令"}
		}
		if isWithinAny(program, ctx.workspaceClean, ctx.workspaceReal) {
			return &evaluation{kind: DecisionAllow, grantID: "workspace-exec", reason: "工作区内程序"}
		}
	}
	return nil
}

// EvaluateSystemPath 判断外部系统目录是否应被拒绝。
// 返回 nil 表示未触发系统目录保护。
func (p *Policy) EvaluateSystemPath(ctx evalContext) *evaluation {
	if p == nil || p.allowSystemPaths || p.legacyUnrestricted {
		return nil
	}
	if ctx.req.Resource.Kind != KindFS {
		return nil
	}
	// 旧 allow_read_outside_workspace=true 等价于全盘只读：保持存量行为。
	if p.legacyReadOutside && legacyReadOnlyOps(ctx.req.Ops) {
		return nil
	}
	for _, candidate := range ctx.fsPaths {
		if isWithinAny(candidate, ctx.workspaceClean, ctx.workspaceReal) {
			return nil
		}
		if isSystemPath(candidate) {
			return &evaluation{
				kind:   DecisionDeny,
				reason: "系统目录默认拒绝：需 security.allow_system_paths=true 且显式授权",
			}
		}
	}
	return nil
}

// EvaluateGrant 返回配置授权命中结果。
// systemDenied 报告命中的 grant 指向系统目录但未开启 allow_system_paths。
func (p *Policy) EvaluateGrant(ctx evalContext) (hit *evaluation, systemDenied bool) {
	if p == nil {
		return nil, false
	}
	for i := range p.grants {
		grant := &p.grants[i]
		if grant.mode != DecisionAllow || !grant.matches(ctx) {
			continue
		}
		if grant.kind == KindFS && !p.allowSystemPaths && grant.source != "legacy" {
			systemGrant := false
			for _, candidate := range ctx.fsPaths {
				if isSystemPath(candidate) {
					systemGrant = true
					break
				}
			}
			if systemGrant {
				systemDenied = true
				continue
			}
		}
		return &evaluation{
			kind:    DecisionAllow,
			grantID: grant.id,
			reason:  "命中配置授权",
		}, systemDenied
	}
	return nil, systemDenied
}

// EvaluateDefault 返回兜底默认决策。
func (p *Policy) EvaluateDefault(ctx evalContext) *evaluation {
	if p == nil {
		return &evaluation{kind: DecisionDeny, reason: "默认拒绝"}
	}
	switch ctx.req.Resource.Kind {
	case KindMCP:
		// MCP 工具已配置且启用即默认可用，不增加审批；显式 deny 仍生效。
		return &evaluation{kind: DecisionAllow, reason: "MCP 工具已启用，默认放行"}
	case KindProc:
		if p.execMode == config.ExecModeAllowlist {
			return &evaluation{kind: DecisionDeny, reason: "程序不在 allow_programs 白名单中"}
		}
		return &evaluation{kind: p.externalDefault, reason: "外部程序默认策略"}
	case KindDesktop:
		return &evaluation{kind: p.externalDefault, reason: "桌面操作默认策略（预留）"}
	default:
		return &evaluation{kind: p.externalDefault, reason: "工作区外访问默认策略"}
	}
}

// matches 报告 grant 是否匹配请求的资源与操作集。
func (g *compiledGrant) matches(ctx evalContext) bool {
	if g.isExpired(NowOr(func() time.Time { return ctx.now })) {
		return false
	}
	if !opsCovered(g.ops, ctx.req.Ops) {
		return false
	}
	switch g.kind {
	case KindFS:
		if ctx.req.Resource.Kind != KindFS {
			return false
		}
		// deny 优先：任一候选命中即拒绝；allow：全部候选命中才放行
		//（与旧白名单“原始路径 + 符号链接解析后路径都匹配”的语义一致，
		// 同时防止工作区内符号链接逃逸到工作区外后被授权误放行）。
		if g.mode == DecisionDeny {
			return g.path.matchesFS(ctx.fsPaths)
		}
		return g.path.matchesAllFS(ctx.fsPaths)
	case KindProc:
		if ctx.req.Resource.Kind != KindProc {
			return false
		}
		program := ctx.req.Resource.Program
		if g.program == "" {
			return program == ""
		}
		return g.program == program || filepath.Base(g.program) == program
	case KindMCP:
		if ctx.req.Resource.Kind != KindMCP {
			return false
		}
		if g.server != "" && !strings.EqualFold(g.server, ctx.req.Resource.Server) {
			return false
		}
		if g.tool != "" && g.tool != ctx.req.Resource.Tool {
			return false
		}
		return true
	case KindDesktop:
		if ctx.req.Resource.Kind != KindDesktop {
			return false
		}
		if g.action != "" && !strings.EqualFold(g.action, ctx.req.Resource.Action) {
			return false
		}
		if g.app != "" && !strings.EqualFold(g.app, ctx.req.Resource.App) {
			return false
		}
		return true
	default:
		return false
	}
}

// isExpired 报告授权是否已过期（零值表示不过期）。
func (g *compiledGrant) isExpired(now time.Time) bool {
	return !g.expires.IsZero() && !now.Before(g.expires)
}

// matchesFS 报告规则是否命中任一路径候选。
func (r compiledPathRule) matchesFS(candidates []string) bool {
	if r.regex != nil {
		for _, candidate := range candidates {
			if r.regex.MatchString(candidate) {
				return true
			}
		}
		return false
	}
	for _, candidate := range candidates {
		if isWithinAny(candidate, r.clean, r.real) {
			return true
		}
	}
	return false
}

// matchesProgram 报告规则是否命中程序路径。
func (r compiledPathRule) matchesProgram(program string) bool {
	program = strings.TrimSpace(program)
	if program == "" {
		return false
	}
	if r.regex != nil {
		return r.regex.MatchString(program)
	}
	if r.clean == "" {
		return false
	}
	return r.clean == program || filepath.Base(r.clean) == program || r.real == program
}

// compileGrant 编译一条配置授权。
func compileGrant(raw *config.AccessGrantConfig, source string, workspace string) (compiledGrant, error) {
	if raw == nil {
		return compiledGrant{}, fmt.Errorf("授权条目为空")
	}
	kind, ok := ParseKind(raw.InferKind())
	if !ok {
		return compiledGrant{}, fmt.Errorf("未知资源类型 %q", raw.InferKind())
	}
	grant := compiledGrant{
		id:         strings.TrimSpace(raw.ID),
		kind:       kind,
		server:     strings.TrimSpace(raw.Server),
		tool:       strings.TrimSpace(raw.Tool),
		action:     strings.TrimSpace(raw.Action),
		app:        strings.TrimSpace(raw.App),
		source:     strings.TrimSpace(raw.Source),
		argsPolicy: strings.TrimSpace(raw.ArgsPolicy),
		ops:        make(map[Op]struct{}, len(raw.Ops)),
	}
	if grant.source == "" {
		grant.source = source
	}
	if raw.ExpiresAt != nil {
		grant.expires = raw.ExpiresAt.UTC()
	}
	if raw.EffectiveMode() == config.GrantModeDeny {
		grant.mode = DecisionDeny
	} else {
		grant.mode = DecisionAllow
	}
	if grant.id == "" {
		grant.id = "grant-" + strings.ToLower(string(kind)) + "-" + DigestBytes([]byte(raw.Path + raw.Program + raw.Server + raw.Tool + raw.Action + raw.App + strings.Join(raw.Ops, ",")))[7:23]
	}

	ops := make([]Op, 0, len(raw.Ops))
	for _, rawOp := range raw.Ops {
		op, valid := ParseOp(rawOp)
		if !valid || !IsValidOp(kind, op) {
			return compiledGrant{}, fmt.Errorf("操作 %q 与资源类型 %s 不匹配", rawOp, kind)
		}
		ops = append(ops, op)
	}
	if len(ops) == 0 {
		for op := range opsByKind[kind] {
			ops = append(ops, op)
		}
	}
	for _, op := range ops {
		grant.ops[op] = struct{}{}
	}

	switch kind {
	case KindFS:
		rule, err := compilePathRule(raw.Path, workspace, grant.source)
		if err != nil {
			return compiledGrant{}, err
		}
		grant.path = rule
	case KindProc:
		program := NormalizeProgram(raw.Program)
		if program == "" {
			return compiledGrant{}, fmt.Errorf("proc 授权缺少 program")
		}
		grant.program = program
	}
	return grant, nil
}

// compilePathRule 编译路径规则（绝对路径，尽量 realpath）。
func compilePathRule(path, workspace, source string) (compiledPathRule, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return compiledPathRule{}, fmt.Errorf("路径为空")
	}
	expanded := ExpandWorkspacePath(path, workspace)
	clean, real, err := ResolvePath(workspace, expanded)
	if err != nil {
		return compiledPathRule{}, err
	}
	if !filepath.IsAbs(clean) {
		return compiledPathRule{}, fmt.Errorf("路径 %q 不是绝对路径", path)
	}
	return compiledPathRule{raw: path, clean: clean, real: real, source: source}, nil
}

// legacyFSGrant 构造旧配置的全盘/根目录等价 grant。
func legacyFSGrant(path string, ops []Op, workspace string, reason string) compiledGrant {
	grant := compiledGrant{
		id:     "legacy-" + strings.ReplaceAll(strings.Trim(path, "/"), "/", "-"),
		mode:   DecisionAllow,
		kind:   KindFS,
		source: "legacy",
		ops:    make(map[Op]struct{}, len(ops)),
	}
	if grant.id == "legacy-" {
		grant.id = "legacy-root"
	}
	for _, op := range ops {
		grant.ops[op] = struct{}{}
	}
	rule, err := compilePathRule(path, workspace, "legacy")
	if err == nil {
		grant.path = rule
	} else {
		grant.path = compiledPathRule{raw: path, clean: "/", real: "/", source: "legacy"}
	}
	_ = reason
	return grant
}

// legacyRegexGrant 把旧的正则白名单编译为 legacy grant（沿用原正则语义）。
func legacyRegexGrant(pattern string, ops []Op, workspace string, field string) (compiledGrant, bool) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return compiledGrant{}, false
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return compiledGrant{}, false
	}
	grant := compiledGrant{
		id:     "legacy-" + field + "-" + DigestBytes([]byte(pattern))[7:19],
		mode:   DecisionAllow,
		kind:   KindFS,
		source: "legacy",
		ops:    make(map[Op]struct{}, len(ops)),
	}
	for _, op := range ops {
		grant.ops[op] = struct{}{}
	}
	literalRoot := literalRegexRoot(pattern)
	grant.path = compiledPathRule{raw: pattern, regex: re, source: "legacy", literalRoot: literalRoot}
	if literalRoot == "" {
		logPolicyWarning(
			"旧路径白名单无法等价迁移为 literal 授权根，shadow 下沿用旧行为；"+
				"enforce 下该模式授权的工作区外路径会被拒绝，请迁移为 security.grants 绝对路径",
			map[string]any{"field": field, "pattern": pattern},
		)
	}
	_ = workspace
	return grant, true
}

// opsCovered 报告 required 是否全部包含在 allowed 中。
func opsCovered(allowed map[Op]struct{}, required []Op) bool {
	if len(required) == 0 {
		return false
	}
	for _, op := range required {
		if _, ok := allowed[op]; !ok {
			return false
		}
	}
	return true
}

// defaultDecisionKind 把配置字符串转为 DecisionKind。
func defaultDecisionKind(raw string) DecisionKind {
	if strings.EqualFold(strings.TrimSpace(raw), config.ExternalAccessAsk) {
		return DecisionAsk
	}
	return DecisionDeny
}

// isWithinAny 报告 candidate 是否位于任一 parent 内。
func isWithinAny(candidate string, parents ...string) bool {
	for _, parent := range parents {
		if strings.TrimSpace(parent) == "" {
			continue
		}
		if IsWithin(candidate, parent) {
			return true
		}
	}
	return false
}

// legacyReadOnlyOps 报告操作集是否只包含读类操作（read/list）。
func legacyReadOnlyOps(ops []Op) bool {
	if len(ops) == 0 {
		return false
	}
	for _, op := range ops {
		if op != OpRead && op != OpList {
			return false
		}
	}
	return true
}

// isSystemPath 报告路径是否位于受保护系统目录内。
func isSystemPath(path string) bool {
	for _, root := range systemPathRoots {
		if IsWithin(path, root) {
			return true
		}
	}
	return false
}

// RootCandidates 返回可覆盖 realPath 的允许授权根（按具体程度从深到浅）。
//
// 仅使用 allow 类 fs grant（含 legacy/builtin）与全盘 legacy 开关；
// deny 优先级已由 Engine.Check 在判定阶段处理，这里只负责给 VFS 选择 os.Root 根。
func (p *Policy) RootCandidates(realPath string) []string {
	if p == nil || strings.TrimSpace(realPath) == "" {
		return nil
	}
	realPath = filepath.Clean(realPath)
	var roots []string
	seen := make(map[string]struct{}, 8)
	add := func(root string) {
		root = filepath.Clean(strings.TrimSpace(root))
		if root == "" || !filepath.IsAbs(root) {
			return
		}
		// 授权根可能含符号链接（macOS /var → /private/var），必须与 realpath
		// 比较，否则会误判为不覆盖目标。
		if _, rootReal, err := ResolvePath("", root); err == nil && rootReal != "" {
			root = rootReal
		}
		if !IsWithin(realPath, root) && root != realPath {
			return
		}
		if _, ok := seen[root]; ok {
			return
		}
		seen[root] = struct{}{}
		roots = append(roots, root)
	}
	// 旧 restrict_to_workspace=false / allow_read_outside_workspace=true
	// 等价于全盘授权（后者仅读，判定阶段已限制操作集）。
	if p.legacyUnrestricted || p.legacyReadOutside {
		add("/")
	}
	for i := range p.grants {
		grant := &p.grants[i]
		if grant.mode != DecisionAllow || grant.kind != KindFS {
			continue
		}
		if grant.path.literalRoot != "" {
			add(grant.path.literalRoot)
			continue
		}
		if grant.path.regex != nil {
			continue
		}
		if grant.path.real != "" {
			add(grant.path.real)
		} else if grant.path.clean != "" {
			add(grant.path.clean)
		}
	}
	sort.SliceStable(roots, func(i, j int) bool { return len(roots[i]) > len(roots[j]) })
	return roots
}

// literalRegexRoot 尝试把旧的正则路径白名单映射为字面量授权根。
//
// 支持两种可等价（或更严格）的形态：
//   - 纯字面量（无未转义正则元字符）：整体作为字面量路径；
//   - "^<绝对路径前缀>"：取前缀中最后一个完整路径段作为根。
//
// 其余形态（部分匹配、复杂正则）返回空串，调用方回退旧行为或显式告警。
func literalRegexRoot(pattern string) string {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return ""
	}
	anchored := strings.HasPrefix(pattern, "^")
	body := strings.TrimPrefix(pattern, "^")
	// 去掉目录前缀语法糖后缀，避免把 (?:/|$) 误当字面量。
	for _, suffix := range []string{"(?:/|$)", `(?:\\|$)`, "(?:/.*)", "/"} {
		body = strings.TrimSuffix(body, suffix)
	}
	literal, complete := regexLiteralPrefix(body)
	if literal == "" {
		return ""
	}
	// 未锚定且含正则元字符：部分匹配无法等价为目录根，保守放弃。
	if !anchored && !complete {
		return ""
	}
	if !filepath.IsAbs(literal) {
		return ""
	}
	if !complete {
		// 字面前缀之后仍有正则约束（如 /data/v[0-9]）：目录根会放大授权面，
		// 保守放弃，由 enforce 显式拒绝并提示迁移。
		return ""
	}
	literal = filepath.Clean(literal)
	if literal == "" {
		return ""
	}
	if !filepath.IsAbs(literal) {
		return ""
	}
	return literal
}

// regexLiteralPrefix 返回正则表达式中从头开始可确定的字面量前缀，
// complete 表示整个表达式都是字面量（无未转义元字符）。
func regexLiteralPrefix(expr string) (string, bool) {
	var b strings.Builder
	i := 0
	for i < len(expr) {
		c := expr[i]
		if c == '\\' && i+1 < len(expr) {
			next := expr[i+1]
			if strings.ContainsRune(`.+*?()[]{}|^$\\/`, rune(next)) {
				b.WriteByte(next)
				i += 2
				continue
			}
			// \d/\w/\s 等字符类转义：无法继续确定字面前缀。
			return b.String(), false
		}
		if strings.ContainsRune(`.+*?()[]{}|^$`, rune(c)) {
			return b.String(), false
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), true
}

// matchesAllFS 报告规则是否命中全部路径候选（allow 授权使用）。
func (r compiledPathRule) matchesAllFS(candidates []string) bool {
	if len(candidates) == 0 {
		return false
	}
	for _, candidate := range candidates {
		if !r.matchesFSCandidate(candidate) {
			return false
		}
	}
	return true
}

// matchesFSCandidate 报告规则是否命中单个路径候选。
//
// 旧正则白名单可能以“词法路径”书写（如 /var/...），而 realpath 是
// /private/var/...；因此对可字面量化的旧正则额外按授权根（含解析后变体）判定，
// 保证迁移后行为等价（该根的授权面与字面量正则一致，不会放大）。
func (r compiledPathRule) matchesFSCandidate(candidate string) bool {
	if r.regex != nil {
		if r.regex.MatchString(candidate) {
			return true
		}
		if r.literalRoot != "" {
			variants := []string{r.literalRoot}
			if _, rootReal, err := ResolvePath("", r.literalRoot); err == nil && rootReal != "" {
				variants = append(variants, rootReal)
			}
			return isWithinAny(candidate, variants...)
		}
		return false
	}
	return isWithinAny(candidate, r.clean, r.real)
}

// legacyExecProgramFromPattern 从旧 exec allow/deny 正则推导程序名（字面前缀）。
//
// 例：^git\b → git；^/usr/local/bin/ffmpeg → /usr/local/bin/ffmpeg。
// 无法推导（如 ^(python|node)）时返回 false，由调用方输出 WARN（不静默放行）。
func legacyExecProgramFromPattern(pattern string) (string, bool) {
	pattern = strings.TrimSpace(pattern)
	pattern = strings.TrimPrefix(pattern, "^")
	if pattern == "" {
		return "", false
	}
	literal, complete := regexLiteralPrefix(pattern)
	_ = complete
	literal = strings.TrimSpace(literal)
	if literal == "" {
		return "", false
	}
	// 只取首个空白分隔的 token；路径可能含空格时保守放弃。
	if index := strings.IndexAny(literal, " \t"); index >= 0 {
		literal = literal[:index]
	}
	literal = strings.Trim(literal, `"'`)
	if literal == "" {
		return "", false
	}
	if strings.ContainsAny(literal, "\\|&;<>()[]{}") {
		return "", false
	}
	return literal, true
}
