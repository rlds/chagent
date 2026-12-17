// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package config

import (
	"encoding/base64"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// 本文件定义外部访问控制（WS5 / T31-081）的可选配置段 security。
//
// 设计约束（与契约 agent/docs/contracts/access-control-ws5.md 一致）：
//   - 全部字段可选；security 缺失时行为与现状完全一致（默认 shadow 只审计）；
//   - 默认值不落盘/不 materialize：零值表示“未配置”，由 Effective* 方法给出语义默认；
//   - 已知字段的枚举/结构错误按已知字段校验语义显式报错（失败关闭），
//     未知字段仍保持 WARN + 忽略（B12）；
//   - 旧配置（restrict_to_workspace / allow_read_outside_workspace /
//     tools.allow_read_paths / tools.allow_write_paths / tools.exec）继续可加载，
//     由 pkg/access 编译为等价的 legacy grant，不在这里改写字段。

// 访问控制模式（security.access_control.mode）。
const (
	// AccessModeShadow 只审计不拦截（默认）。
	AccessModeShadow = "shadow"
	// AccessModeEnforce 按策略执行 allow/deny/ask。
	AccessModeEnforce = "enforce"
	// AccessModeOff 完全关闭访问控制（恢复旧行为，不审计）。
	AccessModeOff = "off"
)

// 外部访问默认策略（security.external_access.default）。
const (
	// ExternalAccessDeny 无 grant/lease 时直接拒绝（默认）。
	ExternalAccessDeny = "deny"
	// ExternalAccessAsk 无 grant/lease 时发起审批。
	ExternalAccessAsk = "ask"
)

// 审批通道模式（security.approval.mode）。
const (
	// ApprovalModeChat 聊天内降级审批（默认；无审批实现时按拒绝处理）。
	ApprovalModeChat = "chat"
	// ApprovalModeServer 走 pico access.request → Server 审核中心。
	ApprovalModeServer = "server"
	// ApprovalModeOff 无审批通道，ask 一律按拒绝处理。
	ApprovalModeOff = "off"
)

// 授权条目模式（security.grants[].mode）。
const (
	// GrantModeAllow 允许。
	GrantModeAllow = "allow"
	// GrantModeDeny 拒绝（优先级最高，不可被 grant/lease 覆盖）。
	GrantModeDeny = "deny"
)

// 资源类型（security.grants[].kind；desktop 仅预留）。
const (
	AccessResourceFS      = "fs"
	AccessResourceProc    = "proc"
	AccessResourceMCP     = "mcp"
	AccessResourceDesktop = "desktop"
)

// 操作枚举（与 pkg/access.Op 保持一致）。
const (
	AccessOpRead   = "read"
	AccessOpWrite  = "write"
	AccessOpList   = "list"
	AccessOpDelete = "delete"
	AccessOpExec   = "exec"
	AccessOpCall   = "call"
	AccessOpOpen   = "open"
	AccessOpClick  = "click"
	AccessOpType   = "type"
)

// 外部程序执行模式（security.exec.mode）。
const (
	// ExecModeWorkspace 只允许工作区内脚本（默认）。
	ExecModeWorkspace = "workspace"
	// ExecModeAllowlist 只允许 security.exec.allow_programs 中的程序。
	ExecModeAllowlist = "allowlist"
	// ExecModeUnrestricted 仅用于等价映射旧 restrict_to_workspace=false。
	ExecModeUnrestricted = "unrestricted"
)

// 访问控制默认值。
const (
	// DefaultAccessApprovalTimeoutSeconds 是审批等待的默认超时（秒）。
	DefaultAccessApprovalTimeoutSeconds = 120
	// MinAccessApprovalTimeoutSeconds 是审批超时的下限。
	MinAccessApprovalTimeoutSeconds = 5
	// MaxAccessApprovalTimeoutSeconds 是审批超时的上限（秒）。
	MaxAccessApprovalTimeoutSeconds = 3600
	// DefaultAccessMaxLeaseTTLSeconds 是租约 TTL 的默认上限（秒）。
	DefaultAccessMaxLeaseTTLSeconds = 3600
	// MinAccessMaxLeaseTTLSeconds 是租约 TTL 上限的下限（秒）。
	MinAccessMaxLeaseTTLSeconds = 60
	// MaxAccessMaxLeaseTTLSeconds 是租约 TTL 上限的上限（24h）。
	MaxAccessMaxLeaseTTLSeconds = 24 * 3600
)

// SecurityConfig 是 chagent 外部访问控制的可选配置段（security）。
//
// 该结构整体可选：Config.Security 为零值时表示“未配置”，
// 由 pkg/access 按 shadow + deny 默认姿态运行，且工作区内行为不变。
type SecurityConfig struct {
	// AccessControl 控制访问控制引擎的灰度模式（shadow|enforce|off）。
	AccessControl AccessControlConfig `json:"access_control,omitzero"`
	// ExternalAccess 控制工作区外/外部程序/MCP 私有资源的默认决策。
	ExternalAccess ExternalAccessConfig `json:"external_access,omitzero"`
	// Grants 是配置授权（持久策略，通常由 Server 授权管理模块投影）。
	Grants []AccessGrantConfig `json:"grants,omitempty"`
	// FS 是文件访问的附加约束（工作区内敏感目录 deny）。
	FS FileAccessSecurityConfig `json:"fs,omitzero"`
	// Exec 是外部程序执行的策略（程序白名单/拒绝名单）。
	Exec ExecSecurityConfig `json:"exec,omitzero"`
	// Approval 控制审批通道、超时与租约签名密钥。
	Approval ApprovalConfig `json:"approval,omitzero"`
	// Audit 控制本地 JSONL 与 Server 审计双写。
	Audit AuditConfig `json:"audit,omitzero"`
	// Desktop 是电脑操作能力的配置占位（T31-086；本任务不实现 GUI）。
	Desktop DesktopSecurityConfig `json:"desktop,omitzero"`
	// MCPTools 是 MCP 工具调用的策略占位（遵循 external_access 默认策略）。
	MCPTools MCPToolSecurityConfig `json:"mcp_tools,omitzero"`
	// ExternalTools 是外部工具（桌面/浏览器 MCP）的配置占位（T31-086）。
	ExternalTools ExternalToolsConfig `json:"external_tools,omitzero"`
	// Revision 是策略版本号（由 Server 下发）；变化即失效全部租约。
	Revision int64 `json:"revision,omitempty"`
	// AllowSystemPaths 显式允许授权系统目录（/etc、/usr/bin 等）。
	// 默认 false：即使 grant 指向系统目录也按拒绝处理。
	AllowSystemPaths bool `json:"allow_system_paths,omitempty"`
}

// IsZero 报告 security 段是否完全未配置（供 omitzero 序列化使用）。
func (s SecurityConfig) IsZero() bool {
	return s.AccessControl.Mode == "" &&
		s.ExternalAccess.Default == "" &&
		s.ExternalAccess.MaxLeaseTTLSeconds == 0 &&
		len(s.Grants) == 0 &&
		len(s.FS.DenyPaths) == 0 &&
		s.Exec.Mode == "" &&
		len(s.Exec.AllowPrograms) == 0 &&
		len(s.Exec.DenyPrograms) == 0 &&
		!s.Exec.AllowShell &&
		s.Approval.Mode == "" &&
		s.Approval.TimeoutSeconds == 0 &&
		s.Approval.LeaseKey == "" &&
		!s.Approval.RequireTwoPerson &&
		s.Audit.Local == nil && s.Audit.Server == nil &&
		!s.Desktop.Enabled && len(s.Desktop.AllowApps) == 0 && len(s.Desktop.AllowActions) == 0 &&
		s.MCPTools.ReadAutoApprove == nil && len(s.MCPTools.RequireApprovalFor) == 0 &&
		!s.ExternalTools.Enabled && len(s.ExternalTools.Servers) == 0 &&
		s.Revision == 0 &&
		!s.AllowSystemPaths
}

// AccessControlConfig 对应 security.access_control。
type AccessControlConfig struct {
	// Mode 取值 shadow|enforce|off；空值等价 shadow（不 materialize 默认值）。
	Mode string `json:"mode,omitempty"`
}

// EffectiveMode 返回生效模式；空值与未知值都按 shadow 处理。
func (c AccessControlConfig) EffectiveMode() string {
	switch strings.ToLower(strings.TrimSpace(c.Mode)) {
	case AccessModeEnforce:
		return AccessModeEnforce
	case AccessModeOff:
		return AccessModeOff
	default:
		return AccessModeShadow
	}
}

// ExternalAccessConfig 对应 security.external_access。
type ExternalAccessConfig struct {
	// Default 取值 deny|ask；空值等价 deny。
	Default string `json:"default,omitempty"`
	// MaxLeaseTTLSeconds 是运行期租约 TTL 上限（秒）；0 取默认 3600。
	MaxLeaseTTLSeconds int `json:"max_lease_ttl_seconds,omitempty"`
}

// EffectiveDefault 返回生效的外部访问默认决策。
func (c ExternalAccessConfig) EffectiveDefault() string {
	if strings.EqualFold(strings.TrimSpace(c.Default), ExternalAccessAsk) {
		return ExternalAccessAsk
	}
	return ExternalAccessDeny
}

// EffectiveMaxLeaseTTLSeconds 返回夹紧后的租约 TTL 上限（秒）。
func (c ExternalAccessConfig) EffectiveMaxLeaseTTLSeconds() int {
	if c.MaxLeaseTTLSeconds <= 0 {
		return DefaultAccessMaxLeaseTTLSeconds
	}
	if c.MaxLeaseTTLSeconds < MinAccessMaxLeaseTTLSeconds {
		return MinAccessMaxLeaseTTLSeconds
	}
	if c.MaxLeaseTTLSeconds > MaxAccessMaxLeaseTTLSeconds {
		return MaxAccessMaxLeaseTTLSeconds
	}
	return c.MaxLeaseTTLSeconds
}

// FileAccessSecurityConfig 对应 security.fs。
type FileAccessSecurityConfig struct {
	// DenyPaths 是工作区内仍默认拒绝写入/读取的敏感目录（绝对路径或
	// $WORKSPACE/... 形式）。缺省为空：不改变工作区内既有行为。
	DenyPaths []string `json:"deny_paths,omitempty"`
}

// AccessGrantConfig 是一条配置授权/拒绝策略（security.grants[] 与
// security.exec.allow_programs[] 共用）。
type AccessGrantConfig struct {
	// ID 是授权标识（审计与撤销使用；可空，编译时生成稳定 ID）。
	ID string `json:"id,omitempty"`
	// Kind 是资源类型 fs|proc|mcp|desktop；空值按其余字段推断。
	Kind string `json:"kind,omitempty"`
	// Path 是 fs 授权的绝对路径（禁止 /、$HOME 与相对路径）。
	Path string `json:"path,omitempty"`
	// Program 是 proc 授权的可执行程序（绝对路径或 PATH 中的名字）。
	Program string `json:"program,omitempty"`
	// Server/Tool 是 mcp 授权的服务器与工具名（Server 可空）。
	Server string `json:"server,omitempty"`
	Tool   string `json:"tool,omitempty"`
	// Action/App 是 desktop 授权的动作与应用（仅占位）。
	Action string `json:"action,omitempty"`
	App    string `json:"app,omitempty"`
	// Ops 是操作集（read/write/list/delete/exec/call/open/click/type）。
	Ops []string `json:"ops,omitempty"`
	// Mode 是 allow|deny；空值等价 allow。
	Mode string `json:"mode,omitempty"`
	// Source 记录授权来源（server|config|legacy），仅用于审计展示。
	Source string `json:"source,omitempty"`
	// ExpiresAt 是可选的过期时间（RFC3339）；空值表示不过期。
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Note 是人类可读备注（审计展示，不可信内容）。
	Note string `json:"note,omitempty"`
	// ArgsPolicy 是程序参数策略占位（T31-083 消费）。
	ArgsPolicy string `json:"args_policy,omitempty"`
}

// InferKind 返回授权条目的资源类型：显式 Kind 优先，否则按字段推断。
func (g AccessGrantConfig) InferKind() string {
	if kind := strings.ToLower(strings.TrimSpace(g.Kind)); kind != "" {
		return kind
	}
	switch {
	case strings.TrimSpace(g.Program) != "":
		return AccessResourceProc
	case strings.TrimSpace(g.Server) != "" || strings.TrimSpace(g.Tool) != "":
		return AccessResourceMCP
	case strings.TrimSpace(g.Action) != "":
		return AccessResourceDesktop
	default:
		return AccessResourceFS
	}
}

// EffectiveMode 返回条目的生效模式（空值等价 allow）。
func (g AccessGrantConfig) EffectiveMode() string {
	if strings.EqualFold(strings.TrimSpace(g.Mode), GrantModeDeny) {
		return GrantModeDeny
	}
	return GrantModeAllow
}

// ExecSecurityConfig 对应 security.exec。
type ExecSecurityConfig struct {
	// Mode 取值 workspace|allowlist|unrestricted；空值等价 workspace。
	Mode string `json:"mode,omitempty"`
	// AllowPrograms 是允许执行的外部程序（proc grant）。
	AllowPrograms []AccessGrantConfig `json:"allow_programs,omitempty"`
	// DenyPrograms 是显式拒绝的程序（规范化路径或程序名）。
	DenyPrograms []string `json:"deny_programs,omitempty"`
	// AllowShell 允许在工作区外使用 shell（默认 false）。
	AllowShell bool `json:"allow_shell,omitempty"`
}

// EffectiveMode 返回生效的执行模式。
func (c ExecSecurityConfig) EffectiveMode() string {
	switch strings.ToLower(strings.TrimSpace(c.Mode)) {
	case ExecModeAllowlist:
		return ExecModeAllowlist
	case ExecModeUnrestricted:
		return ExecModeUnrestricted
	default:
		return ExecModeWorkspace
	}
}

// ApprovalConfig 对应 security.approval。
type ApprovalConfig struct {
	// Mode 取值 chat|server|off；空值等价 chat。
	Mode string `json:"mode,omitempty"`
	// TimeoutSeconds 是审批等待超时（秒）；0 取默认 120。
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// LeaseKey 是 Server 签发的租约 HMAC 密钥（base64 或原始 32+ 字节）。
	// 缺失时无法校验任何租约，审批一律失败关闭。
	LeaseKey string `json:"lease_key,omitempty"`
	// RequireTwoPerson 是双人复核占位（P2）。
	RequireTwoPerson bool `json:"require_two_person,omitempty"`
}

// EffectiveMode 返回生效的审批模式。
func (c ApprovalConfig) EffectiveMode() string {
	switch strings.ToLower(strings.TrimSpace(c.Mode)) {
	case ApprovalModeServer:
		return ApprovalModeServer
	case ApprovalModeOff:
		return ApprovalModeOff
	default:
		return ApprovalModeChat
	}
}

// EffectiveTimeoutSeconds 返回夹紧后的审批超时（秒）。
func (c ApprovalConfig) EffectiveTimeoutSeconds() int {
	if c.TimeoutSeconds <= 0 {
		return DefaultAccessApprovalTimeoutSeconds
	}
	if c.TimeoutSeconds < MinAccessApprovalTimeoutSeconds {
		return MinAccessApprovalTimeoutSeconds
	}
	if c.TimeoutSeconds > MaxAccessApprovalTimeoutSeconds {
		return MaxAccessApprovalTimeoutSeconds
	}
	return c.TimeoutSeconds
}

// LeaseKeyBytes 解码租约 HMAC 密钥。空配置返回 (nil, nil)，
// 表示未配置密钥（租约校验失败关闭）。优先按 base64 解码，
// 解码失败或长度不足时按原始字节使用。
func (c ApprovalConfig) LeaseKeyBytes() ([]byte, error) {
	raw := strings.TrimSpace(c.LeaseKey)
	if raw == "" {
		return nil, nil
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if decoded, err := enc.DecodeString(raw); err == nil && len(decoded) >= 32 {
			return decoded, nil
		}
	}
	if len(raw) < 32 {
		return nil, fmt.Errorf(
			"security.approval.lease_key 无效：需要 base64 编码的 32 字节密钥或至少 32 字节原始密钥（当前 %d 字节）",
			len(raw),
		)
	}
	return []byte(raw), nil
}

// AuditConfig 对应 security.audit。指针用于区分“未配置”与“显式关闭”。
type AuditConfig struct {
	// Local 控制本地 JSONL 审计（默认开启）。
	Local *bool `json:"local,omitempty"`
	// Server 控制 Server 审计上报（默认开启；未注入上报通道时仅本地）。
	Server *bool `json:"server,omitempty"`
}

// LocalEnabled 报告本地审计是否开启（默认开启）。
func (c AuditConfig) LocalEnabled() bool { return c.Local == nil || *c.Local }

// ServerEnabled 报告 Server 审计上报是否开启（默认开启）。
func (c AuditConfig) ServerEnabled() bool { return c.Server == nil || *c.Server }

// DesktopSecurityConfig 是电脑操作能力的配置占位（T31-086）。
// 本任务不实现 GUI/helper/TCC，字段仅为 TASK-033 预留。
type DesktopSecurityConfig struct {
	// Enabled 默认 false；开启也不会在本任务产生桌面能力。
	Enabled bool `json:"enabled,omitempty"`
	// AllowApps 是允许操作的应用 bundle id 白名单占位。
	AllowApps []string `json:"allow_apps,omitempty"`
	// AllowActions 是允许的桌面动作白名单占位。
	AllowActions []string `json:"allow_actions,omitempty"`
}

// MCPToolSecurityConfig 是 MCP 工具调用策略占位（遵循 external_access 默认策略）。
type MCPToolSecurityConfig struct {
	// ReadAutoApprove 预留：只读 MCP 工具是否自动放行。
	ReadAutoApprove *bool `json:"read_auto_approve,omitempty"`
	// RequireApprovalFor 预留：需要对哪些类别审批（write/exec/...）。
	RequireApprovalFor []string `json:"require_approval_for,omitempty"`
}

// ExternalToolsConfig 是外部工具（桌面/浏览器 MCP）配置占位（T31-086）。
type ExternalToolsConfig struct {
	Enabled bool `json:"enabled,omitempty"`
	// Servers 是外部工具 MCP server 名称占位。
	Servers []string `json:"servers,omitempty"`
}

var accessOpByKind = map[string]map[string]struct{}{
	AccessResourceFS: {
		AccessOpRead: {}, AccessOpWrite: {}, AccessOpList: {}, AccessOpDelete: {},
	},
	AccessResourceProc: {
		AccessOpExec: {},
	},
	AccessResourceMCP: {
		AccessOpCall: {},
	},
	AccessResourceDesktop: {
		AccessOpOpen: {}, AccessOpClick: {}, AccessOpType: {},
	},
}

// validKind 报告资源类型是否合法。
func validAccessKind(kind string) bool {
	_, ok := accessOpByKind[kind]
	return ok
}

// normalizeGrantOps 返回默认操作集（资源类型维度）与未知操作列表。
func normalizeGrantOps(kind string, ops []string) (normalized []string, unknown []string) {
	allowed := accessOpByKind[kind]
	if len(ops) == 0 {
		for op := range allowed {
			normalized = append(normalized, op)
		}
		return normalized, nil
	}
	for _, raw := range ops {
		op := strings.ToLower(strings.TrimSpace(raw))
		if _, ok := allowed[op]; !ok {
			unknown = append(unknown, raw)
			continue
		}
		normalized = append(normalized, op)
	}
	return normalized, unknown
}

// Validate 校验 security 段中显式配置的已知字段。
// 未知字段不在此报错（由 warnUnknownConfigFields 统一 WARN 并忽略）。
// 失败关闭是契约要求：非法的枚举/路径/密钥必须显式报错，不得静默按默认处理。
func (s *SecurityConfig) Validate() error {
	if s == nil {
		return nil
	}

	switch mode := strings.ToLower(strings.TrimSpace(s.AccessControl.Mode)); mode {
	case "", AccessModeShadow, AccessModeEnforce, AccessModeOff:
	default:
		return fmt.Errorf(
			"security.access_control.mode = %q 无效：允许 shadow、enforce 或 off",
			s.AccessControl.Mode,
		)
	}

	switch def := strings.ToLower(strings.TrimSpace(s.ExternalAccess.Default)); def {
	case "", ExternalAccessDeny, ExternalAccessAsk:
	default:
		return fmt.Errorf(
			"security.external_access.default = %q 无效：允许 deny 或 ask",
			s.ExternalAccess.Default,
		)
	}

	switch mode := strings.ToLower(strings.TrimSpace(s.Approval.Mode)); mode {
	case "", ApprovalModeChat, ApprovalModeServer, ApprovalModeOff:
	default:
		return fmt.Errorf(
			"security.approval.mode = %q 无效：允许 chat、server 或 off",
			s.Approval.Mode,
		)
	}
	if s.Approval.TimeoutSeconds < 0 {
		return fmt.Errorf("security.approval.timeout_seconds = %d 无效：不能为负数", s.Approval.TimeoutSeconds)
	}
	if _, err := s.Approval.LeaseKeyBytes(); err != nil {
		return err
	}

	for i := range s.Grants {
		if err := validateAccessGrant("security.grants", i, &s.Grants[i]); err != nil {
			return err
		}
	}

	switch mode := strings.ToLower(strings.TrimSpace(s.Exec.Mode)); mode {
	case "", ExecModeWorkspace, ExecModeAllowlist, ExecModeUnrestricted:
	default:
		return fmt.Errorf(
			"security.exec.mode = %q 无效：允许 workspace、allowlist 或 unrestricted",
			s.Exec.Mode,
		)
	}
	for i := range s.Exec.AllowPrograms {
		grant := s.Exec.AllowPrograms[i]
		grant.Kind = AccessResourceProc
		if err := validateAccessGrant("security.exec.allow_programs", i, &grant); err != nil {
			return err
		}
	}
	for i, program := range s.Exec.DenyPrograms {
		if strings.TrimSpace(program) == "" {
			return fmt.Errorf("security.exec.deny_programs[%d] 为空：需要程序路径或名称", i)
		}
		if strings.ContainsRune(program, 0) {
			return fmt.Errorf("security.exec.deny_programs[%d] 含非法 NUL 字符", i)
		}
	}

	for i, denyPath := range s.FS.DenyPaths {
		if strings.TrimSpace(denyPath) == "" {
			return fmt.Errorf("security.fs.deny_paths[%d] 为空", i)
		}
		if strings.ContainsRune(denyPath, 0) {
			return fmt.Errorf("security.fs.deny_paths[%d] 含非法 NUL 字符", i)
		}
		if !isAbsoluteOrWorkspacePath(denyPath) {
			return fmt.Errorf(
				"security.fs.deny_paths[%d] = %q 无效：必须是绝对路径或 $WORKSPACE/ 开头",
				i, denyPath,
			)
		}
	}

	return nil
}

// validateAccessGrant 校验单条授权条目。
func validateAccessGrant(section string, index int, grant *AccessGrantConfig) error {
	if grant == nil {
		return nil
	}
	kind := grant.InferKind()
	if !validAccessKind(kind) {
		return fmt.Errorf(
			"%s[%d].kind = %q 无效：允许 fs、proc、mcp 或 desktop",
			section, index, grant.Kind,
		)
	}
	switch mode := strings.ToLower(strings.TrimSpace(grant.Mode)); mode {
	case "", GrantModeAllow, GrantModeDeny:
	default:
		return fmt.Errorf(
			"%s[%d].mode = %q 无效：允许 allow 或 deny",
			section, index, grant.Mode,
		)
	}
	if _, unknown := normalizeGrantOps(kind, grant.Ops); len(unknown) > 0 {
		return fmt.Errorf(
			"%s[%d].ops 含 %v 无效：资源 %s 的合法操作为 read/write/list/delete/exec/call/open/click/type 的对应子集",
			section, index, unknown, kind,
		)
	}
	switch kind {
	case AccessResourceFS:
		path := strings.TrimSpace(grant.Path)
		if path == "" {
			return fmt.Errorf("%s[%d] 是 fs 授权但缺少 path", section, index)
		}
		if strings.ContainsRune(path, 0) {
			return fmt.Errorf("%s[%d].path 含非法 NUL 字符", section, index)
		}
		if !filepath.IsAbs(path) {
			return fmt.Errorf("%s[%d].path = %q 无效：fs 授权必须是绝对路径", section, index, path)
		}
		if hasParentDirSegment(path) {
			return fmt.Errorf("%s[%d].path = %q 无效：不得包含 .. 段", section, index, path)
		}
	case AccessResourceProc:
		if strings.TrimSpace(grant.Program) == "" {
			return fmt.Errorf("%s[%d] 是 proc 授权但缺少 program", section, index)
		}
		if strings.ContainsRune(grant.Program, 0) {
			return fmt.Errorf("%s[%d].program 含非法 NUL 字符", section, index)
		}
	case AccessResourceMCP:
		if strings.TrimSpace(grant.Server) == "" && strings.TrimSpace(grant.Tool) == "" {
			return fmt.Errorf("%s[%d] 是 mcp 授权但 server 与 tool 均为空", section, index)
		}
	}
	return nil
}

// isAbsoluteOrWorkspacePath 报告路径是否为绝对路径或 $WORKSPACE 前缀。
func isAbsoluteOrWorkspacePath(path string) bool {
	path = strings.TrimSpace(path)
	if filepath.IsAbs(path) {
		return true
	}
	return strings.EqualFold(path, "$WORKSPACE") ||
		strings.HasPrefix(strings.ToUpper(path), "$WORKSPACE/") ||
		strings.HasPrefix(strings.ToUpper(path), "$WORKSPACE\\")
}

// hasParentDirSegment 报告路径是否含 ".." 段（按 / 与 \ 切分）。
func hasParentDirSegment(path string) bool {
	for _, segment := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if segment == ".." {
			return true
		}
	}
	return false
}
