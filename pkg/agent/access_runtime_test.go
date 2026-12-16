package agent

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/channels"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/tools"
)

// 本文件验证 WS5 / T31-081 的 agent 层接线：
//   - 工具执行前 Gate（enforce 拒绝 / shadow 只审计）；
//   - enforce 模式下禁用并发批次；
//   - pico 审批帧往返（access.request → access.decision → 工具执行）；
//   - 可插拔 AccessChecker 与能力上报。

var testAccessLeaseKey = []byte(strings.Repeat("k", 32))

func testAccessLeaseKeyBase64() string {
	return base64.StdEncoding.EncodeToString(testAccessLeaseKey)
}

// accessTestTool 是记录执行次数的测试工具。
type accessTestTool struct {
	name     string
	executed atomic.Int32
}

func (t *accessTestTool) Name() string        { return t.name }
func (t *accessTestTool) Description() string { return "访问控制测试工具" }
func (t *accessTestTool) Parameters() map[string]any {
	return map[string]any{"type": "object"}
}

// ConcurrencySafe 声明可并发，用于验证批次路径判定。
func (t *accessTestTool) ConcurrencySafe() bool { return true }

func (t *accessTestTool) Execute(context.Context, map[string]any) *tools.ToolResult {
	t.executed.Add(1)
	return tools.UserResult("工具已执行")
}

// newAccessTestLoop 构造最小 AgentLoop：仅初始化访问控制运行时与执行上报器。
func newAccessTestLoop(t *testing.T, cfg *config.Config) *AgentLoop {
	t.Helper()
	al := &AgentLoop{cfg: cfg}
	al.executionReports = newExecutionReportSink(al)
	t.Cleanup(al.executionReports.close)
	al.initAccessRuntime(cfg)
	t.Cleanup(al.closeAccessRuntime)
	return al
}

func newAccessTestTurnState(workspace string, tool tools.Tool) (*turnState, *tools.ToolRegistry) {
	registry := tools.NewToolRegistry()
	registry.Register(tool)
	agent := &AgentInstance{ID: "agent-a", Workspace: workspace, Tools: registry}
	return &turnState{
		agent:      agent,
		sessionKey: "session-1",
		chatID:     "pico:session-1",
		channel:    "pico",
		turnID:     "turn-1",
		workspace:  workspace,
		opts: processOptions{
			NoHistory: true,
			Dispatch: DispatchRequest{
				InboundContext: &bus.InboundContext{
					Channel:  "pico",
					ChatID:   "pico:session-1",
					SenderID: "user-1",
				},
			},
		},
	}, registry
}

// accessToolExecution 构造单工具调用执行上下文。
func accessToolExecution(toolName string, args map[string]any) *turnExecution {
	return &turnExecution{
		messages: []providers.Message{{Role: "user", Content: "执行工具"}},
		normalizedToolCalls: []providers.ToolCall{{
			ID:        "call-1",
			Type:      "function",
			Name:      toolName,
			Arguments: args,
		}},
	}
}

func TestAccessGateEnforceDeniesExternalPath(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Agents.Defaults.RestrictToWorkspace = true
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce

	al := newAccessTestLoop(t, cfg)
	pipeline := &Pipeline{al: al, Cfg: cfg}

	tool := &accessTestTool{name: "read_file"}
	ts, _ := newAccessTestTurnState(cfg.WorkspacePath(), tool)
	exec := accessToolExecution("read_file", map[string]any{"path": "/etc/hosts"})

	control := pipeline.ExecuteTools(context.Background(), context.Background(), ts, exec, 1)
	if control != ToolControlContinue {
		t.Fatalf("ExecuteTools control = %v, want continue", control)
	}
	if got := tool.executed.Load(); got != 0 {
		t.Fatalf("enforce 模式下越界工具不得执行，executed = %d", got)
	}
	last := exec.messages[len(exec.messages)-1]
	if last.Role != "tool" || !strings.Contains(last.Content, "访问被拒绝") {
		t.Fatalf("拒绝结果缺失：%+v", last)
	}
}

