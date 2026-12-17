package access_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/config"
)

// testLeaseKey 是测试租约 HMAC 密钥（32 字节）。
var testLeaseKey = bytes.Repeat([]byte{0x5a}, 32)

// testLeaseKeyBase64 返回配置使用的 base64 密钥。
func testLeaseKeyBase64() string {
	return base64.StdEncoding.EncodeToString(testLeaseKey)
}

// newTestConfig 构造最小可用配置：显式工作区 + 默认 restrict_to_workspace。
func newTestConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Agents.Defaults.RestrictToWorkspace = true
	cfg.Agents.Defaults.AllowReadOutsideWorkspace = false
	cfg.Security = config.SecurityConfig{
		Approval: config.ApprovalConfig{LeaseKey: testLeaseKeyBase64()},
	}
	return cfg
}

// newEngine 按配置创建引擎并在测试结束时关闭。
func newEngine(t *testing.T, cfg *config.Config, deps access.Dependencies) *access.Engine {
	t.Helper()
	engine, err := access.FromConfig(cfg, deps)
	if err != nil {
		t.Fatalf("access.FromConfig() error = %v", err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	return engine
}

// fsRequest 构造文件访问请求。
func fsRequest(workspace, path string, ops ...access.Op) access.Request {
	return access.Request{
		AgentID:    "agent-a",
		Workspace:  workspace,
		SessionKey: "session-1",
		TurnID:     "turn-1",
		Tool:       "read_file",
		Resource:   access.Resource{Kind: access.KindFS, Path: path},
		Ops:        ops,
	}
}

// externalDir 返回一个不存在于工作区的临时目录。
func externalDir(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

// signedLease 构造并签名一条租约。
func signedLease(t *testing.T, mutate func(*access.Lease)) access.Lease {
	t.Helper()
	lease := access.Lease{
		ID:         "lease-test",
		AgentID:    "agent-a",
		SessionKey: "session-1",
		TurnID:     "turn-1",
		Resource:   access.Resource{Kind: access.KindFS, Path: "/opt/data"},
		Ops:        []access.Op{access.OpRead},
		Scope:      access.LeaseScopeOnce,
		MaxUses:    1,
		ExpiresAt:  time.Now().Add(time.Minute),
		IssuedBy:   "server",
	}
	if mutate != nil {
		mutate(&lease)
	}
	signature, err := access.SignLease(&lease, testLeaseKey)
	if err != nil {
		t.Fatalf("SignLease() error = %v", err)
	}
	lease.Signature = signature
	return lease
}

func TestPolicyDefaultIsShadowWithDenyDefault(t *testing.T) {
	cfg := newTestConfig(t)
	engine := newEngine(t, cfg, access.Dependencies{})
	if engine.Mode() != access.ModeShadow {
		t.Fatalf("Mode() = %q, want shadow", engine.Mode())
	}
	policy := engine.PolicySnapshot()
	if policy.ExternalDefault() != access.DecisionDeny {
		t.Fatalf("ExternalDefault() = %q, want deny", policy.ExternalDefault())
	}
	if policy.ApprovalMode() != config.ApprovalModeChat {
		t.Fatalf("ApprovalMode() = %q, want chat", policy.ApprovalMode())
	}
	if engine.Leases().Count() != 0 {
		t.Fatalf("初始租约数量 = %d, want 0", engine.Leases().Count())
	}
}

func TestPolicyWorkspaceFastPathAllow(t *testing.T) {
	cfg := newTestConfig(t)
	workspace := cfg.WorkspacePath()
	engine := newEngine(t, cfg, access.Dependencies{})
	decision, lease, err := engine.Check(context.Background(), fsRequest(workspace, filepath.Join(workspace, "a.txt"), access.OpRead))
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if !decision.Allowed() {
		t.Fatalf("工作区内访问应放行，得到 %+v", decision)
	}
	if decision.Shadow {
		t.Fatalf("工作区内快路径不应产生 shadow 拒绝记录：%+v", decision)
	}
	if lease != nil {
		t.Fatalf("工作区快路径不应使用租约")
	}
}

func TestPolicyWorkspaceWriteAndExecUnchanged(t *testing.T) {
	cfg := newTestConfig(t)
	workspace := cfg.WorkspacePath()
	engine := newEngine(t, cfg, access.Dependencies{})
	for _, req := range []access.Request{
		fsRequest(workspace, filepath.Join(workspace, "out.txt"), access.OpWrite),
		fsRequest(workspace, filepath.Join(workspace, "sub", "new.txt"), access.OpWrite),
		{
			AgentID: "agent-a", Workspace: workspace, SessionKey: "s", Tool: "exec",
			Resource: access.Resource{Kind: access.KindProc, Program: ""}, Ops: []access.Op{access.OpExec},
		},
	} {
		decision, _, err := engine.Check(context.Background(), req)
		if err != nil || !decision.Allowed() {
			t.Fatalf("工作区内既有操作应放行：req=%+v decision=%+v err=%v", req, decision, err)
		}
	}
}

func TestPolicyShadowAuditsExternalDenyWithoutBlocking(t *testing.T) {
	cfg := newTestConfig(t)
	workspace := cfg.WorkspacePath()
	engine := newEngine(t, cfg, access.Dependencies{})
	decision, _, err := engine.Check(context.Background(), fsRequest(workspace, "/etc/hosts", access.OpRead))
	if err != nil {
		t.Fatalf("shadow 模式不应返回错误：%v", err)
	}
	if !decision.Allowed() || !decision.Shadow {
		t.Fatalf("shadow 模式应放行并标记 Shadow：%+v", decision)
	}
	if decision.WouldBe != access.DecisionDeny {
		t.Fatalf("WouldBe = %q, want deny（越界路径本应被拒绝）", decision.WouldBe)
	}
	// 审计落盘：状态目录下应有当月 JSONL 且含 shadow 拒绝记录。
	dir := filepath.Join(workspace, "state", "access")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("期望本地审计文件存在：dir=%s err=%v", dir, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatalf("读取审计文件失败：%v", err)
	}
	if !bytes.Contains(data, []byte(`"shadow":true`)) {
		t.Fatalf("审计记录缺少 shadow 标记：%s", data)
	}
	if !bytes.Contains(data, []byte(`"would_be":"deny"`)) {
		t.Fatalf("审计记录缺少 would_be=deny：%s", data)
	}
	info, err := os.Stat(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatalf("Stat 审计文件失败：%v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("审计文件权限 = %o, want 600", perm)
	}
}

func TestPolicyOffModeAllowsWithoutAudit(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeOff
	workspace := cfg.WorkspacePath()
	engine := newEngine(t, cfg, access.Dependencies{})
	decision, _, err := engine.Check(context.Background(), fsRequest(workspace, "/etc/hosts", access.OpRead))
	if err != nil || !decision.Allowed() {
		t.Fatalf("off 模式应放行：%+v err=%v", decision, err)
	}
	if decision.Mode != access.ModeOff {
		t.Fatalf("Mode = %q, want off", decision.Mode)
	}
	if entries, _ := os.ReadDir(filepath.Join(workspace, "state", "access")); len(entries) > 0 {
		t.Fatalf("off 模式不应写审计：%v", entries)
	}
}

func TestPolicyEnforceDenyExternalByDefault(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	workspace := cfg.WorkspacePath()
	engine := newEngine(t, cfg, access.Dependencies{})
	decision, lease, err := engine.Check(context.Background(), fsRequest(workspace, "/etc/hosts", access.OpRead))
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if decision.Kind != access.DecisionDeny {
		t.Fatalf("enforce 下越界访问应拒绝：%+v", decision)
	}
	if lease != nil {
		t.Fatalf("拒绝不应返回租约")
	}
}

func TestPolicyDenyOverridesGrantAndLease(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	external := externalDir(t)
	cfg.Security.Grants = []config.AccessGrantConfig{
		{ID: "deny-ext", Kind: config.AccessResourceFS, Path: external, Ops: []string{"read"}, Mode: "deny"},
		{ID: "allow-ext", Kind: config.AccessResourceFS, Path: external, Ops: []string{"read"}, Mode: "allow"},
	}
	engine := newEngine(t, cfg, access.Dependencies{})
	// 即使存在有效租约，显式 deny 也优先。
	lease := signedLease(t, func(l *access.Lease) {
		l.Resource = access.Resource{Kind: access.KindFS, Path: external}
	})
	if err := engine.Leases().Install(lease); err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	decision, _, err := engine.Check(context.Background(), fsRequest(cfg.WorkspacePath(), filepath.Join(external, "f.txt"), access.OpRead))
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if decision.Kind != access.DecisionDeny {
		t.Fatalf("deny 应优先于 grant 与 lease：%+v", decision)
	}
}

func TestPolicyGrantAllowsExternalRead(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	external := externalDir(t)
	cfg.Security.Grants = []config.AccessGrantConfig{
		{ID: "allow-ext", Kind: config.AccessResourceFS, Path: external, Ops: []string{"read", "list"}},
	}
	engine := newEngine(t, cfg, access.Dependencies{})
	decision, lease, err := engine.Check(context.Background(), fsRequest(cfg.WorkspacePath(), filepath.Join(external, "f.txt"), access.OpRead))
	if err != nil || !decision.Allowed() {
		t.Fatalf("配置授权应放行：decision=%+v err=%v", decision, err)
	}
	if lease != nil {
		t.Fatalf("配置授权不应产生租约")
	}
	if decision.GrantID != "allow-ext" {
		t.Fatalf("GrantID = %q, want allow-ext", decision.GrantID)
	}
}

func TestPolicyGrantOpsMustCoverRequest(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	external := externalDir(t)
	cfg.Security.Grants = []config.AccessGrantConfig{
		{ID: "read-only", Kind: config.AccessResourceFS, Path: external, Ops: []string{"read"}},
	}
	engine := newEngine(t, cfg, access.Dependencies{})
	decision, _, err := engine.Check(context.Background(), fsRequest(cfg.WorkspacePath(), filepath.Join(external, "f.txt"), access.OpWrite))
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if decision.Kind != access.DecisionDeny {
		t.Fatalf("只读授权不应放行写操作：%+v", decision)
	}
}

func TestPolicyDefaultAskTriggersApproval(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Security.ExternalAccess.Default = config.ExternalAccessAsk
	cfg.Security.Approval.Mode = config.ApprovalModeServer
	workspace := cfg.WorkspacePath()
	external := externalDir(t)
	target := filepath.Join(external, "need-approval.txt")
	_, externalReal, resolveErr := access.ResolvePath("", external)
	if resolveErr != nil {
		t.Fatalf("ResolvePath() error = %v", resolveErr)
	}

	engine := newEngine(t, cfg, access.Dependencies{})
	engine.SetRouter(respondRouter(t, engine, func(req access.AccessRequestPayload) (bool, *access.Lease) {
		lease := signedLease(t, func(l *access.Lease) {
			l.Resource = access.Resource{Kind: access.KindFS, Path: externalReal}
			l.RequestID = req.RequestID
			l.ArgsDigest = ""
		})
		return true, &lease
	}))
	decision, lease, err := engine.Check(context.Background(), fsRequest(workspace, target, access.OpRead))
	if err != nil {
		t.Fatalf("审批通过后不应报错：%v", err)
	}
	if !decision.Allowed() {
		t.Fatalf("审批通过应放行：%+v", decision)
	}
	if lease == nil || lease.ID == "" {
		t.Fatalf("审批通过应返回已消耗租约")
	}
}

func TestPolicyAskWithoutChannelFailsClosed(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Security.ExternalAccess.Default = config.ExternalAccessAsk
	cfg.Security.Approval.Mode = config.ApprovalModeServer
	engine := newEngine(t, cfg, access.Dependencies{})
	// 使用非系统目录触发 ask（系统目录会先被系统路径保护拒绝）。
	target := filepath.Join(externalDir(t), "need-approval.txt")
	_, _, err := engine.Check(context.Background(), fsRequest(cfg.WorkspacePath(), target, access.OpRead))
	if err == nil {
		t.Fatal("无审批通道时必须失败关闭，而不是静默放行")
	}
}

func TestPolicyAskWithApprovalOffFailsClosed(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Security.ExternalAccess.Default = config.ExternalAccessAsk
	cfg.Security.Approval.Mode = config.ApprovalModeOff
	engine := newEngine(t, cfg, access.Dependencies{})
	target := filepath.Join(externalDir(t), "need-approval.txt")
	decision, _, err := engine.Check(context.Background(), fsRequest(cfg.WorkspacePath(), target, access.OpRead))
	if err == nil {
		t.Fatal("approval.mode=off 时 ask 必须失败关闭")
	}
	if decision.Kind != access.DecisionDeny {
		t.Fatalf("应返回 deny 决策：%+v", decision)
	}
}

func TestPolicyLegacyAllowReadPathsMigration(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Tools.AllowReadPaths = []string{`^/opt/legacy-data(?:/|$)`}
	engine := newEngine(t, cfg, access.Dependencies{})
	decision, _, err := engine.Check(context.Background(), fsRequest(cfg.WorkspacePath(), "/opt/legacy-data/report.csv", access.OpRead))
	if err != nil || !decision.Allowed() {
		t.Fatalf("legacy allow_read_paths 应等价放行：decision=%+v err=%v", decision, err)
	}
	// 写操作不在旧只读白名单语义内（旧 allow_read_paths 只放开读路径校验）。
	decision, _, err = engine.Check(context.Background(), fsRequest(cfg.WorkspacePath(), "/opt/legacy-data/report.csv", access.OpWrite))
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if decision.Kind != access.DecisionDeny {
		t.Fatalf("legacy allow_read_paths 不应放行写：%+v", decision)
	}
}

func TestPolicyLegacyRestrictToWorkspaceFalseEquivalent(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Agents.Defaults.RestrictToWorkspace = false
	engine := newEngine(t, cfg, access.Dependencies{})
	// 旧 restrict=false 表示不限制；迁移后必须等价允许（含系统路径读取），
	// 否则会静默改变存量行为。
	decision, _, err := engine.Check(context.Background(), fsRequest(cfg.WorkspacePath(), "/etc/hosts", access.OpRead))
	if err != nil || !decision.Allowed() {
		t.Fatalf("legacy restrict_to_workspace=false 应等价允许：decision=%+v err=%v", decision, err)
	}
	// 外部程序执行同样等价放行（旧 exec 不受限）。
	decision, _, err = engine.Check(context.Background(), access.Request{
		AgentID: "agent-a", Workspace: cfg.WorkspacePath(), SessionKey: "s", Tool: "exec",
		Resource: access.Resource{Kind: access.KindProc, Program: "/usr/bin/python3"}, Ops: []access.Op{access.OpExec},
	})
	if err != nil || !decision.Allowed() {
		t.Fatalf("legacy restrict=false 下外部程序应等价允许：%+v err=%v", decision, err)
	}
}

func TestPolicyLegacyAllowReadOutsideWorkspace(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Agents.Defaults.AllowReadOutsideWorkspace = true
	engine := newEngine(t, cfg, access.Dependencies{})
	decision, _, err := engine.Check(context.Background(), fsRequest(cfg.WorkspacePath(), "/etc/hosts", access.OpRead))
	if err != nil || !decision.Allowed() {
		t.Fatalf("legacy allow_read_outside_workspace 应等价允许读：%+v err=%v", decision, err)
	}
	decision, _, err = engine.Check(context.Background(), fsRequest(cfg.WorkspacePath(), "/etc/new-file", access.OpWrite))
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if decision.Kind != access.DecisionDeny {
		t.Fatalf("legacy allow_read_outside_workspace 不应放行写：%+v", decision)
	}
}

func TestPolicySystemPathRequiresExplicitAllow(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Security.Grants = []config.AccessGrantConfig{
		{ID: "etc-read", Kind: config.AccessResourceFS, Path: "/etc", Ops: []string{"read"}},
	}
	engine := newEngine(t, cfg, access.Dependencies{})
	decision, _, err := engine.Check(context.Background(), fsRequest(cfg.WorkspacePath(), "/etc/hosts", access.OpRead))
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if decision.Kind != access.DecisionDeny {
		t.Fatalf("未开启 allow_system_paths 时系统目录必须拒绝：%+v", decision)
	}
	// 显式开启后允许。
	cfg.Security.AllowSystemPaths = true
	engine2 := newEngine(t, cfg, access.Dependencies{})
	decision, _, err = engine2.Check(context.Background(), fsRequest(cfg.WorkspacePath(), "/etc/hosts", access.OpRead))
	if err != nil || !decision.Allowed() {
		t.Fatalf("allow_system_paths=true 时应放行：%+v err=%v", decision, err)
	}
}

func TestPolicyDenyPathsProtectWorkspaceSensitiveDir(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Security.FS.DenyPaths = []string{"$WORKSPACE/.git"}
	workspace := cfg.WorkspacePath()
	engine := newEngine(t, cfg, access.Dependencies{})
	decision, _, err := engine.Check(context.Background(), fsRequest(workspace, filepath.Join(workspace, ".git", "config"), access.OpRead))
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if decision.Kind != access.DecisionDeny {
		t.Fatalf("deny_paths 应优先于工作区快路径：%+v", decision)
	}
	// 未配置的其它工作区路径仍放行。
	decision, _, err = engine.Check(context.Background(), fsRequest(workspace, filepath.Join(workspace, "normal.txt"), access.OpRead))
	if err != nil || !decision.Allowed() {
		t.Fatalf("普通工作区路径应放行：%+v err=%v", decision, err)
	}
}

func TestPolicyExecAllowlistAndDefaultDeny(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Security.Exec.Mode = config.ExecModeAllowlist
	cfg.Security.Exec.AllowPrograms = []config.AccessGrantConfig{
		{ID: "allow-ls", Program: "/bin/ls", Ops: []string{"exec"}},
	}
	engine := newEngine(t, cfg, access.Dependencies{})
	decision, _, err := engine.Check(context.Background(), access.Request{
		AgentID: "agent-a", Workspace: cfg.WorkspacePath(), SessionKey: "s", Tool: "exec_program",
		Resource: access.Resource{Kind: access.KindProc, Program: "/bin/ls"}, Ops: []access.Op{access.OpExec},
	})
	if err != nil || !decision.Allowed() {
		t.Fatalf("白名单程序应放行：%+v err=%v", decision, err)
	}
	decision, _, err = engine.Check(context.Background(), access.Request{
		AgentID: "agent-a", Workspace: cfg.WorkspacePath(), SessionKey: "s", Tool: "exec_program",
		Resource: access.Resource{Kind: access.KindProc, Program: "/bin/rm"}, Ops: []access.Op{access.OpExec},
	})
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if decision.Kind != access.DecisionDeny {
		t.Fatalf("白名单外程序必须拒绝：%+v", decision)
	}
}

func TestPolicyMCPUsesExternalDefault(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Security.ExternalAccess.Default = config.ExternalAccessAsk
	cfg.Security.Approval.Mode = config.ApprovalModeServer
	engine := newEngine(t, cfg, access.Dependencies{})
	engine.SetRouter(respondRouter(t, engine, func(req access.AccessRequestPayload) (bool, *access.Lease) {
		lease := signedLease(t, func(l *access.Lease) {
			l.Resource = access.Resource{Kind: access.KindMCP, Server: "github", Tool: "create_issue"}
			l.Ops = []access.Op{access.OpCall}
			l.SessionKey = "s"
			l.RequestID = req.RequestID
			l.ArgsDigest = ""
		})
		return true, &lease
	}))
	decision, lease, err := engine.Check(context.Background(), access.Request{
		AgentID: "agent-a", Workspace: cfg.WorkspacePath(), SessionKey: "s", Tool: "mcp_github_create_issue",
		Resource: access.Resource{Kind: access.KindMCP, Server: "github", Tool: "create_issue"}, Ops: []access.Op{access.OpCall},
	})
	if err != nil || !decision.Allowed() {
		t.Fatalf("MCP 审批通过后应放行：%+v err=%v", decision, err)
	}
	if lease == nil || lease.ID == "" {
		t.Fatalf("MCP 审批通过后应返回租约")
	}
	// 显式 deny 仍生效。
	cfg.Security.Grants = []config.AccessGrantConfig{
		{ID: "deny-mcp", Kind: config.AccessResourceMCP, Server: "github", Tool: "create_issue", Ops: []string{"call"}, Mode: "deny"},
	}
	engine2 := newEngine(t, cfg, access.Dependencies{})
	decision, _, err = engine2.Check(context.Background(), access.Request{
		AgentID: "agent-a", Workspace: cfg.WorkspacePath(), SessionKey: "s", Tool: "mcp_github_create_issue",
		Resource: access.Resource{Kind: access.KindMCP, Server: "github", Tool: "create_issue"}, Ops: []access.Op{access.OpCall},
	})
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if decision.Kind != access.DecisionDeny {
		t.Fatalf("MCP 显式 deny 必须生效：%+v", decision)
	}
}

// respondRouter 构造在收到 access.request 后异步回复审批决策的路由器。
// approve 返回 true 时必须提供签名租约。
func respondRouter(
	t *testing.T,
	engine *access.Engine,
	decide func(req access.AccessRequestPayload) (bool, *access.Lease),
) access.FrameRouter {
	t.Helper()
	return &respondRouterImpl{t: t, engine: engine, decide: decide}
}

type respondRouterImpl struct {
	t      *testing.T
	engine *access.Engine
	decide func(req access.AccessRequestPayload) (bool, *access.Lease)
}

func (r *respondRouterImpl) SendAccessFrame(
	ctx context.Context,
	channelName string,
	chatID string,
	frame access.Frame,
) error {
	if frame.Type != access.FrameAccessRequest {
		return nil
	}
	var payload access.AccessRequestPayload
	if err := frame.DecodePayload(&payload); err != nil {
		return err
	}
	approved, lease := r.decide(payload)
	decisionPayload := access.AccessDecisionPayload{
		RequestID: payload.RequestID,
		Decision:  "deny",
		Lease:     lease,
	}
	if approved {
		decisionPayload.Decision = "approve"
	}
	decisionFrame, err := access.NewAccessDecisionFrame(decisionPayload)
	if err != nil {
		return err
	}
	decisionFrame.SetSession(frame.SessionID)
	go func() {
		time.Sleep(10 * time.Millisecond)
		r.engine.HandleFrame(context.Background(), decisionFrame)
	}()
	return nil
}