func TestAccessGateShadowAllowsExternalPathAndAudits(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Agents.Defaults.RestrictToWorkspace = true
	// 默认 shadow：不设置 mode。

	al := newAccessTestLoop(t, cfg)
	pipeline := &Pipeline{al: al, Cfg: cfg}
	tool := &accessTestTool{name: "read_file"}
	ts, _ := newAccessTestTurnState(cfg.WorkspacePath(), tool)
	exec := accessToolExecution("read_file", map[string]any{"path": "/etc/hosts"})

	control := pipeline.ExecuteTools(context.Background(), context.Background(), ts, exec, 1)
	if control != ToolControlContinue {
		t.Fatalf("ExecuteTools control = %v, want continue", control)
	}
	if got := tool.executed.Load(); got != 1 {
		t.Fatalf("shadow 模式必须放行（零行为变化），executed = %d", got)
	}
	// 本地审计必须记录“本应拒绝”。
	if engine := al.AccessEngine(); engine == nil {
		t.Fatal("访问控制引擎应已初始化")
	} else if engine.Audit() == nil {
		t.Fatal("审计器应已初始化")
	}
	dir := filepath.Join(cfg.WorkspacePath(), "state", "access")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("shadow 审计文件缺失：dir=%s err=%v", dir, err)
	}
}

func TestAccessGateWorkspaceToolAllowedInEnforce(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Agents.Defaults.RestrictToWorkspace = true
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	al := newAccessTestLoop(t, cfg)
	pipeline := &Pipeline{al: al, Cfg: cfg}
	tool := &accessTestTool{name: "read_file"}
	workspace := cfg.WorkspacePath()
	ts, _ := newAccessTestTurnState(workspace, tool)
	exec := accessToolExecution("read_file", map[string]any{"path": filepath.Join(workspace, "inside.txt")})
	pipeline.ExecuteTools(context.Background(), context.Background(), ts, exec, 1)
	if got := tool.executed.Load(); got != 1 {
		t.Fatalf("enforce 下工作区内工具应执行，executed = %d", got)
	}
}

func TestAccessGateBatchDisabledInEnforce(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	al := newAccessTestLoop(t, cfg)
	pipeline := &Pipeline{al: al, Cfg: cfg}
	tool := &accessTestTool{name: "read_file"}
	ts, _ := newAccessTestTurnState(cfg.WorkspacePath(), tool)
	ts.opts.NoHistory = true
	exec := &turnExecution{normalizedToolCalls: []providers.ToolCall{
		{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "a.txt"}},
		{ID: "c2", Name: "read_file", Arguments: map[string]any{"path": "b.txt"}},
	}}
	if pipeline.shouldUseConcurrentToolBatch(ts, exec) {
		t.Fatal("enforce 模式必须禁用并发批次（审批需要串行）")
	}

	// shadow 模式保持既有并发能力。
	shadowCfg := config.DefaultConfig()
	shadowCfg.Agents.Defaults.Workspace = t.TempDir()
	shadowLoop := newAccessTestLoop(t, shadowCfg)
	shadowPipeline := &Pipeline{al: shadowLoop, Cfg: shadowCfg}
	shadowTool := &accessTestTool{name: "read_file"}
	shadowTs, _ := newAccessTestTurnState(shadowCfg.WorkspacePath(), shadowTool)
	shadowLoop.steering = newSteeringQueue(parseSteeringMode(""))
	shadowExec := &turnExecution{normalizedToolCalls: []providers.ToolCall{
		{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "a.txt"}},
		{ID: "c2", Name: "read_file", Arguments: map[string]any{"path": "b.txt"}},
	}}
	if !shadowPipeline.shouldUseConcurrentToolBatch(shadowTs, shadowExec) {
		t.Fatal("shadow 模式应保留并发批次能力（不降性能）")
	}
}

func TestAccessToolLayerGatedSkipsAgentGate(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Agents.Defaults.RestrictToWorkspace = true
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	al := newAccessTestLoop(t, cfg)
	// T31-082 落地后：read_file 在工具层（VFS）自行判定，agent 层不再重复判定。
	al.MarkToolAccessGatedAtToolLayer("read_file")
	pipeline := &Pipeline{al: al, Cfg: cfg}
	tool := &accessTestTool{name: "read_file"}
	ts, _ := newAccessTestTurnState(cfg.WorkspacePath(), tool)
	exec := accessToolExecution("read_file", map[string]any{"path": "/etc/hosts"})
	pipeline.ExecuteTools(context.Background(), context.Background(), ts, exec, 1)
	if got := tool.executed.Load(); got != 1 {
		t.Fatalf("工具层已 Gate 的工具不得被 agent 层重复拦截，executed = %d", got)
	}
}

func TestAccessCheckerPluggable(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	al := &AgentLoop{cfg: cfg}
	al.accessCheck = denyAllChecker{}
	pipeline := &Pipeline{al: al, Cfg: cfg}
	tool := &accessTestTool{name: "read_file"}
	ts, _ := newAccessTestTurnState(cfg.WorkspacePath(), tool)
	exec := accessToolExecution("read_file", map[string]any{"path": "inside.txt"})
	pipeline.ExecuteTools(context.Background(), context.Background(), ts, exec, 1)
	if got := tool.executed.Load(); got != 0 {
		t.Fatalf("注入的 AccessChecker 应阻止执行，executed = %d", got)
	}
}

type denyAllChecker struct{}

func (denyAllChecker) CheckToolAccess(
	_ context.Context,
	_ access.ToolCall,
) (access.Decision, *access.Lease, bool, error) {
	return access.Decision{Kind: access.DecisionDeny, Reason: "测试注入拒绝"}, nil, true, nil
}

func TestAccessAskApprovalFrameRoundTrip(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Agents.Defaults.RestrictToWorkspace = true
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Security.ExternalAccess.Default = config.ExternalAccessAsk
	cfg.Security.Approval.Mode = config.ApprovalModeServer
	cfg.Security.Approval.LeaseKey = testAccessLeaseKeyBase64()

	al := newAccessTestLoop(t, cfg)
	external := t.TempDir()
	_, externalReal, err := access.ResolvePath("", external)
	if err != nil {
		t.Fatalf("ResolvePath() error = %v", err)
	}
	fake := newAccessFakeChannel(t, func(fake *accessFakeChannel, frame access.Frame) {
		var payload access.AccessRequestPayload
		if decodeErr := frame.DecodePayload(&payload); decodeErr != nil {
			t.Errorf("DecodePayload() error = %v", decodeErr)
			return
		}
		lease := access.Lease{
			ID:         "lease-ask-1",
			RequestID:  payload.RequestID,
			AgentID:    "agent-a",
			SessionKey: "session-1",
			TurnID:     "turn-1",
			Resource:   access.Resource{Kind: access.KindFS, Path: externalReal},
			Ops:        []access.Op{access.OpRead},
			Scope:      access.LeaseScopeOnce,
			MaxUses:    1,
			ExpiresAt:  time.Now().Add(time.Minute),
			IssuedBy:   "server",
		}
		signature, signErr := access.SignLease(&lease, testAccessLeaseKey)
		if signErr != nil {
			t.Errorf("SignLease() error = %v", signErr)
			return
		}
		lease.Signature = signature
		decisionFrame, frameErr := access.NewAccessDecisionFrame(access.AccessDecisionPayload{
			RequestID: payload.RequestID,
			Decision:  "approve",
			Scope:     access.LeaseScopeOnce,
			Lease:     &lease,
		})
		if frameErr != nil {
			t.Errorf("NewAccessDecisionFrame() error = %v", frameErr)
			return
		}
		go fake.currentHandler().HandleAccessFrame(context.Background(), decisionFrame)
	})

	cm, err := channels.NewManager(cfg, bus.NewMessageBus(), nil)
	if err != nil {
		t.Fatalf("channels.NewManager() error = %v", err)
	}
	cm.RegisterChannel("pico", fake)
	al.SetChannelManager(cm)

	pipeline := &Pipeline{al: al, Cfg: cfg}
	tool := &accessTestTool{name: "read_file"}
	ts, _ := newAccessTestTurnState(cfg.WorkspacePath(), tool)
	exec := accessToolExecution("read_file", map[string]any{"path": filepath.Join(external, "approved.txt")})

	done := make(chan ToolControl, 1)
	go func() {
		done <- pipeline.ExecuteTools(context.Background(), context.Background(), ts, exec, 1)
	}()
	select {
	case control := <-done:
		if control != ToolControlContinue {
			t.Fatalf("ExecuteTools control = %v", control)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("审批往返超时")
	}
	if got := tool.executed.Load(); got != 1 {
		t.Fatalf("审批通过后工具应执行，executed = %d", got)
	}
	if sent := fake.sentFrames(); len(sent) != 1 || sent[0].Type != access.FrameAccessRequest {
		t.Fatalf("应发送 1 条 access.request 帧：%+v", sent)
	}
}

func TestAccessApprovalDeniedFailsClosed(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Agents.Defaults.RestrictToWorkspace = true
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Security.ExternalAccess.Default = config.ExternalAccessAsk
	cfg.Security.Approval.Mode = config.ApprovalModeServer
	cfg.Security.Approval.LeaseKey = testAccessLeaseKeyBase64()

	al := newAccessTestLoop(t, cfg)
	external := t.TempDir()
	fake := newAccessFakeChannel(t, func(fake *accessFakeChannel, frame access.Frame) {
		var payload access.AccessRequestPayload
		if decodeErr := frame.DecodePayload(&payload); decodeErr != nil {
			t.Errorf("DecodePayload() error = %v", decodeErr)
			return
		}
		decisionFrame, frameErr := access.NewAccessDecisionFrame(access.AccessDecisionPayload{
			RequestID: payload.RequestID,
			Decision:  "deny",
			Note:      "不允许",
		})
		if frameErr != nil {
			t.Errorf("NewAccessDecisionFrame() error = %v", frameErr)
			return
		}
		go fake.currentHandler().HandleAccessFrame(context.Background(), decisionFrame)
	})
	cm, err := channels.NewManager(cfg, bus.NewMessageBus(), nil)
	if err != nil {
		t.Fatalf("channels.NewManager() error = %v", err)
	}
	cm.RegisterChannel("pico", fake)
	al.SetChannelManager(cm)

	pipeline := &Pipeline{al: al, Cfg: cfg}
	tool := &accessTestTool{name: "read_file"}
	ts, _ := newAccessTestTurnState(cfg.WorkspacePath(), tool)
	exec := accessToolExecution("read_file", map[string]any{"path": filepath.Join(external, "denied.txt")})
	pipeline.ExecuteTools(context.Background(), context.Background(), ts, exec, 1)
	if got := tool.executed.Load(); got != 0 {
		t.Fatalf("审批拒绝后工具不得执行，executed = %d", got)
	}
	last := exec.messages[len(exec.messages)-1]
	if !strings.Contains(last.Content, "访问被拒绝") {
		t.Fatalf("拒绝结果缺失：%+v", last)
	}
}

func TestAccessCapabilitySnapshot(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Security.AccessControl.Mode = config.AccessModeEnforce
	cfg.Security.Grants = []config.AccessGrantConfig{
		{ID: "g1", Path: t.TempDir(), Ops: []string{"read"}},
	}
	// 能力快照依赖完整 registry/MCP 运行时，使用真实构造路径。
	al := NewAgentLoop(cfg, bus.NewMessageBus(), &simpleMockProvider{response: "ok"})
	t.Cleanup(al.Close)
	snapshot := al.CapabilitySnapshot(context.Background())
	if snapshot.Security == nil {
		t.Fatal("能力快照应包含 security 段")
	}
	if snapshot.Security.Mode != string(access.ModeEnforce) {
		t.Fatalf("security mode = %q", snapshot.Security.Mode)
	}
	if snapshot.Security.AccessControlVersion != AccessControlCapabilityVersion {
		t.Fatalf("access_control_version = %d", snapshot.Security.AccessControlVersion)
	}
	if !snapshot.Security.AccessFrames {
		t.Fatal("应声明支持 access 帧")
	}
}

// accessFakeChannel 是 agent 测试用的 pico 通道替身：
// 实现 Channel + accessFrameSender + accessFrameHandlerSetter，
// 用于验证 access.request → access.decision 的真实帧往返。
type accessFakeChannel struct {
	*channels.BaseChannel
	mu      sync.Mutex
	frames  []access.Frame
	handler access.FrameHandler
	respond func(*accessFakeChannel, access.Frame)
}

func newAccessFakeChannel(t *testing.T, respond func(*accessFakeChannel, access.Frame)) *accessFakeChannel {
	t.Helper()
	base := channels.NewBaseChannel("pico", nil, bus.NewMessageBus(), nil)
	ch := &accessFakeChannel{BaseChannel: base, respond: respond}
	ch.SetRunning(true)
	return ch
}

func (c *accessFakeChannel) Start(context.Context) error { c.SetRunning(true); return nil }
func (c *accessFakeChannel) Stop(context.Context) error  { c.SetRunning(false); return nil }
func (c *accessFakeChannel) Send(context.Context, bus.OutboundMessage) ([]string, error) {
	return nil, nil
}

func (c *accessFakeChannel) SetAccessFrameHandler(handler access.FrameHandler) {
	c.mu.Lock()
	c.handler = handler
	c.mu.Unlock()
}

func (c *accessFakeChannel) handlerRef() access.FrameHandler {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.handler
}

func (c *accessFakeChannel) currentHandler() access.FrameHandler { return c.handlerRef() }

func (c *accessFakeChannel) SendAccessFrame(_ context.Context, _ string, frame access.Frame) error {
	c.mu.Lock()
	c.frames = append(c.frames, frame)
	respond := c.respond
	c.mu.Unlock()
	if respond != nil {
		respond(c, frame)
	}
	return nil
}

func (c *accessFakeChannel) sentFrames() []access.Frame {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]access.Frame(nil), c.frames...)
}
